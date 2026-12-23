package github

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/google/go-github/v81/github"
	"github.com/hashicorp/go-cty/cty"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/acctest"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/stretchr/testify/require"
)

func TestAccGithubRepositoryCustomProperties(t *testing.T) {
	randomID := acctest.RandStringFromCharSet(5, acctest.CharSetAlphaNum)

	t.Run("manages custom properties for a repository", func(t *testing.T) {
		config := fmt.Sprintf(`
			# Create organization-level custom properties
			resource "github_organization_custom_property" "environment" {
				name           = "environment_%[1]s"
				value_type     = "single_select"
				required       = false
				description    = "Deployment environment"
				allowed_values = ["production", "staging", "development"]
			}

			resource "github_organization_custom_property" "team" {
				name        = "team_%[1]s"
				value_type  = "string"
				required    = false
				description = "Team responsible"
			}

			# Create test repository
			resource "github_repository" "test" {
				name                                 = "tf-acc-test-%[1]s"
				auto_init                            = true
				ignore_vulnerability_alerts_during_read = true
			}

			# Apply custom properties to repository
			resource "github_repository_custom_properties" "test" {
				depends_on = [
					github_organization_custom_property.environment,
					github_organization_custom_property.team,
				]

				repository_name = github_repository.test.name

				property {
					name  = github_organization_custom_property.environment.name
					value = ["production"]
				}

				property {
					name  = github_organization_custom_property.team.name
					value = ["platform-team"]
				}
			}
		`, randomID)

		check := resource.ComposeTestCheckFunc(
			// Check repository name
			resource.TestCheckResourceAttr("github_repository_custom_properties.test", "repository_name", fmt.Sprintf("tf-acc-test-%s", randomID)),

			// Check we have 2 properties
			resource.TestCheckResourceAttr("github_repository_custom_properties.test", "property.#", "2"),

			// Check properties exist
			resource.TestCheckTypeSetElemNestedAttrs("github_repository_custom_properties.test", "property.*", map[string]string{
				"name": fmt.Sprintf("environment_%s", randomID),
			}),
			resource.TestCheckTypeSetElemNestedAttrs("github_repository_custom_properties.test", "property.*", map[string]string{
				"name": fmt.Sprintf("team_%s", randomID),
			}),
		)

		testCase := func(t *testing.T, mode string) {
			resource.Test(t, resource.TestCase{
				PreCheck:  func() { skipUnlessMode(t, mode) },
				Providers: testAccProviders,
				Steps: []resource.TestStep{
					{
						Config: config,
						Check:  check,
					},
					{
						ResourceName:      "github_repository_custom_properties.test",
						ImportState:       true,
						ImportStateId:     fmt.Sprintf("%s:tf-acc-test-%s", testOrganization, randomID),
						ImportStateVerify: true,
					},
				},
			})
		}

		t.Run("with an anonymous account", func(t *testing.T) {
			t.Skip("anonymous account not supported for this operation")
		})

		t.Run("with an individual account", func(t *testing.T) {
			t.Skip("individual account not supported for this operation")
		})

		t.Run("with an organization account", func(t *testing.T) {
			testCase(t, organization)
		})
	})
}

func TestResourceGithubRepositoryCustomPropertiesImportRejectsOtherOwner(t *testing.T) {
	d := resourceGithubRepositoryCustomProperties().TestResourceData()
	d.SetId("org-a:repo")

	_, err := resourceGithubRepositoryCustomPropertiesImport(context.Background(), d, &Owner{name: "org-b"})
	if err == nil {
		t.Fatal("expected an error when the import owner differs from the provider owner")
	}
	if !strings.Contains(err.Error(), `import owner "org-a" must match the configured GitHub owner "org-b"`) {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestResourceGithubRepositoryCustomPropertiesPlanScope(t *testing.T) {
	for _, tc := range []struct {
		name          string
		propertyNames []cty.Value
		wantError     string
	}{
		{
			name:          "reject a configured property missing from the scope",
			propertyNames: []cty.Value{cty.StringVal("team")},
			wantError:     `property "team" must be included in managed_property_names`,
		},
		{
			name:          "defer validation when the property name is unknown",
			propertyNames: []cty.Value{cty.UnknownVal(cty.String)},
		},
		{
			name:          "reject a known out-of-scope name alongside an unknown name",
			propertyNames: []cty.Value{cty.UnknownVal(cty.String), cty.StringVal("team")},
			wantError:     `property "team" must be included in managed_property_names`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := resourceGithubRepositoryCustomProperties()
			properties := make([]cty.Value, 0, len(tc.propertyNames))
			for _, name := range tc.propertyNames {
				properties = append(properties, cty.ObjectVal(map[string]cty.Value{
					"name":  name,
					"value": cty.SetVal([]cty.Value{cty.StringVal("platform")}),
				}))
			}
			rawConfig := cty.ObjectVal(map[string]cty.Value{
				"repository_name":        cty.StringVal("repo"),
				"managed_property_names": cty.SetVal([]cty.Value{cty.StringVal("environment")}),
				"property":               cty.SetVal(properties),
			})
			config := terraform.NewResourceConfigShimmed(rawConfig, resource.CoreConfigSchema())
			priorState := &terraform.InstanceState{RawConfig: rawConfig}

			diff, err := resource.Diff(context.Background(), priorState, config, nil)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, diff)
		})
	}
}

func TestResourceGithubRepositoryCustomPropertiesRemove(t *testing.T) {
	for _, tc := range []struct {
		name       string
		priorScope []any
		scope      []any
		destroy    bool
		retry      bool
		want       string
	}{
		{
			name:  "unset an owned override and preserve imported Flux property",
			scope: []any{"team", "sonar-scan-enabled"},
			want:  `{"team":"new-team","sonar-scan-enabled":null}`,
		},
		{
			name:       "release a key by removing it from the scope",
			priorScope: []any{"team", "sonar-scan-enabled"},
			scope:      []any{"team"},
			want:       `{"team":"new-team"}`,
		},
		{
			name: "preserve legacy update behavior without a scope",
			want: `{"team":"new-team"}`,
		},
		{
			name:       "destroy clears only the last owned key",
			priorScope: []any{"sonar-scan-enabled"},
			destroy:    true,
			want:       `{"sonar-scan-enabled":null}`,
		},
		{
			name:  "retry retains removed keys in state after a failed PATCH",
			scope: []any{"team", "sonar-scan-enabled"},
			retry: true,
			want:  `{"team":"new-team","sonar-scan-enabled":null}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var patch map[string]json.RawMessage
			rejectPatch := tc.retry
			mux := http.NewServeMux()
			mux.HandleFunc("GET /orgs/org/properties/schema", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[{"property_name":"team","value_type":"string"},{"property_name":"sonar-scan-enabled","value_type":"true_false"}]`)
			})
			mux.HandleFunc("GET /repos/org/repo/properties/values", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `[{"property_name":"team","value":"new-team"},{"property_name":"sonar-scan-enabled","value":"false"},{"property_name":"gitops-promotion-class","value":"gold"}]`)
			})
			mux.HandleFunc("PATCH /repos/org/repo/properties/values", func(w http.ResponseWriter, r *http.Request) {
				if rejectPatch {
					http.Error(w, "rejected test PATCH", http.StatusBadRequest)
					return
				}
				var body struct {
					Properties []struct {
						Name  string          `json:"property_name"`
						Value json.RawMessage `json:"value"`
					} `json:"properties"`
				}
				if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				patch = make(map[string]json.RawMessage)
				for _, property := range body.Properties {
					if _, exists := patch[property.Name]; exists {
						http.Error(w, "duplicate property name", http.StatusBadRequest)
						return
					}
					patch[property.Name] = property.Value
				}
				w.WriteHeader(http.StatusNoContent)
			})
			client := github.NewClient(&http.Client{Transport: localRoundTripper{handler: mux}})
			owner := &Owner{name: "org", v3client: client, cpCache: &customPropertiesCache{}}
			ctx := context.Background()
			resource := resourceGithubRepositoryCustomProperties()
			data := resource.TestResourceData()
			data.SetId("org:repo")
			imported, err := resource.Importer.StateContext(ctx, data, owner)
			require.NoError(t, err)
			if tc.priorScope != nil {
				require.NoError(t, imported[0].Set("managed_property_names", tc.priorScope))
			}
			state := imported[0].State()
			require.Equal(t, "3", state.Attributes["property.#"])

			config := map[string]any{
				"repository_name": "repo",
				"property": []any{map[string]any{
					"name": "team", "value": []any{"new-team"},
				}},
			}
			if tc.scope != nil {
				config["managed_property_names"] = tc.scope
			}
			diff := &terraform.InstanceDiff{Destroy: true}
			if !tc.destroy {
				diff, err = resource.Diff(ctx, state, terraform.NewResourceConfigRaw(config), owner)
				require.NoError(t, err)
				require.NotNil(t, diff)
			}
			if tc.retry {
				retained, diags := resource.Apply(ctx, state, diff, owner)
				require.True(t, diags.HasError())
				require.Equal(t, state.Attributes, retained.Attributes)
				rejectPatch = false
				state = retained
			}
			state, diags := resource.Apply(ctx, state, diff, owner)
			require.False(t, diags.HasError(), "%+v", diags)
			if tc.destroy {
				require.Nil(t, state)
			} else {
				require.Equal(t, "1", state.Attributes["property.#"])
			}
			got, err := json.Marshal(patch)
			require.NoError(t, err)
			require.JSONEq(t, tc.want, string(got))
		})
	}
}
