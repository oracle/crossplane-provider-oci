/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource"
	upjetterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	cluster "github.com/oracle/provider-oci/apis/cluster/distributeddatabase/v1alpha1"
	namespaced "github.com/oracle/provider-oci/apis/namespaced/distributeddatabase/v1alpha1"
)

func TestIncompleteDatabaseCreateRecoversFastCompletion(t *testing.T) {
	for _, tr := range []resource.Terraformed{&cluster.DistributedDatabase{}, &namespaced.DistributedDatabase{}} {
		t.Run(fmt.Sprintf("%T", tr), func(t *testing.T) {
			f := newPendingCreateFixture(t, tr)
			f.accept(t, tr)
			if !meta.ExternalCreateIncomplete(tr) {
				t.Fatal("the fixture unexpectedly published Crossplane's succeeded annotation")
			}
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) != "database-ocid" ||
				!meta.GetExternalCreateSucceeded(tr).Equal(meta.GetExternalCreatePending(tr)) {
				t.Fatal("trusted fast completion did not repair the exact pending create")
			}
			if err := f.c.get(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) != "database-ocid" || f.mutations != 1 {
				t.Fatal("recovery was not persisted or it resubmitted the create")
			}
		})
	}
}

func TestIncompleteDatabaseCreateRecoversRejection(t *testing.T) {
	for _, tr := range []resource.Terraformed{&cluster.DistributedDatabase{}, &namespaced.DistributedDatabase{}} {
		t.Run(fmt.Sprintf("%T", tr), func(t *testing.T) {
			f := newPendingCreateFixture(t, tr)
			if err := f.submit(t, tr, http.StatusBadRequest); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
				t.Fatalf("expected a rejected create, got %v", err)
			}
			// The user corrects the invalid input before the controller restarts.
			if err := tr.SetParameters(map[string]any{"display_name": "corrected"}); err != nil {
				t.Fatal(err)
			}
			tr.SetGeneration(tr.GetGeneration() + 1)
			if err := f.c.kube.Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if err := f.c.get(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if meta.ExternalCreateIncomplete(tr) || !meta.GetExternalCreateFailed(tr).Equal(meta.GetExternalCreatePending(tr)) ||
				!meta.GetExternalCreateSucceeded(tr).IsZero() || meta.GetExternalName(tr) != "" || f.mutations != 1 {
				t.Fatal("restart did not acknowledge only the rejected create")
			}
			f.accept(t, tr)
			if f.mutations != 2 {
				t.Fatalf("corrected create made %d total submissions, want 2", f.mutations)
			}
		})
	}
}

func TestIncompleteDatabaseCreateRecoversRejectionAfterProviderConfigChange(t *testing.T) {
	for _, tr := range []resource.Terraformed{&cluster.DistributedDatabase{}, &namespaced.DistributedDatabase{}} {
		t.Run(fmt.Sprintf("%T", tr), func(t *testing.T) {
			f := newPendingCreateFixture(t, tr)
			if err := f.submit(t, tr, http.StatusForbidden); err == nil || !strings.Contains(err.Error(), "HTTP 403") {
				t.Fatalf("expected a rejected create, got %v", err)
			}
			f.configUID = "corrected-providerconfig"
			f.binding.configUID = f.configUID
			tr.SetGeneration(tr.GetGeneration() + 1)
			if err := f.c.kube.Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if meta.ExternalCreateIncomplete(tr) || !meta.GetExternalCreateFailed(tr).Equal(meta.GetExternalCreatePending(tr)) ||
				!meta.GetExternalCreateSucceeded(tr).IsZero() || f.mutations != 1 {
				t.Fatal("restart did not acknowledge the rejected create after replacing its ProviderConfig")
			}
			f.accept(t, tr)
			if f.mutations != 2 {
				t.Fatalf("corrected credentials made %d total submissions, want 2", f.mutations)
			}
		})
	}
}

func TestIncompleteDatabaseCreateRecoversAcceptanceAfterRestoringSpec(t *testing.T) {
	for _, tr := range []resource.Terraformed{&cluster.DistributedDatabase{}, &namespaced.DistributedDatabase{}} {
		t.Run(fmt.Sprintf("%T", tr), func(t *testing.T) {
			f := newPendingCreateFixture(t, tr)
			update := func(name string) {
				t.Helper()
				if err := tr.SetParameters(map[string]any{"display_name": name}); err != nil {
					t.Fatal(err)
				}
				tr.SetGeneration(tr.GetGeneration() + 1)
				if err := f.c.kube.Update(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
			}
			update("original")
			f.accept(t, tr)
			update("changed")
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil || !meta.ExternalCreateIncomplete(tr) {
				t.Fatalf("recovery used the changed inputs: %v", err)
			}
			update("original")
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) != "database-ocid" || f.mutations != 1 {
				t.Fatal("restoring the original spec did not recover the same accepted create")
			}
		})
	}
}

func TestIncompleteDatabaseCreateRecoversNewAcceptanceWithSameInputs(t *testing.T) {
	tr := &cluster.DistributedDatabase{}
	f := newPendingCreateFixture(t, tr)
	if err := f.submit(t, tr, http.StatusBadRequest); err == nil || !strings.Contains(err.Error(), "HTTP 400") {
		t.Fatalf("expected a rejected create, got %v", err)
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil || meta.ExternalCreateIncomplete(tr) {
		t.Fatalf("expected rejection to be acknowledged: %v", err)
	}
	// The Kubernetes generation can change without changing the Terraform
	// inputs, for example when editing a connection details reference.
	tr.SetGeneration(tr.GetGeneration() + 1)
	if err := f.c.kube.Update(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	f.accept(t, tr)
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) != "database-ocid" || f.mutations != 2 {
		t.Fatal("the accepted retry was tied to the rejected attempt's generation")
	}
}

func TestIncompleteDatabaseCreateRejectionRequiresDefinitiveMatchingReceipt(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
	}{
		{"timeout", http.StatusRequestTimeout},
		{"server error with replaced ProviderConfig", http.StatusServiceUnavailable},
		{"unrelated attempt", http.StatusBadRequest},
		{"additional unresolved request", http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &cluster.DistributedDatabase{}
			f := newPendingCreateFixture(t, tr)
			if err := f.submit(t, tr, tc.status); err == nil || f.mutations != 1 {
				t.Fatalf("expected a single failed submission, got %v", err)
			}
			switch tc.name {
			case "server error with replaced ProviderConfig":
				f.configUID = "replacement-config"
			case "unrelated attempt":
				meta.AddAnnotations(tr, map[string]string{databaseCreateAttemptAnnotation: "newer"})
				if err := f.c.kube.Update(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
			case "additional unresolved request":
				op := &databaseOperation{connector: f.c, resource: tr, binding: f.binding}
				if err := op.readJournal(t.Context()); err != nil {
					t.Fatal(err)
				}
				op.journal.Requests = append(op.journal.Requests, &databaseRequest{Fingerprint: "other-request"})
				if err := op.save(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil || !meta.ExternalCreateIncomplete(tr) {
				t.Fatalf("restart cleared an unresolved create or failed: %v", err)
			}
		})
	}
}

func TestIncompleteDatabaseCreateRejectionFencesSDKRetryAcrossRestart(t *testing.T) {
	tr := &cluster.DistributedDatabase{}
	f := newPendingCreateFixture(t, tr)
	if err := f.submit(t, tr, http.StatusBadRequest); err == nil || f.mutations != 1 {
		t.Fatalf("expected a rejected create, got %v", err)
	}
	retry := &databaseOperation{connector: f.c, resource: tr, binding: f.binding,
		data: schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)}
	if err := retry.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	retry.createAttempt = retry.journal.Requests[0].CreateAttempt
	ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, retry)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/distributedDatabases", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := retry.before(req); err != nil {
		t.Fatal(err)
	}

	// Stop after the journal has been fenced, before Crossplane's managed
	// resource annotation can be persisted. The old SDK callback is still alive.
	kube := f.c.kube
	interrupted := errors.New("interrupted annotation patch")
	f.c.kube = interceptor.NewClient(kube.(client.WithWatch), interceptor.Funcs{
		Patch: func(context.Context, client.WithWatch, client.Object, client.Patch, ...client.PatchOption) error {
			return interrupted
		},
	})
	if err := f.c.recoverPendingCreate(t.Context(), tr); !errors.Is(err, interrupted) || !meta.ExternalCreateIncomplete(tr) {
		t.Fatalf("expected an interrupted acknowledgment, got %v", err)
	}
	f.c.kube = kube
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a retry of the closed create reached OCI")
		return nil, nil
	})}
	if _, err := dispatcher.Do(req); !errors.Is(err, errDatabaseJournalChanged) {
		t.Fatalf("prepared retry did not conflict with the closed attempt: %v", err)
	}
	if err := retry.readJournal(ctx); err != nil {
		t.Fatal(err)
	}
	if err := retry.before(req); err == nil {
		t.Fatal("reloading the journal let the SDK retry the closed attempt")
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil || meta.ExternalCreateIncomplete(tr) {
		t.Fatalf("restart did not finish closing the rejected attempt: %v", err)
	}
	f.accept(t, tr)
}

func TestIncompleteDatabaseCreateRecoversCompletedGDSAction(t *testing.T) {
	tr := &cluster.DistributedDatabasesAddGdsControlNode{}
	f := newPendingCreateFixture(t, tr)
	f.accept(t, tr)
	if !meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) == "" {
		t.Fatal("fixture did not reach the completed GDS action with an incomplete create")
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) != "DistributedDatabaseGdsControlNodeAction-fixture" || f.mutations != 1 {
		t.Fatal("recovery did not recognize the completed synthetic identity")
	}
}

func TestIncompleteDatabaseCreateRecoversDeletionGeneration(t *testing.T) {
	tr := &cluster.DistributedDatabase{}
	f := newPendingCreateFixture(t, tr)
	f.accept(t, tr)
	// The fake client sets the deletion timestamp but does not increment
	// generation like the API server's deletion of a finalized object.
	tr.SetGeneration(tr.GetGeneration() + 1)
	if err := f.c.kube.Update(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if err := f.c.kube.Delete(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if err := f.c.get(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if tr.GetDeletionTimestamp() == nil || meta.ExternalCreateIncomplete(tr) || meta.GetExternalName(tr) != "database-ocid" {
		t.Fatal("the deletion-only generation change hid the accepted create")
	}
}

func TestIncompleteDatabaseCreateAbsenceSettlesOnlyCompletedReceipt(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pending     bool
		status      int
		payload     string
		errContains string
	}{
		{name: "confirmed deletion", status: http.StatusOK, payload: `{"id":"database-ocid","lifecycleState":"DELETED"}`},
		{name: "definitive not found", status: http.StatusNotFound, payload: `{"code":"NotFound","message":"absent"}`},
		{name: "ambiguous denial", status: http.StatusNotFound, payload: `{"code":"NotAuthorizedOrNotFound","message":"denied or absent"}`, errContains: "NotAuthorizedOrNotFound"},
		{name: "wrong ID", status: http.StatusOK, payload: `{"id":"another-database","lifecycleState":"DELETED"}`, errContains: "original OCI database"},
		{name: "pending", pending: true, errContains: "still pending"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &cluster.DistributedDatabase{}
			f := newPendingCreateFixture(t, tr)
			f.accept(t, tr)
			f.absenceStatus, f.absencePayload = tc.status, tc.payload
			f.c.runtimeIdentity = true
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			op := &databaseOperation{connector: f.c, resource: tr, binding: f.binding}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.pending {
				const checkpoint = `{"externalName":"database-ocid","observation":{"pending_work_request_id":"create-work"}}`
				if err := op.write(t.Context(), op.revision.journal, checkpoint); err != nil {
					t.Fatal(err)
				}
			}
			data := schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)
			data.SetId("database-ocid")
			if tc.pending {
				if err := data.Set("pending_work_request_id", "create-work"); err != nil {
					t.Fatal(err)
				}
			}
			read := f.c.wrapAtRevision(tr, func(_ context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
				data.SetId("")
				return nil
			}, nil, true, f.binding)
			diagnostics := read(t.Context(), data, f.provider)
			if diagnostics.HasError() != (tc.errContains != "") || tc.errContains != "" && !strings.Contains(fmt.Sprint(diagnostics), tc.errContains) {
				t.Fatalf("unexpected verified absence diagnostics: %v", diagnostics)
			}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if (op.revision.journal != "") != (tc.errContains != "") {
				t.Fatal("absence cleared the wrong journal state")
			}
			if (f.absenceReads == 0) != tc.pending {
				t.Fatalf("unexpected OCI absence reads: %d", f.absenceReads)
			}
		})
	}
}

func TestIncompleteDatabaseCreatePendingReadSettlesSuccessfulMissingTarget(t *testing.T) {
	for _, tc := range []struct {
		name         string
		object       resource.Terraformed
		workStatus   string
		first404     string
		second404    string
		settled      bool
		databaseGETs int
	}{
		{"database", &cluster.DistributedDatabase{}, "SUCCEEDED", "NotFound", "NotFound", true, 2},
		{"autonomous", &namespaced.DistributedAutonomousDatabase{}, "SUCCEEDED", "NotFound", "NotFound", true, 2},
		{"ambiguous first read", &cluster.DistributedDatabase{}, "SUCCEEDED", "NotAuthorizedOrNotFound", "NotFound", false, 1},
		{"ambiguous confirmation", &cluster.DistributedDatabase{}, "SUCCEEDED", "NotFound", "NotAuthorizedOrNotFound", false, 2},
		{"still pending", &cluster.DistributedDatabase{}, "IN_PROGRESS", "NotFound", "NotFound", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := tc.object
			f := newPendingCreateFixture(t, tr)
			f.accept(t, tr)
			f.c.runtimeIdentity = true
			f.workStatus, f.firstMissingCode, f.absenceStatus = tc.workStatus, tc.first404, http.StatusNotFound
			f.absencePayload = fmt.Sprintf(`{"code":%q,"message":"fixture"}`, tc.second404)
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			op := &databaseOperation{connector: f.c, resource: tr, binding: f.binding}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := op.save(t.Context()); err != nil {
				t.Fatal(err)
			}
			data := schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)
			data.SetId("database-ocid")
			for field, value := range map[string]string{
				"pending_work_request_id": "create-work", "pending_work_request_operation": "create",
				"pending_work_request_action": "CREATED",
			} {
				if err := data.Set(field, value); err != nil {
					t.Fatal(err)
				}
			}
			// The pinned Read returns its Get error before clearing the
			// discovered ID or pending fields. Exercise that same SDK error path.
			read := f.c.wrapAtRevision(tr, func(ctx context.Context, data *schema.ResourceData, provider any) diag.Diagnostics {
				workClient, err := databaseWorkRequestClient(provider)
				if err != nil {
					return diag.FromErr(err)
				}
				work, err := workClient.GetWorkRequest(ctx, ocidatabase.GetWorkRequestRequest{WorkRequestId: new("create-work")})
				if err != nil {
					return diag.FromErr(err)
				}
				current := tr.DeepCopyObject().(resource.Terraformed)
				if err := f.c.get(ctx, current); err != nil {
					return diag.FromErr(err)
				}
				observation, err := current.GetObservation()
				if err != nil || !pendingDatabaseObservation(observation) {
					return diag.FromErr(fmt.Errorf("SDK poll did not publish live pending state: %v, %v", observation, err))
				}
				if work.Status != ocidatabase.OperationStatusSucceeded {
					return diag.FromErr(errors.New("waiting on the create work request"))
				}
				if tr.GetTerraformResourceType() == mainDistributedAutonomousDB {
					sdk := f.provider["oci_distributed_database.DistributedAutonomousDbServiceClient"].(*ocidatabase.DistributedAutonomousDbServiceClient)
					_, err = sdk.GetDistributedAutonomousDatabase(ctx, ocidatabase.GetDistributedAutonomousDatabaseRequest{DistributedAutonomousDatabaseId: new(data.Id())})
				} else {
					sdk := f.provider["oci_distributed_database.DistributedDbServiceClient"].(*ocidatabase.DistributedDbServiceClient)
					_, err = sdk.GetDistributedDatabase(ctx, ocidatabase.GetDistributedDatabaseRequest{DistributedDatabaseId: new(data.Id())})
				}
				return diag.FromErr(err)
			}, nil, true, f.binding)
			diagnostics := read(t.Context(), data, f.provider)
			if tc.settled != !diagnostics.HasError() || tc.settled != (data.Id() == "" && data.Get("pending_work_request_id") == "") {
				t.Fatalf("unexpected outcome for pinned Read error: diagnostics=%v, ID=%q, pending=%q", diagnostics, data.Id(), data.Get("pending_work_request_id"))
			}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if tc.settled != (op.revision.journal == "") || f.absenceReads != tc.databaseGETs {
				t.Fatalf("receipt settled=%t, GETs=%d, want settled=%t and GETs=%d", op.revision.journal == "", f.absenceReads, tc.settled, tc.databaseGETs)
			}
			current := tr.DeepCopyObject().(resource.Terraformed)
			if err := f.c.get(t.Context(), current); err != nil {
				t.Fatal(err)
			}
			observation, err := current.GetObservation()
			if err != nil || tc.settled == pendingDatabaseObservation(observation) {
				t.Fatalf("live pending state survived settlement or was lost prematurely: %v, %v", observation, err)
			}
			if err := op.restore(current); err != nil {
				t.Fatalf("fresh restore could not use the post-settlement state: %v", err)
			}
		})
	}
}

func TestIncompleteDatabaseCreateAbsenceRetriesInterruptedStatusPublication(t *testing.T) {
	for _, phase := range []string{"status", "release"} {
		t.Run(phase, func(t *testing.T) {
			testIncompleteDatabaseCreateAbsenceRetry(t, phase)
		})
	}
}

func testIncompleteDatabaseCreateAbsenceRetry(t *testing.T, phase string) {
	t.Helper()
	tr := &cluster.DistributedDatabase{}
	f := newPendingCreateFixture(t, tr)
	f.accept(t, tr)
	f.c.runtimeIdentity = true
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	f.absenceStatus, f.absencePayload = http.StatusOK, `{"id":"database-ocid","lifecycleState":"DELETED"}`
	data := schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)
	data.SetId("database-ocid")
	if err := data.Set("pending_work_request_id", "create-work"); err != nil {
		t.Fatal(err)
	}
	op := &databaseOperation{connector: f.c, resource: tr, binding: f.binding, data: data}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://database.example/workRequests/create-work", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := op.before(req); err != nil {
		t.Fatal(err)
	}

	injected := fmt.Errorf("interrupted %s write", phase)
	interrupt := true
	f.c.kube = interceptor.NewClient(f.c.kube.(client.WithWatch), interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, c client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if subresource == "status" && phase == "status" && interrupt {
				interrupt = false
				return injected
			}
			return c.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if secret, ok := obj.(*corev1.Secret); ok && phase == "release" && interrupt && len(secret.Data[databaseJournalKey]) == 0 {
				interrupt = false
				return injected
			}
			return c.Update(ctx, obj, opts...)
		},
	})
	read := func(tr resource.Terraformed) schema.UpdateContextFunc {
		return f.c.wrapAtRevision(tr, func(_ context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
			if err := clearDatabasePendingState(data, f.c.cfg.TerraformResource); err != nil {
				return diag.FromErr(err)
			}
			data.SetId("")
			return nil
		}, nil, true, f.binding)
	}
	if diagnostics := read(tr)(t.Context(), data, f.provider); !diagnostics.HasError() || !strings.Contains(fmt.Sprint(diagnostics), injected.Error()) {
		t.Fatalf("expected interrupted publishing diagnostics, got %v", diagnostics)
	}
	fresh := &cluster.DistributedDatabase{}
	fresh.SetName(tr.GetName())
	fresh.SetUID(tr.GetUID())
	if err := f.c.get(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}
	live, err := fresh.GetObservation()
	if err != nil || pendingDatabaseObservation(live) != (phase == "status") {
		t.Fatalf("unexpected live status after interruption: %v, %v", live, err)
	}
	restarted := &databaseOperation{connector: f.c, resource: fresh, binding: f.binding}
	if err := restarted.readJournal(t.Context()); err != nil || restarted.revision.journal == "" {
		t.Fatalf("interrupted status publication lost the trusted journal: %v", err)
	}
	if err := restarted.restore(fresh); err != nil {
		t.Fatal(err)
	}
	restored, err := fresh.GetObservation()
	if err != nil || pendingDatabaseObservation(restored) {
		t.Fatalf("fresh restore did not clear stale live pending fields: %v, %v", restored, err)
	}
	retry := schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)
	retry.SetId("database-ocid")
	if diagnostics := read(fresh)(t.Context(), retry, f.provider); diagnostics.HasError() {
		t.Fatalf("could not resume confirmed absence settlement: %v", diagnostics)
	}
	if err := f.c.get(t.Context(), fresh); err != nil {
		t.Fatal(err)
	}
	if err := restarted.readJournal(t.Context()); err != nil || restarted.revision.journal != "" || restarted.revision.checkpoint != "" {
		t.Fatalf("receipt did not release after successful publication: %v", err)
	}
	if err := restarted.restore(fresh); err != nil {
		t.Fatalf("fresh restore saw pending state without a checkpoint after retry: %v", err)
	}
}

func TestIncompleteDatabaseCreateRetryBindsCurrentAttemptWithOriginalToken(t *testing.T) {
	tr := &cluster.DistributedDatabase{}
	f := newPendingCreateFixture(t, tr)
	begin := func(id string, seconds int64) *databaseOperation {
		t.Helper()
		meta.SetExternalCreatePending(tr, time.Unix(seconds, 0))
		meta.AddAnnotations(tr, map[string]string{databaseCreateAttemptAnnotation: id})
		if err := f.c.kube.Update(t.Context(), tr); err != nil {
			t.Fatal(err)
		}
		attempt := &databaseCreateAttempt{ID: id, Pending: tr.GetAnnotations()[meta.AnnotationKeyExternalCreatePending], UID: tr.GetUID(), Generation: tr.GetGeneration()}
		return &databaseOperation{connector: f.c, resource: tr, binding: f.binding, createAttempt: attempt,
			data: schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)}
	}
	prepare := func(op *databaseOperation, body, token string) *http.Request {
		t.Helper()
		ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/distributedDatabases", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("opc-retry-token", token)
		return req
	}
	first := begin("old", 200)
	req := prepare(first, "same body", "original-token")
	if err := first.before(req); err != nil {
		t.Fatal(err)
	}
	lost := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) { return nil, io.ErrUnexpectedEOF })}
	if _, err := lost.Do(req); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("lost request outcome was not recorded: %v", err)
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil || !meta.ExternalCreateIncomplete(tr) {
		t.Fatalf("an uncertain dispatch released Crossplane's guard: %v", err)
	}

	second := begin("current", 300)
	req = prepare(second, "same body", "new-sdk-token")
	if err := second.before(req); err != nil {
		t.Fatal(err)
	}
	accepted := databaseDispatcher{next: databaseDispatchFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("opc-retry-token") != "original-token" {
			return nil, errors.New("retry changed the original token")
		}
		return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{"Opc-Work-Request-Id": {"retry-work"}},
			Body: io.NopCloser(strings.NewReader(`{"id":"database-ocid"}`))}, nil
	})}
	resp, err := accepted.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	entry := second.journal.Requests[0]
	if !entry.Uncertain || entry.CreateAttempt.ID != "current" {
		t.Fatal("receipt lost the cause and attempt associated with the retry")
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil || meta.ExternalCreateIncomplete(tr) {
		t.Fatalf("the accepted retry did not recover its current pending create: %v", err)
	}
	resubmit := &databaseOperation{connector: f.c, resource: tr, binding: f.binding, createAttempt: second.createAttempt,
		data: schema.TestResourceDataRaw(t, f.c.cfg.TerraformResource.Schema, nil)}
	req = prepare(resubmit, "different body", "other-token")
	if err := resubmit.before(req); err == nil || !strings.Contains(err.Error(), "different create") {
		t.Fatalf("accepted create did not fence a new request: %v", err)
	}
}

func TestIncompleteDatabaseCreateRejectsDifferentAttemptOrIdentity(t *testing.T) {
	for _, kind := range []string{"new marker in same second", "new pending time", "older generation", "replaced UID", "provider", "old update", "forged metadata"} {
		t.Run(kind, func(t *testing.T) {
			tr := &cluster.DistributedDatabase{}
			f := newPendingCreateFixture(t, tr)
			if kind == "forged metadata" {
				meta.SetExternalCreatePending(tr, time.Unix(200, 0))
				meta.AddAnnotations(tr, map[string]string{
					databaseCreateAttemptAnnotation: "forged",
					databaseJournalAnnotation:       `{"requests":[{"status":202,"workRequest":"forged"}]}`,
					databaseCheckpointAnnotation:    `{"externalName":"forged"}`,
				})
			} else {
				f.accept(t, tr)
				switch kind {
				case "new marker in same second":
					meta.AddAnnotations(tr, map[string]string{databaseCreateAttemptAnnotation: "different"})
				case "new pending time":
					meta.SetExternalCreatePending(tr, time.Unix(400, 0))
				case "older generation":
					tr.SetGeneration(tr.GetGeneration() - 1)
				case "replaced UID":
					tr.SetUID("replacement-database")
				case "provider":
					f.configUID = "replacement-config"
				case "old update":
					op := &databaseOperation{connector: f.c, resource: tr, binding: f.binding}
					if err := op.readJournal(t.Context()); err != nil {
						t.Fatal(err)
					}
					op.journal.Requests[0].CreateAttempt = nil
					if err := op.save(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
			}
			if err := f.c.kube.Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if err := f.c.recoverPendingCreate(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if !meta.ExternalCreateIncomplete(tr) {
				t.Fatal("recovery released Crossplane's incomplete-create guard on unrelated evidence")
			}
		})
	}
}

func TestIncompleteDatabaseCreateConflictRetriesAgainstLiveAttempt(t *testing.T) {
	tr := &cluster.DistributedDatabase{}
	f := newPendingCreateFixture(t, tr)
	f.accept(t, tr)
	current := tr.DeepCopy()
	meta.AddAnnotations(current, map[string]string{"fixture.example/independent-change": "present"})
	if err := f.c.kube.Update(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	if err := f.c.recoverPendingCreate(t.Context(), tr); !apierrors.IsConflict(err) || !meta.ExternalCreateIncomplete(tr) {
		t.Fatalf("stale managed resource was accepted: %v", err)
	}
	if err := f.c.recoverPendingCreate(t.Context(), current); err != nil {
		t.Fatal(err)
	}
	if meta.ExternalCreateIncomplete(current) || current.GetAnnotations()["fixture.example/independent-change"] != "present" {
		t.Fatal("retry lost an independent change or kept the same attempt fenced")
	}
}

type pendingCreateFixture struct {
	c                *checkpointConnector
	binding          databaseIdentity
	configUID        string
	provider         addGDSRecoveryClients
	mutations        int
	absenceReads     int
	absenceStatus    int
	absencePayload   string
	workStatus       string
	firstMissingCode string
}

func newPendingCreateFixture(t *testing.T, tr resource.Terraformed) *pendingCreateFixture {
	t.Helper()
	c, _, _ := databaseRecoveryFixture(t, false)
	c.kube = fake.NewClientBuilder().WithScheme(c.kube.Scheme()).WithStatusSubresource(tr).Build()
	tr.SetName("incomplete-database")
	tr.SetUID("original-database")
	tr.SetGeneration(1)
	tr.SetFinalizers([]string{"test.example/database-recovery"})
	if _, ok := tr.(xpresource.ModernManaged); ok {
		tr.SetNamespace("tenant")
	}
	if err := c.kube.Create(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	c.cfg.TerraformResource = &schema.Resource{Schema: map[string]*schema.Schema{
		"pending_work_request_id":        {Type: schema.TypeString, Computed: true},
		"pending_work_request_operation": {Type: schema.TypeString, Computed: true},
		"pending_work_request_action":    {Type: schema.TypeString, Computed: true},
	}}
	f := &pendingCreateFixture{c: c, configUID: "config"}
	signer := &addGDSRecoveryMock{signingKey: "tenant/user/key"}
	base := ocicommon.BaseClient{Host: "https://database.example", Signer: signer, UserAgent: "create-recovery-test",
		Interceptor: func(req *http.Request) error {
			if operation, ok := req.Context().Value(databaseOperationContextKey{}).(*databaseOperation); ok {
				return operation.before(req)
			}
			return nil
		}, HTTPClient: databaseDispatcher{
			next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
				status, payload := f.absenceStatus, f.absencePayload
				if req.Method != http.MethodGet {
					return nil, fmt.Errorf("unexpected recovery method: %s", req.Method)
				}
				switch req.URL.Path {
				case "/workRequests/create-work":
					status, payload = http.StatusOK, fmt.Sprintf(`{"status":%q}`, f.workStatus)
				case "/distributedDatabases/database-ocid", "/distributedAutonomousDatabases/database-ocid":
					f.absenceReads++
					if f.absenceReads == 1 && f.firstMissingCode != "" {
						status, payload = http.StatusNotFound, fmt.Sprintf(`{"code":%q,"message":"fixture"}`, f.firstMissingCode)
					}
				default:
					return nil, fmt.Errorf("unexpected absence read: %s", req.URL.Path)
				}
				return &http.Response{StatusCode: status, Request: req, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(payload))}, nil
			}),
		}}
	f.provider = addGDSRecoveryClients{
		"oci_distributed_database.DistributedDbServiceClient":            &ocidatabase.DistributedDbServiceClient{BaseClient: base},
		"oci_distributed_database.DistributedAutonomousDbServiceClient":  &ocidatabase.DistributedAutonomousDbServiceClient{BaseClient: base},
		"oci_distributed_database.DistributedDbWorkRequestServiceClient": &ocidatabase.DistributedDbWorkRequestServiceClient{BaseClient: base},
	}
	c.setup = func(ctx context.Context, _ client.Client, _ xpresource.Managed) (upjetterraform.Setup, error) {
		binding := ctx.Value(databaseConfigBindingKey{}).(*databaseIdentity)
		binding.configUID, binding.configHash = f.configUID, "configuration"
		return upjetterraform.Setup{Meta: f.provider}, nil
	}
	f.binding.configUID, f.binding.configHash = f.configUID, "configuration"
	if err := f.binding.resolve(t.Context(), f.provider, tr.GetTerraformResourceType()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *pendingCreateFixture) accept(t *testing.T, tr resource.Terraformed) {
	t.Helper()
	if err := f.submit(t, tr, http.StatusAccepted); err != nil {
		t.Fatal(err)
	}
	op := &databaseOperation{connector: f.c, resource: tr, binding: f.binding}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(op.journal.Requests) != 1 || op.journal.Requests[0].CreateAttempt == nil ||
		!op.journal.Requests[0].CreateAttempt.matches(tr) || op.revision.checkpoint == "" {
		t.Fatal("fast SDK Create discarded its only trusted receipt")
	}
}

func (f *pendingCreateFixture) submit(t *testing.T, tr resource.Terraformed, status int) error {
	t.Helper()
	// Connect takes its resource snapshot before Crossplane publishes pending.
	snapshot := tr.DeepCopyObject().(resource.Terraformed)
	meta.SetExternalCreatePending(tr, time.Unix(200+int64(f.mutations), 0))
	if err := f.c.kube.Update(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	sdk := f.c.cfg.TerraformResource
	var attempt atomic.Pointer[databaseCreateAttempt]
	external := &databaseCreateExternal{kube: f.c.kube, attempt: &attempt}
	external.ExternalClient = managed.ExternalClientFns{CreateFn: func(ctx context.Context, _ xpresource.Managed) (managed.ExternalCreation, error) {
		call := f.c.wrapAtRevision(snapshot, func(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/distributedDatabases", nil)
			if err != nil {
				return diag.FromErr(err)
			}
			op := ctx.Value(databaseOperationContextKey{}).(*databaseOperation)
			if err := op.before(req); err != nil {
				return diag.FromErr(err)
			}
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				f.mutations++
				if status != http.StatusAccepted {
					return &http.Response{StatusCode: status, Body: http.NoBody}, nil
				}
				return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{"Opc-Work-Request-Id": {"create-work"}},
					Body: io.NopCloser(strings.NewReader(`{"id":"database-ocid"}`))}, nil
			})}
			resp, err := dispatcher.Do(req)
			if err != nil {
				return diag.FromErr(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusAccepted {
				return diag.Errorf("create returned HTTP %d", resp.StatusCode)
			}
			if _, gds := databaseGDSControlNodeAction(tr.GetTerraformResourceType()); gds {
				data.SetId("DistributedDatabaseGdsControlNodeAction-fixture")
			}
			return diag.FromErr(clearDatabasePendingState(data, sdk))
		}, nil, false, f.binding)
		diagnostics := call(context.WithValue(ctx, databaseCreateAttemptContextKey{}, attempt.Load()), schema.TestResourceDataRaw(t, sdk.Schema, nil), nil)
		if diagnostics.HasError() {
			return managed.ExternalCreation{}, fmt.Errorf("fixture SDK Create failed: %v", diagnostics)
		}
		return managed.ExternalCreation{}, nil
	}}
	_, err := external.Create(t.Context(), tr)
	if getErr := f.c.get(t.Context(), tr); getErr != nil {
		t.Fatal(getErr)
	}
	return err
}
