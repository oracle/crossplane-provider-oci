/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 * http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package config

import (
	"context"
	"encoding/json"
	"github.com/crossplane/upjet/v2/pkg/resource"
	clustergg "github.com/oracle/provider-oci/apis/cluster/goldengate/v1alpha1"
	namespacedgg "github.com/oracle/provider-oci/apis/namespaced/goldengate/v1alpha1"
	"reflect"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/registry"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

func TestRemoveStaleExampleField(t *testing.T) {
	const field = "initial_fault_domain_host_distribution"
	metadata, err := registry.NewProviderMetadataFromFile([]byte(`
resources:
  oci_ocvp_cluster:
    examples:
      - name: test_cluster
        manifest: '{"initial_fault_domain_host_distribution":"UNIFORM","display_name":"test"}'
        references:
          initial_fault_domain_host_distribution: var.distribution
`))
	if err != nil {
		t.Fatal(err)
	}
	resource := &ujconfig.Resource{
		TerraformResource: &schema.Resource{Schema: map[string]*schema.Schema{field: {Type: schema.TypeString}}},
		MetaResource:      metadata.Resources["oci_ocvp_cluster"],
	}
	example := &resource.MetaResource.Examples[0]
	removeStaleExampleField(resource, field)
	if _, ok := example.Paved.UnstructuredContent()[field]; !ok {
		t.Fatal("supported example field was removed")
	}

	delete(resource.TerraformResource.Schema, field)
	removeStaleExampleField(resource, field)
	if _, ok := example.Paved.UnstructuredContent()[field]; ok {
		t.Fatal("stale example field was retained")
	}
	if _, ok := example.References[field]; ok {
		t.Fatal("stale example reference was retained")
	}
	if example.Manifest != `{"display_name":"test"}` {
		t.Fatalf("manifest = %s, want only the display name", example.Manifest)
	}
}

func TestGenerationPreservesExistingReferencesAndSecretSelector(t *testing.T) {
	const extractID = "github.com/crossplane/upjet/v2/pkg/resource.ExtractResourceID()"
	const passwordSecretID = "tls_certificate_key_file_password_secret_id"
	references := []struct{ resource, field, target string }{
		{"oci_dns_resolver", "resolver_id", "oci_dns_resolver"},
		{"oci_dns_resolver_endpoint", "resolver_id", "oci_dns_resolver"},
		{"oci_dns_rrset", "view_id", "oci_dns_view"},
		{"oci_opensearch_opensearch_cluster", "remote_reindex_trust_config.remote_sources.ca_bundle_id", "oci_certificates_management_ca_bundle"},
		{"oci_opensearch_opensearch_cluster", "remote_reindex_trust_config.remote_sources.certificate_id", "oci_certificates_management_ca_bundle"},
	}
	for _, scope := range []struct {
		name     string
		provider func() *ujconfig.Provider
	}{
		{"cluster", GetProviderForGeneration},
		{"namespaced", GetProviderNamespacedForGeneration},
	} {
		t.Run(scope.name, func(t *testing.T) {
			resources := scope.provider().Resources

			child := resources[childTenancyResource]
			if _, ok := child.References["compartment_id"]; ok {
				t.Error("ChildTenancy compartment_id must not resolve to a Compartment")
			}
			if child.References["policy_name"].TerraformName != "oci_identity_policy" {
				t.Error("generation lost the ChildTenancy policy_name reference")
			}
			for _, example := range child.MetaResource.Examples {
				const parent = "${var.parent_tenancy_ocid}"
				if got, err := example.Paved.GetString("compartment_id"); err != nil || got != parent {
					t.Errorf("%s compartment_id = %q, %v, want %q", example.Name, got, err, parent)
				}
			}

			instanceConfig := resources["oci_core_instance_configuration"]
			if got := instanceConfig.References["instance_details.launch_details.compartment_id"].TerraformName; got != "oci_identity_compartment" {
				t.Errorf("InstanceConfiguration launch compartment reference = %q, want oci_identity_compartment", got)
			}

			instancePool := resources["oci_core_instance_pool"]
			example := instancePool.MetaResource.Examples[0]
			const statement = "override_policy[0].override_statements[0]"
			if _, err := example.Paved.GetValue(statement + ".name"); !fieldpath.IsNotFound(err) {
				t.Errorf("InstancePool statement name lookup = %v, want field absent", err)
			}
			if _, err := example.Paved.GetString(statement + ".override_options[0].name"); err != nil {
				t.Errorf("InstancePool override option name was removed: %v", err)
			}
			for _, want := range references {
				resource := resources[want.resource]
				if resource == nil {
					t.Errorf("generation is missing %s", want.resource)
					continue
				}
				got := resource.References[want.field]
				if got.TerraformName != want.target || got.Extractor != extractID {
					t.Errorf("%s.%s target/extractor = %q/%q, want %q/%q",
						want.resource, want.field, got.TerraformName, got.Extractor, want.target, extractID)
				}
			}

			connection := resources["oci_golden_gate_connection"]
			if connection == nil {
				t.Fatal("generation is missing oci_golden_gate_connection")
			}
			field := connection.TerraformResource.Schema[passwordSecretID]
			if field == nil || !field.Sensitive {
				t.Errorf("generation must treat %s as sensitive to preserve its Secret selector", passwordSecretID)
			}
		})
	}
}

func TestApplyTerraformJSONGenerationSchemasPreservesCompleteShape(t *testing.T) {
	const resourceName = "test_resource"
	baseline := &schema.Resource{Schema: map[string]*schema.Schema{
		"count": {
			Type:        schema.TypeFloat,
			Optional:    true,
			Description: "JSON number",
		},
		"metadata": {
			Type:     schema.TypeMap,
			Required: true,
			Elem: &schema.Schema{
				Type: schema.TypeString,
			},
		},
		"nested": {
			Type:     schema.TypeList,
			Computed: true,
			MaxItems: 1,
			Elem: &schema.Resource{Schema: map[string]*schema.Schema{
				"secret": {
					Type:      schema.TypeString,
					Sensitive: true,
					Computed:  true,
				},
			}},
		},
	}}
	live := &schema.Resource{
		Schema: map[string]*schema.Schema{
			"count": {
				Type:     schema.TypeInt,
				Required: true,
			},
			"metadata": {
				Type: schema.TypeMap,
				Elem: schema.TypeString,
			},
			"nested": {
				Type:     schema.TypeList,
				Optional: true,
				Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"different": {
						Type: schema.TypeBool,
					},
				}},
			},
			"sdk_only": {
				Type:     schema.TypeString,
				Optional: true,
			},
		},
		CreateContext: func(_ context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
			return nil
		},
	}
	provider := &schema.Provider{ResourcesMap: map[string]*schema.Resource{
		resourceName: live,
	}}

	applyGenerationResourceSchemas(provider, map[string]*schema.Resource{
		resourceName: baseline,
	})

	if !reflect.DeepEqual(live.Schema, baseline.Schema) {
		t.Fatal("generation schema differs from Terraform JSON baseline")
	}
	if live.CreateContext == nil {
		t.Fatal("resource operation callbacks were not preserved")
	}
	live.Schema["count"].Description = "changed"
	if baseline.Schema["count"].Description == "changed" {
		t.Fatal("generation schema shares nested pointers with the Terraform JSON baseline")
	}
}

func TestCloneGenerationSchemaPreservesAllSchemaProperties(t *testing.T) {
	source := &schema.Schema{
		Type:          schema.TypeList,
		Optional:      true,
		Computed:      true,
		Sensitive:     true,
		ForceNew:      true,
		MinItems:      1,
		MaxItems:      2,
		Description:   "complete shape",
		ComputedWhen:  []string{"computed"},
		ConflictsWith: []string{"other"},
		ExactlyOneOf:  []string{"one"},
		AtLeastOneOf:  []string{"some"},
		RequiredWith:  []string{"required"},
		Elem: &schema.Resource{Schema: map[string]*schema.Schema{
			"value": {
				Type:     schema.TypeString,
				Required: true,
			},
		}},
	}

	cloned := cloneGenerationSchema(source)
	if !reflect.DeepEqual(cloned, source) {
		t.Fatal("cloned schema does not preserve the complete source shape")
	}
	cloned.Elem.(*schema.Resource).Schema["value"].Description = "changed"
	if source.Elem.(*schema.Resource).Schema["value"].Description == "changed" {
		t.Fatal("cloned nested resource shares schema pointers with source")
	}
	cloned.ConflictsWith[0] = "changed"
	if source.ConflictsWith[0] == "changed" {
		t.Fatal("cloned schema shares validation slices with source")
	}
}

func TestGoldenGateArtifactCredentials(t *testing.T) {
	for _, scope := range []struct {
		name       string
		provider   func() *ujconfig.Provider
		connection func() resource.Terraformed
	}{
		{"cluster", GetProviderForGeneration, func() resource.Terraformed { return &clustergg.Connection{} }},
		{"namespaced", GetProviderNamespacedForGeneration, func() resource.Terraformed { return &namespacedgg.Connection{} }},
	} {
		t.Run(scope.name, func(t *testing.T) {
			cfg := scope.provider().Resources["oci_golden_gate_connection"]
			if !ujconfig.GetSchema(cfg.TerraformResource, "artifact_location.account_key").Sensitive {
				t.Fatal("artifact account key is not sensitive")
			}
			for _, path := range []string{"artifact_location.configuration.access_key_id", "warehouse_storage.access_key_id"} {
				if _, ok := cfg.References[path]; ok {
					t.Fatalf("Object Storage access key %s still has a generated reference", path)
				}
			}
			for _, example := range cfg.MetaResource.Examples {
				paths, err := example.Paved.ExpandWildcards("artifact_location[*].configuration[*].access_key_id")
				if err != nil {
					t.Fatal(err)
				}
				for _, path := range paths {
					value, err := example.Paved.GetString(path)
					if err != nil || value != "${var.object_storage_access_key_id}" {
						t.Fatalf("access key example = %q, %v", value, err)
					}
				}
			}
			tr := scope.connection()
			const path = "artifact_location[*].account_key"
			if tr.GetConnectionDetailsMapping()[path] != "artifactLocation[*].accountKeySecretRef" {
				t.Fatalf("missing Secret input mapping: %v", tr.GetConnectionDetailsMapping()[path])
			}
			const secret = "azure-storage-key-test-sentinel"
			observation := map[string]any{"artifact_location": []any{map[string]any{"location_type": "AZURE_DATE_LAKE_STORAGE", "account_key": secret}}}
			if _, err := resource.GetConnectionDetails(observation, tr, cfg); err != nil {
				t.Fatal(err)
			}
			if err := tr.SetObservation(observation); err != nil {
				t.Fatal(err)
			}
			data, err := json.Marshal(tr)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), secret) || strings.Contains(string(data), `"accountKey":`) {
				t.Fatalf("secret present in generated managed resource: %s", data)
			}
		})
	}
}
