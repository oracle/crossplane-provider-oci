// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WithDevOpsEnvironmentConnector supplies resolved NSG IDs only to Upjet's Terraform
// input builder. Observe and late initialization still use the declared network channels.
func WithDevOpsEnvironmentConnector(reader client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(devOpsEnvironmentConnector(reader, next))
}

func devOpsEnvironmentConnector(reader client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		if mg.GetDeletionTimestamp() != nil {
			return next.Connect(ctx, mg)
		}
		environment := mg.DeepCopyObject().(interface {
			xpresource.Managed
			ResolveEnvironmentNSGs(context.Context, client.Reader) error
		})
		if err := environment.ResolveEnvironmentNSGs(ctx, reader); err != nil {
			return nil, err
		}
		return next.Connect(ctx, environment)
	})
}
