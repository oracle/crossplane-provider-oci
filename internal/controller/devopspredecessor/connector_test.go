// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package devopspredecessor

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xp "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/oracle/provider-oci/internal/apis"
	scheme "github.com/oracle/provider-oci/internal/apis/runtime/devops"
)

type stageInput interface {
	xp.Managed
	SetObservation(map[string]any) error
	ResolveReferences(context.Context, client.Reader) error
	GetMergedParameters(bool) (map[string]any, error)
	LateInitialize([]byte) (bool, error)
}

func TestPredecessors(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToSchemes.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(scheme.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	for group, ns := range map[string]string{"devops.oci.upbound.io": "", "devops.oci.m.upbound.io": "region"} {
		for _, block := range []string{"forProvider", "initProvider"} {
			t.Run(group+"/"+block, func(t *testing.T) { testPredecessors(t, s, group, ns, block) })
		}
	}
}

func testPredecessors(t *testing.T, s *runtime.Scheme, group, ns, block string) {
	ctx := t.Context()
	object := func(kind, name, id, pipeline string) xp.Managed {
		obj, err := s.New(schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		m := obj.(xp.Managed)
		m.SetName(name)
		m.SetNamespace(ns)
		m.SetLabels(map[string]string{"stage": name})
		if id != "" {
			obs := map[string]any{"id": id}
			if pipeline != "" {
				obs["deploy_pipeline_id"] = pipeline
			}
			if err := m.(interface{ SetObservation(map[string]any) error }).SetObservation(obs); err != nil {
				t.Fatal(err)
			}
		}
		return m
	}
	pipeline := object("DeployPipeline", "release", "pipeline-id", "")
	backend := object("DeployStage", "release", "backend-id", "pipeline-id")
	frontend := object("DeployStage", "frontend", "frontend-id", "pipeline-id")
	foreign := object("DeployStage", "foreign", "foreign-id", "another")
	foreign.SetLabels(backend.GetLabels())
	self := object("DeployStage", "current", "current-id", "pipeline-id")
	pending := object("DeployStage", "pending", "", "")
	if err := pending.(interface{ SetObservation(map[string]any) error }).SetObservation(map[string]any{"deploy_pipeline_id": "pipeline-id"}); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(pipeline, backend, frontend, foreign, self, pending).Build()
	var input stageInput
	conn := connector(c, managed.ExternalConnectorFn(func(_ context.Context, mg xp.Managed) (managed.ExternalClient, error) {
		input = mg.(stageInput)
		return nil, nil
	}))
	stage := func(items string) stageInput {
		p := object("DeployStage", "current", "", "").(stageInput)
		raw := `{"spec":{"forProvider":{"deployPipelineIdRef":{"name":"release"}}}}`
		if err := json.Unmarshal([]byte(raw), p); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(`{"spec":{"`+block+`":{"deployStagePredecessorCollection":[{"items":[`+items+`]}]}}}`), p); err != nil {
			t.Fatal(err)
		}
		if err := p.ResolveReferences(ctx, c); err != nil {
			t.Fatal(err)
		}
		return p
	}
	const root = `{"id":"Pipeline"}`
	const ref = `{"idRef":{"name":"release"}}`
	const sel = `{"idSelector":{"matchLabels":{"stage":"release"}}}`
	for _, tc := range []struct {
		items string
		want  []string
	}{
		{root, []string{"pipeline-id"}},
		{ref, []string{"backend-id"}},
		{sel, []string{"backend-id"}},
		{ref + `,{"idRef":{"name":"frontend"}}`, []string{"backend-id", "frontend-id"}},
		{`{"id":"direct"}`, []string{"direct"}},
	} {
		p := stage(tc.items)
		before := p.DeepCopyObject()
		for i := 0; i < 2; i++ {
			if _, err := conn.Connect(ctx, p); err != nil {
				t.Fatal(err)
			}
			params, err := input.GetMergedParameters(true)
			if err != nil {
				t.Fatal(err)
			}
			items := []any{}
			for _, id := range tc.want {
				items = append(items, map[string]any{"id": id})
			}
			expected := []any{map[string]any{"items": items}}
			if !reflect.DeepEqual(params["deploy_stage_predecessor_collection"], expected) {
				t.Fatalf("%s: got %v, want %v", tc.items, params, expected)
			}
			if tc.items != `{"id":"direct"}` {
				state, err := json.Marshal(params)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := p.LateInitialize(state); err != nil {
					t.Fatal(err)
				}
			}
			if !reflect.DeepEqual(p, before) {
				t.Fatal("changed declared predecessor")
			}
		}
	}
	if ns != "" {
		for _, item := range []string{ref, sel} {
			other := stage(item)
			other.SetNamespace("other")
			if _, err := conn.Connect(ctx, other); err == nil {
				t.Fatal("resolved a predecessor outside the default namespace")
			}
		}
	}
	for _, bad := range []string{
		`{"idRef":{"name":"pending"}}`, `{"idSelector":{"matchLabels":{"stage":"current"}}}`,
		`{"idRef":{"name":"missing"}}`, `{"idRef":{"name":"current"}}`, `{"idRef":{"name":"foreign"}}`,
		`{"id":"direct","idRef":{"name":"release"}}`, `{"idSelector":{}}`, `{"idSelector":{"matchLabels":{"stage":"missing"}}}`,
		`{"idRef":{"name":"release"},"idSelector":{}}`, root + "," + ref,
	} {
		input = nil
		if _, err := conn.Connect(ctx, stage(bad)); err == nil || input != nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	p := stage(ref)
	if err := c.Delete(ctx, backend); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Connect(ctx, p); err == nil {
		t.Fatal("used missing predecessor")
	}
	checkIDs := func(q stageInput, want string) {
		t.Helper()
		before := q.DeepCopyObject()
		if _, err := conn.Connect(ctx, q); err != nil {
			t.Fatal(err)
		}
		params, err := input.GetMergedParameters(true)
		if err != nil {
			t.Fatal(err)
		}
		expected := []any{map[string]any{"items": []any{map[string]any{"id": want}}}}
		if !reflect.DeepEqual(params["deploy_stage_predecessor_collection"], expected) || !reflect.DeepEqual(q, before) {
			t.Fatalf("expected only %q on the Terraform copy, got %v", want, params)
		}
	}
	if err := p.SetObservation(map[string]any{"id": "current-id", "deploy_stage_predecessor_collection": []any{map[string]any{"items": []any{map[string]any{"id": "original-id"}}}}}); err != nil {
		t.Fatal(err)
	}
	if block == "initProvider" {
		checkIDs(p, "original-id")
	} else if _, err := conn.Connect(ctx, p); err == nil {
		t.Fatal("observed state must not bypass forProvider resolution")
	}
	for _, invalid := range []string{
		`{"idRef":{"name":"foreign","policy":{"resolution":"Optional"}}}`,
		`{"idSelector":{"policy":{"resolution":"Optional"}}}`,
	} {
		if _, err := conn.Connect(ctx, stage(invalid+`,{"id":"direct"}`)); err == nil {
			t.Fatal("optional resolution must not hide an invalid predecessor")
		}
	}
	for _, optional := range []string{
		`{"idRef":{"name":"missing","policy":{"resolution":"Optional"}}}`,
		`{"idSelector":{"matchLabels":{"stage":"missing"},"policy":{"resolution":"Optional"}}}`,
	} {
		q := stage(optional + `,{"idRef":{"name":"frontend"}}`)
		checkIDs(q, "frontend-id")
		if _, err := conn.Connect(ctx, stage(optional)); err == nil {
			t.Fatal("accepted an empty predecessor list")
		}
	}
	now := metav1.Now()
	p.SetDeletionTimestamp(&now)
	if _, err := conn.Connect(ctx, p); err != nil {
		t.Fatal(err)
	}
}
