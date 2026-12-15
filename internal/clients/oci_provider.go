/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"context"
	"fmt"
	"maps"

	upjetterraform "github.com/crossplane/upjet/v2/pkg/terraform"
	sdkterraform "github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
	ociprovider "github.com/oracle/terraform-provider-oci/oci"

	"github.com/oracle/provider-oci/internal/psql"
)

func setFrameworkProvider(ps *upjetterraform.Setup) {
	ps.FrameworkProvider = ociprovider.New()
}

func (c *providerMetaCache) getOrConfigureProviderMeta(ctx context.Context, uid string, cfg map[string]any, psqlDbSystem bool) (any, error) {
	cfgHash, err := inProcessProviderConfigurationHash(cfg)
	if err != nil {
		return nil, err
	}
	if psqlDbSystem {
		// Give the PostgreSQL client its own cache entry so it can be configured before use.
		uid += "/psql-db-system"
	}
	return c.getOrCreate(ctx, uid, cfgHash, func() (any, error) {
		p := ociprovider.ProviderForConfiguration()
		diags := p.Configure(ctx, sdkterraform.NewResourceConfigRaw(cfg))
		if diags.HasError() {
			return nil, fmt.Errorf("cannot configure OCI provider: %v", diags)
		}
		providerMeta := p.Meta()
		if providerMeta == nil {
			return nil, fmt.Errorf("OCI provider Configure succeeded but returned nil meta")
		}
		if psqlDbSystem {
			if err := psql.ConfigureResetRetryToken(providerMeta); err != nil {
				return nil, fmt.Errorf("cannot configure PostgreSQL reset retries: %w", err)
			}
		}
		return providerMeta, nil
	})
}

func inProcessProviderConfigurationHash(cfg map[string]any) (string, error) {
	fileCredentialFingerprint, err := ociprovider.InProcessFileCredentialFingerprint(cfg)
	if err != nil {
		return "", fmt.Errorf("cannot fingerprint OCI file-backed credentials: %w", err)
	}
	hashInput := maps.Clone(cfg)
	if hashInput == nil {
		hashInput = map[string]any{}
	}
	hashInput["__in_process_file_credential_fingerprint"] = fileCredentialFingerprint
	return providerConfigurationHash(hashInput)
}
