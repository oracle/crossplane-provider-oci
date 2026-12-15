/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
)

const (
	privateEndpointResource = "oci_distributed_database_distributed_database_private_endpoint"
	privateEndpointTrigger  = "reinstate_proxy_instance_trigger"
)

func privateEndpointInputs(id string, trigger any) map[string]any {
	return map[string]any{"id": id, privateEndpointTrigger: trigger}
}

type privateEndpointExternal struct {
	managed.ExternalClient
	operation *databaseOperation
	provider  any
}

func (e *privateEndpointExternal) Observe(ctx context.Context, mg xpresource.Managed) (managed.ExternalObservation, error) {
	observation, err := e.ExternalClient.Observe(ctx, mg)
	if failure := e.operation.privateEndpointFailure(); failure != nil {
		failureErr := fmt.Errorf("private endpoint reinstate work request %s ended with status %s", failure.WorkRequest, failure.FailureStatus)
		mg.SetConditions(resource.LastAsyncOperationCondition(failureErr))
	}
	if err == nil && !observation.ResourceExists && mg.GetDeletionTimestamp() == nil {
		if err := e.operation.settleMissingPrivateEndpoint(ctx, e.provider); err != nil {
			return managed.ExternalObservation{}, err
		}
		// This external client was built against the outstanding receipt.
		// Reconnect before permitting a stock Create for the missing endpoint.
		return managed.ExternalObservation{}, errors.New("private endpoint reinstate settled after endpoint deletion; retry reconciliation")
	}
	return observation, err
}

func (op *databaseOperation) settleMissingPrivateEndpoint(ctx context.Context, provider any) error {
	ctx = context.WithValue(ctx, databaseOperationContextKey{}, op)
	entry := op.journal.Requests[len(op.journal.Requests)-1]
	if entry.ResourceID == "" || entry.ResourceID != meta.GetExternalName(op.resource) {
		return errors.New("cannot verify missing private endpoint without its original OCI identifier")
	}
	if entry.WorkRequest != "" && entry.unresolved() {
		if err := privateEndpointWorkSettled(ctx, provider, entry.WorkRequest); err != nil {
			return err
		}
	} else if entry.Status == 0 {
		return errors.New("cannot recreate private endpoint before its reinstate submission is resolved")
	}
	result, err := getPrivateEndpoint(ctx, provider, entry.ResourceID)
	if err != nil {
		if !definitiveDatabaseNotFound(err) {
			return fmt.Errorf("could not verify private endpoint deletion with the original OCI credentials: %w", err)
		}
	} else if result.LifecycleState != ocidatabase.DistributedDatabasePrivateEndpointLifecycleStateDeleted {
		return errors.New("cannot confirm private endpoint deletion while its reinstate receipt is outstanding")
	}
	return op.write(ctx, "", "")
}

func (op *databaseOperation) recoverPrivateEndpoint(ctx context.Context, provider any) error {
	ctx = context.WithValue(ctx, databaseOperationContextKey{}, op)
	for _, entry := range op.journal.Requests {
		if !entry.unresolved() {
			continue
		}
		if op.resource.GetDeletionTimestamp() != nil {
			return op.settlePrivateEndpointForDeletion(ctx, provider, entry)
		}
		// A fresh Update can replay the receipt and then apply ordinary
		// changes. Require the original endpoint and trigger, not the rest
		// of the spec, which may include unrelated edits or corrections.
		parameters, err := op.resource.GetMergedParameters(op.connector.managementPoliciesEnabled)
		if err != nil {
			return err
		}
		configuration, err := providerConfigurationHash(privateEndpointInputs(meta.GetExternalName(op.resource), parameters[privateEndpointTrigger]))
		if err != nil {
			return err
		}
		if configuration != op.journal.Configuration {
			return errors.New("restore the submitted private endpoint ID and reinstate trigger before resuming the operation")
		}
	}
	return nil
}

func (op *databaseOperation) settlePrivateEndpointForDeletion(ctx context.Context, provider any, entry *databaseRequest) error {
	switch {
	case entry.WorkRequest != "":
		if err := privateEndpointWorkSettled(ctx, provider, entry.WorkRequest); err != nil {
			return err
		}
	case entry.Status != 0 && entry.ResourceID != "":
		// OCI returned a successful response without a work request. Check
		// the endpoint directly before allowing its ordinary Delete callback.
		result, err := getPrivateEndpoint(ctx, provider, entry.ResourceID)
		if err != nil {
			if !definitiveDatabaseNotFound(err) {
				return err
			}
		} else {
			switch result.LifecycleState {
			case ocidatabase.DistributedDatabasePrivateEndpointLifecycleStateActive,
				ocidatabase.DistributedDatabasePrivateEndpointLifecycleStateFailed,
				ocidatabase.DistributedDatabasePrivateEndpointLifecycleStateDeleted:
			default:
				return fmt.Errorf("private endpoint %s has lifecycle state %s", entry.ResourceID, result.LifecycleState)
			}
		}
	default:
		return errors.New("private endpoint reinstate submission must be resolved before deletion")
	}
	return op.write(ctx, "", "")
}

func privateEndpointWorkSettled(ctx context.Context, provider any, workID string) error {
	workRequests, err := databaseWorkRequestClient(provider)
	if err != nil {
		return err
	}
	result, err := workRequests.GetWorkRequest(ctx, ocidatabase.GetWorkRequestRequest{WorkRequestId: &workID})
	if err != nil {
		return err
	}
	switch result.Status {
	case ocidatabase.OperationStatusSucceeded, ocidatabase.OperationStatusCanceled, ocidatabase.OperationStatusFailed:
		return nil
	default:
		return fmt.Errorf("private endpoint reinstate work request %s has status %s", workID, result.Status)
	}
}

func definitiveDatabaseNotFound(err error) bool {
	service, ok := ocicommon.IsServiceError(err)
	return ok && service.GetHTTPStatusCode() == http.StatusNotFound && strings.EqualFold(service.GetCode(), "NotFound")
}

func getPrivateEndpoint(ctx context.Context, provider any, id string) (ocidatabase.GetDistributedDatabasePrivateEndpointResponse, error) {
	raw, err := databaseRecoveryClient(provider, "DistributedDbPrivateEndpointServiceClient")
	if err != nil {
		return ocidatabase.GetDistributedDatabasePrivateEndpointResponse{}, err
	}
	endpoints, ok := raw.(*ocidatabase.DistributedDbPrivateEndpointServiceClient)
	if !ok {
		return ocidatabase.GetDistributedDatabasePrivateEndpointResponse{}, errors.New("OCI provider returned an unexpected private endpoint client")
	}
	return endpoints.GetDistributedDatabasePrivateEndpoint(ctx, ocidatabase.GetDistributedDatabasePrivateEndpointRequest{DistributedDatabasePrivateEndpointId: &id})
}

func (op *databaseOperation) privateEndpointFailure() *databaseRequest {
	if len(op.journal.Requests) != 0 {
		entry := op.journal.Requests[len(op.journal.Requests)-1]
		if entry.FailureStatus != "" && entry.Checkpoint != nil {
			return entry
		}
	}
	return nil
}

func (op *databaseOperation) completePrivateEndpoint(ctx context.Context, failure string) error {
	if len(op.journal.Requests) == 0 {
		return nil
	}
	entry := op.journal.Requests[len(op.journal.Requests)-1]
	if entry.Status == 0 {
		return nil
	}
	if op.data.Id() == "" {
		return errors.New("cannot checkpoint a completed reinstate without a private endpoint ID")
	}
	op.appliedTriggers()[privateEndpointTrigger] = op.data.Get(privateEndpointTrigger)
	op.captureCheckpoint(entry)
	entry.Completed = true
	entry.FailureStatus = failure
	return op.save(ctx)
}
