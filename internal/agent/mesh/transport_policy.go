// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"slices"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

func transportAuthorityContinues(previous, next *agentv1.MeshDesired) bool {
	old := previous
	if settled := previous.GetPathLease().GetSettled(); settled != nil &&
		(previous.GetGeneration() == next.GetGeneration() || settled.GetTransit() != nil) {
		old = settled
	}
	if slices.ContainsFunc(transitPeers(previous.GetTransit()), func(p *agentv1.MeshPeer) bool { return p.GetRoaming() }) &&
		!slices.ContainsFunc(transitPeers(next.GetTransit()), func(p *agentv1.MeshPeer) bool { return p.GetRoaming() }) &&
		(previous.GetGeneration() != next.GetGeneration() || next.GetPathLease() != nil) {
		return false
	}
	before, after := old.GetTransit(), next.GetTransit()
	if before == nil || proto.Equal(before, after) {
		return true
	}
	if before.GetAddress() != after.GetAddress() {
		return false
	}
	prior, current := transitPeers(before), transitPeers(after)
	for _, p := range prior {
		if !slices.ContainsFunc(current, func(q *agentv1.MeshPeer) bool {
			return p.GetAddress() == q.GetAddress() && p.GetKeepAlive() == q.GetKeepAlive() &&
				p.GetRoaming() == q.GetRoaming() && bytes.Equal(p.GetPublicKey(), q.GetPublicKey())
		}) {
			return false
		}
	}
	// An address move preserves the client relay key. Its forwarding destinations
	// are installed by the lease, so an aborted apply may keep the old route.
	if len(prior) == 1 && prior[0].GetKeepAlive() {
		return true
	}
	full := func(t *agentv1.MeshTransit) bool {
		return len(t.GetRestrictedPeers()) == 0 && len(t.GetPairs()) == 0
	}
	forwarded := make(map[string]bool, len(after.GetForward()))
	for _, address := range after.GetForward() {
		forwarded[address] = true
	}
	pairs := make(map[[2]string]bool, len(after.GetPairs()))
	for _, pair := range after.GetPairs() {
		a, b := pair.GetFirst(), pair.GetSecond()
		pairs[[2]string{min(a, b), max(a, b)}] = true
	}
	afterFull := full(after)
	allows := func(from, to string) bool {
		if afterFull {
			return forwarded[from] && forwarded[to]
		}
		return pairs[[2]string{min(from, to), max(from, to)}]
	}
	if full(before) {
		for i, from := range before.GetForward() {
			for _, to := range before.GetForward()[i+1:] {
				if !allows(from, to) {
					return false
				}
			}
		}
	} else {
		for _, pair := range before.GetPairs() {
			if !allows(pair.GetFirst(), pair.GetSecond()) {
				return false
			}
		}
	}
	return true
}
