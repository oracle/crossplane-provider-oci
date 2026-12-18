/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	upjetterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	sdkterraform "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
	ociprovider "github.com/oracle/terraform-provider-oci/oci"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/oracle/provider-oci/internal/psql"
)

type psqlSetupContextKey struct{}

func setFrameworkProvider(ps *upjetterraform.Setup, authentication providerAuthentication) {
	ps.FrameworkProvider = ociprovider.NewWithOptions(authentication.options)
}

func (c *providerMetaCache) getOrConfigureProviderMeta(ctx context.Context, uid string, cfg map[string]any, authentications ...providerAuthentication) (any, error) {
	authentication := providerAuthentication{}
	if len(authentications) != 0 {
		authentication = authentications[0]
	}
	cfgHash, profileHash, err := inProcessProviderConfigurationHashes(cfg)
	if err != nil {
		return nil, err
	}
	if authentication.identity != "" {
		cfgHash, err = providerConfigurationHash(map[string]any{"config": cfgHash, "identity": authentication.identity})
		if err != nil {
			return nil, err
		}
	}
	cacheKey := uid
	psqlDB, _ := ctx.Value(psqlSetupContextKey{}).(bool)
	if psqlDB {
		cacheKey += "/psql-db-system"
	}
	recoveryEnabled, _ := ctx.Value(databaseSetupContextKey{}).(bool)
	if recoveryEnabled {
		// Controllers share the cache. Keep the instrumented transport in its
		// own slot while retaining the identity recorded in existing receipts.
		cacheKey += "/database-checkpoint"
		cfgHash += "/database-checkpoint"
	}
	if binding, ok := ctx.Value(databaseConfigBindingKey{}).(*databaseIdentity); ok {
		binding.configUID, binding.configHash, binding.profileConfigHash = uid, cfgHash, profileHash
	}
	return c.getOrCreate(ctx, cacheKey, cfgHash, func() (any, error) {
		p := ociprovider.ProviderForConfigurationWithOptions(authentication.options)
		diags := p.Configure(ctx, sdkterraform.NewResourceConfigRaw(cfg))
		if diags.HasError() {
			return nil, fmt.Errorf("cannot configure OCI provider: %v", diags)
		}
		providerMeta := p.Meta()
		if providerMeta == nil {
			return nil, fmt.Errorf("OCI provider Configure succeeded but returned nil meta")
		}
		if psqlDB {
			if err := psql.ConfigureResetRetryToken(providerMeta); err != nil {
				return nil, err
			}
		}
		if recoveryEnabled {
			if err := installDatabaseCheckpointTransport(providerMeta); err != nil {
				return nil, err
			}
		}
		return providerMeta, nil
	})
}

func inProcessProviderConfigurationHashes(cfg map[string]any) (cacheHash, profileHash string, err error) {
	fileCredentialFingerprint, err := ociprovider.InProcessFileCredentialFingerprint(cfg)
	if err != nil {
		return "", "", fmt.Errorf("cannot fingerprint OCI file-backed credentials: %w", err)
	}
	// The pinned provider hashes the entire OCI config file for cache invalidation.
	// A recovery receipt only needs the selected configuration and signing key.
	// An empty set of credential files has the SHA-256 digest of zero bytes.
	if fileCredentialFingerprint != fmt.Sprintf("%x", sha256.Sum256(nil)) {
		profileHash, err = providerConfigurationHash(cfg)
		if err != nil {
			return "", "", err
		}
	}
	hashInput := maps.Clone(cfg)
	if hashInput == nil {
		hashInput = map[string]any{}
	}
	hashInput["__in_process_file_credential_fingerprint"] = fileCredentialFingerprint
	cacheHash, err = providerConfigurationHash(hashInput)
	return cacheHash, profileHash, err
}

// NewCheckpointingSDKConnector preserves accepted Distributed Database operations when the
// pinned Upjet SDK connector returns diagnostics without retaining partial state.
func NewCheckpointingSDKConnector(kube client.Client, reader client.Reader, managementPoliciesEnabled bool, store *tjcontroller.OperationTrackerStore, setup upjetterraform.SetupFn, cfg *ujconfig.Resource, opts ...tjcontroller.TerraformPluginSDKAsyncOption) managed.ExternalConnecter {
	opts = append(slices.Clone(opts), tjcontroller.WithTerraformPluginSDKAsyncManagementPolicies(managementPoliciesEnabled))
	return &checkpointConnector{
		kube: kube, reader: reader, store: store, setup: setup, cfg: cfg, opts: opts,
		runtimeIdentity: true, managementPoliciesEnabled: managementPoliciesEnabled,
	}
}

const checkpointTimeout = 30 * time.Second

type checkpointConnector struct {
	kube                      client.Client
	reader                    client.Reader
	store                     *tjcontroller.OperationTrackerStore
	setup                     upjetterraform.SetupFn
	cfg                       *ujconfig.Resource
	opts                      []tjcontroller.TerraformPluginSDKAsyncOption
	journalNamespace          string
	runtimeIdentity           bool
	managementPoliciesEnabled bool
}

func (c *checkpointConnector) get(ctx context.Context, obj client.Object) error {
	reader := c.reader
	if reader == nil {
		reader = c.kube
	}
	return reader.Get(ctx, client.ObjectKeyFromObject(obj), obj)
}

func (c *checkpointConnector) Connect(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
	tr := mg.(resource.Terraformed)
	setupCtx := context.WithValue(ctx, databaseSetupContextKey{}, true)
	var binding databaseIdentity
	setupCtx = context.WithValue(setupCtx, databaseConfigBindingKey{}, &binding)
	resolved, err := c.setup(setupCtx, c.kube, mg)
	if err != nil {
		return nil, err
	}
	if err := binding.resolve(setupCtx, resolved.Meta, tr.GetTerraformResourceType()); err != nil {
		return nil, err
	}
	operation := &databaseOperation{connector: c, resource: tr, binding: binding}
	current, err := operation.readJournalAndCurrent(ctx)
	if err != nil {
		return nil, err
	}
	if current.GetGeneration() != tr.GetGeneration() ||
		!current.GetDeletionTimestamp().Equal(tr.GetDeletionTimestamp()) {
		return nil, errDatabaseJournalChanged
	}
	if current.GetResourceVersion() != tr.GetResourceVersion() {
		if err := refreshDatabaseObservation(tr, current); err != nil {
			return nil, err
		}
	}
	privateEndpoint := tr.GetTerraformResourceType() == privateEndpointResource
	if !c.store.Tracker(tr).LastOperation.IsRunning() {
		if privateEndpoint {
			if err := operation.recoverPrivateEndpoint(setupCtx, resolved.Meta); err != nil {
				return nil, err
			}
		}
		if action, ok := databaseGDSControlNodeAction(tr.GetTerraformResourceType()); ok {
			if err := action.recover(setupCtx, operation, resolved.Meta); err != nil {
				return nil, err
			}
		}
		if err := operation.resolveCreateID(setupCtx, resolved.Meta); err != nil {
			return nil, err
		}
	}
	if err := operation.restore(tr); err != nil {
		return nil, err
	}
	revision := operation.revision
	tracker := c.store.Tracker(tr)
	if !tracker.LastOperation.IsRunning() {
		state := tracker.GetTfState()
		if state != nil {
			observation, err := tr.GetObservation()
			if err != nil {
				return nil, err
			}
			if (revision.checkpoint != "" && state.ID != meta.GetExternalName(tr)) ||
				recoveryStateDiffers(state, observation) {
				// Upjet only reconstructs an empty tracker. Use the restored
				// receipt and applied triggers when the cached state is older.
				tracker.SetTfState(nil)
			}
		}
	}
	// The asynchronous SDK callbacks outlive reconciliation. They must not
	// capture the object Crossplane updates after Create or Update returns.
	snapshot := tr.DeepCopyObject().(resource.Terraformed)
	cfg := *c.cfg
	sdk := *cfg.TerraformResource
	cfg.TerraformResource = &sdk
	var createAttempt atomic.Pointer[databaseCreateAttempt]
	if privateEndpoint {
		update := sdk.UpdateContext
		reinstate := c.wrapAtRevision(snapshot, update, &revision, false, binding)
		sdk.UpdateContext = func(ctx context.Context, data *schema.ResourceData, provider any) diag.Diagnostics {
			old, next := data.GetChange(privateEndpointTrigger)
			if previous, ok := old.(int); ok {
				if desired, ok := next.(int); ok && desired > previous {
					return reinstate(ctx, data, provider)
				}
			}
			return update(ctx, data, provider)
		}
		if revision.checkpoint != "" {
			sdk.ReadContext = schema.ReadContextFunc(c.wrapAtRevision(snapshot, schema.UpdateContextFunc(sdk.ReadContext), &revision, true, binding))
		}
		if !operation.journal.allRejected() {
			sdk.CreateContext = func(context.Context, *schema.ResourceData, any) diag.Diagnostics {
				return diag.FromErr(errors.New("cannot recreate a private endpoint with an outstanding reinstate operation"))
			}
		}
	} else {
		create := c.wrapAtRevision(snapshot, schema.UpdateContextFunc(sdk.CreateContext), &revision, false, binding)
		if create != nil {
			sdk.CreateContext = func(ctx context.Context, data *schema.ResourceData, provider any) diag.Diagnostics {
				return create(context.WithValue(ctx, databaseCreateAttemptContextKey{}, createAttempt.Load()), data, provider)
			}
		}
		sdk.UpdateContext = c.wrapAtRevision(snapshot, sdk.UpdateContext, &revision, false, binding)
		sdk.ReadContext = schema.ReadContextFunc(c.wrapAtRevision(snapshot, schema.UpdateContextFunc(sdk.ReadContext), &revision, true, binding))
	}
	setup := func(ctx context.Context, kube client.Client, mg xpresource.Managed) (upjetterraform.Setup, error) {
		return resolved, nil
	}
	external, err := tjcontroller.NewTerraformPluginSDKAsyncConnector(c.kube, c.store, setup, &cfg, c.opts...).Connect(ctx, mg)
	if err != nil {
		return nil, err
	}
	if privateEndpoint && !operation.journal.allRejected() {
		return &privateEndpointExternal{ExternalClient: external, operation: operation, provider: resolved.Meta}, nil
	}
	if !privateEndpoint {
		return &databaseCreateExternal{ExternalClient: external, kube: c.kube, attempt: &createAttempt}, nil
	}
	return external, nil
}

func refreshDatabaseObservation(tr, current resource.Terraformed) error {
	old, err := tr.GetObservation()
	if err != nil {
		return err
	}
	observation, err := current.GetObservation()
	if err != nil {
		return err
	}
	// Generated observation setters unmarshal into the existing object.
	// Clear its previous fields so omitted or shortened maps do not survive.
	for field := range old {
		old[field] = nil
	}
	if err := tr.SetObservation(old); err != nil {
		return err
	}
	if err := tr.SetObservation(observation); err != nil {
		return err
	}
	if name := meta.GetExternalName(current); name != meta.GetExternalName(tr) {
		meta.SetExternalName(tr, name)
	}
	return nil
}

func recoveryStateDiffers(state *sdkterraform.InstanceState, observation map[string]any) bool {
	for _, field := range []string{"pending_work_request_id", "work_request_id"} {
		value, _ := observation[field].(string)
		if value != state.Attributes[field] {
			return true
		}
	}
	pending, _ := observation["action_pending"].(bool)
	if pending != (state.Attributes["action_pending"] == "true") {
		return true
	}
	for field, observed := range observation {
		if !recoveryField(field) {
			continue
		}
		actual := state.Attributes[field]
		switch value := observed.(type) {
		case string:
			if actual != value {
				return true
			}
		case bool:
			if (actual == "true") != value {
				return true
			}
		case float64:
			// Kubernetes' JSON observation represents Terraform integers as
			// floating-point values. An absent Terraform field has zero value.
			if actual == "" {
				actual = "0"
			}
			if actual != strconv.FormatFloat(value, 'f', -1, 64) {
				return true
			}
		}
	}
	return false
}

// An accepted create can return only a work-request ID. Resolve that ID before
// allowing Observe to report absence or deletion to remove its finalizer.
func (op *databaseOperation) resolveCreateID(ctx context.Context, provider any) error {
	for _, entry := range op.journal.Requests {
		if !entry.AwaitingResourceID {
			continue
		}
		if entry.ResourceID != "" {
			return op.saveResolvedCreate(entry, ctx)
		}
		workRequests, err := databaseWorkRequestClient(provider)
		if err != nil {
			return err
		}
		result, err := workRequests.GetWorkRequest(context.WithValue(ctx, databaseOperationContextKey{}, op), ocidatabase.GetWorkRequestRequest{WorkRequestId: &entry.WorkRequest})
		if err != nil {
			return fmt.Errorf("cannot resolve accepted database create %s: %w", entry.WorkRequest, err)
		}
		entity := "distributeddatabase"
		if strings.Contains(op.resource.GetTerraformResourceType(), "autonomous") {
			entity = "distributedautonomousdatabase"
		}
		for _, item := range result.Resources {
			if item.EntityType == nil || !strings.Contains(strings.ToLower(*item.EntityType), entity) ||
				item.ActionType != ocidatabase.ActionTypeCreated || item.Identifier == nil || *item.Identifier == "" {
				continue
			}
			entry.ResourceID = *item.Identifier
			if err := op.saveResolvedCreate(entry, ctx); err != nil {
				return err
			}
			return nil
		}
		if len(result.Resources) == 0 &&
			(result.Status == ocidatabase.OperationStatusFailed || result.Status == ocidatabase.OperationStatusCanceled) {
			// OCI confirmed that the create ended without a created resource.
			// Unfence correction and finalization, but surface the terminal result.
			entry.AwaitingResourceID, entry.Rejected, entry.Status = false, true, 0
			entry.WorkRequest = ""
			if err := op.save(ctx); err != nil {
				return err
			}
			return fmt.Errorf("accepted database create ended with status %s and created no resource", result.Status)
		}
		return fmt.Errorf("accepted database create %s has no resolved OCI identifier yet (status %s)", entry.WorkRequest, result.Status)
	}
	return nil
}

func databaseRecoveryClient(provider any, name string) (any, error) {
	clients, ok := provider.(interface{ GetClientWithError(string) (any, error) })
	if !ok {
		return nil, errors.New("OCI provider does not expose recovery clients")
	}
	return clients.GetClientWithError("oci_distributed_database." + name)
}

func databaseWorkRequestClient(provider any) (*ocidatabase.DistributedDbWorkRequestServiceClient, error) {
	raw, err := databaseRecoveryClient(provider, "DistributedDbWorkRequestServiceClient")
	if err != nil {
		return nil, err
	}
	workRequests, ok := raw.(*ocidatabase.DistributedDbWorkRequestServiceClient)
	if !ok {
		return nil, errors.New("OCI provider returned an unexpected work request client")
	}
	return workRequests, nil
}

func (op *databaseOperation) saveResolvedCreate(entry *databaseRequest, ctx context.Context) error {
	entry.AwaitingResourceID = false
	entry.Checkpoint = &databaseCheckpoint{
		ExternalName: entry.ResourceID,
		Observation: map[string]any{
			"pending_work_request_id":        entry.WorkRequest,
			"pending_work_request_operation": "create",
			"pending_work_request_action":    "CREATED",
		},
	}
	return op.save(ctx)
}

func (c *checkpointConnector) wrap(tr resource.Terraformed, operationCall schema.UpdateContextFunc, readOnly ...bool) schema.UpdateContextFunc {
	return c.wrapAtRevision(tr, operationCall, nil, len(readOnly) > 0 && readOnly[0])
}

func (c *checkpointConnector) wrapAtRevision(tr resource.Terraformed, operationCall schema.UpdateContextFunc, expected *databaseRevision, readOnly bool, binding ...databaseIdentity) schema.UpdateContextFunc {
	if operationCall == nil {
		return nil
	}
	return func(ctx context.Context, data *schema.ResourceData, provider any) diag.Diagnostics {
		attempt, _ := ctx.Value(databaseCreateAttemptContextKey{}).(*databaseCreateAttempt)
		operation := &databaseOperation{connector: c, resource: tr, data: data, createAttempt: attempt}
		if len(binding) > 0 {
			operation.binding = binding[0]
		}
		if err := operation.readJournal(ctx); err != nil {
			return diag.FromErr(err)
		}
		if expected != nil {
			if operation.revision != *expected {
				return diag.FromErr(errDatabaseJournalChanged)
			}
			defer func() { *expected = operation.revision }()
		}
		ctx = context.WithValue(ctx, databaseOperationContextKey{}, operation)
		previousID := data.Id()
		diagnostics := operationCall(ctx, data, provider)
		if readOnly && diagnostics.HasError() {
			released, err := operation.releaseMissingPendingCreate(ctx, provider, previousID)
			if err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
			if released {
				return nil
			}
		}
		privateEndpoint := tr.GetTerraformResourceType() == privateEndpointResource
		terminalEndpoint := privateEndpoint && !readOnly && diagnostics.HasError() && operation.terminalWorkRequest != ""
		if terminalEndpoint {
			if err := operation.completePrivateEndpoint(ctx, operation.terminalStatus); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
		} else if !diagnostics.HasError() {
			if err := operation.completeSynchronous(ctx); err != nil {
				diagnostics = append(diagnostics, diag.FromErr(err)...)
			}
			if !readOnly && privateEndpoint {
				if err := operation.completePrivateEndpoint(ctx, ""); err != nil {
					diagnostics = append(diagnostics, diag.FromErr(err)...)
				}
			}
		}
		terminal := diagnostics.HasError() && operation.terminalWorkRequest != "" && data.Id() != "" && c.cfg.TerraformResource.Schema["pending_work_request_id"] != nil
		deletingTerminalAction := diagnostics.HasError() && operation.terminalWorkRequest != "" &&
			data.Id() != "" && c.cfg.TerraformResource.Schema["action_pending"] != nil && tr.GetDeletionTimestamp() != nil
		if deletingTerminalAction {
			// A known failed action has no successful result to publish.
			// On deletion only, permit Crossplane to reach its finalizer.
			if err := clearDatabasePendingState(data, c.cfg.TerraformResource); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
			diagnostics = nil
		}
		if terminal {
			for _, entry := range operation.journal.Requests {
				if entry.WorkRequest == operation.terminalWorkRequest && entry.PreviousTrigger != nil {
					operation.appliedTriggers()[entry.Trigger] = *entry.PreviousTrigger
					break
				}
			}
			if err := clearDatabasePendingState(data, c.cfg.TerraformResource); err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
		}
		state := data.State()
		if state != nil && state.ID != "" {
			if !diagnostics.HasError() {
				if err := operation.checkpointCompletedGDSCreate(ctx, state.ID); err != nil {
					return append(diagnostics, diag.FromErr(err)...)
				}
			}
			for _, entry := range operation.journal.Requests {
				if entry.AwaitingResourceID && entry.WorkRequest == operation.pendingWorkID() {
					entry.ResourceID = state.ID
					entry.AwaitingResourceID = false
					entry.Checkpoint = &databaseCheckpoint{ExternalName: state.ID, Observation: map[string]any{
						"pending_work_request_id":        entry.WorkRequest,
						"pending_work_request_operation": "create",
						"pending_work_request_action":    "CREATED",
					}}
					if err := operation.save(ctx); err != nil {
						return append(diagnostics, diag.FromErr(err)...)
					}
				}
			}
		}
		if diagnostics.HasError() && (terminal || terminalEndpoint || hasPendingDatabaseOperation(state)) {
			state = operation.recoveryState(state)
		}
		if state == nil || state.ID == "" {
			if readOnly && !diagnostics.HasError() {
				if err := operation.releaseCompletedCreateAfterAbsence(ctx, provider, previousID); err != nil {
					return append(diagnostics, diag.FromErr(err)...)
				}
			}
			return diagnostics
		}
		if diagnostics.HasError() && !terminal && !terminalEndpoint && !hasPendingDatabaseOperation(state) {
			return diagnostics
		}
		// Upjet publishes ordinary observations. Only write recovery state when
		// this read has pending work or a previous receipt to settle.
		if readOnly && operation.revision.journal == "" && operation.revision.checkpoint == "" && !hasPendingDatabaseOperation(state) {
			return diagnostics
		}
		checkpointCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointTimeout)
		defer cancel()
		if err := operation.persist(checkpointCtx, state); err != nil {
			if !errors.Is(err, errDatabaseJournalChanged) {
				// Keep recoverable state during transient API unavailability.
				c.store.Tracker(tr).SetTfState(state)
			}
			return append(diagnostics, diag.FromErr(fmt.Errorf("cannot checkpoint OCI operation: %w", err))...)
		}
		c.store.Tracker(tr).SetTfState(state)
		if privateEndpoint && operation.privateEndpointFailure() != nil {
			// The observation has the attempted counter. Keep the failure
			// receipt for retries and status, without re-publishing the checkpoint.
			if err := operation.write(checkpointCtx, operation.revision.journal, ""); err != nil {
				diagnostics = append(diagnostics, diag.FromErr(err)...)
			}
			return diagnostics
		}
		// A failed read can still observe a definitive terminal work request.
		// Keep earlier unknown submissions fenced when clearing completed work.
		canClear := !diagnostics.HasError() || terminal
		if canClear && (terminal || readOnly) {
			for _, entry := range operation.journal.Requests {
				if entry.unresolved() {
					canClear = false
					break
				}
			}
		}
		if canClear {
			preserve, err := operation.preservePendingCreate(checkpointCtx)
			if err != nil {
				return append(diagnostics, diag.FromErr(err)...)
			}
			if preserve {
				return diagnostics
			}
			operation.journal = &databaseJournal{}
			checkpoint := operation.revision.checkpoint
			if !hasPendingDatabaseOperation(state) {
				checkpoint = ""
			}
			if err := operation.write(checkpointCtx, "", checkpoint); err != nil {
				diagnostics = append(diagnostics, diag.FromErr(err)...)
			}
		}
		return diagnostics
	}
}

func hasPendingDatabaseOperation(state *sdkterraform.InstanceState) bool {
	return state != nil && state.ID != "" &&
		(state.Attributes["action_pending"] == "true" || state.Attributes["pending_work_request_id"] != "")
}

func (op *databaseOperation) persist(ctx context.Context, state *sdkterraform.InstanceState) error {
	c, tr := op.connector, op.resource
	value, err := state.AttrsAsObjectValue(c.cfg.TerraformResource.CoreConfigSchema().ImpliedType())
	if err != nil {
		return err
	}
	observation, err := schema.StateValueToJSONMap(value, c.cfg.TerraformResource.CoreConfigSchema().ImpliedType())
	if err != nil {
		return err
	}
	if _, err := resource.GetConnectionDetails(observation, tr, c.cfg); err != nil {
		return err
	}
	observation, err = c.cfg.ApplyTFConversions(observation, ujconfig.FromTerraform)
	if err != nil {
		return err
	}
	externalName, err := c.cfg.ExternalName.GetExternalNameFn(observation)
	if err != nil {
		return err
	}
	// Take the managed-resource version before claiming the Secret revision.
	// A conflict must restart reconciliation with the latest durable state.
	current, err := op.current(ctx)
	if err != nil {
		return err
	}
	return op.publishObservation(ctx, current, externalName, observation)
}

func (op *databaseOperation) publishObservation(ctx context.Context, current resource.Terraformed, externalName string, observation map[string]any) error {
	checkpoint := databaseCheckpoint{ExternalName: externalName, Observation: map[string]any{}}
	for key, value := range observation {
		if recoveryField(key) {
			checkpoint.Observation[key] = value
		}
	}
	encoded, err := json.Marshal(checkpoint)
	if err != nil {
		return err
	}
	superseding := op.revision.checkpoint != ""
	if err := op.write(ctx, op.revision.journal, string(encoded)); err != nil {
		return err
	}
	before := current.DeepCopyObject().(client.Object)
	if superseding || meta.GetExternalName(current) != externalName {
		meta.SetExternalName(current, externalName)
		if superseding {
			// Advance resourceVersion even when the newer observation equals
			// existing status, so a delayed publisher cannot overwrite it.
			meta.AddAnnotations(current, map[string]string{"oci.upbound.io/database-checkpoint-version": op.revision.version})
		}
		if err := op.connector.kube.Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{})); err != nil {
			if apierrors.IsConflict(err) {
				return errDatabaseJournalChanged
			}
			return err
		}
		before = current.DeepCopyObject().(client.Object)
	}
	if err := current.SetObservation(observation); err != nil {
		return err
	}
	err = op.connector.kube.Status().Patch(ctx, current, client.MergeFromWithOptions(before, client.MergeFromWithOptimisticLock{}))
	if apierrors.IsConflict(err) {
		return errDatabaseJournalChanged
	}
	return err
}

const (
	databaseJournalAnnotation    = "oci.upbound.io/database-operation-journal"
	databaseCheckpointAnnotation = "oci.upbound.io/database-operation-checkpoint"
	// OCI retry tokens expire after 24 hours. Stop short of that limit when an
	// accepted response could not be saved; never submit under a fresh identity.
	databaseRetryWindow = 23 * time.Hour
)

type databaseSetupContextKey struct{}
type databaseOperationContextKey struct{}
type databaseRequestContextKey struct{}

// A prepared request carries the journal to claim after signing and breaker admission.
// Its receipt and request list are private until the dispatcher saves them.
type databaseSubmission struct {
	revision databaseRevision
	journal  databaseJournal
	receipt  *databaseRequest
}

type databaseCheckpoint struct {
	ExternalName string         `json:"externalName"`
	Observation  map[string]any `json:"observation"`
}

type databaseRequest struct {
	CreateAttempt      *databaseCreateAttempt `json:"createAttempt,omitempty"`
	Trigger            string                 `json:"trigger,omitempty"`
	PreviousTrigger    *int                   `json:"previousTrigger,omitempty"`
	FailureStatus      string                 `json:"failureStatus,omitempty"`
	AwaitingResourceID bool                   `json:"awaitingResourceID,omitempty"`
	Uncertain          bool                   `json:"uncertain,omitempty"`
	Completed          bool                   `json:"completed,omitempty"`
	Rejected           bool                   `json:"rejected,omitempty"`
	Fingerprint        string                 `json:"fingerprint"`
	Token              string                 `json:"token,omitempty"`
	Started            time.Time              `json:"started"`
	Status             int                    `json:"status,omitempty"`
	WorkRequest        string                 `json:"workRequest,omitempty"`
	ResourceID         string                 `json:"resourceID,omitempty"`
	Checkpoint         *databaseCheckpoint    `json:"checkpoint,omitempty"`
}

func (r *databaseRequest) unresolved() bool {
	return r.AwaitingResourceID || r.WorkRequest != "" && r.Checkpoint == nil || r.Status == 0 && !r.Rejected || r.Status != 0 && r.WorkRequest == "" && !r.Completed
}

type databaseJournal struct {
	ClosedCreateAttempt string             `json:"closedCreateAttempt,omitempty"`
	Configuration       string             `json:"configuration"`
	Requests            []*databaseRequest `json:"requests"`
}

var errDatabaseJournalChanged = errors.New("OCI operation journal changed during reconciliation")

type databaseRevision struct {
	version    string
	journal    string
	checkpoint string
}

type databaseOperation struct {
	revision               databaseRevision
	binding                databaseIdentity
	key                    []byte
	terminalWorkRequest    string
	terminalStatus         string
	successfulWorkRequest  string
	missingPendingCreateID string
	createAttempt          *databaseCreateAttempt
	connector              *checkpointConnector
	resource               resource.Terraformed
	data                   *schema.ResourceData
	journal                *databaseJournal
	checkpointed           string
	triggers               map[string]any
	synchronous            *databaseRequest
	synchronousTarget      string
}

// Install once, before cached metadata is visible to concurrent reconcilers.
// Context carries each resource's journal; the shared clients hold no resource state.
func installDatabaseCheckpointTransport(provider any) error {
	clients, ok := provider.(interface{ GetClientWithError(string) (any, error) })
	if !ok {
		return errors.New("OCI provider does not expose isolated SDK clients")
	}
	for _, name := range []string{"DistributedDbServiceClient", "DistributedAutonomousDbServiceClient", "DistributedDbWorkRequestServiceClient", "DistributedDbPrivateEndpointServiceClient"} {
		value, err := clients.GetClientWithError("oci_distributed_database." + name)
		if err != nil {
			return err
		}
		var base *ocicommon.BaseClient
		switch sdk := value.(type) {
		case *ocidatabase.DistributedDbServiceClient:
			base = &sdk.BaseClient
		case *ocidatabase.DistributedAutonomousDbServiceClient:
			base = &sdk.BaseClient
		case *ocidatabase.DistributedDbWorkRequestServiceClient:
			base = &sdk.BaseClient
		case *ocidatabase.DistributedDbPrivateEndpointServiceClient:
			base = &sdk.BaseClient
		default:
			return fmt.Errorf("unexpected OCI database SDK client %T", value)
		}
		previous := base.Interceptor
		base.Interceptor = func(req *http.Request) error {
			if previous != nil {
				if err := previous(req); err != nil {
					return err
				}
			}
			if op, ok := req.Context().Value(databaseOperationContextKey{}).(*databaseOperation); ok {
				return op.before(req)
			}
			return nil
		}
		base.HTTPClient = databaseDispatcher{next: base.HTTPClient}
	}
	return nil
}

type databaseDispatcher struct {
	next ocicommon.HTTPRequestDispatcher
}

func (d databaseDispatcher) Do(req *http.Request) (*http.Response, error) {
	op, _ := req.Context().Value(databaseOperationContextKey{}).(*databaseOperation)
	submission, _ := req.Context().Value(databaseRequestContextKey{}).(*databaseSubmission)
	if op == nil {
		return d.next.Do(req)
	}
	if op.connector.runtimeIdentity {
		if err := op.binding.verify(req); err != nil {
			return nil, err
		}
	}
	if submission == nil {
		return d.observeWorkRequest(req, op)
	}
	if submission.revision != op.revision {
		return nil, errDatabaseJournalChanged
	}
	saved := submission.receipt
	privateEndpoint := op.resource.GetTerraformResourceType() == privateEndpointResource
	if saved.Status != 0 {
		if saved.WorkRequest == "" && !privateEndpoint {
			return nil, errors.New("a synchronous OCI response was already received and cannot be replayed; recover its local completion before continuing")
		}
		if saved.Checkpoint == nil && !saved.AwaitingResourceID && !privateEndpoint {
			if err := op.captureResponse(req, saved); err != nil {
				return nil, err
			}
		}
		// Re-enter the provider callback with the original accepted response, allowing
		// its existing state machine to restore IDs and poll without another mutation.
		if err := op.save(req.Context()); err != nil {
			return nil, err
		}
		body, _ := json.Marshal(struct {
			ID string `json:"id,omitempty"`
		}{ID: saved.ResourceID})
		return &http.Response{StatusCode: saved.Status, Header: http.Header{"Opc-Work-Request-Id": {saved.WorkRequest}, "Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body)), ContentLength: int64(len(body)), Request: req}, nil
	}
	// Claim the signed mutation with the Secret version used to prepare it.
	// A signer or breaker failure never reaches this point.
	ctx := req.Context()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := op.saveJournal(ctx, &submission.journal, true); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		// The transport has not been called. Restore the exact previous receipt,
		// including any earlier uncertain attempt. The claim's resourceVersion
		// prevents this rollback from undoing another worker's submission.
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointTimeout)
		defer cancel()
		previous := submission.revision
		if rollbackErr := op.write(cleanup, previous.journal, previous.checkpoint); rollbackErr != nil {
			op.journal = &submission.journal
			return nil, errors.Join(err, fmt.Errorf("restore OCI journal after canceled dispatch: %w", rollbackErr))
		}
		return nil, err
	}
	op.journal = &submission.journal
	response, err := d.next.Do(req)
	if err != nil || response == nil {
		return response, err
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		// A definite rejection of a first attempt permits corrected input. A
		// rejection received after an earlier unknown outcome does not prove that
		// earlier attempt was unaccepted, so retain its retry identity and fence.
		if !saved.Uncertain && response.StatusCode >= 400 && response.StatusCode < 500 && response.StatusCode != http.StatusRequestTimeout && response.Header.Get("opc-work-request-id") == "" {
			saved.Rejected = true
			if err := op.save(req.Context()); err != nil {
				response.Body.Close()
				return nil, err
			}
		}
		return response, nil
	}
	workID := response.Header.Get("opc-work-request-id")
	if privateEndpoint {
		// This callback consumes only the response status and work-request
		// header. A 2xx with no work request is also safe to replay.
		saved.Status, saved.WorkRequest, saved.ResourceID = response.StatusCode, workID, op.data.Id()
		if err := op.save(req.Context()); err != nil {
			response.Body.Close()
			return nil, err
		}
		return response, nil
	}
	if workID == "" {
		// Persist only the receipt. Binary wallet responses must never be journaled.
		// Completion is acknowledged when the provider advances to its next call or
		// returns success, after it has consumed the response and done local work.
		saved.Status = response.StatusCode
		op.synchronous = saved
		op.synchronousTarget = req.Method + " " + req.URL.Path
		if err := op.save(req.Context()); err != nil {
			response.Body.Close()
			return nil, err
		}
		return response, nil
	}
	saved.Status, saved.WorkRequest = response.StatusCode, workID
	saved.AwaitingResourceID = op.data.Id() == "" &&
		op.connector.cfg.TerraformResource.Schema["pending_work_request_id"] != nil
	var captureErr error
	if !saved.AwaitingResourceID {
		captureErr = op.captureResponse(req, saved)
	}
	// Persist acceptance and the pending state together before reading the body.
	// A create without an ID can recover it from the accepted work request.
	if err := errors.Join(captureErr, op.save(req.Context())); err != nil {
		response.Body.Close()
		return nil, err
	}
	body, err := io.ReadAll(response.Body)
	response.Body.Close()
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	var identity struct {
		ID string `json:"id"`
	}
	// Keep only the identifier. Request/response payloads may contain credentials.
	if len(body) != 0 {
		_ = json.Unmarshal(body, &identity)
	}
	if identity.ID != "" {
		saved.ResourceID = identity.ID
		if saved.AwaitingResourceID {
			captureErr = op.captureResponse(req, saved)
			if captureErr != nil {
				saved.AwaitingResourceID = true
			}
		}
		if err := errors.Join(captureErr, op.save(req.Context())); err != nil {
			response.Body.Close()
			return nil, err
		}
	}
	op.connector.store.Tracker(op.resource).SetTfState(op.recoveryState(op.data.State()))
	return response, nil
}

func (op *databaseOperation) before(req *http.Request) error {
	privateEndpoint := op.resource.GetTerraformResourceType() == privateEndpointResource
	if privateEndpoint && (req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/actions/reinstateProxyInstance")) {
		return nil
	}
	if op.synchronous != nil && op.synchronousTarget != req.Method+" "+req.URL.Path {
		if err := op.completeSynchronous(req.Context()); err != nil {
			return err
		}
	}
	if req.Method == http.MethodGet || req.Method == http.MethodHead {
		if op.data == nil {
			return nil
		}
		state := op.recoveryState(op.data.State())
		if hasPendingDatabaseOperation(state) {
			fingerprint := state.ID + state.Attributes["work_request_id"] + state.Attributes["pending_work_request_id"]
			if op.checkpointed != fingerprint {
				if err := op.persist(req.Context(), state); err != nil {
					return err
				}
				op.checkpointed = fingerprint
			}
		}
		return nil
	}
	if op.journal == nil {
		if err := op.readJournal(req.Context()); err != nil {
			return err
		}
	}
	parameters, err := op.resource.GetMergedParameters(op.connector.managementPoliciesEnabled)
	if err != nil {
		return err
	}
	if privateEndpoint {
		parameters = privateEndpointInputs(op.data.Id(), op.data.Get(privateEndpointTrigger))
	}
	configuration, err := providerConfigurationHash(parameters)
	if err != nil {
		return err
	}
	journal := *op.journal
	if op.createAttempt != nil && journal.ClosedCreateAttempt == op.createAttempt.ID {
		return errors.New("OCI database create attempt was already acknowledged as rejected")
	}
	if journal.Configuration != configuration {
		for _, entry := range journal.Requests {
			if !entry.Rejected && !(privateEndpoint && entry.FailureStatus != "") {
				return errors.New("previous OCI operation is unresolved; restore its submitted spec before changing it")
			}
		}
		journal = databaseJournal{Configuration: configuration}
	}
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return err
		}
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	digest := hmac.New(sha256.New, op.key)
	fmt.Fprintf(digest, "%s %s\n", req.Method, req.URL.String())
	digest.Write(body)
	fingerprint := fmt.Sprintf("%x", digest.Sum(nil))
	journal.Requests = slices.Clone(journal.Requests)
	creatingWithoutID := op.createAttempt != nil && op.data != nil && op.data.Id() == ""
	var saved *databaseRequest
	// A rotated Secret changes the request fingerprint without changing the spec.
	// Even a matching rejection must not hide another outstanding request.
	for i, entry := range journal.Requests {
		if entry.Fingerprint != fingerprint {
			if creatingWithoutID && entry.acceptedCreate() {
				return errors.New("cannot submit a different create while an accepted OCI database create remains recorded")
			}
			if entry.unresolved() {
				return errors.New("an earlier OCI submission is unresolved; restore its submitted inputs before sending a different request")
			}
			continue
		}
		saved = entry
		if entry.Status == 0 {
			pending := *entry
			saved = &pending
			journal.Requests[i] = saved
		}
	}
	if saved == nil {
		const requestLimit = 32
		if len(journal.Requests) >= requestLimit {
			// Keep unresolved and accepted requests. Only replace proven
			// rejections when claiming a new signed request in the journal.
			journal.Requests = slices.DeleteFunc(journal.Requests, func(entry *databaseRequest) bool {
				return entry.Rejected
			})
			if len(journal.Requests) >= requestLimit {
				return errors.New("too many OCI operations in one reconciliation")
			}
		}
		saved = &databaseRequest{Fingerprint: fingerprint, Token: req.Header.Get("opc-retry-token"), Started: time.Now().UTC()}
		if creatingWithoutID {
			saved.CreateAttempt = op.createAttempt
		}
		journal.Requests = append(journal.Requests, saved)
	} else if saved.Status == 0 && !saved.Rejected {
		if saved.Token == "" || time.Since(saved.Started) >= databaseRetryWindow {
			return errors.New("OCI submission outcome is uncertain and cannot be safely retried; recover the existing work request before continuing")
		}
		// An existing intent without a definite outcome may already have executed.
		// Persist that history before retrying, even if the next response is a 4xx.
		saved.Uncertain = true
		if creatingWithoutID {
			saved.CreateAttempt = op.createAttempt
		}
	}
	if saved.Rejected {
		// Restore the unknown-outcome fence durably before sending the next attempt.
		saved.Rejected = false
		saved.Token = req.Header.Get("opc-retry-token")
		saved.Started = time.Now().UTC()
		saved.CreateAttempt = nil
		if creatingWithoutID {
			saved.CreateAttempt = op.createAttempt
		}
	}
	if saved.Token != "" {
		req.Header.Set("opc-retry-token", saved.Token)
	}
	*req = *req.WithContext(context.WithValue(req.Context(), databaseRequestContextKey{}, &databaseSubmission{revision: op.revision, journal: journal, receipt: saved}))
	return nil
}

func (op *databaseOperation) save(ctx context.Context) error {
	return op.saveJournal(ctx, op.journal, false)
}

func (op *databaseOperation) saveJournal(ctx context.Context, journal *databaseJournal, submitting bool) error {
	encoded, err := json.Marshal(journal)
	if err != nil {
		return err
	}
	checkpoint := op.revision.checkpoint
	if n := len(journal.Requests); n > 0 && journal.Requests[n-1].Checkpoint != nil {
		encodedCheckpoint, err := json.Marshal(journal.Requests[n-1].Checkpoint)
		if err != nil {
			return err
		}
		checkpoint = string(encodedCheckpoint)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), checkpointTimeout)
	defer cancel()
	current, err := op.current(ctx)
	if err != nil {
		return err
	}
	// A queued SDK create or update may outlive the desired operation.
	// Polling and recording a response to a prior submission must still work.
	if submitting && (current.GetGeneration() != op.resource.GetGeneration() || current.GetDeletionTimestamp() != nil) {
		return errors.New("managed resource changed or is being deleted before OCI database submission")
	}
	if submitting && op.createAttempt != nil && !op.createAttempt.matches(current) {
		return errors.New("database create attempt changed before OCI submission")
	}
	return op.writeFor(ctx, current, string(encoded), checkpoint)
}

func recoveryField(key string) bool {
	return key == "action_pending" || key == "work_request_id" || key == "retry_token" || strings.HasPrefix(key, "pending_") || strings.HasSuffix(key, "_trigger")
}

func pendingDatabaseObservation(observation map[string]any) bool {
	pending, _ := observation["action_pending"].(bool)
	workID, _ := observation["pending_work_request_id"].(string)
	return pending || workID != ""
}

func (op *databaseOperation) restore(tr resource.Terraformed) error {
	text := op.revision.checkpoint
	var checkpoint databaseCheckpoint
	switch {
	case text != "":
		if err := json.Unmarshal([]byte(text), &checkpoint); err != nil {
			return err
		}
	default:
		if failure := op.privateEndpointFailure(); tr.GetTerraformResourceType() == privateEndpointResource && failure != nil {
			checkpoint = *failure.Checkpoint
			break
		}
		observation, err := tr.GetObservation()
		if err != nil {
			return err
		}
		if pendingDatabaseObservation(observation) {
			return errors.New("managed resource reports pending OCI work without a trusted checkpoint")
		}
		return nil
	}
	observation, err := tr.GetObservation()
	if err != nil {
		return err
	}
	if observation == nil {
		observation = map[string]any{}
	}
	pending, _ := checkpoint.Observation["action_pending"].(bool)
	_, gdsAction := databaseGDSControlNodeAction(tr.GetTerraformResourceType())
	restoreGDS := gdsAction && op.journal.Configuration != ""
	if pendingDatabaseObservation(checkpoint.Observation) || restoreGDS {
		parameters, err := tr.GetMergedParameters(op.connector.managementPoliciesEnabled)
		if err != nil {
			return err
		}
		// Action resources need the submitted payload for their synthetic identity.
		// Main-resource updates must retain applied values: copying the whole plan
		// would consume later trigger increments before their requests are submitted.
		if pending || restoreGDS || checkpoint.Observation["pending_work_request_operation"] == "create" {
			maps.Copy(observation, parameters)
		}
		configuration, err := providerConfigurationHash(parameters)
		if err != nil {
			return err
		}
		if op.journal.Configuration != "" && op.journal.Configuration != configuration {
			return errors.New("restore the submitted database spec before resuming its accepted operation")
		}
	}
	maps.Copy(observation, checkpoint.Observation)
	meta.SetExternalName(tr, checkpoint.ExternalName)
	return tr.SetObservation(observation)
}

// Mirror only v9.16.0's public computed recovery fields, before its callback can
// enter polling. No request payloads or sensitive inputs go into the journal.
func (op *databaseOperation) captureResponse(req *http.Request, saved *databaseRequest) error {
	if _, ok := databaseGDSControlNodeAction(op.resource.GetTerraformResourceType()); ok {
		// The action's ID only represents a completed operation. Keep the raw
		// receipt unresolved until the SDK or Connect verifies completion.
		return nil
	}
	d := op.data
	fields := op.connector.cfg.TerraformResource.Schema
	if saved.Token != "" && fields["retry_token"] != nil {
		if err := d.Set("retry_token", saved.Token); err != nil {
			return err
		}
	}
	if fields["action_pending"] != nil {
		target := "distributed_database_id"
		autonomous := strings.Contains(op.resource.GetTerraformResourceType(), "autonomous")
		if autonomous {
			target = "distributed_autonomous_database_id"
		}
		kind := ""
		for _, candidate := range []string{"insert_dg", "remove_dg", "insert", "remove"} {
			if fields[candidate] != nil {
				kind = candidate
				break
			}
		}
		keys := []string{target, kind}
		prefix := "DistributedDatabase" + strings.ToUpper(strings.ReplaceAll(kind, "_", "")) + "Action-"
		if kind == "" {
			keys = []string{target, "is_rebalance_required"}
			prefix = "DistributedDatabaseConfigureShardingAction-"
			if autonomous {
				prefix = "DistributedAutonomousDatabaseConfigureShardingAction-"
				keys = append(keys, "ca_bundle_id", "certificate_id")
			}
		}
		values := map[string]any{}
		for _, key := range keys {
			values[key] = d.Get(key)
		}
		encoded, err := json.Marshal(values)
		if err != nil {
			return err
		}
		d.SetId(fmt.Sprintf("%s%x", prefix, sha1.Sum(encoded)))
		if err := d.Set("work_request_id", saved.WorkRequest); err != nil {
			return err
		}
		if err := d.Set("action_pending", true); err != nil {
			return err
		}
	} else {
		operation, action, operationalState := "update", "UPDATED", ""
		if d.Id() == "" {
			if saved.ResourceID == "" {
				// The accepted receipt is already durable. Let the pinned provider
				// poll the work request to discover the external identifier.
				return nil
			}
			d.SetId(saved.ResourceID)
			saved.AwaitingResourceID = false
			operation, action = "create", "CREATED"
		}
		switch path.Base(req.URL.Path) {
		case "changeDbBackupConfig":
			operation = "backup_config"
		case "startDatabase":
			operation, operationalState = "operational_state", "AVAILABLE"
		case "stopDatabase":
			operation, operationalState = "operational_state", "STOPPED"
		}
		for key, value := range map[string]string{"pending_work_request_id": saved.WorkRequest, "pending_work_request_operation": operation, "pending_work_request_action": action, "pending_operational_state": operationalState} {
			if fields[key] != nil {
				if err := d.Set(key, value); err != nil {
					return err
				}
			}
		}
	}
	if fields["action_pending"] == nil {
		triggers := op.appliedTriggers()
		if d.Get("pending_work_request_operation") == "create" {
			// Initial counters are configuration baselines, not pending update actions.
			for trigger := range triggers {
				triggers[trigger] = d.Get(trigger)
			}
		} else {
			trigger := databaseActionTrigger(path.Base(req.URL.Path))
			if fields[trigger] != nil {
				if old, next := d.GetChange(trigger); next != nil {
					if previous, ok := old.(int); ok {
						saved.Trigger, saved.PreviousTrigger = trigger, &previous
					}
				}
				triggers[trigger] = d.Get(trigger)
			}
		}
	}
	op.captureCheckpoint(saved)
	return nil
}

func (op *databaseOperation) captureCheckpoint(saved *databaseRequest) {
	d := op.data
	fields := op.connector.cfg.TerraformResource.Schema
	checkpoint := &databaseCheckpoint{ExternalName: d.Id(), Observation: map[string]any{}}
	for key, field := range fields {
		if !recoveryField(key) {
			continue
		}
		value := d.Get(key)
		if field.Type == schema.TypeBool || field.Type == schema.TypeString || field.Type == schema.TypeInt {
			checkpoint.Observation[key] = value
		}
	}
	if fields["action_pending"] == nil {
		maps.Copy(checkpoint.Observation, op.appliedTriggers())
	}
	saved.Checkpoint = checkpoint
}

// Only accepted trigger operations advance in partial state. The live ResourceData
// keeps its original plan so later steps in the same callback still see changes.
func (op *databaseOperation) appliedTriggers() map[string]any {
	if op.triggers != nil {
		return op.triggers
	}
	op.triggers = map[string]any{}
	for name, field := range op.connector.cfg.TerraformResource.Schema {
		if field.Type != schema.TypeInt || !strings.HasSuffix(name, "_trigger") {
			continue
		}
		old, _ := op.data.GetChange(name)
		if old == nil {
			old = 0
		}
		op.triggers[name] = old
	}
	if op.journal != nil {
		for _, entry := range op.journal.Requests {
			if entry.Checkpoint == nil {
				continue
			}
			for name, value := range entry.Checkpoint.Observation {
				if strings.HasSuffix(name, "_trigger") {
					op.triggers[name] = value
				}
			}
		}
	}
	return op.triggers
}

func (op *databaseOperation) recoveryState(state *sdkterraform.InstanceState) *sdkterraform.InstanceState {
	if state == nil || op.connector.cfg.TerraformResource.Schema["action_pending"] != nil {
		return state
	}
	copy := *state
	copy.Attributes = maps.Clone(state.Attributes)
	for name, value := range op.appliedTriggers() {
		switch n := value.(type) {
		case int:
			copy.Attributes[name] = strconv.Itoa(n)
		case float64:
			copy.Attributes[name] = strconv.Itoa(int(n))
		}
	}
	return &copy
}

func databaseActionTrigger(action string) string {
	return map[string]string{
		"addGdsControlNode":               "add_gds_control_node_trigger",
		"changeDbBackupConfig":            "change_db_backup_config_trigger",
		"configureAutoResourceManagement": "configure_auto_resource_management_trigger",
		"configureGsmWallet":              "configure_gsm_wallet_trigger",
		"configureSharding":               "configure_sharding_trigger",
		"generateWallet":                  "generate_wallet_trigger",
		"moveReplicationUnit":             "move_replication_unit_trigger",
		"recreateFailedResource":          "recreate_failed_resource_trigger",
		"scaleGsms":                       "scale_gsms_trigger",
		"startDatabase":                   "start_database_trigger",
		"stopDatabase":                    "stop_database_trigger",
		"validateCaBundle":                "validate_ca_bundle_trigger",
		"validateNetwork":                 "validate_network_trigger",
	}[action]
}

func (op *databaseOperation) completeSynchronous(ctx context.Context) error {
	saved := op.synchronous
	if saved == nil {
		return nil
	}
	fields := op.connector.cfg.TerraformResource.Schema
	if fields["action_pending"] == nil {
		trigger := databaseActionTrigger(path.Base(op.synchronousTarget))
		if fields[trigger] != nil {
			op.appliedTriggers()[trigger] = op.data.Get(trigger)
		}
	}
	saved.Completed = true
	op.captureCheckpoint(saved)
	if err := op.save(ctx); err != nil {
		return err
	}
	op.synchronous = nil
	op.synchronousTarget = ""
	return nil
}

// A successful GET of the exact pending work request distinguishes a terminal
// outcome from a lost response or polling failure. Preserve the original body
// for the SDK, which still reports its own operation error.
func (d databaseDispatcher) observeWorkRequest(req *http.Request, op *databaseOperation) (*http.Response, error) {
	response, err := d.next.Do(req)
	if err != nil || response == nil || req.Method != http.MethodGet {
		return response, err
	}
	if op.observesPendingCreateTarget(req) {
		op.missingPendingCreateID = ""
		if response.StatusCode == http.StatusNotFound {
			body, err := io.ReadAll(response.Body)
			_ = response.Body.Close()
			if err != nil {
				return nil, err
			}
			response.Body = io.NopCloser(bytes.NewReader(body))
			var result struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(body, &result) == nil && strings.EqualFold(result.Code, "NotFound") {
				op.missingPendingCreateID = op.data.Id()
			}
		}
		return response, nil
	}
	if response.StatusCode != http.StatusOK {
		return response, nil
	}
	workID := path.Base(req.URL.Path)
	if path.Base(path.Dir(req.URL.Path)) != "workRequests" || (op.data == nil || workID != op.pendingWorkID()) {
		return response, nil
	}
	body, err := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if err != nil {
		return nil, err
	}
	response.Body = io.NopCloser(bytes.NewReader(body))
	var result struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &result) == nil {
		switch result.Status {
		case "FAILED", "CANCELED":
			op.terminalWorkRequest = workID
			op.terminalStatus = result.Status
		case "SUCCEEDED":
			op.successfulWorkRequest = workID
		}
	}
	return response, nil
}

func (op *databaseOperation) pendingWorkID() string {
	if op.resource.GetTerraformResourceType() == privateEndpointResource && len(op.journal.Requests) > 0 {
		return op.journal.Requests[len(op.journal.Requests)-1].WorkRequest
	}
	for _, field := range []string{"pending_work_request_id", "work_request_id"} {
		if value, ok := op.data.Get(field).(string); ok && value != "" {
			return value
		}
	}
	return ""
}

var databasePendingStateZeros = map[string]any{
	"action_pending": false, "work_request_id": "", "pending_work_request_id": "",
	"pending_work_request_operation": "", "pending_work_request_action": "", "pending_operational_state": "",
}

func clearDatabasePendingState(data *schema.ResourceData, sdk *schema.Resource) error {
	for field, zero := range databasePendingStateZeros {
		if sdk.Schema[field] != nil {
			if err := data.Set(field, zero); err != nil {
				return err
			}
		}
	}
	return nil
}
