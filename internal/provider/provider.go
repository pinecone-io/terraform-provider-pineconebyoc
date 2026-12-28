package provider

import (
	"cmp"
	"context"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/provider"
	"github.com/hashicorp/terraform-plugin-framework/provider/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/accesstoken"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/client"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/delegation"
)

const (
	defaultAPIURL     = "https://api.pinecone.io"
	defaultGCPProject = "production-pinecone"

	globalEnvEnv  = "PINECONE_GLOBAL_ENV"
	apiURLEnv     = "PINECONE_API_URL"
	gcpProjectEnv = "PINECONE_GCP_PROJECT"
	tailnetURLEnv = "PINECONE_TAILNET_URL"
)

// Options lets tests refuse any host but the mock, retry without waiting seconds, and stand in for
// public DNS.
type Options struct {
	HTTP           *http.Client
	RetryBaseDelay time.Duration
	WaitDelegated  func(ctx context.Context, fqdn string, nameServers []string) error
	// ClusterTransport wraps the transport pinned to the cluster's CA, so tests check the pin too.
	ClusterTransport func(http.RoundTripper) http.RoundTripper
}

type pineconeBYOC struct {
	version string
	opts    Options
}

func New(version string, opts Options) func() provider.Provider {
	if opts.RetryBaseDelay == 0 {
		opts.RetryBaseDelay = 2 * time.Second
	}
	if opts.WaitDelegated == nil {
		opts.WaitDelegated = (&delegation.Checker{}).Wait
	}
	return func() provider.Provider { return &pineconeBYOC{version: version, opts: opts} }
}

type providerModel struct {
	APIURL         types.String `tfsdk:"api_url"`
	OrganizationID types.String `tfsdk:"organization_id"`
}

func (p *pineconeBYOC) Metadata(_ context.Context, _ provider.MetadataRequest, resp *provider.MetadataResponse) {
	resp.TypeName = "pineconebyoc"
	resp.Version = p.version
}

func (p *pineconeBYOC) Schema(_ context.Context, _ provider.SchemaRequest, resp *provider.SchemaResponse) {
	resp.Schema = schema.Schema{
		Description: "Registers Pinecone BYOC environments with Pinecone.",
		Attributes: map[string]schema.Attribute{
			"api_url": schema.StringAttribute{
				Optional:    true,
				Description: "Pinecone API URL, over https. Defaults to " + defaultAPIURL + ".",
			},
			"organization_id": schema.StringAttribute{
				Optional:    true,
				Description: "Pinecone organization the access token must belong to. The provider refuses a token of another organization before it calls Pinecone.",
			},
		},
	}
}

func (p *pineconeBYOC) Configure(ctx context.Context, req provider.ConfigureRequest, resp *provider.ConfigureResponse) {
	var cfg providerModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	for name, v := range map[string]types.String{"api_url": cfg.APIURL, "organization_id": cfg.OrganizationID} {
		if v.IsUnknown() {
			resp.Diagnostics.AddAttributeError(path.Root(name), "Unknown provider configuration", name+" must be known when Terraform configures the provider.")
		}
	}
	// The token is read only when a call needs it: plan makes no call, so it runs without pc.
	tokens, err := accesstoken.FromEnv(cfg.OrganizationID.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("Ambiguous Pinecone access token", err.Error())
	}
	apiURL := strings.TrimRight(valueOr(cfg.APIURL, cmp.Or(os.Getenv(apiURLEnv), defaultAPIURL)), "/")
	if err := checkEndpoint(apiURL); err != nil {
		resp.Diagnostics.AddAttributeError(path.Root("api_url"), "Insecure api_url", err.Error())
	}
	tailnetURL, err := tailnet(cfg)
	if err != nil {
		resp.Diagnostics.AddError("Invalid "+tailnetURLEnv, err.Error())
	}
	if resp.Diagnostics.HasError() {
		return
	}
	resp.ResourceData = &client.Client{
		APIURL:         apiURL,
		TailnetURL:     tailnetURL,
		AccessToken:    tokens.Token,
		GlobalEnv:      cmp.Or(os.Getenv(globalEnvEnv), "prod"),
		GCPProject:     cmp.Or(os.Getenv(gcpProjectEnv), defaultGCPProject),
		UserAgent:      "terraform-provider-pineconebyoc/" + p.version,
		HTTP:           p.opts.HTTP,
		Retries:        3,
		RetryBaseDelay: p.opts.RetryBaseDelay,
	}
}

// tailnet refuses the settings it would ignore: either one silently winning would hide who a run acts as.
func tailnet(cfg providerModel) (string, error) {
	raw := os.Getenv(tailnetURLEnv)
	if raw == "" {
		return "", nil
	}
	for _, name := range []string{accesstoken.FileEnv, accesstoken.StaticEnv} {
		if os.Getenv(name) != "" {
			return "", fmt.Errorf("set %s or %s, not both", tailnetURLEnv, name)
		}
	}
	if cfg.OrganizationID.ValueString() != "" {
		return "", fmt.Errorf("unset organization_id: it checks the access token, and %s sends none", tailnetURLEnv)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "http" && u.Scheme != "https" || !strings.HasSuffix(u.Hostname(), ".ts.net") && !isLoopback(u.Hostname()) {
		return "", fmt.Errorf("%q isn't the URL of a tailnet name, which ends in .ts.net", raw)
	}
	return strings.TrimRight(raw, "/"), nil
}

// checkEndpoint refuses a URL that would carry credentials in cleartext. Plain http stays open to loopback
// hosts, where the acceptance tests' in-process server listens.
func checkEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%q isn't an absolute URL", raw)
	}
	if u.Scheme == "https" || u.Scheme == "http" && isLoopback(u.Hostname()) {
		return nil
	}
	return fmt.Errorf("%q must use https: the provider sends credentials to it", raw)
}

func isLoopback(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func valueOr(v types.String, def string) string {
	if v.ValueString() == "" {
		return def
	}
	return v.ValueString()
}

func (p *pineconeBYOC) Resources(context.Context) []func() resource.Resource {
	return []func() resource.Resource{
		func() resource.Resource { return &environmentNameResource{} },
		func() resource.Resource { return &environmentResource{wrap: p.opts.ClusterTransport} },
		func() resource.Resource { return &dnsDelegationResource{} },
		func() resource.Resource { return &dnsDelegationValidationResource{wait: p.opts.WaitDelegated} },
		func() resource.Resource { return &ampAccessResource{} },
	}
}

func (p *pineconeBYOC) DataSources(context.Context) []func() datasource.DataSource { return nil }
