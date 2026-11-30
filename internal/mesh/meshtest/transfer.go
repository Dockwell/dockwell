// SPDX-License-Identifier: AGPL-3.0-only

package meshtest

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/mesh"
)

// LogFleetTransferState captures the fixture's firewall and TCP state while
// the namespace still exists. An empty namespace PID uses the current one.
func LogFleetTransferState(t *testing.T, node, namespacePID string) {
	t.Helper()
	port := strconv.Itoa(mesh.BuildPort)
	for _, command := range [][]string{
		{"nft", "-nn", "list", "ruleset"},
		{"ss", "-tanp", fmt.Sprintf("( sport = :%s or dport = :%s )", port, port)},
		{"conntrack", "-L", "-p", "tcp", "--dport", port},
	} {
		if namespacePID != "" {
			command = append([]string{"nsenter", "-t", namespacePID, "-n", "--"}, command...)
		}
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 3*time.Second)
		out, err := exec.CommandContext(ctx, command[0], command[1:]...).CombinedOutput() //nolint:gosec // fixed diagnostic commands; the only input is a namespace PID the fixture made
		cancel()
		t.Logf("fleet transfer %s %v (%v):\n%s", node, command, err, out)
	}
}
