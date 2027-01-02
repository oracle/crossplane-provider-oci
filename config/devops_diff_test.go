/*
 * Copyright (c) 2027 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestDevopsDeploymentDiff(t *testing.T) {
	provider := GetProviderForRuntime("devops")
	for _, kind := range []string{"SHELL", "OKE_DEPLOYMENT", "OKE_HELM_CHART_DEPLOYMENT", "OKE_CLUSTER"} {
		t.Run(kind, func(t *testing.T) {
			name, discriminator, parent, count := "oci_devops_deploy_stage", "deploy_stage_type", "deploy_pipeline_id", "canary_strategy.#"
			if kind == "OKE_CLUSTER" {
				name, discriminator, parent, count = "oci_devops_deploy_environment", "deploy_environment_type", "project_id", "compute_instance_group_selectors.#"
			}
			r := provider.Resources[name]
			if r.TerraformCustomDiff == nil {
				t.Fatal("missing DevOps diff filter")
			}
			state := &terraform.InstanceState{ID: "existing", Attributes: map[string]string{"id": "existing", discriminator: kind, parent: "parent", "display_name": "old"}}
			params := map[string]any{discriminator: kind, parent: "parent", "display_name": "old"}
			if kind != "OKE_CLUSTER" {
				params["deploy_stage_predecessor_collection"] = []any{map[string]any{"items": []any{map[string]any{"id": "parent"}}}}
				state.Attributes["deploy_stage_predecessor_collection.#"] = "1"
				state.Attributes["deploy_stage_predecessor_collection.0.items.#"] = "1"
				state.Attributes["deploy_stage_predecessor_collection.0.items.0.id"] = "parent"
			}
			plan := func() *terraform.InstanceDiff {
				t.Helper()
				cfg := terraform.NewResourceConfigRaw(params)
				tf := r.TerraformResource
				diff, err := schema.InternalMap(tf.Schema).Diff(t.Context(), state, cfg, tf.CustomizeDiff, nil, false)
				if err != nil {
					t.Fatal(err)
				}
				if diff == nil || diff.Attributes[count] == nil || !diff.Attributes[count].NewComputed {
					t.Fatalf("expected SDK to compute %s", count)
				}
				diff, err = r.TerraformCustomDiff(diff, state, cfg)
				if err != nil {
					t.Fatal(err)
				}
				return diff
			}
			if d := plan(); !d.Empty() {
				t.Fatalf("unchanged resource: %s", d.GoString())
			}
			params["display_name"] = "edited"
			if d := plan(); d.RequiresNew() || d.Attributes["display_name"] == nil || d.Attributes["display_name"].New != "edited" {
				t.Fatalf("display name edit: %s", d.GoString())
			}
			params[parent] = "another"
			if d := plan(); d.Attributes[parent] == nil || !d.Attributes[parent].RequiresNew {
				t.Fatalf("lost replacement for %s", parent)
			}
		})
	}
}

func TestDevopsDeploymentDiffPreservesChanges(t *testing.T) {
	const key = "canary_strategy.#"
	for _, tc := range []string{"creation", "different type", "unsupported type", "configured", "nested change", "removed", "known count", "previous count"} {
		t.Run(tc, func(t *testing.T) {
			state := &terraform.InstanceState{ID: "stage", Attributes: map[string]string{"deploy_stage_type": "SHELL"}}
			cfg := terraform.NewResourceConfigRaw(map[string]any{"deploy_stage_type": "SHELL"})
			diff := terraform.NewInstanceDiff()
			count := &terraform.ResourceAttrDiff{NewComputed: true, RequiresNew: true}
			diff.Attributes[key] = count
			switch tc {
			case "creation":
				state.ID = ""
			case "different type":
				cfg.Raw["deploy_stage_type"] = "OKE_DEPLOYMENT"
			case "unsupported type":
				state.Attributes["deploy_stage_type"] = "OKE_CANARY_DEPLOYMENT"
				cfg.Raw["deploy_stage_type"] = "OKE_CANARY_DEPLOYMENT"
			case "configured":
				cfg.Raw["canary_strategy"] = []any{}
			case "nested change":
				diff.Attributes["canary_strategy.0.ingress_name"] = &terraform.ResourceAttrDiff{Old: "a", New: "b"}
			case "removed":
				count.NewRemoved = true
			case "known count":
				count.NewComputed = false
				count.New = "1"
			case "previous count":
				count.Old = "1"
			}
			got, err := devopsDeploymentDiff(diff, state, cfg)
			if err != nil || got.Attributes[key] != count {
				t.Fatalf("unexpected change: %v %v", got, err)
			}
		})
	}
}
