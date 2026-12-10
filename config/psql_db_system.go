/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"net/http"
	"strings"
	"time"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/psql"
)

func psqlDbSystemDiff(diff *terraform.InstanceDiff, state *terraform.InstanceState, config *terraform.ResourceConfig) (*terraform.InstanceDiff, error) {
	if diff == nil || state == nil || state.ID == "" || config == nil {
		return diff, nil
	}
	if _, configured := config.Raw["instances_details"]; configured {
		return diff, nil
	}
	count := diff.Attributes["instances_details.#"]
	if count == nil || count.Old != "" || count.New != "" || !count.NewComputed || count.NewRemoved || !count.RequiresNew {
		return diff, nil
	}
	for key := range diff.Attributes {
		if key != "instances_details.#" && strings.HasPrefix(key, "instances_details.") {
			return diff, nil
		}
	}
	// The SDK marks an absent optional and computed list as a replacement.
	delete(diff.Attributes, "instances_details.#")
	return diff, nil
}

func configurePsqlDbSystem(resource *schema.Resource) {
	if resource == nil {
		return
	}
	resource.Schema["primary_db_instance_id"] = &schema.Schema{
		Type: schema.TypeString, Computed: true,
		Description: "The ID of the primary database instance.",
	}
	read := resource.ReadContext
	resource.ReadContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		diagnostics := read(ctx, data, meta)
		if diagnostics.HasError() || data.Id() == "" {
			return diagnostics
		}
		if err := data.Set("primary_db_instance_id", ""); err != nil {
			return append(diagnostics, diag.FromErr(err)...)
		}
		clients, ok := meta.(interface{ PostgresqlClient() *psql.PostgresqlClient })
		if !ok {
			return diagnostics
		}
		client := clients.PostgresqlClient()
		if client == nil {
			return diagnostics
		}
		// An optional lookup must not affect native reads through the shared breaker.
		lookupClient := *client
		lookupClient.Configuration.CircuitBreaker = nil
		lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		id := data.Id()
		request := psql.GetPrimaryDbInstanceRequest{DbSystemId: &id}
		httpRequest, err := request.HTTPRequest(http.MethodGet, "/dbSystems/{dbSystemId}/primaryDbInstance", nil, nil)
		if err != nil {
			return diagnostics
		}
		// The SDK retry wrapper races when cancellation overlaps request completion.
		httpResponse, err := lookupClient.CallWithServiceAndOperationName(lookupCtx, &httpRequest, "postgresql", "GetPrimaryDbInstance")
		defer common.CloseBodyIfValid(httpResponse)
		if err != nil {
			return diagnostics
		}
		response := psql.GetPrimaryDbInstanceResponse{RawResponse: httpResponse}
		err = common.UnmarshalResponse(httpResponse, &response)
		if err != nil || response.DbInstanceId == nil || *response.DbInstanceId == "" {
			return diagnostics
		}
		if err := data.Set("primary_db_instance_id", *response.DbInstanceId); err != nil {
			return append(diagnostics, diag.FromErr(err)...)
		}
		return diagnostics
	}
}

type psqlPrimaryIDConversion struct{}

func (psqlPrimaryIDConversion) Convert(params map[string]any, _ *ujconfig.Resource, mode ujconfig.Mode) (map[string]any, error) {
	if mode == ujconfig.FromTerraform && (params["primary_db_instance_id"] == "" || params["primary_db_instance_id"] == nil) {
		// An explicit null clears the previous observation when the lookup has no ID.
		params["primary_db_instance_id"] = nil
	}
	return params, nil
}
