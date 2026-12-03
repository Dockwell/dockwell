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

type trialPortBlock struct {
	server string
	port   uint32
}

type failedPathTrial struct {
	path  *spec.FleetMeshPath
	until time.Time
	block trialPortBlock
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
				m.failedPathTrials[pair] = failedPathTrial{path: pathSelection(path), until: now.Add(pathHold), block: s.paths.trialPorts[pair]}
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
	_, pool, err := fleet.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	if err != nil {
		return nil
	}
	scratchKey := func(raw *[]byte) ([]byte, error) {
		if len(*raw) == 0 {
			key, err := wgtypes.GeneratePrivateKey()
			if err != nil {
				return nil, err
			}
			*raw = key[:]
		}
		key, err := wgtypes.NewKey(*raw)
		if err != nil {
			return nil, err
		}
		pub := key.PublicKey()
		return pub[:], nil
	}
	addEcho := func(fromID, toID, endpoint string, mtu uint32) bool {
		from, to := lease(fromID), lease(toID)
		origin, target := member[fromID], member[toID]
		src := fleet.VerificationAddress(pool, origin.GetSlot(), fleet.VerificationSource).String()
		dst := fleet.VerificationAddress(pool, target.GetSlot(), fleet.VerificationDestination)
		pub, err := scratchKey(&from.VerifyPrivateKey)
		if err != nil {
			return false
		}
		from.VerifyAddress = src
		from.VerifyPeers = append(from.VerifyPeers, &agentv1.MeshPathVerificationPeer{
			PublicKey: target.GetPublicKey(), Endpoint: endpoint, EchoAddress: dst.String(), Mtu: mtu,
		})
		to.EchoReceiverAddress = dst.String()
		to.EchoReceivers = append(to.EchoReceivers, &agentv1.MeshPeer{PublicKey: pub, Address: src, RouteMtu: mtu})
		return true
	}
	for _, pair := range pairs {
		selected := stage[pair]
		if selected == nil {
			continue
		}
		lease(pair.first)
		lease(pair.second)
		mtu := fleet.PathMTU(selected.GetKind())
		if selected.GetKind() != fleet.PathRelay {
			for _, key := range s.pathKeys(selected, relay) {
				if !addEcho(key.from, key.to, key.endpoint, mtu) {
					return nil
				}
			}
			continue
		}
		relayLease := lease(relay.GetServerId())
		if relayLease.VerifyTransit == nil {
			relayLease.VerifyTransit = &agentv1.MeshTransit{}
		}
		for _, ends := range [][2]string{{pair.first, pair.second}, {pair.second, pair.first}} {
			fromID, toID := ends[0], ends[1]
			from := lease(fromID)
			local := fleet.VerificationAddress(pool, member[fromID].GetSlot(), fleet.VerificationTransit)
			remote := fleet.VerificationAddress(pool, member[toID].GetSlot(), fleet.VerificationTransit)
			if from.VerifyTransit == nil {
				pub, err := scratchKey(&from.VerifyTransitKey)
				if err != nil {
					return nil
				}
				relayLease.VerifyTransit.RestrictedPeers = append(relayLease.VerifyTransit.RestrictedPeers, &agentv1.MeshPeer{
					PublicKey: pub, Address: local.String(), Roaming: true,
				})
				relayPeer := transitPeer(relay, pool)
				// The trial must never replace the route to the relay on the live link.
				relayPeer.Address = fleet.VerificationAddress(pool, relay.GetSlot(), fleet.VerificationTransit).String()
				relayPeer.Endpoint = cmp.Or(selected.GetRelayEndpoint(), legacyRelayEndpoint(relay))
				relayPeer.KeepAlive = true
				from.VerifyTransit = &agentv1.MeshTransit{Address: local.String(), Peers: []*agentv1.MeshPeer{relayPeer}}
			}
			from.VerifyTransit.Forward = append(from.VerifyTransit.Forward, remote.String())
			if !addEcho(fromID, toID, netip.AddrPortFrom(remote.Addr(), fleet.Port).String(), mtu) {
				return nil
			}
		}
		relayLease.VerifyTransit.Pairs = append(relayLease.VerifyTransit.Pairs, &agentv1.MeshTransitPair{
			First:  fleet.VerificationAddress(pool, member[pair.first].GetSlot(), fleet.VerificationTransit).String(),
			Second: fleet.VerificationAddress(pool, member[pair.second].GetSlot(), fleet.VerificationTransit).String(),
		})
	}
	m.pathTrial = trial
	return maps.Clone(trial.paths)
}

func (m *Manager) verifiedSelection(path *spec.FleetMeshPath, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.pathTrial
	if t == nil || !t.ready || !now.Before(t.deadline) {
		return false
	}
	selection := proto.CloneOf(t.paths[pairOf(path.GetFirstServer(), path.GetSecondServer())])
	if selection == nil {
		return false
	}
	selection.SwitchedUnix = path.GetSwitchedUnix()
	return proto.Equal(selection, path)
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
