/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/iotest"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	cluster "github.com/oracle/provider-oci/apis/cluster/distributeddatabase/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestAcceptedMainDatabaseReceiptSurvivesInterruptedBody(t *testing.T) {
	tests := map[string]struct {
		method     string
		endpoint   string
		externalID string
	}{
		"create": {method: http.MethodPost, endpoint: "https://database.example/databases"},
		"update": {method: http.MethodPatch, endpoint: "https://database.example/databases/database-id", externalID: "database-id"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c, tr := mainDatabaseReceiptFixture(t, tc.externalID)
			submission := func() (*databaseOperation, *http.Request) {
				t.Helper()
				data := schema.TestResourceDataRaw(t, c.cfg.TerraformResource.Schema, nil)
				data.SetId(tc.externalID)
				op := &databaseOperation{connector: c, resource: tr, data: data}
				req, err := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), tc.method, tc.endpoint, strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				if err := op.before(req); err != nil {
					t.Fatal(err)
				}
				return op, req
			}
			_, req := submission()
			const workID = "accepted-work"
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusAccepted,
					Header:     http.Header{"Opc-Work-Request-Id": {workID}},
					Body:       io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)),
				}, nil
			})}
			if _, err := dispatcher.Do(req); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("dispatch returned %v, want interrupted body", err)
			}

			restarted, req := submission()
			if len(restarted.journal.Requests) != 1 {
				t.Fatalf("recovery got %d receipts, want one", len(restarted.journal.Requests))
			}
			receipt := restarted.journal.Requests[0]
			if receipt.Status != http.StatusAccepted || receipt.WorkRequest != workID ||
				receipt.AwaitingResourceID != (tc.externalID == "") || receipt.Token != "" {
				t.Fatalf("recovery lost accepted header-only receipt: %+v", receipt)
			}
			replay := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("accepted submission was sent to OCI a second time")
				return nil, nil
			})}
			response, err := replay.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer response.Body.Close()
			if response.StatusCode != http.StatusAccepted || response.Header.Get("opc-work-request-id") != workID {
				t.Fatal("replay did not return the accepted work request")
			}
			if tc.externalID != "" && (receipt.Checkpoint == nil || receipt.Checkpoint.Observation["pending_work_request_id"] != workID) {
				t.Fatal("accepted update did not persist the pending work request")
			}
		})
	}
}

func TestAcceptedDatabaseCheckpointSettlesByReadAfterInterruptedBody(t *testing.T) {
	for _, kind := range []string{"main update", "insert action"} {
		t.Run(kind, func(t *testing.T) {
			var c *checkpointConnector
			var tr resource.Terraformed
			method, endpoint := http.MethodPatch, "https://database.example/databases/database-id"
			initialID, workField := "database-id", "pending_work_request_id"
			if kind == "main update" {
				c, tr = mainDatabaseReceiptFixture(t, initialID)
			} else {
				c, tr, _ = databaseRecoveryFixture(t, false)
				c.cfg.TerraformResource.Schema["insert"] = &schema.Schema{Type: schema.TypeList, Optional: true, Elem: &schema.Schema{Type: schema.TypeString}}
				method, endpoint = http.MethodPost, "https://database.example/databases/database-id/actions/insert"
				initialID, workField = "", "work_request_id"
			}
			ctx := t.Context()
			data := schema.TestResourceDataRaw(t, c.cfg.TerraformResource.Schema, nil)
			data.SetId(initialID)
			op := &databaseOperation{connector: c, resource: tr, data: data}
			req, err := http.NewRequestWithContext(context.WithValue(ctx, databaseOperationContextKey{}, op), method, endpoint, strings.NewReader("{}"))
			if err != nil {
				t.Fatal(err)
			}
			if err := op.before(req); err != nil {
				t.Fatal(err)
			}
			const workID = "accepted-work"
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: http.StatusAccepted,
					Header:     http.Header{"Opc-Work-Request-Id": {workID}},
					Body: io.NopCloser(databaseResponseReader(func([]byte) (int, error) {
						// Read through a separate operation to model a restart
						// immediately after acceptance, before any body bytes.
						restarted := &databaseOperation{connector: c, resource: tr}
						if err := restarted.readJournal(ctx); err != nil {
							t.Fatal(err)
						}
						if len(restarted.journal.Requests) != 1 ||
							restarted.journal.Requests[0].Checkpoint == nil || restarted.revision.checkpoint == "" {
							t.Fatal("receipt and checkpoint were not durable before body I/O")
						}
						return 0, io.ErrUnexpectedEOF
					})),
				}, nil
			})}
			if _, err := dispatcher.Do(req); !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("dispatch returned %v, want interrupted body", err)
			}

			fresh := tr.DeepCopyObject().(resource.Terraformed)
			if err := c.get(ctx, fresh); err != nil {
				t.Fatal(err)
			}
			if err := restoreDatabaseFixture(t, c, fresh); err != nil {
				t.Fatal(err)
			}
			observation, err := fresh.GetObservation()
			if err != nil {
				t.Fatal(err)
			}
			if observation[workField] != workID || !pendingDatabaseObservation(observation) {
				t.Fatalf("restore did not recover pending work: %#v", observation)
			}
			restored := schema.TestResourceDataRaw(t, c.cfg.TerraformResource.Schema, observation)
			restored.SetId(meta.GetExternalName(fresh))
			observe := c.wrap(fresh, func(ctx context.Context, data *schema.ResourceData, _ any) diag.Diagnostics {
				op := ctx.Value(databaseOperationContextKey{}).(*databaseOperation)
				if op.pendingWorkID() != workID {
					t.Fatal("normal read could not resume the accepted work request")
				}
				// The OCI Read callback clears pending fields once the work
				// request succeeds, even when no mutation is required.
				if err := clearDatabasePendingState(data, c.cfg.TerraformResource); err != nil {
					return diag.FromErr(err)
				}
				return nil
			}, true)
			if diagnostics := observe(ctx, restored, nil); diagnostics.HasError() {
				t.Fatal(diagnostics)
			}
			next := &databaseOperation{connector: c, resource: fresh}
			if err := next.readJournal(ctx); err != nil {
				t.Fatal(err)
			}
			if next.revision.journal != "" || next.revision.checkpoint != "" {
				t.Fatal("successful read did not settle the receipt and checkpoint")
			}
			nextRequest, err := http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(`{"next":"change"}`))
			if err != nil {
				t.Fatal(err)
			}
			if err := next.before(nextRequest); err != nil {
				t.Fatalf("settled receipt blocked a later submission: %v", err)
			}
		})
	}
}

func TestIdleDatabaseReadSkipsRecoveryWrites(t *testing.T) {
	for _, settled := range []bool{false, true} {
		t.Run(fmt.Sprintf("settled=%t", settled), func(t *testing.T) {
			c, tr := mainDatabaseReceiptFixture(t, "existing-db")
			ctx := t.Context()
			if settled {
				op := &databaseOperation{connector: c, resource: tr}
				if err := op.readJournal(ctx); err != nil {
					t.Fatal(err)
				}
				if err := op.write(ctx, "", ""); err != nil {
					t.Fatal(err)
				}
			}
			writes := 0
			c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, k client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					writes++
					return k.Create(ctx, obj, opts...)
				},
				Update: func(ctx context.Context, k client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					writes++
					return k.Update(ctx, obj, opts...)
				},
				Patch: func(ctx context.Context, k client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					writes++
					return k.Patch(ctx, obj, patch, opts...)
				},
				SubResourcePatch: func(ctx context.Context, k client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					writes++
					return k.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			reads := 0
			read := c.wrap(tr, func(context.Context, *schema.ResourceData, any) diag.Diagnostics { reads++; return nil }, true)
			data := schema.TestResourceDataRaw(t, c.cfg.TerraformResource.Schema, nil)
			data.SetId("existing-db")
			for range 2 {
				if diag := read(ctx, data, nil); diag.HasError() {
					t.Fatal(diag)
				}
			}
			if reads != 2 || writes != 0 {
				t.Fatalf("idle observations: %d SDK reads and %d Kubernetes writes", reads, writes)
			}
		})
	}
}

func mainDatabaseReceiptFixture(t *testing.T, externalID string) (*checkpointConnector, resource.Terraformed) {
	t.Helper()
	c, fixture, _ := databaseRecoveryFixture(t, false)
	tr := &cluster.DistributedDatabase{}
	tr.SetName(fixture.GetName())
	tr.SetUID(fixture.GetUID())
	tr.SetGeneration(fixture.GetGeneration())
	meta.SetExternalName(tr, externalID)
	c.kube = fakeclient.NewClientBuilder().WithScheme(c.kube.Scheme()).WithStatusSubresource(tr).WithObjects(tr).Build()
	c.cfg.TerraformResource = &schema.Resource{Schema: map[string]*schema.Schema{
		"pending_work_request_id":        {Type: schema.TypeString, Computed: true},
		"pending_work_request_operation": {Type: schema.TypeString, Computed: true},
		"pending_work_request_action":    {Type: schema.TypeString, Computed: true},
	}}
	return c, tr
}

type databaseResponseReader func([]byte) (int, error)

func (f databaseResponseReader) Read(p []byte) (int, error) { return f(p) }

func TestDatabaseRecoveryUsesProviderNamespaceAndKeyedFingerprint(t *testing.T) {
	for _, namespaced := range []bool{false, true} {
		t.Run(fmt.Sprint(namespaced), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, namespaced)
			op := &databaseOperation{connector: c, resource: tr, data: data}
			const body = `{"password":"fixture-value"}`
			req, err := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), http.MethodPost, "https://database.example/databases", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("opc-retry-token", "fixture-token")
			if err := op.before(req); err != nil {
				t.Fatal(err)
			}
			dispatchWithUnknownOutcome(t, req)
			secret, err := c.recoverySecret(tr)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.get(t.Context(), secret); err != nil {
				t.Fatal(err)
			}
			if secret.Namespace != "provider-system" || secret.Type != databaseRecoverySecretType {
				t.Fatal("recovery journal was not stored in the provider namespace")
			}
			rawSHA := fmt.Sprintf("%x", sha256.Sum256([]byte("POST "+req.URL.String()+"\n"+body)))
			journal := string(secret.Data[databaseJournalKey])
			if !strings.Contains(journal, "fixture-token") || strings.Contains(journal, rawSHA) || strings.Contains(journal, body) {
				t.Fatal("recovery journal did not protect the request fingerprint")
			}
			mr := tr.DeepCopyObject().(resource.Terraformed)
			if err := c.get(t.Context(), mr); err != nil {
				t.Fatal(err)
			}
			if len(mr.GetAnnotations()) != 0 {
				t.Fatal("submission state was exposed in managed-resource annotations")
			}
			mr.SetAnnotations(map[string]string{databaseJournalAnnotation: "legacy", databaseCheckpointAnnotation: "legacy"})
			if err := c.kube.Update(t.Context(), mr); err != nil {
				t.Fatal(err)
			}
			restored := &databaseOperation{connector: c, resource: mr}
			if err := restored.readJournal(t.Context()); err != nil || len(restored.journal.Requests) != 1 {
				t.Fatalf("legacy metadata displaced the provider-owned journal: %v", err)
			}
			if err := c.removeRecoverySecret(t.Context(), mr, false); err == nil {
				t.Fatal("finalization discarded an unresolved submission")
			}
			restored.journal.Requests[0].Rejected = true
			if err := restored.save(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := c.removeRecoverySecret(t.Context(), mr, false); err != nil {
				t.Fatalf("could not remove settled journal: %v", err)
			}
			if err := restored.readJournal(t.Context()); err == nil {
				t.Fatal("legacy metadata was accepted without a trusted journal")
			}
		})
	}
}

func TestDatabaseRecoveryRejectsChangedIdentityBeforeRestoring(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	original := databaseIdentity{configUID: "config-uid", configHash: "original-material", principal: "principal-a", endpoint: "https://region-a.example"}
	op := &databaseOperation{connector: c, resource: tr, data: data, binding: original}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	op.journal.Requests = []*databaseRequest{{Fingerprint: "operation", Token: "retry-token"}}
	if err := op.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, changed := range []databaseIdentity{
		{configUID: "replacement-config", configHash: original.configHash, principal: original.principal, endpoint: original.endpoint},
		{configUID: original.configUID, configHash: "replacement-material", principal: original.principal, endpoint: original.endpoint},
		{configUID: original.configUID, configHash: original.configHash, principal: "principal-b", endpoint: original.endpoint},
		{configUID: original.configUID, configHash: original.configHash, principal: original.principal, endpoint: "https://region-b.example"},
	} {
		restored := &databaseOperation{connector: c, resource: tr, data: data, binding: changed}
		if err := restored.readJournal(t.Context()); err == nil {
			t.Fatal("changed identity could recover an unresolved operation")
		}
	}
}

func TestSettledEndpointFailureAllowsIdentityRotation(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      string
		checkpoint  string
		wantRelease bool
	}{
		{"failed", "FAILED", "", true}, {"canceled", "CANCELED", "", true},
		{"checkpoint not yet published", "FAILED", "pending", false}, {"unfinished", "", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, tr, _ := databaseRecoveryFixture(t, true)
			first := &databaseOperation{connector: c, resource: tr, binding: databaseIdentity{principal: "original"}}
			if err := first.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			entry := &databaseRequest{Status: 202, WorkRequest: "work", FailureStatus: tc.status}
			if tc.status != "" {
				entry.Completed = true
				entry.Checkpoint = &databaseCheckpoint{ExternalName: "id"}
			}
			data, err := json.Marshal(databaseJournal{Requests: []*databaseRequest{entry}})
			if err != nil {
				t.Fatal(err)
			}
			if err := first.write(t.Context(), string(data), tc.checkpoint); err != nil {
				t.Fatal(err)
			}
			rotated := &databaseOperation{connector: c, resource: tr, binding: databaseIdentity{principal: "changed"}}
			err = rotated.readJournal(t.Context())
			if tc.wantRelease {
				if err != nil || len(rotated.journal.Requests) != 0 {
					t.Fatalf("settled receipt blocked rotation: %v", err)
				}
			} else if !errors.Is(err, errDatabaseRecoveryIdentity) {
				t.Fatalf("unfinished receipt lost identity fence: %v", err)
			}
			if err := c.removeRecoverySecret(t.Context(), tr, true); err != nil {
				t.Fatal(err)
			}
			secret, err := c.recoverySecret(tr)
			if err != nil {
				t.Fatal(err)
			}
			err = c.get(t.Context(), secret)
			if tc.wantRelease && !apierrors.IsNotFound(err) || !tc.wantRelease && err != nil {
				t.Fatalf("unexpected orphan cleanup: %v", err)
			}
		})
	}
}

func TestDatabaseRequestRejectsSignerChangeBeforeDispatch(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	c.runtimeIdentity = true
	binding := databaseIdentity{configUID: "config-uid", principal: "tenant/user/key", endpoint: "https://region.example"}
	op := &databaseOperation{connector: c, resource: tr, data: data, binding: binding}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, binding.endpoint+"/workRequests/example", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", `Signature keyId="tenant/other-user/key"`)
	req = req.WithContext(context.WithValue(req.Context(), databaseOperationContextKey{}, op))
	called := errors.New("dispatcher reached OCI")
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) { return nil, called })}
	if _, err := dispatcher.Do(req); err == nil || errors.Is(err, called) {
		t.Fatal("changed signer reached OCI")
	}
	req.Header.Set("Authorization", `Signature keyId="tenant/user/key"`)
	if _, err := dispatcher.Do(req); !errors.Is(err, called) {
		t.Fatalf("original signer did not reach OCI: %v", err)
	}
}

func TestDatabaseSigningPrincipalSurvivesTokenRenewal(t *testing.T) {
	auth := func(subject string, expiration int) string {
		payload := fmt.Sprintf(`{"iss":"fixture","sub":%q,"exp":%d}`, subject, expiration)
		return `Signature keyId="ST$header.` + base64.RawURLEncoding.EncodeToString([]byte(payload)) + `.signature"`
	}
	original, err := databaseSigningPrincipal(auth("ocid1.instance.oc1.test.original", 10))
	if err != nil {
		t.Fatal(err)
	}
	renewed, err := databaseSigningPrincipal(auth("ocid1.instance.oc1.test.original", 20))
	if err != nil || original != renewed {
		t.Fatal("renewal changed the recovery identity")
	}
	replacement, err := databaseSigningPrincipal(auth("ocid1.instance.oc1.test.replacement", 20))
	if err != nil || original == replacement {
		t.Fatal("replacement reused the recovery identity")
	}
	if _, err := databaseSigningPrincipal(auth("generic-subject", 20)); err == nil {
		t.Fatal("accepted a token without a stable principal claim")
	}
}

func TestRejectedCreateCanRetryWithCorrectedIdentity(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, true)
	first := &databaseOperation{connector: c, resource: tr, data: data, binding: databaseIdentity{principal: "first"}}
	request := func(op *databaseOperation, token string) *http.Request {
		req, err := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), http.MethodPost, "https://database.example/databases", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("opc-retry-token", token)
		if err := op.before(req); err != nil {
			t.Fatal(err)
		}
		return req
	}
	reject := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusForbidden, Body: io.NopCloser(strings.NewReader(""))}, nil
	})}
	resp, err := reject.Do(request(first, "original"))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	corrected := &databaseOperation{connector: c, resource: tr, data: data, binding: databaseIdentity{principal: "corrected"}}
	req := request(corrected, "new-token")
	dispatchWithUnknownOutcome(t, req)
	if req.Header.Get("opc-retry-token") != "new-token" || len(corrected.journal.Requests) != 1 {
		t.Fatal("retry inherited the rejected submission")
	}
	if err := first.readJournal(t.Context()); !errors.Is(err, errDatabaseRecoveryIdentity) {
		t.Fatalf("unresolved retry lost identity protection: %v", err)
	}
}

func TestOrphanFinalizerHandlesCreateReceipt(t *testing.T) {
	for _, namespaced := range []bool{false, true} {
		for _, rejected := range []bool{false, true} {
			t.Run(fmt.Sprintf("namespaced=%t/rejected=%t", namespaced, rejected), func(t *testing.T) {
				c, tr, data := databaseRecoveryFixture(t, namespaced)
				if err := c.get(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				if legacy, ok := tr.(xpresource.LegacyManaged); ok {
					legacy.SetDeletionPolicy(xpv1.DeletionOrphan)
					tr.SetManagementPolicies(xpv1.ManagementPolicies{xpv1.ManagementActionAll})
				} else {
					tr.SetManagementPolicies(xpv1.ManagementPolicies{xpv1.ManagementActionOrphan})
				}
				tr.SetFinalizers([]string{"test.example/finalizer"})
				if err := c.kube.Update(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				op := &databaseOperation{connector: c, resource: tr, data: data}
				if rejected {
					ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
					req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/databases", nil)
					if err != nil {
						t.Fatal(err)
					}
					if err := op.before(req); err != nil {
						t.Fatal(err)
					}
					dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
						return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
					})}
					resp, err := dispatcher.Do(req)
					if err != nil {
						t.Fatal(err)
					}
					resp.Body.Close()
					if !op.journal.Requests[0].Rejected {
						t.Fatal("expected a definitive rejection")
					}
				} else {
					if err := op.readJournal(t.Context()); err != nil {
						t.Fatal(err)
					}
					op.journal.Requests = []*databaseRequest{{WorkRequest: "accepted", Status: 202, AwaitingResourceID: true}}
					if err := op.save(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				if err := c.kube.Delete(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				if err := c.get(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				f := databaseRecoveryFinalizer{connector: *c, policiesEnabled: true, Finalizer: xpresource.NewAPIFinalizer(c.kube, "test.example/finalizer")}
				if err := f.RemoveFinalizer(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				if err := c.get(t.Context(), tr); !apierrors.IsNotFound(err) {
					t.Fatalf("orphan still exists: %v", err)
				}
				secret, err := c.recoverySecret(tr)
				if err != nil {
					t.Fatal(err)
				}
				err = c.get(t.Context(), secret)
				if rejected {
					if !apierrors.IsNotFound(err) {
						t.Fatalf("rejected create left a recovery Secret: %v", err)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if string(secret.Data[databaseJournalKey]) != op.revision.journal {
					t.Fatal("lost accepted create receipt")
				}
			})
		}
	}
}

func TestDelayedPendingStatusCannotOverwriteCompletedCheckpoint(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	if err := c.get(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	meta.SetExternalName(tr, "existing")
	if err := c.kube.Update(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	data.SetId("existing")
	if err := data.Set("action_pending", true); err != nil {
		t.Fatal(err)
	}
	// Start with exactly the status the completing writer will publish.
	// Its status patch alone may therefore leave resourceVersion unchanged.
	done := schema.TestResourceDataRaw(t, c.cfg.TerraformResource.Schema, nil)
	done.SetId("existing")
	seed := &databaseOperation{connector: c, resource: tr}
	if err := seed.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := seed.persist(t.Context(), done.State()); err != nil {
		t.Fatal(err)
	}
	if err := seed.write(t.Context(), "", ""); err != nil {
		t.Fatal(err)
	}
	old := &databaseOperation{connector: c, resource: tr}
	if err := old.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}

	// Let the newer reconciler finish between the first Secret write and
	// publication of the older pending observation.
	interleaved := false
	c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{Update: func(ctx context.Context, k client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
		if err := k.Update(ctx, obj, opts...); err != nil {
			return err
		}
		if interleaved {
			return nil
		}
		interleaved = true
		if _, ok := obj.(*corev1.Secret); !ok {
			t.Fatal("expected a Secret update")
		}
		newer := &databaseOperation{connector: c, resource: tr}
		if err := newer.readJournal(ctx); err != nil {
			return err
		}
		if err := newer.persist(ctx, done.State()); err != nil {
			return err
		}
		return newer.write(ctx, "", "")
	}})
	if err := old.persist(t.Context(), data.State()); !errors.Is(err, errDatabaseJournalChanged) {
		t.Fatalf("late writer returned %v", err)
	}
	if err := c.get(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if err := restoreDatabaseFixture(t, c, tr); err != nil {
		t.Fatalf("stale status blocked restart: %v", err)
	}
}

type databaseTestSigner func(*http.Request) error

func (s databaseTestSigner) Sign(req *http.Request) error { return s(req) }

func TestTokenlessDatabaseUpdateAfterPreDispatchFailure(t *testing.T) {
	for _, failure := range []string{"signer", "breaker"} {
		t.Run(failure, func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			calls := 0
			sdk := ocicommon.BaseClient{Host: "https://database.example", UserAgent: "test",
				HTTPClient: databaseDispatcher{next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet {
						return &http.Response{StatusCode: 503, Header: http.Header{}, Request: req, Body: io.NopCloser(strings.NewReader(`{"code":"Unavailable","message":"test"}`))}, nil
					}
					calls++
					if databaseJournalText(t, c, tr) == "" {
						t.Fatal("sent update without a durable submission record")
					}
					return &http.Response{StatusCode: 200, Header: http.Header{}, Request: req, Body: http.NoBody}, nil
				})},
			}
			validSigner := databaseTestSigner(func(*http.Request) error { return nil })
			sdk.Signer = validSigner
			if failure == "signer" {
				sdk.Signer = databaseTestSigner(func(*http.Request) error { return errors.New("signer unavailable") })
			} else {
				sdk.Configuration.CircuitBreaker = ocicommon.NewCircuitBreaker(ocicommon.NewCircuitBreakerSettingWithOptions(ocicommon.WithMinimumRequests(1), ocicommon.WithSuccessStatCodeMap(map[int]bool{503: false})))
				req, _ := http.NewRequest(http.MethodGet, sdk.Host, nil)
				if _, err := sdk.Call(t.Context(), req); err == nil {
					t.Fatal("expected breaker warmup to fail")
				}
			}
			update := func() error {
				op := &databaseOperation{connector: c, resource: tr, data: data}
				sdk.Interceptor = op.before
				req, _ := http.NewRequest(http.MethodPut, sdk.Host+"/distributedDatabases/id", strings.NewReader("{}"))
				resp, err := sdk.Call(context.WithValue(t.Context(), databaseOperationContextKey{}, op), req)
				if resp != nil {
					resp.Body.Close()
				}
				return err
			}
			if err := update(); err == nil || calls != 0 {
				t.Fatalf("first update: calls=%d err=%v", calls, err)
			}
			if journal := databaseJournalText(t, c, tr); journal != "" {
				t.Fatalf("recorded an unsent update: %s", journal)
			}
			sdk.Signer = validSigner
			sdk.Configuration.CircuitBreaker = nil
			if err := update(); err != nil || calls != 1 {
				t.Fatalf("retry: calls=%d err=%v", calls, err)
			}
		})
	}
}

func TestCanceledDatabaseSubmissionPreservesPriorJournal(t *testing.T) {
	for _, tc := range []struct {
		name              string
		cancelBeforeClaim bool
		priorUnknown      bool
	}{{name: "already canceled", cancelBeforeClaim: true}, {name: "canceled during first claim"}, {name: "canceled while retrying an unknown submission", priorUnknown: true}} {
		t.Run(tc.name, func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			prepare := func(ctx context.Context) *http.Request {
				op := &databaseOperation{connector: c, resource: tr, data: data}
				req, err := http.NewRequestWithContext(context.WithValue(ctx, databaseOperationContextKey{}, op), http.MethodPut, "https://database.example/distributedDatabases/id", strings.NewReader("{}"))
				if err != nil {
					t.Fatal(err)
				}
				if tc.priorUnknown {
					req.Header.Set("opc-retry-token", "original-token")
				}
				if err := op.before(req); err != nil {
					t.Fatal(err)
				}
				return req
			}
			if tc.priorUnknown {
				dispatchWithUnknownOutcome(t, prepare(t.Context()))
			}
			before := databaseJournalText(t, c, tr)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			req := prepare(ctx)
			writes := 0
			afterWrite := func(err error) error {
				if err == nil {
					writes++
					cancel()
				}
				return err
			}
			c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{
				Create: func(ctx context.Context, k client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
					return afterWrite(k.Create(ctx, obj, opts...))
				},
				Update: func(ctx context.Context, k client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
					return afterWrite(k.Update(ctx, obj, opts...))
				},
			})
			if tc.cancelBeforeClaim {
				cancel()
			}
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("handed a canceled request to the transport")
				return nil, nil
			})}
			if _, err := dispatcher.Do(req); !errors.Is(err, context.Canceled) {
				t.Fatalf("dispatch: %v", err)
			}
			if (writes == 0) != tc.cancelBeforeClaim {
				t.Fatalf("unexpected number of Secret writes: %d", writes)
			}
			if got := databaseJournalText(t, c, tr); got != before {
				t.Fatalf("unsent attempt changed prior journal: %q", got)
			}
			dispatchWithUnknownOutcome(t, prepare(t.Context()))
		})
	}
}

func TestDatabaseMutationChecksLiveResourceBeforeClaim(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleting=%t", deleting), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, true)
			if err := c.get(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			tr.SetFinalizers([]string{"test.example/hold"})
			if err := c.kube.Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			op := &databaseOperation{connector: c, resource: tr.DeepCopyObject().(resource.Terraformed), data: data}
			ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
			req, _ := http.NewRequestWithContext(ctx, http.MethodPut, "https://database.example/distributedDatabases/id", http.NoBody)
			if err := op.before(req); err != nil {
				t.Fatal(err)
			}
			if deleting {
				if err := c.kube.Delete(ctx, tr); err != nil {
					t.Fatal(err)
				}
			} else {
				tr.SetGeneration(tr.GetGeneration() + 1)
				if err := c.kube.Update(ctx, tr); err != nil {
					t.Fatal(err)
				}
			}
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				t.Fatal("obsolete mutation reached transport")
				return nil, nil
			})}
			if _, err := dispatcher.Do(req); err == nil {
				t.Fatal("expected stale or deleting resource to block submission")
			}
			if journal := databaseJournalText(t, c, tr); journal != "" {
				t.Fatal("obsolete mutation claimed recovery journal")
			}
		})
	}
}

// Dispatch a prepared request and lose the response after it reaches the transport.
func dispatchWithUnknownOutcome(t *testing.T, req *http.Request) {
	t.Helper()
	lost := errors.New("connection lost after dispatch")
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) { return nil, lost })}
	if _, err := dispatcher.Do(req); !errors.Is(err, lost) {
		t.Fatalf("expected a dispatched request, got %v", err)
	}
}
