// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"maps"
	"net/netip"
	"slices"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// sortedPublicKeys returns n distinct public keys in ascending byte order.
func sortedPublicKeys(t *testing.T, n int) []wgtypes.Key {
	t.Helper()
	keys := make([]wgtypes.Key, n)
	for i := range keys {
		private, err := wgtypes.GeneratePrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		keys[i] = private.PublicKey()
	}
	slices.SortFunc(keys, func(a, b wgtypes.Key) int { return bytes.Compare(a[:], b[:]) })
	return keys
}

func TestOnlyTheHigherKeyHoldsItsFirstEchoAndOnlyWithoutASession(t *testing.T) {
	keys := sortedPublicKeys(t, 2)
	low, high := keys[0], keys[1]
	now := time.Date(2026, 12, 7, 0, 34, 49, 0, time.UTC)
	for _, c := range []struct {
		name      string
		handshake time.Time
		holds     bool
	}{
		{"no handshake yet", time.Time{}, true},
		{"a session from 10 s ago", now.Add(-10 * time.Second), false},
		{"a session about to expire", now.Add(-wireGuardRejectAfter + time.Second), false},
		{"keys WireGuard has just rejected", now.Add(-wireGuardRejectAfter), true},
		{"keys rejected long ago", now.Add(-time.Hour), true},
		{"a handshake the clock now puts ahead", now.Add(time.Minute), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := holdsFirstEcho(high, &wgtypes.Peer{PublicKey: low, LastHandshakeTime: c.handshake}, now); got != c.holds {
				t.Fatalf("the higher key holds: %t, want %t", got, c.holds)
			}
			// The lower key's echo always goes at once: it is the one that starts the tunnel.
			if holdsFirstEcho(low, &wgtypes.Peer{PublicKey: high, LastHandshakeTime: c.handshake}, now) {
				t.Fatal("the lower key held its echo")
			}
		})
	}
	if holdsFirstEcho(high, nil, now) {
		t.Fatal("held an echo to a peer WireGuard doesn't have")
	}
	if holdsFirstEcho(high, &wgtypes.Peer{PublicKey: high}, now) {
		t.Fatal("held an echo to its own key")
	}
}

func TestHeldEchoesWaitInTheirOwnGroup(t *testing.T) {
	keys := sortedPublicKeys(t, 4)
	// This end's key is the third: it holds echoes to the two lower keys
	// without a session, and none to the highest.
	self := keys[2]
	now := time.Now()
	peers := []*agentv1.MeshPeer{
		{ServerId: "lower-new", PublicKey: keys[0][:], Address: "10.111.0.1/32"},
		{ServerId: "lower-live", PublicKey: keys[1][:], Address: "10.111.0.2/32"},
		{ServerId: "higher-new", PublicKey: keys[3][:], Address: "10.111.0.4/32"},
		{ServerId: "removed", PublicKey: make([]byte, 32), Address: "10.111.0.5/32"},
	}
	device := &wgtypes.Device{PublicKey: self, Peers: []wgtypes.Peer{
		{PublicKey: keys[3]},
		{PublicKey: keys[1], LastHandshakeTime: now.Add(-20 * time.Second)},
		{PublicKey: keys[0]},
	}}
	index := map[netip.Addr]int{}
	for i, peer := range peers {
		index[netip.MustParsePrefix(peer.GetAddress()).Addr()] = i
	}
	held := heldEchoes(device, peers, index, now)
	if want := map[netip.Addr]bool{netip.MustParseAddr("10.111.0.1"): true}; !maps.Equal(held, want) {
		t.Fatalf("held echoes %v, want %v", held, want)
	}

	later := now.Add(600 * time.Millisecond)
	small := map[netip.Addr]int{}
	for ip := range index {
		small[ip] = 44
	}
	groups := splitEchoes(small, held, now, later)
	if len(groups) != 2 {
		t.Fatalf("%d groups, want one now and one after the hold", len(groups))
	}
	for _, group := range groups {
		_, first := group.sizes[netip.MustParseAddr("10.111.0.1")]
		switch {
		case first && (!group.at.Equal(later) || len(group.sizes) != 1):
			t.Fatalf("the held echo goes at %s with %v", group.at, group.sizes)
		case !first && (!group.at.Equal(now) || len(group.sizes) != 3):
			t.Fatalf("the echoes sent at once go at %s with %v", group.at, group.sizes)
		}
	}
	if got := splitEchoes(map[netip.Addr]int{netip.MustParseAddr("10.111.0.2"): 1440}, held, now, later); len(got) != 1 || !got[0].at.Equal(now) {
		t.Fatalf("a full-size echo over a session waited: %v", got)
	}
	if got := splitEchoes(nil, held, now, later); len(got) != 0 {
		t.Fatalf("no echoes gave %d groups", len(got))
	}
	groups[0].passed[netip.MustParseAddr("10.111.0.2")] = true
	groups[1].passed[netip.MustParseAddr("10.111.0.1")] = true
	if got, want := passedIn(groups), map[netip.Addr]bool{netip.MustParseAddr("10.111.0.1"): true, netip.MustParseAddr("10.111.0.2"): true}; !maps.Equal(got, want) {
		t.Fatalf("passed %v, want %v", got, want)
	}
}

func TestFirstEchoHoldOutlastsARoundTripAndVaries(t *testing.T) {
	seen := map[time.Duration]bool{}
	for range 1000 {
		hold := firstEchoHold()
		if hold < echoTimeout/2 || hold >= echoTimeout {
			t.Fatalf("hold %s outside [%s, %s)", hold, echoTimeout/2, echoTimeout)
		}
		seen[hold] = true
	}
	if len(seen) < 100 {
		t.Fatalf("only %d different holds in 1000", len(seen))
	}
}
