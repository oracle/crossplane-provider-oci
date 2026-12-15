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

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	upjetterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
	ociprovider "github.com/oracle/terraform-provider-oci/oci"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	cluster "github.com/oracle/provider-oci/apis/cluster/distributeddatabase/v1alpha1"
	namespaced "github.com/oracle/provider-oci/apis/namespaced/distributeddatabase/v1alpha1"
)

func TestAddGdsControlNodeRecoversAcceptedReceipt(t *testing.T) {
	for _, tc := range []struct {
		object      resource.Terraformed
		prefix      string
		withoutInit string
		withInit    string
	}{
		{&cluster.DistributedDatabasesAddGdsControlNode{}, "DistributedDatabaseGdsControlNodeAction-", "0203beedb06fb77ab281f410ac55bd6baec76a35", "3d23a21ce9cbb729361860549f74f37950943e4e"},
		{&namespaced.DistributedDatabasesAddGdsControlNode{}, "DistributedDatabaseGdsControlNodeAction-", "0203beedb06fb77ab281f410ac55bd6baec76a35", "3d23a21ce9cbb729361860549f74f37950943e4e"},
		{&cluster.DistributedAutonomousDatabasesAddGdsControlNode{}, "DistributedAutonomousDatabaseGdsControlNodeAction-", "21a38ef06dd719e25ca27f09a4d899cd80203203", "0564370ded1b28fa8ac23085c6454d8ac9dfb7a1"},
		{&namespaced.DistributedAutonomousDatabasesAddGdsControlNode{}, "DistributedAutonomousDatabaseGdsControlNodeAction-", "21a38ef06dd719e25ca27f09a4d899cd80203203", "0564370ded1b28fa8ac23085c6454d8ac9dfb7a1"},
	} {
		for _, policies := range []bool{false, true} {
			t.Run(fmt.Sprintf("%T/managementPolicies=%t", tc.object, policies), func(t *testing.T) {
				tr := tc.object.DeepCopyObject().(resource.Terraformed)
				c, mock := addGDSRecoveryFixture(t, tr, policies)
				if _, err := c.Connect(t.Context(), tr); err == nil || !strings.Contains(err.Error(), "IN_PROGRESS") {
					t.Fatalf("in-flight work bypassed Observe: %v", err)
				}
				if meta.GetExternalName(tr) != "" || mock.parentReads != 0 {
					t.Fatal("published a successful identity before the work request completed")
				}
				if err := c.removeRecoverySecret(t.Context(), tr, false); err == nil {
					t.Fatal("finalization discarded an in-flight submission")
				}

				mock.status, mock.lifecycle = "SUCCEEDED", "UPDATING"
				if _, err := c.Connect(t.Context(), tr); err == nil || !strings.Contains(err.Error(), "UPDATING") {
					t.Fatalf("recovery ignored parent readiness: %v", err)
				}
				mock.lifecycle = "ACTIVE"
				external, err := c.Connect(t.Context(), tr)
				if err != nil {
					t.Fatal(err)
				}
				// Compare with the pinned action ID for the fixture fields. Upjet
				// reconstructs this state through the real SDKv2 Observe path.
				hash := tc.withoutInit
				subnet := ""
				if policies {
					hash = tc.withInit
					subnet = "init-subnet"
				}
				expected := tc.prefix + hash
				if meta.GetExternalName(tr) != expected {
					t.Fatalf("restored external name %q, want %q", meta.GetExternalName(tr), expected)
				}
				observation, err := external.Observe(t.Context(), tr)
				if err != nil || !observation.ResourceExists || !observation.ResourceUpToDate {
					t.Fatalf("Upjet could not observe the completed action: %+v, %v", observation, err)
				}
				state, err := tr.GetObservation()
				if err != nil {
					t.Fatal(err)
				}
				if observedSubnet, _ := state["subnet_id"].(string); observedSubnet != subnet {
					t.Fatalf("recovered subnet %q, want %q", observedSubnet, subnet)
				}
				if got := databaseJournalText(t, c, tr); got != "" || mock.mutations != 1 {
					t.Fatalf("journal should settle after one mutation: %q, calls %d", got, mock.mutations)
				}
			})
		}
	}
}

func TestAddGdsControlNodeTerminalAndDeleting(t *testing.T) {
	for _, status := range []string{"FAILED", "CANCELED", "SUCCEEDED", "NEEDS_ATTENTION"} {
		t.Run(status, func(t *testing.T) {
			tr := &cluster.DistributedDatabasesAddGdsControlNode{}
			c, mock := addGDSRecoveryFixture(t, tr, false)
			mock.status = status
			if status != "SUCCEEDED" {
				if _, err := c.Connect(t.Context(), tr); err == nil || !strings.Contains(err.Error(), status) {
					t.Fatalf("terminal failure was hidden: %v", err)
				}
				if mock.mutations != 1 || meta.GetExternalName(tr) != "" {
					t.Fatal("a failed action was resubmitted or published as completed")
				}
			}
			if err := c.kube.Delete(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			if err := c.get(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			_, err := c.Connect(t.Context(), tr)
			if status == "NEEDS_ATTENTION" {
				if err == nil || !strings.Contains(err.Error(), status) {
					t.Fatalf("unfinished work allowed deletion: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := c.removeRecoverySecret(t.Context(), tr, false); err != nil {
				t.Fatalf("settled action blocked local finalization: %v", err)
			}
			if mock.parentReads != 0 || mock.mutations != 1 {
				t.Fatal("local deletion called the database")
			}
		})
	}
}

func TestAddGdsControlNodeRecoveryUsesOriginalProviderIdentity(t *testing.T) {
	tr := &cluster.DistributedDatabasesAddGdsControlNode{}
	c, mock := addGDSRecoveryFixture(t, tr, false)
	mock.signingKey = "other/key"
	if _, err := c.Connect(t.Context(), tr); !errors.Is(err, errDatabaseRecoveryIdentity) {
		t.Fatalf("expected original identity to be required, got %v", err)
	}
	if mock.workReads != 0 {
		t.Fatal("changed identity performed an OCI recovery request")
	}
}

type addGDSRecoveryMock struct {
	entity, status, lifecycle, signingKey string
	mutations, workReads, parentReads     int
}

func (m *addGDSRecoveryMock) Sign(req *http.Request) error {
	req.Header.Set("Authorization", fmt.Sprintf("Signature keyId=%q", m.signingKey))
	return nil
}

func (m *addGDSRecoveryMock) Do(req *http.Request) (*http.Response, error) {
	response := &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}}
	body := ""
	switch {
	case req.Method == http.MethodPost:
		m.mutations++
		response.StatusCode = http.StatusAccepted
		response.Header.Set("opc-work-request-id", "fixture-work")
	case strings.HasSuffix(req.URL.Path, "/workRequests/fixture-work"):
		m.workReads++
		body = fmt.Sprintf(`{"id":"fixture-work","status":%q,"resources":[{"entityType":%q,"actionType":"CREATED","identifier":"database-ocid"}]}`, m.status, m.entity)
	case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/database-ocid"):
		m.parentReads++
		body = fmt.Sprintf(`{"id":"database-ocid","lifecycleState":%q}`, m.lifecycle)
	default:
		return nil, fmt.Errorf("unexpected OCI request %s %s", req.Method, req.URL.Path)
	}
	response.Body = io.NopCloser(strings.NewReader(body))
	return response, nil
}

type addGDSRecoveryClients map[string]any

func (p addGDSRecoveryClients) GetClientWithError(name string) (any, error) {
	client, ok := p[name]
	if !ok {
		return nil, fmt.Errorf("unexpected OCI client %s", name)
	}
	return client, nil
}

func addGDSRecoveryFixture(t *testing.T, tr resource.Terraformed, policies bool) (*checkpointConnector, *addGDSRecoveryMock) {
	t.Helper()
	c, _, _ := databaseRecoveryFixture(t, false)
	c.kube = fake.NewClientBuilder().WithScheme(c.kube.Scheme()).WithStatusSubresource(tr).Build()
	tr.SetName("gds-action")
	tr.SetUID("gds-action-uid")
	tr.SetFinalizers([]string{"test.example/recovery"})
	if _, ok := tr.(xpresource.ModernManaged); ok {
		tr.SetNamespace("tenant")
	}
	action, ok := databaseGDSControlNodeAction(tr.GetTerraformResourceType())
	if !ok {
		t.Fatal("missing GDS action configuration")
	}
	params := map[string]any{action.target: "database-ocid", "public_ssh_key": "fixture-ssh-public-key"}
	if err := tr.SetParameters(params); err != nil {
		t.Fatal(err)
	}
	subnet := "init-subnet"
	switch tr := tr.(type) {
	case *cluster.DistributedDatabasesAddGdsControlNode:
		tr.Spec.InitProvider.SubnetID = &subnet
	case *namespaced.DistributedDatabasesAddGdsControlNode:
		tr.Spec.InitProvider.SubnetID = &subnet
	case *cluster.DistributedAutonomousDatabasesAddGdsControlNode:
		tr.Spec.InitProvider.SubnetID = &subnet
	case *namespaced.DistributedAutonomousDatabasesAddGdsControlNode:
		tr.Spec.InitProvider.SubnetID = &subnet
	}
	if err := c.kube.Create(t.Context(), tr); err != nil {
		t.Fatal(err)
	}
	native, err := ociprovider.ProviderForResources(tr.GetTerraformResourceType())
	if err != nil {
		t.Fatal(err)
	}
	sdk := native.ResourcesMap[tr.GetTerraformResourceType()]
	c.cfg.TerraformResource = sdk
	c.cfg.ExternalName = ujconfig.IdentifierFromProvider
	journalNamespace := c.journalNamespace
	c = NewCheckpointingSDKConnector(c.kube, c.kube, policies, c.store, nil, c.cfg,
		tjcontroller.WithTerraformPluginSDKAsyncLogger(logging.NewNopLogger())).(*checkpointConnector)
	c.journalNamespace = journalNamespace
	mock := &addGDSRecoveryMock{entity: action.entity, status: "IN_PROGRESS", lifecycle: "ACTIVE", signingKey: "fixture/key"}
	base := ocicommon.BaseClient{HTTPClient: mock, Signer: mock, Host: "https://database.example", UserAgent: "gds-recovery-test"}
	provider := addGDSRecoveryClients{
		"oci_distributed_database.DistributedDbServiceClient":                &ocidatabase.DistributedDbServiceClient{BaseClient: base},
		"oci_distributed_database.DistributedAutonomousDbServiceClient":      &ocidatabase.DistributedAutonomousDbServiceClient{BaseClient: base},
		"oci_distributed_database.DistributedDbWorkRequestServiceClient":     &ocidatabase.DistributedDbWorkRequestServiceClient{BaseClient: base},
		"oci_distributed_database.DistributedDbPrivateEndpointServiceClient": &ocidatabase.DistributedDbPrivateEndpointServiceClient{BaseClient: base},
	}
	if err := installDatabaseCheckpointTransport(provider); err != nil {
		t.Fatal(err)
	}
	c.setup = func(ctx context.Context, _ client.Client, _ xpresource.Managed) (upjetterraform.Setup, error) {
		binding := ctx.Value(databaseConfigBindingKey{}).(*databaseIdentity)
		binding.configUID, binding.configHash = "fixture-config-uid", "fixture-config-hash"
		return upjetterraform.Setup{Meta: provider}, nil
	}
	binding := databaseIdentity{configUID: "fixture-config-uid", configHash: "fixture-config-hash"}
	if err := binding.resolve(t.Context(), provider, tr.GetTerraformResourceType()); err != nil {
		t.Fatal(err)
	}
	effective, err := tr.GetMergedParameters(policies)
	if err != nil {
		t.Fatal(err)
	}
	op := &databaseOperation{connector: c, resource: tr, binding: binding, data: schema.TestResourceDataRaw(t, sdk.Schema, effective)}
	ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base.Host+"/actions/addGdsControlNode", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := op.before(req); err != nil {
		t.Fatal(err)
	}
	if err := mock.Sign(req); err != nil {
		t.Fatal(err)
	}
	resp, err := (databaseDispatcher{next: mock}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if op.data.Id() != "" || op.journal.Requests[0].Checkpoint != nil {
		t.Fatal("accepted an incomplete action as completed")
	}
	expectedHash, err := providerConfigurationHash(effective)
	if err != nil {
		t.Fatal(err)
	}
	if op.journal.Configuration != expectedHash {
		t.Fatal("journal configuration does not match the effective SDK inputs")
	}
	return c, mock
}
