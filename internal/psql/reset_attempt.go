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
	"strings"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/fieldpath"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	ujresource "github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/psql"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	legacyResetAnnotation  = "psql.oci.upbound.io/password-reset-attempt"
	resetRecordedCondition = xpv1.ConditionType("PasswordResetRecorded")
	resetAccepted          = "ACCEPTED"
	resetSucceeded         = "SUCCEEDED"
	resetFailed            = "FAILED"
	resetCanceled          = "CANCELED"
	resetInvalidated       = "INVALIDATED"
	resetRetryWindow       = 24*time.Hour - time.Minute
)

var errResetStatusMissing = errors.New("Kubernetes did not retain status.passwordResetAttempt. Install the matching PsqlDbSystem CRD before rotating credentials")

type resetAttempt struct {
	Owner    string    `json:"owner"`
	Database string    `json:"database"`
	Intent   string    `json:"intent"`
	Token    string    `json:"token"`
	Started  time.Time `json:"started"`
	Work     string    `json:"work,omitempty"`
	Outcome  string    `json:"outcome,omitempty"`
	Replayed bool      `json:"replayed,omitempty"`
}

func (a *resetAttempt) hasReceipt() bool {
	return a.Work != "" || a.Outcome == resetAccepted
}

type resetResource interface {
	ujresource.Terraformed
	GetPasswordResetAttempt() string
	SetPasswordResetAttempt(string)
}

type resetIntent struct {
	revision *CredentialRevision
	database string
	digest   string
	receipt  *resetAttempt
}

type resetIntentKey struct{}
type preparedResetKey struct{}

type preparedReset struct {
	intent  *resetIntent
	object  resetResource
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
	return context.WithValue(ctx, resetIntentKey{}, &resetIntent{revision: r, database: dbID, digest: digest}), nil
}

func readResetAttempt(obj resetResource) (*resetAttempt, error) {
	raw := obj.GetPasswordResetAttempt()
	if raw == "" {
		if resetWasRecorded(obj) {
			return nil, unresolvedReset("a previously recorded attempt is missing from status")
		}
		return nil, nil
	}
	var attempt resetAttempt
	if err := json.Unmarshal([]byte(raw), &attempt); err != nil ||
		attempt.Owner == "" || attempt.Database == "" || attempt.Intent == "" || attempt.Token == "" || attempt.Started.IsZero() {
		return nil, fmt.Errorf("invalid PostgreSQL password reset attempt in status")
	}
	if attempt.Owner != string(obj.GetUID()) {
		if attempt.Database != meta.GetExternalName(obj) {
			return nil, nil
		}
		return nil, unresolvedReset("the attempt belongs to a different managed resource")
	}
	switch attempt.Outcome {
	case "", resetInvalidated:
	case resetAccepted:
		if attempt.Work != "" {
			return nil, fmt.Errorf("unexpected work ID for a PostgreSQL reset without a work request")
		}
	case resetSucceeded, resetFailed, resetCanceled:
		if attempt.Work == "" {
			return nil, fmt.Errorf("missing PostgreSQL password reset work request in status")
		}
	default:
		return nil, fmt.Errorf("invalid PostgreSQL password reset outcome in status")
	}
	return &attempt, nil
}

func checkLegacyReset(obj resetResource, attempt *resetAttempt) error {
	raw := obj.GetAnnotations()[legacyResetAnnotation]
	if raw == "" {
		return nil
	}
	var legacy resetAttempt
	if attempt == nil || (json.Unmarshal([]byte(raw), &legacy) == nil &&
		legacy.Database == meta.GetExternalName(obj) && legacy.Token != "") {
		return fmt.Errorf("stop older PostgreSQL controllers and verify the legacy password reset in OCI before removing %s", legacyResetAnnotation)
	}
	return nil
}

func resetWasRecorded(obj resetResource) bool {
	return obj.GetCondition(resetRecordedCondition).Status == corev1.ConditionTrue
}

func (r *CredentialRevision) patchResetStatus(ctx context.Context, before, after resetResource) error {
	patch := client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})
	if err := r.kube.Status().Patch(ctx, after, patch, client.FieldValidation(metav1.FieldValidationStrict)); err != nil {
		return fmt.Errorf("cannot save PostgreSQL password reset status. Check that the matching PsqlDbSystem CRD is installed: %w", err)
	}
	return nil
}

func (p *preparedReset) save(ctx context.Context, attempt *resetAttempt) error {
	next := p.object.DeepCopyObject().(resetResource)
	if attempt == nil {
		next.SetPasswordResetAttempt("")
		if resetWasRecorded(next) {
			next.SetConditions(xpv1.Condition{Type: resetRecordedCondition, Status: corev1.ConditionFalse, Reason: "NoAttempt", LastTransitionTime: metav1.Now()})
		}
	} else {
		data, err := json.Marshal(attempt)
		if err != nil {
			return err
		}
		next.SetPasswordResetAttempt(string(data))
	}
	if err := p.intent.revision.patchResetStatus(ctx, p.object, next); err != nil {
		return err
	}
	p.object = next
	return nil
}

func (r *CredentialRevision) getResetResource(ctx context.Context) (resetResource, error) {
	kind, err := r.kube.GroupVersionKindFor(r.resource)
	if err != nil {
		return nil, err
	}
	// Start with an empty object so fields omitted by the API server cannot survive decoding.
	resource, err := r.kube.Scheme().New(kind)
	if err != nil {
		return nil, err
	}
	obj := resource.(resetResource)
	if err := r.kube.Get(ctx, client.ObjectKeyFromObject(r.resource), obj); err != nil {
		return nil, fmt.Errorf("cannot read PostgreSQL password reset attempt: %w", err)
	}
	return obj, nil
}

func (r *CredentialRevision) currentResetResource(ctx context.Context, database string) (resetResource, error) {
	obj, err := r.getResetResource(ctx)
	if err != nil {
		return nil, err
	}
	if meta.IsPaused(obj) {
		return nil, fmt.Errorf("PostgreSQL managed resource is paused")
	}
	if obj.GetUID() != r.resource.GetUID() || obj.GetGeneration() != r.resource.GetGeneration() ||
		!obj.GetDeletionTimestamp().IsZero() || meta.GetExternalName(obj) != meta.GetExternalName(r.resource) ||
		(database != "" && meta.GetExternalName(obj) != database) {
		return nil, fmt.Errorf("PostgreSQL managed resource changed during password reconciliation")
	}
	return obj, nil
}

func (i *resetIntent) prepare(ctx context.Context, oci *psql.PostgresqlClient) (*preparedReset, error) {
	r := i.revision
	obj, err := r.currentResetResource(ctx, i.database)
	if err != nil {
		return nil, err
	}
	if err := r.Verify(ctx); err != nil {
		return nil, err
	}
	prior, err := readResetAttempt(obj)
	if err != nil {
		return nil, err
	}
	if err := checkLegacyReset(obj, prior); err != nil {
		return nil, err
	}
	prepared := &preparedReset{intent: i, object: obj, attempt: prior}
	if prior != nil && prior.Database == i.database {
		if prior.Intent == i.digest {
			if prior.Work == "" && prior.Outcome == "" && !prior.Replayed {
				prior.Replayed = true
				if err := prepared.save(ctx, prior); err != nil {
					return nil, err
				}
			}
			return prepared, nil
		}
		switch {
		case prior.Outcome == resetSucceeded || prior.Outcome == resetFailed || prior.Outcome == resetCanceled:
		case prior.Outcome == resetAccepted:
			if err := prior.checkActive(ctx, oci); err != nil {
				return nil, err
			}
		case prior.Work != "":
			if err := prepared.checkWork(ctx, oci); err != nil {
				return nil, err
			}
			// Reconcile again with the latest spec and credential revision before claiming another reset.
			return nil, fmt.Errorf("previous PostgreSQL password reset finished during reconciliation")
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
	return fmt.Errorf("PostgreSQL password reset paused because %s. Verify the outcome in OCI before clearing status.passwordResetAttempt and the PasswordResetRecorded condition", reason)
}

func sameResetAttempt(a, b *resetAttempt) bool {
	return a != nil && b != nil && a.Owner == b.Owner && a.Database == b.Database &&
		a.Intent == b.Intent && a.Token == b.Token
}

// update changes only the current attempt. Resource updates and duplicate replies may race with OCI.
func (p *preparedReset) update(ctx context.Context, change func(*resetAttempt) (*resetAttempt, error)) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj, err := p.intent.revision.getResetResource(ctx)
		if err != nil {
			return err
		}
		current, err := readResetAttempt(obj)
		if err != nil {
			return err
		}
		if !sameResetAttempt(current, p.attempt) {
			return fmt.Errorf("PostgreSQL password reset attempt changed during reconciliation")
		}
		next, err := change(current)
		if err != nil {
			return err
		}
		p.object = obj
		if err := p.save(ctx, next); err != nil {
			return err
		}
		p.attempt = next
		return nil
	})
}

func (p *preparedReset) rollback(ctx context.Context) error {
	if !p.fresh {
		return nil
	}
	return p.update(ctx, func(current *resetAttempt) (*resetAttempt, error) {
		if current.Replayed || current.Work != "" || current.Outcome != "" {
			return current, nil
		}
		return p.prior, nil
	})
}

func (i *resetIntent) currentAttempt(ctx context.Context, expected *resetAttempt) (resetResource, *resetAttempt, error) {
	obj, err := i.revision.currentResetResource(ctx, i.database)
	if err != nil {
		return nil, nil, err
	}
	current, err := readResetAttempt(obj)
	if err != nil {
		return nil, nil, err
	}
	if err := checkLegacyReset(obj, current); err != nil {
		return nil, nil, err
	}
	if current == nil {
		return nil, nil, errResetStatusMissing
	}
	if !sameResetAttempt(current, expected) {
		return nil, nil, fmt.Errorf("PostgreSQL password reset attempt changed during reconciliation")
	}
	if err := i.revision.Verify(ctx); err != nil {
		return nil, nil, err
	}
	return obj, current, nil
}

// recordBeforeDispatch sets a condition that older status writers can preserve.
// Verify the typed record first so an old CRD cannot leave a false record of a submission.
func (p *preparedReset) recordBeforeDispatch(ctx context.Context) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj, current, err := p.intent.currentAttempt(ctx, p.attempt)
		if err != nil {
			return err
		}
		if !resetWasRecorded(obj) {
			next := obj.DeepCopyObject().(resetResource)
			next.SetConditions(xpv1.Condition{Type: resetRecordedCondition, Status: corev1.ConditionTrue, Reason: "AttemptSaved", LastTransitionTime: metav1.Now()})
			if err := p.intent.revision.patchResetStatus(ctx, obj, next); err != nil {
				return err
			}
			obj, current, err = p.intent.currentAttempt(ctx, p.attempt)
			if err != nil {
				return err
			}
			if !resetWasRecorded(obj) {
				return fmt.Errorf("Kubernetes did not retain the PasswordResetRecorded condition")
			}
		}
		p.attempt = current
		return nil
	})
}

// ConfirmReset verifies that the receipt is still current after the native update finishes.
func ConfirmReset(ctx context.Context) error {
	intent, ok := ctx.Value(resetIntentKey{}).(*resetIntent)
	if !ok {
		return nil
	}
	return intent.confirmReceipt(ctx, intent.receipt)
}

func (i *resetIntent) confirmReceipt(ctx context.Context, receipt *resetAttempt) error {
	obj, current, err := i.currentAttempt(ctx, receipt)
	if err != nil {
		return err
	}
	if !resetWasRecorded(obj) || current.Work != receipt.Work || current.Outcome != receipt.Outcome ||
		(current.Outcome != resetSucceeded && current.Outcome != resetAccepted) {
		return fmt.Errorf("PostgreSQL password reset receipt is no longer current")
	}
	return nil
}

// A reset can return 202 without a work request. Check availability without replaying the POST.
// OCI does not expose the password on reads, so keep the receipt labeled ACCEPTED.
func (a *resetAttempt) checkActive(ctx context.Context, oci *psql.PostgresqlClient) error {
	noRetry := common.NoRetryPolicy()
	db, err := oci.GetDbSystem(ctx, psql.GetDbSystemRequest{
		DbSystemId: &a.Database, RequestMetadata: common.RequestMetadata{RetryPolicy: &noRetry},
	})
	if err != nil {
		return fmt.Errorf("cannot check PostgreSQL database after password reset: %w", err)
	}
	if db.Id == nil || *db.Id != a.Database || db.LifecycleState != psql.DbSystemLifecycleStateActive {
		return fmt.Errorf("waiting for PostgreSQL database to become ACTIVE after password reset (state %s)", db.LifecycleState)
	}
	return nil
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
			if err := p.update(ctx, func(current *resetAttempt) (*resetAttempt, error) {
				if current.Work != attempt.Work || (current.Outcome != "" && current.Outcome != string(response.Status)) {
					return nil, fmt.Errorf("PostgreSQL password reset work request changed during reconciliation")
				}
				current.Outcome = string(response.Status)
				return current, nil
			}); err != nil {
				return err
			}
			attempt = p.attempt
		default:
			return fmt.Errorf("PostgreSQL password reset work request %s is %s", attempt.Work, response.Status)
		}
	}
	if attempt.Outcome != resetSucceeded {
		return fmt.Errorf("PostgreSQL password reset work request %s ended with status %s", attempt.Work, attempt.Outcome)
	}
	return nil
}
