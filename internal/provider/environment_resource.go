package provider

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/client"
	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/issuer"
)

var (
	_ resource.ResourceWithConfigure  = &environmentResource{}
	_ resource.ResourceWithModifyPlan = &environmentResource{}
)

type environmentResource struct {
	c    *client.Client
	wrap func(http.RoundTripper) http.RoundTripper
}

type environmentModel struct {
	ID                      types.String `tfsdk:"id"`
	Cloud                   types.String `tfsdk:"cloud"`
	Region                  types.String `tfsdk:"region"`
	IsPublicEndpointEnabled types.Bool   `tfsdk:"is_public_endpoint_enabled"`
	Domain                  types.String `tfsdk:"domain"`
	EnvironmentName         types.String `tfsdk:"environment_name"`
	IssuerURL               types.String `tfsdk:"issuer_url"`
	ClusterHost             types.String `tfsdk:"cluster_host_wo"`
	ClusterCACertificate    types.String `tfsdk:"cluster_ca_certificate_wo"`
	ClusterToken            types.String `tfsdk:"cluster_token_wo"`
	DeletionProtection      types.Bool   `tfsdk:"deletion_protection"`

	APIURL          types.String `tfsdk:"api_url"`
	GCPProject      types.String `tfsdk:"gcp_project"`
	OrgID           types.String `tfsdk:"org_id"`
	OrgName         types.String `tfsdk:"org_name"`
	Subdomain       types.String `tfsdk:"subdomain"`
	EnvironmentFQDN types.String `tfsdk:"environment_fqdn"`
}

func (m *environmentModel) computed() []*types.String {
	return []*types.String{
		&m.ID, &m.APIURL, &m.GCPProject, &m.OrgName, &m.Subdomain, &m.EnvironmentFQDN,
	}
}

func (m *environmentModel) nullUnknowns() {
	for _, v := range m.computed() {
		if v.IsUnknown() {
			*v = types.StringNull()
		}
	}
}

func (m *environmentModel) domain() string {
	if d := m.Domain.ValueString(); d != "" {
		return d
	}
	return client.HostedDomain
}

func (r *environmentResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "pineconebyoc_environment"
}

func (r *environmentResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c = clientFrom(req.ProviderData)
}

func (r *environmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	computed := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: desc}
	}
	// Write-only: used once at create, so neither state nor a later plan holds them.
	writeOnly := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Required: true, WriteOnly: true, Description: desc}
	}
	resp.Schema = schema.Schema{
		Description: "The `pineconebyoc_environment` resource registers a BYOC environment with Pinecone once its cluster exists. Changing any argument but `deletion_protection` and the write-only ones forces a new resource.",
		Attributes: map[string]schema.Attribute{
			"id":     computed("Environment ID."),
			"cloud":  schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Cloud provider: `aws`, `gcp` or `azure`."},
			"region": schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Cloud region of the environment."},
			"is_public_endpoint_enabled": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplace()},
				Description:   "Whether the environment serves a public endpoint. Defaults to true.",
			},
			"domain": schema.StringAttribute{
				Optional: true, PlanModifiers: replace,
				Description: "Domain the environment is served under. Null for " + client.HostedDomain + ".",
			},
			"environment_name": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Description: "`pineconebyoc_environment_name.name`, such as `aws-us-east-1-ab12.byoc`.",
			},
			"issuer_url": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Description: "The cluster's OIDC issuer, with `https://`. Pinecone trusts the cluster's workloads by it.",
			},
			"cluster_host_wo":           writeOnly("The cluster's Kubernetes API URL. The provider asks it for a proof that the issuer is this cluster's."),
			"cluster_ca_certificate_wo": writeOnly("PEM CA certificate of the cluster's Kubernetes API."),
			"cluster_token_wo": schema.StringAttribute{
				Required: true, WriteOnly: true, Sensitive: true,
				Description: "Token for the cluster's Kubernetes API, such as `ephemeral.aws_eks_cluster_auth.this.token`. It must allow creating a token for `kube-system/default`.",
			},
			"deletion_protection": schema.BoolAttribute{
				Optional: true, Computed: true, Default: booldefault.StaticBool(true),
				Description: "Whether a plan that destroys or replaces the environment fails, before anything is deleted. Defaults to true. To destroy, set it to false and apply first. To replace, set it to false in the same apply. With `-replace`, `taint` or `replace_triggered_by` on the environment itself, only the apply fails, when resources that depend on it may already be gone.",
			},

			"api_url":     computed("The provider's `api_url` when the environment was created."),
			"gcp_project": computed("Pinecone's GCP project the environment reports to."),
			"org_id": schema.StringAttribute{
				Required: true, PlanModifiers: replace,
				Description: "`pineconebyoc_environment_name.org_id`. The provider refuses a token of another organization.",
			},
			"org_name":         computed("Organization name at creation. A later rename doesn't reach the environment."),
			"subdomain":        computed("`environment_name` without `.byoc`. The input of `pineconebyoc_dns_delegation`."),
			"environment_fqdn": computed("`<environment_name>.<domain>`."),
		},
	}
}

func (r *environmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m environmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.nullUnknowns()
	var wo environmentModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &wo)...)
	if resp.Diagnostics.HasError() {
		return
	}
	kube := issuer.Cluster{
		Host:   wo.ClusterHost.ValueString(),
		CAPEM:  wo.ClusterCACertificate.ValueString(),
		Token:  wo.ClusterToken.ValueString(),
		Wrap:   r.wrap,
		Tries:  6,
		Before: r.c.Backoff,
	}
	resp.Diagnostics.Append(r.create(ctx, &m, kube)...)
	if m.ID.IsNull() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

func (r *environmentResource) create(ctx context.Context, m *environmentModel, kube issuer.Cluster) (diags diag.Diagnostics) {
	fail := func(step string, err error) diag.Diagnostics {
		diags.AddError("pineconebyoc_environment: "+step, err.Error())
		return diags
	}

	proof, err := kube.Proof(ctx)
	if err != nil {
		return fail("ask the cluster for a proof", err)
	}
	name := m.EnvironmentName.ValueString()
	in := client.CreateEnvironmentRequest{
		Cloud:                   m.Cloud.ValueString(),
		Region:                  m.Region.ValueString(),
		GlobalEnv:               r.c.GlobalEnv,
		IsPublicEndpointEnabled: m.IsPublicEndpointEnabled.ValueBool(),
		Name:                    name,
		Issuer:                  m.IssuerURL.ValueString(),
		Proof:                   proof,
	}
	if d := m.domain(); d != client.HostedDomain {
		in.Domain = &d
	}
	env, err := r.c.CreateEnvironment(ctx, m.OrgID.ValueString(), in)
	if err != nil && env.ID != "" {
		// Pinecone made it but answered what the provider refuses: keep the id, so Terraform taints the
		// environment and the next apply deletes it.
		m.ID = types.StringValue(env.ID)
		m.DeletionProtection = types.BoolValue(false)
		return fail("create environment", err)
	}
	if client.IsConflict(err) {
		// Never draw another: the network, cluster and buckets carry this name.
		return fail("create environment", fmt.Errorf("%w; if another environment took %q, rebuild the infrastructure named after it with a new pineconebyoc_environment_name", err, name))
	}
	if err != nil {
		return fail("create environment", err)
	}
	m.ID = types.StringValue(env.ID)
	m.APIURL = types.StringValue(r.c.APIURL)
	m.GCPProject = types.StringValue(r.c.GCPProject)
	m.OrgName = types.StringValue(env.OrgName)
	m.Subdomain = types.StringValue(strings.TrimSuffix(env.Name, ".byoc"))
	m.EnvironmentFQDN = types.StringValue(env.Name + "." + m.domain())

	return diags
}

// The framework hides from ModifyPlan which attributes already require a replacement.
func replaces(ctx context.Context, req resource.ModifyPlanRequest) (bool, diag.Diagnostics) {
	var diags diag.Diagnostics
	for name, a := range req.Plan.Schema.GetAttributes() {
		if name == "deletion_protection" || a.IsWriteOnly() || !a.IsRequired() && !a.IsOptional() {
			continue
		}
		var was, planned attr.Value
		diags.Append(req.State.GetAttribute(ctx, path.Root(name), &was)...)
		diags.Append(req.Plan.GetAttribute(ctx, path.Root(name), &planned)...)
		if diags.HasError() {
			return false, diags
		}
		if !was.Equal(planned) {
			return true, diags
		}
	}
	return false, diags
}

const (
	protectionOn = "pineconebyoc_environment: deletion_protection is on"
	// Delete gets only the prior state, so the plan leaves it the new deletion_protection in private state.
	plannedProtection = "planned_deletion_protection"
)

func protects(v types.Bool) bool { return !v.Equal(types.BoolValue(false)) }

func refuseDeletion(ctx context.Context, req resource.ModifyPlanRequest) diag.Diagnostics {
	var protected types.Bool
	if req.Plan.Raw.IsNull() {
		diags := req.State.GetAttribute(ctx, path.Root("deletion_protection"), &protected)
		if !diags.HasError() && protects(protected) {
			diags.AddError(protectionOn, "This plan would destroy the environment. Nothing was deleted. To destroy it, set deletion_protection = false, apply, then destroy.")
		}
		return diags
	}
	replaced, diags := replaces(ctx, req)
	diags.Append(req.Plan.GetAttribute(ctx, path.Root("deletion_protection"), &protected)...)
	if replaced && !diags.HasError() && protects(protected) {
		diags.AddError(protectionOn, "This plan would destroy the environment and register a new one. Nothing was deleted. To replace it, set deletion_protection = false and apply again.")
	}
	return diags
}

func (r *environmentResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if !req.State.Raw.IsNull() {
		resp.Diagnostics.Append(refuseDeletion(ctx, req)...)
	}
	if resp.Diagnostics.HasError() || req.Plan.Raw.IsNull() {
		return
	}
	var protection types.Bool
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("deletion_protection"), &protection)...)
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, plannedProtection, fmt.Appendf(nil, "%t", protects(protection)))...)
	if r.c == nil {
		return
	}
	var planned types.String
	resp.Diagnostics.Append(req.Plan.GetAttribute(ctx, path.Root("api_url"), &planned)...)
	if planned.IsUnknown() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("api_url"), r.c.APIURL)...)
	}
}

// Read keeps the prior state: the control plane has no read route for an environment.
func (r *environmentResource) Read(context.Context, resource.ReadRequest, *resource.ReadResponse) {}

func (r *environmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m environmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

func (r *environmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m environmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	planned, diags := req.Private.GetKey(ctx, plannedProtection)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Reached by -replace, taint or replace_triggered_by on the environment itself, which Terraform doesn't show the provider at plan.
	if protects(m.DeletionProtection) && string(planned) == "true" {
		resp.Diagnostics.AddError(protectionOn, "The environment wasn't deleted, but resources that depend on it may have been. To keep it, run terraform untaint on it if it's tainted, then apply. To replace it, set deletion_protection = false and apply again.")
		return
	}
	if err := r.c.DeleteEnvironment(ctx, m.OrgID.ValueString(), m.ID.ValueString()); err != nil {
		resp.Diagnostics.AddError("pineconebyoc_environment: delete", err.Error())
	}
}
