/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestPsqlScaleDownDiff(t *testing.T) {
	resource := GetProviderForRuntime("psql").Resources["oci_psql_db_system"]
	state := &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system", "instance_count": "2"}}
	config := terraform.NewResourceConfigRaw(map[string]interface{}{
		"instance_count":   1,
		"patch_operations": []interface{}{map[string]interface{}{"operation": "REMOVE", "selection": "instances[?id == 'old-primary']"}},
	})
	diff, err := schema.InternalMap(resource.TerraformResource.Schema).Diff(context.Background(), state, config, resource.TerraformResource.CustomizeDiff, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	count := diff.Attributes["instances_details.#"]
	if count == nil || count.Old != "" || count.New != "" || !count.NewComputed || !count.RequiresNew {
		t.Fatalf("SDK did not produce expected synthetic diff: %#v", count)
	}
	diff, err = resource.TerraformCustomDiff(diff, state, config)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := diff.Attributes["instances_details.#"]; ok {
		t.Fatal("synthetic replacement remains")
	}
	if diff.RequiresNew() {
		t.Fatalf("scale-down unexpectedly requires replacement: %s", diff.GoString())
	}
	if d := diff.Attributes["instance_count"]; d == nil || d.Old != "2" || d.New != "1" || d.RequiresNew {
		t.Fatalf("instance count diff = %#v", d)
	}
	if d := diff.Attributes["patch_operations.0.operation"]; d == nil || d.New != "REMOVE" {
		t.Fatalf("patch operation diff = %#v", d)
	}
	if d := diff.Attributes["patch_operations.0.selection"]; d == nil || d.New != "instances[?id == 'old-primary']" {
		t.Fatalf("patch selection diff = %#v", d)
	}
}

func TestPsqlInstanceDetailsReplacement(t *testing.T) {
	resource := GetProviderForRuntime("psql").Resources["oci_psql_db_system"]
	tests := []struct {
		name   string
		state  *terraform.InstanceState
		params map[string]interface{}
		key    string
	}{
		{"creation", nil, map[string]interface{}{}, "instances_details.#"},
		{"added details", &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system"}}, map[string]interface{}{"instances_details": []interface{}{map[string]interface{}{"display_name": "replica"}}}, "instances_details.#"},
		{"changed details", &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system", "instances_details.#": "1", "instances_details.0.display_name": "old"}}, map[string]interface{}{"instances_details": []interface{}{map[string]interface{}{"display_name": "new"}}}, "instances_details.0.display_name"},
		{"removed details", &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system", "instances_details.#": "1", "instances_details.0.display_name": "old"}}, map[string]interface{}{"instances_details": []interface{}{}}, "instances_details.#"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config := terraform.NewResourceConfigRaw(tt.params)
			diff, err := schema.InternalMap(resource.TerraformResource.Schema).Diff(context.Background(), tt.state, config, resource.TerraformResource.CustomizeDiff, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			before := diff.Attributes[tt.key]
			if before == nil || !before.RequiresNew {
				t.Fatalf("expected replacement at %s: %#v", tt.key, before)
			}
			diff, err = resource.TerraformCustomDiff(diff, tt.state, config)
			if err != nil {
				t.Fatal(err)
			}
			if diff.Attributes[tt.key] != before || !diff.Attributes[tt.key].RequiresNew {
				t.Fatalf("replacement at %s was changed", tt.key)
			}
		})
	}
}

func TestPsqlDiffPreservesOtherReplacement(t *testing.T) {
	synthetic := &terraform.ResourceAttrDiff{NewComputed: true, RequiresNew: true}
	other := &terraform.ResourceAttrDiff{Old: "old", New: "new", RequiresNew: true}
	diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{"instances_details.#": synthetic, "shape": other}}
	got, err := psqlDbSystemDiff(diff, &terraform.InstanceState{ID: "db-system"}, terraform.NewResourceConfigRaw(map[string]interface{}{}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Attributes["shape"] != other || !got.RequiresNew() {
		t.Fatal("unrelated replacement was removed")
	}
	nested := &terraform.ResourceAttrDiff{Old: "old", New: "new", RequiresNew: true}
	diff.Attributes["instances_details.#"] = synthetic
	diff.Attributes["instances_details.0.display_name"] = nested
	got, err = psqlDbSystemDiff(diff, &terraform.InstanceState{ID: "db-system"}, terraform.NewResourceConfigRaw(map[string]interface{}{}))
	if err != nil {
		t.Fatal(err)
	}
	if got.Attributes["instances_details.#"] != synthetic || got.Attributes["instances_details.0.display_name"] != nested {
		t.Fatal("nested change was altered")
	}
}
