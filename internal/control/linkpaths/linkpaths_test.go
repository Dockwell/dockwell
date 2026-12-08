// SPDX-License-Identifier: AGPL-3.0-only

package linkpaths

import (
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestPathsFollowLinksAndPlacements(t *testing.T) {
	link := Link{
		Key: "env_APP/db", Name: "db", AppEnvironment: "env_APP", Readers: []string{"blog", "worker"}, AppServers: []string{"s1", "s3"},
		DatabaseEnvironment: "env_DATA", DatabaseService: "shared-db", DatabaseServers: []string{"s2"},
		Address: "10.112.16.10", Port: 5432, PrivateName: "shared-db.production.data.dockwell.internal",
		Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
	}
	networks := map[string][]*agentv1.MeshNetwork{
		"s1": {{Scope: "env_OTHER", Subnet: "10.112.0.0/26"}, {Scope: "env_APP", Subnet: "10.112.0.64/26"}},
		"s2": {{Scope: "env_DATA", Subnet: "10.112.16.0/26"}},
	}
	got := Paths([]Link{link}, networks)
	if len(got["s1"]) != 1 || len(got["s2"]) != 1 || len(got["s3"]) != 0 {
		t.Fatalf("paths: %v", got)
	}
	p := got["s1"][0]
	if p.GetAppServer() != "s1" || p.GetAppSubnet() != "10.112.0.64/26" || p.GetAppScope() != "env_APP" || p.GetDatabaseServer() != "s2" ||
		p.GetDatabaseAddress() != "10.112.16.10" || p.GetPort() != 5432 || p.GetDatabaseScope() != "env_DATA" || p.GetDatabaseService() != "shared-db" ||
		len(p.GetReaders()) != 2 || p.GetPrivateName() != link.PrivateName || p.GetKey() != "env_APP/db" {
		t.Fatalf("the app's end: %v", p)
	}

	// On the database's own server, the link network carries it: no path.
	beside := link
	beside.AppServers = []string{"s2"}
	if got := Paths([]Link{beside}, networks); len(got) != 0 {
		t.Fatalf("a reader beside its database: %v", got)
	}
	// Another engine waits for its slice, and an unpinned database has no path.
	for _, l := range []Link{
		func() Link { l := link; l.Engine = resourcev1.LinkEngine_LINK_ENGINE_MYSQL; return l }(),
		func() Link { l := link; l.Address = ""; return l }(),
		func() Link { l := link; l.DatabaseServers = []string{"s2", "s3"}; return l }(),
	} {
		if got := Paths([]Link{l}, networks); len(got) != 0 {
			t.Fatalf("%+v opened %v", l, got)
		}
	}
	if PortOf(resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL) != 5432 {
		t.Fatal("PostgreSQL's port")
	}
}
