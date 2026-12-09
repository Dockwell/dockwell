// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker"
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
	var dialErr error
	dialPort = func(_ context.Context, r portMember, to netip.AddrPort) (time.Duration, error) {
		if r.container != "c1" {
			t.Errorf("dialed from %s", r.container)
		}
		dialed = append(dialed, to)
		return time.Millisecond, dialErr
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
	dialErr = syscall.ETIMEDOUT
	check("env_APP/db", "c1", "shared-db didn't answer its link db on port 5432 within 0.2 s, so the change rolls back. Open private network")
	dialErr = syscall.ECONNREFUSED
	check("env_APP/db", "c1", "shared-db refused its link db on port 5432 within 0.2 s")
	dialErr = nil
	dialed = nil
	check("env_APP/db", "c1", "")
	if len(dialed) != 1 || dialed[0] != netip.MustParseAddrPort("10.112.16.10:5432") {
		t.Errorf("dialed %v, want the resolver's answer on the database's port", dialed)
	}
}

// A link's check reads the port book under the agent's lock, as Docker's events
// and bridge reads write it under the lock: run beside events, it races nothing
// (the fourth check's D1; before, -race reported it, and the runtime stopped on a
// concurrent map read and write).
func TestTheChecksReadTheBookUnderTheLock(t *testing.T) {
	_, db, _, dbLocal := portPathFixture()
	m := &Manager{changed: make(chan struct{}, 1)}
	m.portPaths = resolvePortPaths(db, dbLocal)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := range 300 {
			m.mu.Lock()
			m.ports.add(portMember{
				container: fmt.Sprintf("c%d", i), network: "dddddddddddd0", bridge: dbBridge, port: fmt.Sprintf("veth%d", i),
				mac: "02:00:00:00:01:01", addr: netip.AddrFrom4([4]byte{10, 112, 16, byte(20 + i%200)}), scope: dataScope, service: "other",
			})
			m.mu.Unlock()
		}
	}()
	for range 300 {
		m.checkPorts(t.Context())
	}
	<-done
}

// A read that can't inspect a new reader in time leaves its address unknown, so
// its first lookup waits and then gets SERVFAIL, which resolvers try again, never
// NXDOMAIN, which an app takes as final; a container the read could inspect,
// and that reads no link, is known, and gets NXDOMAIN (the fourth check's D2).
func TestAReadThatCantInspectAReaderLeavesItUnknown(t *testing.T) {
	waitWas := portAnswerWait
	t.Cleanup(func() { portAnswerWait = waitWas })
	portAnswerWait = 100 * time.Millisecond
	web, _, webLocal, _ := portPathFixture()
	e := newFakeEngine(t, "d2")
	e.setup(func() { e.nets[webLocal[0].id] = fakeNet{webLocal[0].id, "app_default", appScope, "10.112.0.0/26"} })
	reader := fakeCon{id: fakeID("rd"), project: "env_app", service: "blog", network: webLocal[0].id, ip: "10.112.0.10", mac: "02:00:00:00:00:10", endpoint: fakeID("ep-rd")}
	other := fakeCon{id: fakeID("ot"), project: "env_app", service: "wiki", network: webLocal[0].id, ip: "10.112.0.11", mac: "02:00:00:00:00:11", endpoint: fakeID("ep-ot")}
	e.setup(func() {
		e.cons[reader.id], e.cons[other.id] = reader, other
		e.slow = map[string]time.Duration{reader.id: 3 * time.Second}
	})
	m := &Manager{changed: make(chan struct{}, 1), Docker: docker.New(e.socket)}
	m.portPaths = resolvePortPaths(web, webLocal)
	// The agent knows the other container's labels from an earlier event, so its
	// outcome doesn't hang on the order Docker lists the two in: a read that
	// waits out the reader's inspection has no time left for another.
	m.portCache.keep(other.id, [2]string{appScope, "wiki"}, other.endpoint, portEnd{port: "veth-ot"})
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	m.readPorts(ctx, "")
	m.mu.Lock()
	_, m.portSets = bindings(m.portPaths, m.ports.members)
	m.publishPortNames()
	m.mu.Unlock()
	name := "shared-db.production.data.dockwell.internal."
	subnet := netip.MustParsePrefix("10.112.0.0/26")
	if _, rcode, ok := m.dns.answerPort(name, subnet, netip.MustParseAddr(reader.ip)); !ok || rcode != dnsmessage.RCodeServerFailure {
		t.Errorf("the reader the read couldn't inspect got %v, ok %v, not SERVFAIL", rcode, ok)
	}
	if _, _, ok := m.dns.answerPort(name, subnet, netip.MustParseAddr(other.ip)); ok {
		t.Error("a container known to read no link wasn't told the name doesn't exist")
	}
}

// The resolver answers a path's readers only once a load holds their set:
// building the rules publishes nothing, a load that fails publishes nothing, and
// the load that commits does (the fourth check's N3).
func TestNamesArePublishedOnlyOnceTheLoadHoldsThem(t *testing.T) {
	root := t.TempDir()
	nft := filepath.Join(root, "usr", "sbin", "nft")
	if err := os.MkdirAll(filepath.Dir(nft), 0o755); err != nil {
		t.Fatal(err)
	}
	const standIn = `#!/bin/sh
case "$1" in
  -f) cat > /dev/null; [ -e "$0.fail" ] && exit 1; exit 0 ;;
  *) exit 1 ;;
esac
`
	if err := os.WriteFile(nft, []byte(standIn), 0o755); err != nil {
		t.Fatal(err)
	}
	web, _, webLocal, _ := portPathFixture()
	m := &Manager{changed: make(chan struct{}, 1), Tools: &hosttool.Runner{Root: root}}
	m.ports.add(reader("c1", "10.112.0.10", "veth1", "02:00:00:00:00:10"))
	name, subnet, source := "shared-db.production.data.dockwell.internal.", netip.MustParsePrefix("10.112.0.0/26"), netip.MustParseAddr("10.112.0.10")
	answered := func() bool {
		address, _, ok := m.dns.answerPort(name, subnet, source)
		return ok && address.IsValid()
	}
	m.mu.Lock()
	rules := m.portRulesFor(web, webLocal)
	m.mu.Unlock()
	if len(rules.paths) != 1 || answered() {
		t.Fatal("building the rules had the resolver answer the reader before a load held its set")
	}
	if err := os.WriteFile(nft+".fail", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	err := m.loadFirewall(t.Context(), nil, "rules\n", "", ingressSockets{})
	m.mu.Unlock()
	if err == nil || answered() {
		t.Fatalf("a load that failed (%v) had the resolver answer the reader", err)
	}
	if err := os.Remove(nft + ".fail"); err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	err = m.loadFirewall(t.Context(), nil, "rules\n", "", ingressSockets{})
	m.mu.Unlock()
	if err != nil || !answered() {
		t.Fatalf("after the load committed (%v), the resolver doesn't answer the reader", err)
	}
}
