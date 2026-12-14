/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	upjetterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	sdkterraform "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Decode into the supplied destination, as the typed Kubernetes REST client does.
type databaseJSONReader struct {
	client.Reader
	live []byte
}

func (r databaseJSONReader) Get(_ context.Context, _ client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
	return json.Unmarshal(r.live, obj)
}

func TestDatabaseLiveReadDropsFieldsOmittedFromAPIResponse(t *testing.T) {
	c, tr, _ := databaseRecoveryFixture(t, false)
	live, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	c.reader = databaseJSONReader{live: live}
	meta.SetExternalName(tr, "removed")
	if err := tr.SetObservation(map[string]any{"action_pending": true}); err != nil {
		t.Fatal(err)
	}
	current, err := (&databaseOperation{connector: c, resource: tr}).current(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	observed, err := current.GetObservation()
	if err != nil {
		t.Fatal(err)
	}
	if meta.GetExternalName(current) != "" || pendingDatabaseObservation(observed) {
		t.Fatal("live read retained fields omitted by the API")
	}
}

func TestDatabaseConnectReconcilesWarmTrackerWithRecoveryState(t *testing.T) {
	tests := map[string]struct {
		checkpointWorkID string
		active           bool
		wantWorkID       string
		wantOriginal     bool
	}{
		"completed and checkpoint cleared": {},
		"newer request still pending":      {checkpointWorkID: "newer", wantWorkID: "newer"},
		"current request still pending":    {checkpointWorkID: "older", wantWorkID: "older", wantOriginal: true},
		"worker active":                    {active: true, wantWorkID: "older", wantOriginal: true},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, tr, _ := databaseRecoveryFixture(t, false)
			binding := configureDatabaseTrackerFixture(c)
			const externalName = "insert-action"
			meta.SetExternalName(tr, externalName)
			if err := c.kube.Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			op := &databaseOperation{connector: c, resource: tr, binding: binding}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			var checkpoint string
			if tc.checkpointWorkID != "" {
				value, err := json.Marshal(databaseCheckpoint{
					ExternalName: externalName,
					Observation:  map[string]any{"action_pending": true, "work_request_id": tc.checkpointWorkID},
				})
				if err != nil {
					t.Fatal(err)
				}
				checkpoint = string(value)
			}
			if err := op.write(t.Context(), "", checkpoint); err != nil {
				t.Fatal(err)
			}
			tracker := c.store.Tracker(tr)
			original := &sdkterraform.InstanceState{
				ID:         externalName,
				Attributes: map[string]string{"action_pending": "true", "work_request_id": "older"},
			}
			tracker.SetTfState(original)
			if tc.active {
				if !tracker.LastOperation.MarkStart("create") {
					t.Fatal("could not start test worker")
				}
				t.Cleanup(tracker.LastOperation.MarkEnd)
			}

			if _, err := c.Connect(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			state := tracker.GetTfState()
			if state == nil {
				t.Fatal("Upjet did not reconstruct the tracker")
			}
			if actual := state.Attributes["work_request_id"]; actual != tc.wantWorkID {
				t.Fatalf("work request = %q, want %q", actual, tc.wantWorkID)
			}
			if actual := state.Attributes["action_pending"] == "true"; actual != (tc.wantWorkID != "") {
				t.Fatalf("pending = %t, work request = %q", actual, tc.wantWorkID)
			}
			if actual := state == original; actual != tc.wantOriginal {
				t.Fatalf("retained original tracker = %t, want %t", actual, tc.wantOriginal)
			}
		})
	}
}

func TestDatabaseConnectReconcilesWarmTrackerAfterSynchronousTrigger(t *testing.T) {
	for _, location := range []string{"checkpoint", "status"} {
		t.Run(location, func(t *testing.T) {
			const externalName = "database-id"
			const trigger = "generate_wallet_trigger"
			c, tr := mainDatabaseReceiptFixture(t, externalName)
			binding := configureDatabaseTrackerFixture(c)
			c.cfg.TerraformResource.Schema[trigger] = &schema.Schema{Type: schema.TypeInt, Optional: true}
			c.cfg.TerraformResource.Schema["display_name"] = &schema.Schema{Type: schema.TypeString, Optional: true}
			observation := map[string]any{"display_name": "wallet-db", trigger: 3}
			var checkpoint string
			if location == "checkpoint" {
				encoded, err := json.Marshal(databaseCheckpoint{ExternalName: externalName, Observation: map[string]any{trigger: 4}})
				if err != nil {
					t.Fatal(err)
				}
				checkpoint = string(encoded)
			} else {
				observation[trigger] = 4
			}
			if err := tr.SetObservation(observation); err != nil {
				t.Fatal(err)
			}
			if err := c.kube.Status().Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			op := &databaseOperation{connector: c, resource: tr, binding: binding}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := op.write(t.Context(), "", checkpoint); err != nil {
				t.Fatal(err)
			}
			tracker := c.store.Tracker(tr)
			tracker.SetTfState(&sdkterraform.InstanceState{
				ID:         externalName,
				Attributes: map[string]string{trigger: "3", "display_name": "wallet-db"},
			})
			if _, err := c.Connect(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			state := tracker.GetTfState()
			if state == nil || state.Attributes[trigger] != "4" || state.Attributes["display_name"] != "wallet-db" {
				t.Fatalf("Upjet did not reconstruct the applied trigger and existing observation: %#v", state)
			}
		})
	}
}

func TestDatabaseConnectUsesLiveStatusAfterCheckpointClears(t *testing.T) {
	for _, kind := range []string{"warm", "cold", "stale generation"} {
		t.Run(kind, func(t *testing.T) {
			const externalName = "database-id"
			const trigger = "generate_wallet_trigger"
			c, tr := mainDatabaseReceiptFixture(t, externalName)
			binding := configureDatabaseTrackerFixture(c)
			c.cfg.TerraformResource.Schema[trigger] = &schema.Schema{Type: schema.TypeInt, Optional: true}
			c.cfg.TerraformResource.Schema["display_name"] = &schema.Schema{Type: schema.TypeString, Optional: true}
			ctx := t.Context()
			if err := c.get(ctx, tr); err != nil {
				t.Fatal(err)
			}
			if err := tr.SetParameters(map[string]any{trigger: 1}); err != nil {
				t.Fatal(err)
			}
			if err := c.kube.Update(ctx, tr); err != nil {
				t.Fatal(err)
			}
			if err := tr.SetObservation(map[string]any{trigger: 0, "pending_work_request_id": "old-work"}); err != nil {
				t.Fatal(err)
			}
			if err := c.kube.Status().Update(ctx, tr); err != nil {
				t.Fatal(err)
			}
			stale := tr.DeepCopyObject().(resource.Terraformed)
			staleVersion := stale.GetResourceVersion()
			meta.AddAnnotations(stale, map[string]string{"example.org/reconcile-local": "preserve"})

			if kind == "stale generation" {
				tr.SetGeneration(tr.GetGeneration() + 1)
				if err := c.kube.Update(ctx, tr); err != nil {
					t.Fatal(err)
				}
			}
			if err := tr.SetObservation(map[string]any{trigger: 1, "display_name": "wallet-db", "pending_work_request_id": nil}); err != nil {
				t.Fatal(err)
			}
			if err := c.kube.Status().Update(ctx, tr); err != nil {
				t.Fatal(err)
			}
			op := &databaseOperation{connector: c, resource: tr, binding: binding}
			if err := op.readJournal(ctx); err != nil {
				t.Fatal(err)
			}
			if err := op.write(ctx, "", ""); err != nil {
				t.Fatal(err)
			}
			tracker := c.store.Tracker(stale)
			var warm *sdkterraform.InstanceState
			if kind == "warm" {
				warm = &sdkterraform.InstanceState{ID: externalName, Attributes: map[string]string{trigger: "1", "display_name": "wallet-db"}}
				tracker.SetTfState(warm)
			}
			_, err := c.Connect(ctx, stale)
			if kind == "stale generation" {
				if !errors.Is(err, errDatabaseJournalChanged) {
					t.Fatalf("Connect returned %v, want a stale generation conflict", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			state := tracker.GetTfState()
			if state == nil || state.Attributes[trigger] != "1" || state.Attributes["display_name"] != "wallet-db" ||
				state.Attributes["pending_work_request_id"] != "" {
				t.Fatalf("Connect reused stale status after the checkpoint cleared: %#v", state)
			}
			if warm != nil && state != warm {
				t.Fatal("Connect invalidated current warm state")
			}
			parameters, err := stale.GetParameters()
			if err != nil {
				t.Fatal(err)
			}
			if parameters[trigger] != float64(1) || stale.GetResourceVersion() != staleVersion ||
				stale.GetAnnotations()["example.org/reconcile-local"] != "preserve" {
				t.Fatal("Connect replaced reconcile spec or metadata while updating observation")
			}
		})
	}
}

func configureDatabaseTrackerFixture(c *checkpointConnector) databaseIdentity {
	c.cfg.ExternalName = ujconfig.IdentifierFromProvider
	c.opts = append(c.opts, tjcontroller.WithTerraformPluginSDKAsyncLogger(logging.NewNopLogger()))
	binding := databaseIdentity{
		configUID: "config-uid", configHash: "config-hash",
		principal: "tenant/user/key", endpoint: "https://database.example",
	}
	provider := &databaseTrackerTestProvider{client: &ocidatabase.DistributedDbServiceClient{
		BaseClient: ocicommon.BaseClient{Host: binding.endpoint, Signer: databaseTrackerTestSigner(binding.principal)},
	}}
	c.setup = func(ctx context.Context, _ client.Client, _ xpresource.Managed) (upjetterraform.Setup, error) {
		*ctx.Value(databaseConfigBindingKey{}).(*databaseIdentity) = binding
		return upjetterraform.Setup{Meta: provider}, nil
	}
	return binding
}

type databaseTrackerTestProvider struct {
	client *ocidatabase.DistributedDbServiceClient
}

func (p *databaseTrackerTestProvider) GetClientWithError(string) (any, error) {
	return p.client, nil
}

type databaseTrackerTestSigner string

func (s databaseTrackerTestSigner) Sign(req *http.Request) error {
	req.Header.Set("Authorization", `Signature keyId="`+string(s)+`"`)
	return nil
}
