/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	databaseRecoverySecretType = "oci.upbound.io/database-operation"
	databaseJournalKey         = "journal"
	databaseCheckpointKey      = "checkpoint"
	databaseIdentityKey        = "identity"
	databaseFingerprintKey     = "fingerprint-key"
)

var errDatabaseRecoveryIdentity = errors.New("OCI operation recovery requires the original ProviderConfig, principal and endpoint")

func (op *databaseOperation) current(ctx context.Context) (resource.Terraformed, error) {
	// A typed API GET decodes into the destination. Start with an empty object
	// so a field omitted from the live response cannot survive from the informer.
	gvk, err := op.connector.kube.GroupVersionKindFor(op.resource)
	if err != nil {
		return nil, err
	}
	obj, err := op.connector.kube.Scheme().New(gvk)
	if err != nil {
		return nil, err
	}
	current := obj.(resource.Terraformed)
	current.SetNamespace(op.resource.GetNamespace())
	current.SetName(op.resource.GetName())
	if err := op.connector.get(ctx, current); err != nil {
		return nil, err
	}
	if current.GetUID() == "" || current.GetUID() != op.resource.GetUID() {
		return nil, errors.New("managed resource was replaced during OCI operation recovery")
	}
	return current, nil
}

func (c *checkpointConnector) recoverySecret(tr resource.Terraformed) (*corev1.Secret, error) {
	namespace := c.journalNamespace
	if namespace == "" {
		data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
		if err != nil {
			return nil, fmt.Errorf("read provider runtime namespace for OCI recovery: %w", err)
		}
		namespace = strings.TrimSpace(string(data))
	}
	if len(validation.IsDNS1123Label(namespace)) != 0 || tr.GetUID() == "" {
		return nil, errors.New("invalid provider runtime namespace or managed resource UID for OCI recovery")
	}
	digest := sha256.Sum256([]byte(tr.GetUID()))
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: fmt.Sprintf("oci-db-recovery-%x", digest[:20])},
		Type:       databaseRecoverySecretType,
	}, nil
}

func (j *databaseJournal) allRejected() bool {
	for _, entry := range j.Requests {
		if entry == nil || !entry.Rejected {
			return false
		}
	}
	return true
}

// With no active checkpoint, only definitive rejections and published terminal
// failures are safe to discard on identity change or orphan finalization.
func (j *databaseJournal) discardableHistory() bool {
	for _, entry := range j.Requests {
		if entry == nil {
			return false
		}
		if entry.Rejected {
			continue
		}
		if !entry.Completed || entry.Checkpoint == nil || entry.WorkRequest == "" ||
			(entry.FailureStatus != "FAILED" && entry.FailureStatus != "CANCELED") ||
			entry.unresolved() {
			return false
		}
	}
	return true
}

func (op *databaseOperation) readJournal(ctx context.Context) error {
	_, err := op.readJournalAndCurrent(ctx)
	return err
}

func (op *databaseOperation) readJournalAndCurrent(ctx context.Context) (resource.Terraformed, error) {
	secret, err := op.connector.recoverySecret(op.resource)
	if err != nil {
		return nil, err
	}
	secretErr := op.connector.get(ctx, secret)
	// A successful publisher writes status before clearing the checkpoint.
	// Read the managed resource after the Secret to see that status when the
	// checkpoint is already clear.
	current, err := op.current(ctx)
	if err != nil {
		return nil, err
	}
	return current, op.loadJournal(current, secret, secretErr)
}

func (op *databaseOperation) loadJournal(current resource.Terraformed, secret *corev1.Secret, err error) error {
	op.journal = &databaseJournal{}
	switch {
	case apierrors.IsNotFound(err):
		// Unsigned historical annotations cannot prove whether OCI accepted a request.
		if current.GetAnnotations()[databaseJournalAnnotation] != "" || current.GetAnnotations()[databaseCheckpointAnnotation] != "" {
			return errors.New("legacy OCI recovery annotations require operator verification before removal")
		}
		op.key = make([]byte, 32)
		_, err := rand.Read(op.key)
		return err
	case err != nil:
		return fmt.Errorf("read provider-owned OCI operation journal: %w", err)
	}
	op.revision = databaseRevision{version: secret.ResourceVersion, journal: string(secret.Data[databaseJournalKey]), checkpoint: string(secret.Data[databaseCheckpointKey])}
	op.key = secret.Data[databaseFingerprintKey]
	if secret.Type != databaseRecoverySecretType || len(op.key) != 32 || secret.ResourceVersion == "" {
		return errors.New("invalid provider-owned OCI operation journal")
	}
	if op.revision.journal != "" {
		if err := json.Unmarshal([]byte(op.revision.journal), op.journal); err != nil {
			return errors.New("could not decode provider-owned OCI operation journal")
		}
	}
	if !op.binding.matches(string(secret.Data[databaseIdentityKey])) {
		if op.revision.checkpoint != "" || !op.journal.discardableHistory() {
			return errDatabaseRecoveryIdentity
		}
		// A new identity starts a fresh history. The Secret version still fences
		// concurrent attempts to replace the settled history.
		op.journal = &databaseJournal{}
	}
	return nil
}

func (op *databaseOperation) write(ctx context.Context, journal, checkpoint string) error {
	current, err := op.current(ctx)
	if err != nil {
		return err
	}
	return op.writeFor(ctx, current, journal, checkpoint)
}

func (op *databaseOperation) writeFor(ctx context.Context, current resource.Terraformed, journal, checkpoint string) error {
	secret, err := op.connector.recoverySecret(current)
	if err != nil {
		return err
	}
	secret.Data = map[string][]byte{
		databaseJournalKey:     []byte(journal),
		databaseCheckpointKey:  []byte(checkpoint),
		databaseIdentityKey:    []byte(op.binding.key()),
		databaseFingerprintKey: op.key,
	}
	if op.revision.version == "" {
		err = op.connector.kube.Create(ctx, secret)
	} else {
		secret.ResourceVersion = op.revision.version
		err = op.connector.kube.Update(ctx, secret)
	}
	if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) || apierrors.IsNotFound(err) {
		return errDatabaseJournalChanged
	}
	if err != nil {
		return fmt.Errorf("write provider-owned OCI operation journal: %w", err)
	}
	op.revision = databaseRevision{version: secret.ResourceVersion, journal: journal, checkpoint: checkpoint}
	return nil
}

// NewDatabaseRecoveryFinalizer discards settled recovery storage before allowing
// the normal managed resource and operation tracker finalizers to be removed.
func NewDatabaseRecoveryFinalizer(kube client.Client, reader client.Reader, policiesEnabled bool, next xpresource.Finalizer) xpresource.Finalizer {
	return &databaseRecoveryFinalizer{Finalizer: next, policiesEnabled: policiesEnabled, connector: checkpointConnector{kube: kube, reader: reader}}
}

type databaseRecoveryFinalizer struct {
	xpresource.Finalizer
	connector       checkpointConnector
	policiesEnabled bool
}

func (f *databaseRecoveryFinalizer) RemoveFinalizer(ctx context.Context, obj xpresource.Object) error {
	tr := obj.(resource.Terraformed)
	var policy managed.ManagementPoliciesChecker
	if legacy, ok := tr.(xpresource.LegacyManaged); ok {
		policy = managed.NewLegacyManagementPoliciesResolver(f.policiesEnabled, tr.GetManagementPolicies(), legacy.GetDeletionPolicy())
	} else {
		policy = managed.NewManagementPoliciesResolver(f.policiesEnabled, tr.GetManagementPolicies())
	}
	if err := f.connector.removeRecoverySecret(ctx, tr, !policy.ShouldDelete()); err != nil {
		return err
	}
	return f.Finalizer.RemoveFinalizer(ctx, obj)
}

// Removal uses both Secret preconditions to avoid deleting state written by a
// different reconciliation. A missing journal is normal for an untouched resource.
func (c *checkpointConnector) removeRecoverySecret(ctx context.Context, tr resource.Terraformed, orphan bool) error {
	secret, err := c.recoverySecret(tr)
	if err != nil {
		return err
	}
	if err := c.get(ctx, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if secret.Type != databaseRecoverySecretType {
		return errors.New("unexpected Secret type for OCI operation recovery")
	}
	// Orphan bypasses Observe, so nothing will advance a remaining receipt
	// or finish publishing a checkpoint after the managed resource is gone.
	if orphan && len(secret.Data[databaseCheckpointKey]) != 0 {
		return nil
	}
	var journal databaseJournal
	if text := secret.Data[databaseJournalKey]; len(text) != 0 {
		if err := json.Unmarshal(text, &journal); err != nil {
			if orphan {
				return nil
			}
			return errors.New("could not decode provider-owned OCI operation journal before finalization")
		}
		if orphan && !journal.discardableHistory() {
			return nil
		}
		for _, entry := range journal.Requests {
			if entry == nil || entry.unresolved() {
				return errors.New("OCI operation must be resolved before releasing recovery state")
			}
		}
	}
	return client.IgnoreNotFound(c.kube.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion}))
}
