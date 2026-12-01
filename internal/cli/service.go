// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"context"
	"os"
	"os/exec"
	"time"

	"github.com/dockwell/dockwell/internal/datadir"
)

// serviceTool is how this machine's service manager acts on dockwell, when it
// runs dockwell from the system data directory as root, and not in a test.
func serviceTool(stdio IO, dir datadir.Dir) (name string, args func(verb string) []string) {
	if isSet(stdio.Getenv(envTest)) || dir.Root != datadir.SystemRoot || os.Geteuid() != 0 {
		return "", nil
	}
	if _, err := os.Stat("/etc/systemd/system/dockwell.service"); err == nil {
		if path, err := exec.LookPath("systemctl"); err == nil {
			return path, func(verb string) []string { return []string{verb, "dockwell"} }
		}
	}
	if _, err := os.Stat("/etc/init.d/dockwell"); err == nil {
		if path, err := exec.LookPath("rc-service"); err == nil {
			return path, func(verb string) []string { return []string{"dockwell", verb} }
		}
	}
	return "", nil
}

func runService(stdio IO, dir datadir.Dir, verb string) bool {
	name, args := serviceTool(stdio, dir)
	if name == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	return exec.CommandContext(ctx, name, args(verb)...).Run() == nil //nolint:gosec // the system's service manager
}

func restartService(stdio IO, dir datadir.Dir) string {
	if runService(stdio, dir, "restart") {
		return "Restarted Dockwell's service."
	}
	return ""
}
