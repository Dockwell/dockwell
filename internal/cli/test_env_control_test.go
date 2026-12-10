// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"testing"

	"github.com/dockwell/dockwell/internal/serve"
)

// internal/cli and internal/serve must parse DOCKWELL_TEST identically so Caddy
// and the panel's listener never disagree on whether test overrides are active (C6).
func TestDockwellTestParserMatchesServe(t *testing.T) {
	for _, v := range []string{"", "0", "false", "FALSE", "False", " 0", "1", "true", "yes"} {
		if got, want := serve.TestEnvEnabled(v), isSet(v); got != want {
			t.Errorf("value %q: serve.TestEnvEnabled = %v, cli.isSet = %v", v, got, want)
		}
	}
}
