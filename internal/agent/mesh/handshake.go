// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	mrand "math/rand/v2"
	"net/netip"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// echoTimeout bounds one inner echo: a WireGuard handshake when there is no
// session yet, and the echo itself.
const echoTimeout = 900 * time.Millisecond

// wireGuardRejectAfter is how long WireGuard keeps a session's keys
// (REJECT_AFTER_TIME). Without a handshake that recent, there is no session.
const wireGuardRejectAfter = 180 * time.Second

// firstEchoDelay says how long an end holds an inner echo that would start a
// WireGuard handshake the other end may be starting too (#1086, ADR 0127).
// An echo that can pass at all has a round trip under half its timeout, so
// within the shortest hold the other end's initiation arrives and is
// answered. The rest is random, which makes it unlikely that a steady skew
// between the two agents lines the two initiations up again.
func firstEchoDelay() time.Duration {
	return echoTimeout/2 + time.Duration(mrand.Int64N(int64(echoTimeout/2))) //nolint:gosec // timing jitter, not security
}

// holdsFirstEcho says whether this end holds its inner echo to peer: the two
// have no WireGuard session, and this end's public key sorts above the
// peer's. keySet is when this agent last gave the interface a new private
// key: the kernel then drops every session but keeps each peer's last
// handshake time, so a handshake from before it is no session either.
//
// Both agents echo on the same events: a policy push, and a probe's result
// and its receipt. If each end sends a handshake initiation before it reads
// the other's, WireGuard drops both answers, since consuming an initiation
// replaces the end's own pending one, and each tries again 5 s later. On one
// kernel, the timer wheel rounds both retries to the same tick more often
// than not, so they can cross again, round after round. When the lower
// key's echo goes first, its initiation is answered, and the held echo
// finds a session. An end with a session sends at once.
func holdsFirstEcho(local wgtypes.Key, peer *wgtypes.Peer, now, keySet time.Time) bool {
	if peer == nil || bytes.Compare(local[:], peer.PublicKey[:]) <= 0 {
		return false
	}
	last := peer.LastHandshakeTime
	return last.IsZero() || now.Sub(last) >= wireGuardRejectAfter || last.Before(keySet)
}

// heldEchoes returns the inner addresses of the peers this end holds its
// echo to, from the device as WireGuard reports it. index maps each inner
// address to its peer in peers.
func heldEchoes(device *wgtypes.Device, peers []*agentv1.MeshPeer, index map[netip.Addr]int, now, keySet time.Time) map[netip.Addr]bool {
	held := make(map[netip.Addr]bool)
	for ip, i := range index {
		if i < 0 || i >= len(peers) {
			continue
		}
		key := peers[i].GetPublicKey()
		for j := range device.Peers {
			if bytes.Equal(device.Peers[j].PublicKey[:], key) {
				if holdsFirstEcho(device.PublicKey, &device.Peers[j], now, keySet) {
					held[ip] = true
				}
				break
			}
		}
	}
	return held
}

// echoGroup is a batch of inner echoes of one size class, sent together at
// one time and bound by one deadline.
type echoGroup struct {
	at     time.Time
	sizes  map[netip.Addr]int
	passed map[netip.Addr]bool
	// rtt is how long each echo that passed took to come back (ADR 0134).
	rtt map[netip.Addr]time.Duration
}

// splitEchoes puts the echoes to held addresses in a group sent at later,
// and the rest in a group sent at now. It leaves out an empty group.
func splitEchoes(sizes map[netip.Addr]int, held map[netip.Addr]bool, now, later time.Time) []*echoGroup {
	groups := [2]*echoGroup{}
	for ip, size := range sizes {
		k, at := 0, now
		if held[ip] {
			k, at = 1, later
		}
		if groups[k] == nil {
			groups[k] = &echoGroup{at: at, sizes: make(map[netip.Addr]int), passed: make(map[netip.Addr]bool), rtt: make(map[netip.Addr]time.Duration)}
		}
		groups[k].sizes[ip] = size
	}
	var out []*echoGroup
	for _, group := range groups {
		if group != nil {
			out = append(out, group)
		}
	}
	return out
}

// passedIn joins the addresses that answered in any of the groups.
// rttIn is each passed echo's round trip, of the groups.
func rttIn(groups []*echoGroup) map[netip.Addr]time.Duration {
	out := make(map[netip.Addr]time.Duration)
	for _, group := range groups {
		for ip, d := range group.rtt {
			out[ip] = d
		}
	}
	return out
}

func passedIn(groups []*echoGroup) map[netip.Addr]bool {
	passed := make(map[netip.Addr]bool)
	for _, group := range groups {
		for ip := range group.passed {
			passed[ip] = true
		}
	}
	return passed
}
