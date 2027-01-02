/*
 * Copyright (c) 2027 Oracle and/or its affiliates
 * Licensed under the Apache License, Version 2.0.
 */

package config

import (
	"strings"

	"github.com/hashicorp/terraform-plugin-sdk/v2/terraform"
)

// The SDK plans unknown collection counts for fields omitted by the OCI
// response and the configuration. Some belong to other stage types and
// carry ForceNew, which prevents even an in-place display name update.
func devopsDeploymentDiff(diff *terraform.InstanceDiff, state *terraform.InstanceState, cfg *terraform.ResourceConfig) (*terraform.InstanceDiff, error) {
	if diff == nil || state == nil || state.ID == "" || cfg == nil {
		return diff, nil
	}
	stage := state.Attributes["deploy_stage_type"]
	env := state.Attributes["deploy_environment_type"]
	supportedStage := (stage == "SHELL" || stage == "OKE_HELM_CHART_DEPLOYMENT" || stage == "OKE_DEPLOYMENT") && cfg.Raw["deploy_stage_type"] == stage
	supportedEnvironment := env == "OKE_CLUSTER" && cfg.Raw["deploy_environment_type"] == env
	if !supportedStage && !supportedEnvironment {
		return diff, nil
	}
	for key, d := range diff.Attributes {
		field, suffix, _ := strings.Cut(key, ".")
		if (suffix != "#" && suffix != "%") || d == nil || !d.NewComputed || d.NewRemoved || d.Old != "" || d.New != "" {
			continue
		}
		if _, configured := cfg.Raw[field]; configured {
			continue
		}
		nested := false
		for k := range diff.Attributes {
			if k != key && strings.HasPrefix(k, field+".") {
				nested = true
				break
			}
		}
		if !nested {
			delete(diff.Attributes, key)
		}
	}
	return diff, nil
}
