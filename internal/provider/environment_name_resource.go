package provider

import (
	"context"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/client"
)

var _ resource.ResourceWithConfigure = &environmentNameResource{}

// environmentNameResource draws the name once and keeps it in state, as random_id does: the
// network, cluster and buckets are named after it before the environment exists.
type environmentNameResource struct{ c *client.Client }

type environmentNameModel struct {
	ID      types.String `tfsdk:"id"`
	Cloud   types.String `tfsdk:"cloud"`
	Region  types.String `tfsdk:"region"`
	Name    types.String `tfsdk:"name"`
	OrgID   types.String `tfsdk:"org_id"`
	OrgName types.String `tfsdk:"org_name"`
}

func (r *environmentNameResource) Metadata(_ context.Context, _ resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = "pineconebyoc_environment_name"
}

func (r *environmentNameResource) Configure(_ context.Context, req resource.ConfigureRequest, _ *resource.ConfigureResponse) {
	r.c = clientFrom(req.ProviderData)
}

func (r *environmentNameResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	replace := []planmodifier.String{stringplanmodifier.RequiresReplace()}
	keep := []planmodifier.String{stringplanmodifier.UseStateForUnknown()}
	computed := func(desc string) schema.StringAttribute {
		return schema.StringAttribute{Computed: true, PlanModifiers: keep, Description: desc}
	}
	resp.Schema = schema.Schema{
		Description: "The `pineconebyoc_environment_name` resource draws a free name for a BYOC environment once and keeps it. Changing `cloud` or `region` draws a new one.",
		Attributes: map[string]schema.Attribute{
			"id":       computed("Same as `name`."),
			"cloud":    schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Cloud provider: `aws`, `gcp` or `azure`."},
			"region":   schema.StringAttribute{Required: true, PlanModifiers: replace, Description: "Cloud region of the environment."},
			"name":     computed("Environment name, such as `aws-us-east-1-ab12.byoc`. Cloud resource names derive from it."),
			"org_id":   computed("Organization the name was drawn for."),
			"org_name": computed("Organization name when the name was drawn."),
		},
	}
}

func (r *environmentNameResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m environmentNameModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	n, err := r.c.NewEnvironmentName(ctx, m.Cloud.ValueString(), m.Region.ValueString())
	if err != nil {
		resp.Diagnostics.AddError("pineconebyoc_environment_name: draw", err.Error())
		return
	}
	m.ID, m.Name = types.StringValue(n.Name), types.StringValue(n.Name)
	m.OrgID, m.OrgName = types.StringValue(n.OrgID), types.StringValue(n.OrgName)
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

// Read keeps the name: drawing another would rename the infra already built under it.
func (r *environmentNameResource) Read(context.Context, resource.ReadRequest, *resource.ReadResponse) {
}

func (r *environmentNameResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m environmentNameModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, m)...)
}

// Delete has nothing to release: the control plane holds nothing for a drawn name.
func (r *environmentNameResource) Delete(context.Context, resource.DeleteRequest, *resource.DeleteResponse) {
}
