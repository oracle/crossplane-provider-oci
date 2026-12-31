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
	calls int
}

var errReadFromCache = errors.New("read from cache")

func (c *lookupCache) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	c.calls++
	return errReadFromCache
}

func TestPostgreSQLSecretReadUsesNamedAPIRequest(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.Method != http.MethodGet || r.URL.Path != "/api/v1/namespaces/test-crossplane/secrets/psql-admin" {
			http.Error(w, "only the named Secret GET is permitted", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"apiVersion":"v1","kind":"Secret","metadata":{"namespace":"test-crossplane","name":"psql-admin"}}`)
	}))
	defer server.Close()

	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{corev1.SchemeGroupVersion})
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("ConfigMap"), meta.RESTScopeNamespace)

	opts := psqlClientOptions()
	opts.Scheme = scheme
	opts.Mapper = mapper
	opts.HTTPClient = server.Client()
	cache := &lookupCache{}
	opts.Cache.Reader = cache
	kube, err := client.New(&rest.Config{Host: server.URL}, opts)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	key := client.ObjectKey{Namespace: "test-crossplane", Name: "psql-admin"}
	if err := kube.Get(ctx, key, &corev1.Secret{}); err != nil {
		t.Fatalf("get named Secret: %v", err)
	}
	if cache.calls != 0 || requests.Load() != 1 {
		t.Fatalf("Secret read: cache calls = %d, API requests = %d, want 0 and 1", cache.calls, requests.Load())
	}
	if err := kube.Get(ctx, key, &corev1.ConfigMap{}); !errors.Is(err, errReadFromCache) {
		t.Fatalf("ConfigMap read should use cache: %v", err)
	}
	if cache.calls != 1 || requests.Load() != 1 {
		t.Fatalf("after ConfigMap read: cache calls = %d, API requests = %d, want 1 and 1", cache.calls, requests.Load())
	}
}
