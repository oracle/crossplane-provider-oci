// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package devopsartifact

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
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/oracle/provider-oci/internal/apis"
	scheme "github.com/oracle/provider-oci/internal/apis/runtime/devops"
)

type stageInput interface {
	xp.Managed
	GetMergedParameters(bool) (map[string]any, error)
	LateInitialize([]byte) (bool, error)
}

type artifactCase struct{ kind, field, key string }

func TestOrderedArtifacts(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToSchemes.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(scheme.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	for group, ns := range map[string]string{"devops.oci.upbound.io": "", "devops.oci.m.upbound.io": "region"} {
		for _, block := range []string{"forProvider", "initProvider"} {
			for _, tc := range []artifactCase{
				{"OKE_HELM_CHART_DEPLOYMENT", "valuesArtifactIds", "values_artifact_ids"},
				{"OKE_DEPLOYMENT", "kubernetesManifestDeployArtifactIds", "kubernetes_manifest_deploy_artifact_ids"},
			} {
				t.Run(group+"/"+block+"/"+tc.kind, func(t *testing.T) {
					testArtifacts(t, s, group, ns, block, tc)
				})
			}
		}
	}
}

func testArtifacts(t *testing.T, s *runtime.Scheme, group, ns, block string, tc artifactCase) {
	ctx := t.Context()
	object := func(kind, name string) xp.Managed {
		obj, err := s.New(schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		m := obj.(xp.Managed)
		m.SetNamespace(ns)
		m.SetName(name)
		return m
	}
	artifact := func(name, id string) xp.Managed {
		m := object("DeployArtifact", name)
		if err := m.(interface{ SetObservation(map[string]any) error }).SetObservation(map[string]any{"id": id}); err != nil {
			t.Fatal(err)
		}
		return m
	}
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(artifact("defaults", "z"), artifact("custom", "a"), artifact("pending", "")).Build()
	var input stageInput
	conn := connector(c, managed.ExternalConnectorFn(func(_ context.Context, mg xp.Managed) (managed.ExternalClient, error) {
		input = mg.(stageInput)
		return nil, nil
	}))
	stage := func(fields string) stageInput {
		p := object("DeployStage", "example").(stageInput)
		if err := json.Unmarshal([]byte(`{"spec":{"`+block+`":{"deployStageType":"`+tc.kind+`",`+fields+`}}}`), p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	refs := `"` + tc.field + `Refs":`
	ids := `"` + tc.field + `":["z","a"]`
	forward := refs + `[{"name":"defaults"},{"name":"custom"}]`
	reverse := refs + `[{"name":"custom"},{"name":"defaults"}]`
	check := func(p stageInput, want []any) {
		t.Helper()
		before := p.DeepCopyObject()
		// Upjet still late-initializes the unrelated stage type.
		if block == "initProvider" {
			if err := json.Unmarshal([]byte(`{"spec":{"forProvider":{"deployStageType":"`+tc.kind+`"}}}`), before); err != nil {
				t.Fatal(err)
			}
		}
		if err := managed.NewAPISimpleReferenceResolver(c).ResolveReferences(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Connect(ctx, p); err != nil {
			t.Fatal(err)
		}
		params, err := input.GetMergedParameters(true)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(params[tc.key], want) {
			t.Fatalf("got %v, want %v", params, want)
		}
		state, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := p.LateInitialize(state); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(before, p) {
			t.Fatal("reconciliation changed the declared artifact inputs")
		}
	}
	p := stage(forward)
	check(p, []any{"z", "a"})
	check(p, []any{"z", "a"})
	check(stage(reverse), []any{"a", "z"})
	if _, err := conn.Connect(ctx, stage(ids)); err != nil {
		t.Fatal(err)
	}
	params, err := input.GetMergedParameters(true)
	if err != nil || !reflect.DeepEqual(params[tc.key], []any{"z", "a"}) {
		t.Fatalf("literal IDs: %v, %v", params, err)
	}
	for _, bad := range []string{forward + "," + ids, refs + `[{"name":"defaults"},{"name":"missing"}]`, refs + `[{"name":"defaults"},{"name":"pending"}]`} {
		input = nil
		if _, err := conn.Connect(ctx, stage(bad)); err == nil || input != nil {
			t.Fatalf("accepted %s", bad)
		}
	}
	other := "initProvider"
	if block == "initProvider" {
		other = "forProvider"
	}
	for _, fields := range []string{ids, reverse} {
		mixed := stage(forward)
		if err := json.Unmarshal([]byte(`{"spec":{"`+other+`":{`+fields+`}}}`), mixed); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.Connect(ctx, mixed); err == nil {
			t.Fatal("accepted split artifact inputs")
		}
	}
	gone := stage(refs + `[{"name":"missing"}]`)
	now := metav1.Now()
	gone.SetDeletionTimestamp(&now)
	if _, err := conn.Connect(ctx, gone); err != nil {
		t.Fatal(err)
	}
}
