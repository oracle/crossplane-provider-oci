/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package psql

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujresource "github.com/crossplane/upjet/v2/pkg/resource"
	ujterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const vaultRevisionPrefix = "vault:"

var errCredentialSecret = errors.New("credential Secret is missing, empty, or changed during reconciliation")

// CredentialRevision associates a reconciliation with its Secret versions.
type CredentialRevision struct {
	ProviderMeta any
	revision     string
	vaultKey     string
	kube         client.Client
	resource     resetResource
}

// LiveClient keeps Upjet's password reads and the reset controller's checks on the same API server data.
func LiveClient(kube client.Client, reader client.Reader) client.Client {
	return liveClient{Client: kube, reader: reader}
}

type liveClient struct {
	client.Client
	reader client.Reader
}

func (c liveClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	switch obj.(type) {
	case *corev1.Secret, resetResource:
		return c.reader.Get(ctx, key, obj, opts...)
	default:
		return c.Client.Get(ctx, key, obj, opts...)
	}
}

// TrackCredentialRevision wraps the OCI provider metadata only for PsqlDbSystem.
func TrackCredentialRevision(ctx context.Context, kube client.Client, mg xpresource.Managed, setup ujterraform.Setup) (ujterraform.Setup, error) {
	tr, ok := mg.(resetResource)
	if !ok || tr.GetTerraformResourceType() != "oci_psql_db_system" || meta.WasDeleted(mg) {
		return setup, nil
	}
	if tr.GetID() != "" {
		fields, err := fieldpath.PaveObject(tr)
		if err != nil {
			return setup, err
		}
		kind, _ := fields.GetString("spec.forProvider.credentials[0].passwordDetails[0].passwordTypeSecretRef.name")
		password, _ := fields.GetString("spec.forProvider.credentials[0].passwordDetails[0].passwordSecretRef.name")
		if kind == "" && password == "" {
			// Bootstrap credentials in initProvider apply only during creation.
			return setup, nil
		}
		// Upjet can reconstruct the previous database's Vault credentials under the new ID.
		if external := meta.GetExternalName(tr); external != "" && external != tr.GetID() {
			return setup, errors.New("PostgreSQL external name differs from the observed database ID. Import the new database with a separate Observe-only resource")
		}
	}
	revision, err := psqlCredentialRevision(ctx, kube, tr)
	if err != nil || revision == "" {
		return setup, err
	}
	tracked := &CredentialRevision{
		ProviderMeta: setup.Meta,
		revision:     revision,
		kube:         kube,
		resource:     tr.DeepCopyObject().(resetResource),
	}
	if strings.HasPrefix(revision, vaultRevisionPrefix) {
		params, err := tr.GetParameters()
		if err != nil {
			return setup, err
		}
		fields := fieldpath.Pave(params)
		id, _ := fields.GetString("credentials[0].password_details[0].secret_id")
		version, _ := fields.GetString("credentials[0].password_details[0].secret_version")
		tracked.vaultKey = id + "\x00" + version
	}
	setup.Meta = tracked
	return setup, nil
}

// AppliedTo binds the revision to the OCI database recorded in status.
func (r *CredentialRevision) AppliedTo(id string) string {
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(id+"\x00"+r.revision)))
	if strings.HasPrefix(r.revision, vaultRevisionPrefix) {
		return vaultRevisionPrefix + digest
	}
	return digest
}

// Only the Vault ID and version identify a Vault reset.
func (r *CredentialRevision) resetIntent(id string) string {
	if r.vaultKey != "" {
		return fmt.Sprintf("%x", sha256.Sum256([]byte(vaultRevisionPrefix+id+"\x00"+r.vaultKey)))
	}
	return r.AppliedTo(id)
}

// NeedsReset detects a changed plaintext Secret or a switch from plaintext to Vault.
// When Vault is already in use, Terraform tracks changes to its Secret ID and version.
func (r *CredentialRevision) NeedsReset(ctx context.Context, id, applied string) (bool, error) {
	database := id
	if meta.GetExternalName(r.resource) == "" {
		// Upjet discovers and saves the external name during observation after async creation.
		database = ""
	}
	_, attempt, err := r.currentAttempt(ctx, database)
	if err != nil {
		return false, err
	}
	if attempt != nil && attempt.Database == id &&
		(attempt.Intent != r.resetIntent(id) || (attempt.Outcome != resetSucceeded && attempt.Outcome != resetAccepted)) {
		return true, nil
	}
	desired := r.AppliedTo(id)
	return applied != desired && (!strings.HasPrefix(desired, vaultRevisionPrefix) ||
		(applied != "" && !strings.HasPrefix(applied, vaultRevisionPrefix))), nil
}

// Verify brackets Upjet's Secret reads with the snapshot taken during setup.
func (r *CredentialRevision) Verify(ctx context.Context) error {
	revision, err := psqlCredentialRevision(ctx, r.kube, r.resource)
	if err != nil {
		return err
	}
	if revision != r.revision {
		return errCredentialSecret
	}
	return nil
}

func psqlCredentialRevision(ctx context.Context, kube client.Reader, tr ujresource.Terraformed) (string, error) {
	values := map[string]any{}
	reader := psqlSecretRevisions{
		kube: kube, secrets: map[client.ObjectKey]map[string][]byte{}, vaultTypes: map[string]bool{},
	}
	if err := ujresource.GetSensitiveParameters(ctx, &reader, tr, values, tr.GetConnectionDetailsMapping()); err != nil {
		return "", fmt.Errorf("cannot read credential Secret versions: %w", err)
	}
	if len(values) == 0 {
		return "", nil
	}
	paved := fieldpath.Pave(values)
	kind, err := paved.GetString("credentials[0].password_details[0].password_type")
	if err != nil || kind == "" {
		return "", errCredentialSecret
	}
	if reader.vaultTypes[kind] {
		return vaultRevisionPrefix + kind, nil
	}
	if password, err := paved.GetString("credentials[0].password_details[0].password"); err != nil || password == "" {
		return "", errCredentialSecret
	}
	// The map contains Secret metadata in the slots where Upjet resolves Secret values.
	encoded, err := json.Marshal(values)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", sha256.Sum256(encoded)), nil
}

type psqlSecretRevisions struct {
	kube       client.Reader
	secrets    map[client.ObjectKey]map[string][]byte
	vaultTypes map[string]bool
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
	for name, value := range secret.Data {
		if len(value) == 0 {
			continue
		}
		version := fmt.Sprintf("%s/%s/%s/%s/%s", key.Namespace, key.Name, secret.UID, secret.ResourceVersion, name)
		versions[name] = []byte(version)
		if bytes.EqualFold(value, []byte("VAULT_SECRET")) {
			r.vaultTypes[version] = true
		}
	}
	r.secrets[key] = versions
	return versions, nil
}
