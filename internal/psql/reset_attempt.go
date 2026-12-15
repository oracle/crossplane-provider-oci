/*
 * Copyright (c) 2026 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package psql

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/psql"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// Keep this controller-owned annotation when applying updates to the managed resource.
	resetAttemptAnnotation = "psql.oci.upbound.io/password-reset-attempt"
	resetSucceeded         = "SUCCEEDED"
	resetFailed            = "FAILED"
	resetCanceled          = "CANCELED"
	resetInvalidated       = "INVALIDATED"
	resetRetryWindow       = 24*time.Hour - time.Minute
)

type resetAttempt struct {
	Owner    string    `json:"owner"`
	Database string    `json:"database"`
	Intent   string    `json:"intent"`
	Token    string    `json:"token"`
	Started  time.Time `json:"started"`
	Work     string    `json:"work,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
}

type resetIntent struct {
	revision *CredentialRevision
	database string
	digest   string
}

type resetIntentKey struct{}
type preparedResetKey struct{}

type preparedReset struct {
	kube    client.Client
	object  client.Object
	attempt *resetAttempt
	prior   *resetAttempt
	fresh   bool
}

func (r *CredentialRevision) resetIntent(dbID string) (string, error) {
	if !strings.HasPrefix(r.revision, vaultRevisionPrefix) {
		return r.AppliedTo(dbID), nil
	}
	params, err := r.resource.GetParameters()
	if err != nil {
		return "", err
	}
	fields := fieldpath.Pave(params)
	vaultID, _ := fields.GetString("credentials[0].password_details[0].secret_id")
	vaultVersion, _ := fields.GetString("credentials[0].password_details[0].secret_version")
	// OCI uses the Vault version even when other values in the Kubernetes Secret change.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(vaultRevisionPrefix+dbID+"\x00"+vaultID+"\x00"+vaultVersion))), nil
}

// WithResetAttempt ties the native Terraform reset to its Kubernetes attempt record.
func (r *CredentialRevision) WithResetAttempt(ctx context.Context, dbID string) (context.Context, error) {
	digest, err := r.resetIntent(dbID)
	if err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, resetIntentKey{}, resetIntent{revision: r, database: dbID, digest: digest}), nil
}

func readResetAttempt(obj client.Object) (*resetAttempt, error) {
	raw := obj.GetAnnotations()[resetAttemptAnnotation]
	if raw == "" {
		return nil, nil
	}
	var attempt resetAttempt
	if err := json.Unmarshal([]byte(raw), &attempt); err != nil ||
		attempt.Owner == "" || attempt.Database == "" || attempt.Intent == "" || attempt.Token == "" || attempt.Started.IsZero() {
		return nil, fmt.Errorf("invalid PostgreSQL password reset attempt in %s", resetAttemptAnnotation)
	}
	if attempt.Owner != string(obj.GetUID()) {
		if attempt.Database != meta.GetExternalName(obj) {
			return nil, nil
		}
		return nil, unresolvedReset("the attempt belongs to a different managed resource")
	}
	switch attempt.Outcome {
	case "", resetInvalidated:
	case resetSucceeded, resetFailed, resetCanceled:
		if attempt.Work == "" {
			return nil, fmt.Errorf("missing PostgreSQL password reset work request in %s", resetAttemptAnnotation)
		}
	default:
		return nil, fmt.Errorf("invalid PostgreSQL password reset outcome in %s", resetAttemptAnnotation)
	}
	return &attempt, nil
}

func (p *preparedReset) save(ctx context.Context, attempt *resetAttempt) error {
	base := p.object.DeepCopyObject().(client.Object)
	annotations := p.object.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	if attempt == nil {
		delete(annotations, resetAttemptAnnotation)
	} else {
		data, err := json.Marshal(attempt)
		if err != nil {
			return err
		}
		annotations[resetAttemptAnnotation] = string(data)
	}
	p.object.SetAnnotations(annotations)
	if err := p.kube.Patch(ctx, p.object, client.MergeFromWithOptions(base, client.MergeFromWithOptimisticLock{})); err != nil {
		return fmt.Errorf("cannot save PostgreSQL password reset attempt: %w", err)
	}
	return nil
}

func (i resetIntent) prepare(ctx context.Context, oci *psql.PostgresqlClient) (*preparedReset, error) {
	r := i.revision
	obj := r.resource.DeepCopyObject().(client.Object)
	obj.SetAnnotations(nil)
	if err := r.kube.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		return nil, fmt.Errorf("cannot read PostgreSQL password reset attempt: %w", err)
	}
	if obj.GetUID() != r.resource.GetUID() || obj.GetGeneration() != r.resource.GetGeneration() ||
		!obj.GetDeletionTimestamp().IsZero() || meta.GetExternalName(obj) != meta.GetExternalName(r.resource) ||
		meta.GetExternalName(obj) != i.database {
		return nil, fmt.Errorf("PostgreSQL managed resource changed before password reset")
	}
	if err := r.Verify(ctx); err != nil {
		return nil, err
	}
	prior, err := readResetAttempt(obj)
	if err != nil {
		return nil, err
	}
	prepared := &preparedReset{kube: r.kube, object: obj, attempt: prior}
	if prior != nil && prior.Database == i.database {
		if prior.Intent == i.digest {
			if err := prepared.save(ctx, prior); err != nil {
				return nil, err
			}
			return prepared, nil
		}
		switch {
		case prior.Outcome == resetSucceeded || prior.Outcome == resetFailed || prior.Outcome == resetCanceled:
		case prior.Work != "":
			if err := prepared.checkWork(ctx, oci); err != nil {
				return nil, err
			}
		default:
			return nil, unresolvedReset("a previous credential revision has an unconfirmed reset")
		}
	}
	prepared.fresh = true
	prepared.prior = prior
	prepared.attempt = &resetAttempt{
		Owner: string(obj.GetUID()), Database: i.database, Intent: i.digest, Token: common.RetryToken(), Started: time.Now().UTC(),
	}
	if err := prepared.save(ctx, prepared.attempt); err != nil {
		return nil, err
	}
	return prepared, nil
}

func unresolvedReset(reason string) error {
	return fmt.Errorf("PostgreSQL password reset paused because %s. Verify the outcome in OCI. Clearing %s allows a new reset", reason, resetAttemptAnnotation)
}

func (p *preparedReset) checkWork(ctx context.Context, oci *psql.PostgresqlClient) error {
	attempt := p.attempt
	if attempt.Outcome == "" {
		noRetry := common.NoRetryPolicy()
		response, err := oci.GetWorkRequest(ctx, psql.GetWorkRequestRequest{
			WorkRequestId: &attempt.Work, RequestMetadata: common.RequestMetadata{RetryPolicy: &noRetry},
		})
		if err != nil {
			if serviceError, ok := common.IsServiceError(err); ok && serviceError.GetHTTPStatusCode() == 404 {
				return unresolvedReset(fmt.Sprintf("OCI cannot find work request %s", attempt.Work))
			}
			return fmt.Errorf("cannot verify PostgreSQL password reset work request %s: %w", attempt.Work, err)
		}
		switch string(response.Status) {
		case resetSucceeded, resetFailed, resetCanceled:
			attempt.Outcome = string(response.Status)
			if err := p.save(ctx, attempt); err != nil {
				return err
			}
		default:
			return fmt.Errorf("PostgreSQL password reset work request %s is %s", attempt.Work, response.Status)
		}
	}
	if attempt.Outcome != resetSucceeded {
		return fmt.Errorf("PostgreSQL password reset work request %s ended with status %s", attempt.Work, attempt.Outcome)
	}
	return nil
}
