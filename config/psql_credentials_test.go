/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func TestPsqlCredentialsCreatePasswordType(t *testing.T) {
	for _, tc := range []struct {
		name        string
		credentials []interface{}
		wantCreate  bool
	}{
		{"no credentials", nil, true},
		{"no password details", []interface{}{map[string]interface{}{}}, true},
		{"plain text", []interface{}{map[string]interface{}{"password_details": []interface{}{map[string]interface{}{"password_type": "pLaIn_TeXt"}}}}, true},
		{"vault secret", []interface{}{map[string]interface{}{"password_details": []interface{}{map[string]interface{}{"password_type": "vAuLt_SeCrEt"}}}}, true},
		{"invalid", []interface{}{map[string]interface{}{"password_details": []interface{}{map[string]interface{}{"password_type": "synthetic-sensitive-type"}}}}, false},
		{"missing type", []interface{}{map[string]interface{}{"password_details": []interface{}{map[string]interface{}{}}}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			r := &schema.Resource{Schema: map[string]*schema.Schema{
				"credentials": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"password_details": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: map[string]*schema.Schema{
						"password_type": {Type: schema.TypeString, Optional: true},
					}}},
				}}},
			}, CreateContext: func(context.Context, *schema.ResourceData, interface{}) diag.Diagnostics {
				called = true
				return nil
			}}
			configurePsqlCredentials(r)
			d := schema.TestResourceDataRaw(t, r.Schema, map[string]interface{}{"credentials": tc.credentials})
			diagnostics := r.CreateContext(context.Background(), d, nil)
			if called != tc.wantCreate || diagnostics.HasError() == tc.wantCreate || strings.Contains(fmt.Sprint(diagnostics), "synthetic-sensitive-type") {
				t.Fatalf("create called = %t, diagnostics = %v", called, diagnostics)
			}
		})
	}
}

func TestPsqlCredentialsUpdatePasswordType(t *testing.T) {
	for _, tc := range []struct {
		name, passwordType, admin string
		wantUpdate                bool
	}{
		{"plain text", "pLaIn_TeXt", "admin", true},
		{"vault secret", "vAuLt_SeCrEt", "admin", true},
		{"invalid", "synthetic-sensitive-type", "admin", false},
		{"wrong administrator", "PLAIN_TEXT", "other", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := false
			r := &schema.Resource{Schema: map[string]*schema.Schema{
				"admin_username": {Type: schema.TypeString, Optional: true},
				"credentials": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: map[string]*schema.Schema{
					"username": {Type: schema.TypeString, Optional: true},
					"password_details": {Type: schema.TypeList, Optional: true, Elem: &schema.Resource{Schema: map[string]*schema.Schema{
						"password_type": {Type: schema.TypeString, Optional: true},
					}}},
				}}},
				"patch_operations": {Type: schema.TypeList, Optional: true, Elem: &schema.Schema{Type: schema.TypeString}},
				"instance_count":   {Type: schema.TypeInt, Optional: true},
			}, UpdateContext: func(context.Context, *schema.ResourceData, interface{}) diag.Diagnostics {
				called = true
				return nil
			}}
			configurePsqlCredentials(r)
			d := schema.TestResourceDataRaw(t, r.Schema, map[string]interface{}{
				"admin_username": tc.admin,
				"credentials":    []interface{}{map[string]interface{}{"username": "admin", "password_details": []interface{}{map[string]interface{}{"password_type": tc.passwordType}}}},
			})
			diagnostics := r.UpdateContext(context.Background(), d, nil)
			if called != tc.wantUpdate || diagnostics.HasError() == tc.wantUpdate {
				t.Fatalf("update called = %t, diagnostics = %v", called, diagnostics)
			}
			if !tc.wantUpdate && strings.Contains(fmt.Sprint(diagnostics), tc.passwordType) {
				t.Fatal("diagnostic exposed the password type")
			}
		})
	}
}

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
			_, err := psqlDbSystemDiff(diff, &terraform.InstanceState{ID: "db", Attributes: map[string]string{"admin_username": tc.admin}}, nil)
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
			configurePsqlCredentials(r)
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
