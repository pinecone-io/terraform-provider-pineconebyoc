package provider

import (
	"errors"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/client"
)

func clientFrom(data any) *client.Client {
	c, _ := data.(*client.Client)
	return c
}

func errorFrom(d diag.Diagnostics) error {
	var errs []error
	for _, e := range d.Errors() {
		errs = append(errs, errors.New(e.Summary()+": "+e.Detail()))
	}
	return errors.Join(errs...)
}

func orgIDAttribute(mods []planmodifier.String) schema.StringAttribute {
	return schema.StringAttribute{
		Required: true, PlanModifiers: mods,
		Description: "`pineconebyoc_environment.org_id`. The provider refuses a token of another organization. Changing it forces a new resource.",
	}
}

func environmentIDAttribute(mods []planmodifier.String) schema.StringAttribute {
	return schema.StringAttribute{
		Required: true, PlanModifiers: mods,
		Description: "`pineconebyoc_environment.id`. Changing it forces a new resource.",
	}
}
