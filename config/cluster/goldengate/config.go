/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package goldengate

import (
	"github.com/crossplane/upjet/v2/pkg/config"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
)

// Configure configures GoldenGate resources.
func Configure(p *config.Provider) {
	p.AddResourceConfigurator("oci_golden_gate_connection", func(r *config.Resource) {
		authDetails := r.TerraformResource.Schema["auth_details"].Elem.(*schema.Resource)
		authDetails.Schema["api_key"].Sensitive = true
		artifactLocation := r.TerraformResource.Schema["artifact_location"].Elem.(*schema.Resource)
		artifactLocation.Schema["account_key"].Sensitive = true
		delete(r.References, "artifact_location.configuration.access_key_id")
		delete(r.References, "warehouse_storage.access_key_id")
		// Keep the existing Kubernetes Secret selector for the password secret ID.
		if passwordSecretID := r.TerraformResource.Schema["tls_certificate_key_file_password_secret_id"]; passwordSecretID != nil {
			passwordSecretID.Sensitive = true
		}
	})
}
