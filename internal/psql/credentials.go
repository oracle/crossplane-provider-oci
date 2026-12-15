/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package psql

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujresource "github.com/crossplane/upjet/v2/pkg/resource"
	ujterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// CredentialRevision associates a reconciliation with its Secret versions.
type CredentialRevision struct {
	ProviderMeta any
	revision     string
	kube         client.Reader
	resource     ujresource.Terraformed
}

// TrackCredentialRevision wraps the OCI provider metadata only for PsqlDbSystem.
func TrackCredentialRevision(ctx context.Context, kube client.Reader, mg xpresource.Managed, setup ujterraform.Setup) (ujterraform.Setup, error) {
	tr, ok := mg.(ujresource.Terraformed)
	if !ok || tr.GetTerraformResourceType() != "oci_psql_db_system" || meta.WasDeleted(mg) {
		return setup, nil
	}
	revision, err := psqlCredentialRevision(ctx, kube, tr)
	if err != nil {
		return setup, err
	}
	setup.Meta = &CredentialRevision{
		ProviderMeta: setup.Meta,
		revision:     revision,
		kube:         kube,
		resource:     tr.DeepCopyObject().(ujresource.Terraformed),
	}
	return setup, nil
}

// AppliedTo binds the revision to the OCI database recorded in status.
func (r *CredentialRevision) AppliedTo(id string) string {
	if r.revision == "" {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id+"\x00"+r.revision)))
}

// Verify brackets Upjet's Secret reads with the snapshot taken during setup.
func (r *CredentialRevision) Verify(ctx context.Context) error {
	revision, err := psqlCredentialRevision(ctx, r.kube, r.resource)
	if err != nil {
		return err
	}
	if revision == "" || revision != r.revision {
		return errors.New("credential Secret is missing or changed during reconciliation")
	}
	return nil
}

func psqlCredentialRevision(ctx context.Context, kube client.Reader, tr ujresource.Terraformed) (string, error) {
	values := map[string]any{}
	reader := psqlSecretRevisions{kube: kube, secrets: map[client.ObjectKey]map[string][]byte{}}
	if err := ujresource.GetSensitiveParameters(ctx, &reader, tr, values, tr.GetConnectionDetailsMapping()); err != nil {
		return "", fmt.Errorf("cannot read credential Secret versions: %w", err)
	}
	paved := fieldpath.Pave(values)
	kind, err := paved.GetString("credentials[0].password_details[0].password_type")
	if err != nil || kind == "" {
		return "", nil
	}
	if password, err := paved.GetString("credentials[0].password_details[0].password"); err == nil && password == "" {
		return "", nil
	}
	// The map contains Secret metadata in the slots where Upjet resolves Secret values.
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

type psqlSecretRevisions struct {
	kube    client.Reader
	secrets map[client.ObjectKey]map[string][]byte
}

func (r *psqlSecretRevisions) GetSecretValue(ctx context.Context, selector xpv1.SecretKeySelector) ([]byte, error) {
	data, err := r.GetSecretData(ctx, &selector.SecretReference)
	return data[selector.Key], err
}

func (r *psqlSecretRevisions) GetSecretData(ctx context.Context, ref *xpv1.SecretReference) (map[string][]byte, error) {
	key := client.ObjectKey{Namespace: ref.Namespace, Name: ref.Name}
	if versions, ok := r.secrets[key]; ok {
		return versions, nil
	}
	var secret corev1.Secret
	if err := r.kube.Get(ctx, key, &secret); err != nil {
		return nil, err
	}
	versions := make(map[string][]byte, len(secret.Data))
	for name := range secret.Data {
		versions[name] = []byte(fmt.Sprintf("%s/%s/%s/%s/%s", key.Namespace, key.Name, secret.UID, secret.ResourceVersion, name))
	}
	r.secrets[key] = versions
	return versions, nil
}
