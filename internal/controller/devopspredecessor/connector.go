// Copyright (c) 2026, Oracle and/or its affiliates.  All rights reserved.

// Package devopspredecessor resolves the pipeline root and stage dependencies.
package devopspredecessor

import (
	"context"
	"fmt"

	v1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reference"
	xp "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	cluster "github.com/oracle/provider-oci/apis/cluster/devops/v1alpha1"
	ns "github.com/oracle/provider-oci/apis/namespaced/devops/v1alpha1"
)

// WithConnector resolves predecessors after the regular pipeline lookup.
// Only the Terraform input copy receives the resolved predecessor OCIDs.
func WithConnector(reader client.Reader, next managed.ExternalConnecter) managed.ReconcilerOption {
	return managed.WithExternalConnecter(connector(reader, next))
}

func connector(reader client.Reader, next managed.ExternalConnecter) managed.ExternalConnecter {
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xp.Managed) (managed.ExternalClient, error) {
		if mg.GetDeletionTimestamp() != nil {
			return next.Connect(ctx, mg)
		}
		stage := mg.DeepCopyObject().(xp.Managed)
		if err := resolve(ctx, reader, stage); err != nil {
			return nil, err
		}
		return next.Connect(ctx, stage)
	})
}

type resolver struct {
	reader   client.Reader
	from     xp.Managed
	pipeline string
}

func resolve(ctx context.Context, c client.Reader, mg xp.Managed) error {
	r := resolver{reader: c, from: mg}
	switch stage := mg.(type) {
	case *cluster.DeployStage:
		fp, ip := &stage.Spec.ForProvider, &stage.Spec.InitProvider
		r.pipeline = reference.FromPtrValue(fp.DeployPipelineID)
		if r.pipeline == "" {
			r.pipeline = reference.FromPtrValue(ip.DeployPipelineID)
		}
		for i := range fp.DeployStagePredecessorCollection {
			group := &fp.DeployStagePredecessorCollection[i]
			if err := resolveItems(ctx, r, &group.Items, func(item *cluster.DeployStagePredecessorCollectionItemsParameters) (**string, target) {
				return &item.ID, clusterTarget(item.IDRef, item.IDSelector)
			}); err != nil {
				return err
			}
		}
		// Once created, keep the observed dependencies on the Terraform copy.
		// An initProvider reference may no longer exist or may point to a new stage.
		observed := stage.Status.AtProvider.DeployStagePredecessorCollection
		if stage.GetID() != "" && len(ip.DeployStagePredecessorCollection) == 1 && len(observed) == 1 && len(observed[0].Items) > 0 {
			group := &ip.DeployStagePredecessorCollection[0]
			group.Items = make([]cluster.DeployStagePredecessorCollectionItemsInitParameters, len(observed[0].Items))
			for i, item := range observed[0].Items {
				group.Items[i].ID = item.ID
			}
			return nil
		}
		for i := range ip.DeployStagePredecessorCollection {
			group := &ip.DeployStagePredecessorCollection[i]
			if err := resolveItems(ctx, r, &group.Items, func(item *cluster.DeployStagePredecessorCollectionItemsInitParameters) (**string, target) {
				return &item.ID, clusterTarget(item.IDRef, item.IDSelector)
			}); err != nil {
				return err
			}
		}
	case *ns.DeployStage:
		fp, ip := &stage.Spec.ForProvider, &stage.Spec.InitProvider
		r.pipeline = reference.FromPtrValue(fp.DeployPipelineID)
		if r.pipeline == "" {
			r.pipeline = reference.FromPtrValue(ip.DeployPipelineID)
		}
		for i := range fp.DeployStagePredecessorCollection {
			group := &fp.DeployStagePredecessorCollection[i]
			if err := resolveItems(ctx, r, &group.Items, func(item *ns.DeployStagePredecessorCollectionItemsParameters) (**string, target) {
				return &item.ID, namespacedTarget(item.IDRef, item.IDSelector)
			}); err != nil {
				return err
			}
		}
		// Once created, keep the observed dependencies on the Terraform copy.
		// An initProvider reference may no longer exist or may point to a new stage.
		observed := stage.Status.AtProvider.DeployStagePredecessorCollection
		if stage.GetID() != "" && len(ip.DeployStagePredecessorCollection) == 1 && len(observed) == 1 && len(observed[0].Items) > 0 {
			group := &ip.DeployStagePredecessorCollection[0]
			group.Items = make([]ns.DeployStagePredecessorCollectionItemsInitParameters, len(observed[0].Items))
			for i, item := range observed[0].Items {
				group.Items[i].ID = item.ID
			}
			return nil
		}
		for i := range ip.DeployStagePredecessorCollection {
			group := &ip.DeployStagePredecessorCollection[i]
			if err := resolveItems(ctx, r, &group.Items, func(item *ns.DeployStagePredecessorCollectionItemsInitParameters) (**string, target) {
				return &item.ID, namespacedTarget(item.IDRef, item.IDSelector)
			}); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("expected DeployStage, got %T", mg)
	}
	return nil
}

// Compact only the Terraform copy. A missing optional predecessor must not
// leave an empty item or silently turn a dependent stage into a root stage.
func resolveItems[T any](ctx context.Context, r resolver, items *[]T, fields func(*T) (**string, target)) error {
	kept := (*items)[:0]
	for i := range *items {
		item := &(*items)[i]
		id, t := fields(item)
		if err := r.resolveItem(ctx, id, t, len(*items)); err != nil {
			return fmt.Errorf("deployStagePredecessorCollection.items[%d]: %w", i, err)
		}
		if *id == nil && t.optional {
			continue
		}
		kept = append(kept, *item)
	}
	if len(*items) > 0 && len(kept) == 0 {
		return fmt.Errorf("deployStagePredecessorCollection requires at least one resolved predecessor")
	}
	*items = kept
	return nil
}

type target struct {
	optional                        bool
	namespace, name                 string
	labels                          map[string]string
	byName, byLabel, sameController bool
}

func clusterTarget(ref *v1.Reference, sel *v1.Selector) target {
	t := target{byName: ref != nil, byLabel: sel != nil}
	if ref != nil {
		t.name = ref.Name
		t.optional = ref.Policy.IsResolutionPolicyOptional()
	}
	if sel != nil {
		t.labels = sel.MatchLabels
		t.optional = sel.Policy.IsResolutionPolicyOptional()
		t.sameController = reference.ControllersMustMatch(sel)
	}
	return t
}
func namespacedTarget(ref *v1.NamespacedReference, sel *v1.NamespacedSelector) target {
	t := target{byName: ref != nil, byLabel: sel != nil}
	if ref != nil {
		t.name = ref.Name
		t.optional = ref.Policy.IsResolutionPolicyOptional()
		t.namespace = ref.Namespace
	}
	if sel != nil {
		t.labels = sel.MatchLabels
		t.optional = sel.Policy.IsResolutionPolicyOptional()
		t.sameController = reference.ControllersMustMatchNamespaced(sel)
		t.namespace = sel.Namespace
	}
	return t
}

func (r resolver) resolveItem(ctx context.Context, id **string, t target, count int) error {
	if !t.byName && !t.byLabel {
		if *id == nil || **id != "Pipeline" {
			return nil
		}
		if count != 1 {
			return fmt.Errorf("Pipeline must be the only predecessor")
		}
		if r.pipeline == "" {
			return fmt.Errorf("Pipeline requires a resolved deployPipelineId")
		}
		*id = &r.pipeline
		return nil
	}
	if *id != nil || t.byName && t.byLabel {
		return fmt.Errorf("specify only one of id, idRef or idSelector")
	}
	if r.pipeline == "" {
		return fmt.Errorf("stage references require a resolved deployPipelineId")
	}
	if t.namespace == "" {
		t.namespace = r.from.GetNamespace()
	}
	var stage xp.Managed
	var list xp.ManagedList
	switch r.from.(type) {
	case *cluster.DeployStage:
		stage, list = &cluster.DeployStage{}, &cluster.DeployStageList{}
	case *ns.DeployStage:
		stage, list = &ns.DeployStage{}, &ns.DeployStageList{}
	}
	if t.byName {
		if err := r.reader.Get(ctx, client.ObjectKey{Namespace: t.namespace, Name: t.name}, stage); err != nil {
			if t.optional && apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
	} else {
		if err := r.reader.List(ctx, list, client.InNamespace(t.namespace), client.MatchingLabels(t.labels)); err != nil {
			return err
		}
		stage = nil
		for _, candidate := range list.GetItems() {
			if t.sameController && !meta.HaveSameController(r.from, candidate) {
				continue
			}
			if pipelineOf(candidate) != r.pipeline {
				continue
			}
			if stage != nil {
				return fmt.Errorf("idSelector matched multiple stages in this pipeline")
			}
			stage = candidate
		}
		if stage == nil {
			if t.optional {
				return nil
			}
			return fmt.Errorf("idSelector matched no stages in this pipeline")
		}
	}
	if client.ObjectKeyFromObject(stage) == client.ObjectKeyFromObject(r.from) {
		return fmt.Errorf("a stage cannot be its own predecessor")
	}
	if pipelineOf(stage) != r.pipeline {
		return fmt.Errorf("predecessor %q must belong to the same pipeline", stage.GetName())
	}
	ocid := stage.(interface{ GetID() string }).GetID()
	if ocid == "" || stage.GetDeletionTimestamp() != nil || stage.GetCondition(v1.TypeReady).Status == "False" {
		return fmt.Errorf("predecessor %q is not ready", stage.GetName())
	}
	*id = &ocid
	return nil
}

// Check the observed pipeline, since a requested pipeline change may still be pending.
func pipelineOf(m xp.Managed) string {
	switch s := m.(type) {
	case *cluster.DeployStage:
		return reference.FromPtrValue(s.Status.AtProvider.DeployPipelineID)
	case *ns.DeployStage:
		return reference.FromPtrValue(s.Status.AtProvider.DeployPipelineID)
	}
	return ""
}
