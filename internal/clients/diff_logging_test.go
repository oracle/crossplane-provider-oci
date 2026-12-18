/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"bytes"
	"strings"
	"testing"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
)

func TestRedactTerraformDiff(t *testing.T) {
	var out bytes.Buffer
	log := RedactTerraformDiff(logging.NewLogrLogger(zap.New(zap.UseDevMode(true), zap.WriteTo(&out))))
	log = log.WithValues("resource", "db").WithValues("controller", "psql")
	log.Debug("Diff detected", "instanceDiff", "synthetic-old-secret synthetic-new-secret")
	log.Debug("other debug", "detail", "visible")
	log.Info("other info", "detail", "visible")
	got := out.String()
	for _, expected := range []string{"Diff detected", "other debug", "other info", "visible", "resource", "db", "controller", "psql"} {
		if !strings.Contains(got, expected) {
			t.Fatalf("log missing %q: %s", expected, got)
		}
	}
	if strings.Contains(got, "synthetic-old-secret") || strings.Contains(got, "synthetic-new-secret") || strings.Contains(got, "instanceDiff") {
		t.Fatal("diff payload reached debug output")
	}
}
