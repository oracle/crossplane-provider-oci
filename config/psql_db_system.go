/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

func configurePsqlDbSystem(resource *schema.Resource) {
	if resource == nil {
		return
	}
	create := resource.CreateContext
	resource.CreateContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		if credentials, exists := data.GetOkExists("credentials"); exists && len(credentials.([]interface{})) > 0 {
			if details, exists := data.GetOkExists("credentials.0.password_details"); exists && len(details.([]interface{})) > 0 {
				if diagnostics := validatePsqlPasswordType(data); diagnostics.HasError() {
					return diagnostics
				}
			}
		}
		return create(ctx, data, meta)
	}
	read := resource.ReadContext
	resource.ReadContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		admin, _ := data.Get("admin_username").(string)
		created, _ := data.Get("time_created").(string)
		username, _ := data.Get("credentials.0.username").(string)
		// Upjet seeds desired parameters into state when no observation exists.
		observed := admin != "" || created != ""
		if err := data.Set("admin_username", ""); err != nil {
			return diag.FromErr(err)
		}
		diagnostics := read(ctx, data, meta)
		if diagnostics.HasError() || data.Id() == "" {
			if err := data.Set("admin_username", admin); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
			return diagnostics
		}
		if _, exists := data.GetOkExists("instances_details"); !exists || !observed {
			if err := data.Set("instances_details", []interface{}{}); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
		}
		if !observed || username == "" {
			if err := data.Set("credentials", nil); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
		}
		return diagnostics
	}
	update := resource.UpdateContext
	resource.UpdateContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		if _, exists := data.GetOkExists("credentials"); exists && data.HasChange("credentials") {
			admin, _ := data.Get("admin_username").(string)
			username, _ := data.Get("credentials.0.username").(string)
			if admin == "" || username != admin {
				return diag.Errorf("credentials username does not match the observed administrator")
			}
			if _, exists := data.GetOkExists("credentials.0.password_details"); exists && data.HasChange("credentials.0.password_details") {
				if diagnostics := validatePsqlPasswordType(data); diagnostics.HasError() {
					return diagnostics
				}
			}
		}
		operations, exists := data.GetOkExists("patch_operations")
		hasOperations := exists && len(operations.([]interface{})) != 0
		if hasOperations != data.HasChange("instance_count") {
			return diag.Errorf("please update the instance count of the dbSystem while doing a patch operation to add/remove replica")
		}
		// shortcut: OCI provider 9.10 sends an empty patch when the list is absent, remove when the provider fixes this.
		if !exists {
			if err := data.Set("patch_operations", []interface{}{}); err != nil {
				return diag.FromErr(err)
			}
		}
		return update(ctx, data, meta)
	}
}

func validatePsqlPasswordType(data *schema.ResourceData) diag.Diagnostics {
	passwordType, _ := data.Get("credentials.0.password_details.0.password_type").(string)
	switch strings.ToLower(passwordType) {
	case "plain_text", "vault_secret":
		return nil
	default:
		return diag.Errorf("unsupported credentials password type")
	}
}

func psqlCredentialsDiff(diff *terraform.InstanceDiff, state *terraform.InstanceState, _ *terraform.ResourceConfig) (*terraform.InstanceDiff, error) {
	if diff == nil || state == nil || state.ID == "" {
		return diff, nil
	}
	username := diff.Attributes["credentials.0.username"]
	if username != nil && username.Old == "" && username.New != "" && !username.NewComputed && !username.NewRemoved && username.New == state.Attributes["admin_username"] {
		username.RequiresNew = false
	}
	return diff, nil
}
