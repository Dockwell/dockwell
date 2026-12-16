// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/cli/apicli"
)

func TestDockerUpgradeLink(t *testing.T) {
	env := map[string]string{apicli.EnvURL: "http://127.0.0.1:7600", "XDG_CONFIG_HOME": t.TempDir()}
	r := run(t, env, "servers", "upgrade-docker", "--selector", "pool:web", "--version", "27.5.1", "--pause", "30s", "--batch", "2", "--no-canary", "--keep-going", "--drain", "--per-pool", "3")
	if r.code != apicli.ExitNeedsPerson || !strings.Contains(r.err, "http://localhost:7600/fleet-actions?action=docker&batch=2&drain=true&keepGoing=true&noCanary=true&pause=0.5&perPool=3&selector=pool%3Aweb&version=27.5.1") {
		t.Fatalf("upgrade-docker = %d: %s %s", r.code, r.out, r.err)
	}
	r = run(t, env, "servers", "upgrade-docker", "--selector", "pool:web", "--per-pool", "0")
	if r.code == exitOK || !strings.Contains(r.err, "positive") {
		t.Fatal(r)
	}
	r = run(t, env, "servers", "upgrade-docker", "--major", "28", "--version", "27.5.1")
	if r.code == exitOK || !strings.Contains(r.err, "--version and --major") {
		t.Fatal(r)
	}
}
