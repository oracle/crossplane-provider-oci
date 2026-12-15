/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"crypto/sha1"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
)

type gdsControlNodeAction struct {
	target   string
	entity   string
	idPrefix string
	client   string
}

func databaseGDSControlNodeAction(resourceType string) (gdsControlNodeAction, bool) {
	switch resourceType {
	case "oci_distributed_database_distributed_databases_add_gds_control_node":
		return gdsControlNodeAction{
			target: "distributed_database_id", entity: "distributeddatabase",
			idPrefix: "DistributedDatabaseGdsControlNodeAction-", client: "DistributedDbServiceClient",
		}, true
	case "oci_distributed_database_distributed_autonomous_databases_add_gds_control_node":
		return gdsControlNodeAction{
			target: "distributed_autonomous_database_id", entity: "distributedautonomousdatabase",
			idPrefix: "DistributedAutonomousDatabaseGdsControlNodeAction-", client: "DistributedAutonomousDbServiceClient",
		}, true
	default:
		return gdsControlNodeAction{}, false
	}
}

// The pinned standalone action has no pending fields and its Read is a no-op.
// Settle a durable receipt before handing the resource back to normal Observe.
func (a gdsControlNodeAction) recover(ctx context.Context, op *databaseOperation, provider any) error {
	ctx = context.WithValue(ctx, databaseOperationContextKey{}, op)
	deleting := op.resource.GetDeletionTimestamp() != nil
	for _, entry := range op.journal.Requests {
		if !entry.unresolved() {
			if deleting && entry.Checkpoint != nil {
				return op.write(ctx, "", "")
			}
			continue
		}
		if entry.WorkRequest == "" {
			if deleting {
				return errors.New("AddGdsControlNode submission must be resolved before deletion")
			}
			// Let Create use the original retry identity if acceptance is unknown.
			continue
		}
		workRequests, err := databaseWorkRequestClient(provider)
		if err != nil {
			return err
		}
		result, err := workRequests.GetWorkRequest(ctx, ocidatabase.GetWorkRequestRequest{WorkRequestId: &entry.WorkRequest})
		if err != nil {
			return fmt.Errorf("cannot recover AddGdsControlNode work request %s: %w", entry.WorkRequest, err)
		}
		if deleting {
			switch result.Status {
			case ocidatabase.OperationStatusSucceeded, ocidatabase.OperationStatusFailed, ocidatabase.OperationStatusCanceled:
				// Delete for this action only removes local state. OCI has
				// stopped processing it, so no further work needs protection.
				return op.write(ctx, "", "")
			}
		}
		if result.Status != ocidatabase.OperationStatusSucceeded {
			return fmt.Errorf("AddGdsControlNode work request %s has status %s", entry.WorkRequest, result.Status)
		}
		if err := a.checkCreatedResource(result); err != nil {
			return err
		}
		return a.complete(ctx, op, entry, provider)
	}
	return nil
}

func (a gdsControlNodeAction) checkCreatedResource(result ocidatabase.GetWorkRequestResponse) error {
	for _, item := range result.Resources {
		if item.EntityType != nil && strings.Contains(strings.ToLower(*item.EntityType), a.entity) &&
			item.ActionType == ocidatabase.ActionTypeCreated && item.Identifier != nil {
			return nil
		}
	}
	return errors.New("completed AddGdsControlNode work request has no created database entity")
}

func (a gdsControlNodeAction) complete(ctx context.Context, op *databaseOperation, entry *databaseRequest, provider any) error {
	parameters, err := op.resource.GetMergedParameters(op.connector.managementPoliciesEnabled)
	if err != nil {
		return err
	}
	configuration, err := providerConfigurationHash(parameters)
	if err != nil {
		return err
	}
	if configuration != op.journal.Configuration {
		return errors.New("restore the submitted AddGdsControlNode spec before resuming its accepted operation")
	}
	target, _ := parameters[a.target].(string)
	if target == "" {
		return errors.New("AddGdsControlNode recovery has no target database")
	}
	if err := a.checkDatabaseReady(ctx, provider, target); err != nil {
		return err
	}
	// Match the pinned provider's synthetic ID, including the zero value for
	// an omitted subnet. The checkpoint contains no submitted input fields.
	values := map[string]string{a.target: target}
	values["public_ssh_key"], _ = parameters["public_ssh_key"].(string)
	values["subnet_id"], _ = parameters["subnet_id"].(string)
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	entry.Checkpoint = &databaseCheckpoint{
		ExternalName: fmt.Sprintf("%s%x", a.idPrefix, sha1.Sum(encoded)),
		Observation:  map[string]any{},
	}
	return op.save(ctx)
}

func (a gdsControlNodeAction) checkDatabaseReady(ctx context.Context, provider any, target string) error {
	raw, err := databaseRecoveryClient(provider, a.client)
	if err != nil {
		return err
	}
	var state string
	switch client := raw.(type) {
	case *ocidatabase.DistributedDbServiceClient:
		result, err := client.GetDistributedDatabase(ctx, ocidatabase.GetDistributedDatabaseRequest{DistributedDatabaseId: &target})
		if err != nil {
			return err
		}
		state = string(result.LifecycleState)
	case *ocidatabase.DistributedAutonomousDbServiceClient:
		result, err := client.GetDistributedAutonomousDatabase(ctx, ocidatabase.GetDistributedAutonomousDatabaseRequest{DistributedAutonomousDatabaseId: &target})
		if err != nil {
			return err
		}
		state = string(result.LifecycleState)
	default:
		return errors.New("OCI provider returned an unexpected database client for AddGdsControlNode recovery")
	}
	if state != "ACTIVE" && state != "INACTIVE" {
		return fmt.Errorf("AddGdsControlNode target database %s has lifecycle state %s", target, state)
	}
	return nil
}
