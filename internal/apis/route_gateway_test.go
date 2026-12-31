// Copyright (c) 2026, Oracle and/or its affiliates. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package apis_test

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/oracle/provider-oci/internal/apis"
	networking "github.com/oracle/provider-oci/internal/apis/runtime/networking"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/kube-openapi/pkg/validation/spec"
	"k8s.io/kube-openapi/pkg/validation/strfmt"
	"k8s.io/kube-openapi/pkg/validation/validate"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

type routeTable interface {
	xpresource.Managed
	ResolveReferences(context.Context, client.Reader) error
	GetMergedParameters(bool) (map[string]any, error)
}

func TestRouteGateways(t *testing.T) {
	s := runtime.NewScheme()
	if err := networking.AddToSchemes.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := apis.BuildScheme(networking.AddToSchemes); err != nil {
		t.Fatal(err)
	}
	for group, namespace := range map[string]string{"networking.oci.upbound.io": "", "networking.oci.m.upbound.io": "routes"} {
		data, err := os.ReadFile("../../package/crds/" + group + "_routetables.yaml")
		if err != nil {
			t.Fatal(err)
		}
		var crd struct {
			Spec struct {
				Versions []struct {
					Schema struct {
						OpenAPIV3Schema spec.Schema
					}
				}
			}
		}
		if err := yaml.Unmarshal(data, &crd); err != nil {
			t.Fatal(err)
		}
		root := crd.Spec.Versions[0].Schema.OpenAPIV3Schema
		for _, field := range []string{"forProvider", "initProvider"} {
			t.Run(group+"/"+field, func(t *testing.T) {
				rules := root.Properties["spec"].Properties[field].Properties["routeRules"]
				testRouteRules(t, s, group, namespace, field, &rules)
			})
		}
	}
}

func testRouteRules(t *testing.T, s *runtime.Scheme, group, namespace, field string, rules *spec.Schema) {
	gv := schema.GroupVersion{Group: group, Version: "v1alpha1"}
	object := func(kind string) client.Object {
		obj, err := s.New(gv.WithKind(kind))
		if err != nil {
			t.Fatal(err)
		}
		o := obj.(client.Object)
		o.SetNamespace(namespace)
		o.SetName("shared")
		o.SetLabels(map[string]string{"role": "egress"})
		return o
	}
	table := func(input string, valid bool) routeTable {
		t.Helper()
		var items []any
		if err := json.Unmarshal([]byte("["+input+"]"), &items); err != nil {
			t.Fatal(err)
		}
		if err := validate.AgainstSchema(rules, items, strfmt.Default); (err == nil) != valid {
			t.Fatalf("unexpected schema result for %s: %v", input, err)
		}
		rt := object("RouteTable").(routeTable)
		if err := json.Unmarshal([]byte(`{"spec":{"`+field+`":{"routeRules":[`+input+`]}}}`), rt); err != nil {
			t.Fatal(err)
		}
		return rt
	}
	c := fake.NewClientBuilder().WithScheme(s).Build()
	check := func(rt routeTable, want ...string) {
		t.Helper()
		if err := rt.ResolveReferences(t.Context(), c); err != nil {
			t.Fatal(err)
		}
		params, err := rt.GetMergedParameters(true)
		if err != nil {
			t.Fatal(err)
		}
		got := params["route_rules"].([]any)
		if len(got) != len(want) {
			t.Fatalf("Terraform rules = %v, want IDs %v", got, want)
		}
		for i, id := range want {
			rule := got[i].(map[string]any)
			if len(rule) != 1 || rule["network_entity_id"] != id {
				t.Fatalf("Terraform rule %d = %v, want only network_entity_id=%s", i, rule, id)
			}
		}
	}

	check(table(`{"networkEntityId":"explicit"}`, true), "explicit")
	bad := table(`{"networkEntityKind":"Vcn","networkEntityIdRef":{"name":"shared"}}`, false)
	if err := bad.ResolveReferences(t.Context(), c); err == nil || !strings.Contains(err.Error(), "unsupported networkEntityKind") {
		t.Fatalf("unsupported target: %v", err)
	}

	// Earlier kinds have the same name and labels. Never fall back to them.
	for _, kind := range []string{"NatGateway", "InternetGateway", "ServiceGateway"} {
		ref := table(`{"networkEntityKind":"`+kind+`","networkEntityIdRef":{"name":"shared"}}`, true)
		sel := table(`{"networkEntityKind":"`+kind+`","networkEntityIdSelector":{"matchLabels":{"role":"egress"}}}`, true)
		for _, rt := range []routeTable{ref, sel} {
			if err := rt.ResolveReferences(t.Context(), c); err == nil {
				t.Fatalf("resolved missing %s", kind)
			}
		}
		gw := object(kind)
		if err := c.Create(t.Context(), gw); err != nil {
			t.Fatal(err)
		}
		if err := ref.ResolveReferences(t.Context(), c); err == nil {
			t.Fatalf("resolved %s without external name", kind)
		}
		meta.SetExternalName(gw, "id-"+kind)
		if err := c.Update(t.Context(), gw); err != nil {
			t.Fatal(err)
		}
		check(ref, "id-"+kind)
		check(sel, "id-"+kind)
	}
	check(table(`{"networkEntityId":"id-NatGateway","networkEntityIdRef":{"name":"shared"}}`, true), "id-NatGateway")
	check(table(`{"networkEntityIdRef":{"name":"shared"}}`, true), "id-NatGateway")
	// A table can mix a default NAT rule and a service gateway rule.
	check(table(`{"networkEntityIdRef":{"name":"shared"}},
		{"networkEntityKind":"ServiceGateway","networkEntityIdRef":{"name":"shared"}}`, true),
		"id-NatGateway", "id-ServiceGateway")
	check(table(`{"networkEntityIdSelector":{"matchLabels":{"role":"egress"}}}`, true), "id-NatGateway")
	check(table(`{"networkEntityKind":"InternetGateway","networkEntityId":"cached",
		"networkEntityIdRef":{"name":"shared"}}`, true), "cached")
	check(table(`{"networkEntityKind":"ServiceGateway","networkEntityId":"cached",
		"networkEntityIdSelector":{"policy":{"resolve":"Always"},"matchLabels":{"role":"egress"}}}`, true), "id-ServiceGateway")
}
