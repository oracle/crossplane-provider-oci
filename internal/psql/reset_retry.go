/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package psql

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"strings"

	"github.com/oracle/oci-go-sdk/v65/psql"
)

type resetRetryTokenKey struct{}

// WithResetRetryToken gives a reset the same identity across controller restarts.
func (r *CredentialRevision) WithResetRetryToken(ctx context.Context, dbID string) context.Context {
	// Generation distinguishes a later switch back to the same Secret and Vault version.
	identity := fmt.Sprintf("%s\x00%d\x00%s", r.resource.GetUID(), r.resource.GetGeneration(), r.AppliedTo(dbID))
	token := fmt.Sprintf("%x", sha256.Sum256([]byte(identity)))
	return context.WithValue(ctx, resetRetryTokenKey{}, token)
}

// ConfigureResetRetryToken installs the interceptor before the OCI client is shared.
func ConfigureResetRetryToken(meta any) error {
	clients, ok := meta.(interface {
		GetClientWithError(string) (any, error)
	})
	if !ok {
		return fmt.Errorf("provider metadata cannot initialize a PostgreSQL client")
	}
	sdkClient, err := clients.GetClientWithError("oci_psql.PostgresqlClient")
	if err != nil {
		return err
	}
	client, ok := sdkClient.(*psql.PostgresqlClient)
	if !ok {
		return fmt.Errorf("provider metadata returned an unexpected PostgreSQL client")
	}
	intercept := client.Interceptor
	client.Interceptor = func(req *http.Request) error {
		if intercept != nil {
			if err := intercept(req); err != nil {
				return err
			}
		}
		if token, ok := req.Context().Value(resetRetryTokenKey{}).(string); ok &&
			req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/actions/resetMasterUserPassword") {
			// shortcut: OCI deduplicates for up to 24 hours. Longer recovery needs a durable operation record.
			req.Header.Set("opc-retry-token", token)
		}
		return nil
	}
	return nil
}
