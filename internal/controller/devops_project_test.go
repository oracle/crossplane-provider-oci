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
	scheme "github.com/oracle/provider-oci/internal/apis/runtime/devops"
)

func TestProjectNotificationTopics(t *testing.T) {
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
				"reference": `{"topicIdRef":{"name":"events"}}`,
				"selector":  `{"topicIdSelector":{"matchLabels":{"role":"events"}}}`,
				"literal":   `{"topicId":"explicit"}`,
			} {
				t.Run(group+"/"+field+"/"+name, func(t *testing.T) {
					testProjectTopic(t, s, group, ns, field, config, name == "literal")
				})
			}
		}
	}
}

func testProjectTopic(t *testing.T, s *runtime.Scheme, group, ns, field, config string, literal bool) {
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
	type project interface {
		xpresource.Managed
		GetMergedParameters(bool) (map[string]any, error)
		LateInitialize([]byte) (bool, error)
	}
	p := object(group, "Project").(project)
	p.SetName("example")
	if err := json.Unmarshal([]byte(`{"spec":{"`+field+`":{"notificationConfig":[`+config+`]}}}`), p); err != nil {
		t.Fatal(err)
	}
	before := p.DeepCopyObject()
	topic := object(strings.Replace(group, "devops.", "ons.", 1), "NotificationTopic").(interface {
		xpresource.Managed
		SetObservation(map[string]any) error
	})
	topic.SetName("events")
	topic.SetLabels(map[string]string{"role": "events"})
	setID := func(id string) {
		t.Helper()
		if err := topic.SetObservation(map[string]any{"id": id}); err != nil {
			t.Fatal(err)
		}
	}
	setID("topic-id")
	c := fake.NewClientBuilder().WithScheme(s).WithStatusSubresource(topic).WithObjects(topic).WithInterceptorFuncs(interceptor.Funcs{
		Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, patch client.Patch, _ ...client.PatchOption) error {
			data, _ := patch.Data(obj)
			t.Errorf("unexpected reference write: %s", data)
			return nil
		},
	}).Build()
	var input project
	connector := devOpsProjectConnector(c, managed.ExternalConnectorFn(func(_ context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		input = mg.(project)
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
		expected := []any{map[string]any{"topic_id": want}}
		if !reflect.DeepEqual(params["notification_config"], expected) {
			t.Fatalf("Terraform parameters = %v, want %v", params, expected)
		}
		if !reflect.DeepEqual(p, before) {
			t.Fatal("resolution changed the declared project")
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
				t.Fatal("literal initProvider topic should retain normal late initialization")
			}
			return
		}
		if changed || !reflect.DeepEqual(p, before) {
			t.Fatal("late initialization changed the declared project")
		}
	}
	if literal {
		check("explicit")
		return
	}
	check("topic-id")
	check("topic-id")
	setID("replacement")
	if err := c.Status().Update(ctx, topic); err != nil {
		t.Fatal(err)
	}
	check("replacement")
	if ns != "" {
		p.SetNamespace("other")
		if _, err := connector.Connect(ctx, p); err == nil {
			t.Fatal("resolved topic in another namespace")
		}
		p.SetNamespace(ns)
	}
	if err := c.Delete(ctx, topic); err != nil {
		t.Fatal(err)
	}
	if _, err := connector.Connect(ctx, p); err == nil {
		t.Fatal("resolved missing topic")
	}
	now := metav1.Now()
	p.SetDeletionTimestamp(&now)
	if _, err := connector.Connect(ctx, p); err != nil {
		t.Fatalf("missing topic blocked deletion: %v", err)
	}
}
