// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WithLogConnector resolves Project OCIDs on the Terraform input copy so
// reconciliation preserves the declared log source.
func WithLogConnector(reader client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(logConnector(reader, next))
}

func logConnector(reader client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		if mg.GetDeletionTimestamp() != nil {
			return next.Connect(ctx, mg)
		}
		logCopy := mg.DeepCopyObject().(interface {
			xpresource.Managed
			ResolveLogSources(context.Context, client.Reader) error
		})
		if err := logCopy.ResolveLogSources(ctx, reader); err != nil {
			return nil, err
		}
		return next.Connect(ctx, logCopy)
	})
}
