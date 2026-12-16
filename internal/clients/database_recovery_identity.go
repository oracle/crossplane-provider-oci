/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	ocicommon "github.com/oracle/oci-go-sdk/v65/common"
	ocidatabase "github.com/oracle/oci-go-sdk/v65/distributeddatabase"
)

type databaseConfigBindingKey struct{}

type databaseIdentity struct {
	configUID         string
	configHash        string
	profileConfigHash string
	signingKeyHash    string
	principal         string
	endpoint          string
}

func (id databaseIdentity) key() string {
	if id.signingKeyHash != "" {
		return "v2:" + id.digest(id.profileConfigHash+"\n"+id.signingKeyHash)
	}
	return id.digest(id.configHash)
}

func (id databaseIdentity) digest(configuration string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(id.configUID+"\n"+configuration+"\n"+id.principal+"\n"+id.endpoint)))
}

func (id databaseIdentity) matches(stored string) bool {
	if strings.HasPrefix(stored, "v2:") {
		return stored == id.key()
	}
	// Pre-upgrade receipts only carry the original full configuration digest.
	return stored == id.digest(id.configHash)
}

func (id *databaseIdentity) resolve(ctx context.Context, provider any, resourceType string) error {
	if id.configUID == "" || id.configHash == "" {
		return errors.New("cannot bind OCI recovery without a resolved ProviderConfig")
	}
	clients, ok := provider.(interface{ GetClientWithError(string) (any, error) })
	if !ok {
		return errors.New("OCI provider does not expose the database signer")
	}
	name := "DistributedDbServiceClient"
	if resourceType == privateEndpointResource {
		name = "DistributedDbPrivateEndpointServiceClient"
	} else if strings.Contains(resourceType, "autonomous") {
		name = "DistributedAutonomousDbServiceClient"
	}
	raw, err := clients.GetClientWithError("oci_distributed_database." + name)
	if err != nil {
		return err
	}
	var base *ocicommon.BaseClient
	var source *ocicommon.ConfigurationProvider
	switch sdk := raw.(type) {
	case *ocidatabase.DistributedDbServiceClient:
		base, source = &sdk.BaseClient, sdk.ConfigurationProvider()
	case *ocidatabase.DistributedAutonomousDbServiceClient:
		base, source = &sdk.BaseClient, sdk.ConfigurationProvider()
	case *ocidatabase.DistributedDbPrivateEndpointServiceClient:
		base, source = &sdk.BaseClient, sdk.ConfigurationProvider()
	default:
		return errors.New("unexpected OCI database signer")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base.Host, nil)
	if err != nil || req.URL.Host == "" || base.Signer == nil {
		return errors.New("cannot bind OCI operation recovery to the resolved endpoint and signer")
	}
	// Sign locally to identify the actual SDK principal. The probe is never sent.
	req.Header.Set("Date", time.Now().UTC().Format(http.TimeFormat))
	if err := base.Signer.Sign(req); err != nil {
		return errors.New("cannot resolve the signed OCI principal for operation recovery")
	}
	principal, err := databaseSigningPrincipal(req.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	if id.profileConfigHash != "" {
		// Bind file-backed credentials to the effective signing key, including
		// when a profile supplies an explicit fingerprint for the key.
		if source == nil || *source == nil {
			return errors.New("cannot resolve the OCI profile signing key for recovery")
		}
		key, err := (*source).PrivateRSAKey()
		if err != nil || key == nil {
			return errors.New("cannot resolve the OCI profile signing key for recovery")
		}
		id.signingKeyHash = fmt.Sprintf("%x", sha256.Sum256(x509.MarshalPKCS1PublicKey(&key.PublicKey)))
	}
	id.principal, id.endpoint = principal, req.URL.Scheme+"://"+req.URL.Host
	return nil
}

func (id databaseIdentity) verify(req *http.Request) error {
	principal, err := databaseSigningPrincipal(req.Header.Get("Authorization"))
	if err != nil {
		return err
	}
	if principal != id.principal || req.URL.Scheme+"://"+req.URL.Host != id.endpoint {
		return errors.New("OCI database request signer or endpoint changed during operation recovery")
	}
	return nil
}

// Extract the stable identity from the SDK's locally created signature. Never
// save the authorization header, session token, signature, or ephemeral key.
func databaseSigningPrincipal(authorization string) (string, error) {
	_, value, _ := strings.Cut(authorization, `keyId="`)
	keyID, _, _ := strings.Cut(value, `"`)
	if keyID == "" {
		return "", errors.New("OCI database request has no signing identity")
	}
	token, session := strings.CutPrefix(keyID, "ST$")
	if !session {
		return keyID, nil
	}
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return "", errors.New("OCI database signer returned an invalid security token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("OCI database signer returned invalid security token claims")
	}
	var claims struct {
		Issuer   string `json:"iss"`
		Subject  string `json:"sub"`
		Resource string `json:"res_id"`
		Tenancy  string `json:"res_tenant"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return "", errors.New("OCI database signer returned invalid security token claims")
	}
	if claims.Issuer == "" || !strings.HasPrefix(claims.Resource, "ocid1.") && !strings.HasPrefix(claims.Subject, "ocid1.") {
		return "", errors.New("OCI database security token has no supported stable principal claim")
	}
	return strings.Join([]string{claims.Issuer, claims.Subject, claims.Resource, claims.Tenancy}, "\n"), nil
}
