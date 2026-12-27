package provider

import (
	"slices"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
)

func TestKeysAreSensitiveAtTheSource(t *testing.T) {
	ctx := t.Context()
	want := map[string][]string{
		"pineconebyoc_environment": {"cluster_token_wo"},
	}
	for _, newResource := range New("test", Options{})().Resources(ctx) {
		r := newResource()
		var meta resource.MetadataResponse
		r.Metadata(ctx, resource.MetadataRequest{}, &meta)
		var s resource.SchemaResponse
		r.Schema(ctx, resource.SchemaRequest{}, &s)
		if d := s.Schema.ValidateImplementation(ctx); d.HasError() {
			t.Errorf("%s: %v", meta.TypeName, d)
		}
		for name, attr := range s.Schema.Attributes {
			if attr.IsSensitive() != slices.Contains(want[meta.TypeName], name) {
				t.Errorf("%s.%s sensitive = %v", meta.TypeName, name, attr.IsSensitive())
			}
		}
	}
}
