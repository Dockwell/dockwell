// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"cmp"
	"crypto/rand"
	"maps"
	"net/netip"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	pathPrepareTime  = time.Minute
	pathPreviousTime = 45 * time.Second
)

type failedPathTrial struct {
	path  *spec.FleetMeshPath
	until time.Time
}

type pathTrial struct {
	id       string
	deadline time.Time
	revision int
	paths    map[pathPair]*spec.FleetMeshPath
	agents   map[string]*agentv1.MeshPathLease
	ready    bool
}

// At most one pair (or a coordinated relay move) prepares at once. Repeated
// reports never renew a trial, and a restart requires fresh verification.
func (m *Manager) prepareTrial(s snapshot, candidates map[pathPair]*spec.FleetMeshPath) map[pathPair]*spec.FleetMeshPath {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := s.paths.now
	if active := m.pathTrial; active != nil {
		switch {
		case s.revision != active.revision:
			m.pathTrial = nil
		case !now.Before(active.deadline):
			if m.failedPathTrials == nil {
				m.failedPathTrials = make(map[pathPair]failedPathTrial)
			}
			for pair, path := range active.paths {
				m.failedPathTrials[pair] = failedPathTrial{pathSelection(path), now.Add(pathHold)}
			}
			m.pathTrial = nil
			m.nextPathTrial = now.Add(pathDwell)
		default:
			valid := true
			for pair, proposed := range active.paths {
				if !proto.Equal(pathSelection(proposed), pathSelection(candidates[pair])) {
					valid = false
					break
				}
			}
			if valid {
				return maps.Clone(active.paths)
			}
			m.pathTrial = nil
			m.nextPathTrial = now.Add(pathDwell)
		}
	}
	if now.Before(m.nextPathTrial) || len(candidates) == 0 ||
		slices.ContainsFunc(s.config.GetPaths(), func(p *spec.FleetMeshPath) bool {
			return p.GetSwitchedUnix() != 0 && now.Before(time.Unix(p.GetSwitchedUnix(), 0).Add(pathPreviousTime))
		}) {
		return nil
	}

	pairs := slices.SortedFunc(maps.Keys(candidates), func(a, b pathPair) int {
		// Recover a broken connection before trying an improvement.
		failed := func(p pathPair) int {
			if candidates[p].GetSwitchReason() == fleet.PathFailed {
				return 0
			}
			return 1
		}
		return cmp.Or(cmp.Compare(failed(a), failed(b)), cmp.Compare(a.first, b.first), cmp.Compare(a.second, b.second))
	})
	chosen := pairs[0]
	stage := map[pathPair]*spec.FleetMeshPath{chosen: candidates[chosen]}
	if endpoint := candidates[chosen].GetRelayEndpoint(); candidates[chosen].GetSwitchReason() == fleet.PathRelayMoved {
		for pair, candidate := range candidates {
			if candidate.GetSwitchReason() == fleet.PathRelayMoved && candidate.GetRelayEndpoint() == endpoint {
				stage[pair] = candidate
			}
		}
	}

	trial := &pathTrial{
		id: rand.Text(), deadline: now.Add(pathPrepareTime).Truncate(time.Second), revision: s.revision,
		paths: stage, agents: make(map[string]*agentv1.MeshPathLease),
	}
	member := s.membersInFleet()
	relay := member[s.config.GetRelayServer()]
	lease := func(id string) *agentv1.MeshPathLease {
		if trial.agents[id] == nil {
			trial.agents[id] = &agentv1.MeshPathLease{Id: trial.id, ExpiresUnix: trial.deadline.Unix()}
		}
		return trial.agents[id]
	}
	for _, pair := range pairs {
		selected := stage[pair]
		if selected == nil {
			continue
		}
		lease(pair.first)
		lease(pair.second)
		for _, key := range s.pathKeys(selected, relay) {
			from, to := lease(key.from), lease(key.to)
			pub := member[key.to].GetPublicKey()
			if key.kind == fleet.PathRelay {
				pub = relay.GetTransitPublicKey()
			}
			if slices.ContainsFunc(from.GetVerifyPeers(), func(p *agentv1.MeshPathVerificationPeer) bool {
				return p.GetEndpoint() == key.endpoint
			}) {
				continue
			}
			if len(from.GetVerifyPrivateKey()) == 0 {
				scratch, err := wgtypes.GeneratePrivateKey()
				if err != nil {
					return nil
				}
				from.VerifyPrivateKey = scratch[:]
			}
			scratch, err := wgtypes.NewKey(from.GetVerifyPrivateKey())
			if err != nil {
				return nil
			}
			scratchPub := scratch.PublicKey()
			from.VerifyPeers = append(from.VerifyPeers, &agentv1.MeshPathVerificationPeer{PublicKey: pub, Endpoint: key.endpoint})
			if key.kind == fleet.PathRelay {
				to.TransitReceiveKeys = append(to.TransitReceiveKeys, scratchPub[:])
			} else {
				to.ReceiveKeys = append(to.ReceiveKeys, scratchPub[:])
			}
		}
	}
	m.pathTrial = trial
	return maps.Clone(trial.paths)
}

func (m *Manager) verifiedSelection(path *spec.FleetMeshPath, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.pathTrial
	return t != nil && t.ready && now.Before(t.deadline) &&
		proto.Equal(pathSelection(t.paths[pairOf(path.GetFirstServer(), path.GetSecondServer())]), pathSelection(path))
}

// The transit client has a single relay WireGuard peer. During a relay address
// change both receive addresses are kept while all clients still send to the old one.
func armTransit(transit *agentv1.MeshTransit, path *spec.FleetMeshPath) {
	if path.GetKind() != fleet.PathRelay || len(transit.GetPeers()) != 1 || !transit.GetPeers()[0].GetKeepAlive() {
		return
	}
	p := transit.GetPeers()[0]
	addr, err := netip.ParseAddrPort(path.GetRelayEndpoint())
	if err != nil {
		return
	}
	ip := addr.Addr().String()
	if ip != p.GetOuterAddress() && !slices.Contains(p.GetAlternateOuterAddresses(), ip) {
		p.AlternateOuterAddresses = append(p.AlternateOuterAddresses, ip)
	}
}

type probeStability struct {
	since, latest time.Time
	grant         string
}

// A preferred direction has to stay good across probe rounds. A new grant,
// explicit failure or gap in corroboration starts its recovery hold again.
func (m *Manager) stablePathProbes(s snapshot) map[pathProbeKey]probeStability {
	next := make(map[pathProbeKey]probeStability)
	for key, row := range s.paths.results {
		if row.GetOutcome() != fleet.ProbePassed {
			continue
		}
		checked := time.Unix(row.GetCheckedUnix(), 0)
		prior := m.stableProbes[key]
		if prior.grant != row.GetGrantId() || s.paths.now.Sub(prior.latest) > 50*time.Second {
			prior = probeStability{}
		}
		if s.sampleCount(key, true) == 0 {
			// The sender's result and receiver's receipt can arrive separately.
			if !prior.since.IsZero() && s.paths.now.Sub(checked) <= 15*time.Second {
				next[key] = prior
			}
			continue
		}
		if prior.since.IsZero() {
			prior = probeStability{since: checked, grant: row.GetGrantId()}
		}
		prior.latest = checked
		next[key] = prior
	}
	m.stableProbes = next
	return next
}
