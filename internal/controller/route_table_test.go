// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"
	"encoding/json"
	"reflect"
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
	scheme "github.com/oracle/provider-oci/internal/apis/runtime/networking"
)

func TestRouteRuleReferences(t *testing.T) {
	type routeTable interface {
		xpresource.Managed
		GetMergedParameters(bool) (map[string]any, error)
		LateInitialize([]byte) (bool, error)
	}
	s := runtime.NewScheme()
	if err := scheme.AddToSchemes.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(scheme.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	for group, namespace := range map[string]string{"networking.oci.upbound.io": "", "networking.oci.m.upbound.io": "routes"} {
		object := func(kind string) xpresource.Managed {
			obj, err := s.New(schema.GroupVersionKind{Group: group, Version: "v1alpha1", Kind: kind})
			if err != nil {
				t.Fatal(err)
			}
			o := obj.(xpresource.Managed)
			o.SetNamespace(namespace)
			o.SetName("nat")
			return o
		}
		for _, field := range []string{"forProvider", "initProvider"} {
			t.Run(group+"/"+field, func(t *testing.T) {
				gw := object("NatGateway")
				gw.SetLabels(map[string]string{"role": "egress"})
				meta.SetExternalName(gw, "id-nat")
				c := fake.NewClientBuilder().WithScheme(s).WithObjects(gw).WithInterceptorFuncs(interceptor.Funcs{
					Patch: func(_ context.Context, _ client.WithWatch, obj client.Object, p client.Patch, _ ...client.PatchOption) error {
						data, _ := p.Data(obj)
						t.Errorf("unexpected reference write: %s", data)
						return nil
					},
				}).Build()
				rt := object("RouteTable").(routeTable)
				if err := json.Unmarshal([]byte(`{"spec":{"`+field+`":{"routeRules":[
					{"networkEntityIdRef":{"name":"nat"}},
					{"networkEntityIdSelector":{"matchLabels":{"role":"egress"}}},
					{"networkEntityId":"explicit"}
				]}}}`), rt); err != nil {
					t.Fatal(err)
				}
				before := rt.DeepCopyObject()
				if err := managed.NewAPISimpleReferenceResolver(c).ResolveReferences(t.Context(), rt); err != nil {
					t.Fatal(err)
				}
				var input xpresource.Managed
				connector := routeTableConnector(c, managed.ExternalConnectorFn(func(_ context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
					input = mg
					return nil, nil
				}))
				check := func(want string) {
					t.Helper()
					if _, err := connector.Connect(t.Context(), rt); err != nil {
						t.Fatal(err)
					}
					params, err := input.(routeTable).GetMergedParameters(true)
					if err != nil {
						t.Fatal(err)
					}
					expected := []any{
						map[string]any{"network_entity_id": want},
						map[string]any{"network_entity_id": want},
						map[string]any{"network_entity_id": "explicit"},
					}
					if !reflect.DeepEqual(params["route_rules"], expected) {
						t.Fatalf("Terraform rules = %v, want %v", params["route_rules"], expected)
					}
					state, err := json.Marshal(params)
					if err != nil {
						t.Fatal(err)
					}
					changed, err := rt.LateInitialize(state)
					if err != nil || changed || !reflect.DeepEqual(before, rt) {
						t.Fatalf("declared rules changed during resolution or late initialization: %v", err)
					}
				}
				check("id-nat")
				meta.SetExternalName(gw, "replacement")
				if err := c.Update(t.Context(), gw); err != nil {
					t.Fatal(err)
				}
				check("replacement")
				if err := c.Delete(t.Context(), gw); err != nil {
					t.Fatal(err)
				}
				if _, err := connector.Connect(t.Context(), rt); err == nil {
					t.Fatal("resolved missing gateway")
				}
				now := metav1.Now()
				rt.SetDeletionTimestamp(&now)
				if _, err := connector.Connect(t.Context(), rt); err != nil {
					t.Fatalf("missing gateway blocked deletion: %v", err)
				}
			})
		}
	}
}
