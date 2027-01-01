// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

package controller

import (
	"context"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// WithDevOpsProjectConnector supplies resolved notification topics only to Upjet's Terraform
// input builder. Observe and late initialization still use the declared notification configuration.
func WithDevOpsProjectConnector(reader client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(devOpsProjectConnector(reader, next))
}

func devOpsProjectConnector(reader client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		project := mg.DeepCopyObject().(interface {
			xpresource.Managed
			ResolveNotificationTopics(context.Context, client.Reader) error
		})
		if err := project.ResolveNotificationTopics(ctx, reader); err != nil {
			return nil, err
		}
		return next.Connect(ctx, project)
	})
}
