/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestPsqlCredentialsDiff(t *testing.T) {
	for _, tc := range []struct {
		name, old, desired, admin string
		unknown, removed, replace bool
	}{
		{"matching", "", "admin", "admin", false, false, false},
		{"mismatch", "", "other", "admin", false, false, true},
		{"missing admin", "", "admin", "", false, false, true},
		{"changed username", "other", "admin", "admin", false, false, true},
		{"unknown username", "", "admin", "admin", true, false, true},
		{"removed username", "", "admin", "admin", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			username := &terraform.ResourceAttrDiff{Old: tc.old, New: tc.desired, NewComputed: tc.unknown, NewRemoved: tc.removed, RequiresNew: true}
			other := &terraform.ResourceAttrDiff{RequiresNew: true}
			diff := &terraform.InstanceDiff{Attributes: map[string]*terraform.ResourceAttrDiff{"credentials.0.username": username, "instances_details": other}}
			_, err := psqlCredentialsDiff(diff, &terraform.InstanceState{ID: "db", Attributes: map[string]string{"admin_username": tc.admin}}, nil)
			if err != nil || username.RequiresNew != tc.replace || !other.RequiresNew {
				t.Fatalf("username diff = %#v, other diff = %#v, error = %v", username, other, err)
			}
		})
	}
}

func TestPsqlReadState(t *testing.T) {
	for _, tc := range []struct {
		name, oldAdmin, username, freshAdmin string
		wantCredentials, wantDetails         bool
	}{
		{"cold import", "", "admin", "admin", false, false},
		{"observed import", "admin", "", "admin", false, true},
		{"tracked credentials", "admin", "admin", "admin", true, true},
		{"missing fresh admin", "admin", "admin", "", true, true},
		{"different fresh admin", "admin", "admin", "other", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &schema.Resource{Schema: map[string]*schema.Schema{
				"admin_username":    {Type: schema.TypeString, Computed: true},
				"time_created":      {Type: schema.TypeString, Computed: true},
				"instances_details": {Type: schema.TypeList, Optional: true, Computed: true, Elem: &schema.Schema{Type: schema.TypeString}},
				"credentials":       {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: map[string]*schema.Schema{"username": {Type: schema.TypeString, Optional: true}}}},
			}, ReadContext: func(_ context.Context, d *schema.ResourceData, _ interface{}) diag.Diagnostics {
				if tc.freshAdmin != "" {
					return diag.FromErr(d.Set("admin_username", tc.freshAdmin))
				}
				return nil
			}}
			configurePsqlDbSystem(r)
			d := schema.TestResourceDataRaw(t, r.Schema, nil)
			d.SetId("db")
			for k, v := range map[string]interface{}{"admin_username": tc.oldAdmin, "instances_details": []interface{}{"existing"}, "credentials": []interface{}{map[string]interface{}{"username": tc.username}}} {
				if err := d.Set(k, v); err != nil {
					t.Fatal(err)
				}
			}
			if diagnostics := r.ReadContext(context.Background(), d, nil); diagnostics.HasError() {
				t.Fatal(diagnostics)
			}
			if got := d.Get("admin_username"); got != tc.freshAdmin {
				t.Fatalf("fresh admin = %v, want %q", got, tc.freshAdmin)
			}
			if got := len(d.Get("credentials").([]interface{})) != 0; got != tc.wantCredentials {
				t.Fatalf("credentials present = %v", got)
			}
			if got := len(d.Get("instances_details").([]interface{})) != 0; got != tc.wantDetails {
				t.Fatalf("details present = %v", got)
			}
		})
	}
}
