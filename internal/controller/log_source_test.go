// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	"github.com/oracle/provider-oci/internal/apis"
	scheme "github.com/oracle/provider-oci/internal/apis/runtime/logging"
)

func TestLogSources(t *testing.T) {
	s := runtime.NewScheme()
	if err := scheme.AddToSchemes.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(scheme.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	for group, ns := range map[string]string{"logging.oci.upbound.io": "", "logging.oci.m.upbound.io": "region"} {
		for _, field := range []string{"forProvider", "initProvider"} {
			t.Run(group+"/"+field+"/invalid", func(t *testing.T) {
				testInvalidLogSources(t, s, group, field)
			})
			t.Run(group+"/"+field+"/otherService", func(t *testing.T) {
				testLogSource(t, s, group, ns, field, "objectstorage", `{"resource":"explicit"}`, true)
			})
			for name, config := range map[string]string{
				"reference": `{"resourceRef":{"name":"events"}}`,
				"selector":  `{"resourceSelector":{"matchLabels":{"role":"events"}}}`,
				"literal":   `{"resource":"explicit"}`,
			} {
				t.Run(group+"/"+field+"/"+name, func(t *testing.T) {
					testLogSource(t, s, group, ns, field, "devops", config, name == "literal")
				})
			}
		}
	}
}

func testInvalidLogSources(t *testing.T, s *runtime.Scheme, group, field string) {
	t.Helper()
	c := fake.NewClientBuilder().WithScheme(s).Build()
	connector := logConnector(c, managed.ExternalConnectorFn(func(context.Context, xpresource.Managed) (managed.ExternalClient, error) {
		t.Fatal("invalid source reached Terraform")
		return nil, nil
	}))
	for _, tc := range []struct{ source, want string }{
		{`"resource":"id","resourceRef":{"name":"build"}`, "only one"},
		{`"resource":"id","resourceSelector":{}`, "only one"},
		{`"resourceRef":{"name":"build"},"resourceSelector":{}`, "only one"},
		{`"service":"objectstorage","sourceType":"OCISERVICE","resourceRef":{"name":"build"}`, "require service devops"},
		{`"service":"devops","sourceType":"OTHER","resourceSelector":{}`, "require service devops"},
	} {
		obj, err := s.New(schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: "Log"})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(`{"spec":{"`+field+`":{"configuration":[{"source":[{`+tc.source+`}]}]}}}`), obj); err != nil {
			t.Fatal(err)
		}
		if _, err := connector.Connect(t.Context(), obj.(xpresource.Managed)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("source %s: got %v, want %q", tc.source, err, tc.want)
		}
	}
}

func testLogSource(t *testing.T, s *runtime.Scheme, group, ns, field, service, config string, literal bool) {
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
	type logResource interface {
		xpresource.Managed
		ResolveReferences(context.Context, client.Reader) error
		GetMergedParameters(bool) (map[string]any, error)
		LateInitialize([]byte) (bool, error)
	}
	p := object(group, "Log").(logResource)
	p.SetName("example")
	config = `{"category":"all","sourceType":"OCISERVICE","service":"` + service + `",` + config[1:]
	if err := json.Unmarshal([]byte(`{"spec":{"`+field+`":{"configuration":[{"source":[`+config+`]}]}}}`), p); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"spec":{"forProvider":{"logGroupIdRef":{"name":"logs"}}}}`), p); err != nil {
		t.Fatal(err)
	}
	logGroup := object(group, "LogGroup").(interface {
		xpresource.Managed
		SetObservation(map[string]any) error
	})
	logGroup.SetName("logs")
	if err := logGroup.SetObservation(map[string]any{"id": "group-id"}); err != nil {
		t.Fatal(err)
	}
	project := object(strings.Replace(group, "logging.", "devops.", 1), "Project").(interface {
		xpresource.Managed
		SetObservation(map[string]any) error
	})
	project.SetName("events")
	project.SetLabels(map[string]string{"role": "events"})
	setID := func(id string) {
		t.Helper()
		if err := project.SetObservation(map[string]any{"id": id}); err != nil {
			t.Fatal(err)
		}
	}

	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(project).WithObjects(project, logGroup).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
			data, _ := patch.Data(obj)
			t.Errorf("unexpected reference write: %s", data)
			return nil
		},
	}).Build()
	// The existing Log Group reference must resolve even before the Project has an ID.
	if err := p.ResolveReferences(ctx, c); err != nil {
		t.Fatal(err)
	}
	before := p.DeepCopyObject()
	var input logResource
	connector := logConnector(c, managed.ExternalConnectorFn(func(_ context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		input = mg.(logResource)
		return nil, nil
	}))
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
		expected := []any{map[string]any{"source": []any{map[string]any{"resource": want, "service": service, "source_type": "OCISERVICE", "category": "all"}}}}
		if params["log_group_id"] != "group-id" || !reflect.DeepEqual(params["configuration"], expected) {
			t.Fatalf("Terraform parameters = %v, want %v", params, expected)
		}
		if !reflect.DeepEqual(p, before) {
			t.Fatal("resolution changed the declared Log")
		}
		state, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		changed, err := p.LateInitialize(state)
		if err != nil {
			t.Fatal(err)
		}
		if literal && field == "initProvider" {
			if !changed {
				t.Fatal("literal initProvider resource should retain normal late initialization")
			}
			return
		}
		if changed || !reflect.DeepEqual(p, before) {
			t.Fatal("late initialization changed the declared Log")
		}
	}
	if literal {
		check("explicit")
		return
	}
	if _, err := connector.Connect(ctx, p); err == nil {
		t.Fatal("accepted Project without OCID")
	}
	setID("project-id")
	if err := c.Status().Update(ctx, project); err != nil {
		t.Fatal(err)
	}
	check("project-id")
	check("project-id")
	setID("replacement")
	if err := c.Status().Update(ctx, project); err != nil {
		t.Fatal(err)
	}
	check("replacement")
	if ns != "" {
		p.SetNamespace("other")
		if _, err := connector.Connect(ctx, p); err == nil {
			t.Fatal("resolved project in another namespace")
		}
		p.SetNamespace(ns)
	}
	if err := c.Delete(ctx, project); err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Connect(ctx, p); err == nil {
		t.Fatal("resolved missing project")
	}
	now := metav1.Now()
	p.SetDeletionTimestamp(&now)
	if _, err := connector.Connect(ctx, p); err != nil {
		t.Fatalf("missing project blocked deletion: %v", err)
	}
}
