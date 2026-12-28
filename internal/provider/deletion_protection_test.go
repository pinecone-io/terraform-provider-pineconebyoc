package provider_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/mock"
)

// protected puts a stand-in cluster under the environment, whose replacement leaves issuer_url unknown at plan.
func protected(m *mock.Server, on bool, clusterVersion string) string {
	config := strings.Replace(environment, "local.issuer_url", "terraform_data.cluster.output", 1)
	config = strings.Replace(config, unprotected, fmt.Sprintf("  deletion_protection = %t\n", on), 1)
	return providerBlock(m) + fmt.Sprintf("resource \"terraform_data\" \"cluster\" {\n  input            = local.issuer_url\n  triggers_replace = %q\n}\n", clusterVersion) + config
}

func TestAccEnvironmentDeletionProtectionRefusesBeforeAnythingIsDeleted(t *testing.T) {
	refused := regexp.MustCompile(`deletion_protection is on`)
	cases := map[string]func(m *mock.Server) resource.TestStep{
		"destroy": func(m *mock.Server) resource.TestStep {
			return resource.TestStep{Config: protected(m, true, "1"), Destroy: true}
		},
		"a changed argument": func(m *mock.Server) resource.TestStep {
			return resource.TestStep{Config: strings.Replace(protected(m, true, "1"), `region = "us-east-1"`, `region = "us-west-2"`, 1)}
		},
		"a replaced cluster": func(m *mock.Server) resource.TestStep {
			return resource.TestStep{Config: protected(m, true, "2")}
		},
		"the public endpoint switched": func(m *mock.Server) resource.TestStep {
			return resource.TestStep{Config: strings.Replace(protected(m, true, "1"), "  deletion_protection", "  is_public_endpoint_enabled = false\n  deletion_protection", 1)}
		},
		"protection off but not applied before a destroy": func(m *mock.Server) resource.TestStep {
			return resource.TestStep{Config: protected(m, false, "1"), Destroy: true}
		},
		"removed from the configuration": func(m *mock.Server) resource.TestStep {
			return resource.TestStep{Config: providerBlock(m)}
		},
	}
	for name, step := range cases {
		t.Run(name, func(t *testing.T) {
			m, factories := setup(t)
			refusal := step(m)
			refusal.ExpectError = refused
			refusal.PreConfig = m.ResetCalls
			resource.Test(t, resource.TestCase{
				ProtoV6ProviderFactories: factories,
				CheckDestroy:             noneLive(m),
				Steps: []resource.TestStep{
					{Config: protected(m, true, "1"), Check: allOne(m)},
					refusal,
					{
						PreConfig: func() {
							if got := deletes(m); len(got) != 0 {
								t.Errorf("deleted before the refusal: %v", got)
							}
						},
						Config: protected(m, false, "1"),
					},
				},
			})
		})
	}
}

func TestAccEnvironmentIsReplacedWhenTheSameApplyTurnsProtectionOff(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: protected(m, true, "1")},
			{Config: protected(m, false, "1"), Taint: []string{"terraform_data.cluster"}, Check: allOne(m)},
			{Config: protected(m, true, "1"), Check: resource.TestCheckResourceAttr(envAddr, "deletion_protection", "true")},
			{Config: protected(m, false, "2"), Check: allOne(m)},
		},
	})
}

func TestAccEnvironmentIsProtectedWhenTheArgumentIsOmitted(t *testing.T) {
	m, factories := setup(t)
	omitted := providerBlock(m) + strings.Replace(envOnly, unprotected, "", 1)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: omitted, Check: resource.TestCheckResourceAttr(envAddr, "deletion_protection", "true")},
			{Config: omitted, Destroy: true, ExpectError: regexp.MustCompile(`set\s+deletion_protection = false, apply, then destroy`)},
			{Config: providerBlock(m) + envOnly, Check: live(m, map[string]int{"environments": 1})},
		},
	})
}

func TestAccEnvironmentHalfCreatedIsNotProtected(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { m.Rename = "aws-us-east-1-ffff.byoc" },
				Config:      protected(m, true, "1"),
				ExpectError: regexp.MustCompile(`named the environment`),
			},
			{
				PreConfig: func() { m.Rename = "" },
				Config:    protected(m, true, "1"),
				Check:     allOne(m),
			},
			{Config: protected(m, false, "1")},
		},
	})
}

func TestAccEnvironmentTaintedItselfIsNotDeleted(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: protected(m, true, "1")},
			{
				PreConfig:   m.ResetCalls,
				Config:      protected(m, true, "1"),
				Taint:       []string{envAddr},
				ExpectError: regexp.MustCompile(`The environment wasn't deleted`),
			},
			{
				PreConfig: func() {
					if slices.Contains(deletes(m), mock.EnvDelete) {
						t.Error("the protected environment was deleted")
					}
				},
				Config: protected(m, false, "1"),
				Check:  allOne(m),
			},
		},
	})
}
