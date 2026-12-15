/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"github.com/crossplane/crossplane-runtime/v2/pkg/meta"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	ujconfig "github.com/crossplane/upjet/v2/pkg/config"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/resource"
	"github.com/hashicorp/terraform-plugin-sdk/v2/diag"
	"github.com/hashicorp/terraform-plugin-sdk/v2/helper/schema"
	sdkterraform "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	cluster "github.com/oracle/provider-oci/apis/cluster/distributeddatabase/v1alpha1"
	namespaced "github.com/oracle/provider-oci/apis/namespaced/distributeddatabase/v1alpha1"
	namespacedv1beta1 "github.com/oracle/provider-oci/apis/namespaced/v1beta1"
	ociprovider "github.com/oracle/terraform-provider-oci/oci"
	"github.com/prometheus/client_golang/prometheus/testutil"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	fakeclient "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

type typedManaged struct {
	fake.Managed
	tfType string
}

type providerConfigGetCountingClient struct {
	client.Client
	gets atomic.Int32
}

func (c *providerConfigGetCountingClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*namespacedv1beta1.ProviderConfig); ok {
		c.gets.Add(1)
	}
	return c.Client.Get(ctx, key, obj, opts...)
}

func (m *typedManaged) GetTerraformResourceType() string {
	return m.tfType
}

func TestShouldConfigureSDKv2Provider(t *testing.T) {
	tests := map[string]struct {
		options setupOptions
		mg      *typedManaged
		want    bool
	}{
		"default skips SDKv2 provider setup": {
			options: setupOptions{},
			mg:      &typedManaged{tfType: "oci_budget_budget"},
			want:    false,
		},
		"predicate match enables SDKv2 provider setup": {
			options: setupOptions{isSDKv2Resource: func(name string) bool {
				return name == "oci_budget_budget"
			}},
			mg:   &typedManaged{tfType: "oci_budget_budget"},
			want: true,
		},
		"predicate miss skips SDKv2 provider setup": {
			options: setupOptions{isSDKv2Resource: func(name string) bool {
				return name == "oci_budget_budget"
			}},
			mg:   &typedManaged{tfType: "oci_objectstorage_bucket"},
			want: false,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			got := tc.options.shouldConfigureSDKv2Provider(tc.mg)
			if got != tc.want {
				t.Fatalf("shouldConfigureSDKv2Provider() = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestShouldConfigureSDKv2ProviderSkipsUnknownResourceType(t *testing.T) {
	options := setupOptions{isSDKv2Resource: func(string) bool {
		return true
	}}
	if options.shouldConfigureSDKv2Provider(&fake.Managed{}) {
		t.Fatal("shouldConfigureSDKv2Provider() = true, want false for managed resource without Terraform resource type")
	}
}

func TestSetupOptionsProviderMetaCacheSize(t *testing.T) {
	tests := map[string]struct {
		opts []SetupOption
		want int
	}{
		"default": {
			want: defaultProviderMetaCacheSize,
		},
		"custom": {
			opts: []SetupOption{WithProviderMetaCacheSize(7)},
			want: 7,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if got := newSetupOptions(tc.opts...).providerMetaCacheSize; got != tc.want {
				t.Fatalf("providerMetaCacheSize = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestResolveProviderConfigReturnsSpecAndIdentityFromOneFetch(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := namespacedv1beta1.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	pc := &namespacedv1beta1.ProviderConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "testing",
			UID:       types.UID("provider-config-uid"),
		},
		Spec: namespacedv1beta1.ProviderConfigSpec{
			Credentials: namespacedv1beta1.ProviderCredentials{Source: xpv1.CredentialsSourceInjectedIdentity},
		},
	}
	kube := &providerConfigGetCountingClient{Client: fakeclient.NewClientBuilder().WithScheme(scheme).WithObjects(pc).Build()}
	mg := &fake.ModernManaged{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "managed",
			Namespace: "testing",
			UID:       types.UID("managed-uid"),
		},
		TypedProviderConfigReferencer: fake.TypedProviderConfigReferencer{Ref: &xpv1.ProviderConfigReference{
			Name: "default",
			Kind: namespacedv1beta1.ProviderConfigKind,
		}},
	}

	resolved, err := resolveProviderConfig(t.Context(), kube, mg)
	if err != nil {
		t.Fatalf("resolveProviderConfig() error: %v", err)
	}
	if resolved.uid != "provider-config-uid" {
		t.Fatalf("resolved UID = %q, want provider-config-uid", resolved.uid)
	}
	if resolved.spec == nil || resolved.spec.Credentials.Source != xpv1.CredentialsSourceInjectedIdentity {
		t.Fatalf("resolved spec = %#v, want injected identity credentials", resolved.spec)
	}
	if got := kube.gets.Load(); got != 1 {
		t.Fatalf("ProviderConfig GET count = %d, want 1", got)
	}
}

func TestNewProviderMetaCacheUsesMinimumSize(t *testing.T) {
	for _, size := range []int{-1, 0} {
		t.Run(fmt.Sprintf("size_%d", size), func(t *testing.T) {
			if got := newProviderMetaCache(size).maxEntries; got != 1 {
				t.Fatalf("maxEntries = %d, want 1", got)
			}
		})
	}
}

func TestProviderConfigurationFromCredentialsIncludesOnlyNoForkSafeKeys(t *testing.T) {
	creds := map[string]string{
		"tenancy_ocid":         "tenancy",
		"user_ocid":            "user",
		"private_key":          "key",
		"private_key_password": "password",
		"private_key_path":     "path",
		"fingerprint":          "fingerprint",
		"region":               "us-ashburn-1",
		"auth":                 "api_key",
		"config_file_profile":  "DEFAULT",
		"disable_auto_retries": "true",
	}

	cfg := providerConfigurationFromCredentials(creds)
	wantKeys := map[string]string{
		"tenancy_ocid":         "tenancy",
		"user_ocid":            "user",
		"private_key":          "key",
		"private_key_password": "password",
		"private_key_path":     "path",
		"fingerprint":          "fingerprint",
		"region":               "us-ashburn-1",
		"auth":                 "api_key",
		"config_file_profile":  "DEFAULT",
	}

	if len(cfg) != len(wantKeys) {
		t.Fatalf("providerConfigurationFromCredentials() returned %d keys, want %d: %v", len(cfg), len(wantKeys), cfg)
	}
	for key, want := range wantKeys {
		if got := cfg[key]; got != want {
			t.Fatalf("providerConfigurationFromCredentials()[%q] = %v, want %q", key, got, want)
		}
	}

	unsafeProviderGlobalKeys := []string{
		"disable_auto_retries",
		"retry_duration_seconds",
		"retries_config_file",
		"ignore_defined_tags",
		"realm_specific_service_endpoint_template_enabled",
		"dual_stack_endpoint_enabled",
	}
	for _, key := range unsafeProviderGlobalKeys {
		if _, ok := cfg[key]; ok {
			t.Fatalf("providerConfigurationFromCredentials() included unsafe no-fork provider-global key %q", key)
		}
	}
}

func TestProviderConfigurationFromCredentialsSupportsAuthenticationModes(t *testing.T) {
	tests := map[string]map[string]string{
		"encrypted API key": {
			credentialKeyTenancyOCID:        "ocid1.tenancy.oc1..example",
			credentialKeyUserOCID:           "ocid1.user.oc1..example",
			credentialKeyPrivateKey:         "encrypted-key",
			credentialKeyPrivateKeyPassword: "password",
			credentialKeyFingerprint:        "fingerprint",
			credentialKeyAuth:               "api_key",
			credentialKeyRegion:             "us-ashburn-1",
		},
		"workload identity federation": {
			credentialKeyTenancyOCID:                     "ocid1.tenancy.oc1..example",
			credentialKeyAuth:                            "WorkloadIdentityFederation",
			credentialKeyRegion:                          "us-ashburn-1",
			credentialKeyWorkloadIdentityTokenPath:       "/var/run/secrets/tokens/oci",
			credentialKeyTokenExchangeDomainURL:          "https://idcs.example.com",
			credentialKeyTokenExchangeAuth:               "OAuthClientCredentials",
			credentialKeyTokenExchangeClientID:           "client-id",
			credentialKeyTokenExchangeClientSecret:       "client-secret",
			credentialKeyTokenExchangeRequestedTokenType: "urn:oci:token-type:oci-rpst",
			credentialKeyTokenExchangeSubjectTokenType:   "jwt",
			credentialKeyTokenExchangeResourceType:       "k8sworkload",
			credentialKeyTokenExchangeRPSTExpiration:     "3600",
			credentialKeyTokenExchangePublicKey:          "public-key",
		},
		"instance principal": {
			credentialKeyTenancyOCID: "ocid1.tenancy.oc1..example",
			credentialKeyAuth:        "InstancePrincipal",
			credentialKeyRegion:      "us-ashburn-1",
		},
		"OKE workload identity": {
			credentialKeyTenancyOCID: "ocid1.tenancy.oc1..example",
			credentialKeyAuth:        "OKEWorkloadIdentity",
			credentialKeyRegion:      "us-ashburn-1",
		},
	}

	for name, creds := range tests {
		t.Run(name, func(t *testing.T) {
			cfg := providerConfigurationFromCredentials(creds)
			if len(cfg) != len(creds) {
				t.Fatalf("configuration contains %d keys, want %d: %v", len(cfg), len(creds), cfg)
			}
			for key, want := range creds {
				if got, ok := cfg[key]; !ok || got != want {
					t.Fatalf("configuration[%q] = %v, %t, want %q, true", key, got, ok, want)
				}
			}
			if _, ok := cfg[credentialKeyTokenExchangeAuth]; name != "workload identity federation" && ok {
				t.Fatalf("configuration unexpectedly includes %q", credentialKeyTokenExchangeAuth)
			}
		})
	}
}

func TestProviderConfigurationHash(t *testing.T) {
	base := map[string]any{
		"region":       "us-ashburn-1",
		"tenancy_ocid": "tenancy-a",
	}
	reordered := map[string]any{
		"tenancy_ocid": "tenancy-a",
		"region":       "us-ashburn-1",
	}
	rotated := map[string]any{
		"region":       "us-ashburn-1",
		"tenancy_ocid": "tenancy-b",
	}

	baseHash, err := providerConfigurationHash(base)
	if err != nil {
		t.Fatalf("providerConfigurationHash(base) error: %v", err)
	}
	reorderedHash, err := providerConfigurationHash(reordered)
	if err != nil {
		t.Fatalf("providerConfigurationHash(reordered) error: %v", err)
	}
	rotatedHash, err := providerConfigurationHash(rotated)
	if err != nil {
		t.Fatalf("providerConfigurationHash(rotated) error: %v", err)
	}

	if baseHash != reorderedHash {
		t.Fatalf("providerConfigurationHash() changed with map order: %q != %q", baseHash, reorderedHash)
	}
	if baseHash == rotatedHash {
		t.Fatal("providerConfigurationHash() did not change after provider configuration changed")
	}
}

// clearFileCredentialEnvironment prevents ambient inline credentials and profile
// selections from overriding the explicit file-backed configuration under test.
// t.Setenv restores the environment, so callers must not run in parallel.
func clearFileCredentialEnvironment(t *testing.T) {
	t.Helper()
	for _, name := range []string{
		"TF_VAR_auth",
		"OCI_AUTH",
		"TF_VAR_private_key",
		"OCI_PRIVATE_KEY",
		"TF_VAR_private_key_path",
		"OCI_PRIVATE_KEY_PATH",
		"TF_VAR_config_file_profile",
		"OCI_CONFIG_FILE_PROFILE",
		"OCI_CONFIG_FILE",
	} {
		t.Setenv(name, "")
	}
}

func TestInProcessProviderConfigurationHashChangesWhenPrivateKeyFileRotates(t *testing.T) {
	clearFileCredentialEnvironment(t)
	keyPath := filepath.Join(t.TempDir(), "oci_api_key.pem")
	if err := os.WriteFile(keyPath, []byte("first-key"), 0o600); err != nil {
		t.Fatalf("cannot write first test key: %v", err)
	}
	cfg := map[string]any{
		credentialKeyAuth:           "ApiKey",
		credentialKeyTenancyOCID:    "tenancy",
		credentialKeyUserOCID:       "user",
		credentialKeyFingerprint:    "fingerprint",
		credentialKeyRegion:         "us-ashburn-1",
		credentialKeyPrivateKeyPath: keyPath,
	}

	first, _, err := inProcessProviderConfigurationHashes(cfg)
	if err != nil {
		t.Fatalf("first inProcessProviderConfigurationHash() error: %v", err)
	}
	if err := os.WriteFile(keyPath, []byte("second-key"), 0o600); err != nil {
		t.Fatalf("cannot rotate test key: %v", err)
	}
	second, _, err := inProcessProviderConfigurationHashes(cfg)
	if err != nil {
		t.Fatalf("second inProcessProviderConfigurationHash() error: %v", err)
	}
	if first == second {
		t.Fatal("in-process provider configuration hash did not change after replacing private key file contents")
	}
}

func TestInProcessProviderConfigurationHashReportsUnreadableCredentialFile(t *testing.T) {
	clearFileCredentialEnvironment(t)
	cfg := map[string]any{
		credentialKeyAuth:           "ApiKey",
		credentialKeyTenancyOCID:    "tenancy",
		credentialKeyUserOCID:       "user",
		credentialKeyFingerprint:    "fingerprint",
		credentialKeyRegion:         "us-ashburn-1",
		credentialKeyPrivateKeyPath: filepath.Join(t.TempDir(), "missing.pem"),
	}

	_, _, err := inProcessProviderConfigurationHashes(cfg)
	if err == nil || !strings.Contains(err.Error(), "cannot fingerprint OCI file-backed credentials") {
		t.Fatalf("inProcessProviderConfigurationHash() error = %v, want credential-file error", err)
	}
}

func TestProviderMetaCacheReconfiguresAfterPrivateKeyFileRotation(t *testing.T) {
	clearFileCredentialEnvironment(t)
	keyPath := filepath.Join(t.TempDir(), "oci_api_key.pem")
	if err := os.WriteFile(keyPath, []byte("first-key"), 0o600); err != nil {
		t.Fatalf("cannot write first test key: %v", err)
	}
	cfg := map[string]any{
		credentialKeyAuth:           "ApiKey",
		credentialKeyTenancyOCID:    "tenancy",
		credentialKeyUserOCID:       "user",
		credentialKeyFingerprint:    "fingerprint",
		credentialKeyRegion:         "us-ashburn-1",
		credentialKeyPrivateKeyPath: keyPath,
	}
	cache := newProviderMetaCache(1)
	var creates atomic.Int32

	firstHash, _, err := inProcessProviderConfigurationHashes(cfg)
	if err != nil {
		t.Fatalf("first configuration hash error: %v", err)
	}
	first, err := cache.getOrCreate(t.Context(), "provider-config-uid", firstHash, func() (any, error) {
		return creates.Add(1), nil
	})
	if err != nil {
		t.Fatalf("first provider metadata creation error: %v", err)
	}

	if err := os.WriteFile(keyPath, []byte("second-key"), 0o600); err != nil {
		t.Fatalf("cannot rotate test key: %v", err)
	}
	secondHash, _, err := inProcessProviderConfigurationHashes(cfg)
	if err != nil {
		t.Fatalf("second configuration hash error: %v", err)
	}
	second, err := cache.getOrCreate(t.Context(), "provider-config-uid", secondHash, func() (any, error) {
		return creates.Add(1), nil
	})
	if err != nil {
		t.Fatalf("second provider metadata creation error: %v", err)
	}

	if first == second {
		t.Fatalf("cache reused metadata after private-key rotation: %v", first)
	}
	if got := creates.Load(); got != 2 {
		t.Fatalf("provider metadata creation count = %d, want 2", got)
	}
}

func TestProviderMetaCacheSeparatesRecoveryMode(t *testing.T) {
	clearFileCredentialEnvironment(t)
	cfg := testAPIKeyConfiguration(t)
	cache := newProviderMetaCache(2)
	const uid = "one-provider-config"
	binding := &databaseIdentity{}
	recoveryCtx := context.WithValue(context.WithValue(t.Context(), databaseSetupContextKey{}, true), databaseConfigBindingKey{}, binding)
	get := func(ctx context.Context) any {
		t.Helper()
		meta, err := cache.getOrConfigureProviderMeta(ctx, uid, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return meta
	}
	regular, recovery := get(t.Context()), get(recoveryCtx)
	if regular == recovery || get(t.Context()) != regular || get(recoveryCtx) != recovery {
		t.Fatal("alternating controllers did not reuse their own OCI clients")
	}
	hash, _, err := inProcessProviderConfigurationHashes(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if binding.configUID != uid || binding.configHash != hash+"/database-checkpoint" {
		t.Fatal("recovery identity changed for existing receipts")
	}
	cfg[credentialKeyRegion] = "us-phoenix-1"
	if get(recoveryCtx) == recovery || get(t.Context()) == regular {
		t.Fatal("configuration change reused old metadata")
	}
}

// A configured OCI client is rebuilt when any profile changes. A pending
// database receipt must still match the active profile after a process restart.
func TestDatabaseRecoveryAfterUnrelatedProfileEdit(t *testing.T) {
	clearFileCredentialEnvironment(t)
	dir := t.TempDir()
	t.Setenv("TF_HOME_OVERRIDE", dir)
	cfg := testAPIKeyConfiguration(t)
	keyPath := filepath.Join(dir, "api-key.pem")
	if err := os.WriteFile(keyPath, []byte(cfg[credentialKeyPrivateKey].(string)), 0o600); err != nil {
		t.Fatal(err)
	}
	active := fmt.Sprintf("[DEFAULT]\nuser=%s\ntenancy=%s\nfingerprint=%s\nregion=%s\nkey_file=%s\n",
		cfg[credentialKeyUserOCID], cfg[credentialKeyTenancyOCID], cfg[credentialKeyFingerprint], cfg[credentialKeyRegion], keyPath)
	profilePath := os.Getenv("OCI_CONFIG_FILE")
	writeProfile := func(otherRegion string) {
		t.Helper()
		if err := os.WriteFile(profilePath, []byte(active+"\n[OTHER]\nregion="+otherRegion+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg = map[string]any{credentialKeyAuth: "ApiKey", credentialKeyConfigFileProfile: "DEFAULT"}
	c, tr, _ := databaseRecoveryFixture(t, true)
	resolve := func() databaseIdentity {
		t.Helper()
		var id databaseIdentity
		ctx := context.WithValue(context.WithValue(t.Context(), databaseSetupContextKey{}, true), databaseConfigBindingKey{}, &id)
		provider, err := newProviderMetaCache(1).getOrConfigureProviderMeta(ctx, "test-config-uid", cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := id.resolve(ctx, provider, tr.GetTerraformResourceType()); err != nil {
			t.Fatal(err)
		}
		return id
	}
	writeProfile("eu-frankfurt-1")
	before := resolve()
	op := &databaseOperation{connector: c, resource: tr, binding: before}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	checkpoint := &databaseCheckpoint{ExternalName: "test-action", Observation: map[string]any{"work_request_id": "accepted-work", "action_pending": true}}
	op.journal.Requests = []*databaseRequest{{Status: http.StatusAccepted, WorkRequest: "accepted-work", Checkpoint: checkpoint}}
	if err := op.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeProfile("us-phoenix-1")
	after := resolve()
	if before.configHash == after.configHash {
		t.Fatal("the unrelated profile edit did not invalidate the client cache")
	}
	restarted := &databaseOperation{connector: c, resource: tr, binding: after}
	if err := restarted.readJournal(t.Context()); err != nil {
		t.Fatalf("cannot recover accepted work after editing an unrelated profile: %v", err)
	}
	if err := restarted.restore(tr); err != nil {
		t.Fatal(err)
	}
	obs, err := tr.GetObservation()
	if err != nil || obs["work_request_id"] != "accepted-work" || obs["action_pending"] != true {
		t.Fatalf("lost accepted work request: %v, %v", obs, err)
	}
	legacy := before.digest(before.configHash)
	if !before.matches(legacy) || after.matches(legacy) {
		t.Fatal("older receipts must match their original full identity")
	}
	// Even if a profile continues to advertise the old fingerprint, a different
	// effective key must still be fenced before the controller can resume.
	replacement := testAPIKeyConfiguration(t)
	t.Setenv("OCI_CONFIG_FILE", profilePath)
	if err := os.WriteFile(keyPath, []byte(replacement[credentialKeyPrivateKey].(string)), 0o600); err != nil {
		t.Fatal(err)
	}
	restarted.binding = resolve()
	if err := restarted.readJournal(t.Context()); !errors.Is(err, errDatabaseRecoveryIdentity) {
		t.Fatalf("replaced signing key: got %v, want identity mismatch", err)
	}
}

func TestProviderMetaCacheReusesUnchangedConfiguration(t *testing.T) {
	cache := newProviderMetaCache(2)
	var creates atomic.Int32
	create := func() (any, error) {
		return creates.Add(1), nil
	}

	first, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", create)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", create)
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("cache returned different metadata: %v != %v", first, second)
	}
	if got := creates.Load(); got != 1 {
		t.Fatalf("provider creation count = %d, want 1", got)
	}
}

func TestProviderMetaCacheReplacesChangedConfiguration(t *testing.T) {
	cache := newProviderMetaCache(2)
	var creates atomic.Int32
	create := func() (any, error) {
		return creates.Add(1), nil
	}

	first, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", create)
	if err != nil {
		t.Fatal(err)
	}
	second, err := cache.getOrCreate(t.Context(), "uid-a", "hash-b", create)
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatalf("cache reused metadata after configuration change: %v", first)
	}
	if len(cache.entries) != 1 {
		t.Fatalf("cache entry count = %d, want 1", len(cache.entries))
	}
}

func TestProviderMetaCachePreservesPreviousEntryWhenCreationFails(t *testing.T) {
	cache := newProviderMetaCache(2)
	want := new(int)
	if _, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", func() (any, error) {
		return want, nil
	}); err != nil {
		t.Fatal(err)
	}

	wantErr := errors.New("configure failed")
	if _, err := cache.getOrCreate(t.Context(), "uid-a", "hash-b", func() (any, error) {
		return nil, wantErr
	}); !errors.Is(err, wantErr) {
		t.Fatalf("getOrCreate() error = %v, want %v", err, wantErr)
	}
	entry := cache.entries["uid-a"]
	if entry.configHash != "hash-a" || entry.meta != want {
		t.Fatalf("previous entry changed after failed creation: %#v", entry)
	}
}

func TestProviderMetaCacheRecoversFromInitializationPanic(t *testing.T) {
	cache := newProviderMetaCache(1)
	_, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", func() (any, error) {
		panic("constructor panic")
	})
	if err == nil || !strings.Contains(err.Error(), "provider metadata initialization panicked: constructor panic") {
		t.Fatalf("getOrCreate() error = %v, want recovered initialization panic", err)
	}
	if len(cache.inflight) != 0 {
		t.Fatalf("inflight call count = %d, want 0", len(cache.inflight))
	}

	meta, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", func() (any, error) {
		return "recovered", nil
	})
	if err != nil {
		t.Fatalf("retry after panic failed: %v", err)
	}
	if meta != "recovered" {
		t.Fatalf("retry metadata = %v, want recovered", meta)
	}
}

func TestProviderMetaCacheDoesNotShareFailureAcrossConfigurationChanges(t *testing.T) {
	cache := newProviderMetaCache(1)
	started := make(chan struct{})
	release := make(chan struct{})
	oldErr := errors.New("old configuration failed")
	oldDone := make(chan error, 1)
	go func() {
		_, err := cache.getOrCreate(t.Context(), "uid-a", "hash-old", func() (any, error) {
			close(started)
			<-release
			return nil, oldErr
		})
		oldDone <- err
	}()
	<-started

	newStarted := make(chan struct{})
	newDone := make(chan struct {
		meta any
		err  error
	}, 1)
	go func() {
		meta, err := cache.getOrCreate(t.Context(), "uid-a", "hash-new", func() (any, error) {
			close(newStarted)
			return "new metadata", nil
		})
		newDone <- struct {
			meta any
			err  error
		}{meta: meta, err: err}
	}()

	deadline := time.Now().Add(time.Second)
	for testutil.ToFloat64(cache.metrics.waiting) != 1 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if got := testutil.ToFloat64(cache.metrics.waiting); got != 1 {
		t.Fatalf("waiting calls = %v, want 1", got)
	}
	select {
	case <-newStarted:
		t.Fatal("new configuration initialized before the prior call completed")
	default:
	}
	close(release)
	if err := <-oldDone; !errors.Is(err, oldErr) {
		t.Fatalf("old configuration error = %v, want %v", err, oldErr)
	}
	result := <-newDone
	if result.err != nil {
		t.Fatalf("new configuration inherited old error: %v", result.err)
	}
	if result.meta != "new metadata" {
		t.Fatalf("new configuration metadata = %v, want new metadata", result.meta)
	}
	if entry := cache.entries["uid-a"]; entry == nil || entry.configHash != "hash-new" || entry.meta != "new metadata" {
		t.Fatalf("cache entry = %#v, want new configuration metadata", entry)
	}
}

func TestProviderMetaCacheEvictsLeastRecentlyUsedEntry(t *testing.T) {
	cache := newProviderMetaCache(2)
	create := func(value string) func() (any, error) {
		return func() (any, error) { return value, nil }
	}

	if _, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", create("a")); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.getOrCreate(t.Context(), "uid-b", "hash-b", create("b")); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", create("unused")); err != nil {
		t.Fatal(err)
	}
	if _, err := cache.getOrCreate(t.Context(), "uid-c", "hash-c", create("c")); err != nil {
		t.Fatal(err)
	}

	if _, ok := cache.entries["uid-b"]; ok {
		t.Fatal("least recently used entry uid-b was not evicted")
	}
	if len(cache.entries) != 2 {
		t.Fatalf("cache entry count = %d, want 2", len(cache.entries))
	}
}

func TestProviderMetaCacheCoalescesConcurrentCreation(t *testing.T) {
	cache := newProviderMetaCache(2)
	var creates atomic.Int32
	create := func() (any, error) {
		return creates.Add(1), nil
	}

	const callers = 16
	var wg sync.WaitGroup
	results := make(chan any, callers)
	for range callers {
		wg.Go(func() {
			meta, err := cache.getOrCreate(t.Context(), "uid-a", "hash-a", create)
			if err != nil {
				t.Errorf("getOrCreate() error: %v", err)
				return
			}
			results <- meta
		})
	}
	wg.Wait()
	close(results)

	for meta := range results {
		if meta != int32(1) {
			t.Fatalf("cache metadata = %v, want 1", meta)
		}
	}
	if got := creates.Load(); got != 1 {
		t.Fatalf("provider creation count = %d, want 1", got)
	}
}

func TestProviderMetaCacheConstructsDifferentProviderConfigsConcurrently(t *testing.T) {
	cache := newProviderMetaCache(2)
	started := make(chan string, 2)
	release := make(chan struct{})
	create := func(uid string) func() (any, error) {
		return func() (any, error) {
			started <- uid
			<-release
			return uid, nil
		}
	}

	results := make(chan string, 2)
	var wg sync.WaitGroup
	for _, uid := range []string{"uid-a", "uid-b"} {
		wg.Go(func() {
			meta, err := cache.getOrCreate(t.Context(), uid, "hash-"+uid, create(uid))
			if err != nil {
				t.Errorf("getOrCreate(%q) error: %v", uid, err)
				return
			}
			results <- meta.(string)
		})
	}

	for range 2 {
		select {
		case <-started:
		case <-time.After(time.Second):
			t.Fatal("provider configuration was serialized by the global cache lock")
		}
	}
	close(release)
	wg.Wait()
	close(results)

	got := map[string]bool{}
	for result := range results {
		got[result] = true
	}
	if !got["uid-a"] || !got["uid-b"] {
		t.Fatalf("results = %v, want both ProviderConfig values", got)
	}
}

func TestProviderMetaCacheReturnsMetadataForValidatedConfiguration(t *testing.T) {
	type providerMeta struct {
		configHash string
	}

	cache := newProviderMetaCache(1)
	const (
		callers    = 8
		iterations = 250
	)

	start := make(chan struct{})
	var wg sync.WaitGroup
	for caller := range callers {
		wg.Go(func() {
			<-start
			for iteration := range iterations {
				configHash := fmt.Sprintf("hash-%d", (caller+iteration)%2)
				meta, err := cache.getOrCreate(t.Context(), "uid-a", configHash, func() (any, error) {
					return &providerMeta{configHash: configHash}, nil
				})
				if err != nil {
					t.Errorf("getOrCreate(%q) error: %v", configHash, err)
					return
				}
				if got := meta.(*providerMeta).configHash; got != configHash {
					t.Errorf("getOrCreate(%q) returned metadata for %q", configHash, got)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
}

func TestProviderMetaCacheWaiterHonorsContextCancellation(t *testing.T) {
	cache := newProviderMetaCache(1)
	started := make(chan struct{})
	release := make(chan struct{})
	creatorDone := make(chan error, 1)
	go func() {
		_, err := cache.getOrCreate(context.Background(), "uid-a", "hash-a", func() (any, error) {
			close(started)
			<-release
			return "meta", nil
		})
		creatorDone <- err
	}()
	<-started

	waiterCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := cache.getOrCreate(waiterCtx, "uid-a", "hash-a", func() (any, error) {
		t.Fatal("waiter unexpectedly configured duplicate provider metadata")
		return nil, nil
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waiter error = %v, want context.Canceled", err)
	}

	close(release)
	if err := <-creatorDone; err != nil {
		t.Fatalf("creator returned error: %v", err)
	}
}

func TestPollingFailureRecoversAfterRestart(t *testing.T) {
	for _, scope := range []struct {
		name   string
		object func() resource.Terraformed
	}{
		{"cluster", func() resource.Terraformed { return &cluster.DistributedDatabasesInsert{} }},
		{"namespaced", func() resource.Terraformed { return &namespaced.DistributedDatabasesInsert{} }},
	} {
		t.Run(scope.name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := cluster.SchemeBuilder.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := namespaced.SchemeBuilder.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			tr := scope.object()
			tr.SetName("insert")
			if scope.name == "namespaced" {
				tr.SetNamespace("tenant")
			}
			tr.SetUID(types.UID("original-resource"))
			kube := fakeclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tr).WithObjects(tr).Build()
			sdk := &schema.Resource{Schema: map[string]*schema.Schema{
				"work_request_id": {Type: schema.TypeString, Computed: true},
				"retry_token":     {Type: schema.TypeString, Computed: true},
				"action_pending":  {Type: schema.TypeBool, Computed: true},
			}}
			cfg := &ujconfig.Resource{TerraformResource: sdk,
				ExternalName: ujconfig.ExternalName{GetExternalNameFn: ujconfig.IDAsExternalName},
				Sensitive:    ujconfig.Sensitive{AdditionalConnectionDetailsFn: ujconfig.NopAdditionalConnectionDetails},
			}
			submissions := 0
			operation := func(ctx context.Context, d *schema.ResourceData, _ any) diag.Diagnostics {
				if d.Get("action_pending").(bool) {
					if d.Get("work_request_id") != "accepted-work-request" || d.Get("retry_token") != "original-retry-token" {
						t.Fatal("recovery lost the accepted request identity")
					}
					if err := d.Set("action_pending", false); err != nil {
						t.Fatal(err)
					}
					return nil
				}
				submissions++
				d.SetId("accepted-action")
				for key, value := range map[string]any{"work_request_id": "accepted-work-request", "retry_token": "original-retry-token", "action_pending": true} {
					if err := d.Set(key, value); err != nil {
						t.Fatal(err)
					}
				}
				return diag.FromErr(errors.New("polling failed after OCI accepted the request"))
			}
			c := &checkpointConnector{journalNamespace: "provider-system", kube: kube, store: tjcontroller.NewOperationStore(logging.NewNopLogger()), cfg: cfg}
			data := schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{})
			if diagnostics := c.wrap(tr, operation)(t.Context(), data, nil); !diagnostics.HasError() {
				t.Fatal("expected polling error")
			}
			persisted := scope.object()
			if err := kube.Get(t.Context(), client.ObjectKeyFromObject(tr), persisted); err != nil {
				t.Fatal(err)
			}
			observation, err := persisted.GetObservation()
			if err != nil {
				t.Fatal(err)
			}
			if observation["work_request_id"] != "accepted-work-request" || observation["action_pending"] != true {
				t.Fatalf("checkpoint = %#v", observation)
			}
			if meta.GetExternalName(persisted) != "accepted-action" {
				t.Fatal("accepted action ID was not persisted")
			}
			// A fresh tracker simulates process restart. Only API state survives.
			restarted := &checkpointConnector{journalNamespace: "provider-system", kube: kube, store: tjcontroller.NewOperationStore(logging.NewNopLogger()), cfg: cfg}
			restored := schema.TestResourceDataRaw(t, sdk.Schema, observation)
			restored.SetId(meta.GetExternalName(persisted))
			if diagnostics := restarted.wrap(persisted, operation)(t.Context(), restored, nil); diagnostics.HasError() {
				t.Fatal(diagnostics)
			}
			if submissions != 1 {
				t.Fatalf("submitted %d OCI operations, want one", submissions)
			}
		})
	}
}

func TestCheckpointRejectsReplacement(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := cluster.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	original := &cluster.DistributedDatabasesInsert{}
	original.SetName("insert")
	original.SetUID("old")
	replacement := original.DeepCopy()
	replacement.SetUID("new")
	kube := fakeclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(replacement).WithObjects(replacement).Build()
	sdk := &schema.Resource{Schema: map[string]*schema.Schema{"action_pending": {Type: schema.TypeBool, Computed: true}}}
	cfg := &ujconfig.Resource{TerraformResource: sdk, ExternalName: ujconfig.ExternalName{GetExternalNameFn: ujconfig.IDAsExternalName}, Sensitive: ujconfig.Sensitive{AdditionalConnectionDetailsFn: ujconfig.NopAdditionalConnectionDetails}}
	c := &checkpointConnector{journalNamespace: "provider-system", kube: kube, cfg: cfg}
	data := schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{})
	data.SetId("accepted")
	if err := data.Set("action_pending", true); err != nil {
		t.Fatal(err)
	}
	if err := persistDatabaseFixture(t, c, original, data.State()); err == nil {
		t.Fatal("checkpoint accepted a replacement resource")
	}
}

func TestCheckpointRetainsStateWhenKubernetesUnavailable(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := cluster.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	tr := &cluster.DistributedDatabasesInsert{}
	tr.SetName("insert")
	tr.SetUID("original")
	unavailable := true
	kube := fakeclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tr).WithObjects(tr).WithInterceptorFuncs(interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, kube client.Client, subresource string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
			if unavailable {
				return errors.New("Kubernetes temporarily unavailable")
			}
			return kube.SubResource(subresource).Patch(ctx, obj, patch, opts...)
		},
	}).Build()
	sdk := &schema.Resource{Schema: map[string]*schema.Schema{"action_pending": {Type: schema.TypeBool, Computed: true}, "work_request_id": {Type: schema.TypeString, Computed: true}}}
	cfg := &ujconfig.Resource{TerraformResource: sdk, ExternalName: ujconfig.ExternalName{GetExternalNameFn: ujconfig.IDAsExternalName}, Sensitive: ujconfig.Sensitive{AdditionalConnectionDetailsFn: ujconfig.NopAdditionalConnectionDetails}}
	c := &checkpointConnector{journalNamespace: "provider-system", kube: kube, store: tjcontroller.NewOperationStore(logging.NewNopLogger()), cfg: cfg}
	data := schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{})
	operation := func(context.Context, *schema.ResourceData, any) diag.Diagnostics {
		data.SetId("accepted")
		if err := data.Set("action_pending", true); err != nil {
			t.Fatal(err)
		}
		if err := data.Set("work_request_id", "accepted-work"); err != nil {
			t.Fatal(err)
		}
		return diag.FromErr(errors.New("poll timeout"))
	}
	if diagnostics := c.wrap(tr, operation)(t.Context(), data, nil); !diagnostics.HasError() {
		t.Fatal("expected polling and checkpoint errors")
	}
	retained := c.store.Tracker(tr).GetTfState()
	if !hasPendingDatabaseOperation(retained) || retained.Attributes["work_request_id"] != "accepted-work" {
		t.Fatal("accepted request was lost after checkpoint failure")
	}
	unavailable = false
	if err := persistDatabaseFixture(t, c, tr, retained); err != nil {
		t.Fatal(err)
	}
	saved := &cluster.DistributedDatabasesInsert{}
	if err := kube.Get(t.Context(), client.ObjectKeyFromObject(tr), saved); err != nil {
		t.Fatal(err)
	}
	observation, err := saved.GetObservation()
	if err != nil {
		t.Fatal(err)
	}
	if observation["work_request_id"] != "accepted-work" {
		t.Fatalf("checkpoint retry lost request: %#v", observation)
	}
}

type databaseDispatchFunc func(*http.Request) (*http.Response, error)

func (f databaseDispatchFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

func databaseRecoveryFixture(t *testing.T, namespacedScope bool) (*checkpointConnector, resource.Terraformed, *schema.ResourceData) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := cluster.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := namespaced.SchemeBuilder.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	var tr resource.Terraformed = &cluster.DistributedDatabasesInsert{}
	if namespacedScope {
		tr = &namespaced.DistributedDatabasesInsert{}
		tr.SetNamespace("tenant")
	}
	tr.SetName("action")
	tr.SetUID("original")
	tr.SetGeneration(1)
	kube := fakeclient.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(tr).WithObjects(tr).Build()
	sdk := &schema.Resource{Schema: map[string]*schema.Schema{"action_pending": {Type: schema.TypeBool, Computed: true}, "work_request_id": {Type: schema.TypeString, Computed: true}, "retry_token": {Type: schema.TypeString, Computed: true}}}
	cfg := &ujconfig.Resource{TerraformResource: sdk, ExternalName: ujconfig.ExternalName{GetExternalNameFn: ujconfig.IDAsExternalName}, Sensitive: ujconfig.Sensitive{AdditionalConnectionDetailsFn: ujconfig.NopAdditionalConnectionDetails}}
	return &checkpointConnector{journalNamespace: "provider-system", kube: kube, store: tjcontroller.NewOperationStore(logging.NewNopLogger()), cfg: cfg}, tr, schema.TestResourceDataRaw(t, sdk.Schema, map[string]any{})
}

func databaseJournalText(t *testing.T, c *checkpointConnector, tr resource.Terraformed) string {
	t.Helper()
	op := &databaseOperation{connector: c, resource: tr}
	if err := op.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	return op.revision.journal
}

func persistDatabaseFixture(t *testing.T, c *checkpointConnector, tr resource.Terraformed, state *sdkterraform.InstanceState) error {
	t.Helper()
	op := &databaseOperation{connector: c, resource: tr}
	if err := op.readJournal(t.Context()); err != nil {
		return err
	}
	return op.persist(t.Context(), state)
}

func restoreDatabaseFixture(t *testing.T, c *checkpointConnector, tr resource.Terraformed, revision ...*databaseRevision) error {
	t.Helper()
	op := &databaseOperation{connector: c, resource: tr}
	if err := op.readJournal(t.Context()); err != nil {
		return err
	}
	if len(revision) > 0 {
		*revision[0] = op.revision
	}
	return op.restore(tr)
}

func TestAcceptedDatabaseRequestSurvivesCrashBeforePolling(t *testing.T) {
	for _, modern := range []bool{false, true} {
		t.Run(fmt.Sprint(modern), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, modern)
			submissions := 0
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
				submissions++
				if req.Header.Get("opc-retry-token") != "original-token" {
					t.Fatal("wrong retry identity")
				}
				return &http.Response{StatusCode: 202, Header: http.Header{"Opc-Work-Request-Id": {"accepted-work"}}, Body: io.NopCloser(strings.NewReader(`{"id":"accepted-action","password":"never-store-this"}`))}, nil
			})}
			invoke := func(ctx context.Context, token string) (*http.Response, error) {
				req, err := http.NewRequestWithContext(ctx, http.MethodPatch, "https://database.example/databases/id", strings.NewReader(`{"password":"request-secret"}`))
				if err != nil {
					return nil, err
				}
				req.Header.Set("opc-retry-token", token)
				op := ctx.Value(databaseOperationContextKey{}).(*databaseOperation)
				if err := op.before(req); err != nil {
					return nil, err
				}
				return dispatcher.Do(req)
			}
			// No callback return, tracker write, or polling request occurs before restart.
			func() {
				defer func() {
					if recover() != "process stopped" {
						t.Fatal("expected simulated crash")
					}
				}()
				c.wrap(tr, func(ctx context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
					response, err := invoke(ctx, "original-token")
					if err != nil {
						t.Fatal(err)
					}
					response.Body.Close()
					panic("process stopped")
				})(t.Context(), data, nil)
			}()
			persisted := tr.DeepCopyObject().(resource.Terraformed)
			if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), persisted); err != nil {
				t.Fatal(err)
			}
			journal := databaseJournalText(t, c, persisted)
			if !strings.Contains(journal, "accepted-work") || strings.Contains(journal, "never-store-this") || strings.Contains(journal, "request-secret") {
				t.Fatalf("unsafe journal: %s", journal)
			}
			restarted := &checkpointConnector{journalNamespace: "provider-system", kube: c.kube, store: tjcontroller.NewOperationStore(logging.NewNopLogger()), cfg: c.cfg}
			if err := restoreDatabaseFixture(t, restarted, persisted); err != nil {
				t.Fatal(err)
			}
			recovered, err := persisted.GetObservation()
			if err != nil {
				t.Fatal(err)
			}
			if recovered["action_pending"] != true || recovered["work_request_id"] != "accepted-work" || meta.GetExternalName(persisted) == "" {
				t.Fatalf("lost pre-poll checkpoint: %#v", recovered)
			}
			restored := schema.TestResourceDataRaw(t, c.cfg.TerraformResource.Schema, map[string]any{})
			diagnostics := restarted.wrap(persisted, func(ctx context.Context, d *schema.ResourceData, _ any) diag.Diagnostics {
				response, err := invoke(ctx, "replacement-token")
				if err != nil {
					return diag.FromErr(err)
				}
				defer response.Body.Close()
				if response.Header.Get("opc-work-request-id") != "accepted-work" {
					t.Fatal("lost accepted response")
				}
				d.SetId("accepted-action")
				_ = d.Set("work_request_id", "accepted-work")
				_ = d.Set("action_pending", true)
				poll, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://database.example/workRequests/accepted-work", nil)
				if err := ctx.Value(databaseOperationContextKey{}).(*databaseOperation).before(poll); err != nil {
					return diag.FromErr(err)
				}
				_ = d.Set("action_pending", false)
				return nil
			})(t.Context(), restored, nil)
			if diagnostics.HasError() {
				t.Fatal(diagnostics)
			}
			if submissions != 1 {
				t.Fatalf("submitted %d times", submissions)
			}
		})
	}
}

func TestDatabaseUncertainSubmissionKeepsRetryIdentity(t *testing.T) {
	for _, token := range []string{"original-token", ""} {
		t.Run("token="+token, func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			prepare := func(op *databaseOperation, token string) error {
				ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
				req, _ := http.NewRequestWithContext(ctx, http.MethodPatch, "https://database.example/databases/id", strings.NewReader(`{"value":"same"}`))
				req.Header.Set("opc-retry-token", token)
				err := op.before(req)
				if err == nil && token != "" && req.Header.Get("opc-retry-token") != "original-token" {
					t.Fatal("changed persisted retry token")
				}
				if err == nil {
					dispatchWithUnknownOutcome(t, req)
				}
				return err
			}
			original := &databaseOperation{connector: c, resource: tr, data: data}
			if err := prepare(original, token); err != nil {
				t.Fatal(err)
			}
			restarted := &databaseOperation{connector: c, resource: tr, data: data}
			err := prepare(restarted, "replacement-token")
			if (err != nil) != (token == "") {
				t.Fatalf("unsafe uncertain submission: %v", err)
			}
			if token != "" {
				restarted.journal.Requests[0].Started = time.Now().Add(-24 * time.Hour)
				if err := restarted.save(t.Context()); err != nil {
					t.Fatal(err)
				}
				expired := &databaseOperation{connector: c, resource: tr, data: data}
				if err := prepare(expired, "replacement-token"); err == nil {
					t.Fatal("retried expired operation")
				}
			}
		})
	}
}

func TestCheckpointRejectsReplacementDuringPatches(t *testing.T) {
	for _, duringStatus := range []bool{false, true} {
		t.Run(fmt.Sprint(duringStatus), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			replaced := false
			replace := func(ctx context.Context, kube client.Client) error {
				current := tr.DeepCopyObject().(resource.Terraformed)
				if err := kube.Get(ctx, client.ObjectKeyFromObject(tr), current); err != nil {
					return err
				}
				if err := kube.Delete(ctx, current); err != nil {
					return err
				}
				replacement := tr.DeepCopyObject().(resource.Terraformed)
				replacement.SetUID("replacement")
				replacement.SetResourceVersion("")
				replacement.SetAnnotations(nil)
				replaced = true
				return kube.Create(ctx, replacement)
			}
			c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{
				Patch: func(ctx context.Context, kube client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
					if !duringStatus && !replaced {
						if err := replace(ctx, kube); err != nil {
							return err
						}
					}
					return kube.Patch(ctx, obj, patch, opts...)
				},
				SubResourcePatch: func(ctx context.Context, kube client.Client, sub string, obj client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
					if duringStatus && !replaced {
						if err := replace(ctx, kube); err != nil {
							return err
						}
					}
					return kube.SubResource(sub).Patch(ctx, obj, patch, opts...)
				},
			})
			data.SetId("old-action")
			_ = data.Set("action_pending", true)
			_ = data.Set("work_request_id", "old-work")
			if err := persistDatabaseFixture(t, c, tr, data.State()); err == nil {
				t.Fatal("checkpoint accepted a concurrent replacement")
			}
			current := tr.DeepCopyObject().(resource.Terraformed)
			if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), current); err != nil {
				t.Fatal(err)
			}
			obs, err := current.GetObservation()
			if err != nil {
				t.Fatal(err)
			}
			if meta.GetExternalName(current) != "" || len(current.GetAnnotations()) != 0 || obs["work_request_id"] != nil {
				t.Fatalf("replacement received old checkpoint: %#v %#v", current.GetAnnotations(), obs)
			}
		})
	}
}

func TestCheckpointRecoversBetweenMetadataAndStatus(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	c.kube = interceptor.NewClient(c.kube.(client.WithWatch), interceptor.Funcs{SubResourcePatch: func(context.Context, client.Client, string, client.Object, client.Patch, ...client.SubResourcePatchOption) error {
		return errors.New("process stopped before status write")
	}})
	data.SetId("accepted")
	_ = data.Set("work_request_id", "accepted-work")
	_ = data.Set("action_pending", true)
	if err := persistDatabaseFixture(t, c, tr, data.State()); err == nil {
		t.Fatal("expected interrupted status write")
	}
	restarted := tr.DeepCopyObject().(resource.Terraformed)
	if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), restarted); err != nil {
		t.Fatal(err)
	}
	if err := restoreDatabaseFixture(t, c, restarted); err != nil {
		t.Fatal(err)
	}
	observation, err := restarted.GetObservation()
	if err != nil {
		t.Fatal(err)
	}
	if meta.GetExternalName(restarted) != "accepted" || observation["work_request_id"] != "accepted-work" || observation["action_pending"] != true {
		t.Fatalf("lost partial checkpoint: %#v", observation)
	}
}

func TestReadDoesNotDiscardUncertainDatabaseSubmission(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	op := &databaseOperation{connector: c, resource: tr, data: data}
	ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
	request, _ := http.NewRequestWithContext(ctx, http.MethodPatch, "https://database.example/databases/id", strings.NewReader("{}"))
	request.Header.Set("opc-retry-token", "original-token")
	if err := op.before(request); err != nil {
		t.Fatal(err)
	}
	dispatchWithUnknownOutcome(t, request)
	data.SetId("existing-action")
	if diagnostics := c.wrap(tr, func(context.Context, *schema.ResourceData, any) diag.Diagnostics { return nil }, true)(t.Context(), data, nil); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	current := tr.DeepCopyObject().(resource.Terraformed)
	if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), current); err != nil {
		t.Fatal(err)
	}
	if databaseJournalText(t, c, current) == "" {
		t.Fatal("read discarded uncertain submission identity")
	}
}

func TestDatabaseResponseCheckpointMatchesOfficialSchemas(t *testing.T) {
	for _, tc := range []struct {
		object resource.Terraformed
		kind   string
	}{
		{&cluster.DistributedDatabasesRemove{}, "remove"}, {&namespaced.DistributedDatabasesRemove{}, "remove"},
		{&cluster.DistributedDatabasesRemoveDg{}, "remove_dg"}, {&namespaced.DistributedDatabasesRemoveDg{}, "remove_dg"},
		{&cluster.DistributedAutonomousDatabasesRemove{}, "remove"}, {&namespaced.DistributedAutonomousDatabasesRemove{}, "remove"},
		{&cluster.DistributedAutonomousDatabasesRemoveDg{}, "remove_dg"}, {&namespaced.DistributedAutonomousDatabasesRemoveDg{}, "remove_dg"},
		{&cluster.DistributedDatabasesConfigureSharding{}, "configure_sharding"}, {&namespaced.DistributedDatabasesConfigureSharding{}, "configure_sharding"},
		{&cluster.DistributedAutonomousDatabasesConfigureSharding{}, "configure_sharding"}, {&namespaced.DistributedAutonomousDatabasesConfigureSharding{}, "configure_sharding"},
		{&cluster.DistributedDatabase{}, "main"}, {&namespaced.DistributedDatabase{}, "main"},
		{&cluster.DistributedAutonomousDatabase{}, "main"}, {&namespaced.DistributedAutonomousDatabase{}, "main"},
	} {
		t.Run(fmt.Sprintf("%T", tc.object), func(t *testing.T) {
			c, _, _ := databaseRecoveryFixture(t, false)
			tr := tc.object
			tr.SetName("native")
			tr.SetUID("native-uid")
			tr.SetGeneration(1)
			if err := c.kube.Create(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			provider, err := ociprovider.ProviderForResources(tr.GetTerraformResourceType())
			if err != nil {
				t.Fatal(err)
			}
			sdk := provider.ResourcesMap[tr.GetTerraformResourceType()]
			c.cfg = &ujconfig.Resource{TerraformResource: sdk}
			target := "distributed_database_id"
			if strings.Contains(tr.GetTerraformResourceType(), "autonomous") {
				target = "distributed_autonomous_database_id"
			}
			parameters := map[string]any{}
			if tc.kind != "main" {
				parameters[target] = "database-ocid"
				if tc.kind != "configure_sharding" {
					parameters[tc.kind] = []any{map[string]any{"selection": "shards[0]", "replica_name": "replica"}}
				}
			}
			if err := tr.SetParameters(parameters); err != nil {
				t.Fatal(err)
			}
			if err := c.kube.Update(t.Context(), tr); err != nil {
				t.Fatal(err)
			}
			data := schema.TestResourceDataRaw(t, sdk.Schema, parameters)
			if tc.kind == "main" {
				data.SetId("database-ocid")
			}
			op := &databaseOperation{connector: c, resource: tr, data: data}
			request, _ := http.NewRequest(http.MethodPatch, "https://database.example/databases/database-ocid", nil)
			saved := &databaseRequest{Status: 202, WorkRequest: "native-work"}
			if err := op.captureResponse(request, saved); err != nil {
				t.Fatal(err)
			}
			if err := op.readJournal(t.Context()); err != nil {
				t.Fatal(err)
			}
			op.journal = &databaseJournal{Configuration: mustDatabaseConfiguration(t, tr), Requests: []*databaseRequest{saved}}
			if err := op.save(t.Context()); err != nil {
				t.Fatal(err)
			}
			restarted := tr.DeepCopyObject().(resource.Terraformed)
			if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), restarted); err != nil {
				t.Fatal(err)
			}
			if err := restoreDatabaseFixture(t, c, restarted); err != nil {
				t.Fatal(err)
			}
			observed, err := restarted.GetObservation()
			if err != nil {
				t.Fatal(err)
			}
			if tc.kind == "main" {
				if observed["pending_work_request_id"] != "native-work" || observed["pending_work_request_action"] != "UPDATED" {
					t.Fatalf("main recovery state: %#v", observed)
				}
			} else {
				if observed["work_request_id"] != "native-work" || observed["action_pending"] != true || observed[target] != "database-ocid" {
					t.Fatalf("action recovery state: %#v", observed)
				}
			}
			if meta.GetExternalName(restarted) != data.Id() {
				t.Fatal("recovery changed the provider identifier")
			}
		})
	}
}

func mustDatabaseConfiguration(t *testing.T, tr resource.Terraformed) string {
	t.Helper()
	parameters, err := tr.GetMergedParameters(false)
	if err != nil {
		t.Fatal(err)
	}
	value, err := providerConfigurationHash(parameters)
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func TestDatabaseRestartPreservesUnsubmittedTriggers(t *testing.T) {
	for _, object := range []resource.Terraformed{&cluster.DistributedDatabase{}, &namespaced.DistributedDatabase{}, &cluster.DistributedAutonomousDatabase{}, &namespaced.DistributedAutonomousDatabase{}} {
		for _, synchronousAction := range []string{"", "configureAutoResourceManagement", "generateWallet"} {
			for _, crash := range []bool{false, true} {
				t.Run(fmt.Sprintf("%T/synchronous=%s/crash=%v", object, synchronousAction, crash), func(t *testing.T) {
					c, _, _ := databaseRecoveryFixture(t, false)
					tr := object.DeepCopyObject().(resource.Terraformed)
					tr.SetName("multi-action")
					tr.SetUID("multi-action-uid")
					tr.SetGeneration(1)
					meta.SetExternalName(tr, "database-ocid")
					desired := map[string]any{"configure_sharding_trigger": 2, "scale_gsms_trigger": 2}
					initial := map[string]any{"configure_sharding_trigger": 1, "scale_gsms_trigger": 1}
					if synchronousAction != "" {
						desired[databaseActionTrigger(synchronousAction)] = 2
						initial[databaseActionTrigger(synchronousAction)] = 1
					}
					if err := tr.SetParameters(desired); err != nil {
						t.Fatal(err)
					}
					if err := tr.SetObservation(initial); err != nil {
						t.Fatal(err)
					}
					c.kube = fakeclient.NewClientBuilder().WithScheme(c.kube.Scheme()).WithStatusSubresource(tr).WithObjects(tr).Build()
					sdk := &schema.Resource{Schema: map[string]*schema.Schema{
						"configure_auto_resource_management_trigger": {Type: schema.TypeInt, Optional: true, Default: 0},
						"generate_wallet_trigger":                    {Type: schema.TypeInt, Optional: true, Default: 0},
						"configure_sharding_trigger":                 {Type: schema.TypeInt, Optional: true, Default: 0},
						"scale_gsms_trigger":                         {Type: schema.TypeInt, Optional: true, Default: 0},
						"pending_work_request_id":                    {Type: schema.TypeString, Computed: true},
						"pending_work_request_operation":             {Type: schema.TypeString, Computed: true},
						"pending_work_request_action":                {Type: schema.TypeString, Computed: true},
						"pending_operational_state":                  {Type: schema.TypeString, Computed: true},
					}}
					c.cfg.TerraformResource = sdk
					submissions := map[string]int{}
					dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
						action := path.Base(req.URL.Path)
						submissions[action]++
						if action == synchronousAction {
							body := "{}"
							if action == "generateWallet" {
								body = "wallet-secret-bytes"
							}
							return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
						}
						return &http.Response{StatusCode: 202, Header: http.Header{"Opc-Work-Request-Id": {action + "-work"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
					})}
					failFirst := true
					update := func(ctx context.Context, d *schema.ResourceData, _ any) diag.Diagnostics {
						steps := []struct{ field, action string }{{"configure_sharding_trigger", "configureSharding"}, {"scale_gsms_trigger", "scaleGsms"}}
						if synchronousAction != "" {
							steps = append([]struct{ field, action string }{{databaseActionTrigger(synchronousAction), synchronousAction}}, steps...)
						}
						for _, step := range steps {
							if !d.HasChange(step.field) {
								continue
							}
							req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/databases/database-ocid/actions/"+step.action, strings.NewReader("{}"))
							op := ctx.Value(databaseOperationContextKey{}).(*databaseOperation)
							if err := op.before(req); err != nil {
								return diag.FromErr(err)
							}
							response, err := dispatcher.Do(req)
							if err != nil {
								return diag.FromErr(err)
							}
							body, err := io.ReadAll(response.Body)
							response.Body.Close()
							if err != nil {
								t.Fatal(err)
							}
							if step.action == "generateWallet" && string(body) != "wallet-secret-bytes" {
								t.Fatal("wallet response was consumed or changed")
							}
							if failFirst && step.action == "configureSharding" {
								// Prove recovery remains usable beyond the retry-token lifetime for the
								// earlier synchronous action, whose completion must already be durable.
								for _, entry := range op.journal.Requests {
									entry.Started = time.Now().Add(-24 * time.Hour)
								}
								if err := op.save(ctx); err != nil {
									return diag.FromErr(err)
								}
								// Checkpointing must not change the live plan inside the SDK callback.
								if d.Get("scale_gsms_trigger") != 2 || !d.HasChange("scale_gsms_trigger") {
									t.Fatal("checkpoint consumed the later live trigger")
								}
								if crash {
									panic("restart before polling")
								}
								poll, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://database.example/workRequests/configureSharding-work", nil)
								if err := op.before(poll); err != nil {
									return diag.FromErr(err)
								}
								return diag.FromErr(errors.New("polling interrupted"))
							}
							_ = d.Set("pending_work_request_id", "")
						}
						return nil
					}
					sdk.UpdateContext = c.wrap(tr, update)
					oldState := &sdkterraform.InstanceState{ID: "database-ocid", Attributes: map[string]string{"id": "database-ocid", "configure_sharding_trigger": "1", "scale_gsms_trigger": "1"}}
					if synchronousAction != "" {
						oldState.Attributes[databaseActionTrigger(synchronousAction)] = "1"
					}
					diff, err := sdk.Diff(t.Context(), oldState, sdkterraform.NewResourceConfigRaw(desired), nil)
					if err != nil {
						t.Fatal(err)
					}
					if crash {
						func() {
							defer func() {
								if recover() != "restart before polling" {
									t.Fatal("expected restart")
								}
							}()
							_, _ = sdk.Apply(t.Context(), oldState, diff, nil)
						}()
					} else {
						if _, diagnostics := sdk.Apply(t.Context(), oldState, diff, nil); !diagnostics.HasError() {
							t.Fatal("expected polling error")
						}
					}
					if got := c.store.Tracker(tr).GetTfState().Attributes["scale_gsms_trigger"]; got != "1" {
						t.Fatalf("tracker consumed unsubmitted trigger: %s", got)
					}
					restarted := tr.DeepCopyObject().(resource.Terraformed)
					if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), restarted); err != nil {
						t.Fatal(err)
					}
					c = &checkpointConnector{journalNamespace: "provider-system", kube: c.kube, store: tjcontroller.NewOperationStore(logging.NewNopLogger()), cfg: c.cfg}
					if err := restoreDatabaseFixture(t, c, restarted); err != nil {
						t.Fatal(err)
					}
					if strings.Contains(fmt.Sprint(restarted.GetAnnotations()), "wallet-secret-bytes") {
						t.Fatal("wallet payload leaked into annotations")
					}
					observed, err := restarted.GetObservation()
					if err != nil {
						t.Fatal(err)
					}
					resumed := schema.TestResourceDataRaw(t, sdk.Schema, observed)
					resumed.SetId("database-ocid")
					if resumed.Get("configure_sharding_trigger") != 2 || resumed.Get("scale_gsms_trigger") != 1 {
						t.Fatalf("incorrect recovered trigger counters: %#v", observed)
					}
					// The upstream Read resumes only the saved work request, retaining counters.
					if diagnostics := c.wrap(restarted, func(_ context.Context, d *schema.ResourceData, _ any) diag.Diagnostics {
						_ = d.Set("pending_work_request_id", "")
						return nil
					}, true)(t.Context(), resumed, nil); diagnostics.HasError() {
						t.Fatal(diagnostics)
					}
					next, err := sdk.Diff(t.Context(), resumed.State(), sdkterraform.NewResourceConfigRaw(desired), nil)
					if err != nil {
						t.Fatal(err)
					}
					if next == nil || next.Attributes["scale_gsms_trigger"] == nil || next.Attributes["configure_sharding_trigger"] != nil {
						t.Fatalf("lost remaining action: %#v", next)
					}
					failFirst = false
					sdk.UpdateContext = c.wrap(restarted, update)
					if _, diagnostics := sdk.Apply(t.Context(), resumed.State(), next, nil); diagnostics.HasError() {
						t.Fatal(diagnostics)
					}
					if synchronousAction != "" && submissions[synchronousAction] != 1 {
						t.Fatalf("repeated synchronous action: %#v", submissions)
					}
					if submissions["configureSharding"] != 1 || submissions["scaleGsms"] != 1 {
						t.Fatalf("wrong action submissions: %#v", submissions)
					}
				})
			}
		}
	}
}

func TestDatabaseRejectedRequestCanRetryAfterReconnect(t *testing.T) {
	for _, reconnect := range []bool{false, true} {
		t.Run(fmt.Sprint(reconnect), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			count := 0
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(req *http.Request) (*http.Response, error) {
				count++
				if count == 1 {
					return &http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"code":"TooManyRequests"}`))}, nil
				}
				current := tr.DeepCopyObject().(resource.Terraformed)
				if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), current); err != nil {
					t.Fatal(err)
				}
				var journal databaseJournal
				if err := json.Unmarshal([]byte(databaseJournalText(t, c, current)), &journal); err != nil {
					t.Fatal(err)
				}
				if journal.Requests[0].Rejected {
					t.Fatal("retry was sent without restoring the unknown-outcome fence")
				}
				return &http.Response{StatusCode: 202, Header: http.Header{"Opc-Work-Request-Id": {"accepted-retry"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			op := &databaseOperation{connector: c, resource: tr, data: data}
			for attempt := 0; attempt < 2; attempt++ {
				if reconnect {
					op = &databaseOperation{connector: c, resource: tr, data: data}
				}
				ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
				request, _ := http.NewRequestWithContext(ctx, http.MethodPut, "https://database.example/databases/id", strings.NewReader("{}"))
				if err := op.before(request); err != nil {
					t.Fatal(err)
				}
				response, err := dispatcher.Do(request)
				if err != nil {
					t.Fatal(err)
				}
				response.Body.Close()
			}
			if count != 2 {
				t.Fatalf("got %d calls", count)
			}
		})
	}
}

func TestDatabaseUnknownResponsesRemainFenced(t *testing.T) {
	for _, status := range []int{0, 408, 500} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			op := &databaseOperation{connector: c, resource: tr, data: data}
			ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
			request, _ := http.NewRequestWithContext(ctx, http.MethodPut, "https://database.example/databases/id", strings.NewReader("{}"))
			if err := op.before(request); err != nil {
				t.Fatal(err)
			}
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				if status == 0 {
					return nil, errors.New("connection closed after sending request")
				}
				return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			response, _ := dispatcher.Do(request)
			if response != nil {
				response.Body.Close()
			}
			restarted := &databaseOperation{connector: c, resource: tr, data: data}
			request, _ = http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, restarted), http.MethodPut, "https://database.example/databases/id", strings.NewReader("{}"))
			if err := restarted.before(request); err == nil {
				t.Fatal("retried a genuinely uncertain tokenless request")
			}
		})
	}
}

func TestDatabaseRejectedSubmissionAllowsCorrectedConfiguration(t *testing.T) {
	for _, token := range []string{"", "original-token"} {
		t.Run("token="+token, func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			op := &databaseOperation{connector: c, resource: tr, data: data}
			ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
			req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/databases", strings.NewReader("{}"))
			req.Header.Set("opc-retry-token", token)
			if err := op.before(req); err != nil {
				t.Fatal(err)
			}
			dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
			})}
			response, err := dispatcher.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			// A rejected create has no external ID, hence no successful Read to clear it.
			if err := tr.SetParameters(map[string]any{"distributed_database_id": "corrected-target"}); err != nil {
				t.Fatal(err)
			}
			current := tr.DeepCopyObject().(resource.Terraformed)
			if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), current); err != nil {
				t.Fatal(err)
			}
			if err := current.SetParameters(map[string]any{"distributed_database_id": "corrected-target"}); err != nil {
				t.Fatal(err)
			}
			if err := c.kube.Update(t.Context(), current); err != nil {
				t.Fatal(err)
			}
			retry := &databaseOperation{connector: c, resource: current, data: data}
			req, _ = http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, retry), http.MethodPost, "https://database.example/databases", strings.NewReader(`{"corrected":true}`))
			req.Header.Set("opc-retry-token", "corrected-token")
			if err := retry.before(req); err != nil {
				t.Fatalf("corrected rejected configuration was blocked: %v", err)
			}
			dispatchWithUnknownOutcome(t, req)
			if len(retry.journal.Requests) != 1 || retry.journal.Requests[0].Rejected {
				t.Fatal("new attempt did not get a fresh unknown-outcome fence")
			}

		})
	}
}

func TestReadClearsKnownRejectedDatabaseSubmission(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	data.SetId("existing-action")
	op := &databaseOperation{connector: c, resource: tr, data: data}
	ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, "https://database.example/databases/id", strings.NewReader("{}"))
	if err := op.before(req); err != nil {
		t.Fatal(err)
	}
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 429, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	response, err := dispatcher.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if diagnostics := c.wrap(tr, func(context.Context, *schema.ResourceData, any) diag.Diagnostics { return nil }, true)(t.Context(), data, nil); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	current := tr.DeepCopyObject().(resource.Terraformed)
	if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), current); err != nil {
		t.Fatal(err)
	}
	if databaseJournalText(t, c, current) != "" {
		t.Fatal("read retained a definitely rejected submission")
	}
}

func TestUnfinishedSynchronousResponseIsNotReplayed(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	data.SetId("existing-action")
	calls := 0
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("wallet-secret-bytes"))}, nil
	})}
	op := &databaseOperation{connector: c, resource: tr, data: data}
	makeRequest := func(operation *databaseOperation) *http.Request {
		ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, operation)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/databases/id/actions/generateWallet", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		return request
	}
	request := makeRequest(op)
	if err := op.before(request); err != nil {
		t.Fatal(err)
	}
	response, err := dispatcher.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	// Restart after the response, before the provider proves local completion.
	if diagnostics := c.wrap(tr, func(context.Context, *schema.ResourceData, any) diag.Diagnostics { return nil }, true)(t.Context(), data, nil); diagnostics.HasError() {
		t.Fatal(diagnostics)
	}
	current := tr.DeepCopyObject().(resource.Terraformed)
	if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), current); err != nil {
		t.Fatal(err)
	}
	journalText := databaseJournalText(t, c, current)
	var journal databaseJournal
	if err := json.Unmarshal([]byte(journalText), &journal); err != nil {
		t.Fatal(err)
	}
	if journal.Requests[0].Status != 200 || journal.Requests[0].Completed || strings.Contains(journalText, "wallet-secret-bytes") {
		t.Fatal("unsafe synchronous receipt")
	}
	restarted := &databaseOperation{connector: c, resource: tr, data: data}
	request = makeRequest(restarted)
	if err := restarted.before(request); err != nil {
		t.Fatal(err)
	}
	if _, err := dispatcher.Do(request); err == nil {
		t.Fatal("replayed a synchronous response without its payload")
	}
	if calls != 1 {
		t.Fatal("repeated the synchronous OCI operation")
	}
}

func TestSecretRotationCannotReplaceUncertainDatabaseCreate(t *testing.T) {
	for _, object := range []resource.Terraformed{&cluster.DistributedDatabase{}, &namespaced.DistributedDatabase{}, &cluster.DistributedAutonomousDatabase{}, &namespaced.DistributedAutonomousDatabase{}} {
		for _, token := range []string{"", "original-token"} {
			t.Run(fmt.Sprintf("%T/token=%s", object, token), func(t *testing.T) {
				c, _, data := databaseRecoveryFixture(t, false)
				tr := object.DeepCopyObject().(resource.Terraformed)
				tr.SetName("uncertain-create")
				tr.SetUID("uncertain-create-uid")
				tr.SetGeneration(1)
				if err := c.kube.Create(t.Context(), tr); err != nil {
					t.Fatal(err)
				}
				configuration := mustDatabaseConfiguration(t, tr)
				endpoint := "https://database.example/distributedDatabases"
				if strings.Contains(tr.GetTerraformResourceType(), "autonomous") {
					endpoint = "https://database.example/distributedAutonomousDatabases"
				}
				makeRequest := func(op *databaseOperation, password, retryToken string) *http.Request {
					req, err := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), http.MethodPost, endpoint, strings.NewReader(`{"password":"`+password+`"}`))
					if err != nil {
						t.Fatal(err)
					}
					req.Header.Set("opc-retry-token", retryToken)
					return req
				}
				first := &databaseOperation{connector: c, resource: tr, data: data}
				request := makeRequest(first, "first-secret", token)
				if err := first.before(request); err != nil {
					t.Fatal(err)
				}
				calls := 0
				dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
					calls++
					return nil, errors.New("response lost after create submission")
				})}
				if _, err := dispatcher.Do(request); err == nil {
					t.Fatal("expected lost response")
				}
				// A resolved Secret can change the HTTP payload without changing this spec.
				restarted := tr.DeepCopyObject().(resource.Terraformed)
				if err := c.kube.Get(t.Context(), client.ObjectKeyFromObject(tr), restarted); err != nil {
					t.Fatal(err)
				}
				if got := mustDatabaseConfiguration(t, restarted); got != configuration {
					t.Fatal("fixture changed the desired spec")
				}
				second := &databaseOperation{connector: c, resource: restarted, data: data}
				rotated := makeRequest(second, "rotated-secret", "fresh-token")
				if err := second.before(rotated); err == nil {
					_, _ = dispatcher.Do(rotated)
					t.Fatal("Secret rotation bypassed the unresolved create fence")
				}
				if calls != 1 {
					t.Fatalf("submitted %d creates", calls)
				}
				text := fmt.Sprint(restarted.GetAnnotations())
				if strings.Contains(text, "first-secret") || strings.Contains(text, "rotated-secret") {
					t.Fatal("Secret value leaked into journal")
				}
			})
		}
	}
}

func TestTokenBearingRejectionAllowsCorrectedSecret(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	makeRequest := func(op *databaseOperation, password, retryToken string) *http.Request {
		request, _ := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), http.MethodPost, "https://database.example/databases", strings.NewReader(`{"password":"`+password+`"}`))
		request.Header.Set("opc-retry-token", retryToken)
		return request
	}
	op := &databaseOperation{connector: c, resource: tr, data: data}
	bad := makeRequest(op, "invalid-secret", "first-token")
	if err := op.before(bad); err != nil {
		t.Fatal(err)
	}
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	response, err := dispatcher.Do(bad)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	corrected := &databaseOperation{connector: c, resource: tr, data: data}
	request := makeRequest(corrected, "corrected-secret", "corrected-token")
	if err := corrected.before(request); err != nil {
		t.Fatalf("known-rejected password could not be corrected: %v", err)
	}
	dispatchWithUnknownOutcome(t, request)
	if request.Header.Get("opc-retry-token") != "corrected-token" || len(corrected.journal.Requests) != 2 {
		t.Fatal("correction did not get a fresh request identity")
	}
	// A real spec correction must work too, including rejected creates with no ID.
	if err := tr.SetParameters(map[string]any{"distributed_database_id": "corrected"}); err != nil {
		t.Fatal(err)
	}
	specCorrection := &databaseOperation{connector: c, resource: tr, data: data}
	// The corrected-password attempt was dispatched without a response
	// and must now block another correction until an actual rejection is known.
	request = makeRequest(specCorrection, "another-secret", "third-token")
	if err := specCorrection.before(request); err == nil {
		t.Fatal("a dispatched, unresolved retry was treated as rejected")
	}
}

func TestRejectionAfterUnknownOutcomeDoesNotEraseHistory(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	prepare := func(op *databaseOperation) *http.Request {
		request, _ := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), http.MethodPost, "https://database.example/databases", strings.NewReader("{}"))
		request.Header.Set("opc-retry-token", "new-token")
		if err := op.before(request); err != nil {
			t.Fatal(err)
		}
		return request
	}
	first := &databaseOperation{connector: c, resource: tr, data: data}
	request := prepare(first)
	lost := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) { return nil, errors.New("unknown create outcome") })}
	_, _ = lost.Do(request)
	second := &databaseOperation{connector: c, resource: tr, data: data}
	request = prepare(second)
	rejected := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	response, err := rejected.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if !second.journal.Requests[0].Uncertain || second.journal.Requests[0].Rejected {
		t.Fatal("later rejection erased the earlier unknown outcome")
	}
	if err := tr.SetParameters(map[string]any{"distributed_database_id": "different-target"}); err != nil {
		t.Fatal(err)
	}
	changed := &databaseOperation{connector: c, resource: tr, data: data}
	request, _ = http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, changed), http.MethodPost, "https://database.example/databases", strings.NewReader(`{"changed":true}`))
	if err := changed.before(request); err == nil {
		t.Fatal("later rejection allowed correction over an uncertain create")
	}
}

func TestSecretRotationCannotReuseAnOlderRejectedIdentity(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	makeRequest := func(op *databaseOperation, password, token string) *http.Request {
		request, _ := http.NewRequestWithContext(context.WithValue(t.Context(), databaseOperationContextKey{}, op), http.MethodPost, "https://database.example/databases", strings.NewReader(`{"password":"`+password+`"}`))
		request.Header.Set("opc-retry-token", token)
		return request
	}
	calls := 0
	dispatcher := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return &http.Response{StatusCode: 400, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
		}
		return nil, errors.New("unknown outcome of corrected password")
	})}
	rejected := &databaseOperation{connector: c, resource: tr, data: data}
	first := makeRequest(rejected, "first-rejected-secret", "first-token")
	if err := rejected.before(first); err != nil {
		t.Fatal(err)
	}
	response, err := dispatcher.Do(first)
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	uncertain := &databaseOperation{connector: c, resource: tr, data: data}
	second := makeRequest(uncertain, "corrected-secret", "second-token")
	if err := uncertain.before(second); err != nil {
		t.Fatal(err)
	}
	_, _ = dispatcher.Do(second)
	rotatedBack := &databaseOperation{connector: c, resource: tr, data: data}
	third := makeRequest(rotatedBack, "first-rejected-secret", "third-token")
	if err := rotatedBack.before(third); err == nil {
		t.Fatal("old rejected identity bypassed a later uncertain submission")
	}
	if calls != 2 {
		t.Fatal("submitted another create while the corrected request was unresolved")
	}
}

func TestDatabaseRejectedInputsDoNotFillJournal(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	mutations := 0
	rejected := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		mutations++
		return &http.Response{StatusCode: http.StatusBadRequest, Body: http.NoBody}, nil
	})}
	// Changes to a referenced password alter the request without changing
	// the merged resource parameters or the journal's configuration hash.
	for i := range 35 {
		op := &databaseOperation{connector: c, resource: tr, data: data}
		ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
		body := fmt.Sprintf(`{"password":"fixture-%d"}`, i)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/databases", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if err := op.before(req); err != nil {
			t.Fatalf("cannot try new input after %d definite rejections: %v", mutations, err)
		}
		resp, err := rejected.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if !op.journal.allRejected() {
			t.Fatal("test did not record a definitive rejection")
		}
	}
	if mutations != 35 {
		t.Fatalf("got %d submissions, want 35", mutations)
	}
}

func TestDatabaseJournalRejectsStaleWriter(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	first := &databaseOperation{connector: c, resource: tr, data: data}
	stale := &databaseOperation{connector: c, resource: tr, data: data}
	if err := first.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := stale.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	first.journal.Requests = []*databaseRequest{{Fingerprint: "first", Token: "first-token"}}
	if err := first.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	stale.journal.Requests = []*databaseRequest{{Fingerprint: "stale", Token: "stale-token"}}
	if err := stale.save(t.Context()); !errors.Is(err, errDatabaseJournalChanged) {
		t.Fatalf("stale writer replaced operation identity: %v", err)
	}
	if err := stale.write(t.Context(), "", stale.revision.checkpoint); !errors.Is(err, errDatabaseJournalChanged) {
		t.Fatalf("stale writer cleared operation identity: %v", err)
	}
}

func TestAcceptedDatabaseCreateWithoutIDReplaysReceipt(t *testing.T) {
	c, tr, _ := databaseRecoveryFixture(t, false)
	sdk := &schema.Resource{Schema: map[string]*schema.Schema{
		"pending_work_request_id": {Type: schema.TypeString, Computed: true},
	}}
	c.cfg.TerraformResource = sdk
	var calls int
	dispatch := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 202, Header: http.Header{"Opc-Work-Request-Id": {"created-work"}}, Body: io.NopCloser(strings.NewReader("{}"))}, nil
	})}
	for range 2 {
		op := &databaseOperation{connector: c, resource: tr, data: schema.TestResourceDataRaw(t, sdk.Schema, nil)}
		ctx := context.WithValue(t.Context(), databaseOperationContextKey{}, op)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://database.example/distributedDatabases", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		if err := op.before(req); err != nil {
			t.Fatal(err)
		}
		response, err := dispatch.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var body map[string]any
		err = json.NewDecoder(response.Body).Decode(&body)
		_ = response.Body.Close()
		if err != nil || response.Header.Get("opc-work-request-id") != "created-work" || body["id"] != nil {
			t.Fatalf("incorrect create receipt: %v, %v", body, err)
		}
	}
	if calls != 1 {
		t.Fatalf("sent %d create requests, want 1", calls)
	}
}

func TestTerminalDatabaseWorkRequestClearsPendingState(t *testing.T) {
	for _, status := range []string{"FAILED", "CANCELED", "IN_PROGRESS"} {
		t.Run(status, func(t *testing.T) {
			c, tr, _ := databaseRecoveryFixture(t, false)
			tr = &cluster.DistributedDatabase{}
			tr.SetName("database")
			tr.SetUID("database-uid")
			c.kube = fakeclient.NewClientBuilder().WithScheme(c.kube.Scheme()).WithStatusSubresource(tr).WithObjects(tr).Build()
			sdk := &schema.Resource{Schema: map[string]*schema.Schema{
				"pending_work_request_id": {Type: schema.TypeString, Computed: true},
			}}
			c.cfg.TerraformResource = sdk
			data := schema.TestResourceDataRaw(t, sdk.Schema, nil)
			data.SetId("database-ocid")
			if err := data.Set("pending_work_request_id", "previous"); err != nil {
				t.Fatal(err)
			}
			dispatch := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(fmt.Sprintf(`{"status":%q}`, status)))}, nil
			})}
			diagnostics := c.wrap(tr, func(ctx context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://database.example/workRequests/previous", nil)
				response, err := dispatch.Do(req)
				if err != nil {
					return diag.FromErr(err)
				}
				_ = response.Body.Close()
				return diag.FromErr(errors.New("upstream polling error"))
			}, true)(t.Context(), data, nil)
			if !diagnostics.HasError() {
				t.Fatal("lost upstream error")
			}
			got := data.Get("pending_work_request_id")
			if status == "IN_PROGRESS" && got != "previous" || status != "IN_PROGRESS" && got != "" {
				t.Fatalf("unexpected pending work request after %s: %v", status, got)
			}
		})
	}
}

func TestDatabaseCallbackRejectsRevisionNewerThanSnapshot(t *testing.T) {
	c, tr, data := databaseRecoveryFixture(t, false)
	var expected databaseRevision
	if err := restoreDatabaseFixture(t, c, tr, &expected); err != nil {
		t.Fatal(err)
	}
	other := &databaseOperation{connector: c, resource: tr, data: data}
	if err := other.readJournal(t.Context()); err != nil {
		t.Fatal(err)
	}
	other.journal.Requests = []*databaseRequest{{Fingerprint: "new-operation"}}
	if err := other.save(t.Context()); err != nil {
		t.Fatal(err)
	}
	callback := c.wrapAtRevision(tr, func(context.Context, *schema.ResourceData, any) diag.Diagnostics {
		t.Fatal("stale Terraform state reached the provider")
		return nil
	}, &expected, true)
	if diagnostics := callback(t.Context(), data, nil); !diagnostics.HasError() {
		t.Fatal("callback accepted a newer revision than the state snapshot")
	}
}

func TestCanceledDatabaseActionCanFinalizeWithoutReportingSuccess(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(fmt.Sprint(deleting), func(t *testing.T) {
			c, tr, data := databaseRecoveryFixture(t, false)
			if deleting {
				now := metav1.Now()
				tr.SetDeletionTimestamp(&now)
			}
			data.SetId("action-id")
			if err := data.Set("work_request_id", "canceled"); err != nil {
				t.Fatal(err)
			}
			if err := data.Set("action_pending", true); err != nil {
				t.Fatal(err)
			}
			dispatch := databaseDispatcher{next: databaseDispatchFunc(func(*http.Request) (*http.Response, error) {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"status":"CANCELED"}`))}, nil
			})}
			observe := c.wrap(tr, func(ctx context.Context, _ *schema.ResourceData, _ any) diag.Diagnostics {
				req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://database.example/workRequests/canceled", nil)
				response, err := dispatch.Do(req)
				if err != nil {
					return diag.FromErr(err)
				}
				_ = response.Body.Close()
				return diag.FromErr(errors.New("OCI canceled the action"))
			}, true)
			if diagnostics := observe(t.Context(), data, nil); diagnostics.HasError() == deleting {
				t.Fatalf("unexpected observation outcome when deleting=%v: %v", deleting, diagnostics)
			}
			if pending := data.Get("action_pending").(bool); pending == deleting {
				t.Fatalf("unexpected pending state when deleting=%v: %v", deleting, pending)
			}
		})
	}
}
