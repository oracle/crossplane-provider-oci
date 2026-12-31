// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WithRouteTableConnector supplies resolved route rules only to Upjet's Terraform
// input builder. Observe and late initialization still use the declared rules.
func WithRouteTableConnector(reader client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(routeTableConnector(reader, next))
}

func routeTableConnector(reader client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		table := mg.DeepCopyObject().(interface {
			xpresource.Managed
			ResolveRouteGateways(context.Context, client.Reader) error
		})
		if err := table.ResolveRouteGateways(ctx, reader); err != nil {
			return nil, err
		}
		return next.Connect(ctx, table)
	})
}
