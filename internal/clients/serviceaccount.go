/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	xpv1 "github.com/crossplane/crossplane-runtime/v2/apis/common/v1"
	"github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/golang/groupcache/lru"
	ociprovider "github.com/oracle/terraform-provider-oci/oci"
	authenticationv1 "k8s.io/api/authentication/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	namespacedv1beta1 "github.com/oracle/provider-oci/apis/namespaced/v1beta1"
)

const serviceAccountRequestTimeout = 10 * time.Second

type serviceAccountCredentials struct {
	lifetime context.Context
	reader   client.Reader
	tokens   coreclient.CoreV1Interface
	retries  *serviceAccountRetryCache
}

// WithServiceAccountCredentials enables namespace-local TokenRequests and
// supplies the manager's uncached reader for ProviderConfig credential lookups.
func WithServiceAccountCredentials(lifetime context.Context, reader client.Reader, tokens coreclient.CoreV1Interface) SetupOption {
	return func(o *setupOptions) {
		o.credentialReader = reader
		o.serviceAccounts = serviceAccountCredentials{lifetime: lifetime, reader: reader, tokens: tokens}
	}
}

type providerAuthentication struct {
	options  ociprovider.InProcessOptions
	identity string
}

// Failed SDK configurations never reach the provider metadata cache. Keep
// retry state across setup calls without retaining their JWTs or OCI clients.
type serviceAccountRetryCache struct {
	mu       sync.Mutex
	failures *lru.Cache
	active   map[string]*serviceAccountRetry
}

func newServiceAccountRetryCache(size int) *serviceAccountRetryCache {
	return &serviceAccountRetryCache{
		failures: lru.New(max(1, size)),
		active:   make(map[string]*serviceAccountRetry),
	}
}

// Count waiters before taking the identity lock. Another identity can evict
// idle failure history, but cannot split a request and its waiters across locks.
func (c *serviceAccountRetryCache) acquire(identity string) *serviceAccountRetry {
	c.mu.Lock()
	retry := c.active[identity]
	if retry == nil {
		if previous, ok := c.failures.Get(identity); ok {
			retry = previous.(*serviceAccountRetry)
			c.failures.Remove(identity)
		} else {
			retry = &serviceAccountRetry{}
		}
		c.active[identity] = retry
	}
	retry.users++
	c.mu.Unlock()

	retry.mu.Lock()
	return retry
}

func (c *serviceAccountRetryCache) release(identity string, retry *serviceAccountRetry) {
	c.mu.Lock()
	retry.users--
	if retry.users == 0 {
		delete(c.active, identity)
		if retry.lastError != nil {
			c.failures.Add(identity, retry)
		}
	}
	retry.mu.Unlock()
	c.mu.Unlock()
}

type serviceAccountRetry struct {
	users       int // protected by the cache mutex
	mu          sync.Mutex
	nextAttempt time.Time
	backoff     time.Duration
	lastError   error
}

// CommonCredentialExtractor requires a client.Client. Override only its Get
// so a named credential lookup does not start a cluster-wide Secret informer.
type credentialSecretClient struct {
	client.Client
	reader client.Reader
}

func (c credentialSecretClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	return c.reader.Get(ctx, key, obj, opts...)
}

func (o setupOptions) configuration(ctx context.Context, kube client.Client, pc resolvedProviderConfig) (map[string]any, providerAuthentication, error) {
	if pc.spec.Credentials.Source == namespacedv1beta1.CredentialsSourceServiceAccount {
		return o.serviceAccounts.configuration(ctx, pc)
	}
	if pc.spec.Credentials.ServiceAccountRef != nil || pc.spec.Region != "" {
		return nil, providerAuthentication{}, fmt.Errorf("serviceAccountRef and spec.region are only supported with ServiceAccount credentials")
	}
	if pc.spec.Credentials.Source == xpv1.CredentialsSourceSecret && o.credentialReader != nil {
		kube = credentialSecretClient{Client: kube, reader: o.credentialReader}
	}
	data, err := resource.CommonCredentialExtractor(ctx, pc.spec.Credentials.Source, kube, pc.spec.Credentials.CommonCredentialSelectors)
	if err != nil {
		return nil, providerAuthentication{}, fmt.Errorf("%s: %w", errExtractCredentials, err)
	}
	ociCreds := map[string]string{}
	if err := json.Unmarshal(data, &ociCreds); err != nil {
		return nil, providerAuthentication{}, fmt.Errorf("%s: %w", errUnmarshalCredentials, err)
	}
	return providerConfigurationFromCredentials(ociCreds), providerAuthentication{}, nil
}

func validateServiceAccountCredentials(pc resolvedProviderConfig) error {
	if pc.namespace == "" {
		return fmt.Errorf("ServiceAccount credentials require a namespaced ProviderConfig")
	}
	if pc.uid == "" {
		return fmt.Errorf("ProviderConfig has empty UID")
	}
	c := pc.spec.Credentials
	if c.ServiceAccountRef == nil || len(validation.IsDNS1123Subdomain(c.ServiceAccountRef.Name)) != 0 {
		return fmt.Errorf("ServiceAccount credentials require a valid name-only serviceAccountRef")
	}
	if c.SecretRef != nil || c.Env != nil || c.Fs != nil {
		return fmt.Errorf("ServiceAccount credentials cannot include secretRef, env or fs")
	}
	if len(validation.IsDNS1123Label(pc.spec.Region)) != 0 {
		return fmt.Errorf("ServiceAccount credentials require a valid OCI spec.region")
	}
	return nil
}

func (s serviceAccountCredentials) configuration(ctx context.Context, pc resolvedProviderConfig) (map[string]any, providerAuthentication, error) {
	if err := validateServiceAccountCredentials(pc); err != nil {
		return nil, providerAuthentication{}, err
	}
	if s.lifetime == nil || s.reader == nil || s.tokens == nil {
		return nil, providerAuthentication{}, fmt.Errorf("ServiceAccount token client is not configured")
	}
	key := types.NamespacedName{Namespace: pc.namespace, Name: pc.spec.Credentials.ServiceAccountRef.Name}
	sa := &corev1.ServiceAccount{}
	readCtx, cancel := context.WithTimeout(ctx, serviceAccountRequestTimeout)
	defer cancel()
	if err := s.reader.Get(readCtx, key, sa); err != nil {
		return nil, providerAuthentication{}, serviceAccountAPIError("read", key, err)
	}
	if sa.UID == "" || sa.DeletionTimestamp != nil {
		return nil, providerAuthentication{}, fmt.Errorf("ServiceAccount %s is missing a UID or is being deleted", key)
	}
	identity, err := providerConfigurationHash(map[string]any{
		"providerConfigUID": pc.uid, "namespace": key.Namespace, "serviceAccount": key.Name, "serviceAccountUID": string(sa.UID),
	})
	if err != nil {
		return nil, providerAuthentication{}, err
	}
	p := &serviceAccountTokenProvider{
		credentials: s, key: key, uid: sa.UID, identity: identity, now: time.Now,
		jitter: func() float64 { return rand.Float64() },
	}
	return map[string]any{credentialKeyAuth: "OKEWorkloadIdentity", credentialKeyRegion: pc.spec.Region},
		providerAuthentication{identity: identity, options: ociprovider.InProcessOptions{OKEWorkloadIdentityTokenProvider: p}}, nil
}

// serviceAccountTokenProvider is retained by cached OCI clients. Refreshes are
// lazy and serialized per identity; raw JWTs never enter Terraform configuration.
type serviceAccountTokenProvider struct {
	credentials serviceAccountCredentials
	key         types.NamespacedName
	uid         types.UID
	now         func() time.Time
	jitter      func() float64
	mu          sync.Mutex
	identity    string
	token       string
	refreshAt   time.Time
	expiresAt   time.Time
}

func (p *serviceAccountTokenProvider) ServiceAccountToken() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if err := p.credentials.lifetime.Err(); err != nil {
		return "", fmt.Errorf("ServiceAccount token provider is shutting down")
	}
	now := p.now()
	if p.token != "" && now.Before(p.refreshAt) && now.Before(p.expiresAt) {
		return p.token, nil
	}
	retry := p.credentials.retries.acquire(p.identity)
	defer p.credentials.retries.release(p.identity, retry)
	if p.now().Before(retry.nextAttempt) {
		return "", retry.lastError
	}
	token, expiry, err := p.requestToken()
	if err != nil {
		// Fail closed, including when a refresh fails while the previous token
		// remains valid. Bound repeated failures without retaining API bodies.
		retry.backoff = min(max(retry.backoff*2, time.Second), 30*time.Second)
		retry.nextAttempt = p.now().Add(retry.backoff)
		retry.lastError = err
		return "", err
	}
	now = p.now()
	lifetime := expiry.Sub(now)
	p.token, p.expiresAt = token, expiry
	// Refresh between 70 and 80 percent of the granted lifetime. OCI renewal
	// may ask later; requestToken then obtains a new JWT before the exchange.
	p.refreshAt = now.Add(time.Duration(float64(lifetime) * (0.7 + 0.1*p.jitter())))
	retry.nextAttempt, retry.backoff, retry.lastError = time.Time{}, 0, nil
	return token, nil
}

func (p *serviceAccountTokenProvider) requestToken() (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(p.credentials.lifetime, serviceAccountRequestTimeout)
	defer cancel()
	sa := &corev1.ServiceAccount{}
	if err := p.credentials.reader.Get(ctx, p.key, sa); err != nil {
		return "", time.Time{}, serviceAccountAPIError("read", p.key, err)
	}
	if sa.UID != p.uid || sa.DeletionTimestamp != nil {
		return "", time.Time{}, fmt.Errorf("ServiceAccount %s was replaced or is being deleted; resolve its ProviderConfig again", p.key)
	}
	// Match the API-server audience used by the existing OKE CCM flow. Tokens
	// are requested for the tenant account, not bound to the provider's Pod.
	request := &authenticationv1.TokenRequest{Spec: authenticationv1.TokenRequestSpec{ExpirationSeconds: new(int64(3600))}}
	response, err := p.credentials.tokens.ServiceAccounts(p.key.Namespace).CreateToken(ctx, p.key.Name, request, metav1.CreateOptions{})
	if err != nil {
		return "", time.Time{}, serviceAccountAPIError("request token for", p.key, err)
	}
	if response == nil {
		return "", time.Time{}, fmt.Errorf("ServiceAccount token request returned an empty response")
	}
	jwtExpiry, err := p.validateTokenIdentity(response.Status.Token)
	if err != nil {
		return "", time.Time{}, err
	}
	expiry := response.Status.ExpirationTimestamp.Time
	if expiry.IsZero() {
		return "", time.Time{}, fmt.Errorf("ServiceAccount token response is missing its expiration")
	}
	if jwtExpiry.Before(expiry) {
		expiry = jwtExpiry
	}
	if expiry.Sub(p.now()) < time.Minute {
		return "", time.Time{}, fmt.Errorf("ServiceAccount token lifetime is too short")
	}
	return response.Status.Token, expiry, nil
}

// TLS and Kubernetes authenticate the TokenRequest response. These claim checks
// bind it to the selected UID across a deletion/recreation race; they are not a
// substitute for OCI's signature and audience verification.
func (p *serviceAccountTokenProvider) validateTokenIdentity(token string) (time.Time, error) {
	invalid := fmt.Errorf("ServiceAccount token response has invalid identity or expiration claims")
	if len(token) > 128*1024 {
		return time.Time{}, invalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, invalid
	}
	data, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, invalid
	}
	var claims struct {
		Subject    string `json:"sub"`
		Expiry     int64  `json:"exp"`
		Kubernetes struct {
			Namespace      string `json:"namespace"`
			ServiceAccount struct {
				Name string    `json:"name"`
				UID  types.UID `json:"uid"`
			} `json:"serviceaccount"`
		} `json:"kubernetes.io"`
	}
	if json.Unmarshal(data, &claims) != nil || claims.Expiry <= 0 ||
		claims.Subject != "system:serviceaccount:"+p.key.Namespace+":"+p.key.Name ||
		claims.Kubernetes.Namespace != p.key.Namespace || claims.Kubernetes.ServiceAccount.Name != p.key.Name || claims.Kubernetes.ServiceAccount.UID != p.uid {
		return time.Time{}, invalid
	}
	return time.Unix(claims.Expiry, 0), nil
}

func serviceAccountAPIError(action string, key types.NamespacedName, err error) error {
	reason := "API request failed"
	switch {
	case apierrors.IsForbidden(err):
		reason = "access denied; check namespace-local ServiceAccount RBAC"
	case apierrors.IsNotFound(err):
		reason = "not found"
	case apierrors.IsTooManyRequests(err):
		reason = "API request throttled"
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		reason = "API request canceled or timed out"
	}
	return fmt.Errorf("cannot %s ServiceAccount %s: %s", action, key, reason)
}
