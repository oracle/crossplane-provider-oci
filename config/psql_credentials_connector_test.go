package config

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	ujcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	tf "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	"github.com/oracle/oci-go-sdk/v65/common"
	"github.com/oracle/oci-go-sdk/v65/psql"
	cluster "github.com/oracle/provider-oci/apis/cluster/psql/v1alpha1"
	api "github.com/oracle/provider-oci/apis/namespaced/psql/v1alpha1"
	psqlruntime "github.com/oracle/provider-oci/internal/psql"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type psqlStaleSecretClient struct {
	client.Client
	secret *corev1.Secret
}

func (c psqlStaleSecretClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if secret, ok := obj.(*corev1.Secret); ok && key == client.ObjectKeyFromObject(c.secret) {
		c.secret.DeepCopyInto(secret)
		return nil
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func TestPsqlCredentialsConnector(t *testing.T) {
	ctx := context.Background()
	var resets atomic.Int64
	var appliedResets atomic.Int64
	var acceptedResetTokens sync.Map
	var failReset, multiInstance atomic.Bool
	var loseResetReceipt, noWorkID, dbUpdating atomic.Bool
	var invalidateReset atomic.Bool
	var resetResponseHook atomic.Pointer[func(*http.Request) int]
	var pruneResetStatus atomic.Bool
	var conflictOnReceipt atomic.Bool
	var resetWorkStatus atomic.Value
	resetWorkStatus.Store("SUCCEEDED")
	var currentAdmin atomic.Value
	currentAdmin.Store("admin")
	var expectedPassword atomic.Value
	expectedPassword.Store("initial")
	var expectVaultReset atomic.Bool
	vaultSecretID, vaultSecretVersion := "vault-secret", "1"
	var patchBody atomic.Value
	var patches atomic.Int64
	var updates atomic.Int64
	var creates atomic.Int64
	var createPasswordType atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/20220915/dbSystems":
			creates.Add(1)
			var body struct {
				Credentials struct {
					PasswordDetails struct {
						PasswordType string `json:"passwordType"`
					} `json:"passwordDetails"`
				} `json:"credentials"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode create request: %v", err)
			}
			createPasswordType.Store(body.Credentials.PasswordDetails.PasswordType)
			w.WriteHeader(http.StatusBadRequest)
			fmt.Fprint(w, `{"code":"InvalidParameter","message":"synthetic create rejection"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/20220915/dbSystems/db/primaryDbInstance":
			fmt.Fprint(w, `{"dbInstanceId":"primary"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/20220915/dbSystems/db":
			if multiInstance.Load() {
				fmt.Fprint(w, `{"id":"db","adminUsername":"admin","lifecycleState":"ACTIVE","instanceCount":2,"instanceOcpuCount":2,"instanceMemorySizeInGBs":32,"timeCreated":"2026-12-10T00:00:00Z","systemTags":{}}`)
			} else if dbUpdating.Load() {
				fmt.Fprint(w, `{"id":"db","adminUsername":"admin","lifecycleState":"UPDATING","timeCreated":"2026-12-10T00:00:00Z","systemTags":{}}`)
			} else if currentAdmin := currentAdmin.Load().(string); currentAdmin != "" {
				fmt.Fprintf(w, `{"id":"db","adminUsername":%q,"lifecycleState":"ACTIVE","timeCreated":"2026-12-10T00:00:00Z","systemTags":{}}`, currentAdmin)
			} else {
				fmt.Fprint(w, `{"id":"db","lifecycleState":"ACTIVE","timeCreated":"2026-12-10T00:00:00Z","systemTags":{}}`)
			}
		case r.Method == http.MethodPut && r.URL.Path == "/20220915/dbSystems/db":
			updates.Add(1)
			w.Header().Set("opc-work-request-id", "work")
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodGet && r.URL.Path == "/20220915/workRequests/work":
			fmt.Fprint(w, `{"status":"SUCCEEDED","timeFinished":"2026-12-10T00:00:00Z","resources":[{"entityType":"dbsystem","identifier":"db"}]}`)
		case r.Method == http.MethodGet && r.URL.Path == "/20220915/workRequests/reset-work":
			fmt.Fprintf(w, `{"status":%q,"resources":[{"entityType":"dbsystem","identifier":"db"}]}`, resetWorkStatus.Load().(string))
		case r.Method == http.MethodPatch && r.URL.Path == "/20220915/dbSystems/db":
			patches.Add(1)
			var body map[string]interface{}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Errorf("decode patch request: %v", err)
			}
			patchBody.Store(body)
			w.Header().Set("opc-work-request-id", "work")
			fmt.Fprint(w, `{}`)
		case r.Method == http.MethodPost && r.URL.Path == "/20220915/dbSystems/db/actions/resetMasterUserPassword":
			var body struct {
				PasswordDetails struct {
					Password      string `json:"password"`
					PasswordType  string `json:"passwordType"`
					SecretID      string `json:"secretId"`
					SecretVersion string `json:"secretVersion"`
				} `json:"passwordDetails"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error("cannot decode reset request")
			} else if details := body.PasswordDetails; expectVaultReset.Load() {
				if details.PasswordType != "VAULT_SECRET" || details.SecretID != vaultSecretID || details.SecretVersion != vaultSecretVersion {
					t.Error("reset request did not contain the referenced Vault secret and version")
				}
			} else if details.Password != expectedPassword.Load().(string) || details.PasswordType != "PLAIN_TEXT" {
				t.Error("reset request did not contain the referenced password and type")
			}
			resets.Add(1)
			if failReset.Load() {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprint(w, `{"code":"InvalidParameter","message":"reset failed"}`)
				return
			}
			if invalidateReset.Load() {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"code":"InvalidatedRetryToken","message":"retry token invalidated"}`)
				return
			}
			token := r.Header.Get("opc-retry-token")
			if token == "" {
				t.Error("password reset did not carry a retry token")
			}
			if hook := resetResponseHook.Load(); hook != nil {
				switch (*hook)(r) {
				case http.StatusForbidden:
					w.WriteHeader(http.StatusForbidden)
					fmt.Fprint(w, `{"code":"NotAuthorized","message":"reset denied"}`)
					return
				case http.StatusBadRequest:
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"code":"InvalidParameter","message":"first reset request rejected"}`)
					return
				case http.StatusConflict:
					w.WriteHeader(http.StatusConflict)
					fmt.Fprint(w, `{"code":"InvalidatedRetryToken","message":"retry token invalidated"}`)
					return
				}
			}
			if _, seen := acceptedResetTokens.LoadOrStore(token, struct{}{}); !seen {
				appliedResets.Add(1)
			}
			w.Header().Set("opc-request-id", "request")
			if !noWorkID.Load() {
				w.Header().Set("opc-work-request-id", "reset-work")
			}
			w.WriteHeader(http.StatusAccepted)
			fmt.Fprint(w, `{}`)
		default:
			t.Errorf("unexpected OCI request: %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected request", http.StatusBadRequest)
		}
	}))
	defer server.Close()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	newClientMeta := func(t *testing.T) any {
		t.Helper()
		provider := terraformSDKProvider([]string{"oci_psql_db_system"})
		providerData := schema.TestResourceDataRaw(t, provider.Schema, map[string]interface{}{
			"auth": "ApiKey", "region": "us-ashburn-1", "tenancy_ocid": "tenancy", "user_ocid": "user", "fingerprint": "fingerprint", "private_key": string(keyPEM),
		})
		clientMeta, err := provider.ConfigureFunc(providerData)
		if err != nil {
			t.Fatal(err)
		}
		oci := clientMeta.(interface{ PostgresqlClient() *psql.PostgresqlClient }).PostgresqlClient()
		oci.Host, oci.HTTPClient, oci.Signer = server.URL, server.Client(), psqlTestSigner{}
		noRetry := common.NoRetryPolicy()
		oci.Configuration.RetryPolicy = &noRetry
		if err := psqlruntime.ConfigureResetRetryToken(clientMeta); err != nil {
			t.Fatal(err)
		}
		return clientMeta
	}
	clientMeta := newClientMeta(t)
	kubeScheme := runtime.NewScheme()
	if err := corev1.AddToScheme(kubeScheme); err != nil {
		t.Fatal(err)
	}
	if err := api.AddToScheme(kubeScheme); err != nil {
		t.Fatal(err)
	}
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "default"}, Data: map[string][]byte{"password": []byte("initial"), "type": []byte("PLAIN_TEXT")}}
	kube := fake.NewClientBuilder().WithScheme(kubeScheme).WithStatusSubresource(&api.PsqlDbSystem{}).WithObjects(secret).
		WithInterceptorFuncs(interceptor.Funcs{SubResourcePatch: func(ctx context.Context, kube client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if item, ok := obj.(*api.PsqlDbSystem); ok && subresource == "status" {
				if pruneResetStatus.Load() {
					// Model an older CRD that silently prunes just the unrecognized field.
					raw, err := patch.Data(obj)
					if err != nil {
						return err
					}
					var update struct {
						Metadata json.RawMessage            `json:"metadata"`
						Status   map[string]json.RawMessage `json:"status"`
					}
					if err := json.Unmarshal(raw, &update); err != nil {
						return err
					}
					delete(update.Status, "passwordResetAttempt")
					raw, err = json.Marshal(update)
					if err != nil {
						return err
					}
					patch = client.RawPatch(patch.Type(), raw)
				}
				receipt := item.GetPasswordResetAttempt()
				if (strings.Contains(receipt, `"work":"reset-work"`) || strings.Contains(receipt, `"outcome":"ACCEPTED"`)) && loseResetReceipt.Swap(false) {
					return fmt.Errorf("simulated crash before saving reset receipt")
				}
				if strings.Contains(receipt, `"work":"reset-work"`) && conflictOnReceipt.Swap(false) {
					stored := &api.PsqlDbSystem{}
					if err := kube.Get(ctx, client.ObjectKeyFromObject(item), stored); err != nil {
						return err
					}
					stored.SetLabels(map[string]string{"receipt-conflict": "true"})
					if err := kube.Update(ctx, stored); err != nil {
						return err
					}
				}
			}
			return kube.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		}}).Build()
	cfg := GetProviderForRuntime("psql").Resources["oci_psql_db_system"]
	t.Run("native create password type", func(t *testing.T) {
		resource := cfg.TerraformResource
		for _, tc := range []struct {
			name, passwordType, wantType string
			wantCalls                    int64
		}{
			{"invalid", "synthetic-sensitive-type", "", 0},
			{"plain text", "pLaIn_TeXt", "PLAIN_TEXT", 1},
			{"vault secret", "vAuLt_SeCrEt", "VAULT_SECRET", 2},
		} {
			t.Run(tc.name, func(t *testing.T) {
				data := schema.TestResourceDataRaw(t, resource.Schema, map[string]interface{}{
					"credentials": []interface{}{map[string]interface{}{"username": "admin", "password_details": []interface{}{map[string]interface{}{"password_type": tc.passwordType}}}},
				})
				diagnostics := resource.CreateContext(ctx, data, clientMeta)
				if !diagnostics.HasError() || strings.Contains(fmt.Sprint(diagnostics), "synthetic-sensitive-type") || creates.Load() != tc.wantCalls {
					t.Fatalf("create diagnostics = %v, requests = %d", diagnostics, creates.Load())
				}
				if tc.wantType != "" && createPasswordType.Load() != tc.wantType {
					t.Fatalf("create password type = %v, want %s", createPasswordType.Load(), tc.wantType)
				}
			})
		}
	})
	var afterCredentialSnapshot func()
	saveManaged := func(ctx context.Context, mg xpresource.Managed) error {
		item, namespaced := mg.(*api.PsqlDbSystem)
		if !namespaced || meta.WasDeleted(item) {
			return nil
		}
		item.SetName(string(item.UID))
		stored := &api.PsqlDbSystem{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(item), stored); apierrors.IsNotFound(err) {
			item.SetPasswordResetAttempt("")
			return kube.Create(ctx, item.DeepCopy())
		} else if err != nil {
			return err
		}
		stored.Spec = *item.Spec.DeepCopy()
		stored.Generation = item.Generation
		if err := kube.Update(ctx, stored); err != nil {
			return err
		}
		item.SetAnnotations(stored.GetAnnotations())
		item.SetPasswordResetAttempt(stored.GetPasswordResetAttempt())
		return nil
	}
	newConnectorWithClient := func(kube client.Client, clientMeta any) *ujcontroller.TerraformPluginSDKConnector {
		return ujcontroller.NewTerraformPluginSDKConnector(kube, func(ctx context.Context, kube client.Client, mg xpresource.Managed) (terraform.Setup, error) {
			if err := saveManaged(ctx, mg); err != nil {
				return terraform.Setup{}, err
			}
			setup, err := psqlruntime.TrackCredentialRevision(ctx, kube, mg, terraform.Setup{Meta: clientMeta})
			if err == nil && afterCredentialSnapshot != nil {
				afterCredentialSnapshot()
			}
			return setup, err
		}, cfg, ujcontroller.NewOperationStore(logging.NewNopLogger()), ujcontroller.WithTerraformPluginSDKLogger(logging.NewNopLogger()), ujcontroller.WithTerraformPluginSDKManagementPolicies(true))
	}
	newConnectorWithMeta := func(clientMeta any) *ujcontroller.TerraformPluginSDKConnector {
		return newConnectorWithClient(kube, clientMeta)
	}
	newConnector := func() *ujcontroller.TerraformPluginSDKConnector {
		return newConnectorWithMeta(clientMeta)
	}
	connect := func(t *testing.T, c *ujcontroller.TerraformPluginSDKConnector, item xpresource.Managed) managed.ExternalClient {
		t.Helper()
		e, err := c.Connect(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	observe := func(t *testing.T, c *ujcontroller.TerraformPluginSDKConnector, item xpresource.Managed) (managed.ExternalClient, managed.ExternalObservation) {
		t.Helper()
		e := connect(t, c, item)
		observation, err := e.Observe(ctx, item)
		if err != nil {
			t.Fatal(err)
		}
		return e, observation
	}
	rotate := func(t *testing.T, value string) {
		t.Helper()
		secret.Data["password"] = []byte(value)
		expectedPassword.Store(value)
		if err := kube.Update(ctx, secret); err != nil {
			t.Fatal(err)
		}
	}
	connector := newConnector()
	obj := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "default", UID: types.UID("db")}}
	meta.SetExternalName(obj, "db")
	ref := xpv1.LocalSecretReference{Name: "credentials"}
	password := xpv1.LocalSecretKeySelector{LocalSecretReference: ref, Key: "password"}
	kind := xpv1.LocalSecretKeySelector{LocalSecretReference: ref, Key: "type"}
	username := "admin"
	obj.Spec.ForProvider.Credentials = []api.CredentialsParameters{{Username: &username, PasswordDetails: []api.PasswordDetailsParameters{{PasswordSecretRef: &password, PasswordTypeSecretRef: kind}}}}
	t.Run("invalid secret password type", func(t *testing.T) {
		secret.Data["type"] = []byte("synthetic-sensitive-type")
		if err := kube.Update(ctx, secret); err != nil {
			t.Fatal(err)
		}
		item := obj.DeepCopy()
		item.UID = types.UID("invalid-type")
		e, _ := observe(t, newConnector(), item)
		before := updates.Load() + patches.Load() + resets.Load()
		_, err := e.Update(ctx, item)
		if err == nil || !strings.Contains(err.Error(), "unsupported credentials password type") || strings.Contains(err.Error(), "synthetic-sensitive-type") || updates.Load()+patches.Load()+resets.Load() != before {
			t.Fatal("invalid password type was not rejected safely")
		}
		secret.Data["type"] = []byte("PLAIN_TEXT")
		if err := kube.Update(ctx, secret); err != nil {
			t.Fatal(err)
		}
	})
	external, observation := observe(t, connector, obj)
	if !observation.ResourceExists || observation.ResourceUpToDate {
		t.Fatalf("unexpected initial observation: %+v", observation)
	}
	if _, err := external.Update(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if resets.Load() != 1 {
		t.Fatalf("got %d password resets, want 1", resets.Load())
	}
	external, observation = observe(t, connector, obj)
	if !observation.ResourceUpToDate || resets.Load() != 1 {
		t.Fatalf("no-op observation = %+v, resets = %d", observation, resets.Load())
	}
	t.Run("Secret changes during cold connect", func(t *testing.T) {
		afterCredentialSnapshot = func() {
			secret.Data["password"] = []byte("changed-during-connect")
			if err := kube.Update(ctx, secret); err != nil {
				t.Fatal(err)
			}
		}
		defer func() { afterCredentialSnapshot = nil }()
		cold := obj.DeepCopy()
		external := connect(t, newConnector(), cold)
		observation, err := external.Observe(ctx, cold)
		if err == nil || !strings.Contains(err.Error(), "credential Secret is missing, empty, or changed") {
			t.Fatalf("expected stale revision error, got %v", err)
		}
		if observation.ResourceUpToDate || len(observation.ConnectionDetails) != 0 || resets.Load() != 1 {
			t.Fatal("observation accepted an unapplied password")
		}
	})
	t.Run("unavailable credential keys after restart", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			data map[string][]byte
		}{
			{"absent-secret", nil},
			{"missing-password", map[string][]byte{"type": []byte("PLAIN_TEXT")}},
			{"empty-password", map[string][]byte{"type": []byte("PLAIN_TEXT"), "password": {}}},
			{"missing-type", map[string][]byte{"password": []byte("initial")}},
			{"empty-type", map[string][]byte{"password": []byte("initial"), "type": {}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				item := obj.DeepCopy()
				details := &item.Spec.ForProvider.Credentials[0].PasswordDetails[0]
				details.PasswordSecretRef.Name = tc.name
				details.PasswordTypeSecretRef.Name = tc.name
				if tc.data != nil {
					missingKeySecret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: "default"}, Data: tc.data}
					if err := kube.Create(ctx, missingKeySecret); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := newConnector().Connect(ctx, item); err == nil || !strings.Contains(err.Error(), "credential Secret is missing, empty, or changed") {
					t.Fatalf("expected unavailable credential error, got %v", err)
				}
				deleted := metav1.Now()
				item.SetDeletionTimestamp(&deleted)
				if _, err := newConnector().Connect(ctx, item); err != nil {
					t.Fatalf("unavailable credentials blocked deletion: %v", err)
				}
			})
		}
	})
	if err := kube.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
		t.Fatal(err)
	}
	rotate(t, "rotated")
	obj = obj.DeepCopy()
	connector = newConnector()
	external, observation = observe(t, connector, obj)
	if observation.ResourceUpToDate {
		t.Fatalf("rotation after restart reports up to date = %t", observation.ResourceUpToDate)
	}
	if len(observation.ConnectionDetails) != 0 {
		t.Fatal("observe published credentials before applying the rotated Secret")
	}
	secret.Annotations = map[string]string{"test": "changed-after-observe"}
	if err := kube.Update(ctx, secret); err != nil {
		t.Fatal(err)
	}
	if _, err := external.Update(ctx, obj); err == nil || !strings.Contains(err.Error(), "credential Secret is missing, empty, or changed") || resets.Load() != 1 {
		t.Fatalf("update after a concurrent Secret change returned %v after %d reset requests", err, resets.Load())
	}
	connector = newConnector()
	external, observation = observe(t, connector, obj)
	if observation.ResourceUpToDate {
		t.Fatalf("retry after a concurrent Secret change reports up to date = %t", observation.ResourceUpToDate)
	}
	failReset.Store(true)
	if _, err := external.Update(ctx, obj); err == nil {
		t.Fatal("expected failed reset")
	}
	failReset.Store(false)
	rotate(t, "corrected-rotation")
	obj = obj.DeepCopy()
	connector = newConnector()
	external, observation = observe(t, connector, obj)
	if observation.ResourceUpToDate {
		t.Fatalf("retry after failed reset reports up to date = %t", observation.ResourceUpToDate)
	}
	if _, err := external.Update(ctx, obj); err != nil {
		t.Fatal(err)
	}
	if resets.Load() != 3 {
		t.Fatalf("got %d reset attempts, want 3", resets.Load())
	}
	if obj.GetID() != "db" {
		t.Fatalf("database system ID changed to %q", obj.GetID())
	}
	obj = obj.DeepCopy()
	external, observation = observe(t, newConnector(), obj)
	if !observation.ResourceUpToDate {
		t.Fatalf("observation after successful retry and restart reports up to date = %t", observation.ResourceUpToDate)
	}

	t.Run("return to Vault after restart", func(t *testing.T) {
		vaultType := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "vault-type", Namespace: "default"},
			Data:       map[string][]byte{"type": []byte("VAULT_SECRET")},
		}
		if err := kube.Create(ctx, vaultType); err != nil {
			t.Fatal(err)
		}
		item := obj.DeepCopy()
		item.UID = types.UID("vault-transition")
		plain := item.Spec.ForProvider.Credentials[0].PasswordDetails[0]
		// Keep the same Vault fields across the mode switch so only the applied revision distinguishes the modes.
		plain.SecretID, plain.SecretVersion = &vaultSecretID, &vaultSecretVersion
		vault := plain
		vault.PasswordTypeSecretRef.Name = vaultType.Name
		vault.PasswordSecretRef = &xpv1.LocalSecretKeySelector{
			LocalSecretReference: xpv1.LocalSecretReference{Name: vaultType.Name},
			Key:                  "unused-password",
		}
		defer expectVaultReset.Store(false)
		apply := func(c *ujcontroller.TerraformPluginSDKConnector, details api.PasswordDetailsParameters, useVault bool) {
			t.Helper()
			expectVaultReset.Store(useVault)
			item.Spec.ForProvider.Credentials[0].PasswordDetails[0] = details
			item.Generation++
			external, observation := observe(t, c, item)
			if observation.ResourceUpToDate {
				t.Fatalf("credential mode change reports up to date = %t", observation.ResourceUpToDate)
			}
			before, appliedBefore := resets.Load(), appliedResets.Load()
			if _, err := external.Update(ctx, item); err != nil || resets.Load() != before+1 || appliedResets.Load() != appliedBefore+1 {
				t.Fatalf("credential mode update returned %v after %d reset requests", err, resets.Load()-before)
			}
		}
		c := newConnector()
		apply(c, vault, true)
		apply(c, plain, false)
		item = item.DeepCopy()
		c = newConnector()
		apply(c, vault, true)

		vaultType.Data["unused-password"] = []byte("unused-plaintext")
		if err := kube.Update(ctx, vaultType); err != nil {
			t.Fatal(err)
		}
		for _, connector := range []*ujcontroller.TerraformPluginSDKConnector{c, newConnector()} {
			observedItem := item.DeepCopy()
			_, observation := observe(t, connector, observedItem)
			if !observation.ResourceUpToDate {
				t.Fatalf("unused Vault password change reports up to date = %t", observation.ResourceUpToDate)
			}
			if len(observation.ConnectionDetails["attribute.credentials.0.password_details.0.password"]) != 0 {
				t.Fatal("observe published an unused Vault password")
			}
		}
	})

	t.Run("removed bootstrap Secret permits unrelated update", func(t *testing.T) {
		item := obj.DeepCopy()
		item.UID = types.UID("bootstrap")
		item.Spec.ManagementPolicies = xpv1.ManagementPolicies{xpv1.ManagementActionAll}
		bootstrap := xpv1.LocalSecretKeySelector{LocalSecretReference: xpv1.LocalSecretReference{Name: "removed-bootstrap"}, Key: "credentials"}
		item.Spec.InitProvider.Credentials = []api.CredentialsInitParameters{{
			Username: &username,
			PasswordDetails: []api.PasswordDetailsInitParameters{{
				PasswordSecretRef: &bootstrap, PasswordTypeSecretRef: bootstrap,
			}},
		}}
		item.Spec.ForProvider.Credentials = nil
		name := "renamed"
		item.Spec.ForProvider.DisplayName = &name
		e, observation := observe(t, newConnector(), item)
		if observation.ResourceUpToDate {
			t.Fatalf("display name update reports up to date = %t", observation.ResourceUpToDate)
		}
		if len(item.Spec.ForProvider.Credentials) != 0 {
			t.Fatal("late initialization copied bootstrap credentials into forProvider")
		}
		oldUpdates, oldResets := updates.Load(), resets.Load()
		if _, err := e.Update(ctx, item); err != nil || updates.Load() != oldUpdates+1 || resets.Load() != oldResets {
			t.Fatalf("display name update returned %v after %d updates and %d resets", err, updates.Load()-oldUpdates, resets.Load()-oldResets)
		}
		if _, err := newConnector().Connect(ctx, item.DeepCopy()); err != nil {
			t.Fatalf("second connection after bootstrap Secret removal failed: %v", err)
		}
	})

	for _, freshAdmin := range []string{"", "other"} {
		t.Run("warm rotation with fresh admin "+freshAdmin, func(t *testing.T) {
			currentAdmin.Store("admin")
			item := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Name: "warm-" + freshAdmin, Namespace: "default", UID: types.UID("warm-" + freshAdmin)}}
			meta.SetExternalName(item, "db")
			item.Spec.ForProvider.Credentials = []api.CredentialsParameters{{Username: &username, PasswordDetails: []api.PasswordDetailsParameters{{PasswordSecretRef: &password, PasswordTypeSecretRef: kind}}}}
			c := newConnector()
			e, _ := observe(t, c, item)
			if _, err := e.Update(ctx, item); err != nil {
				t.Fatal(err)
			}
			beforeRecovery := resets.Load()
			currentAdmin.Store(freshAdmin)
			observe(t, c, item)
			currentAdmin.Store("admin")
			_, recovered := observe(t, c, item)
			if !recovered.ResourceUpToDate || resets.Load() != beforeRecovery {
				t.Fatalf("unchanged credentials after recovery: observation = %+v, resets = %d", recovered, resets.Load()-beforeRecovery)
			}
			if err := kube.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
				t.Fatal(err)
			}
			rotate(t, "warm-rotation")
			currentAdmin.Store(freshAdmin)
			e, _ = observe(t, c, item)
			before := resets.Load()
			if _, err := e.Update(ctx, item); err == nil || resets.Load() != before {
				t.Fatalf("unverified rotation: error = %v, resets = %d", err, resets.Load()-before)
			}
			currentAdmin.Store("admin")
			e, _ = observe(t, c, item)
			if _, err := e.Update(ctx, item); err != nil || resets.Load() != before+1 {
				t.Fatalf("verified rotation: error = %v, resets = %d", err, resets.Load()-before)
			}
			if err := kube.Get(ctx, client.ObjectKeyFromObject(secret), secret); err != nil {
				t.Fatal(err)
			}
			rotate(t, "rotated")
		})
	}

	for _, tc := range []struct {
		name, username, desiredDetails, observedDetails, currentAdmin string
		observed, observeOnly, wantUpdate                             bool
	}{
		{"observed admin", "admin", "", "", "admin", true, false, true},
		{"observe then take over", "admin", "", "", "admin", false, true, true},
		{"wrong username", "other", "", "", "admin", false, false, false},
		{"unknown admin", "admin", "", "", "", false, false, false},
		{"stale admin missing from read", "admin", "", "", "", true, false, false},
		{"stale admin changed in read", "admin", "", "", "other", true, false, false},
		{"changed instance details", "admin", "new", "old", "admin", true, false, false},
		{"added instance details", "admin", "new", "", "admin", true, false, false},
		{"cold import with instance details", "admin", "new", "", "admin", false, false, false},
		{"cold import with state and instance details", "admin", "new", "", "admin", false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			currentAdmin.Store(tc.currentAdmin)
			before := resets.Load()
			item := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Name: tc.name, Namespace: "default", UID: types.UID(tc.name)}}
			meta.SetExternalName(item, "db")
			if tc.name == "cold import with state and instance details" {
				state := "ACTIVE"
				item.Spec.ForProvider.State = &state
			}
			if tc.desiredDetails != "" {
				item.Spec.ForProvider.InstancesDetails = []api.InstancesDetailsParameters{{DisplayName: &tc.desiredDetails}}
			}
			if tc.observedDetails != "" {
				item.Status.AtProvider.InstancesDetails = []api.InstancesDetailsObservation{{DisplayName: &tc.observedDetails}}
			}
			if tc.observed {
				item.Status.AtProvider.AdminUsername = &username
			}
			c := newConnector()
			if tc.observeOnly {
				noWorkID.Store(true)
				defer noWorkID.Store(false)
				writesBefore := updates.Load() + patches.Load() + resets.Load()
				item.Spec.ManagementPolicies = xpv1.ManagementPolicies{xpv1.ManagementActionObserve}
				observe(t, c, item)
				if updates.Load()+patches.Load()+resets.Load() != writesBefore {
					t.Fatal("observe-only sent a mutation request")
				}
				item.Spec.ManagementPolicies = xpv1.ManagementPolicies{xpv1.ManagementActionAll}
				c = newConnector()
			}
			item.Spec.ForProvider.Credentials = []api.CredentialsParameters{{Username: &tc.username, PasswordDetails: []api.PasswordDetailsParameters{{PasswordSecretRef: &password, PasswordTypeSecretRef: kind}}}}
			e, _ := observe(t, c, item)
			_, err := e.Update(ctx, item)
			if tc.wantUpdate && (err != nil || resets.Load() != before+1) {
				t.Fatalf("update error = %v, resets = %d", err, resets.Load()-before)
			}
			if !tc.wantUpdate && (err == nil || resets.Load() != before) {
				t.Fatalf("replacement protection: error = %v, resets = %d", err, resets.Load()-before)
			}
			if tc.desiredDetails != tc.observedDetails && (err == nil || !strings.Contains(err.Error(), "instances_details")) {
				t.Fatalf("instance details replacement error = %v", err)
			}
		})
	}
	t.Run("credential adoption requires matching infrastructure", func(t *testing.T) {
		multiInstance.Store(true)
		defer multiInstance.Store(false)
		one, two, small, memory := 1.0, 2.0, 16.0, 32.0
		remove, replica := "REMOVE", "instances[?id == 'replica']"
		for _, tc := range []struct {
			name   string
			change func(*api.PsqlDbSystemParameters)
		}{
			{"replica", func(p *api.PsqlDbSystemParameters) {
				p.InstanceCount = &one
				p.PatchOperations = []api.PatchOperationsParameters{{Operation: &remove, Selection: &replica}}
			}},
			{"cpu", func(p *api.PsqlDbSystemParameters) { p.InstanceOcpuCount = &one }},
			{"memory", func(p *api.PsqlDbSystemParameters) { p.InstanceMemorySizeInGbs = &small }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				item := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Namespace: "default", UID: types.UID("guard-" + tc.name)}}
				meta.SetExternalName(item, "db")
				item.Spec.ManagementPolicies = xpv1.ManagementPolicies{xpv1.ManagementActionObserve}
				item.Spec.ForProvider = api.PsqlDbSystemParameters{InstanceCount: &two, InstanceOcpuCount: &two, InstanceMemorySizeInGbs: &memory}
				c := newConnector()
				observe(t, c, item)
				item.Spec.ManagementPolicies = append(item.Spec.ManagementPolicies, xpv1.ManagementActionUpdate)
				item.Spec.ForProvider.Credentials = obj.Spec.ForProvider.Credentials
				matching := item.Spec.ForProvider.DeepCopy()
				tc.change(&item.Spec.ForProvider)
				item.Generation++
				before := updates.Load() + patches.Load() + resets.Load()
				for _, connector := range []*ujcontroller.TerraformPluginSDKConnector{c, newConnector()} {
					e, obs := observe(t, connector, item)
					if obs.ResourceUpToDate {
						t.Fatal("combined change reported up to date")
					}
					if _, err := e.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "cannot adopt credentials while changing") {
						t.Fatalf("expected adoption guard, got %v", err)
					}
					if updates.Load()+patches.Load()+resets.Load() != before {
						t.Fatal("combined adoption sent a mutation to OCI")
					}
				}
				item.Spec.ForProvider = *matching
				item.Generation++
				e, _ := observe(t, newConnector(), item)
				previous := resets.Load()
				if _, err := e.Update(ctx, item); err != nil || resets.Load() != previous+1 || updates.Load()+patches.Load()+resets.Load() != before+1 {
					t.Fatalf("matching configuration should only reset credentials: %v", err)
				}
				observe(t, newConnector(), item)
				if item.Status.AtProvider.AppliedCredentialRevision == nil {
					t.Fatal("missing revision after successful adoption")
				}
				rotate(t, "rotate-with-"+tc.name)
				tc.change(&item.Spec.ForProvider)
				item.Generation++
				e, _ = observe(t, newConnector(), item)
				if _, err := e.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "cannot adopt credentials while changing") ||
					updates.Load()+patches.Load()+resets.Load() != before+1 {
					t.Fatalf("expected rotation to reject the combined change without writes, got %v", err)
				}
			})
		}
	})

	t.Run("previous database credentials cannot authorize a resize", func(t *testing.T) {
		selector := xpv1.LocalSecretKeySelector{LocalSecretReference: xpv1.LocalSecretReference{Name: "retarget-type"}, Key: "type"}
		if err := kube.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: selector.Name, Namespace: "default"},
			Data: map[string][]byte{"type": []byte("VAULT_SECRET")}}); err != nil {
			t.Fatal(err)
		}
		for _, mode := range []string{"plaintext", "vault"} {
			t.Run(mode, func(t *testing.T) {
				item := obj.DeepCopy()
				item.UID = types.UID("retarget-" + mode)
				oldID, oldRevision, reduced := "previous-db", "previous-revision", 1.0
				item.Status.AtProvider.ID = &oldID
				item.Status.AtProvider.AdminUsername = &username
				item.Status.AtProvider.Credentials = []api.CredentialsObservation{{Username: &username}}
				if mode == "vault" {
					oldRevision = "vault:previous-revision"
					item.Status.AtProvider.Credentials[0].PasswordDetails = []api.PasswordDetailsObservation{{SecretID: &vaultSecretID, SecretVersion: &vaultSecretVersion}}
					item.Spec.ForProvider.Credentials[0].PasswordDetails = []api.PasswordDetailsParameters{{
						PasswordTypeSecretRef: selector, SecretID: &vaultSecretID, SecretVersion: &vaultSecretVersion,
					}}
				}
				item.Status.AtProvider.AppliedCredentialRevision = &oldRevision
				item.Spec.ForProvider.InstanceOcpuCount = &reduced
				meta.SetExternalName(item, "db")
				for range 2 {
					if _, err := newConnector().Connect(ctx, item); err == nil || !strings.Contains(err.Error(), "external name differs") {
						t.Fatalf("expected retarget rejection before observation, got %v", err)
					}
				}
			})
		}
	})

	t.Run("empty password details cannot trigger a reset", func(t *testing.T) {
		currentAdmin.Store("admin")
		item := obj.DeepCopy()
		item.UID = "empty-details"
		item.Spec.ForProvider.Credentials = nil
		c := newConnector()
		observe(t, c, item)
		item.Spec.ForProvider.Credentials = []api.CredentialsParameters{{Username: &username, PasswordDetails: []api.PasswordDetailsParameters{}}}
		item.Generation++
		before := resets.Load()
		e, _ := observe(t, c, item)
		if _, err := e.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "require new password details") || resets.Load() != before {
			t.Fatalf("empty details: error = %v, reset requests = %d", err, resets.Load()-before)
		}
	})

	t.Run("permission restored after Secret change and restart", func(t *testing.T) {
		currentAdmin.Store("admin")
		item := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Namespace: "default", UID: "denied"}}
		meta.SetExternalName(item, "db")
		item.Spec.ForProvider.Credentials = obj.Spec.ForProvider.Credentials
		before, accepted := resets.Load(), appliedResets.Load()
		e, _ := observe(t, newConnector(), item)
		deny := func(*http.Request) int { return http.StatusForbidden }
		resetResponseHook.Store(&deny)
		_, err := e.Update(ctx, item)
		resetResponseHook.Store(nil)
		if err == nil || !strings.Contains(err.Error(), "reset denied") || resets.Load() != before+1 || appliedResets.Load() != accepted {
			t.Fatalf("denied reset: %v, attempts = %d", err, resets.Load()-before)
		}
		rotate(t, "after-denial")
		e, obs := observe(t, newConnectorWithMeta(newClientMeta(t)), item)
		if obs.ResourceUpToDate {
			t.Fatal("unapplied Secret reported up to date")
		}
		if _, err := e.Update(ctx, item); err != nil || resets.Load() != before+2 || appliedResets.Load() != accepted+1 {
			t.Fatalf("restored permissions: %v, attempts = %d", err, resets.Load()-before)
		}
	})

	t.Run("cluster adoption uses explicit Secret namespace", func(t *testing.T) {
		currentAdmin.Store("admin")
		if err := cluster.AddToScheme(kubeScheme); err != nil {
			t.Fatal(err)
		}
		ref := xpv1.SecretReference{Name: secret.Name, Namespace: "database-admin"}
		other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: ref.Name, Namespace: ref.Namespace},
			Data: map[string][]byte{"password": []byte("cluster-password"), "type": []byte("PLAIN_TEXT")}}
		item := &cluster.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Name: "cluster-db", UID: "cluster-db"}}
		meta.SetExternalName(item, "db")
		k := fake.NewClientBuilder().WithScheme(kubeScheme).WithStatusSubresource(item).WithObjects(item, other, secret.DeepCopy()).Build()
		if err := k.Get(ctx, client.ObjectKeyFromObject(item), item); err != nil {
			t.Fatal(err)
		}
		c := newConnectorWithClient(k, clientMeta)
		observe(t, c, item)
		item.Spec.ForProvider.Credentials = []cluster.CredentialsParameters{{Username: &username, PasswordDetails: []cluster.PasswordDetailsParameters{{
			PasswordSecretRef:     &xpv1.SecretKeySelector{SecretReference: ref, Key: "password"},
			PasswordTypeSecretRef: xpv1.SecretKeySelector{SecretReference: ref, Key: "type"},
		}}}}
		item.Generation++
		if err := k.Update(ctx, item); err != nil {
			t.Fatal(err)
		}
		defer expectedPassword.Store(expectedPassword.Load())
		expectedPassword.Store("cluster-password")
		before := resets.Load()
		e, _ := observe(t, c, item)
		if _, err := e.Update(ctx, item); err != nil || resets.Load() != before+1 {
			t.Fatalf("cluster adoption: %v, attempts = %d", err, resets.Load()-before)
		}
		if err := k.Get(ctx, client.ObjectKeyFromObject(item), item); err != nil || item.GetPasswordResetAttempt() == "" {
			t.Fatalf("cluster reset record missing: %v", err)
		}
	})

	t.Run("invalid takeover waits for corrected Secret across restart", func(t *testing.T) {
		currentAdmin.Store("admin")
		item := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Name: "retry", Namespace: "default", UID: types.UID("retry")}}
		meta.SetExternalName(item, "db")
		item.Spec.ForProvider.Credentials = []api.CredentialsParameters{{Username: &username, PasswordDetails: []api.PasswordDetailsParameters{{PasswordSecretRef: &password, PasswordTypeSecretRef: kind}}}}
		c := newConnector()
		e, _ := observe(t, c, item)
		before := resets.Load()
		failReset.Store(true)
		_, err := e.Update(ctx, item)
		failReset.Store(false)
		if err == nil || resets.Load() != before+1 {
			t.Fatalf("failed reset: error = %v, attempts = %d", err, resets.Load()-before)
		}
		for _, client := range []*ujcontroller.TerraformPluginSDKConnector{c, newConnectorWithMeta(newClientMeta(t))} {
			e, observed := observe(t, client, item)
			_, err := e.Update(ctx, item)
			if observed.ResourceUpToDate || err == nil || !strings.Contains(err.Error(), "InvalidParameter") ||
				resets.Load() != before+1 || item.Status.AtProvider.AppliedCredentialRevision != nil {
				t.Fatalf("unchanged invalid credentials: error = %v, requests = %d", err, resets.Load()-before)
			}
		}
		rotate(t, "corrected-takeover")
		e, observation := observe(t, c, item)
		if observation.ResourceUpToDate {
			t.Fatalf("retry observation = %+v", observation)
		}
		if _, err := e.Update(ctx, item); err != nil || resets.Load() != before+2 {
			t.Fatalf("retry: error = %v, attempts = %d", err, resets.Load()-before)
		}
	})
	t.Run("cold import without credentials retains replacement guard", func(t *testing.T) {
		currentAdmin.Store("admin")
		detail := "new"
		item := &api.PsqlDbSystem{ObjectMeta: metav1.ObjectMeta{Name: "no-credentials", Namespace: "default", UID: types.UID("no-credentials")}}
		meta.SetExternalName(item, "db")
		item.Spec.ForProvider.InstancesDetails = []api.InstancesDetailsParameters{{DisplayName: &detail}}
		e, _ := observe(t, newConnector(), item)
		_, err := e.Update(ctx, item)
		if err == nil || !strings.Contains(err.Error(), "instances_details") {
			t.Fatalf("replacement guard error = %v", err)
		}
	})
	if patches.Load() != 0 {
		t.Fatalf("credential updates sent %d patch requests", patches.Load())
	}
	t.Run("native replica patch", func(t *testing.T) {
		resource := cfg.TerraformResource
		state := &tf.InstanceState{ID: "db", Attributes: map[string]string{"id": "db", "instance_count": "1"}}
		params := map[string]interface{}{"instance_count": 2, "patch_operations": []interface{}{map[string]interface{}{"operation": "INSERT", "selection": "/instances", "value": map[string]interface{}{"displayName": "replica"}}}}
		diff, err := schema.InternalMap(resource.Schema).Diff(ctx, state, tf.NewResourceConfigRaw(params), nil, clientMeta, false)
		if err != nil {
			t.Fatal(err)
		}
		data, err := schema.InternalMap(resource.Schema).Data(state, diff)
		if err != nil {
			t.Fatal(err)
		}
		diagnostics := resource.UpdateContext(ctx, data, clientMeta)
		if diagnostics.HasError() {
			t.Fatalf("replica patch failed: %v", diagnostics)
		}
		body, ok := patchBody.Load().(map[string]interface{})
		if !ok {
			t.Fatal("replica patch was not sent")
		}
		items, ok := body["items"].([]interface{})
		if !ok || len(items) != 1 {
			t.Fatalf("unexpected patch items: %v", body["items"])
		}
		item, ok := items[0].(map[string]interface{})
		if !ok || item["operation"] != "INSERT" || item["selection"] != "/instances" {
			t.Fatalf("replica patch changed: %v", items[0])
		}
		value, ok := item["value"].(map[string]interface{})
		if !ok || value["displayName"] != "replica" {
			t.Fatalf("replica patch value changed: %v", item["value"])
		}
	})

	t.Run("accepted without work ID waits for active database without resubmission", func(t *testing.T) {
		noWorkID.Store(true)
		defer noWorkID.Store(false)
		defer dbUpdating.Store(false)
		item := obj.DeepCopy()
		item.UID = "no-work-id"
		item.Status.AtProvider.AppliedCredentialRevision = nil
		before := resets.Load()
		for step := 0; step < 3; step++ {
			e, observation := observe(t, newConnectorWithMeta(newClientMeta(t)), item)
			if observation.ResourceUpToDate != (step == 2) {
				t.Fatalf("step %d: up to date = %v", step, observation.ResourceUpToDate)
			}
			if step == 2 {
				break
			}
			dbUpdating.Store(step == 0)
			_, err := e.Update(ctx, item)
			if step == 0 {
				if err == nil || !strings.Contains(err.Error(), "UPDATING") || item.Status.AtProvider.AppliedCredentialRevision != nil {
					t.Fatalf("expected a pending accepted reset, got %v", err)
				}
				dbUpdating.Store(false)
			} else if err != nil || item.Status.AtProvider.AppliedCredentialRevision == nil {
				t.Fatalf("failed to resume accepted reset: %v", err)
			}
			item = item.DeepCopy()
		}
		if resets.Load() != before+1 {
			t.Fatalf("sent %d resets for one accepted revision", resets.Load()-before)
		}
	})

	t.Run("restart after OCI accepts reset", func(t *testing.T) {
		// Staging returned 202 without a work ID for both the original request and the replay.
		noWorkID.Store(true)
		defer noWorkID.Store(false)
		staleSecret := secret.DeepCopy()
		rotate(t, "rotation-before-crash")

		persisted := obj.DeepCopy()
		first := persisted.DeepCopy()
		external, observation := observe(t, newConnector(), first)
		if observation.ResourceUpToDate {
			t.Fatalf("rotation before crash reports up to date = %t", observation.ResourceUpToDate)
		}
		attemptsBefore, appliedBefore := resets.Load(), appliedResets.Load()
		loseResetReceipt.Store(true)
		if _, err := external.Update(ctx, first); err == nil || !strings.Contains(err.Error(), "simulated crash before saving reset receipt") {
			t.Fatalf("expected a lost reset receipt, got %v", err)
		}
		if resets.Load() != attemptsBefore+1 || appliedResets.Load() != appliedBefore+1 {
			t.Fatal("OCI did not accept the first reset")
		}

		// A GitOps update replaces metadata and tries to clear status through the main resource.
		stored := &api.PsqlDbSystem{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(first), stored); err != nil {
			t.Fatal(err)
		}
		attempt := stored.GetPasswordResetAttempt()
		stored.SetPasswordResetAttempt("")
		meta.SetExternalName(stored, "db")
		stored.Annotations["gitops.example.com/revision"] = "old"
		if err := kube.Update(ctx, stored); err != nil {
			t.Fatal(err)
		}
		delete(stored.Annotations, "gitops.example.com/revision")
		if err := kube.Update(ctx, stored); err != nil {
			t.Fatal(err)
		}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(first), stored); err != nil || attempt == "" || stored.GetPasswordResetAttempt() != attempt {
			t.Fatalf("GitOps update changed the reset attempt in status: %v", err)
		}

		// A crash discards the tracker and status changes that have not reached Kubernetes.
		persisted.Generation++
		stale := psqlStaleSecretClient{Client: kube, secret: staleSecret}
		restarted := newConnectorWithClient(psqlruntime.LiveClient(stale, kube), newClientMeta(t))
		external, observation = observe(t, restarted, persisted)
		if observation.ResourceUpToDate || len(observation.ConnectionDetails) != 0 {
			t.Fatalf("restart accepted the unapplied status revision: up to date = %t", observation.ResourceUpToDate)
		}
		if _, err := external.Update(ctx, persisted); err != nil {
			t.Fatal(err)
		}
		if attempts, applied := resets.Load()-attemptsBefore, appliedResets.Load()-appliedBefore; attempts != 2 || applied != 1 {
			t.Fatalf("got %d reset requests and %d applied resets, want 2 requests and 1 applied reset", attempts, applied)
		}
		external, observation = observe(t, newConnector(), persisted)
		if !observation.ResourceUpToDate || resets.Load() != attemptsBefore+2 {
			t.Fatalf("observation after saving status reports up to date = %t", observation.ResourceUpToDate)
		}

		rotate(t, "next-rotation")
		external, observation = observe(t, newConnector(), persisted)
		if observation.ResourceUpToDate {
			t.Fatalf("next rotation reports up to date = %t", observation.ResourceUpToDate)
		}
		if _, err := external.Update(ctx, persisted); err != nil {
			t.Fatal(err)
		}
		if appliedResets.Load() != appliedBefore+2 {
			t.Fatal("a new Secret revision reused the previous reset token")
		}
	})

	t.Run("concurrent reset replies preserve the receipt", func(t *testing.T) {
		for _, tc := range []struct {
			name, wantFirstError string
			firstStatus          int
			acceptFirst          bool
		}{
			{name: "rejection before acceptance", firstStatus: http.StatusBadRequest, wantFirstError: "InvalidParameter"},
			{name: "invalidation before acceptance", firstStatus: http.StatusConflict, wantFirstError: "OCI invalidated its retry token"},
			{name: "acceptance before rejection", firstStatus: http.StatusBadRequest, acceptFirst: true},
			{name: "acceptance before invalidation", firstStatus: http.StatusConflict, acceptFirst: true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
				desired := "concurrent-" + strings.ReplaceAll(tc.name, " ", "-")
				rotate(t, desired)
				first, replay := obj.DeepCopy(), obj.DeepCopy()
				initial, observation := observe(t, newConnectorWithMeta(newClientMeta(t)), first)
				if observation.ResourceUpToDate {
					t.Fatalf("first reconcile reports up to date = %t", observation.ResourceUpToDate)
				}
				concurrent, observation := observe(t, newConnectorWithMeta(newClientMeta(t)), replay)
				if observation.ResourceUpToDate {
					t.Fatalf("concurrent reconcile reports up to date = %t", observation.ResourceUpToDate)
				}

				firstPost, replayPost := make(chan string, 1), make(chan string, 1)
				rejectFirst, acceptReplay := make(chan struct{}), make(chan struct{})
				var requests atomic.Int32
				hook := func(req *http.Request) int {
					tokens, release, status := replayPost, acceptReplay, http.StatusAccepted
					if requests.Add(1) == 1 {
						tokens, release, status = firstPost, rejectFirst, tc.firstStatus
					}
					select {
					case tokens <- req.Header.Get("opc-retry-token"):
					case <-req.Context().Done():
						return http.StatusBadRequest
					}
					select {
					case <-release:
						return status
					case <-req.Context().Done():
						return http.StatusBadRequest
					}
				}
				resetResponseHook.Store(&hook)
				defer resetResponseHook.Store(nil)
				firstDone, replayDone := make(chan error, 1), make(chan error, 1)
				appliedBefore := appliedResets.Load()
				go func() {
					_, err := initial.Update(ctx, first)
					firstDone <- err
				}()
				waitToken := func(tokens <-chan string) string {
					t.Helper()
					select {
					case token := <-tokens:
						return token
					case <-ctx.Done():
						t.Fatal("timed out waiting for the reset request")
						return ""
					}
				}
				token := waitToken(firstPost)
				go func() {
					_, err := concurrent.Update(ctx, replay)
					replayDone <- err
				}()
				if got := waitToken(replayPost); got != token {
					t.Fatal("concurrent reconciles sent different OCI retry tokens")
				}
				checkFirst := func() {
					t.Helper()
					close(rejectFirst)
					err := <-firstDone
					if tc.wantFirstError == "" {
						if err != nil {
							t.Fatalf("late invalidation lost the saved receipt: %v", err)
						}
					} else if err == nil || !strings.Contains(err.Error(), tc.wantFirstError) {
						t.Fatalf("expected the first reset request to fail with %q, got %v", tc.wantFirstError, err)
					}
				}
				if !tc.acceptFirst {
					checkFirst()
				}
				stored := &api.PsqlDbSystem{}
				if err := kube.Get(ctx, client.ObjectKeyFromObject(first), stored); err != nil {
					t.Fatal(err)
				}
				stored.SetLabels(map[string]string{"managed-by": "gitops"})
				if err := kube.Update(ctx, stored); err != nil {
					t.Fatal(err)
				}
				conflictOnReceipt.Store(true)
				defer conflictOnReceipt.Store(false)
				if tc.acceptFirst {
					resetWorkStatus.Store("IN_PROGRESS")
					defer resetWorkStatus.Store("SUCCEEDED")
				}
				close(acceptReplay)
				replayErr := <-replayDone
				if appliedResets.Load() != appliedBefore+1 {
					t.Fatal("OCI did not accept exactly one reset")
				}
				if tc.acceptFirst {
					if replayErr == nil || !strings.Contains(replayErr.Error(), "IN_PROGRESS") {
						t.Fatalf("expected the work receipt to be saved before the work finished, got %v", replayErr)
					}
					resetWorkStatus.Store("SUCCEEDED")
					checkFirst()
				} else if replayErr != nil {
					t.Fatal(replayErr)
				}
				if err := kube.Get(ctx, client.ObjectKeyFromObject(first), stored); err != nil {
					t.Fatal(err)
				}
				if attempt := stored.GetPasswordResetAttempt(); !strings.Contains(attempt, "SUCCEEDED") {
					t.Fatal("the accepted replay's receipt was lost")
				}
				if conflictOnReceipt.Load() {
					t.Fatal("the work receipt patch did not encounter the conflict")
				}
			})
		}
	})

	t.Run("pruned status prevents OCI reset", func(t *testing.T) {
		rotate(t, "rotation-with-old-crd")
		item := obj.DeepCopy()
		item.UID = types.UID("old-crd")
		external, observation := observe(t, newConnector(), item)
		if observation.ResourceUpToDate {
			t.Fatalf("old CRD reports up to date = %t", observation.ResourceUpToDate)
		}
		before := resets.Load()
		pruneResetStatus.Store(true)
		defer pruneResetStatus.Store(false)
		if _, err := external.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "Install the matching PsqlDbSystem CRD") || resets.Load() != before {
			t.Fatalf("got update error %v and %d reset requests with an unsaved attempt", err, resets.Load()-before)
		}
		stored := &api.PsqlDbSystem{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(item), stored); err != nil {
			t.Fatal(err)
		}
		if stored.GetCondition("PasswordResetRecorded").Status == corev1.ConditionTrue {
			t.Fatal("the old CRD left a record of a submission that never happened")
		}
		pruneResetStatus.Store(false)
		external, observation = observe(t, newConnectorWithMeta(newClientMeta(t)), item)
		if observation.ResourceUpToDate {
			t.Fatalf("upgraded CRD reports up to date = %t", observation.ResourceUpToDate)
		}
		if _, err := external.Update(ctx, item); err != nil || resets.Load() != before+1 {
			t.Fatalf("upgraded CRD did not resume the reset: %v", err)
		}
	})

	t.Run("older status writer cannot trigger another reset", func(t *testing.T) {
		rotate(t, "rotation-before-old-status-write")
		item := obj.DeepCopy()
		item.UID = types.UID("old-status-writer")
		external, observation := observe(t, newConnector(), item)
		if observation.ResourceUpToDate {
			t.Fatalf("pending rotation reports up to date = %t", observation.ResourceUpToDate)
		}
		before := resets.Load()
		loseResetReceipt.Store(true)
		if _, err := external.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "simulated crash before saving reset receipt") || resets.Load() != before+1 {
			t.Fatalf("expected OCI acceptance without a receipt, got %v", err)
		}
		stored := &api.PsqlDbSystem{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(item), stored); err != nil {
			t.Fatal(err)
		}
		if stored.GetCondition("PasswordResetRecorded").Status != corev1.ConditionTrue || stored.GetPasswordResetAttempt() == "" {
			t.Fatal("the reset did not save its attempt and condition before sending")
		}
		// Older typed clients preserve conditions and omit the field they do not know.
		stored.SetConditions(xpv1.ReconcileSuccess())
		stored.SetPasswordResetAttempt("")
		if err := kube.Status().Update(ctx, stored); err != nil {
			t.Fatal(err)
		}
		restarted := item.DeepCopy()
		external = connect(t, newConnectorWithMeta(newClientMeta(t)), restarted)
		observation, err := external.Observe(ctx, restarted)
		if err == nil || !strings.Contains(err.Error(), "previously recorded attempt is missing") ||
			observation.ResourceUpToDate || len(observation.ConnectionDetails) != 0 || resets.Load() != before+1 {
			t.Fatalf("lost status record was not held for verification: %v", err)
		}
	})

	t.Run("rollout pause blocks new requests and preserves a late receipt", func(t *testing.T) {
		rotate(t, "rotation-while-pausing")
		item := obj.DeepCopy()
		item.UID = types.UID("rollout-pause")
		external, _ := observe(t, newConnector(), item)
		setPaused := func(ctx context.Context, paused bool) error {
			stored := &api.PsqlDbSystem{}
			if err := kube.Get(ctx, client.ObjectKeyFromObject(item), stored); err != nil {
				return err
			}
			if paused {
				meta.AddAnnotations(stored, map[string]string{meta.AnnotationKeyReconciliationPaused: "true"})
			} else {
				delete(stored.Annotations, meta.AnnotationKeyReconciliationPaused)
			}
			return kube.Update(ctx, stored)
		}
		before := resets.Load()
		if err := setPaused(ctx, true); err != nil {
			t.Fatal(err)
		}
		if _, err := external.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "managed resource is paused") || resets.Load() != before {
			t.Fatalf("the prepared reconcile was not stopped by the rollout pause: %v", err)
		}
		if err := setPaused(ctx, false); err != nil {
			t.Fatal(err)
		}
		hook := func(req *http.Request) int {
			if err := setPaused(req.Context(), true); err != nil {
				t.Error(err)
			}
			return http.StatusAccepted
		}
		resetResponseHook.Store(&hook)
		defer resetResponseHook.Store(nil)
		if _, err := external.Update(ctx, item); err == nil || !strings.Contains(err.Error(), "managed resource is paused") || resets.Load() != before+1 {
			t.Fatalf("the paused reconcile did not receive the accepted reset: %v", err)
		}
		resetResponseHook.Store(nil)
		stored := &api.PsqlDbSystem{}
		if err := kube.Get(ctx, client.ObjectKeyFromObject(item), stored); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stored.GetPasswordResetAttempt(), `"work":"reset-work"`) {
			t.Fatal("pausing discarded the request ID returned by OCI")
		}
		if err := setPaused(ctx, false); err != nil {
			t.Fatal(err)
		}
		restarted := item.DeepCopy()
		external, _ = observe(t, newConnectorWithMeta(newClientMeta(t)), restarted)
		if _, err := external.Update(ctx, restarted); err != nil || resets.Load() != before+1 {
			t.Fatalf("resuming the recorded reset sent a second request: %v", err)
		}
	})

	t.Run("resume or pause when a reset cannot be replayed", func(t *testing.T) {
		for _, tc := range []struct {
			name, workStatus, wantError      string
			expire, invalidate, reject, deny bool
		}{
			{name: "expired token without work request", expire: true, wantError: "retry window ended"},
			{name: "invalidated token", invalidate: true, wantError: "OCI invalidated its retry token"},
			{name: "permission denied on replay", deny: true, wantError: "reset denied"},
			{name: "validation failure on replay", reject: true, wantError: "rejected a replay with InvalidParameter"},
			{name: "known work after token expiry", expire: true, workStatus: "SUCCEEDED"},
			{name: "failed reset work", workStatus: "FAILED", wantError: "ended with status FAILED"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				defer resetWorkStatus.Store("SUCCEEDED")
				defer invalidateReset.Store(false)
				password := "rotation-for-" + strings.ReplaceAll(tc.name, " ", "-")
				rotate(t, password)
				persisted := obj.DeepCopy()
				persisted.UID = types.UID(strings.ReplaceAll(tc.name, " ", "-"))
				persisted.Name = string(persisted.UID)
				first := persisted.DeepCopy()
				external, observation := observe(t, newConnector(), first)
				if observation.ResourceUpToDate {
					t.Fatalf("new rotation reports up to date = %t", observation.ResourceUpToDate)
				}
				postsBefore, updatesBefore := resets.Load(), updates.Load()
				if tc.workStatus == "" {
					loseResetReceipt.Store(true)
				} else {
					resetWorkStatus.Store("IN_PROGRESS")
				}
				if _, err := external.Update(ctx, first); err == nil || resets.Load() != postsBefore+1 || updates.Load() != updatesBefore {
					t.Fatalf("unconfirmed reset allowed the database update: %v", err)
				}
				if tc.expire {
					stored := &api.PsqlDbSystem{}
					if err := kube.Get(ctx, client.ObjectKeyFromObject(persisted), stored); err != nil {
						t.Fatal(err)
					}
					var attempt map[string]any
					if err := json.Unmarshal([]byte(stored.GetPasswordResetAttempt()), &attempt); err != nil {
						t.Fatal(err)
					}
					attempt["started"] = time.Now().Add(-25 * time.Hour).UTC()
					encoded, err := json.Marshal(attempt)
					if err != nil {
						t.Fatal(err)
					}
					stored.SetPasswordResetAttempt(string(encoded))
					if err := kube.Status().Update(ctx, stored); err != nil {
						t.Fatal(err)
					}
				}
				if tc.workStatus != "" {
					resetWorkStatus.Store(tc.workStatus)
				}
				invalidateReset.Store(tc.invalidate)
				failReset.Store(tc.reject)
				defer failReset.Store(false)

				retry := func() error {
					t.Helper()
					external, observation := observe(t, newConnectorWithMeta(newClientMeta(t)), persisted)
					if observation.ResourceUpToDate || len(observation.ConnectionDetails) != 0 {
						t.Fatalf("unconfirmed reset reports up to date = %t", observation.ResourceUpToDate)
					}
					_, err := external.Update(ctx, persisted)
					return err
				}
				wantPosts := postsBefore + 1
				if tc.deny {
					deny := func(*http.Request) int { return http.StatusForbidden }
					resetResponseHook.Store(&deny)
					defer resetResponseHook.Store(nil)
				}
				if tc.invalidate || tc.reject || tc.deny {
					wantPosts++
				}
				err := retry()
				if tc.wantError == "" {
					if err != nil || updates.Load() != updatesBefore {
						t.Fatalf("verified reset did not resume the database update: %v", err)
					}
				} else {
					if err == nil || !strings.Contains(err.Error(), tc.wantError) || updates.Load() != updatesBefore {
						t.Fatalf("expected reset to stay pending with %q, got %v", tc.wantError, err)
					}
					invalidateReset.Store(false)
					failReset.Store(false)
					if err := retry(); err == nil || !strings.Contains(err.Error(), tc.wantError) {
						t.Fatalf("second restart did not preserve reset outcome: %v", err)
					}
				}
				if tc.deny {
					wantPosts++
					resetResponseHook.Store(nil)
				}
				if tc.reject || tc.deny {
					rotate(t, "changed-after-ambiguous-replay")
					if err := retry(); err == nil || !strings.Contains(err.Error(), "unconfirmed reset") {
						t.Fatalf("new credentials bypassed ambiguous replay: %v", err)
					}
				}
				if resets.Load() != wantPosts {
					t.Fatalf("got %d reset requests, want %d", resets.Load()-postsBefore, wantPosts-postsBefore)
				}
			})
		}
	})

	for _, tc := range []struct {
		name   string
		params map[string]interface{}
	}{
		{"count without patch", map[string]interface{}{"instance_count": 2}},
		{"count with carried empty patch", map[string]interface{}{"instance_count": 2, "patch_operations": []interface{}{}}},
		{"patch without count change", map[string]interface{}{"instance_count": 1, "patch_operations": []interface{}{map[string]interface{}{"operation": "REMOVE", "selection": "/instances/replica"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resource := cfg.TerraformResource
			state := &tf.InstanceState{ID: "db", Attributes: map[string]string{"id": "db", "instance_count": "1"}}
			if tc.name == "count with carried empty patch" {
				state.Attributes["patch_operations.#"] = "0"
			}
			diff, err := schema.InternalMap(resource.Schema).Diff(ctx, state, tf.NewResourceConfigRaw(tc.params), nil, clientMeta, false)
			if err != nil {
				t.Fatal(err)
			}
			data, err := schema.InternalMap(resource.Schema).Data(state, diff)
			if err != nil {
				t.Fatal(err)
			}
			before := patches.Load()
			diagnostics := resource.UpdateContext(ctx, data, clientMeta)
			if !diagnostics.HasError() || !strings.Contains(fmt.Sprint(diagnostics), "instance count") || patches.Load() != before {
				t.Fatalf("expected count validation without a patch, got %v", diagnostics)
			}
		})
	}
}
