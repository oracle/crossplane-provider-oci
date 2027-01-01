/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource/fake"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kubefake "k8s.io/client-go/kubernetes/fake"
	kubetesting "k8s.io/client-go/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	clientfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	namespacedv1beta1 "github.com/oracle/provider-oci/apis/namespaced/v1beta1"
)

func TestProviderConfigSecretRead(t *testing.T) {
	for _, kind := range []string{namespacedv1beta1.ProviderConfigKind, namespacedv1beta1.ClusterProviderConfigKind} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			scheme := runtime.NewScheme()
			if err := namespacedv1beta1.SchemeBuilder.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			if err := corev1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			key := client.ObjectKey{Namespace: "credentials", Name: "oci-config"}
			spec := namespacedv1beta1.ProviderConfigSpec{Credentials: namespacedv1beta1.ProviderCredentials{
				Source: xpv1.CredentialsSourceSecret,
				CommonCredentialSelectors: xpv1.CommonCredentialSelectors{SecretRef: &xpv1.SecretKeySelector{
					SecretReference: xpv1.SecretReference{Namespace: key.Namespace, Name: key.Name}, Key: "config",
				}},
			}}
			meta := metav1.ObjectMeta{Name: "example", UID: "pc"}
			var pc client.Object = &namespacedv1beta1.ClusterProviderConfig{ObjectMeta: meta, Spec: spec}
			if kind == namespacedv1beta1.ProviderConfigKind {
				// Namespaced ProviderConfigs must read from the managed resource's namespace.
				key.Namespace = "tenant-a"
				meta.Namespace = key.Namespace
				pc = &namespacedv1beta1.ProviderConfig{ObjectMeta: meta, Spec: spec}
			}
			kube := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(pc).Build()
			mg := &fake.ModernManaged{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "resource", UID: "resource"},
				TypedProviderConfigReferencer: fake.TypedProviderConfigReferencer{Ref: &xpv1.ProviderConfigReference{Name: pc.GetName(), Kind: kind}}}
			resolved, err := resolveNamespacedProviderConfig(ctx, kube, mg)
			if err != nil {
				t.Fatal(err)
			}
			reads := 0
			reader := clientfake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
				Get: func(_ context.Context, _ client.WithWatch, k client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
					secret, ok := obj.(*corev1.Secret)
					if !ok || k != key {
						t.Fatalf("unexpected API read: %T %v", obj, k)
					}
					reads++
					secret.Data = map[string][]byte{"config": []byte(`{"region":"us-ashburn-1"}`)}
					return nil
				},
			}).Build()
			opts := newSetupOptions(WithServiceAccountCredentials(ctx, reader, nil))
			cfg, _, err := opts.configuration(ctx, kube, resolved)
			if err != nil {
				t.Fatal(err)
			}
			if reads != 1 || cfg[credentialKeyRegion] != "us-ashburn-1" {
				t.Fatalf("expected one named Secret read and the configured region, got %d reads", reads)
			}
		})
	}
}

func tokenForAccount(t *testing.T, key types.NamespacedName, uid types.UID, expiry time.Time) string {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"exp": expiry.Unix(), "sub": "system:serviceaccount:" + key.Namespace + ":" + key.Name,
		"kubernetes.io": map[string]any{"namespace": key.Namespace, "serviceaccount": map[string]any{"name": key.Name, "uid": uid}}})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"RS256"}`)) + "." + base64.RawURLEncoding.EncodeToString(payload) + ".test-signature"
}

func serviceAccountConfig(namespace string) resolvedProviderConfig {
	return resolvedProviderConfig{uid: "pc-" + namespace, namespace: namespace, spec: &namespacedv1beta1.ProviderConfigSpec{
		Region: "us-ashburn-1", Credentials: namespacedv1beta1.ProviderCredentials{Source: namespacedv1beta1.CredentialsSourceServiceAccount,
			ServiceAccountRef: &namespacedv1beta1.ServiceAccountReference{Name: "oci-access"}},
	}}
}

func serviceAccountFixture(t *testing.T) (serviceAccountCredentials, *kubefake.Clientset, client.Client) {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	objects := []client.Object{}
	for _, ns := range []string{"tenant-a", "tenant-b"} {
		objects = append(objects, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: ns, Name: "oci-access", UID: types.UID("sa-" + ns)}})
	}
	reader := clientfake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
	tokens := kubefake.NewClientset()
	options := newSetupOptions(WithServiceAccountCredentials(t.Context(), reader, tokens.CoreV1()))
	return options.serviceAccounts, tokens, reader
}

func TestServiceAccountConfigurationIsolation(t *testing.T) {
	s, _, reader := serviceAccountFixture(t)
	var identities []string
	for _, namespace := range []string{"tenant-a", "tenant-b"} {
		cfg, authentication, err := s.configuration(t.Context(), serviceAccountConfig(namespace))
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg) != 2 || cfg[credentialKeyAuth] != "OKEWorkloadIdentity" || cfg[credentialKeyRegion] != "us-ashburn-1" {
			t.Fatalf("configuration contains unexpected credentials: %v", cfg)
		}
		provider := authentication.options.OKEWorkloadIdentityTokenProvider.(*serviceAccountTokenProvider)
		if provider.key.Namespace != namespace || provider.uid != types.UID("sa-"+namespace) {
			t.Fatalf("wrong tenant identity: %s/%s", provider.key, provider.uid)
		}
		identities = append(identities, authentication.identity)
	}
	if identities[0] == identities[1] {
		t.Fatal("two tenants share an authentication cache identity")
	}
	sa := &corev1.ServiceAccount{}
	key := types.NamespacedName{Namespace: "tenant-a", Name: "oci-access"}
	if err := reader.Get(t.Context(), key, sa); err != nil {
		t.Fatal(err)
	}
	sa.UID = "recreated"
	if err := reader.Update(t.Context(), sa); err != nil {
		t.Fatal(err)
	}
	_, authentication, err := s.configuration(t.Context(), serviceAccountConfig("tenant-a"))
	if err != nil || authentication.identity == identities[0] {
		t.Fatalf("recreated account did not invalidate identity: %v", err)
	}
}

func TestServiceAccountCredentialValidation(t *testing.T) {
	tests := map[string]func(*resolvedProviderConfig){
		"cluster scope":        func(pc *resolvedProviderConfig) { pc.namespace = "" },
		"empty uid":            func(pc *resolvedProviderConfig) { pc.uid = "" },
		"missing reference":    func(pc *resolvedProviderConfig) { pc.spec.Credentials.ServiceAccountRef = nil },
		"namespace in name":    func(pc *resolvedProviderConfig) { pc.spec.Credentials.ServiceAccountRef.Name = "tenant-b/oci-access" },
		"empty region":         func(pc *resolvedProviderConfig) { pc.spec.Region = "" },
		"whitespace region":    func(pc *resolvedProviderConfig) { pc.spec.Region = " " },
		"secret selector":      func(pc *resolvedProviderConfig) { pc.spec.Credentials.SecretRef = &xpv1.SecretKeySelector{} },
		"filesystem selector":  func(pc *resolvedProviderConfig) { pc.spec.Credentials.Fs = &xpv1.FsSelector{} },
		"environment selector": func(pc *resolvedProviderConfig) { pc.spec.Credentials.Env = &xpv1.EnvSelector{} },
	}
	for name, mutate := range tests {
		t.Run(name, func(t *testing.T) {
			pc := serviceAccountConfig("tenant-a")
			mutate(&pc)
			if err := validateServiceAccountCredentials(pc); err == nil {
				t.Fatal("accepted invalid configuration")
			}
		})
	}
	if err := validateServiceAccountCredentials(serviceAccountConfig("tenant-a")); err != nil {
		t.Fatal(err)
	}
}

func TestServiceAccountTokenRenewalCoalescesRequests(t *testing.T) {
	s, tokens, _ := serviceAccountFixture(t)
	_, authentication, err := s.configuration(t.Context(), serviceAccountConfig("tenant-a"))
	if err != nil {
		t.Fatal(err)
	}
	p := authentication.options.OKEWorkloadIdentityTokenProvider.(*serviceAccountTokenProvider)
	now := time.Now().Truncate(time.Second)
	p.now = func() time.Time { return now }
	p.jitter = func() float64 { return 0.5 }
	var requests atomic.Int64
	tokens.PrependReactor("create", "serviceaccounts", func(action kubetesting.Action) (bool, runtime.Object, error) {
		a := action.(kubetesting.CreateActionImpl)
		r := a.GetObject().(*authenticationv1.TokenRequest)
		if a.GetNamespace() != "tenant-a" || a.Name != "oci-access" || a.GetSubresource() != "token" || r.Spec.BoundObjectRef != nil || len(r.Spec.Audiences) != 0 || r.Spec.ExpirationSeconds == nil || *r.Spec.ExpirationSeconds != 3600 {
			t.Errorf("unexpected TokenRequest: %v %+v", a, r.Spec)
		}
		requests.Add(1)
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: tokenForAccount(t, p.key, p.uid, now.Add(time.Hour)), ExpirationTimestamp: metav1.NewTime(now.Add(45 * time.Minute))}}, nil
	})
	var wg sync.WaitGroup
	for range 24 {
		wg.Go(func() {
			if _, err := p.ServiceAccountToken(); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if requests.Load() != 1 || !p.expiresAt.Equal(now.Add(45*time.Minute)) {
		t.Fatalf("requests=%d expiry=%v", requests.Load(), p.expiresAt)
	}
	first, err := p.ServiceAccountToken()
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(34 * time.Minute)
	second, err := p.ServiceAccountToken()
	if err != nil {
		t.Fatal(err)
	}
	if first == second || requests.Load() != 2 {
		t.Fatal("token was not renewed before its server-granted expiration")
	}
	now = now.Add(2 * time.Hour)
	if _, err := p.ServiceAccountToken(); err != nil || requests.Load() != 3 {
		t.Fatalf("lazy renewal after expiry failed: %v", err)
	}
}

func TestServiceAccountBackoffAfterEviction(t *testing.T) {
	s, tokens, kube := serviceAccountFixture(t)
	s.retries = newServiceAccountRetryCache(1)
	now := time.Now().Truncate(time.Second)
	supplier := func(namespace string) *serviceAccountTokenProvider {
		t.Helper()
		_, auth, err := s.configuration(t.Context(), serviceAccountConfig(namespace))
		if err != nil {
			t.Fatal(err)
		}
		p := auth.options.OKEWorkloadIdentityTokenProvider.(*serviceAccountTokenProvider)
		p.now = func() time.Time { return now }
		return p
	}
	retained := supplier("tenant-a")
	requests := 0
	tokens.PrependReactor("create", "serviceaccounts", func(kubetesting.Action) (bool, runtime.Object, error) {
		requests++
		if requests == 1 {
			expiry := now.Add(time.Hour)
			return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{
				Token: tokenForAccount(t, retained.key, retained.uid, expiry), ExpirationTimestamp: metav1.NewTime(expiry),
			}}, nil
		}
		return true, nil, apierrors.NewTooManyRequests("throttled", 0)
	})
	if token, err := retained.ServiceAccountToken(); err != nil || token == "" {
		t.Fatalf("could not prime retained supplier: %v", err)
	}
	now = now.Add(2 * time.Hour)
	checkDenied := func(p *serviceAccountTokenProvider, wantRequests int) {
		t.Helper()
		if token, err := p.ServiceAccountToken(); err == nil || token != "" {
			t.Fatal("throttled supplier returned credentials or no error")
		}
		if requests != wantRequests {
			t.Fatalf("got %d TokenRequests, want %d", requests, wantRequests)
		}
	}
	checkDenied(retained, 2)
	checkDenied(supplier("tenant-b"), 3) // Evict tenant A's failure history.
	current := supplier("tenant-a")
	now = now.Add(time.Second)
	checkDenied(retained, 4)
	checkDenied(current, 4) // The retained supplier established a new deadline for A.
	now = now.Add(2 * time.Second)
	checkDenied(current, 5)
	checkDenied(retained, 5)

	// Hold A's next renewal inside its uncached read while B makes a request.
	// B must be able to proceed, and A's resulting failure must reach all its suppliers.
	now = now.Add(30 * time.Second)
	started, resume := make(chan struct{}), make(chan struct{})
	resumeRead := sync.OnceFunc(func() { close(resume) })
	defer resumeRead()
	retained.credentials.reader = interceptor.NewClient(kube.(client.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			close(started)
			select {
			case <-resume:
				return c.Get(ctx, key, obj, opts...)
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})
	result := make(chan error, 1)
	go func() {
		_, err := retained.ServiceAccountToken()
		result <- err
	}()
	select {
	case <-started:
	case err := <-result:
		t.Fatalf("renewal returned before reading the ServiceAccount: %v", err)
	}
	checkDenied(supplier("tenant-b"), 6)
	calling := make(chan struct{})
	go func() {
		close(calling)
		_, err := current.ServiceAccountToken()
		result <- err
	}()
	<-calling
	resumeRead()
	for range 2 {
		if err := <-result; err == nil {
			t.Fatal("throttled renewal succeeded")
		}
	}
	checkDenied(current, 7)
}

func TestServiceAccountTokenFailuresAreClosedAndSanitized(t *testing.T) {
	for _, kind := range []string{"forbidden", "malformed", "wrong uid", "missing expiry", "expired", "short lifetime", "recreated", "shutdown"} {
		t.Run(kind, func(t *testing.T) {
			s, tokens, reader := serviceAccountFixture(t)
			lifetime, cancel := context.WithCancel(t.Context())
			defer cancel()
			s.lifetime = lifetime
			_, authentication, err := s.configuration(t.Context(), serviceAccountConfig("tenant-a"))
			if err != nil {
				t.Fatal(err)
			}
			p := authentication.options.OKEWorkloadIdentityTokenProvider.(*serviceAccountTokenProvider)
			now := time.Now().Truncate(time.Second)
			p.now = func() time.Time { return now }
			p.jitter = func() float64 { return 0 }
			requests := 0
			tokens.PrependReactor("create", "serviceaccounts", func(action kubetesting.Action) (bool, runtime.Object, error) {
				requests++
				if kind == "forbidden" {
					return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts/token"}, p.key.Name, fmt.Errorf("secretJWT"))
				}
				uid := p.uid
				if kind == "wrong uid" {
					uid = "other"
				}
				exp := now.Add(time.Hour)
				if kind == "expired" {
					exp = now.Add(-time.Minute)
				}
				if kind == "short lifetime" {
					exp = now.Add(10 * time.Second)
				}
				token := tokenForAccount(t, p.key, uid, exp)
				if kind == "malformed" {
					token = "secretJWT"
				}
				status := authenticationv1.TokenRequestStatus{Token: token, ExpirationTimestamp: metav1.NewTime(exp)}
				if kind == "missing expiry" {
					status.ExpirationTimestamp = metav1.Time{}
				}
				return true, &authenticationv1.TokenRequest{Status: status}, nil
			})
			if kind == "recreated" {
				sa := &corev1.ServiceAccount{}
				if err := reader.Get(t.Context(), p.key, sa); err != nil {
					t.Fatal(err)
				}
				sa.UID = "new"
				if err := reader.Update(t.Context(), sa); err != nil {
					t.Fatal(err)
				}
			}
			if kind == "shutdown" {
				cancel()
			}
			for range 2 {
				token, err := p.ServiceAccountToken()
				if err == nil || token != "" || strings.Contains(err.Error(), "secretJWT") {
					t.Fatalf("unsafe token failure: %q %v", token, err)
				}
			}
			if requests > 1 {
				t.Fatalf("failed request was not backed off: %d", requests)
			}
		})
	}
}

func TestServiceAccountCannotBorrowAnotherNamespaceAccount(t *testing.T) {
	s, tokens, reader := serviceAccountFixture(t)
	if err := reader.Delete(t.Context(), &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "oci-access"}}); err != nil {
		t.Fatal(err)
	}
	_, _, err := s.configuration(t.Context(), serviceAccountConfig("tenant-a"))
	if err == nil || !strings.Contains(err.Error(), "not found") || len(tokens.Actions()) != 0 {
		t.Fatalf("fell back to another namespace or pod identity: %v", err)
	}
}

func TestServiceAccountRefreshFailureDoesNotReuseCachedToken(t *testing.T) {
	s, tokens, _ := serviceAccountFixture(t)
	_, authentication, err := s.configuration(t.Context(), serviceAccountConfig("tenant-a"))
	if err != nil {
		t.Fatal(err)
	}
	p := authentication.options.OKEWorkloadIdentityTokenProvider.(*serviceAccountTokenProvider)
	now := time.Now().Truncate(time.Second)
	p.now = func() time.Time { return now }
	p.jitter = func() float64 { return 0 }
	requests := 0
	tokens.PrependReactor("create", "serviceaccounts", func(action kubetesting.Action) (bool, runtime.Object, error) {
		requests++
		if requests > 1 {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "serviceaccounts/token"}, p.key.Name, fmt.Errorf("secretJWT"))
		}
		expiry := now.Add(time.Hour)
		return true, &authenticationv1.TokenRequest{Status: authenticationv1.TokenRequestStatus{Token: tokenForAccount(t, p.key, p.uid, expiry), ExpirationTimestamp: metav1.NewTime(expiry)}}, nil
	})
	if token, err := p.ServiceAccountToken(); err != nil || token == "" {
		t.Fatalf("initial token acquisition failed: %v", err)
	}
	now = now.Add(45 * time.Minute)
	for range 2 {
		if token, err := p.ServiceAccountToken(); err == nil || token != "" || strings.Contains(err.Error(), "secretJWT") {
			t.Fatalf("reused cached credentials or exposed API error: %q %v", token, err)
		}
	}
	if requests != 2 {
		t.Fatalf("failed refresh was not backed off: requests=%d", requests)
	}
}

func TestServiceAccountSetupRejectsCLIWithoutCreatingCredentials(t *testing.T) {
	s, _, kube := serviceAccountFixture(t)
	if err := namespacedv1beta1.SchemeBuilder.AddToScheme(kube.Scheme()); err != nil {
		t.Fatal(err)
	}
	pc := &namespacedv1beta1.ProviderConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "tenant-a", Name: "tenant-oci", UID: "pc-a"}, Spec: *serviceAccountConfig("tenant-a").spec}
	if err := kube.Create(t.Context(), pc); err != nil {
		t.Fatal(err)
	}
	mg := &routedManaged{tfType: "oci_framework", ModernManaged: fake.ModernManaged{
		ObjectMeta:                    metav1.ObjectMeta{Namespace: "tenant-a", Name: "bucket", UID: "managed-a"},
		TypedProviderConfigReferencer: fake.TypedProviderConfigReferencer{Ref: &xpv1.ProviderConfigReference{Name: pc.Name, Kind: namespacedv1beta1.ProviderConfigKind}},
	}}
	setup := TerraformSetupBuilder(WithServiceAccountCredentials(t.Context(), s.reader, s.tokens))
	if _, err := setup(t.Context(), kube, mg); err == nil || !strings.Contains(err.Error(), "ServiceAccount credentials require an embedded SDKv2 or Framework execution route") {
		t.Fatalf("accepted unsupported routing: %v", err)
	}
	setup = TerraformSetupBuilder(WithServiceAccountCredentials(t.Context(), s.reader, s.tokens), WithResourceConfiguration(testMixedResourceConfiguration()))
	configured, err := setup(t.Context(), kube, mg)
	if err != nil || configured.FrameworkProvider == nil || len(configured.Configuration) != 2 {
		t.Fatalf("Framework setup did not retain tenant authentication: %v", err)
	}
}
