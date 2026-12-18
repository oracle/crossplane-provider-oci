// Copyright (c) 2026, Oracle and/or its affiliates. All rights reserved.
// Licensed under the Apache License, Version 2.0.

package main

import (
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func mysqlClientOptions() client.Options {
	// A named credential lookup should use the namespace's Secret get
	// permission without starting a cluster-wide Secret informer.
	return client.Options{Cache: &client.CacheOptions{
		DisableFor: []client.Object{&corev1.Secret{}},
	}}
}
