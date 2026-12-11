// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
)

func TestAgentDisarmFailoverCLI(t *testing.T) {
	ctx := t.Context()
	dataDir := t.TempDir()
	leaseDir := filepath.Join(dataDir, "agent", "db-leases")

	runCLI := func(args ...string) (string, error) {
		var out bytes.Buffer
		stdio := IO{
			In:  strings.NewReader(""),
			Out: &out,
			Err: &out,
			Getenv: func(k string) string {
				if k == envTest {
					return "1"
				}
				return ""
			},
		}
		cmd, _ := newServerCmd(stdio)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(append([]string{"--data-dir", dataDir}, args...))
		err := cmd.ExecuteContext(ctx)
		return out.String(), err
	}

	// 1. No armed leases -> clean no-op message.
	out, err := runCLI("agent", "disarm-failover")
	if err != nil {
		t.Fatalf("empty disarm-failover failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "No armed automatic database failover leases") {
		t.Fatalf("unexpected output: %s", out)
	}

	// 2. Armed standby -> disarms cleanly without contacting control plane or Docker.
	mgr, err := database.NewFailoverLeaseManager(leaseDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	if _, err := mgr.ArmLease(ctx, &agentv1.PostgresReplicaCall{
		Scope:          "env_1",
		Replica:        &spec.PostgresReplica{DatabaseId: "svc_orders", Service: "orders-db", Port: 5432},
		Operation:      agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE,
		ReplicaAddress: "standby",
		Generation:     3,
		LeaseKey:       key,
	}); err != nil {
		t.Fatal(err)
	}

	out, err = runCLI("agent", "disarm-failover")
	if err != nil {
		t.Fatalf("standby disarm-failover failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "Released standby automatic-failover lease for orders-db") {
		t.Fatalf("unexpected output: %s", out)
	}
	reloaded, err := database.NewFailoverLeaseManager(leaseDir, nil)
	if err != nil {
		t.Fatal(err)
	}
	snap, ok := reloaded.RecordSnapshot("svc_orders")
	if !ok || snap.Armed || snap.HighestGeneration != 3 {
		t.Fatalf("standby record after CLI disarm = %+v (ok=%v)", snap, ok)
	}
}
