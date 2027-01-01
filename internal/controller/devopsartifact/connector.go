// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

// Package devopsartifact resolves ordered DeployStage inputs for Terraform.
package devopsartifact

import (
	"context"
	"fmt"

	v1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reference"
	xp "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cluster "github.com/oracle/provider-oci/apis/cluster/devops/v1alpha1"
	ns "github.com/oracle/provider-oci/apis/namespaced/devops/v1alpha1"
)

// WithConnector keeps resolved OCIDs on the copy used to build Terraform inputs.
func WithConnector(c client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(connector(c, next))
}

func connector(c client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xp.Managed) (managed.ExternalClient, error) {
		if mg.GetDeletionTimestamp() != nil {
			return next.Connect(ctx, mg)
		}
		copy := mg.DeepCopyObject().(xp.Managed)
		if err := resolve(ctx, c, copy); err != nil {
			return nil, err
		}
		return next.Connect(ctx, copy)
	})
}

func resolve(ctx context.Context, c client.Reader, mg xp.Managed) error {
	switch stage := mg.(type) {
	case *cluster.DeployStage:
		fp, ip := &stage.Spec.ForProvider, &stage.Spec.InitProvider
		kind := fp.DeployStageType
		if kind == nil {
			kind = ip.DeployStageType
		}
		r := reference.NewAPIResolver(c, stage)
		lookup := func(ref v1.Reference) (string, error) {
			artifact := &cluster.DeployArtifact{}
			rsp, err := r.Resolve(ctx, reference.ResolutionRequest{Reference: &ref, Namespace: stage.GetNamespace(), Extract: resource.ExtractResourceID(), To: reference.To{Managed: artifact, List: &cluster.DeployArtifactList{}}})
			if err != nil {
				return "", err
			}
			if artifact.GetDeletionTimestamp() != nil || artifact.GetCondition(v1.TypeReady).Status == "False" {
				return "", fmt.Errorf("artifact is not ready")
			}
			return rsp.ResolvedValue, nil
		}
		if err := ordered(kind, "OKE_HELM_CHART_DEPLOYMENT", "valuesArtifactIds", &fp.ValuesArtifactIds, fp.ValuesArtifactIdsRefs, &ip.ValuesArtifactIds, ip.ValuesArtifactIdsRefs, lookup); err != nil {
			return err
		}
		return ordered(kind, "OKE_DEPLOYMENT", "kubernetesManifestDeployArtifactIds", &fp.KubernetesManifestDeployArtifactIds, fp.KubernetesManifestDeployArtifactIdsRefs, &ip.KubernetesManifestDeployArtifactIds, ip.KubernetesManifestDeployArtifactIdsRefs, lookup)
	case *ns.DeployStage:
		fp, ip := &stage.Spec.ForProvider, &stage.Spec.InitProvider
		kind := fp.DeployStageType
		if kind == nil {
			kind = ip.DeployStageType
		}
		r := reference.NewAPINamespacedResolver(c, stage)
		lookup := func(ref v1.NamespacedReference) (string, error) {
			artifact := &ns.DeployArtifact{}
			rsp, err := r.Resolve(ctx, reference.NamespacedResolutionRequest{Reference: &ref, Namespace: stage.GetNamespace(), Extract: resource.ExtractResourceID(), To: reference.To{Managed: artifact, List: &ns.DeployArtifactList{}}})
			if err != nil {
				return "", err
			}
			if artifact.GetDeletionTimestamp() != nil || artifact.GetCondition(v1.TypeReady).Status == "False" {
				return "", fmt.Errorf("artifact is not ready")
			}
			return rsp.ResolvedValue, nil
		}
		if err := ordered(kind, "OKE_HELM_CHART_DEPLOYMENT", "valuesArtifactIds", &fp.ValuesArtifactIds, fp.ValuesArtifactIdsRefs, &ip.ValuesArtifactIds, ip.ValuesArtifactIdsRefs, lookup); err != nil {
			return err
		}
		return ordered(kind, "OKE_DEPLOYMENT", "kubernetesManifestDeployArtifactIds", &fp.KubernetesManifestDeployArtifactIds, fp.KubernetesManifestDeployArtifactIdsRefs, &ip.KubernetesManifestDeployArtifactIds, ip.KubernetesManifestDeployArtifactIdsRefs, lookup)
	default:
		return fmt.Errorf("expected DeployStage, got %T", mg)
	}
}

// Resolve each reference in place in the sequence. Never pass a partial list
// to Terraform when an artifact is missing or has no OCID yet.
func ordered[R any](kind *string, want, field string, ids *[]*string, refs []R, initIDs *[]*string, initRefs []R, lookup func(R) (string, error)) error {
	if len(refs) == 0 && len(initRefs) == 0 {
		return nil
	}
	if len(*ids) > 0 || len(*initIDs) > 0 {
		return fmt.Errorf("specify either %s or %sRefs", field, field)
	}
	if len(refs) > 0 && len(initRefs) > 0 {
		return fmt.Errorf("specify %sRefs in only one provider block", field)
	}
	if reference.FromPtrValue(kind) != want {
		return fmt.Errorf("%sRefs requires %s", field, want)
	}
	if len(initRefs) > 0 {
		ids, refs = initIDs, initRefs
	}
	resolved := make([]*string, len(refs))
	for i, ref := range refs {
		id, err := lookup(ref)
		if err != nil {
			return fmt.Errorf("%sRefs[%d]: %w", field, i, err)
		}
		if id == "" {
			return fmt.Errorf("%sRefs[%d]: artifact has no OCID", field, i)
		}
		resolved[i] = &id
	}
	*ids = resolved
	return nil
}
