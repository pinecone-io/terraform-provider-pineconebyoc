package provider_test

import (
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"

	"github.com/pinecone-io/terraform-provider-pineconebyoc/internal/mock"
)

func TestAccEnvironmentLifecycle(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + environment
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy: func(s *terraform.State) error {
			want := []string{mock.AMPDelete, mock.DNSDelete, mock.EnvDelete}
			got := deletes(m)
			// Terraform deletes the two dependents in either order, then the environment in reverse.
			if len(got) != len(want) || got[2] != want[2] || !slices.Contains(got[:2], mock.AMPDelete) || !slices.Contains(got[:2], mock.DNSDelete) {
				return fmt.Errorf("delete order %v, want %v", got, want)
			}
			return noneLive(m)(s)
		},
		Steps: []resource.TestStep{
			{
				Config: config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectKnownValue(envAddr, tfjsonpath.New("api_url"), knownvalue.StringExact(m.URL)),
				}},
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(envAddr, "api_url", m.URL),
					resource.TestCheckResourceAttr(envAddr, "environment_name", "aws-us-east-1-0001.byoc"),
					resource.TestCheckResourceAttr(envAddr, "subdomain", "aws-us-east-1-0001"),
					resource.TestCheckResourceAttr(envAddr, "environment_fqdn", "aws-us-east-1-0001.byoc.pinecone.io"),
					resource.TestCheckResourceAttr(envAddr, "org_name", "Acme Corp"),
					resource.TestCheckNoResourceAttr(envAddr, "domain"),
					resource.TestCheckResourceAttr(dnsAddr, "fqdn", "aws-us-east-1-0001.byoc.pinecone.io"),
					resource.TestCheckResourceAttr(ampAddr, "pinecone_role_arn", "arn:aws:iam::111122223333:role/amp-writer"),
					resource.TestCheckResourceAttr(ampAddr, "amp_region", "us-east-1"),
					allOne(m),
					func(*terraform.State) error {
						want := []string{mock.NameCreate, mock.TokenRequest, mock.EnvCreate}
						if got := m.Routes(); !slices.Equal(got[:len(want)], want) {
							return fmt.Errorf("create order %v, want %v first", got, want)
						}
						if got := m.Delegation("aws-us-east-1-0001"); !slices.Equal(got, []string{"ns-1.example", "ns-2.example"}) {
							return fmt.Errorf("delegated to %v", got)
						}
						if role := m.AMPRole("aws-us-east-1-0001.byoc"); !strings.HasSuffix(role, "pc-amp-ingest-0001") {
							return fmt.Errorf("AMP trusts %q", role)
						}
						return nil
					},
				),
			},
			{
				PreConfig: m.ResetCalls,
				Config:    config,
				PlanOnly:  true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
					noCalls{m},
				}},
			},
		},
	})
}

func TestAccEnvironmentReplacementReplacesWhatTakesItsKey(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: providerBlock(m) + environment},
			{
				Config: providerBlock(m) + strings.Replace(environment, `region = "us-east-1"`, `region = "us-west-2"`, 1),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectResourceAction(envAddr, plancheck.ResourceActionDestroyBeforeCreate),
					plancheck.ExpectResourceAction(dnsAddr, plancheck.ResourceActionDestroyBeforeCreate),
					plancheck.ExpectResourceAction(ampAddr, plancheck.ResourceActionDestroyBeforeCreate),
				}},
				Check: allOne(m),
			},
		},
	})
}

func TestAccEnvironmentCustomerDomain(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{{
			Config: providerBlock(m) + strings.Replace(envOnly, "  issuer_url ", "  domain           = \"example.com\"\n  issuer_url ", 1),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(envAddr, "environment_fqdn", "aws-us-east-1-0001.byoc.example.com"),
				func(*terraform.State) error {
					if body := call(m, mock.EnvCreate).Body; body["domain"] != "example.com" {
						return fmt.Errorf("environment create sent %v", body)
					}
					return nil
				},
			),
		}},
	})
}

func TestAccEnvironmentGoneOutOfBandIsDestroyed(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + envOnly
	var id string
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: func(s *terraform.State) error {
					id = s.RootModule().Resources[envAddr].Primary.ID
					return nil
				},
			},
			{
				PreConfig: func() { m.Remove(id) },
				Config:    config,
				Destroy:   true,
			},
		},
	})
}

func TestAccEnvironmentFailedDeleteResumesWhereItStopped(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + envOnly
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:   func() { m.Fail(mock.EnvDelete, http.StatusInternalServerError) },
				Config:      config,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`DELETE /internal/cpgw/infra/bootstrap/environments/`),
			},
			{
				PreConfig: func() { m.Clear(); m.ResetCalls() },
				Config:    config,
				Destroy:   true,
				Check: func(*terraform.State) error {
					if got, want := m.Routes(), []string{mock.EnvDelete}; !slices.Equal(got, want) {
						return fmt.Errorf("the retry called %v, want %v", got, want)
					}
					return nil
				},
			},
		},
	})
}

func TestAccEnvironmentRegistersInProdByDefault(t *testing.T) {
	clearControlPlaneEnv(t)
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{{
			Config: providerBlock(m) + envOnly,
			Check: resource.ComposeAggregateTestCheckFunc(
				sentGlobalEnv(m, "prod"),
				resource.TestCheckResourceAttr(envAddr, "gcp_project", "production-pinecone"),
			),
		}},
	})
}

func TestAccEnvironmentControlPlaneFromTheEnvironment(t *testing.T) {
	m, factories := setup(t)
	pointAtMock := func() {
		t.Setenv("PINECONE_API_URL", m.URL)
	}
	config := "provider \"pineconebyoc\" {}\n" + clusterLocals(m) + envOnly
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{
				PreConfig: func() {
					pointAtMock()
					t.Setenv("PINECONE_GLOBAL_ENV", "ci")
					t.Setenv("PINECONE_GCP_PROJECT", "example-project")
				},
				Config: config,
				Check: resource.ComposeAggregateTestCheckFunc(
					sentGlobalEnv(m, "ci"),
					resource.TestCheckResourceAttr(envAddr, "api_url", m.URL),
					resource.TestCheckResourceAttr(envAddr, "gcp_project", "example-project"),
				),
			},
			{
				PreConfig: func() { clearControlPlaneEnv(t); m.ResetCalls() },
				Config:    config,
				PlanOnly:  true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
					noCalls{m},
				}},
			},
			// The destroy after the last step has to reach the mock.
			{PreConfig: pointAtMock, Config: config, PlanOnly: true},
		},
	})
}

func TestAccProviderConfigBeatsTheEnvironment(t *testing.T) {
	t.Setenv("PINECONE_API_URL", "https://api.example.invalid")
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{{
			Config: providerBlock(m) + envOnly,
			Check:  resource.TestCheckResourceAttr(envAddr, "api_url", m.URL),
		}},
	})
}

func clearControlPlaneEnv(t *testing.T) {
	for _, v := range []string{"PINECONE_GLOBAL_ENV", "PINECONE_API_URL", "PINECONE_GCP_PROJECT"} {
		t.Setenv(v, "")
	}
}

func call(m *mock.Server, route string) mock.Call {
	for _, c := range m.Calls() {
		if c.Route == route {
			return c
		}
	}
	return mock.Call{}
}

func sentGlobalEnv(m *mock.Server, want string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		for _, route := range []string{mock.NameCreate, mock.EnvCreate} {
			if got := call(m, route).Body["global_env"]; got != want {
				return fmt.Errorf("%s sent global_env %v, want %s", route, got, want)
			}
		}
		return nil
	}
}

func TestAccEnvironmentDeleteRefusesAnotherOrganizationsToken(t *testing.T) {
	m, factories := setup(t)
	config := fmt.Sprintf("provider \"pineconebyoc\" {\n  api_url = %q\n}\n", m.URL) + clusterLocals(m) + envOnly
	tokenFile := os.Getenv("PINECONE_ACCESS_TOKEN_FILE")
	write := func(org string) {
		if err := os.WriteFile(tokenFile, []byte(m.AccessToken(org, time.Now().Add(time.Hour))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: config},
			{
				PreConfig:   func() { write("org-2") },
				Config:      config,
				Destroy:     true,
				ExpectError: regexp.MustCompile(`not the environment's organization "org-1"`),
			},
			{PreConfig: func() { write(mock.Org) }, Config: config},
		},
	})
}

func TestAccEnvironmentProofReachesCreateButNotState(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + envOnly
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{
				Config: config,
				Check: func(s *terraform.State) error {
					body := call(m, mock.EnvCreate).Body
					proofs := m.Cluster.Proofs()
					if len(proofs) != 1 || body["proof"] != proofs[0] || body["issuer"] != mock.Issuer || body["name"] != "aws-us-east-1-0001.byoc" {
						return fmt.Errorf("environment create sent %v, minted %v", body, proofs)
					}
					for addr, rs := range s.RootModule().Resources {
						for k, v := range rs.Primary.Attributes {
							if strings.Contains(v, proofs[0]) || strings.Contains(v, mock.ClusterCredential) || strings.Contains(v, m.Cluster.URL) {
								return fmt.Errorf("%s.%s holds a cluster value", addr, k)
							}
						}
					}
					return nil
				},
			},
			{
				PreConfig: m.ResetCalls,
				Config:    config,
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
					plancheck.ExpectEmptyPlan(),
					noCalls{m},
				}},
			},
		},
	})
}

func TestAccEnvironmentNameIsDrawnOnce(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: providerBlock(m) + strings.SplitAfter(envOnly, "}\n")[0]},
			{
				PreConfig: m.ResetCalls,
				Config:    providerBlock(m) + envOnly,
				Check: resource.ComposeAggregateTestCheckFunc(
					resource.TestCheckResourceAttr(envAddr, "environment_name", "aws-us-east-1-0001.byoc"),
					func(*terraform.State) error {
						if r := m.Routes(); slices.Contains(r, mock.NameCreate) {
							return fmt.Errorf("drew a name again: %v", r)
						}
						return nil
					},
				),
			},
		},
	})
}

func TestAccEnvironmentTakenNameIsNeverRedrawn(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + envOnly
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { m.Take("aws-us-east-1-0001.byoc") },
				Config:      config,
				ExpectError: regexp.MustCompile(`(?s)already taken.*rebuild the infrastructure`),
			},
			{
				Config:      config,
				ExpectError: regexp.MustCompile(`already taken`),
			},
		},
	})
	if n := count(m, mock.NameCreate); n != 1 {
		t.Errorf("drew %d names, want 1", n)
	}
}

func TestAccEnvironmentClusterRefusalStopsBeforeCreate(t *testing.T) {
	m, factories := setup(t)
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{{
			PreConfig:   func() { m.Fail(mock.TokenRequest, http.StatusForbidden) },
			Config:      providerBlock(m) + envOnly,
			ExpectError: regexp.MustCompile(`ask the cluster for a proof`),
		}},
	})
	if n := count(m, mock.TokenRequest); n != 6 {
		t.Errorf("asked the cluster %d times, want 6", n)
	}
	if n := count(m, mock.EnvCreate); n != 0 {
		t.Errorf("created %d environments without a proof", n)
	}
}

func count(m *mock.Server, route string) int {
	n := 0
	for _, c := range m.Calls() {
		if c.Route == route {
			n++
		}
	}
	return n
}

func TestAccEnvironmentCreateRefusesAnotherOrganizationsToken(t *testing.T) {
	m, factories := setup(t)
	config := fmt.Sprintf("provider \"pineconebyoc\" {\n  api_url = %q\n}\n", m.URL) + clusterLocals(m) + envOnly
	tokenFile := os.Getenv("PINECONE_ACCESS_TOKEN_FILE")
	write := func(org string) {
		if err := os.WriteFile(tokenFile, []byte(m.AccessToken(org, time.Now().Add(time.Hour))), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{Config: providerBlock(m) + strings.SplitAfter(envOnly, "}\n")[0]},
			{
				PreConfig:   func() { write("org-2") },
				Config:      config,
				ExpectError: regexp.MustCompile(`not the environment's organization "org-1"`),
			},
			{PreConfig: func() { write(mock.Org) }, Config: config},
		},
	})
	if n := count(m, mock.EnvCreate); n != 1 {
		t.Errorf("%d environment creates, want only the one with org-1's token", n)
	}
}

func TestAccEnvironmentARefusedAnswerIsDeletedOnTheNextApply(t *testing.T) {
	m, factories := setup(t)
	config := providerBlock(m) + envOnly
	resource.Test(t, resource.TestCase{
		ProtoV6ProviderFactories: factories,
		CheckDestroy:             noneLive(m),
		Steps: []resource.TestStep{
			{
				PreConfig:   func() { m.Rename = "aws-us-east-1-ffff.byoc" },
				Config:      config,
				ExpectError: regexp.MustCompile(`named the environment "aws-us-east-1-ffff.byoc"`),
			},
			{
				PreConfig: func() { m.Rename = ""; m.ResetCalls() },
				Config:    config,
				Check: resource.ComposeAggregateTestCheckFunc(
					live(m, map[string]int{"environments": 1}),
					func(*terraform.State) error {
						if got, want := deletes(m), []string{mock.EnvDelete}; !slices.Equal(got, want) {
							return fmt.Errorf("cleanup %v, want %v", got, want)
						}
						return nil
					},
				),
			},
		},
	})
}
