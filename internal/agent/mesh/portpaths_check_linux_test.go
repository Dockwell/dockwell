// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"net/netip"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The step's check from a reader just started (ADR 0134, step 5, the re-check's
// R9): it asks the resolver the link's name as the reader's own address and dials
// that answer, and says why where it can't: a path not held, a container not on
// the path's network, a resolver that doesn't answer it, or a database that
// refuses.
func TestTheStepsCheckResolvesThenDials(t *testing.T) {
	was, dialWas := portPathReach, dialPort
	t.Cleanup(func() { portPathReach, dialPort = was, dialWas })
	portPathReach = 200 * time.Millisecond

	web, _, webLocal, _ := portPathFixture()
	m := &Manager{changed: make(chan struct{}, 1)}
	m.portPaths = resolvePortPaths(web, webLocal)
	m.ports.add(reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10"))
	var dialed []netip.AddrPort
	refuse := false
	dialPort = func(_ context.Context, r portMember, to netip.AddrPort) (time.Duration, error) {
		if r.container != "c1" {
			t.Errorf("dialed from %s", r.container)
		}
		dialed = append(dialed, to)
		if refuse {
			return 0, syscall.ECONNREFUSED
		}
		return time.Millisecond, nil
	}
	check := func(key, container, says string) {
		t.Helper()
		err := m.CheckPortPaths(t.Context(), []string{key}, container)
		if says == "" {
			if err != nil {
				t.Errorf("%s from %s: %v", key, container, err)
			}
			return
		}
		if err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s from %s: %v, want %q", key, container, err, says)
		}
	}

	check("env_APP/cache", "c1", "the private network didn't hold the path of its link cache within 0.2 s, so the change rolls back")
	check("env_APP/db", "c9", "the agent didn't find it on its link db's network within 0.2 s")
	// Before the resolver answers the name to c1, nothing is dialed.
	check("env_APP/db", "c1", "its resolver didn't answer shared-db.production.data.dockwell.internal to it")
	if len(dialed) != 0 {
		t.Fatalf("dialed %v before the resolver answered", dialed)
	}
	_, m.portSets = bindings(m.portPaths, m.ports.members)
	m.publishPortNames()
	refuse = true
	check("env_APP/db", "c1", "shared-db refused its link db within 0.2 s")
	refuse = false
	dialed = nil
	check("env_APP/db", "c1", "")
	if len(dialed) != 1 || dialed[0] != netip.MustParseAddrPort("10.112.16.10:5432") {
		t.Errorf("dialed %v, want the resolver's answer on the database's port", dialed)
	}
}
