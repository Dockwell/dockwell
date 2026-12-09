// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"testing"

	"google.golang.org/protobuf/proto"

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

// After the control plane restarts, an app's server keeps a path its agent
// reports holding, before the database's agent is heard (the review's M1); a path
// that changes, as a new pin does, waits for the database's end again (L3).
func TestAPathTheAppHoldsSurvivesARestart(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps", DatabaseAddress: "10.112.16.10"}
	derived := func(p *agentv1.MeshPortPath) map[string][]*agentv1.MeshPortPath {
		return map[string][]*agentv1.MeshPortPath{"web": {p}, "vps": {p}}
	}
	m := &Manager{
		streams: map[string]*stream{"web": {}},
		reports: map[string]*agentv1.MeshReport{"web": {PortPaths: []*agentv1.MeshPortPathState{{Key: "env_APP/db", Ok: true}}}},
	}
	if got := m.databaseEndFirst(derived(path)); len(got["web"]) != 1 {
		t.Fatalf("after a restart the app's server lost its path: %v", got)
	}
	m.streams["web"].last = &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}
	m.streams["vps"] = &stream{applied: &agentv1.MeshDesired{PortPaths: []*agentv1.MeshPortPath{path}}}
	moved := proto.CloneOf(path)
	moved.DatabaseAddress = "10.112.16.11"
	if got := m.databaseEndFirst(derived(moved)); len(got["web"]) != 0 || len(got["vps"]) != 1 {
		t.Fatalf("a path with a new pin went to the app's server before the database's: %v", got)
	}
}

// A path goes to neither end where either agent can't keep port paths, so no step
// waits on one, and an old agent never holds half of it (the review's H4).
func TestAPathAnAgentCantKeepGoesToNeitherEnd(t *testing.T) {
	path := &agentv1.MeshPortPath{Key: "env_APP/db", AppServer: "web", DatabaseServer: "vps"}
	other := &agentv1.MeshPortPath{Key: "env_APP/cache", AppServer: "web2", DatabaseServer: "vps"}
	derived := map[string][]*agentv1.MeshPortPath{"web": {path}, "web2": {other}, "vps": {path, other}}
	m := &Manager{portSupport: func(server string) bool { return server != "web" }}
	got := m.keptByBoth(derived)
	if len(got["web"]) != 0 || len(got["vps"]) != 1 || got["vps"][0].GetKey() != "env_APP/cache" || len(got["web2"]) != 1 {
		t.Fatalf("with web's agent behind, the paths went to %v", got)
	}
	m.portSupport = nil
	if got := m.keptByBoth(derived); len(got["web"]) != 1 || len(got["vps"]) != 2 {
		t.Fatalf("with every agent current: %v", got)
	}
}
