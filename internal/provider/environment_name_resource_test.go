package provider_test

import (
	"fmt"
	"regexp"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

func TestAccEnvironmentNameReportsAnUnknownLocation(t *testing.T) {
	cases := map[string]struct{ cloud, region string }{
		"cloud":  {"oracle", "us-east-1"},
		"region": {"aws", "us_east_1"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			m, factories := setup(t)
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				Steps: []resource.TestStep{{
					Config: providerBlock(m) + fmt.Sprintf(
						"resource \"pineconebyoc_environment_name\" \"this\" {\n  cloud  = %q\n  region = %q\n}\n", c.cloud, c.region),
					ExpectError: regexp.MustCompile(`HTTP 400:\s+cloud\s+and\s+region\s+do\s+not\s+name\s+a\s+BYOC\s+location`),
				}},
			})
			if n := len(m.Calls()); n != 1 {
				t.Errorf("%d calls, want one: a 400 is not retried", n)
			}
		})
	}
}
