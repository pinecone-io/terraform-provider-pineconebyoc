package provider_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/mock"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/provider"
)

const (
	nameAddr = "pineconebyoc_environment_name.this"
	envAddr  = "pineconebyoc_environment.this"
	dnsAddr  = "pineconebyoc_dns_delegation.this"
	valAddr  = "pineconebyoc_dns_delegation_validation.this"
	ampAddr  = "pineconebyoc_amp_access.this"
)

// hostGuard refuses, rather than forwards, a request bound anywhere but the mock and its cluster.
type hostGuard struct {
	hosts   []string
	foreign *atomic.Int32
	next    http.RoundTripper
}

func (g hostGuard) RoundTrip(r *http.Request) (*http.Response, error) {
	if !slices.Contains(g.hosts, r.URL.Host) {
		g.foreign.Add(1)
		return nil, errors.New("test refused a request outside the mock")
	}
	return g.next.RoundTrip(r)
}

func (g hostGuard) wrap(next http.RoundTripper) http.RoundTripper {
	g.next = next
	return g
}

func setup(t *testing.T) (*mock.Server, map[string]func() (tfprotov6.ProviderServer, error)) {
	t.Helper()
	m := mock.New()
	k := mock.NewCluster(m)
	guard := hostGuard{hosts: []string{m.Listener.Addr().String(), k.Listener.Addr().String()}, foreign: &atomic.Int32{}, next: http.DefaultTransport}
	t.Cleanup(func() {
		k.Close()
		m.Close()
		if n := guard.foreign.Load(); n > 0 {
			t.Errorf("%d requests went outside the mock", n)
		}
	})
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(m.AccessToken(mock.Org, time.Now().Add(time.Hour))), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PINECONE_ACCESS_TOKEN_FILE", tokenFile)
	t.Setenv("PINECONE_ACCESS_TOKEN", "")
	t.Setenv("PINECONE_TAILNET_URL", "")
	opts := provider.Options{
		HTTP: &http.Client{Transport: guard}, RetryBaseDelay: time.Millisecond, WaitDelegated: m.WaitDelegated,
		ClusterTransport: guard.wrap,
	}
	return m, map[string]func() (tfprotov6.ProviderServer, error){
		"pineconebyoc": providerserver.NewProtocol6WithError(provider.New("test", opts)()),
	}
}

func providerBlock(m *mock.Server) string {
	return providerBlockFor(m, mock.Org)
}

func providerBlockFor(m *mock.Server, org string) string {
	return fmt.Sprintf("provider \"pineconebyoc\" {\n  api_url         = %q\n  organization_id = %q\n}\n", m.URL, org) + clusterLocals(m)
}

// clusterLocals stand in for the AWS module's cluster outputs and ephemeral aws_eks_cluster_auth.
func clusterLocals(m *mock.Server) string {
	return fmt.Sprintf("locals {\n  issuer_url    = %q\n  cluster_host  = %q\n  cluster_ca    = %q\n  cluster_token = %q\n}\n",
		mock.Issuer, m.Cluster.URL, m.Cluster.CAPEM(), mock.ClusterCredential)
}

const unprotected = "  deletion_protection = false\n"

const drawnName = `
resource "pineconebyoc_environment_name" "this" {
  cloud  = "aws"
  region = "us-east-1"
}
`

const envOnly = drawnName + `
resource "pineconebyoc_environment" "this" {
  cloud            = pineconebyoc_environment_name.this.cloud
  region           = pineconebyoc_environment_name.this.region
  environment_name = pineconebyoc_environment_name.this.name
  org_id           = pineconebyoc_environment_name.this.org_id
  issuer_url       = local.issuer_url

` + unprotected + `
  cluster_host_wo           = local.cluster_host
  cluster_ca_certificate_wo = local.cluster_ca
  cluster_token_wo          = local.cluster_token
}
`

const environment = envOnly + `

resource "pineconebyoc_dns_delegation" "this" {
  org_id         = pineconebyoc_environment.this.org_id
  environment_id = pineconebyoc_environment.this.id
  subdomain      = pineconebyoc_environment.this.subdomain
  name_servers   = ["ns-1.example", "ns-2.example"]
}

resource "pineconebyoc_dns_delegation_validation" "this" {
  fqdn         = pineconebyoc_dns_delegation.this.fqdn
  name_servers = pineconebyoc_dns_delegation.this.name_servers
}

resource "pineconebyoc_amp_access" "this" {
  org_id            = pineconebyoc_environment.this.org_id
  environment_id    = pineconebyoc_environment.this.id
  workload_role_arn = "arn:aws:iam::111122223333:role/pc-amp-ingest-0001"
}
`

func noneLive(m *mock.Server) resource.TestCheckFunc {
	return func(*terraform.State) error {
		for kind, n := range m.Live() {
			if n != 0 {
				return fmt.Errorf("%d %s left behind", n, kind)
			}
		}
		return nil
	}
}

func live(m *mock.Server, want map[string]int) resource.TestCheckFunc {
	return func(*terraform.State) error {
		for kind, n := range m.Live() {
			if n != want[kind] {
				return fmt.Errorf("want %d %s, have %d", want[kind], kind, n)
			}
		}
		return nil
	}
}

func allOne(m *mock.Server) resource.TestCheckFunc {
	return live(m, map[string]int{"environments": 1, "dns_delegations": 1, "amp_access": 1})
}

func deletes(m *mock.Server) []string {
	return slices.DeleteFunc(m.Routes(), func(r string) bool { return !strings.HasSuffix(r, ".delete") })
}

type noCalls struct{ m *mock.Server }

func (c noCalls) CheckPlan(_ context.Context, _ plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	for _, call := range c.m.Calls() {
		resp.Error = errors.Join(resp.Error, fmt.Errorf("plan called %s %s", call.Method, call.Path))
	}
}

func TestAccProviderStaticToken(t *testing.T) {
	m, factories := setup(t)
	t.Setenv("PINECONE_ACCESS_TOKEN_FILE", "")
	t.Setenv("PINECONE_ACCESS_TOKEN", m.AccessToken(mock.Org, time.Now().Add(time.Hour)))
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps:                    []resource.TestStep{{Config: providerBlock(m) + envOnly}},
	})
}

func TestAccProviderTokenNeverReachesState(t *testing.T) {
	m, factories := setup(t)
	token, err := os.ReadFile(os.Getenv("PINECONE_ACCESS_TOKEN_FILE"))
	if err != nil {
		t.Fatal(err)
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{{
			Config: providerBlock(m) + environment,
			Check: func(s *terraform.State) error {
				for addr, rs := range s.RootModule().Resources {
					for k, v := range rs.Primary.Attributes {
						if strings.Contains(v, string(token)) {
							return fmt.Errorf("%s.%s holds the access token", addr, k)
						}
					}
				}
				return nil
			},
		}},
	})
}

func TestAccProviderNeedsATokenOnlyToCall(t *testing.T) {
	m, factories := setup(t)
	t.Setenv("PINECONE_ACCESS_TOKEN_FILE", "")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: providerBlock(m) + envOnly, PlanOnly: true, ExpectNonEmptyPlan: true},
			{Config: providerBlock(m) + envOnly, ExpectError: regexp.MustCompile("no Pinecone access token: set PINECONE_ACCESS_TOKEN_FILE")},
		},
	})
	if n := len(m.Calls()); n != 0 {
		t.Errorf("%d calls reached the mock", n)
	}
}

func TestAccProviderRefusesBeforeAnyCall(t *testing.T) {
	cases := map[string]struct {
		org, static, want string
	}{
		"a token of another organization": {org: "org-2", want: `organization "org-1",\s+not organization_id "org-2"`},
		"both token variables":            {org: mock.Org, static: "x", want: `Ambiguous Pinecone access token`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m, factories := setup(t)
			t.Setenv("PINECONE_ACCESS_TOKEN", c.static)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config:      providerBlockFor(m, c.org) + envOnly,
					ExpectError: regexp.MustCompile(c.want),
				}},
			})
			if n := len(m.Calls()); n != 0 {
				t.Errorf("%d calls reached the mock", n)
			}
		})
	}
}

func TestAccProviderTailnetKeepsThePublicAPIURLForTheCluster(t *testing.T) {
	m, factories := setup(t)
	m.Tailnet()
	const public = "https://api.example.invalid"
	t.Setenv("PINECONE_ACCESS_TOKEN_FILE", "")
	t.Setenv("PINECONE_TAILNET_URL", m.URL+"/")
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{{
			Config: fmt.Sprintf("provider \"pineconebyoc\" {\n  api_url = %q\n}\n", public) + clusterLocals(m) + environment,
			Check:  resource.TestCheckResourceAttr(envAddr, "api_url", public),
		}},
	})
	if live := m.Live()["environments"]; live != 0 {
		t.Errorf("%d environments left after the destroy", live)
	}
}

func TestAccProviderTailnetRefusesWhatItWouldIgnore(t *testing.T) {
	const gateway = "http://gateway.example.ts.net"
	cases := map[string]struct{ url, file, static, org, want string }{
		"a token file":     {url: gateway, file: "token", want: "PINECONE_TAILNET_URL or PINECONE_ACCESS_TOKEN_FILE, not both"},
		"a static token":   {url: gateway, static: "x", want: "PINECONE_TAILNET_URL or PINECONE_ACCESS_TOKEN, not both"},
		"organization_id":  {url: gateway, org: mock.Org, want: "unset organization_id"},
		"another host":     {url: "https://api.example.invalid", want: "isn't the URL of a tailnet name"},
		"a lookalike host": {url: "http://gateway.ts.net.example.invalid", want: "isn't the URL of a tailnet name"},
		"no scheme":        {url: "gateway.example.ts.net", want: "isn't the URL of a tailnet name"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m, factories := setup(t)
			t.Setenv("PINECONE_TAILNET_URL", c.url)
			t.Setenv("PINECONE_ACCESS_TOKEN_FILE", c.file)
			t.Setenv("PINECONE_ACCESS_TOKEN", c.static)
			block := fmt.Sprintf("provider \"pineconebyoc\" {\n  api_url = %q\n", m.URL)
			if c.org != "" {
				block += fmt.Sprintf("  organization_id = %q\n", c.org)
			}
			// Terraform wraps an error where its line ends.
			want := strings.ReplaceAll(regexp.QuoteMeta(c.want), " ", `\s+`)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps:                    []resource.TestStep{{Config: block + "}\n" + drawnName, ExpectError: regexp.MustCompile(want)}},
			})
			if n := len(m.Calls()); n != 0 {
				t.Errorf("%d calls reached the mock", n)
			}
		})
	}
}

func TestAccProviderDeleteCountsAbsentAsDeleted(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + environment
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig: func() {
					for _, r := range []string{mock.AMPDelete, mock.DNSDelete, mock.EnvDelete} {
						m.Fail(r, http.StatusNotFound)
					}
				},
				Config:  config,
				Destroy: true,
			},
		},
	})
}

func TestAccProviderRefusesCleartextEndpoints(t *testing.T) {
	cases := map[string]struct {
		api, env, want string
	}{
		"api_url":                {api: "http://api.example.invalid", want: `Insecure api_url`},
		"PINECONE_API_URL":       {env: "http://api.example.invalid", want: `Insecure api_url`},
		"a URL without a scheme": {api: "api.example.invalid", want: `isn't an absolute URL`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m, factories := setup(t)
			t.Setenv("PINECONE_API_URL", c.env)
			block := "provider \"pineconebyoc\" {\n"
			if c.env == "" {
				block += fmt.Sprintf("  api_url = %q\n", cmp.Or(c.api, m.URL))
			}
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config:      block + "}\n" + clusterLocals(m) + envOnly,
					ExpectError: regexp.MustCompile(c.want),
				}},
			})
			if n := len(m.Calls()); n != 0 {
				t.Errorf("%d calls reached the mock", n)
			}
		})
	}
}
