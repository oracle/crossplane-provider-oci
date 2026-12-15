/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package psql

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/psql"
)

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
	client.HTTPClient = resetDispatcher{oci: client, upstream: client.HTTPClient}
	client.Interceptor = func(req *http.Request) error {
		if intercept != nil {
			if err := intercept(req); err != nil {
				return err
			}
		}
		if intent, ok := req.Context().Value(resetIntentKey{}).(resetIntent); ok && isResetRequest(req) {
			prepared, err := intent.prepare(req.Context(), client)
			if err != nil {
				return err
			}
			req.Header.Set("opc-retry-token", prepared.attempt.Token)
			*req = *req.WithContext(context.WithValue(req.Context(), preparedResetKey{}, prepared))
		}
		return nil
	}
	return nil
}

type resetDispatcher struct {
	oci      *psql.PostgresqlClient
	upstream common.HTTPRequestDispatcher
}

func (d resetDispatcher) Do(req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	prepared, ok := ctx.Value(preparedResetKey{}).(*preparedReset)
	if !ok || !isResetRequest(req) {
		return d.upstream.Do(req)
	}
	attempt := prepared.attempt
	if attempt.Outcome == resetInvalidated {
		return nil, unresolvedReset("OCI invalidated its retry token")
	}
	if attempt.Work != "" {
		if err := prepared.checkWork(ctx, d.oci); err != nil {
			return nil, err
		}
		return acceptedReset(attempt.Work), nil
	}
	if age := time.Since(attempt.Started); age < 0 || age >= resetRetryWindow {
		return nil, unresolvedReset("its retry window ended before OCI returned a work request")
	}

	response, err := d.upstream.Do(req)
	if err != nil {
		return response, err
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		response.Body.Close()
		attempt.Work = response.Header.Get("opc-work-request-id")
		if attempt.Work == "" {
			return nil, fmt.Errorf("OCI accepted the PostgreSQL password reset without a work request ID")
		}
		if err := prepared.save(ctx, attempt); err != nil {
			return nil, err
		}
		if err := prepared.checkWork(ctx, d.oci); err != nil {
			return nil, err
		}
		return acceptedReset(attempt.Work), nil
	case response.StatusCode == http.StatusConflict:
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		var failure struct{ Code string }
		if json.Unmarshal(body, &failure) == nil && failure.Code == "InvalidatedRetryToken" {
			attempt.Outcome = resetInvalidated
			if err := prepared.save(ctx, attempt); err != nil {
				return nil, err
			}
			return nil, unresolvedReset("OCI invalidated its retry token")
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
	case response.StatusCode == http.StatusBadRequest && prepared.fresh:
		if err := prepared.save(ctx, prepared.prior); err != nil {
			response.Body.Close()
			return nil, err
		}
	}
	return response, nil
}

func isResetRequest(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/actions/resetMasterUserPassword")
}

func acceptedReset(work string) *http.Response {
	resp := &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Header: make(http.Header)}
	resp.Header.Set("opc-work-request-id", work)
	return resp
}
