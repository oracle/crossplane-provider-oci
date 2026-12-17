// Copyright (c) 2026, Oracle and/or its affiliates. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type lookupCache struct {
	client.Reader
}

var errReadFromCache = errors.New("read from cache")

func (lookupCache) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errReadFromCache
}

func TestMySQLSecretReadUsesNamedAPIRequest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/test-crossplane/secrets/mysql-admin" {
			http.Error(w, "only the named Secret GET is permitted", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"apiVersion":"v1","kind":"Secret","metadata":{"namespace":"test-crossplane","name":"mysql-admin"}}`)
	}))
	defer server.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)

	opts := mysqlClientOptions()
	opts.Scheme = scheme
	opts.Mapper = mapper
	opts.HTTPClient = server.Client()
	opts.Cache.Reader = lookupCache{}
	kube, err := client.New(&rest.Config{Host: server.URL}, opts)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	key := client.ObjectKey{Namespace: "test-crossplane", Name: "mysql-admin"}
	if err := kube.Get(ctx, key, &corev1.Secret{}); err != nil {
		t.Fatalf("get named Secret: %v", err)
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("API requests after Secret read = %d, want 1", got)
	}
	if err := kube.Get(ctx, key, &corev1.ConfigMap{}); !errors.Is(err, errReadFromCache) {
		t.Fatalf("ConfigMap read should use cache: %v", err)
	}
}
