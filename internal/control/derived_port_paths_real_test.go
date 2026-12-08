// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"github.com/dockwell/dockwell/internal/store"
)

// TestDerivedPortPathsOnRealKernel is ADR 0134's port path from end to end of the
// control plane: the policies it derives for a link across servers, once Connect a
// database is applied, go to two real agents in network namespaces, run by the
// agent mesh test binary, which admit the link's reader and nothing else.
func TestDerivedPortPathsOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("private network namespaces need DOCKWELL_TEST_REAL_MESH=1 and NET_ADMIN")
	}
	exe := os.Getenv("DOCKWELL_TEST_MESH_HELPER")
	if exe == "" {
		t.Fatal("set DOCKWELL_TEST_MESH_HELPER to the agent mesh test binary")
	}
	x := newAcrossServers(t, store.SQLite)
	x.connectAcross(t)
	key := x.appEnv + "/db"
	x.waitFor(t, "both servers' policies to carry the path", func() bool {
		return pathOf(x.web.desired(), key) != nil && pathOf(x.vps.desired(), key) != nil
	})
	app, err := protojson.Marshal(x.web.desired())
	if err != nil {
		t.Fatal(err)
	}
	db, err := protojson.Marshal(x.vps.desired())
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]json.RawMessage{"App": app, "Database": db})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "derived.json")
	if err := os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.v", "-test.run=^TestMeshDerivedPortPathsHelper$")
	cmd.Env = append(os.Environ(), "DOCKWELL_DERIVED_PORT_PATHS="+file, "GORACE=atexit_sleep_ms=0")
	out, err := cmd.CombinedOutput()
	t.Logf("the agents:\n%s", out)
	if err != nil {
		t.Fatalf("the agents applying the derived policies: %v", err)
	}
	for _, name := range []string{"", "/a_reader_connects", "/a_reader_resolves_the_name", "/nothing_else_resolves_or_connects"} {
		if !strings.Contains(string(out), "--- PASS: TestMeshDerivedPortPathsHelper"+name+" ") {
			t.Errorf("the agents didn't pass TestMeshDerivedPortPathsHelper%s", name)
		}
	}
}
