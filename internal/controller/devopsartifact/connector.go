// Copyright (c) 2027, Oracle and/or its affiliates.  All rights reserved.

// Package devopsartifact handles opt-in Base64 encoding of INLINE content.
package devopsartifact

import (
	"context"
	"encoding/base64"
	"fmt"
	"slices"
	"unicode/utf8"

	"github.com/crossplane/crossplane-runtime/v2/pkg/reconciler/managed"
	xpresource "github.com/crossplane/crossplane-runtime/v2/pkg/resource"
	"github.com/crossplane/upjet/v2/pkg/config"
	tjcontroller "github.com/crossplane/upjet/v2/pkg/controller"
	"github.com/crossplane/upjet/v2/pkg/terraform"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const encodingAnnotation = "devops.oci.upbound.io/inline-content-encoding"

// NewConnector preserves the default plain text behavior unless the artifact
// explicitly opts in. Never change the configuration shared by other artifacts.
func NewConnector(kube client.Client, store *tjcontroller.OperationTrackerStore, setup terraform.SetupFn, cfg *config.Resource, opts ...tjcontroller.TerraformPluginSDKAsyncOption) managed.ExternalConnecter {
	plain := tjcontroller.NewTerraformPluginSDKAsyncConnector(kube, store, setup, cfg, opts...)
	converted := *cfg
	converted.TerraformConversions = append(slices.Clone(cfg.TerraformConversions), inlineContent{})
	encoded := tjcontroller.NewTerraformPluginSDKAsyncConnector(kube, store, setup, &converted, opts...)
	return managed.ExternalConnectorFn(func(ctx context.Context, mg xpresource.Managed) (managed.ExternalClient, error) {
		if mg.GetAnnotations()[encodingAnnotation] == "base64" {
			return encoded.Connect(ctx, mg)
		}
		return plain.Connect(ctx, mg)
	})
}

// Terraform maps INLINE to an SDK []byte field. Keep the encoded text on
// both sides of the Kubernetes API and pass the decoded command to Terraform.
type inlineContent struct{}

func (inlineContent) Convert(params map[string]any, _ *config.Resource, mode config.Mode) (map[string]any, error) {
	sources, _ := params["deploy_artifact_source"].([]any)
	for _, item := range sources {
		source, _ := item.(map[string]any)
		content, ok := source["base64encoded_content"].(string)
		if !ok || source["deploy_artifact_source_type"] != "INLINE" {
			continue
		}
		if mode == config.FromTerraform {
			source["base64encoded_content"] = base64.StdEncoding.EncodeToString([]byte(content))
			continue
		}
		raw, err := base64.StdEncoding.DecodeString(content)
		if err != nil || !utf8.Valid(raw) {
			// Old status contained raw text. Refresh it by OCID on the first read.
			if id, _ := params["id"].(string); id != "" {
				continue
			}
			return nil, fmt.Errorf("INLINE base64encodedContent must be base64-encoded UTF-8 text")
		}
		source["base64encoded_content"] = string(raw)
	}
	return params, nil
}
