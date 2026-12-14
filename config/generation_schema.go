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
	"fmt"
	"strings"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/crossplane/upjet/v2/pkg/registry"
	conversiontfjson "github.com/crossplane/upjet/v2/pkg/types/conversion/tfjson"
	tfjson "github.com/hashicorp/terraform-json"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

const childTenancyResource = "oci_tenantmanagercontrolplane_child_tenancy"

// configureGenerationMetadata repairs upstream documentation and credential examples.
func configureGenerationMetadata(pc *ujconfig.Provider) {
	connection := pc.Resources["oci_golden_gate_connection"]
	connection.MetaResource.ArgumentDocs["artifact_location.configuration.access_key_id"] = "- (Optional) (Updatable) The customer access-key identifier used for OCI Object Storage secret-key authentication. Supply the access-key identifier from the customer secret key credentials."
	connection.MetaResource.ArgumentDocs["warehouse_storage.access_key_id"] = connection.MetaResource.ArgumentDocs["artifact_location.configuration.access_key_id"]
	for i := range connection.MetaResource.Examples {
		example := &connection.MetaResource.Examples[i]
		for _, path := range []string{"artifact_location[*].configuration[*].access_key_id", "warehouse_storage[*].access_key_id"} {
			paths, err := example.Paved.ExpandWildcards(path)
			if err != nil {
				panic(err)
			}
			for _, expanded := range paths {
				if err := example.Paved.SetString(expanded, "${var.object_storage_access_key_id}"); err != nil {
					panic(err)
				}
			}
			delete(example.References, strings.ReplaceAll(path, "[*]", ""))
		}
		// The example uses a Kubernetes Secret for the Azure key.
		paths, err := example.Paved.ExpandWildcards("artifact_location[*].account_key_secret_id")
		if err != nil {
			panic(err)
		}
		for _, path := range paths {
			if err := example.Paved.DeleteField(path); err != nil {
				panic(err)
			}
		}
		delete(example.References, "artifact_location.account_key_secret_id")
		saveExampleManifest(connection.Name, example)
	}
}

func configureChildTenancyParent(pc *ujconfig.Provider) {
	pc.AddResourceConfigurator(childTenancyResource, func(r *ujconfig.Resource) {
		// OCI expects the parent tenancy OCID, although Terraform calls this compartment_id.
		const field = "compartment_id"
		delete(r.References, field)
		if r.MetaResource == nil {
			return
		}
		for i := range r.MetaResource.Examples {
			example := &r.MetaResource.Examples[i]
			example.Paved.UnstructuredContent()[field] = "${var.parent_tenancy_ocid}"
			delete(example.References, field)
			saveExampleManifest(r.Name, example)
		}
	})
}

func saveExampleManifest(resourceName string, example *registry.ResourceExample) {
	manifest, err := example.Paved.MarshalJSON()
	if err != nil {
		panic(fmt.Errorf("cannot encode example %q for %s: %w", example.Name, resourceName, err))
	}
	example.Manifest = string(manifest)
}

// applyTerraformJSONGenerationSchemas preserves the public API and CRD schema
// while Upjet generates SDKv2 no-fork controllers. Upjet normally replaces its
// Terraform JSON-derived resource schemas with the live SDKv2 schemas for
// SDK-routed resources. The two representations differ in API-shaping details,
// including number and map types, field modes, sensitive fields, and nested
// field membership.
//
// This function must only receive a fresh provider instance used by the
// generator. Runtime provider instances must retain their native SDKv2 schemas.
// Resource operation callbacks and other runtime behavior remain on each live
// SDKv2 resource; only the schema used by Upjet's generation pipeline is
// replaced.
func applyTerraformJSONGenerationSchemas(provider *schema.Provider, rawProviderSchema []byte) {
	if provider == nil {
		panic("cannot apply Terraform JSON generation schemas to a nil provider")
	}

	applyGenerationResourceSchemas(provider, terraformJSONResourceMap(rawProviderSchema))
}

func applyGenerationResourceSchemas(provider *schema.Provider, generationResources map[string]*schema.Resource) {
	for name, generationResource := range generationResources {
		sdkResource := provider.ResourcesMap[name]
		if sdkResource == nil || generationResource == nil {
			continue
		}
		sdkResource.Schema = cloneGenerationSchemaMap(generationResource.Schema)
	}
}

func terraformJSONResourceMap(rawProviderSchema []byte) map[string]*schema.Resource {
	providerSchemas := tfjson.ProviderSchemas{}
	if err := providerSchemas.UnmarshalJSON(rawProviderSchema); err != nil {
		panic(fmt.Sprintf("cannot parse Terraform JSON generation schema: %v", err))
	}
	if len(providerSchemas.Schemas) != 1 {
		panic(fmt.Sprintf("expected one Terraform provider generation schema, got %d", len(providerSchemas.Schemas)))
	}
	for _, provider := range providerSchemas.Schemas {
		return conversiontfjson.GetV2ResourceMap(provider.ResourceSchemas)
	}
	return nil
}

func cloneGenerationSchemaMap(source map[string]*schema.Schema) map[string]*schema.Schema {
	if source == nil {
		return nil
	}
	result := make(map[string]*schema.Schema, len(source))
	for name, field := range source {
		result[name] = cloneGenerationSchema(field)
	}
	return result
}

func cloneGenerationSchema(source *schema.Schema) *schema.Schema {
	if source == nil {
		return nil
	}
	result := *source
	result.ComputedWhen = append([]string(nil), source.ComputedWhen...)
	result.ConflictsWith = append([]string(nil), source.ConflictsWith...)
	result.ExactlyOneOf = append([]string(nil), source.ExactlyOneOf...)
	result.AtLeastOneOf = append([]string(nil), source.AtLeastOneOf...)
	result.RequiredWith = append([]string(nil), source.RequiredWith...)
	switch element := source.Elem.(type) {
	case *schema.Schema:
		result.Elem = cloneGenerationSchema(element)
	case *schema.Resource:
		result.Elem = cloneGenerationResource(element)
	}
	return &result
}

func cloneGenerationResource(source *schema.Resource) *schema.Resource {
	if source == nil {
		return nil
	}
	result := *source
	result.Schema = cloneGenerationSchemaMap(source.Schema)
	return &result
}
