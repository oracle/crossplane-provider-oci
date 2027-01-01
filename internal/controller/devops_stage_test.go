// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/oracle/provider-oci/internal/apis"
	scheme "github.com/oracle/provider-oci/internal/apis/runtime/devops"
)

func TestDeployStageNSGs(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToSchemes.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(scheme.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	for group, ns := range map[string]string{"devops.oci.upbound.io": "", "devops.oci.m.upbound.io": "region"} {
		for _, field := range []string{"forProvider", "initProvider"} {
			for name, config := range map[string]string{
				"reference":       `{"nsgIdsRefs":[{"name":"workload"},{"name":"logs"}]}`,
				"selector":        `{"nsgIdsSelector":{"matchLabels":{"role":"workload"}}}`,
				"idsAndRefs":      `{"nsgIds":["explicit"],"nsgIdsRefs":[{"name":"workload"}]}`,
				"refsAndSelector": `{"nsgIdsRefs":[{"name":"workload"}],"nsgIdsSelector":{"matchLabels":{"role":"workload"}}}`,
				"idsAndSelector":  `{"nsgIds":["explicit"],"nsgIdsSelector":{"matchLabels":{"role":"workload"}}}`,
				"literal":         `{"nsgIds":["explicit"]}`,
			} {
				t.Run(group+"/"+field+"/"+name, func(t *testing.T) {
					testStageNSGs(t, s, group, ns, field, config, name)
				})
			}
		}
	}
}

func testStageNSGs(t *testing.T, s *runtime.Scheme, group, ns, field, config, name string) {
	ctx := t.Context()
	object := func(group, kind string) xpresource.Managed {
		obj, err := s.New(schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		o := obj.(xpresource.Managed)
		o.SetNamespace(ns)
		return o
	}
	type stage interface {
		xpresource.Managed
		GetMergedParameters(bool) (map[string]any, error)
		LateInitialize([]byte) (bool, error)
	}
	p := object(group, "DeployStage").(stage)
	p.SetName("example")
	if err := json.Unmarshal([]byte(`{"spec":{"`+field+`":{"containerConfig":[{"networkChannel":[`+config+`]}]}}}`), p); err != nil {
		t.Fatal(err)
	}
	before := p.DeepCopyObject()
	nsg := object(strings.Replace(group, "devops.", "networking.", 1), "NetworkSecurityGroup")
	nsg.SetName("workload")
	nsg.SetLabels(map[string]string{"role": "workload"})
	meta.SetExternalName(nsg, "nsg-id")
	logs := nsg.DeepCopyObject().(xpresource.Managed)
	logs.SetName("logs")
	logs.SetLabels(nil)
	meta.SetExternalName(logs, "logs-id")
	c := fake.NewClientBuilder().WithScheme(s).WithObjects(nsg, logs).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
			data, _ := patch.Data(obj)
			t.Errorf("unexpected reference write: %s", data)
			return nil
		},
	}).Build()
	var input stage
	connector := devOpsStageConnector(c, managed.ExternalConnectorFn(func(_ context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		input = mg.(stage)
		return nil, nil
	}))
	if strings.Contains(name, "And") {
		if _, err := connector.Connect(ctx, p); err == nil || !strings.Contains(err.Error(), "specify only one") || input != nil {
			t.Fatalf("expected mixed NSG inputs to fail before connecting, got %v", err)
		}
		return
	}
	check := func(want string) {
		t.Helper()
		if err := managed.NewAPISimpleReferenceResolver(c).ResolveReferences(ctx, p); err != nil {
			t.Fatal(err)
		}
		if _, err := connector.Connect(ctx, p); err != nil {
			t.Fatal(err)
		}
		params, err := input.GetMergedParameters(true)
		if err != nil {
			t.Fatal(err)
		}
		ids := []any{want}
		if name == "reference" {
			ids = append(ids, "logs-id")
		}
		expected := []any{map[string]any{"network_channel": []any{map[string]any{"nsg_ids": ids}}}}
		if !reflect.DeepEqual(params["container_config"], expected) {
			t.Fatalf("Terraform parameters = %v, want %v", params, expected)
		}
		if !reflect.DeepEqual(p, before) {
			t.Fatal("resolution changed the declared stage")
		}
		state, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		changed, err := p.LateInitialize(state)
		if err != nil {
			t.Fatal(err)
		}
		if name == "literal" && field == "initProvider" {
			if !changed {
				t.Fatal("literal initProvider NSG should retain normal late initialization")
			}
			return
		}
		if changed || !reflect.DeepEqual(p, before) {
			t.Fatal("late initialization changed the declared stage")
		}
	}
	if name == "literal" {
		check("explicit")
		return
	}
	check("nsg-id")
	check("nsg-id")
	meta.SetExternalName(nsg, "replacement")
	if err := c.Update(ctx, nsg); err != nil {
		t.Fatal(err)
	}
	check("replacement")
	if ns != "" {
		p.SetNamespace("other")
		if _, err := connector.Connect(ctx, p); err == nil {
			t.Fatal("resolved NSG in another namespace")
		}
		p.SetNamespace(ns)
	}
	if err := c.Delete(ctx, nsg); err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Connect(ctx, p); err == nil {
		t.Fatal("resolved missing NSG")
	}
	now := metav1.Now()
	p.SetDeletionTimestamp(&now)
	if _, err := connector.Connect(ctx, p); err != nil {
		t.Fatalf("missing NSG blocked deletion: %v", err)
	}
}
