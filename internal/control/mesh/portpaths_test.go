// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// The database's server is sent a path first, and the app's server only once the
// database's agent reports a policy that holds it, so a service on the app's
// server that waits for its path starts with both ends open (ADR 0134). A path the
// app's server holds already stays while the database's server is away.
func TestAPathReachesTheAppsServerAfterTheDatabases(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps"}
	derived := func() map[string][]*agentv1.MeshPortPath {
		return map[string][]*agentv1.MeshPortPath{"web": {path}, "vps": {path}}
	}
	m := &Manager{streams: map[string]*stream{"web": {}, "vps": {}}}
	got := m.databaseEndFirst(derived())
	if len(got["vps"]) != 1 || len(got["web"]) != 0 {
		t.Fatalf("before the database's end holds it: %v", got)
	}
	m.streams["vps"].applied = &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}
	got = m.databaseEndFirst(derived())
	if len(got["vps"]) != 1 || len(got["web"]) != 1 {
		t.Fatalf("once the database's end holds it: %v", got)
	}
	// The database's server goes away: the app's server keeps what it was sent.
	m.streams["web"].last = &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}
	delete(m.streams, "vps")
	if got = m.databaseEndFirst(derived()); len(got["web"]) != 1 {
		t.Fatalf("with the database's server away: %v", got)
	}
}
