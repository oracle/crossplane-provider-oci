/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"errors"
	"io"
	"net"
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
	if diff == nil || state == nil || state.ID == "" {
		return diff, nil
	}
	// Only the transition from an imported empty username to the observed administrator is safe.
	if user := diff.Attributes["credentials.0.username"]; user != nil && user.Old == "" && user.New != "" &&
		!user.NewComputed && !user.NewRemoved && user.New == state.Attributes["admin_username"] {
		user.RequiresNew = false
	}
	if config == nil {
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
		Description: "The ID of the primary database instance. Only select a replica for removal when this ID is non-empty.",
	}
	read := resource.ReadContext
	resource.ReadContext = func(ctx context.Context, data *schema.ResourceData, meta interface{}) diag.Diagnostics {
		diagnostics := read(ctx, data, meta)
		if diagnostics.HasError() || data.Id() == "" {
			return diagnostics
		}
		// A stale ID beside a fresh instance list could make a controller select
		// the new primary for removal. Clear the ID if the lookup fails.
		primaryID := lookupPsqlPrimaryDbInstanceID(ctx, data.Id(), meta)
		if err := data.Set("primary_db_instance_id", primaryID); err != nil {
			return append(diagnostics, diag.FromErr(err)...)
		}
		return diagnostics
	}
}

func lookupPsqlPrimaryDbInstanceID(ctx context.Context, dbSystemID string, meta any) string {
	clients, ok := meta.(interface{ PostgresqlClient() *psql.PostgresqlClient })
	if !ok {
		return ""
	}
	client := clients.PostgresqlClient()
	if client == nil {
		return ""
	}
	// An optional lookup must not affect native reads through the shared breaker.
	lookupClient := *client
	lookupClient.Configuration.CircuitBreaker = nil
	// The deadline bounds HTTP requests and retry waits. Credential signing can outlast it.
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()

	primaryID, retry := requestPsqlPrimaryDbInstanceID(lookupCtx, &lookupClient, dbSystemID)
	if !retry {
		return primaryID
	}
	timer := time.NewTimer(250 * time.Millisecond)
	defer timer.Stop()
	select {
	case <-lookupCtx.Done():
		return ""
	case <-timer.C:
	}
	if lookupCtx.Err() != nil {
		return ""
	}
	primaryID, _ = requestPsqlPrimaryDbInstanceID(lookupCtx, &lookupClient, dbSystemID)
	return primaryID
}

func requestPsqlPrimaryDbInstanceID(ctx context.Context, client *psql.PostgresqlClient, dbSystemID string) (id string, retry bool) {
	request := psql.GetPrimaryDbInstanceRequest{DbSystemId: &dbSystemID}
	httpRequest, err := request.HTTPRequest(http.MethodGet, "/dbSystems/{dbSystemId}/primaryDbInstance", nil, nil)
	if err != nil {
		return "", false
	}
	// The SDK retry paths can race on cancellation or sleep after a 401.
	httpResponse, err := client.CallWithDetails(ctx, &httpRequest, common.ClientCallDetails{
		Signer:        client.Signer,
		ServiceName:   "postgresql",
		OperationName: "GetPrimaryDbInstance",
	})
	defer common.CloseBodyIfValid(httpResponse)
	if httpResponse != nil {
		status := httpResponse.StatusCode
		if status == http.StatusTooManyRequests || (status >= 500 && status < 600) {
			return "", true
		}
	}
	if err == nil {
		response := psql.GetPrimaryDbInstanceResponse{RawResponse: httpResponse}
		err = common.UnmarshalResponse(httpResponse, &response)
		if err == nil && response.DbInstanceId != nil {
			return *response.DbInstanceId, false
		}
	}
	var netErr net.Error
	return "", errors.As(err, &netErr) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
}

type psqlPrimaryIDConversion struct{}

func (psqlPrimaryIDConversion) Convert(params map[string]any, _ *ujconfig.Resource, mode ujconfig.Mode) (map[string]any, error) {
	if mode == ujconfig.FromTerraform && (params["primary_db_instance_id"] == "" || params["primary_db_instance_id"] == nil) {
		// An explicit null clears the previous observation when the lookup has no ID.
		params["primary_db_instance_id"] = nil
	}
	return params, nil
}
