/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path"
	"strings"
	"sync/atomic"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource"
	upjetterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	databaseCreateAttemptAnnotation = "oci.upbound.io/database-create-attempt"
	mainDistributedDatabase         = "oci_distributed_database_distributed_database"
	mainDistributedAutonomousDB     = "oci_distributed_database_distributed_autonomous_database"
)

type databaseCreateAttemptContextKey struct{}

type databaseCreateAttempt struct {
	ID           string    `json:"id"`
	UID          types.UID `json:"uid"`
	Generation   int64     `json:"generation"`
	Pending      string    `json:"pending"`
	Succeeded    string    `json:"previousSucceeded,omitempty"`
	Failed       string    `json:"previousFailed,omitempty"`
	ExternalName string    `json:"previousExternalName,omitempty"`
}

func (a *databaseCreateAttempt) matches(obj client.Object) bool {
	return a.matchesMetadata(obj) && a.Generation == obj.GetGeneration()
}

func (a *databaseCreateAttempt) matchesMetadata(obj client.Object) bool {
	annotations := obj.GetAnnotations()
	return a != nil && a.ID != "" && a.UID != "" && a.Pending != "" &&
		a.UID == obj.GetUID() && annotations[databaseCreateAttemptAnnotation] == a.ID &&
		annotations[meta.AnnotationKeyExternalCreatePending] == a.Pending
}

type databaseCreateExternal struct {
	managed.ExternalClient
	kube    client.Client
	attempt *atomic.Pointer[databaseCreateAttempt]
}

func (e *databaseCreateExternal) Create(ctx context.Context, mg xpresource.Managed) (managed.ExternalCreation, error) {
	if meta.GetExternalCreatePending(mg).IsZero() {
		return e.ExternalClient.Create(ctx, mg)
	}
	annotations := mg.GetAnnotations()
	attempt := &databaseCreateAttempt{
		ID: rand.Text(), UID: mg.GetUID(), Generation: mg.GetGeneration(),
		Pending: annotations[meta.AnnotationKeyExternalCreatePending], ExternalName: meta.GetExternalName(mg),
		Succeeded: annotations[meta.AnnotationKeyExternalCreateSucceeded], Failed: annotations[meta.AnnotationKeyExternalCreateFailed],
	}
	if !e.attempt.CompareAndSwap(nil, attempt) {
		return managed.ExternalCreation{}, errors.New("database create is already associated with this reconciliation")
	}
	current := mg.DeepCopyObject().(client.Object)
	before := current.DeepCopyObject().(client.Object)
	meta.AddAnnotations(current, map[string]string{databaseCreateAttemptAnnotation: attempt.ID})
	if err := e.kube.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		e.attempt.CompareAndSwap(attempt, nil)
		return managed.ExternalCreation{}, err
	}
	if !attempt.matches(current) {
		return managed.ExternalCreation{}, errors.New("database create attempt changed before OCI submission")
	}
	mg.SetAnnotations(current.GetAnnotations())
	mg.SetResourceVersion(current.GetResourceVersion())
	return e.ExternalClient.Create(ctx, mg)
}

// NewDatabaseCreateRecoveryInitializer acknowledges a proven OCI create outcome when
// Crossplane could not publish the result of the same asynchronous Create.
func NewDatabaseCreateRecoveryInitializer(kube client.Client, reader client.Reader, setup upjetterraform.SetupFn, managementPoliciesEnabled bool) managed.Initializer {
	c := &checkpointConnector{kube: kube, reader: reader, setup: setup, managementPoliciesEnabled: managementPoliciesEnabled}
	return managed.InitializerFn(c.recoverPendingCreate)
}

func (c *checkpointConnector) recoverPendingCreate(ctx context.Context, mg xpresource.Managed) error {
	if mg.GetAnnotations()[databaseCreateAttemptAnnotation] == "" || !meta.ExternalCreateIncomplete(mg) {
		return nil
	}
	tr := mg.(resource.Terraformed)
	op := &databaseOperation{connector: c, resource: tr}
	secret, err := c.recoverySecret(tr)
	if err != nil {
		return err
	}
	if err := c.get(ctx, secret); err != nil {
		return client.IgnoreNotFound(err)
	}
	if secret.Type != databaseRecoverySecretType || len(secret.Data[databaseFingerprintKey]) != 32 ||
		secret.ResourceVersion == "" || len(secret.Data[databaseJournalKey]) == 0 {
		return nil
	}
	current, err := op.current(ctx)
	if err != nil {
		return err
	}
	if current.GetResourceVersion() != tr.GetResourceVersion() {
		return databaseCreateRecoveryConflict(tr)
	}
	var journal databaseJournal
	if err := json.Unmarshal(secret.Data[databaseJournalKey], &journal); err != nil {
		return err
	}
	receipt, externalName := recoverableDatabaseCreate(current, &journal, secret.Data[databaseCheckpointKey])
	if receipt == nil {
		return nil
	}
	// Only accepting a receipt can attach the managed resource to OCI state.
	// A proven rejection closes the old attempt even when its credentials
	// are no longer usable.
	if !receipt.Rejected {
		matches, err := c.matchesAcceptedCreate(ctx, current, journal.Configuration, string(secret.Data[databaseIdentityKey]))
		if err != nil || !matches {
			return err
		}
	}
	latest := secret.DeepCopy()
	if err := c.get(ctx, latest); err != nil {
		if apierrors.IsNotFound(err) {
			return databaseCreateRecoveryConflict(tr)
		}
		return err
	}
	if latest.UID != secret.UID || latest.ResourceVersion != secret.ResourceVersion {
		return databaseCreateRecoveryConflict(tr)
	}

	before := current.DeepCopyObject().(client.Object)
	if receipt.Rejected {
		// Fence any SDK retry of this attempt before releasing Crossplane's
		// guard. A competing dispatch must claim the same Secret version.
		if journal.ClosedCreateAttempt != receipt.CreateAttempt.ID {
			journal.ClosedCreateAttempt = receipt.CreateAttempt.ID
			data, err := json.Marshal(journal)
			if err != nil {
				return err
			}
			secret.Data[databaseJournalKey] = data
			if err := c.kube.Update(ctx, secret); err != nil {
				return err
			}
		}
		meta.RemoveAnnotations(current, databaseCreateAttemptAnnotation)
		meta.SetExternalCreateFailed(current, meta.GetExternalCreatePending(current))
	} else {
		meta.SetExternalCreateSucceeded(current, meta.GetExternalCreatePending(current))
	}
	if externalName != "" {
		meta.SetExternalName(current, externalName)
	}
	if err := c.kube.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
		return err
	}
	tr.SetAnnotations(current.GetAnnotations())
	tr.SetResourceVersion(current.GetResourceVersion())
	return nil
}

func (c *checkpointConnector) matchesAcceptedCreate(ctx context.Context, tr resource.Terraformed, configuration, identity string) (bool, error) {
	parameters, err := tr.GetMergedParameters(c.managementPoliciesEnabled)
	if err != nil {
		return false, err
	}
	currentConfiguration, err := providerConfigurationHash(parameters)
	if err != nil || currentConfiguration != configuration {
		return false, err
	}

	var binding databaseIdentity
	setupCtx := context.WithValue(ctx, databaseSetupContextKey{}, true)
	setupCtx = context.WithValue(setupCtx, databaseConfigBindingKey{}, &binding)
	resolved, err := c.setup(setupCtx, c.kube, tr)
	if err != nil {
		return false, err
	}
	if err := binding.resolve(setupCtx, resolved.Meta, tr.GetTerraformResourceType()); err != nil {
		return false, err
	}
	return binding.matches(identity), nil
}

func databaseCreateRecoveryConflict(tr resource.Terraformed) error {
	return apierrors.NewConflict(schema.GroupResource{Group: tr.GetObjectKind().GroupVersionKind().Group, Resource: tr.GetObjectKind().GroupVersionKind().Kind}, tr.GetName(), errDatabaseJournalChanged)
}

func recoverableDatabaseCreate(tr resource.Terraformed, journal *databaseJournal, checkpointData []byte) (*databaseRequest, string) {
	if !meta.ExternalCreateIncomplete(tr) {
		return nil, ""
	}
	annotations := tr.GetAnnotations()
	rejected := len(checkpointData) == 0 && journal.allRejected()
	for _, entry := range journal.Requests {
		if entry == nil || !entry.CreateAttempt.matchesMetadata(tr) {
			continue
		}
		attempt := entry.CreateAttempt
		// The attempt identifies the dispatch. A later generation may restore
		// the submitted inputs, which are checked before acknowledging acceptance.
		if tr.GetGeneration() < attempt.Generation || (!rejected && !entry.acceptedCreate()) {
			continue
		}
		if annotations[meta.AnnotationKeyExternalCreateSucceeded] != attempt.Succeeded ||
			annotations[meta.AnnotationKeyExternalCreateFailed] != attempt.Failed {
			return nil, ""
		}
		if rejected {
			if meta.GetExternalName(tr) == attempt.ExternalName {
				return entry, ""
			}
			return nil, ""
		}
		if len(checkpointData) > 0 && entry.Checkpoint != nil {
			var checkpoint databaseCheckpoint
			if json.Unmarshal(checkpointData, &checkpoint) != nil || checkpoint.ExternalName == "" ||
				checkpoint.ExternalName != entry.Checkpoint.ExternalName {
				return nil, ""
			}
			if id := meta.GetExternalName(tr); id != "" && id != attempt.ExternalName && id != checkpoint.ExternalName {
				return nil, ""
			}
			return entry, checkpoint.ExternalName
		}
		// These connectors resolve the accepted ID or GDS action before
		// allowing Observe or Delete to interpret the empty state as absence.
		_, gds := databaseGDSControlNodeAction(tr.GetTerraformResourceType())
		if (entry.AwaitingResourceID || gds) && meta.GetExternalName(tr) == attempt.ExternalName {
			return entry, ""
		}
		return nil, ""
	}
	return nil, ""
}

func (op *databaseOperation) preservePendingCreate(ctx context.Context) (bool, error) {
	for _, entry := range op.journal.Requests {
		if !entry.acceptedCreate() {
			continue
		}
		current, err := op.current(ctx)
		if err != nil {
			return false, err
		}
		return meta.ExternalCreateIncomplete(current), nil
	}
	return false, nil
}

func (r *databaseRequest) acceptedCreate() bool {
	return r != nil && r.CreateAttempt != nil && !r.Rejected && r.Status >= http.StatusOK &&
		r.Status < http.StatusMultipleChoices && r.WorkRequest != ""
}

func (op *databaseOperation) checkpointCompletedGDSCreate(ctx context.Context, id string) error {
	if op.createAttempt == nil {
		return nil
	}
	if _, gds := databaseGDSControlNodeAction(op.resource.GetTerraformResourceType()); !gds {
		return nil
	}
	for _, entry := range op.journal.Requests {
		if entry.acceptedCreate() && entry.CreateAttempt.ID == op.createAttempt.ID {
			entry.Checkpoint = &databaseCheckpoint{ExternalName: id, Observation: map[string]any{}}
			entry.Completed = true
			return op.save(ctx)
		}
	}
	return nil
}

func (op *databaseOperation) releaseCompletedCreateAfterAbsence(ctx context.Context, provider any, previousID string) error {
	if previousID == "" || op.revision.checkpoint == "" {
		return nil
	}
	accepted := false
	for _, entry := range op.journal.Requests {
		if entry == nil || entry.unresolved() {
			return nil
		}
		if entry.acceptedCreate() && entry.Checkpoint != nil && entry.Checkpoint.ExternalName == previousID {
			accepted = true
		}
	}
	if !accepted {
		return nil
	}
	var checkpoint databaseCheckpoint
	if err := json.Unmarshal([]byte(op.revision.checkpoint), &checkpoint); err != nil {
		return err
	}
	if checkpoint.ExternalName != previousID {
		return nil
	}
	if pendingDatabaseObservation(checkpoint.Observation) &&
		(op.data.Get("action_pending") == true || op.data.Get("pending_work_request_id") != nil && op.data.Get("pending_work_request_id") != "") {
		return errors.New("cannot confirm OCI database absence while its accepted create is still pending")
	}
	preserve, err := op.preservePendingCreate(ctx)
	if err != nil || preserve {
		return err
	}
	// Pinned Read clears an ID even for NotAuthorizedOrNotFound. Confirm
	// absence with the operation's bound identity before releasing the receipt.
	if err := op.confirmDatabaseCreateAbsence(ctx, provider, previousID); err != nil {
		return err
	}
	return op.publishClearedCreateAndRelease(ctx, previousID)
}

func (op *databaseOperation) confirmDatabaseCreateAbsence(ctx context.Context, provider any, id string) error {
	resourceType := op.resource.GetTerraformResourceType()
	autonomous := strings.Contains(resourceType, "autonomous")
	clientName, target := "DistributedDbServiceClient", "distributed_database_id"
	if autonomous {
		clientName, target = "DistributedAutonomousDbServiceClient", "distributed_autonomous_database_id"
	}
	if resourceType != mainDistributedDatabase && resourceType != mainDistributedAutonomousDB {
		// Standalone actions have synthetic IDs. Their pinned Read observes
		// the parent database, which must still match the submitted inputs.
		parameters, err := op.resource.GetMergedParameters(op.connector.managementPoliciesEnabled)
		if err != nil {
			return err
		}
		configuration, err := providerConfigurationHash(parameters)
		if err != nil {
			return err
		}
		id, _ = parameters[target].(string)
		if id == "" || configuration != op.journal.Configuration {
			return errors.New("cannot verify deletion of the original OCI database for an accepted action")
		}
	}
	raw, err := databaseRecoveryClient(provider, clientName)
	if err != nil {
		return err
	}
	var returnedID *string
	var lifecycle string
	switch sdk := raw.(type) {
	case *ocidatabase.DistributedDbServiceClient:
		result, getErr := sdk.GetDistributedDatabase(ctx, ocidatabase.GetDistributedDatabaseRequest{DistributedDatabaseId: &id})
		returnedID, lifecycle, err = result.Id, string(result.LifecycleState), getErr
	case *ocidatabase.DistributedAutonomousDbServiceClient:
		result, getErr := sdk.GetDistributedAutonomousDatabase(ctx, ocidatabase.GetDistributedAutonomousDatabaseRequest{DistributedAutonomousDatabaseId: &id})
		returnedID, lifecycle, err = result.Id, string(result.LifecycleState), getErr
	default:
		return errors.New("OCI provider returned an unexpected database client for absence verification")
	}
	if err != nil {
		if definitiveDatabaseNotFound(err) {
			return nil
		}
		return fmt.Errorf("cannot verify OCI database deletion with the original credentials: %w", err)
	}
	if returnedID == nil || *returnedID != id || lifecycle != "DELETED" {
		return errors.New("cannot verify deletion of the original OCI database")
	}
	return nil
}

func (op *databaseOperation) observesPendingCreateTarget(req *http.Request) bool {
	if op.successfulWorkRequest == "" || op.data == nil || req.Method != http.MethodGet ||
		req.URL == nil || op.data.Id() == "" || path.Base(req.URL.Path) != op.data.Id() {
		return false
	}
	if op.data.Get("pending_work_request_operation") != "create" ||
		op.data.Get("pending_work_request_id") != op.successfulWorkRequest {
		return false
	}
	collection := path.Base(path.Dir(req.URL.Path))
	switch op.resource.GetTerraformResourceType() {
	case mainDistributedDatabase:
		return collection == "distributedDatabases"
	case mainDistributedAutonomousDB:
		return collection == "distributedAutonomousDatabases"
	default:
		return false
	}
}

func (op *databaseOperation) releaseMissingPendingCreate(ctx context.Context, provider any, previousID string) (bool, error) {
	if previousID == "" || op.missingPendingCreateID != previousID || op.data.Id() != previousID ||
		op.data.Get("pending_work_request_id") != op.successfulWorkRequest ||
		op.data.Get("pending_work_request_operation") != "create" ||
		op.data.Get("pending_work_request_action") != "CREATED" {
		return false, nil
	}
	matchingReceipt := false
	for _, entry := range op.journal.Requests {
		if entry == nil || entry.unresolved() {
			return false, nil
		}
		if entry.Status >= http.StatusOK && entry.Status < http.StatusMultipleChoices && !entry.Rejected &&
			entry.WorkRequest == op.successfulWorkRequest && entry.Checkpoint != nil && entry.Checkpoint.ExternalName == previousID &&
			entry.Checkpoint.Observation["pending_work_request_operation"] == "create" &&
			entry.Checkpoint.Observation["pending_work_request_id"] == entry.WorkRequest {
			matchingReceipt = true
		}
	}
	if !matchingReceipt {
		return false, nil
	}
	preserve, err := op.preservePendingCreate(ctx)
	if err != nil || preserve {
		return false, err
	}
	if err := op.confirmDatabaseCreateAbsence(ctx, provider, previousID); err != nil {
		return false, err
	}
	if err := op.publishClearedCreateAndRelease(ctx, previousID); err != nil {
		return false, err
	}
	if err := clearDatabasePendingState(op.data, op.connector.cfg.TerraformResource); err != nil {
		return false, err
	}
	op.data.SetId("")
	return true, nil
}

func (op *databaseOperation) publishClearedCreateAndRelease(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointTimeout)
	defer cancel()
	current, err := op.current(ctx)
	if err != nil {
		return err
	}
	if name := meta.GetExternalName(current); name != "" && name != id {
		return errDatabaseJournalChanged
	}
	observation, err := current.GetObservation()
	if err != nil {
		return err
	}
	if observation == nil {
		observation = map[string]any{}
	}
	// Write explicit cleared fields. Omitting a field from either the live
	// patch or the durable checkpoint leaves the previous value on restore.
	for field := range databasePendingStateZeros {
		if op.connector.cfg.TerraformResource.Schema[field] != nil {
			observation[field] = nil
		}
	}
	if err := op.publishObservation(ctx, current, id, observation); err != nil {
		return err
	}
	return op.write(ctx, "", "")
}
