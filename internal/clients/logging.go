/*
Copyright 2026 Oracle and/or its affiliates.
*/

package clients

import (
	"io"
	stdlog "log"

	"github.com/crossplane/crossplane-runtime/v2/pkg/logging"
)

// RedactTerraformDiff prevents Terraform SDK diffs from exposing sensitive values.
func RedactTerraformDiff(log logging.Logger) logging.Logger {
	return diffRedactingLogger{Logger: log}
}

type diffRedactingLogger struct{ logging.Logger }

func (l diffRedactingLogger) Debug(msg string, keysAndValues ...any) {
	if msg == "Diff detected" {
		l.Logger.Debug(msg)
		return
	}
	l.Logger.Debug(msg, keysAndValues...)
}

func (l diffRedactingLogger) WithValues(keysAndValues ...any) logging.Logger {
	return diffRedactingLogger{Logger: l.Logger.WithValues(keysAndValues...)}
}

// configureEmbeddedTerraformLogging suppresses the process-wide standard Go
// logger, which embedded Terraform callbacks use for unredacted request payloads.
// Configure it during setup construction, before reconciliation starts; never
// switch or restore the global writer around individual operations. TF_LOG and
// the controller debug flag must not enable this unfiltered output. Crossplane's
// structured logger and returned Terraform diagnostics are unaffected. This also
// suppresses non-sensitive standard-library log output from other dependencies.
func configureEmbeddedTerraformLogging() {
	stdlog.SetOutput(io.Discard)
}
