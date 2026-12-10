/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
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

type psqlTestDispatcher func(*http.Request) (*http.Response, error)

func (f psqlTestDispatcher) Do(r *http.Request) (*http.Response, error) { return f(r) }

type psqlTestClients struct{ client *psql.PostgresqlClient }

func (c psqlTestClients) PostgresqlClient() *psql.PostgresqlClient { return c.client }

func TestPsqlPrimaryRuntimeSchema(t *testing.T) {
	r := GetProviderForRuntime("psql").Resources["oci_psql_db_system"].TerraformResource
	f := r.Schema["primary_db_instance_id"]
	if f == nil || f.Type != schema.TypeString || !f.Computed || f.Optional || f.Required {
		t.Fatalf("unexpected primary instance schema: %#v", f)
	}
}

func TestPsqlPrimaryObservation(t *testing.T) {
	var mu sync.Mutex
	primary, status, calls := "first", http.StatusOK, 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if r.URL.Path != "/dbSystems/db-system/primaryDbInstance" {
			t.Errorf("unexpected request path: %s", r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprintf(w, `{"dbInstanceId":%q}`, primary)
	}))
	defer server.Close()
	client := &psql.PostgresqlClient{BaseClient: common.DefaultBaseClientWithSigner(psqlTestSigner{})}
	client.Host, client.HTTPClient = server.URL, server.Client()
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
		GetObservation() (map[string]any, error)
	}{&cluster.PsqlDbSystem{}, &namespaced.PsqlDbSystem{}}
	for _, step := range []struct {
		name, primary string
		status        int
		want          string
	}{
		{"initial", "first", 200, "first"},
		{"failover", "second", 200, "second"},
		{"failure", "", 500, ""},
		{"recovery", "third", 200, "third"},
		{"empty", "", 200, ""},
	} {
		t.Run(step.name, func(t *testing.T) {
			mu.Lock()
			primary, status = step.primary, step.status
			before := calls
			mu.Unlock()
			var diagnostics diag.Diagnostics
			state, diagnostics = resource.RefreshWithoutUpgrade(context.Background(), state, psqlTestClients{client})
			if diagnostics.HasError() || state == nil {
				t.Fatalf("refresh: state=%v diagnostics=%v", state, diagnostics)
			}
			mu.Lock()
			gotCalls := calls - before
			mu.Unlock()
			if gotCalls != 1 {
				t.Fatalf("lookup calls = %d, want 1", gotCalls)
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
				got, err := obj.GetObservation()
				if err != nil {
					t.Fatal(err)
				}
				raw, err := json.Marshal(obj)
				if err != nil {
					t.Fatal(err)
				}
				if step.want == "" {
					if _, ok := got["primary_db_instance_id"]; ok || strings.Contains(string(raw), "primaryDbInstanceId") {
						t.Errorf("empty primary in status: %s, %#v", raw, got)
					}
				} else if got["primary_db_instance_id"] != step.want || !strings.Contains(string(raw), `"primaryDbInstanceId":"`+step.want+`"`) {
					t.Errorf("primary status: %s, %#v, want %q", raw, got, step.want)
				}
			}
		})
	}
	mu.Lock()
	before := calls
	mu.Unlock()
	nativeError = true
	if _, diagnostics := resource.RefreshWithoutUpgrade(context.Background(), state, psqlTestClients{client}); !diagnostics.HasError() {
		t.Error("native read error was lost")
	}
	nativeError, missing = false, true
	if deleted, diagnostics := resource.RefreshWithoutUpgrade(context.Background(), state, psqlTestClients{client}); diagnostics.HasError() || deleted != nil {
		t.Errorf("deleted state=%v diagnostics=%v", deleted, diagnostics)
	}
	mu.Lock()
	defer mu.Unlock()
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
	if lookupCalls != 11 {
		t.Errorf("lookup calls = %d, want 11", lookupCalls)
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

func TestPsqlPrimaryLookupParentCancellation(t *testing.T) {
	reached := make(chan struct{})
	client := &psql.PostgresqlClient{BaseClient: common.DefaultBaseClientWithSigner(psqlTestSigner{})}
	client.Host = "https://example.com"
	client.HTTPClient = psqlTestDispatcher(func(r *http.Request) (*http.Response, error) {
		close(reached)
		<-r.Context().Done()
		return nil, r.Context().Err()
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
