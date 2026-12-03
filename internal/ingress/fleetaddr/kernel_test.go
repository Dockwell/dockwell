// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker"
)

// The Docker job runs this test as a service under both supported init systems.
func TestFleetAddressCapabilityUnderInit(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_FLEET_INIT") != "1" {
		t.Skip("the Docker job starts this test under systemd and OpenRC")
	}
	kernel := &Kernel{Tools: &hosttool.Runner{}}
	if err := Probe(); err != nil {
		t.Fatalf("the init service could not install a namespace address: %v", err)
	}
	if groupRoot() != "" {
		raw, err := os.ReadFile("/proc/self/cgroup")
		if err != nil {
			t.Fatal(err)
		}
		if agentGroup(groupRoot(), string(raw)) != "" && !kernel.Supported() {
			t.Fatal(kernel.Problem())
		}
	}
	if kernel.Supported() && kernel.Problem() != "" {
		t.Fatal(kernel.Problem())
	}
	// Each problem that keeps a host off fleet addresses comes with its code.
	if unspecified := kernel.Reason() == dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED; unspecified != kernel.Supported() {
		t.Fatalf("a host that supports fleet addresses is %t, with code %v for %q", kernel.Supported(), kernel.Reason(), kernel.Problem())
	}
	t.Run("failed route rolls back its address and neighbor", func(t *testing.T) {
		if err := inScratchNetwork(checkRejectedRoute); err != nil {
			t.Fatal(err)
		}
	})
}

func checkRejectedRoute() error {
	bridge := func(name string) (netlink.Link, error) {
		attrs := netlink.NewLinkAttrs()
		attrs.Name = name
		link := &netlink.Bridge{LinkAttrs: attrs}
		if err := netlink.LinkAdd(link); err != nil {
			return nil, err
		}
		return link, netlink.LinkSetUp(link)
	}
	ours, err := bridge("dw-stamp-target")
	if err != nil {
		return err
	}
	theirs, err := bridge("dw-stamp-other")
	if err != nil {
		return err
	}
	address := netip.MustParseAddr("10.233.255.193")
	foreign := endpointRoute(address, theirs.Attrs().Index)
	foreign.Protocol = unix.RTPROT_BOOT
	if err := netlink.RouteAdd(foreign); err != nil {
		return err
	}
	ns, err := os.Open("/proc/thread-self/ns/net")
	if err != nil {
		return err
	}
	defer ns.Close()
	stamp := Stamp{Bridge: ours.Attrs().Index, Link: ours.Attrs().Name, MAC: "02:00:00:00:00:02"}
	if err := ensureStamp(address, stamp, ns); !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("the colliding route returned %w, want EEXIST", err)
	}
	neighbor, err := stampNeighbor(address, stamp)
	if err != nil || neighbor != nil {
		return fmt.Errorf("incomplete stamp left a neighbor: %v, %w", neighbor, err)
	}
	if err := namespaceAddress(ns, address, func(lo netlink.Link, expected *netlink.Addr) error {
		addrs, err := netlink.AddrList(lo, unix.AF_INET)
		if err == nil && slices.ContainsFunc(addrs, func(a netlink.Addr) bool { return a.IP.Equal(expected.IP) }) {
			return errors.New("incomplete stamp left an address on loopback")
		}
		return err
	}); err != nil {
		return err
	}
	routes, err := listFleetRoutes()
	if err != nil || !slices.ContainsFunc(routes, func(r netlink.Route) bool { return sameFleetRoute(r, *foreign) }) {
		return fmt.Errorf("the colliding route changed: %v, %w", routes, err)
	}
	return nil
}

func TestFailedStampCheckpointKeepsThePendingRecord(t *testing.T) {
	const address = "10.233.255.193"
	old := Stamp{Container: "old", Namespace: 1}
	next := Stamp{Container: "next", Namespace: 2}
	k := Kernel{Dir: t.TempDir(), stamps: map[string]Stamp{address: old}, pending: map[string]Stamp{address: next}}
	// A directory in place of the destination makes the atomic rename fail
	// after writing and syncing the proposed new checkpoint.
	if err := os.Mkdir(k.checkpoint(), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := k.commitStamp(address, old, next); err == nil {
		t.Fatal("committed over an invalid checkpoint destination")
	}
	if k.stamps[address] != old || k.pending[address] != next {
		t.Fatalf("the failed commit forgot the previous or pending stamp: %v %v", k.stamps, k.pending)
	}
	if err := os.Remove(k.checkpoint()); err != nil {
		t.Fatal(err)
	}
	if err := k.commitStamp(address, old, next); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(k.Dir, "fleet-stamps.json"))
	if err != nil {
		t.Fatal(err)
	}
	var saved stampCheckpoint
	if err := json.Unmarshal(raw, &saved); err != nil {
		t.Fatal(err)
	}
	if saved.Applied[address] != next || len(saved.Pending) != 0 {
		t.Fatalf("retry did not commit the applied stamp: %+v", saved)
	}
}

func TestIncompleteReplicaInventoryCannotProveWithdrawal(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "docker.sock")
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/version":
			_, _ = io.WriteString(w, `{"ApiVersion":"1.47","MinAPIVersion":"1.24"}`)
		case strings.HasSuffix(r.URL.Path, "/incomplete/json"):
			_, _ = io.WriteString(w, `{"Id":"incomplete"}`)
		case strings.HasSuffix(r.URL.Path, "/exited/json"):
			_, _ = io.WriteString(w, `{"Id":"exited","State":{"Status":"exited"}}`)
		default:
			http.NotFound(w, r)
		}
	})}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() { _ = server.Close() })
	client := docker.New(socket)
	t.Cleanup(client.Close)
	if _, err := liveStampedContainer(t.Context(), client, "incomplete"); err == nil {
		t.Fatal("a partial inspection was treated as a stopped replica")
	}
	for _, id := range []string{"exited", "absent"} {
		if got, err := liveStampedContainer(t.Context(), client, id); err != nil || got != nil {
			t.Fatalf("%s was not confirmed gone: %v %v", id, got, err)
		}
	}
}

func TestFleetCapabilityRejectsCgroupV1(t *testing.T) {
	if got := agentGroup("", "1:name=systemd:/system.slice/dockwell.service\n2:cpu:/dockwell\n"); got != "" {
		t.Fatalf("a cgroup v1 service acquired a v2 selector: %s", got)
	}
}

// A host off fleet addresses for its cgroups says which it lacks (#1039): cgroup v2,
// or a cgroup of the agent's own in it.
func TestFleetCapabilitySaysWhichCgroupItLacks(t *testing.T) {
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "system.slice", "dockwell.service"), 0o750); err != nil {
		t.Fatal(err)
	}
	v1 := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_CGROUP_V1
	shared := dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_AGENT_CGROUP
	for _, c := range []struct {
		name, base, body string
		readErr          error
		want             dockwellv1.FleetAddressReason
	}{
		{name: "no cgroup v2 hierarchy", body: "1:name=systemd:/system.slice/dockwell.service\n", want: v1},
		{name: "an unreadable membership", base: base, readErr: os.ErrPermission, want: v1},
		{name: "the root cgroup, as in a container", base: base, body: "0::/\n", want: shared},
		{name: "a cgroup the hierarchy lacks", base: base, body: "0::/elsewhere\n", want: shared},
		{name: "no cgroup v2 membership", base: base, body: "1:cpu:/dockwell\n", want: shared},
		{name: "a service of its own", base: base, body: "0::/system.slice/dockwell.service\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			problem, reason := cgroupProblem(c.base, c.body, c.readErr)
			if reason != c.want || (problem == "") != (c.want == dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED) {
				t.Errorf("got %q, %v; want %v", problem, reason, c.want)
			}
		})
	}
}

// Past its cgroup, a host off fleet addresses says which check stopped it (#1039's
// review, L4): no scratch network namespace, or no socket matching by cgroup.
func TestFleetCapabilitySaysWhichKernelCheckFailed(t *testing.T) {
	for _, c := range []struct {
		name               string
		probes, classifies bool
		problem            string
		want               dockwellv1.FleetAddressReason
	}{
		{name: "no network privileges", problem: problemNetworkPrivileges, want: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NETWORK_PRIVILEGES},
		{name: "no network privileges, whatever nft says", classifies: true, problem: problemNetworkPrivileges, want: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NETWORK_PRIVILEGES},
		{name: "no socket matching", probes: true, problem: problemSocketMatching, want: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_SOCKET_MATCHING},
		{name: "both", probes: true, classifies: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			problem, reason := kernelProblem(c.probes, c.classifies)
			if problem != c.problem || reason != c.want {
				t.Errorf("got %q, %v; want %q, %v", problem, reason, c.problem, c.want)
			}
		})
	}
}

// A fenced drain whose replica's Docker endpoints moved under it says so with its
// code (#1039's review, L4). A stand-in nft answers for the installed fence.
func TestADrainWhoseEndpointsMovedSaysSoWithItsCode(t *testing.T) {
	root := t.TempDir()
	listing := `{"nftables": [{"table": {"name": "dockwell_fleet", "comment": "witness-1039"}}]}` + "\n"
	if err := os.MkdirAll(filepath.Join(root, "usr", "sbin"), 0o750); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\nprintf '%s' '" + listing + "'\n"
	if err := os.WriteFile(filepath.Join(root, "usr", "sbin", "nft"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(listing))
	target := Target{Address: "10.233.255.193", Environment: "env_one", Service: "web", Ports: []uint32{8080}, Draining: true}
	k := &Kernel{
		Tools:        &hosttool.Runner{Root: root},
		stamps:       map[string]Stamp{target.Address: {}},
		fence:        "elements = { 10.233.255.193 . 8080 }",
		fenceHash:    hex.EncodeToString(sum[:]),
		fenceWitness: "witness-1039",
		// What the fence was built with, which the replica's endpoints no longer give.
		legacy: map[string][]legacyPath{target.Address: {{Dial: netip.MustParseAddrPort("172.18.0.5:8080")}}},
	}
	got, err := k.Status(t.Context(), []Target{target})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Problem != problemEndpointsChanged || got[0].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_ENDPOINTS_CHANGED {
		t.Fatalf("a drain whose endpoints moved read as %+v", got)
	}
}

// A drain whose fence can't be shown says so with its code; a problem from before,
// such as a route conflict, keeps its words, which name what conflicts.
func TestADrainWithoutAFenceSaysSoWithItsCode(t *testing.T) {
	target := Target{Address: "10.233.255.193", Environment: "env_one", Service: "web", Ports: []uint32{8080}, Draining: true}
	k := &Kernel{}
	got, err := k.Status(t.Context(), []Target{target})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Problem != problemFenceUnverified || got[0].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_FENCE_UNVERIFIED {
		t.Fatalf("an unfenced drain read as %+v", got)
	}
	k.rangeProblem = "fleet range 10.233.255.192/26 conflicts with Docker network shop"
	got, err = k.Status(t.Context(), []Target{target})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Problem != k.rangeProblem || got[0].Reason != dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED {
		t.Fatalf("a route conflict read as %+v", got)
	}
}

func TestLegacySocketDiagnosisUsesItsCgroup(t *testing.T) {
	base := groupRoot()
	if base == "" {
		t.Skip("the kernel has no cgroup v2 hierarchy")
	}
	raw, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		t.Fatal(err)
	}
	_, group, found := strings.Cut(string(raw), "0::")
	if !found {
		t.Skip("this process has no cgroup v2 membership")
	}
	var info unix.Stat_t
	if err := unix.Stat(filepath.Join(base, strings.TrimSpace(group)), &info); err != nil {
		t.Fatal(err)
	}
	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	client, err := (&net.Dialer{}).DialContext(t.Context(), "tcp4", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	server, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	dial := netip.MustParseAddrPort(client.RemoteAddr().String())
	peer := netip.MustParseAddrPort(client.LocalAddr().String())
	dials := map[netip.AddrPort]bool{dial: true}
	got, err := socketsInGroups(map[uint64]bool{info.Ino: true}, dials)
	if err != nil || !got[socketPair{local: dial, peer: peer}] {
		t.Fatalf("the socket's cgroup was not reported: %v %v", got, err)
	}
	if got, err := socketsInGroups(nil, dials); err != nil || len(got) != 0 {
		t.Fatalf("an unrelated cgroup counted the socket: %v %v", got, err)
	}
}
