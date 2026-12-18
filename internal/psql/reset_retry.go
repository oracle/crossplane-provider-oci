/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package psql

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
		if intent, ok := req.Context().Value(resetIntentKey{}).(*resetIntent); ok && isResetRequest(req) {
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
		if intent, ok := ctx.Value(resetIntentKey{}).(*resetIntent); ok && intent.receipt != nil &&
			req.Method != http.MethodGet && req.Method != http.MethodHead {
			if err := ConfirmReset(ctx); err != nil {
				return nil, err
			}
		}
		return d.upstream.Do(req)
	}
	if err := prepared.recordBeforeDispatch(ctx); err != nil {
		if errors.Is(err, errResetStatusMissing) {
			return nil, err
		}
		return nil, errors.Join(err, prepared.rollback(ctx))
	}
	attempt := prepared.attempt
	if err := attempt.rejection(); err != nil {
		return nil, err
	}
	if attempt.hasReceipt() {
		return d.confirm(ctx, prepared)
	}
	if !prepared.fresh && !attempt.Replayed {
		return nil, fmt.Errorf("PostgreSQL password reset replay was not saved in status")
	}
	if age := time.Since(attempt.Started); age < 0 || age >= resetRetryWindow {
		return nil, unresolvedReset("its retry window ended before OCI acceptance was recorded")
	}

	response, err := d.upstream.Do(req)
	if err != nil {
		return response, err
	}
	switch {
	case response.StatusCode >= 200 && response.StatusCode < 300:
		response.Body.Close()
		work := response.Header.Get("opc-work-request-id")
		if work == "" && response.StatusCode != http.StatusAccepted {
			return nil, fmt.Errorf("unexpected PostgreSQL reset response without a work request (HTTP %d)", response.StatusCode)
		}
		if err := prepared.update(ctx, func(current *resetAttempt) (*resetAttempt, error) {
			if work == "" {
				if current.Work == "" {
					current.Outcome = resetAccepted
				}
				return current, nil
			}
			if current.Work != "" && current.Work != work {
				return nil, fmt.Errorf("PostgreSQL password reset receipt conflicts with the recorded attempt")
			}
			current.Work = work
			if current.Outcome == resetInvalidated || current.Outcome == resetAccepted || current.Outcome == resetRejected {
				current.Outcome = ""
			}
			return current, nil
		}); err != nil {
			return nil, err
		}
		return d.confirm(ctx, prepared)
	case response.StatusCode == http.StatusForbidden:
		// A first denial rules out acceptance. A denied replay cannot settle the original request.
		if err := prepared.rollback(ctx); err != nil {
			response.Body.Close()
			return nil, err
		}
	case response.StatusCode == http.StatusConflict || response.StatusCode == http.StatusBadRequest:
		body, err := io.ReadAll(response.Body)
		response.Body.Close()
		if err != nil {
			return nil, err
		}
		var failure struct{ Code string }
		outcome := ""
		if json.Unmarshal(body, &failure) == nil {
			switch {
			case response.StatusCode == http.StatusConflict && failure.Code == "InvalidatedRetryToken":
				outcome = resetInvalidated
			case response.StatusCode == http.StatusBadRequest && failure.Code == "InvalidParameter":
				outcome = resetRejected
			}
		}
		if outcome != "" {
			if err := prepared.update(ctx, func(current *resetAttempt) (*resetAttempt, error) {
				// A rejection cannot erase a receipt from another submission of the same attempt.
				if current.Outcome == "" && current.Work == "" {
					current.Outcome = outcome
				}
				return current, nil
			}); err != nil {
				return nil, err
			}
			if prepared.attempt.hasReceipt() {
				return d.confirm(ctx, prepared)
			}
			return nil, prepared.attempt.rejection()
		}
		if response.StatusCode == http.StatusBadRequest {
			if err := prepared.rollback(ctx); err != nil {
				return nil, err
			}
		}
		response.Body = io.NopCloser(bytes.NewReader(body))
	}
	return response, nil
}

func (attempt *resetAttempt) rejection() error {
	if attempt.Outcome == resetRejected {
		if attempt.Replayed {
			return unresolvedReset("OCI rejected a replay with InvalidParameter")
		}
		return fmt.Errorf("OCI rejected the PostgreSQL password reset (InvalidParameter). Correct the credential Secret or Vault reference before retrying")
	}
	if attempt.Outcome == resetInvalidated {
		return unresolvedReset("OCI invalidated its retry token")
	}
	return nil
}

func (d resetDispatcher) confirm(ctx context.Context, prepared *preparedReset) (*http.Response, error) {
	if prepared.attempt.Outcome == resetAccepted {
		if err := prepared.attempt.checkActive(ctx, d.oci); err != nil {
			return nil, err
		}
	} else if err := prepared.checkWork(ctx, d.oci); err != nil {
		return nil, err
	}
	if err := prepared.intent.confirmReceipt(ctx, prepared.attempt); err != nil {
		return nil, err
	}
	prepared.intent.receipt = prepared.attempt
	return acceptedReset(prepared.attempt.Work), nil
}

func isResetRequest(req *http.Request) bool {
	return req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/actions/resetMasterUserPassword")
}

func acceptedReset(work string) *http.Response {
	resp := &http.Response{StatusCode: http.StatusAccepted, Body: http.NoBody, Header: make(http.Header)}
	if work != "" {
		resp.Header.Set("opc-work-request-id", work)
	}
	return resp
}
