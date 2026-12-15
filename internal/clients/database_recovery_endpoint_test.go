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
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
	ociprovider "github.com/oracle/terraform-provider-oci/oci"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cluster "github.com/oracle/provider-oci/apis/cluster/distributeddatabase/v1alpha1"
	namespaced "github.com/oracle/provider-oci/apis/namespaced/distributeddatabase/v1alpha1"
)

func TestPrivateEndpointReinstateReplaysReceiptBeforeCombinedUpdates(t *testing.T) {
	for _, ticket := range []string{"", "reinstate-work"} {
		for _, tr := range []resource.Terraformed{
			&cluster.DistributedDatabasePrivateEndpoint{},
			&namespaced.DistributedDatabasePrivateEndpoint{},
		} {
			t.Run(fmt.Sprintf("%T/%s", tr, ticket), func(t *testing.T) {
				c, sdk := privateEndpointRecoveryFixture(t, tr)
				mutations, ordinaryUpdates := 0, 0
				dispatch := databaseDispatcher{next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
					if strings.HasSuffix(req.URL.Path, "/reinstateProxyInstance") {
						mutations++
						return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{"Opc-Work-Request-Id": {ticket}}, Body: http.NoBody}, nil
					}
					ordinaryUpdates++
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				})}
				for _, losePoll := range []bool{true, false} {
					if !losePoll {
						// Correct an unrelated field while the submitted trigger is
						// outstanding. The pinned callback can apply it after replay.
						if err := tr.SetParameters(map[string]any{privateEndpointTrigger: 1, "display_name": "corrected"}); err != nil {
							t.Fatal(err)
						}
						if err := c.kube.Update(t.Context(), tr); err != nil {
							t.Fatal(err)
						}
					}
					data := schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{privateEndpointTrigger: 1})
					data.SetId("private-endpoint")
					callback := c.wrap(tr, func(ctx context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
						for _, action := range []string{"reinstateProxyInstance", "changeCompartment"} {
							if action == "changeCompartment" && losePoll {
								return diag.FromErr(errors.New("lost work-request poll"))
							}
							req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/distributedDatabasePrivateEndpoints/private-endpoint/actions/"+action, nil)
							if err != nil {
								return diag.FromErr(err)
							}
							op := ctx.Value(databaseOperationContextKey{}).(*databaseOperation)
							if err := op.before(req); err != nil {
								return diag.FromErr(err)
							}
							resp, err := dispatch.Do(req)
							if err != nil {
								return diag.FromErr(err)
							}
							resp.Body.Close()
							if action == "reinstateProxyInstance" && resp.Header.Get("opc-work-request-id") != ticket {
								return diag.FromErr(errors.New("work request receipt was lost"))
							}
						}
						return nil
					})
					if diagnostics := callback(t.Context(), data, nil); diagnostics.HasError() != losePoll {
						t.Fatalf("unexpected diagnostics after polling: %v", diagnostics)
					}
				}
				if mutations != 1 || ordinaryUpdates != 1 {
					t.Fatalf("sent %d reinstate requests and %d ordinary updates", mutations, ordinaryUpdates)
				}
				if remaining := databaseJournalText(t, c, tr); remaining != "" {
					t.Fatalf("completed reinstate left an unresolved receipt: %s", remaining)
				}
				if err := c.get(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				observation, err := tr.GetObservation()
				if err != nil || observation[privateEndpointTrigger] != float64(1) {
					t.Fatalf("successful callback did not persist its trigger: %v, %v", observation, err)
				}
			})
		}
	}
}

func TestPrivateEndpointDeletionWaitsForReinstateReceipt(t *testing.T) {
	tr := &cluster.DistributedDatabasePrivateEndpoint{}
	c, _ := privateEndpointRecoveryFixture(t, tr)
	if err := c.kube.Delete(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	if err := c.get(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	op := &databaseOperation{connector: c, resource: tr}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	op.journal.Requests = []*databaseRequest{{Status: http.StatusAccepted, WorkRequest: "reinstate-work"}}
	if err := op.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	status := "IN_PROGRESS"
	provider := addGDSRecoveryClients{
		"oci_distributed_database.DistributedDbWorkRequestServiceClient": &ocidatabase.DistributedDbWorkRequestServiceClient{BaseClient: ocicommon.BaseClient{
			Host: "https://database.example", UserAgent: "private-endpoint-recovery-test",
			Signer: &addGDSRecoveryMock{signingKey: "test"},
			HTTPClient: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || !strings.HasSuffix(req.URL.Path, "/workRequests/reinstate-work") {
					return nil, fmt.Errorf("unexpected OCI call: %s %s", req.Method, req.URL.Path)
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
					Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"status":%q}`, status)))}, nil
			}),
		}},
	}
	if err := op.recoverPrivateEndpoint(t.Context(), provider); err == nil || !strings.Contains(err.Error(), status) {
		t.Fatalf("in-flight work did not block endpoint deletion: %v", err)
	}
	status = "FAILED"
	if err := op.recoverPrivateEndpoint(t.Context(), provider); err != nil {
		t.Fatal(err)
	}
	if err := c.removeRecoverySecret(t.Context(), tr, false); err != nil {
		t.Fatalf("terminal work blocked endpoint deletion: %v", err)
	}
}

func TestPrivateEndpointReinstateTerminalFailureAllowsHigherCounter(t *testing.T) {
	for _, terminal := range []string{"FAILED", "CANCELED"} {
		t.Run(terminal, func(t *testing.T) {
			tr := &cluster.DistributedDatabasePrivateEndpoint{}
			c, sdk := privateEndpointRecoveryFixture(t, tr)
			var mutations, ordinary int
			status := terminal
			dispatch := databaseDispatcher{next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
				switch {
				case strings.HasSuffix(req.URL.Path, "/reinstateProxyInstance"):
					mutations++
					return &http.Response{StatusCode: http.StatusAccepted, Header: http.Header{"Opc-Work-Request-Id": {"fixture-work"}}, Body: http.NoBody}, nil
				case req.Method == http.MethodGet:
					return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"status":%q}`, status)))}, nil
				default:
					ordinary++
					return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
				}
			})}
			call := func(ctx context.Context, method, suffix string) error {
				req, err := http.NewRequestWithContext(ctx, method, "https://database.example"+suffix, nil)
				if err != nil {
					return err
				}
				if err := ctx.Value(databaseOperationContextKey{}).(*databaseOperation).before(req); err != nil {
					return err
				}
				resp, err := dispatch.Do(req)
				if err == nil {
					resp.Body.Close()
				}
				return err
			}
			update := c.wrap(tr, func(ctx context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
				if err := call(ctx, http.MethodPost, "/distributedDatabasePrivateEndpoints/private-endpoint/actions/reinstateProxyInstance"); err != nil {
					return diag.FromErr(err)
				}
				if err := call(ctx, http.MethodGet, "/workRequests/fixture-work"); err != nil {
					return diag.FromErr(err)
				}
				if status == terminal {
					return diag.FromErr(errors.New("OCI rejected the reinstate work request"))
				}
				return diag.FromErr(call(ctx, http.MethodPut, "/distributedDatabasePrivateEndpoints/private-endpoint"))
			})
			data := schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{privateEndpointTrigger: 1})
			data.SetId("private-endpoint")
			if diagnostics := update(t.Context(), data, nil); !diagnostics.HasError() {
				t.Fatal("terminal failure was presented as a successful action")
			}
			saved := &databaseOperation{connector: c, resource: tr}
			if err := saved.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			if receipt := saved.privateEndpointFailure(); receipt == nil || receipt.FailureStatus != terminal || receipt.unresolved() {
				t.Fatalf("failure did not settle the attempted counter: %+v", receipt)
			}
			if err := saved.restore(tr); err != nil {
				t.Fatal(err)
			}
			observation, err := tr.GetObservation()
			if err != nil || observation[privateEndpointTrigger] != float64(1) {
				t.Fatalf("failed counter was not recorded as attempted: %v, %v", observation, err)
			}
			if err := call(context.WithValue(t.Context(), databaseOperationContextKey{}, saved), http.MethodPut, "/distributedDatabasePrivateEndpoints/private-endpoint"); err != nil {
				t.Fatalf("failed counter blocked an ordinary update: %v", err)
			}
			if mutations != 1 || ordinary != 1 {
				t.Fatal("ordinary update resubmitted reinstate")
			}
			if err := tr.SetParameters(map[string]any{privateEndpointTrigger: 2}); err != nil {
				t.Fatal(err)
			}
			status = "SUCCEEDED"
			data = schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{privateEndpointTrigger: 2})
			data.SetId("private-endpoint")
			if diagnostics := update(t.Context(), data, nil); diagnostics.HasError() {
				t.Fatalf("subsequent higher counter did not succeed: %v", diagnostics)
			}
			if mutations != 2 || ordinary != 2 || databaseJournalText(t, c, tr) != "" {
				t.Fatalf("higher counter did not replace prior receipt: %d mutations, %d updates", mutations, ordinary)
			}
		})
	}
}

func TestPrivateEndpointRecoveryRequiresAuthoritativeAbsence(t *testing.T) {
	tr := &cluster.DistributedDatabasePrivateEndpoint{}
	c, _ := privateEndpointRecoveryFixture(t, tr)
	op := &databaseOperation{connector: c, resource: tr}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	op.journal.Requests = []*databaseRequest{{Status: http.StatusAccepted, WorkRequest: "reinstate-work", ResourceID: "private-endpoint"}}
	if err := op.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	workStatus, endpointCode := "IN_PROGRESS", "NotAuthorizedOrNotFound"
	base := ocicommon.BaseClient{
		Host: "https://database.example", UserAgent: "private-endpoint-recovery-test", Signer: &addGDSRecoveryMock{signingKey: "test"},
		HTTPClient: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
			status, payload := http.StatusOK, fmt.Sprintf(`{"status":%q}`, workStatus)
			if strings.HasSuffix(req.URL.Path, "/private-endpoint") {
				status, payload = http.StatusNotFound, fmt.Sprintf(`{"code":%q,"message":"fixture"}`, endpointCode)
			}
			return &http.Response{StatusCode: status, Request: req, Header: http.Header{"Content-Type": {"application/json"}},
				Body: io.NopCloser(strings.NewReader(payload))}, nil
		}),
	}
	provider := addGDSRecoveryClients{
		"oci_distributed_database.DistributedDbWorkRequestServiceClient":     &ocidatabase.DistributedDbWorkRequestServiceClient{BaseClient: base},
		"oci_distributed_database.DistributedDbPrivateEndpointServiceClient": &ocidatabase.DistributedDbPrivateEndpointServiceClient{BaseClient: base},
	}
	if err := op.settleMissingPrivateEndpoint(t.Context(), provider); err == nil || !strings.Contains(err.Error(), workStatus) {
		t.Fatalf("in-flight action allowed endpoint recreation: %v", err)
	}
	workStatus = "SUCCEEDED"
	if err := op.settleMissingPrivateEndpoint(t.Context(), provider); err == nil || !strings.Contains(err.Error(), endpointCode) {
		t.Fatalf("ambiguous endpoint response allowed recreation: %v", err)
	}
	endpointCode = "NotFound"
	if err := op.settleMissingPrivateEndpoint(t.Context(), provider); err != nil {
		t.Fatalf("authoritative absence did not settle the receipt: %v", err)
	}
	if databaseJournalText(t, c, tr) != "" {
		t.Fatal("terminal work was still fenced after verifying endpoint deletion")
	}
}

func privateEndpointRecoveryFixture(t *testing.T, tr resource.Terraformed) (*checkpointConnector, *schema.Resource) {
	t.Helper()
	c, _, _ := databaseRecoveryFixture(t, false)
	c.kube = fake.NewClientBuilder().WithScheme(c.kube.Scheme()).WithStatusSubresource(tr).Build()
	tr.SetName("private-endpoint")
	tr.SetUID("private-endpoint-uid")
	tr.SetFinalizers([]string{"test.example/recovery"})
	if _, ok := tr.(*namespaced.DistributedDatabasePrivateEndpoint); ok {
		tr.SetNamespace("tenant")
	}
	meta.SetExternalName(tr, "private-endpoint")
	if err := tr.SetParameters(map[string]any{privateEndpointTrigger: 1, "display_name": "original"}); err != nil {
		t.Fatal(err)
	}
	if err := c.kube.Create(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	provider, err := ociprovider.ProviderForResources(tr.GetTerraformResourceType())
	if err != nil {
		t.Fatal(err)
	}
	sdk := provider.ResourcesMap[tr.GetTerraformResourceType()]
	c.cfg.TerraformResource = sdk
	return c, sdk
}
