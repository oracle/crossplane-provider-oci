// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WithDevOpsStageConnector supplies resolved NSG IDs only to Upjet's Terraform
// input builder. Observe and late initialization still use the declared network channels.
func WithDevOpsStageConnector(reader client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(devOpsStageConnector(reader, next))
}

func devOpsStageConnector(reader client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		stage := mg.DeepCopyObject().(interface {
			xpresource.Managed
			ResolveStageNSGs(context.Context, client.Reader) error
		})
		if err := stage.ResolveStageNSGs(ctx, reader); err != nil {
			return nil, err
		}
		return next.Connect(ctx, stage)
	})
}
