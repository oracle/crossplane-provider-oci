package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/google/cel-go/cel"
	yamlutil "k8s.io/apimachinery/pkg/util/yaml"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"
)

func TestGeneratedChildTenancyRetention(t *testing.T) {
	for _, tc := range []struct {
		group  string
		legacy bool
	}{
		{group: "tenantmanagercontrolplane.oci.upbound.io", legacy: true},
		{group: "tenantmanagercontrolplane.oci.m.upbound.io"},
	} {
		t.Run(tc.group, func(t *testing.T) {
			data, err := os.ReadFile(filepath.Join("..", "..", "package", "crds", tc.group+"_childtenancies.yaml"))
			if err != nil {
				t.Fatal(err)
			}
			var crd apiextensionsv1.CustomResourceDefinition
			if err := yaml.Unmarshal(data, &crd); err != nil {
				t.Fatal(err)
			}
			for _, version := range crd.Spec.Versions {
				schema := version.Schema.OpenAPIV3Schema.Properties["spec"]
				policies := schema.Properties["managementPolicies"]
				var management []string
				if err := json.Unmarshal(policies.Default.Raw, &management); err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(management, []string{"Observe", "Create"}) {
					t.Errorf("managementPolicies = %v, want [Observe Create]", management)
				}

				for _, action := range []string{"Delete", "*"} {
					actions := policies.Items.Schema.Enum
					if slices.ContainsFunc(actions, func(value apiextensionsv1.JSON) bool {
						return string(value.Raw) == strconv.Quote(action)
					}) {
						t.Errorf("allowed management action %q", action)
					}
				}
				if tc.legacy {
					policy := schema.Properties["deletionPolicy"]
					want := strconv.Quote("Orphan")
					if string(policy.Default.Raw) != want {
						t.Errorf("deletionPolicy default = %s, want %s", policy.Default.Raw, want)
					}
					if len(policy.Enum) != 1 || string(policy.Enum[0].Raw) != want {
						t.Errorf("deletionPolicy enum = %v, want only Orphan", policy.Enum)
					}
				}
			}
		})
	}
}

func TestGenerateServiceControllerSetupPackages(t *testing.T) {
	root := t.TempDir()
	content := []byte("package controller\n")
	for _, scope := range []string{"cluster", "namespaced"} {
		controllerRoot := filepath.Join(root, "internal", "controller", scope)
		if err := os.MkdirAll(filepath.Join(controllerRoot, "identity"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(controllerRoot, "zz_identity_setup.go"), content, 0o644); err != nil {
			t.Fatal(err)
		}
		// Config intentionally has no service-specific target. Monolith's
		// target is created by the generator because it aggregates all services.
		for _, service := range []string{"config", "monolith"} {
			if err := os.WriteFile(filepath.Join(controllerRoot, "zz_"+service+"_setup.go"), content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := generateServiceControllerSetupPackages(root); err != nil {
		t.Fatalf("generateServiceControllerSetupPackages() error = %v", err)
	}
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, service := range []string{"identity", "monolith"} {
			got, err := os.ReadFile(filepath.Join(root, "internal", "controller", scope, service, "zz_setup.go"))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(content) {
				t.Fatalf("generated %s/%s setup = %q, want %q", scope, service, got, content)
			}
		}
	}
}

func TestGenerateServiceControllerSetupPackagesRejectsMissingServiceDirectory(t *testing.T) {
	root := t.TempDir()
	for _, scope := range []string{"cluster", "namespaced"} {
		controllerRoot := filepath.Join(root, "internal", "controller", scope)
		if err := os.MkdirAll(controllerRoot, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(controllerRoot, "zz_identity_setup.go"), []byte("package controller\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if err := generateServiceControllerSetupPackages(root); err == nil {
		t.Fatal("generateServiceControllerSetupPackages() error = nil, want missing service directory error")
	}
}

func TestAPIPackageForGroup(t *testing.T) {
	tests := map[string]struct {
		group string
		want  apiPackage
	}{
		"cluster": {
			group: "identity.oci.upbound.io",
			want:  apiPackage{scope: "cluster", service: "identity", version: "v1alpha1"},
		},
		"namespaced": {
			group: "identity.oci.m.upbound.io",
			want:  apiPackage{scope: "namespaced", service: "identity", version: "v1alpha1"},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := apiPackageForGroup(tt.group, "v1alpha1")
			if err != nil {
				t.Fatalf("apiPackageForGroup() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("apiPackageForGroup() = %#v, want %#v", got, tt.want)
			}
		})
	}
	if _, err := apiPackageForGroup("example.com", "v1alpha1"); err == nil {
		t.Fatal("apiPackageForGroup() error = nil, want unsupported group error")
	}
}

func TestWriteServiceAPIScheme(t *testing.T) {
	root := t.TempDir()
	packages := map[apiPackage]struct{}{
		{scope: "cluster", service: "identity", version: "v1alpha1"}: {},
		{scope: "namespaced", version: "v1beta1"}:                    {},
	}
	for pkg := range packages {
		dir := filepath.Join(root, "apis", pkg.scope)
		if pkg.service != "" {
			dir = filepath.Join(dir, pkg.service)
		}
		if err := os.MkdirAll(filepath.Join(dir, pkg.version), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := writeServiceAPIScheme(root, "identity", packages); err != nil {
		t.Fatalf("writeServiceAPIScheme() error = %v", err)
	}
	content, err := os.ReadFile(filepath.Join(root, "internal", "apis", "runtime", "identity", "zz_scheme.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"apis/cluster/identity/v1alpha1",
		"apis/namespaced/v1beta1",
		"SchemeBuilder.AddToScheme",
	} {
		if !strings.Contains(string(content), want) {
			t.Errorf("generated scheme does not contain %q", want)
		}
	}
}

// The subprocess exercises the same advisory-lock entry point as the CLI.

func TestDNSExamplesPreserveDocuments(t *testing.T) {
	root := t.TempDir()
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, kind := range []string{"resolver", "resolverendpoint"} {
			path := filepath.Join(root, "examples-generated", scope, "dns", "v1alpha1", kind+".yaml")
			if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
				t.Fatal(err)
			}
			input := ""
			for _, name := range []string{"first", "second"} {
				input += "---\napiVersion: example/v1\nkind: Resolver\nmetadata:\n  name: " + name + "\nspec:\n  forProvider:\n    resolverIdSelector: {}\n"
			}
			input += "---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: supporting-secret\nstringData:\n  example: unchanged\n"
			if err := os.WriteFile(path, []byte(input), 0644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := configureDNSExamples(root); err != nil {
		t.Fatal(err)
	}
	for _, scope := range []string{"cluster", "namespaced"} {
		for _, kind := range []string{"resolver", "resolverendpoint"} {
			b, err := os.ReadFile(filepath.Join(root, "examples-generated", scope, "dns", "v1alpha1", kind+".yaml"))
			if err != nil {
				t.Fatal(err)
			}
			decoder := yamlutil.NewYAMLOrJSONDecoder(bytes.NewReader(b), 4096)
			for _, name := range []string{"first", "second"} {
				var doc map[string]any
				if err := decoder.Decode(&doc); err != nil {
					t.Fatal(err)
				}
				if doc["metadata"].(map[string]any)["name"] != name {
					t.Fatal("lost document order")
				}
				params := doc["spec"].(map[string]any)["forProvider"].(map[string]any)
				if _, ok := params["resolverIdSelector"]; ok {
					t.Fatal("selector retained")
				}
				if params["resolverId"] != "${var.existing_vcn_resolver_ocid}" {
					t.Fatal("missing literal resolver")
				}
			}
			var supporting map[string]any
			if err := decoder.Decode(&supporting); err != nil {
				t.Fatal(err)
			}
			if supporting["kind"] != "Secret" || supporting["stringData"].(map[string]any)["example"] != "unchanged" {
				t.Fatalf("changed supporting document: %#v", supporting)
			}
			if _, exists := supporting["spec"]; exists {
				t.Fatal("DNS fields were added to a supporting document")
			}
			var extra map[string]any
			if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
				t.Fatalf("unexpected document: %v", err)
			}
		}
	}
}

func TestChildTenancyCreationPolicyValidation(t *testing.T) {
	env, err := cel.NewEnv(cel.Variable("self", cel.DynType))
	if err != nil {
		t.Fatal(err)
	}
	for _, group := range []string{"oci", "oci.m"} {
		b, err := os.ReadFile("../../package/crds/tenantmanagercontrolplane." + group + ".upbound.io_childtenancies.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var crd apiextensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal(b, &crd); err != nil {
			t.Fatal(err)
		}
		for _, version := range crd.Spec.Versions {
			for _, policy := range []string{"Create", "MustCreate", "Orphan", "Observe"} {
				for _, present := range []bool{false, true} {
					params := map[string]any{}
					if present {
						for _, name := range []string{"adminEmail", "compartmentId", "homeRegion", "tenancyName"} {
							params[name] = "example"
						}
					}
					for _, rule := range version.Schema.OpenAPIV3Schema.Properties["spec"].XValidations {
						ast, issues := env.Compile(rule.Rule)
						if issues.Err() != nil {
							t.Fatal(issues.Err())
						}
						program, err := env.Program(ast)
						if err != nil {
							t.Fatal(err)
						}
						result, _, err := program.Eval(map[string]any{"self": map[string]any{"managementPolicies": []string{policy}, "forProvider": params}})
						if err != nil {
							t.Fatal(err)
						}
						want := present || policy == "Observe"
						if result.Value() != want {
							t.Errorf("%s policy=%s present=%v rule=%s result=%v", group, policy, present, rule.Rule, result)
						}
					}
				}
			}
		}
	}
}
