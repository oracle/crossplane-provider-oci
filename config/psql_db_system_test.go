/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/psql"
	cluster "github.com/oracle/provider-oci/apis/cluster/psql/v1alpha1"
	namespaced "github.com/oracle/provider-oci/apis/namespaced/psql/v1alpha1"
)

type psqlTestSigner struct{}

func (psqlTestSigner) Sign(*http.Request) error { return nil }

type psqlRefreshableTestKey struct{ key *rsa.PrivateKey }

func (k psqlRefreshableTestKey) PrivateRSAKey() (*rsa.PrivateKey, error) { return k.key, nil }
func (psqlRefreshableTestKey) KeyID() (string, error)                    { return "test-key", nil }
func (psqlRefreshableTestKey) Refreshable() bool                         { return true }

type psqlTestDispatcher func(*http.Request) (*http.Response, error)

func (f psqlTestDispatcher) Do(r *http.Request) (*http.Response, error) { return f(r) }

type psqlTestClients struct{ client *psql.PostgresqlClient }

func (c psqlTestClients) PostgresqlClient() *psql.PostgresqlClient { return c.client }

func TestPsqlPrimaryRuntimeSchema(t *testing.T) {
	r := GetProviderForRuntime("psql").Resources["oci_psql_db_system"].TerraformResource
	if r.Read != nil || r.ReadWithoutTimeout != nil || r.ReadContext == nil {
		t.Fatal("the Terraform resource must dispatch reads through ReadContext")
	}
	f := r.Schema["primary_db_instance_id"]
	if f == nil || f.Type != schema.TypeString || !f.Computed || f.Optional || f.Required {
		t.Fatalf("unexpected primary instance schema: %#v", f)
	}
}

func TestPsqlPrimaryObservation(t *testing.T) {
	type reply struct {
		status int
		err    error
	}
	var replies []reply
	var primary string
	var calls int
	client := &psql.PostgresqlClient{BaseClient: common.DefaultBaseClientWithSigner(psqlTestSigner{})}
	client.Host = "https://example.com"
	client.HTTPClient = psqlTestDispatcher(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != http.MethodGet || r.URL.Path != "/dbSystems/db-system/primaryDbInstance" {
			t.Errorf("unexpected lookup request: %s %s", r.Method, r.URL.Path)
		}
		if len(replies) == 0 {
			return nil, fmt.Errorf("unexpected primary lookup")
		}
		reply := replies[0]
		replies = replies[1:]
		if reply.err != nil {
			return nil, reply.err
		}
		return &http.Response{
			StatusCode: reply.status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(fmt.Sprintf(`{"dbInstanceId":%q}`, primary))),
			Request:    r,
		}, nil
	})
	retry := common.DefaultRetryPolicy()
	client.Configuration.RetryPolicy = &retry

	nativeError, missing := false, false
	resource := &schema.Resource{Schema: map[string]*schema.Schema{}, ReadContext: func(_ context.Context, d *schema.ResourceData, _ interface{}) diag.Diagnostics {
		if nativeError {
			return diag.Errorf("native read failed")
		}
		if missing {
			d.SetId("")
		}
		return nil
	}}
	configurePsqlDbSystem(resource)
	cfg := GetProviderForRuntime("psql").Resources["oci_psql_db_system"]
	state := &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system"}}
	objects := []interface {
		SetObservation(map[string]any) error
	}{&cluster.PsqlDbSystem{}, &namespaced.PsqlDbSystem{}}
	for _, step := range []struct {
		name, primary, want string
		replies             []reply
	}{
		{"initial", "first", "first", []reply{{status: 200}}},
		{"failover", "second", "second", []reply{{status: 200}}},
		{"retry after throttling", "third", "third", []reply{{status: 429}, {status: 200}}},
		{"retry after service failure", "fourth", "fourth", []reply{{status: 503}, {status: 200}}},
		{"retry after network error", "fifth", "fifth", []reply{{err: &net.OpError{Op: "read", Err: io.ErrUnexpectedEOF}}, {status: 200}}},
		{"both attempts fail", "", "", []reply{{status: 500}, {status: 503}}},
		{"recovery", "sixth", "sixth", []reply{{status: 200}}},
		{"forbidden does not retry", "", "", []reply{{status: 403}}},
		{"empty", "", "", []reply{{status: 200}}},
	} {
		t.Run(step.name, func(t *testing.T) {
			primary, replies = step.primary, step.replies
			before := calls
			var diagnostics diag.Diagnostics
			state, diagnostics = resource.RefreshWithoutUpgrade(context.Background(), state, psqlTestClients{client})
			if diagnostics.HasError() || state == nil {
				t.Fatalf("refresh: state=%v diagnostics=%v", state, diagnostics)
			}
			if gotCalls, wantCalls := calls-before, len(step.replies); gotCalls != wantCalls {
				t.Fatalf("lookup calls = %d, want %d", gotCalls, wantCalls)
			}
			typ := resource.CoreConfigSchema().ImpliedType()
			value, err := state.AttrsAsObjectValue(typ)
			if err != nil {
				t.Fatal(err)
			}
			obs, err := schema.StateValueToJSONMap(value, typ)
			if err != nil {
				t.Fatal(err)
			}
			obs, err = cfg.ApplyTFConversions(obs, ujconfig.FromTerraform)
			if err != nil {
				t.Fatal(err)
			}
			for _, obj := range objects {
				if err := obj.SetObservation(obs); err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(obj)
				if err != nil {
					t.Fatal(err)
				}
				if step.want == "" {
					if strings.Contains(string(raw), `"primaryDbInstanceId"`) {
						t.Errorf("empty primary in status: %s", raw)
					}
				} else if !strings.Contains(string(raw), `"primaryDbInstanceId":"`+step.want+`"`) {
					t.Errorf("primary status: %s, want %q", raw, step.want)
				}
			}
		})
	}
	before := calls
	nativeError = true
	if _, diagnostics := resource.RefreshWithoutUpgrade(context.Background(), state, psqlTestClients{client}); !diagnostics.HasError() {
		t.Error("native read error was lost")
	}
	nativeError, missing = false, true
	if deleted, diagnostics := resource.RefreshWithoutUpgrade(context.Background(), state, psqlTestClients{client}); diagnostics.HasError() || deleted != nil {
		t.Errorf("deleted state=%v diagnostics=%v", deleted, diagnostics)
	}
	if calls != before {
		t.Errorf("lookup called after failed or missing native read")
	}
}

func TestPsqlPrimaryConversionMissingState(t *testing.T) {
	cfg := GetProviderForRuntime("psql").Resources["oci_psql_db_system"]
	for _, obj := range []interface {
		SetObservation(map[string]any) error
		GetObservation() (map[string]any, error)
	}{&cluster.PsqlDbSystem{}, &namespaced.PsqlDbSystem{}} {
		if err := obj.SetObservation(map[string]any{"primary_db_instance_id": "old"}); err != nil {
			t.Fatal(err)
		}
		obs, err := cfg.ApplyTFConversions(map[string]any{}, ujconfig.FromTerraform)
		if err != nil {
			t.Fatal(err)
		}
		if err := obj.SetObservation(obs); err != nil {
			t.Fatal(err)
		}
		got, err := obj.GetObservation()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := got["primary_db_instance_id"]; ok {
			t.Errorf("old status retained: %#v", got)
		}
	}
}

func TestPsqlPrimaryLookupIsolation(t *testing.T) {
	breaker := common.NewCircuitBreaker(common.DefaultCircuitBreakerSetting())
	client := &psql.PostgresqlClient{BaseClient: common.DefaultBaseClientWithSigner(psqlTestSigner{})}
	client.Host = "https://example.com"
	client.Configuration.CircuitBreaker = breaker
	type contextKey struct{}
	var deadline time.Time
	var firstAttemptDeadline time.Time
	var parentDeadline time.Time
	var lookupCalls, nativeCalls int
	client.HTTPClient = psqlTestDispatcher(func(r *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, `{}`
		if strings.HasSuffix(r.URL.Path, "/primaryDbInstance") {
			lookupCalls++
			var ok bool
			deadline, ok = r.Context().Deadline()
			if !ok || r.Context().Value(contextKey{}) != "parent" {
				t.Error("lookup request lost deadline or parent context")
			}
			if lookupCalls%2 == 1 {
				firstAttemptDeadline = deadline
			} else if !deadline.Equal(firstAttemptDeadline) {
				t.Errorf("retry deadline = %v, want %v", deadline, firstAttemptDeadline)
			}
			if !parentDeadline.IsZero() && !deadline.Equal(parentDeadline) {
				t.Errorf("lookup deadline = %v, want parent deadline %v", deadline, parentDeadline)
			}
			status, body = http.StatusInternalServerError, `{"code":"InternalError","message":"unavailable"}`
		} else {
			nativeCalls++
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})
	resource := &schema.Resource{Schema: map[string]*schema.Schema{}, ReadContext: func(context.Context, *schema.ResourceData, interface{}) diag.Diagnostics { return nil }}
	configurePsqlDbSystem(resource)
	state := &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system"}}
	ctx := context.WithValue(context.Background(), contextKey{}, "parent")
	before := time.Now()
	for i := 0; i < 10; i++ {
		var diagnostics diag.Diagnostics
		state, diagnostics = resource.RefreshWithoutUpgrade(ctx, state, psqlTestClients{client})
		if diagnostics.HasError() || state == nil {
			t.Fatalf("refresh: state=%v diagnostics=%v", state, diagnostics)
		}
	}
	after := time.Now()
	if deadline.Before(before.Add(5*time.Second)) || deadline.After(after.Add(5*time.Second)) {
		t.Errorf("lookup deadline %v outside the five-second bound", deadline)
	}
	parentDeadline = time.Now().Add(4 * time.Second)
	parent, cancel := context.WithDeadline(ctx, parentDeadline)
	defer cancel()
	if _, diagnostics := resource.RefreshWithoutUpgrade(parent, state, psqlTestClients{client}); diagnostics.HasError() {
		t.Fatalf("refresh with parent deadline: %v", diagnostics)
	}
	if lookupCalls != 22 {
		t.Errorf("lookup calls = %d, want 22", lookupCalls)
	}
	if counts := breaker.Cb.Counts(); counts.Requests != 0 || counts.TotalFailures != 0 {
		t.Errorf("optional requests changed shared breaker counts: %+v", counts)
	}
	id := "db-system"
	if _, err := client.GetDbSystem(context.Background(), psql.GetDbSystemRequest{DbSystemId: &id}); err != nil {
		t.Fatalf("native read: %v", err)
	}
	if counts := breaker.Cb.Counts(); nativeCalls != 1 || counts.Requests != 1 || counts.TotalSuccesses != 1 {
		t.Errorf("native calls = %d, breaker counts = %+v", nativeCalls, counts)
	}
}

func TestPsqlPrimaryLookupRefreshableUnauthorized(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	signer := common.DefaultRequestSigner(psqlRefreshableTestKey{key: key})
	client := &psql.PostgresqlClient{BaseClient: common.DefaultBaseClientWithSigner(signer)}
	client.Host = "https://example.com"
	if !client.IsRefreshableAuthType() {
		t.Fatal("the OCI SDK must recognize the test credentials as refreshable")
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := 0
	client.HTTPClient = psqlTestDispatcher(func(r *http.Request) (*http.Response, error) {
		calls++
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		if r.Header.Get("Authorization") == "" {
			t.Error("the primary lookup request was unsigned")
		}
		// Cancel with the first response to exercise the 401 path without waiting for a deadline.
		cancel()
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"code":"NotAuthenticated","message":"credentials rejected"}`)),
			Request:    r,
		}, nil
	})
	if id := lookupPsqlPrimaryDbInstanceID(ctx, "db-system", psqlTestClients{client}); id != "" {
		t.Errorf("lookup returned primary ID %q after a 401", id)
	}
	if calls != 1 {
		t.Errorf("primary lookup sent %d requests, want 1", calls)
	}
}

func TestPsqlPrimaryLookupParentCancellation(t *testing.T) {
	reached := make(chan struct{})
	client := &psql.PostgresqlClient{BaseClient: common.DefaultBaseClientWithSigner(psqlTestSigner{})}
	client.Host = "https://example.com"
	client.HTTPClient = psqlTestDispatcher(func(r *http.Request) (*http.Response, error) {
		close(reached)
		<-r.Context().Done()
		return nil, &net.OpError{Op: "read", Err: r.Context().Err()}
	})
	nativeCalls := 0
	resource := &schema.Resource{Schema: map[string]*schema.Schema{}, ReadContext: func(context.Context, *schema.ResourceData, interface{}) diag.Diagnostics {
		nativeCalls++
		return nil
	}}
	configurePsqlDbSystem(resource)
	state := &terraform.InstanceState{ID: "db-system", Attributes: map[string]string{"id": "db-system", "primary_db_instance_id": "old"}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type result struct {
		state       *terraform.InstanceState
		diagnostics diag.Diagnostics
	}
	done := make(chan result, 1)
	go func() {
		state, diagnostics := resource.RefreshWithoutUpgrade(ctx, state, psqlTestClients{client})
		done <- result{state, diagnostics}
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not reach dispatcher")
	}
	cancel()
	select {
	case got := <-done:
		if got.diagnostics.HasError() || got.state == nil || nativeCalls != 1 {
			t.Fatalf("refresh: state=%v diagnostics=%v native calls=%d", got.state, got.diagnostics, nativeCalls)
		}
		if got.state.Attributes["primary_db_instance_id"] != "" {
			t.Errorf("stale primary retained: %#v", got.state.Attributes)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("lookup did not stop after parent cancellation")
	}
}
