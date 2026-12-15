/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"strings"

	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"

	"github.com/oracle/provider-oci/internal/psql"
)

const psqlCredentialRevisionField = "applied_credential_revision"

func configurePsqlDbSystem(resource *schema.Resource) {
	if resource == nil {
		return
	}
	create := resource.CreateContext
	resource.CreateContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		provider, revision := psqlProviderMeta(meta)
		if credentials, exists := data.GetOkExists("credentials"); exists && len(credentials.([]interface{})) > 0 {
			if details, exists := data.GetOkExists("credentials.0.password_details"); exists && len(details.([]interface{})) > 0 {
				if diagnostics := validatePsqlPasswordType(data); diagnostics.HasError() {
					return diagnostics
				}
				return applyPsqlCredentials(ctx, data, provider, revision, create)
			}
		}
		return create(ctx, data, provider)
	}
	read := resource.ReadContext
	resource.ReadContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		provider, revision := psqlProviderMeta(meta)
		admin, _ := data.Get("admin_username").(string)
		created, _ := data.Get("time_created").(string)
		username, _ := data.Get("credentials.0.username").(string)
		// Upjet seeds desired parameters into state when no observation exists.
		observed := admin != "" || created != ""
		if err := data.Set("admin_username", ""); err != nil {
			return diag.FromErr(err)
		}
		diagnostics := read(ctx, data, provider)
		if diagnostics.HasError() || data.Id() == "" {
			if err := data.Set("admin_username", admin); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
			return diagnostics
		}
		var needsReset bool
		if revision != nil {
			if err := revision.Verify(ctx); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
			var err error
			needsReset, err = revision.NeedsReset(ctx, data.Id(), data.Get(psqlCredentialRevisionField).(string))
			if err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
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
		} else if needsReset {
			// A cold Upjet tracker reconstructs the old password from the current Secret.
			credentials := data.Get("credentials").([]interface{})
			credentials[0].(map[string]interface{})["password_details"] = nil
			if err := data.Set("credentials", credentials); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
		} else if err := clearObservedVaultPassword(data); err != nil {
			return append(diagnostics, diag.FromErr(err)...)
		}
		return diagnostics
	}
	update := resource.UpdateContext
	resource.UpdateContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		provider, revision := psqlProviderMeta(meta)
		var passwordChanged bool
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
				passwordChanged = true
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
		if passwordChanged {
			if revision != nil {
				var err error
				ctx, err = revision.WithResetAttempt(ctx, data.Id())
				if err != nil {
					return diag.FromErr(err)
				}
			}
			return applyPsqlCredentials(ctx, data, provider, revision, update)
		}
		return update(ctx, data, provider)
	}
	deleteResource := resource.DeleteContext
	resource.DeleteContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		provider, _ := psqlProviderMeta(meta)
		return deleteResource(ctx, data, provider)
	}
}

func omitUnusedVaultPassword(_ map[string]any, parameters map[string]any) error {
	fields := fieldpath.Pave(parameters)
	mode, _ := fields.GetString("credentials[0].password_details[0].password_type")
	if strings.EqualFold(mode, "VAULT_SECRET") {
		return fields.DeleteField("credentials[0].password_details[0].password")
	}
	return nil
}

func clearObservedVaultPassword(data *schema.ResourceData) error {
	mode, _ := data.Get("credentials.0.password_details.0.password_type").(string)
	password, _ := data.Get("credentials.0.password_details.0.password").(string)
	if !strings.EqualFold(mode, "VAULT_SECRET") || password == "" {
		return nil
	}
	credentials := data.Get("credentials").([]interface{})
	details := data.Get("credentials.0.password_details").([]interface{})
	delete(details[0].(map[string]interface{}), "password")
	credentials[0].(map[string]interface{})["password_details"] = details
	return data.Set("credentials", credentials)
}

func psqlProviderMeta(meta any) (any, *psql.CredentialRevision) {
	if revision, ok := meta.(*psql.CredentialRevision); ok {
		return revision.ProviderMeta, revision
	}
	return meta, nil
}

func applyPsqlCredentials(ctx context.Context, data *schema.ResourceData, provider any, revision *psql.CredentialRevision, apply func(context.Context, *schema.ResourceData, any) diag.Diagnostics) diag.Diagnostics {
	if revision != nil {
		if err := revision.Verify(ctx); err != nil {
			return diag.FromErr(err)
		}
	}
	diagnostics := apply(ctx, data, provider)
	if revision != nil && !diagnostics.HasError() {
		if err := psql.ConfirmReset(ctx); err != nil {
			return append(diagnostics, diag.FromErr(err)...)
		}
		if err := data.Set(psqlCredentialRevisionField, revision.AppliedTo(data.Id())); err != nil {
			return append(diagnostics, diag.FromErr(err)...)
		}
	}
	return diagnostics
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
