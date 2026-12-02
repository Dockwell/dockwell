// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
)

// The Docker job runs this test as a service under both supported init systems.
func TestFleetAddressCapabilityUnderInit(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_FLEET_INIT") != "1" {
		t.Skip("the Docker job starts this test under systemd and OpenRC")
	}
	kernel := &Kernel{Tools: &hosttool.Runner{}}
	if !kernel.Supported() {
		t.Fatal("the service could not install fleet addresses and drain rules")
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
