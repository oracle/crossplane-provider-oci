// Copyright (c) 2027, Oracle and/or its affiliates.  All rights reserved.

package devopsartifact

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	v1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xp "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cluster "github.com/oracle/provider-oci/apis/cluster/devops/v1alpha1"
	ns "github.com/oracle/provider-oci/apis/namespaced/devops/v1alpha1"
	"github.com/oracle/provider-oci/config"
)

func TestInlineEncoding(t *testing.T) {
	cfg := *config.GetProviderForRuntime("devops").Resources["oci_devops_deploy_artifact"]
	tf := *cfg.TerraformResource
	cfg.TerraformResource = &tf
	tf.ReadContext = func(_ context.Context, d *schema.ResourceData, _ any) diag.Diagnostics {
		for k, f := range tf.Schema {
			if f.Computed && (f.Type == schema.TypeList || f.Type == schema.TypeSet || f.Type == schema.TypeMap) {
				if err := d.Set(k, d.Get(k)); err != nil {
					return diag.FromErr(err)
				}
			}
		}
		return nil
	}
	logger := logging.NewNopLogger()
	store := tjcontroller.NewOperationStore(logger)
	setup := func(context.Context, client.Client, xp.Managed) (terraform.Setup, error) {
		return terraform.Setup{}, nil
	}
	conn := NewConnector(fake.NewClientBuilder().Build(), store, setup, &cfg, tjcontroller.WithTerraformPluginSDKAsyncLogger(logger), tjcontroller.WithTerraformPluginSDKAsyncManagementPolicies(true))
	for _, scope := range []string{"namespaced", "cluster"} {
		for _, block := range []string{"forProvider", "initProvider"} {
			for _, tc := range []struct{ name, source, encoding, input, want string }{
				{"encoded", "INLINE", "base64", "ZWNobyBoaQo=", "echo hi\n"},
				{"plain", "INLINE", "", "echo hi\n", "echo hi\n"},
				{"ambiguous", "INLINE", "", "YWJj", "YWJj"},
				{"helm", "HELM_COMMAND_SPEC", "base64", "YWJj", "YWJj"},
				{"invalid", "INLINE", "base64", "invalid!", ""},
				{"nonUTF8", "INLINE", "base64", "/w==", ""},
			} {
				t.Run(scope+"/"+block+"/"+tc.name, func(t *testing.T) {
					var tr resource.Terraformed = &cluster.DeployArtifact{}
					if scope == "namespaced" {
						tr = &ns.DeployArtifact{}
						tr.SetNamespace("test")
					}
					raw := fmt.Sprintf(`{"metadata":{"uid":%q},"spec":{"%s":{"projectId":"project","argumentSubstitutionMode":"NONE","deployArtifactType":"COMMAND_SPEC","deployArtifactSource":[{"deployArtifactSourceType":%q,"base64encodedContent":%q}]}}}`, t.Name(), block, tc.source, tc.input)
					if err := json.Unmarshal([]byte(raw), tr); err != nil {
						t.Fatal(err)
					}
					tr.SetManagementPolicies(v1.ManagementPolicies{v1.ManagementActionAll})
					meta.SetExternalName(tr, "artifact")
					if tc.encoding != "" {
						meta.AddAnnotations(tr, map[string]string{encodingAnnotation: tc.encoding})
					}
					ext, err := conn.Connect(t.Context(), tr)
					if tc.want == "" {
						if err == nil || !strings.Contains(err.Error(), "base64encodedContent") {
							t.Fatalf("expected invalid content error, got %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if got := store.Tracker(tr).GetTfState().Attributes["deploy_artifact_source.0.base64encoded_content"]; got != tc.want {
						t.Fatalf("Terraform got %q, want %q", got, tc.want)
					}
					obs, err := ext.Observe(t.Context(), tr)
					if err != nil || !obs.ResourceExists || !obs.ResourceUpToDate {
						t.Fatalf("unexpected observation: %+v %v", obs, err)
					}
					state, err := tr.GetObservation()
					if err != nil {
						t.Fatal(err)
					}
					if got := state["deploy_artifact_source"].([]any)[0].(map[string]any)["base64encoded_content"]; got != tc.input {
						t.Fatalf("status got %q, want %q", got, tc.input)
					}
				})
			}
		}
	}
}
