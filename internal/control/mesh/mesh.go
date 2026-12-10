// SPDX-License-Identifier: AGPL-3.0-only

// Package mesh plans fleet membership and distributes applied WireGuard state.
package mesh

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/linkpaths"
	"github.com/dockwell/dockwell/internal/fault"
	addresses "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const automaticSummary = "Review the fleet private network"

const pathConfirmationsSetting = "mesh.path-confirmations.v1"

// Manager plans membership and sends the reviewed mesh to authenticated agents.
type Manager struct {
	removed        map[string]bool
	db             *store.DB
	engine         *revision.Engine
	fleet          *fleet.Hub
	log            *slog.Logger
	databaseLeases func(context.Context, map[string]string) map[string][]*agentv1.DatabaseLeaseDesired
	wake           chan struct{}
	pathWake       chan struct{}
	// Discovery wires health before Run starts.
	health dnsHealth
	drains sync.Map // store.MeshService -> *dnsDrain
	// mu guards the in-memory policies and reports, including removed. Calls to
	// the ingress keeper, agent streams, health and disk happen outside mu (N25).
	mu            sync.Mutex
	streams       map[string]*stream
	reports       map[string]*agentv1.MeshReport
	pending       string
	pendingConfig *spec.FleetMesh
	acked         map[string]uint64
	// ingress says the fleet ingress paths each server is an end of (ADR 0120), and
	// members is each member as last distributed, for fleet ingress to read.
	ingress          func(server string) []*agentv1.MeshIngress
	members          map[string]Member
	publishedDNS     map[resource.Ref]dnsApp
	dnsLast          map[string][]*agentv1.MeshDNSObservation
	dnsActive        bool
	dnsInputs        map[string][32]byte
	probeSecret      [32]byte
	pathHandoffs     bool
	pathTrial        *pathTrial
	nextPathTrial    time.Time
	stableProbes     map[pathProbeKey]probeStability
	failedPathTrials map[trialFailureKey]time.Time
	// inconclusiveTrials counts recovery proofs that failed without a verdict.
	inconclusiveTrials map[trialFailureKey]int
	pathConfirmations  map[string]map[[32]byte]bool
	removalGeneration  uint64
	// Port paths of links across servers (ADR 0134): where links come from, who
	// keeps them, the links last read, and each pair of servers' round trip.
	portLinks                 PortLinks
	portSupport               PortSupport
	sameEnvironmentPortChecks PortSupport
	lastPortLinks             []linkpaths.Link
	// keptLinks are the links as last kept in the store, read once after a start,
	// and keptSum what was last written there.
	keptLinks map[string]linkpaths.Link
	keptRead  bool
	keptSum   [32]byte
	rtts      map[string]map[string]uint32
	// failing is when this control plane first saw each server's check of a port
	// path fail, by server and path key, kept until a check of it passes (ADR 0134).
	failing map[string]time.Time
	// served is the address each link's unpinned database last served at, by
	// link key, which its readers are checked at while it's placed (ADR 0134).
	served map[string]string
}

// Member is one server of the private network, as last distributed: its address,
// its block, and whether its agent says the tunnel runs.
type Member struct {
	Address netip.Addr
	Block   netip.Prefix
	Running bool
}

// SetIngress has every server's desired policy carry the fleet ingress paths fn
// gives it (ADR 0120). Wake sends them.
func (m *Manager) SetIngress(fn func(server string) []*agentv1.MeshIngress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ingress = fn
}

// SetDatabaseLeases supplies armed automatic-failover UDP 51827 lease peer rules
// for each mesh member (ADR 0137).
func (m *Manager) SetDatabaseLeases(fn func(context.Context, map[string]string) map[string][]*agentv1.DatabaseLeaseDesired) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.databaseLeases = fn
}

// Wake has the private network distributed again soon, as fleet ingress paths
// changed.
func (m *Manager) Wake() { m.signal() }

// Members are the private network's members as last distributed, by server.
func (m *Manager) Members() map[string]Member {
	m.mu.Lock()
	defer m.mu.Unlock()
	return maps.Clone(m.members)
}

// HasPeerPath reports whether both agents hold a mesh policy naming the other
// as a peer. An inner WireGuard path can be direct or carried over the relay.
func (m *Manager) HasPeerPath(a, b string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hasPeer(a, b) && m.hasPeer(b, a)
}

func (m *Manager) hasPeer(server, peer string) bool {
	s := m.streams[server]
	return s != nil && !m.removed[server] && m.reports[server].GetRunning() &&
		slices.ContainsFunc(s.applied.GetPeers(), func(p *agentv1.MeshPeer) bool { return p.GetServerId() == peer })
}

type stream struct {
	send   chan *agentv1.MeshDesired
	last   *agentv1.MeshDesired
	probes *agentv1.MeshPathProbeConfig
	grants map[string]probeGrant
	// Reissued if either reported WireGuard identity changes on this stream.
	probeIdentity string
	sent          time.Time
	// applied is the last policy the agent reported it holds, kept while a newer one
	// is on its way, and reported is the digest it last said, whichever it was.
	applied  *agentv1.MeshDesired
	reported []byte
	heardAny bool
	receipts map[receiptKey]pathReceipt
	samples  map[pathProbeKey]pathSamples
	padded   map[pathProbeKey]pathSamples
	echoes   map[string]echoHistory
}

// heard takes what an agent reports it holds: the policy last sent, the one it
// held before, or, as just after the control plane starts with nothing sent yet,
// one distribute finds it would send. Nothing held, or a policy it doesn't know,
// is none (ADR 0120).
func (s *stream) heard(digest []byte) {
	s.heardAny = true
	s.reported = slices.Clone(digest)
	switch {
	case len(digest) == 0:
		s.applied = nil
	case s.last != nil && bytes.Equal(digest, addresses.PolicyDigest(s.last)):
		s.applied = s.last
	case s.last.GetPathLease().GetSettled() != nil && bytes.Equal(digest, addresses.PolicyDigest(s.last.GetPathLease().GetSettled())):
		s.applied = s.last.GetPathLease().GetSettled()
	case s.applied != nil && bytes.Equal(digest, addresses.PolicyDigest(s.applied)):
	default:
		s.applied = nil
	}
}

// adopt takes d as what the agent holds where that's what it last reported and
// nothing else is held, as just after the control plane starts.
func (s *stream) adopt(d *agentv1.MeshDesired) {
	if s.applied == nil && len(s.reported) > 0 && bytes.Equal(s.reported, addresses.PolicyDigest(d)) {
		s.applied = d
	}
}

type snapshot struct {
	removalGeneration uint64
	confirmationStore []byte
	scopes            map[string]map[string]bool
	// pathScopes are, by server, the environments a link across servers has a
	// reader of placed on it, live or being deployed: the app end of a port path,
	// whose bridge counts before the reader runs (ADR 0134).
	pathScopes     map[string]map[string]bool
	placed         map[string]map[string]bool
	stored         map[string]string
	networks       map[string][]*agentv1.MeshNetwork
	ref            resource.Ref
	revision       int
	config         *spec.FleetMesh
	servers        []*v1.Server
	reports        map[string]*agentv1.MeshReport
	acked          map[string]uint64
	names          map[string]scopeName
	implicit       map[string][]string
	dnsNames       map[string]dnsScope
	dnsServices    []store.MeshService
	dnsReplicas    []dnsReplica
	dnsStored      map[string][]*agentv1.MeshDNSObservation
	dnsHeld        map[string]bool
	transitCapable map[string]bool
	paths          pathInventory
	// portLinks are the links across environments, and portPaths each server's
	// port paths, for this distribution.
	portLinks []linkpaths.Link
	portPaths map[string][]*agentv1.MeshPortPath
}

// New makes the install's private network controller.
func New(db *store.DB, engine *revision.Engine, hub *fleet.Hub, log *slog.Logger) *Manager {
	m := &Manager{
		db: db, engine: engine, fleet: hub, log: log, wake: make(chan struct{}, 1),
		pathWake: make(chan struct{}, 1),
		acked:    map[string]uint64{}, streams: map[string]*stream{}, removed: map[string]bool{}, reports: map[string]*agentv1.MeshReport{},
	}
	_, _ = rand.Read(m.probeSecret[:])
	return m
}

// Connect binds reports to the current authenticated stream and replaces old senders.
func (m *Manager) Connect(ctx context.Context, server string, send func(*agentv1.MeshDesired) error) func(*agentv1.MeshReport) {
	s := &stream{send: make(chan *agentv1.MeshDesired, 1)}
	m.mu.Lock()
	m.streams[server] = s
	if r := m.reports[server]; r.GetSupportsMeshRestrictedPeers() || r.GetSupportsMeshTransitPairs() {
		r = proto.CloneOf(r)
		r.SupportsMeshRestrictedPeers, r.SupportsMeshTransitPairs = false, false
		m.reports[server] = r
	}
	m.mu.Unlock()
	m.signal()
	go m.serve(ctx, server, s, send)
	return func(report *agentv1.MeshReport) {
		if proto.Size(report) > 256*1024 || len(report.GetPublicKey()) > 32 || len(report.GetNetworks()) > 64 ||
			len(report.GetNextPublicKey()) > 32 || len(report.GetTransitPublicKey()) > 32 || len(report.GetNextTransitPublicKey()) > 32 || len(report.GetAllocations()) > 64 || len(report.GetOccupied()) > 512 ||
			len(report.GetPeers()) > addresses.MaxServers || len(report.GetUnavailable()) > 240 || len(report.GetDnsProblem()) > 240 || len(report.GetFirewallGuard()) > 32 ||
			len(report.GetPathReceipts()) > addresses.ProbeBatchSize ||
			len(report.GetPathResults()) > (addresses.MaxServers-1)*addresses.MaxProbeCandidates ||
			report.GetPathResultsDelta() && len(report.GetPathResults()) > addresses.ProbeBatchSize || len(report.GetTailscaleAddresses()) > addresses.MaxTailscaleIPs ||
			len(report.GetPortPaths()) > 4096 {
			report = &agentv1.MeshReport{Unavailable: "the agent sent too much mesh inventory. Summarize its routes or update the agent"}
		}
		m.mu.Lock()
		if m.streams[server] != s {
			m.mu.Unlock()
			return
		}
		now := time.Now()
		var previous []*agentv1.MeshPathProbeResult
		last := m.reports[server]
		if !s.heardAny || !bytes.Equal(last.GetPublicKey(), report.GetPublicKey()) ||
			!bytes.Equal(last.GetTransitPublicKey(), report.GetTransitPublicKey()) {
			s.probeIdentity = rand.Text()
			s.receipts, s.samples, s.padded, s.echoes = nil, nil, nil, nil
		} else {
			previous = last.GetPathResults()
		}
		first := !s.heardAny
		pathProgress := !bytes.Equal(s.reported, report.GetApplied()) || last.GetTrialPassedLease() != report.GetTrialPassedLease()
		s.heard(report.GetApplied())
		echoChanged := s.observePaths(report, now)
		if len(previous) > 0 || len(report.GetPathResults()) > 0 || len(report.GetPathReceipts()) > 0 {
			report = proto.CloneOf(report)
			report.PathResults = mergePathResults(previous, report, s.probes, now)
			report.PathReceipts = nil
		}
		if s.last != nil && bytes.Equal(report.GetApplied(), addresses.PolicyDigest(s.last)) && report.GetGeneration() == s.last.GetGeneration() {
			m.acked[server] = max(m.acked[server], report.GetGeneration())
		} else if len(report.GetApplied()) > 0 {
			report = proto.CloneOf(report)
			report.Applied = nil
		}
		dirty := first || echoChanged || !samePolicyInputs(m.reports[server], report)
		m.rememberRTT(server, report)
		m.rememberPortFailures(server, report, now)
		m.reports[server] = report
		trial := m.pathTrial
		immediate := pathProgress && trial != nil && trial.agents[server] != nil && m.fallbackAcknowledged(trial, now)
		m.mu.Unlock()
		if immediate {
			m.signalPath()
		} else if dirty {
			m.signal()
		}
	}
}

func samePolicyInputs(a, b *agentv1.MeshReport) bool {
	if a == nil || b == nil {
		return a == b
	}
	equalNet := func(a, b *agentv1.MeshNetwork) bool { return proto.Equal(a, b) }
	return bytes.Equal(a.GetPublicKey(), b.GetPublicKey()) && bytes.Equal(a.GetApplied(), b.GetApplied()) &&
		bytes.Equal(a.GetNextPublicKey(), b.GetNextPublicKey()) && bytes.Equal(a.GetTransitPublicKey(), b.GetTransitPublicKey()) &&
		bytes.Equal(a.GetNextTransitPublicKey(), b.GetNextTransitPublicKey()) && a.GetSupportsMeshTransit() == b.GetSupportsMeshTransit() &&
		a.GetGeneration() == b.GetGeneration() && a.GetRunning() == b.GetRunning() && a.GetUnavailable() == b.GetUnavailable() &&
		a.GetTrialPassedLease() == b.GetTrialPassedLease() && a.GetTrialFailedLease() == b.GetTrialFailedLease() &&
		a.GetSupportsPaddedPathProbes() == b.GetSupportsPaddedPathProbes() && a.GetSupportsPathHandoff() == b.GetSupportsPathHandoff() && a.GetSupportsPathProbes() == b.GetSupportsPathProbes() && a.GetSupportsMeshRestrictedPeers() == b.GetSupportsMeshRestrictedPeers() && slices.Equal(a.GetTailscaleAddresses(), b.GetTailscaleAddresses()) &&
		slices.EqualFunc(a.GetPathResults(), b.GetPathResults(), samePathOutcome) &&
		slices.Equal(a.GetOccupied(), b.GetOccupied()) && slices.EqualFunc(a.GetNetworks(), b.GetNetworks(), equalNet) &&
		slices.EqualFunc(a.GetAllocations(), b.GetAllocations(), equalNet)
}

func (m *Manager) serve(ctx context.Context, server string, s *stream, send func(*agentv1.MeshDesired) error) {
	defer func() {
		m.mu.Lock()
		if m.streams[server] == s {
			delete(m.streams, server)
			m.signal()
		}
		m.mu.Unlock()
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case desired := <-s.send:
			if err := send(desired); err != nil {
				return
			}
		}
	}
}

func (m *Manager) signal() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *Manager) signalPath() {
	select {
	case m.pathWake <- struct{}{}:
	default:
	}
}

// Removed wakes distribution at the removal transaction's commit.
func (m *Manager) Removed(server string) {
	m.mu.Lock()
	m.removed[server] = true
	m.removalGeneration++
	delete(m.reports, server)
	delete(m.dnsInputs, server)
	delete(m.streams, server)
	m.pathTrial = nil
	for _, stream := range m.streams {
		last := stream.last
		config := stream.probes
		if slices.ContainsFunc(config.GetPeers(), func(p *agentv1.MeshPathProbePeer) bool { return p.GetServerId() == server }) {
			config = proto.CloneOf(config)
			config.Peers = slices.DeleteFunc(config.Peers, func(p *agentv1.MeshPathProbePeer) bool { return p.GetServerId() == server })
		}
		base := last
		if settled := last.GetPathLease().GetSettled(); settled != nil {
			base = settled
		}
		next := withoutMeshServer(base, server)
		if next != nil && (next != last || config != stream.probes) {
			stream.replaceWithProbes(next, config, false)
		}
	}
	m.mu.Unlock()
	m.signal()
}

func withoutMeshServer(base *agentv1.MeshDesired, server string) *agentv1.MeshDesired {
	isServer := func(p *agentv1.MeshPeer) bool { return p.GetServerId() == server }
	transit := base.GetTransit()
	removedTransit := slices.IndexFunc(transitPeersForRemoval(transit), isServer)
	if !slices.ContainsFunc(base.GetPeers(), isServer) && removedTransit < 0 {
		return base
	}
	next := proto.CloneOf(base)
	removedRelay := removedTransit >= 0 && transitPeersForRemoval(transit)[removedTransit].GetKeepAlive()
	var revoked []*agentv1.MeshPeer
	var transitAddresses []string
	next.Peers = slices.DeleteFunc(next.Peers, func(p *agentv1.MeshPeer) bool {
		ep, err := netip.ParseAddrPort(p.GetEndpoint())
		address := ""
		if err == nil && ep.IsValid() {
			address = netip.PrefixFrom(ep.Addr(), 32).String()
		}
		relayed := address != "" && slices.Contains(transit.GetForward(), address)
		if !isServer(p) && (!removedRelay || !relayed) {
			return false
		}
		revoked = append(revoked, p)
		if relayed {
			transitAddresses = append(transitAddresses, address)
		}
		return true
	})
	if removedRelay {
		next.Transit = nil
	} else if t := next.GetTransit(); t != nil {
		if removedTransit >= 0 {
			transitAddresses = append(transitAddresses, transitPeersForRemoval(transit)[removedTransit].GetAddress())
		}
		t.Peers = slices.DeleteFunc(t.Peers, isServer)
		t.RestrictedPeers = slices.DeleteFunc(t.RestrictedPeers, isServer)
		t.Forward = slices.DeleteFunc(t.Forward, func(p string) bool { return slices.Contains(transitAddresses, p) })
		t.Pairs = slices.DeleteFunc(t.Pairs, func(p *agentv1.MeshTransitPair) bool {
			return slices.Contains(transitAddresses, p.GetFirst()) || slices.Contains(transitAddresses, p.GetSecond())
		})
	}
	for _, p := range revoked {
		block, _ := netip.ParsePrefix(p.GetContainerBlock())
		overlay, _ := netip.ParsePrefix(p.GetAddress())
		isRevoked := func(raw string) bool {
			ip, err := netip.ParseAddr(raw)
			if err != nil {
				prefix, _ := netip.ParsePrefix(raw)
				ip = prefix.Addr()
			}
			return block.Contains(ip) || overlay.Contains(ip)
		}
		next.DnsRecords = slices.DeleteFunc(next.DnsRecords, func(r *agentv1.MeshDNSRecord) bool {
			return r.GetServerId() == p.GetServerId() || isRevoked(r.GetAddress())
		})
		next.Ingress = slices.DeleteFunc(next.Ingress, func(r *agentv1.MeshIngress) bool {
			return isRevoked(r.GetFrom()) || isRevoked(r.GetTo()) || isRevoked(r.GetDockerAddress())
		})
	}
	if len(next.GetPeers()) == 0 && next.GetTransit() == nil {
		return &agentv1.MeshDesired{}
	}
	return next
}

func transitPeersForRemoval(t *agentv1.MeshTransit) []*agentv1.MeshPeer {
	return slices.Concat(t.GetPeers(), t.GetRestrictedPeers())
}

// Run reconciles the latest committed mesh. It creates a reviewable proposal
// when inventory offers a different membership, and never applies that plan.
func (m *Manager) Run(ctx context.Context) {
	endpoints := time.NewTicker(3 * time.Second)
	defer endpoints.Stop()
	retry := time.NewTicker(time.Minute)
	defer retry.Stop()
	changes := m.engine.WatchAll(ctx)
	var observed map[string]string
	var probeWindow time.Time
	dirty := true
	for {
		if dirty {
			if err := m.reconcile(ctx); err != nil && ctx.Err() == nil {
				m.log.WarnContext(ctx, "can't update the fleet's private network", "error", err)
			}
			dirty = false
		}
		select {
		case <-ctx.Done():
			return
		case <-retry.C:
			dirty = true
		case <-endpoints.C:
			next := map[string]string{}
			for _, server := range m.fleet.List() {
				network := server.GetNetwork()
				next[server.GetId()] = fmt.Sprintf("%s/%t/%s/%t", network.GetIpv4().GetAddress(), network.GetIpv4().GetUnproven(), network.GetIpv6().GetAddress(), network.GetIpv6().GetUnproven())
			}
			window := time.Now().Truncate(addresses.ProbeLifetime / 2)
			m.mu.Lock()
			handoffs := m.pathHandoffs
			m.mu.Unlock()
			dirty = handoffs || !maps.Equal(next, observed) || window != probeWindow && len(next) > 1
			probeWindow = window
			observed = next
		case <-m.pathWake:
			dirty = true
		case <-m.wake:
			timer := time.NewTimer(300 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.pathWake:
				timer.Stop()
			case <-timer.C:
			}
			select {
			case <-m.wake:
			default:
			}
			dirty = true
		case event, ok := <-changes:
			if !ok {
				changes = m.engine.WatchAll(ctx)
				dirty = true
			} else {
				// A change that starts applying has committed its links and where its
				// services go, which the port paths its services wait for follow
				// (ADR 0134).
				dirty = event.State == store.ChangeApplied || event.State == store.ChangeFailed || event.State == store.ChangeDiscarded ||
					event.State == store.ChangeApplying && event.Step == nil ||
					event.Step != nil && event.Step.Ref.Kind == "service" && event.Step.State.Final()
			}
		}
	}
}

func (m *Manager) load(ctx context.Context, servers []*v1.Server) (snapshot, error) {
	m.mu.Lock()
	generation := m.removalGeneration
	m.mu.Unlock()
	s := snapshot{removalGeneration: generation, servers: servers, config: &spec.FleetMesh{Overlay: addresses.DefaultOverlay, ContainerPool: addresses.DefaultPool}}
	err := m.db.View(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		s.ref = resource.Ref{Kind: fleetmesh.Kind, Scope: org.ID, Name: fleetmesh.Name}
		row, err := tx.GetResource(ctx, string(s.ref.Kind), s.ref.Scope, s.ref.Name)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		s.revision = row.Revision
		if len(row.Spec) == 0 {
			return nil
		}
		if err := proto.Unmarshal(row.Spec, s.config); err != nil {
			return err
		}
		if len(s.config.GetMembers()) == 0 && len(s.config.GetRetired()) == 0 {
			return nil
		}
		s.stored, err = tx.MeshNetworks(ctx)
		if err != nil {
			return err
		}
		s.confirmationStore, err = tx.GetSetting(ctx, pathConfirmationsSetting)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		s.scopes, s.placed, err = tx.MeshScopes(ctx)
		if err != nil || m.health == nil {
			return err
		}
		return s.discoveryInputs(ctx, tx)
	})
	m.readPathReports(&s)
	s.inventoryPaths(time.Now())
	return s, err
}

func (m *Manager) readPathReports(s *snapshot) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.readPathReportsLocked(s)
}

func (m *Manager) readPathReportsLocked(s *snapshot) {
	s.acked = maps.Clone(m.acked)
	s.paths.connected = make(map[string]bool, len(m.streams))
	s.paths.identities = make(map[string]string, len(m.streams))
	s.paths.grants = make(map[string]map[string]probeGrant, len(m.streams))
	nowTime := time.Now()
	maps.DeleteFunc(m.failedPathTrials, func(_ trialFailureKey, until time.Time) bool { return !nowTime.Before(until) })
	s.paths.failedPathTrials = maps.Clone(m.failedPathTrials)
	s.paths.confirmed = m.pathConfirmations
	s.paths.stable = maps.Clone(m.stableProbes)
	s.paths.secret = m.probeSecret
	s.paths.receipts = make(map[string]map[receiptKey]pathReceipt)
	s.paths.echoes = make(map[string]map[string]echoHistory)
	s.paths.samples = make(map[pathProbeKey]pathSamples)
	s.paths.padded = make(map[pathProbeKey]pathSamples)
	s.reports = make(map[string]*agentv1.MeshReport, len(m.reports))
	now := time.Now().Unix()
	for id, report := range m.reports {
		s.reports[id] = report
		if stream := m.streams[id]; stream != nil && stream.heardAny {
			s.paths.connected[id] = true
			s.paths.identities[id] = stream.probeIdentity
			if report.GetSupportsPathHandoff() {
				s.paths.receipts[id] = maps.Clone(stream.receipts)
				s.paths.echoes[id] = maps.Clone(stream.echoes)
				for key, history := range stream.samples {
					key.from = id
					s.paths.samples[key] = history
				}
				for key, history := range stream.padded {
					key.from = id
					s.paths.padded[key] = history
				}
			}
			if len(report.GetPathResults()) > 0 && stream.probes.GetExpiresUnix() > now {
				s.paths.grants[id] = m.currentProbeGrants(stream)
			}
		}
	}
}

func (m *Manager) reconcile(ctx context.Context) error {
	m.mu.Lock()
	hasStreams := len(m.streams) > 0
	generation := m.removalGeneration
	m.mu.Unlock()
	if !hasStreams {
		return nil
	}
	servers := m.fleet.List()
	s, err := m.load(ctx, servers)
	if err != nil {
		return err
	}
	s.removalGeneration = generation
	// The links across servers first: an app end being deployed may advertise its
	// bridge for its path (ADR 0134).
	linksErr := m.readPortLinks(ctx, &s)
	if err := m.collectNetworks(ctx, &s, true); err != nil {
		return err
	}
	if err := m.collectPortPaths(ctx, &s, linksErr); err != nil {
		m.log.WarnContext(ctx, "can't read the links across servers, so their paths stay as they were", "error", err)
		s.portPaths = m.heldPortPaths()
	}
	m.mu.Lock()
	m.pathConfirmations = s.paths.confirmed
	m.mu.Unlock()
	m.collectDNS(&s)
	s.paths.stable = m.stablePathProbes(s)
	if restored := s.restoreReviewedPaths(); restored != nil {
		return m.applyMeasuredPaths(ctx, s, restored)
	}
	handoffs := s.nextHandoffs()
	staged := m.prepareTrial(s, handoffs)
	if staged == nil {
		staged = m.prepareRecovery(s, handoffs)
	}
	s.paths.stage = staged
	s.paths.stage = m.distribute(s)
	m.mu.Lock()
	stale := s.removalGeneration != m.removalGeneration
	m.mu.Unlock()
	if stale {
		return nil
	}
	if rejected := m.rejectedPaths(s); rejected != nil {
		return m.applyMeasuredPaths(ctx, s, rejected)
	}
	if len(servers) < 2 || len(staged) != 0 && len(s.paths.stage) == 0 {
		return nil
	}
	if next := s.automaticPaths(); next != nil {
		return m.applyMeasuredPaths(ctx, s, next)
	}

	config, _, err := s.candidate(&v1.PlanServerMeshRequest{}, false)
	if err != nil {
		return err
	}
	if s.revision > 0 && proto.Equal(config, s.config) || s.revision == 0 && len(config.GetMembers()) == 0 {
		m.mu.Lock()
		m.pending, m.pendingConfig = "", nil
		m.mu.Unlock()
		return nil
	}
	if id, found, err := m.previouslyProposed(ctx, s, config); err != nil {
		return err
	} else if found {
		m.mu.Lock()
		m.pending, m.pendingConfig = id, config
		m.mu.Unlock()
		return nil
	}
	if err := m.describe(ctx, &s, true); err != nil {
		return err
	}
	_, notes, err := s.candidate(&v1.PlanServerMeshRequest{}, false)
	if err != nil {
		return err
	}
	p, err := m.propose(ctx, s, config, notes, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}, automaticSummary)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.pending, m.pendingConfig = p.Change, config
	m.mu.Unlock()
	return nil
}

func (s *stream) replace(desired *agentv1.MeshDesired) {
	s.replaceIf(desired, false)
}

func (s *stream) replaceIf(desired *agentv1.MeshDesired, retry bool) {
	s.replaceWithProbes(desired, s.probes, retry)
}

func (s *stream) replaceWithProbes(desired *agentv1.MeshDesired, probes *agentv1.MeshPathProbeConfig, retry bool) {
	if proto.Equal(s.last, desired) && proto.Equal(s.probes, probes) && (!retry || time.Since(s.sent) < time.Minute) {
		return
	}
	s.last, s.probes, s.sent = desired, probes, time.Now()
	if probes != nil {
		desired = proto.CloneOf(desired)
		desired.PathProbes = probes
	}
	select {
	case <-s.send:
	default:
	}
	s.send <- desired
}

func (m *Manager) distribute(s snapshot) map[pathPair]*spec.FleetMeshPath {
	members := s.effectiveMembers()
	host, pool, err := addresses.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	if err != nil {
		return nil
	}
	// Fleet ingress takes its own lock to answer. Read its paths without m.mu (N25).
	m.mu.Lock()
	ingress := m.ingress
	dbLeases := m.databaseLeases
	m.mu.Unlock()
	paths := map[string][]*agentv1.MeshIngress{}
	if ingress != nil {
		for id := range members {
			paths[id] = ingress(id)
		}
	}
	var leasesByServer map[string][]*agentv1.DatabaseLeaseDesired
	if dbLeases != nil {
		meshIPs := make(map[string]string, len(members))
		for id, member := range members {
			local, _ := addresses.Server(host, pool, member.GetSlot())
			meshIPs[id] = local.Addr().String()
		}
		leasesByServer = dbLeases(context.Background(), meshIPs)
	}
	// Admission may have started while we were collecting networks.
	admitting := m.admissions()
	// m.mu: build and enqueue policies from snapshots, without calling ingress,
	// agents, health or disk.
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.removalGeneration != m.removalGeneration {
		return nil
	}
	for id := range m.removed {
		delete(members, id)
	}
	relay := members[s.config.GetRelayServer()]
	if len(s.paths.stage) != 0 {
		// Ingress collection may have blocked while an agent recovered or rejoined.
		m.readPathReportsLocked(&s)
		s.inventoryPaths(time.Now())
		if !m.trialStillFailed(s, members, relay) {
			m.pathTrial = nil
			s.paths.stage = nil
		}
	}
	if id := relay.GetServerId(); id != "" {
		stream := m.streams[id]
		s.paths.connected[id] = stream != nil && stream.heardAny
		s.reports[id] = m.reports[id]
	}
	m.members = map[string]Member{}
	for id, member := range members {
		if m.removed[id] {
			continue
		}
		local, block := addresses.Server(host, pool, member.GetSlot())
		m.members[id] = Member{Address: local.Addr(), Block: block, Running: s.reports[id].GetRunning()}
	}
	now := time.Now()
	s.dnsReplicas = slices.DeleteFunc(s.dnsReplicas, func(r dnsReplica) bool {
		return admitting[r.placement.Server] || m.isDNSDraining(r.placement, r.container, now)
	})
	published := map[resource.Ref]dnsApp{}
	m.dnsActive = m.health != nil && len(members) >= 2
	if m.dnsActive {
		for _, r := range s.dnsReplicas {
			item := r.placement
			n := s.dnsNames[item.Scope]
			if n.environment != "" {
				ref := resource.Ref{Kind: "service", Scope: item.Scope, Name: item.Name}
				info := published[ref]
				if r.serving {
					info.name = addresses.DNSName(item.Name, n.environment)
				}
				info.needsRedeploy = info.needsRedeploy || r.needsRedeploy
				published[ref] = info
			}
		}
	}
	m.publishedDNS = published
	relayID := relay.GetServerId()
	transit := s.transitWithHandoffs(relay)
	m.pathHandoffs = len(s.config.GetPaths()) > 0 && len(s.paths.echoes) >= 2
	installed := make(map[string]bool)
	finished := make(map[string]bool)
	trial := m.pathTrial
	waitForRelayReport := relayID != "" && !s.paths.connected[relayID] && restrictedRelay(s.config, members)
	for id, stream := range m.streams {
		if m.removed[id] {
			continue
		}
		if !stream.heardAny || id == relayID && waitForRelayReport {
			// A relay without a checkpoint needs an inventory request before it
			// can report. This message leaves any installed forwarding alone.
			stream.replaceWithProbes(&agentv1.MeshDesired{Probe: true}, nil, false)
			continue
		}
		probes := m.probeConfig(s, id, stream)
		member := members[id]
		if member == nil {
			switch {
			case stream.last.GetListenPort() > 0 || s.reports[id].GetRunning():
				stream.replaceWithProbes(&agentv1.MeshDesired{}, probes, false)
			case len(s.servers) > 1:
				stream.replaceWithProbes(&agentv1.MeshDesired{Probe: true}, probes, s.reports[id].GetUnavailable() != "")
			case stream.probes != nil:
				stream.replaceWithProbes(&agentv1.MeshDesired{}, nil, false)
			}
			continue
		}
		local, block := addresses.Server(host, pool, member.GetSlot())
		d := &agentv1.MeshDesired{
			Address: local.String(), ContainerBlock: block.String(),
			ListenPort: addresses.Port, PublicKey: member.GetPublicKey(),
			Generation:   uint64(s.revision), //nolint:gosec // stored revisions are nonnegative
			OverlayRange: host.String(), ContainerPool: pool.String(),
			ReleaseAllocations: m.releasedAllocations(s, id, block),
		}
		sized := s.config.GetReviewedPaths() && s.reports[id].GetSupportsPathHandoff()
		if !sized && meshPathMTU(s.config) == addresses.TailscaleMTU {
			d.PathMtu = addresses.TailscaleMTU
		}
		d.Transit = transit.transit(member, relay, members, pool)
		var trialLease *agentv1.MeshPathLease
		if trial != nil && len(s.paths.stage) != 0 {
			trialLease = trial.agents[id]
		}
		var normalPeers []*agentv1.MeshPeer
		normalTransit := s.transit(member, relay, members, pool)
		var expire time.Time
		for _, approved := range s.config.GetMembers() {
			other := members[approved.GetServerId()]
			if other == nil || other.GetServerId() == id || m.removed[other.GetServerId()] {
				continue
			}
			path := s.appliedPath(member, other, relay)
			if path == nil || path.GetKind() == addresses.PathRelay && d.GetTransit() == nil {
				continue
			}
			remote, block := addresses.Server(host, pool, other.GetSlot())
			localEndpoint := addresses.PathEndpoint(path, id)
			endpoint := addresses.PathEndpoint(path, other.GetServerId())
			outer, _ := netip.ParseAddrPort(endpoint)
			peer := &agentv1.MeshPeer{
				ServerId: other.GetServerId(), PublicKey: other.GetPublicKey(),
				Address: remote.String(), ContainerBlock: block.String(), Endpoint: endpoint,
				KeepAlive: localEndpoint == "",
				Roaming:   endpoint == "" || path.GetKind() != addresses.PathLegacy && localEndpoint == "",
			}
			if outer.IsValid() {
				peer.OuterAddress = outer.Addr().String()
			}
			if path.GetKind() == addresses.PathRelay {
				peer.Endpoint = netip.AddrPortFrom(addresses.TransitAddress(pool, other.GetSlot()).Addr(), addresses.Port).String()
				peer.Roaming, peer.KeepAlive = false, true
			}
			if sized {
				peer.RouteMtu = addresses.PathMTU(path.GetKind())
				if peer.RouteMtu == 0 {
					peer.RouteMtu = addresses.MTU
				}
			}
			previous := s.retainedIngress(path, relay)
			if previous != nil {
				until := previousIngressUntil(path)
				if until.After(expire) {
					expire = until
				}
			}
			armTransit(d.GetTransit(), previous)
			peer.Networks = s.networks[other.GetServerId()]
			peer.Links = s.peerLinks(id, other.GetServerId())
			normalPeers = append(normalPeers, proto.CloneOf(peer))
			s.pinMovedPeer(peer, d.GetTransit(), path, previous, member, other, relay)
			for _, row := range trialLease.GetTrialPeers() {
				if row.GetServerId() == other.GetServerId() {
					peer.RouteMtu = row.GetMtu()
				}
			}
			s.armPeer(peer, path, pool, other.GetSlot(), relay)
			d.Peers = append(d.Peers, peer)
		}
		if len(d.Peers) == 0 && d.GetTransit() == nil {
			d.ListenPort, d.Transit = 0, nil
		} else {
			d.Ingress = paths[id]
			d.PortPaths = s.portPaths[id]
			d.DatabaseLeases = leasesByServer[id]
			if !admitting[id] {
				d.DnsRecords = s.dnsRecords(id, d.GetPeers())
			}
		}
		var lease *agentv1.MeshPathLease
		switch {
		case trialLease != nil && trial.shadow:
			lease = trial.shadowLeaseFor(id)
		case trialLease != nil:
			lease = proto.CloneOf(trialLease)
			lease.TrialStart = trial.started && len(lease.GetTrialPeers()) != 0
		case !expire.IsZero() || !proto.Equal(d.GetTransit(), normalTransit):
			if expire.IsZero() {
				for _, path := range s.config.GetPaths() {
					if s.retainedIngress(path, relay).GetKind() == addresses.PathRelay {
						until := previousIngressUntil(path)
						if until.After(expire) {
							expire = until
						}
					}
				}
			}
			if !expire.IsZero() {
				lease = &agentv1.MeshPathLease{ExpiresUnix: expire.Unix(), RestorePeers: s.restorePeers(member, members, relay)}
			}
		}
		if lease != nil {
			settled := proto.CloneOf(d)
			settled.Peers, settled.Transit = normalPeers, normalTransit
			if len(settled.GetPeers()) == 0 && settled.GetTransit() == nil {
				settled.ListenPort = 0
			}
			lease.Settled = settled
			d.PathLease = lease
		}
		stream.adopt(d)
		digest := addresses.PolicyDigest(d)
		installed[id] = bytes.Equal(stream.reported, digest)
		if trialLease != nil && trial.shadow {
			installed[id], finished[id] = m.shadowProgress(trial, id, stream.reported, d)
		}
		stream.replaceWithProbes(d, probes, !installed[id])
	}
	if trial == nil || len(s.paths.stage) == 0 {
		return nil
	}
	if trial.shadow {
		return m.shadowReady(trial, s, installed, finished)
	}
	trial.ready = false
	if !m.fallbackAcknowledged(trial, s.paths.now) {
		return nil
	}
	if !trial.started {
		trial.started = true
		// The prepared digests just matched under the distribution lock.
		// Queue activation now using those exact policies.
		for id, lease := range trial.agents {
			if len(lease.GetTrialPeers()) != 0 {
				stream := m.streams[id]
				active := proto.CloneOf(stream.last)
				active.PathLease.TrialStart = true
				stream.replaceWithProbes(active, stream.probes, false)
			}
		}
		return nil
	}
	trial.ready = true
	ready := make(map[pathPair]*spec.FleetMeshPath, len(s.paths.stage))
	for pair, path := range s.paths.stage {
		settled := proto.CloneOf(path)
		settled.SwitchedUnix = s.paths.now.Unix()
		ready[pair] = settled
	}
	return ready
}

// A server can advertise only its own block and environments where it runs
// managed workloads. Its old public advertisement remains usable while away.
func (m *Manager) collectNetworks(ctx context.Context, s *snapshot, persist bool) error {
	s.networks = map[string][]*agentv1.MeshNetwork{}
	s.transitCapable = map[string]bool{}
	s.paths.confirmed = map[string]map[[32]byte]bool{}
	s.dnsStored = map[string][]*agentv1.MeshDNSObservation{}
	s.dnsHeld = m.admissions()
	host, pool, err := addresses.Ranges(s.config.GetOverlay(), s.config.GetContainerPool())
	if err != nil {
		return err
	}
	checkpoint := make(map[string][][]byte)
	if len(s.confirmationStore) != 0 {
		if err := json.Unmarshal(s.confirmationStore, &checkpoint); err != nil {
			return err
		}
	}
	nextCheckpoint := make(map[string][][]byte)
	changed := map[string]string{}
	members := s.membersInFleet()
	relay := members[s.config.GetRelayServer()]
	for id, member := range members {
		_, block := addresses.Server(host, pool, member.GetSlot())
		previous := &agentv1.MeshReport{}
		if old := s.stored[id]; old != "" {
			if err := (protojson.UnmarshalOptions{DiscardUnknown: true}).Unmarshal([]byte(old), previous); err != nil {
				return err
			}
		}
		if s.acked == nil {
			s.acked = map[string]uint64{}
		}
		s.acked[id] = max(s.acked[id], previous.GetGeneration())
		report := s.reports[id]
		if report == nil {
			report = previous
		}
		s.transitCapable[id] = report.GetSupportsMeshTransit()
		known := make(map[[32]byte]bool, len(checkpoint[id]))
		for _, raw := range checkpoint[id] {
			if len(raw) == 32 {
				known[[32]byte(raw)] = true
			}
		}
		var confirmations [][]byte
		for _, live := range s.config.GetPaths() {
			if live.GetPrevious() == nil {
				continue
			}
			var peerID string
			switch id {
			case live.GetFirstServer():
				peerID = live.GetSecondServer()
			case live.GetSecondServer():
				peerID = live.GetFirstServer()
			default:
				continue
			}
			key := s.echoSelection(live, member, members[peerID], relay)
			if key.endpoint == "" {
				continue
			}
			token := confirmationToken(live, key)
			echo := s.paths.echoes[id][peerID]
			if known[token] || echo.selection == key && echo.verified.After(time.Unix(live.GetSwitchedUnix(), 0)) {
				confirmations = append(confirmations, token[:])
				if s.paths.confirmed[id] == nil {
					s.paths.confirmed[id] = map[[32]byte]bool{}
				}
				s.paths.confirmed[id][token] = true
			}
		}
		if len(confirmations) != 0 {
			nextCheckpoint[id] = confirmations
		}
		var rows []*agentv1.MeshNetwork
		switch {
		case (report.GetRunning() || len(report.GetNetworks()) != 0) && bytes.Equal(report.GetPublicKey(), member.GetPublicKey()):
			rows = meshNetworks(report.GetNetworks(), block, s.advertisable(id))
		case !report.GetRunning() || bytes.Equal(report.GetNextPublicKey(), member.GetPublicKey()):
			rows = meshNetworks(previous.GetNetworks(), block, s.advertisable(id))
		}
		s.networks[id] = rows
		if !s.dnsHeld[id] {
			s.dnsStored[id] = m.observations(s, id, previous.GetDnsObservations())
		}
		if !persist || len(rows) == 0 && s.stored[id] == "" && s.acked[id] == 0 && len(s.dnsStored[id]) == 0 {
			continue
		}
		body, err := protojson.Marshal(&agentv1.MeshReport{PublicKey: member.GetPublicKey(), Networks: rows, Generation: s.acked[id], SupportsMeshTransit: s.transitCapable[id], DnsObservations: s.dnsStored[id]})
		if err != nil {
			return err
		}
		if encoded := string(body); s.stored[id] != encoded {
			changed[id] = encoded
		}
	}
	if !persist {
		return nil
	}
	raw, err := json.Marshal(nextCheckpoint)
	if err != nil {
		return err
	}
	checkpointChanged := !bytes.Equal(s.confirmationStore, raw) && (len(s.confirmationStore) != 0 || len(nextCheckpoint) > 0)
	if len(changed) == 0 && !checkpointChanged {
		return nil
	}
	return m.db.Update(ctx, func(tx *store.Tx) error {
		if checkpointChanged {
			if err := tx.PutSetting(ctx, pathConfirmationsSetting, raw); err != nil {
				return err
			}
		}
		for id, body := range changed {
			if err := tx.RecordMeshNetworks(ctx, id, body); err != nil {
				return err
			}
		}
		return nil
	})
}

func meshNetworks(rows []*agentv1.MeshNetwork, block netip.Prefix, scopes map[string]bool) []*agentv1.MeshNetwork {
	out := make([]*agentv1.MeshNetwork, 0, len(rows))
	seen := map[string]bool{}
	for _, n := range rows {
		scope := networkkind.EnvironmentOf(n.GetScope())
		if _, ok := addresses.NetworkPrefix(n.GetSubnet(), block); !ok || !scopes[scope] || seen[n.GetSubnet()] {
			continue
		}
		seen[n.GetSubnet()] = true
		out = append(out, &agentv1.MeshNetwork{Scope: scope, Subnet: n.GetSubnet()})
	}
	slices.SortFunc(out, func(a, b *agentv1.MeshNetwork) int { return cmp.Compare(a.GetSubnet(), b.GetSubnet()) })
	return out
}

func (s snapshot) membersInFleet() map[string]*spec.FleetMeshMember {
	active := map[string]bool{}
	for _, server := range s.servers {
		active[server.GetId()] = true
	}
	members := map[string]*spec.FleetMeshMember{}
	for _, member := range s.config.GetMembers() {
		if active[member.GetServerId()] {
			members[member.GetServerId()] = member
		}
	}
	return members
}

// Plan proposes a mesh configuration or an explicit link for an admin to review.
func (m *Manager) Plan(ctx context.Context, req *v1.PlanServerMeshRequest, by revision.By) (*revision.Plan, error) {
	s, err := m.load(ctx, m.fleet.List())
	if err != nil {
		return nil, err
	}
	if len(s.servers) < 2 {
		return nil, fault.New(revision.ErrInvalid, "a private network needs two servers. Add another server first")
	}
	if err := m.lockUsedRanges(ctx, s, req); err != nil {
		return nil, err
	}
	if err := m.collectNetworks(ctx, &s, false); err != nil {
		return nil, err
	}
	if err := m.describe(ctx, &s, true); err != nil {
		return nil, err
	}
	config, notes, err := s.candidate(req, true)
	if err != nil {
		return nil, err
	}
	if proto.Equal(config, s.config) && s.revision > 0 {
		return nil, fault.New(revision.ErrInvalid, "the mesh has the same addressing and peers. Check each server's mesh status")
	}
	if len(config.GetMembers()) == 0 && len(config.GetEndpointOverrides()) == 0 && s.revision == 0 {
		return nil, fault.New(revision.ErrInvalid, "the private network needs two agents ready to test paths. Connect or update the agents and review the plan again")
	}
	return m.propose(ctx, s, config, notes, by, "Configure the fleet private network")
}

func (m *Manager) lockUsedRanges(ctx context.Context, s snapshot, req *v1.PlanServerMeshRequest) error {
	overlay := cmp.Or(req.GetOverlay(), s.config.GetOverlay())
	pool := cmp.Or(req.GetContainerPool(), s.config.GetContainerPool())
	if s.revision == 0 || overlay == s.config.GetOverlay() && pool == s.config.GetContainerPool() {
		return nil
	}
	return m.db.View(ctx, func(tx *store.Tx) error {
		revisions, err := tx.RevisionsIn(ctx, s.ref.Scope, string(s.ref.Kind))
		if err != nil {
			return err
		}
		for i := range revisions {
			row := &revisions[i]
			var previous spec.FleetMesh
			if err := proto.Unmarshal(row.Spec, &previous); err != nil {
				return err
			}
			if len(previous.GetMembers()) > 0 {
				return fault.New(revision.ErrInvalid, "the mesh has used its assigned ranges. Keep its current server and container ranges")
			}
		}
		return nil
	})
}

func (m *Manager) propose(ctx context.Context, s snapshot, config *spec.FleetMesh, notes []revision.Note, by revision.By, summary string) (*revision.Plan, error) {
	return m.engine.Propose(ctx, revision.Proposal{
		Summary: summary, Actor: by.Actor, Via: by.Via,
		Edits: []revision.Edit{{Ref: s.ref, Spec: config, Base: s.revision, MustCreate: s.revision == 0}}, Notes: notes,
	})
}

func (s snapshot) candidate(req *v1.PlanServerMeshRequest, manual bool) (*spec.FleetMesh, []revision.Note, error) {
	if change := req.GetPathSwitch(); manual && change != nil {
		return s.reviewPathChange(change)
	}
	overlay := cmp.Or(req.GetOverlay(), s.config.GetOverlay())
	pool := cmp.Or(req.GetContainerPool(), s.config.GetContainerPool())
	if len(s.config.GetMembers()) > 0 && (overlay != s.config.GetOverlay() || pool != s.config.GetContainerPool()) {
		return nil, nil, fault.New(revision.ErrInvalid, "the mesh already has assigned addresses. Choose its ranges before first use")
	}
	hostRange, containerRange, err := addresses.Ranges(overlay, pool)
	if err != nil {
		return nil, nil, fault.New(revision.ErrInvalid, "%v", err)
	}
	if req.GetEndpointOverride() != "" {
		if req.GetServerId() == "" {
			return nil, nil, fault.New(revision.ErrInvalid, "choose the server whose endpoint you want to set")
		}
		if _, err := addresses.Endpoint(req.GetEndpointOverride()); err != nil {
			return nil, nil, fault.New(revision.ErrInvalid, "%v", err)
		}
	}
	if addresses.EndpointInRanges(req.GetEndpointOverride(), hostRange, containerRange) {
		return nil, nil, fault.New(revision.ErrInvalid, "use an endpoint outside the mesh address ranges")
	}
	if req.GetServerId() != "" && !slices.ContainsFunc(s.servers, func(server *v1.Server) bool { return server.GetId() == req.GetServerId() }) {
		return nil, nil, fault.New(revision.ErrInvalid, "that server isn't in the fleet. Reload Servers and choose again")
	}
	overrides := maps.Clone(s.config.GetEndpointOverrides())
	if overrides == nil {
		overrides = map[string]string{}
	}
	if id := req.GetServerId(); id != "" {
		if req.GetEndpointOverride() == "" {
			delete(overrides, id)
		} else {
			overrides[id] = req.GetEndpointOverride()
		}
	}
	previous := s.membersInFleet()
	initial := len(s.config.GetMembers()) == 0
	rotate := req.GetRotateServerId()
	if rotate != "" {
		report := s.reports[rotate]
		if previous[rotate] == nil || len(report.GetNextPublicKey()) != 32 ||
			!bytes.Equal(report.GetPublicKey(), previous[rotate].GetPublicKey()) ||
			bytes.Equal(report.GetPublicKey(), report.GetNextPublicKey()) ||
			s.server(rotate).GetConnection() != v1.Connection_CONNECTION_CONNECTED {
			return nil, nil, fault.New(revision.ErrInvalid, "this server has no new WireGuard key ready. Reconnect its agent and review a new plan")
		}
	}
	used := map[uint32]bool{}
	for _, p := range previous {
		used[p.GetSlot()] = true
	}
	var retired []*spec.FleetMeshRetired
	for _, r := range s.config.GetRetired() {
		if len(s.waitingFor(r)) > 0 {
			used[r.GetSlot()] = true
			retired = append(retired, r)
		}
	}
	var notes []revision.Note
	keys := make(map[string]bool, len(previous))
	for _, member := range previous {
		keys[string(member.GetPublicKey())] = true
	}
	pending := make([]*spec.FleetMeshMember, 0, len(s.servers))
	for _, server := range s.servers {
		id := server.GetId()
		p := previous[id]
		report := s.reports[id]
		if report == nil && p != nil && req.GetServerId() == id {
			report = &agentv1.MeshReport{PublicKey: p.GetPublicKey()}
		}
		var why string
		switch {
		case p != nil && report == nil && req.GetServerId() != id:
			pending = append(pending, p)
			continue
		case report == nil:
			why = "its agent hasn't reported mesh support. Connect or update the agent"
		case report.GetUnavailable() != "":
			why = report.GetUnavailable()
		case len(report.GetPublicKey()) != 32:
			why = "its agent has no WireGuard public key. Check the agent's data folder"
		case p == nil && !s.canProbe(id):
			why = "its agent cannot test private network paths yet. Connect or update the agent"
		case p == nil && keys[string(report.GetPublicKey())]:
			why = "another server has the same WireGuard public key. Give each agent its own WireGuard identity"
		case p == nil:
			local, reserved := overlappingRoute(report.GetOccupied(), hostRange, containerRange)
			if local.IsValid() {
				fix := "Choose unused mesh ranges before enabling the mesh"
				if len(previous) > 0 {
					fix = "Move the server to a network outside the assigned mesh ranges"
				}
				why = fmt.Sprintf("its local route %s overlaps the mesh range %s. %s", local, reserved, fix)
			}
		}
		if why != "" {
			if p != nil {
				pending = append(pending, p)
			}
			notes = append(notes, skipped(server, why))
			continue
		}
		override := overrides[id]
		outer, endpoint := networkAddress(server.GetNetwork(), override)
		if outer == "" && p != nil && req.GetServerId() != id {
			outer, endpoint = p.GetOuterAddress(), p.GetEndpoint()
		}
		if addresses.EndpointInRanges(endpoint, hostRange, containerRange) {
			notes = append(notes, skipped(server, "its endpoint overlaps the mesh ranges. Set an endpoint outside those ranges"))
			continue
		}
		if p != nil && (p.GetEndpoint() != "" || override != s.config.GetEndpointOverrides()[id]) {
			outer, endpoint = p.GetOuterAddress(), p.GetEndpoint()
		}
		publicKey, transitKey := report.GetPublicKey(), report.GetTransitPublicKey()
		if p != nil && bytes.Equal(report.GetNextPublicKey(), p.GetPublicKey()) {
			// The reviewed key is staged but the agent hasn't switched yet.
			publicKey, transitKey = p.GetPublicKey(), p.GetTransitPublicKey()
		}
		if id == rotate {
			publicKey, transitKey = report.GetNextPublicKey(), report.GetNextTransitPublicKey()
			notes = append(notes, revision.Note{Reason: "mesh_key_rotate", Message: "Rotate " + server.GetName() + "'s WireGuard key. Mesh traffic may pause for a few seconds while peers update. Disconnected peers keep trusting the previous key until they reconnect"})
		}
		if p != nil && id != rotate && !bytes.Equal(publicKey, p.GetPublicKey()) {
			notes = append(notes, revision.Note{Reason: "mesh_key_changed", Message: server.GetName() + "'s WireGuard key changed. Approve only if you reinstalled its agent or replaced its key"})
		}
		pending = append(pending, &spec.FleetMeshMember{
			ServerId: id, Slot: p.GetSlot(), PublicKey: publicKey, TransitPublicKey: transitKey,
			Endpoint: endpoint, OuterAddress: outer, Override: override,
		})
		keys[string(publicKey)] = true
	}
	choice := req.GetRelayServerId()
	automatic := s.config.GetRelayAutomatic() || s.config.GetRelayServer() == ""
	if choice == "auto" {
		automatic, choice = true, ""
	} else if choice != "" {
		automatic = false
	}
	relay := s.relayCandidate(pending, cmp.Or(choice, s.config.GetRelayServer()))
	if choice != "" && relay == nil {
		return nil, nil, fault.New(revision.ErrInvalid, "the chosen server can't relay private traffic. Choose an updated server with a public UDP endpoint")
	}
	if req.GetRelayServerId() == "auto" || relay == nil && automatic {
		relay = s.testedRelay(pending, s.choosePaths(pending, nil))
	}
	selected := s.choosePaths(pending, relay)
	if initial {
		clear(selected)
	}
	candidates := s.candidateReview(overrides)
	for _, c := range candidates {
		if !slices.ContainsFunc(s.config.GetCandidates(), func(old *spec.FleetMeshCandidate) bool { return proto.Equal(old, c) }) {
			notes = append(notes, revision.Note{
				Reason: "mesh_probe_candidate", Names: []string{s.server(c.GetServerId()).GetName(), c.GetKind(), c.GetEndpoint()},
				Message: fmt.Sprintf("Allow private network tests to %s at %s", s.server(c.GetServerId()).GetName(), c.GetEndpoint()),
			})
		}
	}
	usedPaths := make(map[string]bool)
	relaying := false
	for pair, path := range selected {
		usedPaths[pair.first], usedPaths[pair.second] = true, true
		if path.GetKind() == addresses.PathRelay {
			usedPaths[relay.GetServerId()] = true
			relaying = true
		}
	}
	out := &spec.FleetMesh{Overlay: overlay, ContainerPool: pool, EndpointOverrides: overrides, Retired: retired, RelayServer: relay.GetServerId(), RelayAutomatic: automatic && relay != nil, ReviewedPaths: true, Candidates: candidates}
	if out.GetRelayServer() != "" && out.GetRelayServer() != s.config.GetRelayServer() {
		name := s.server(out.GetRelayServer()).GetName()
		message := fmt.Sprintf("Select %s for future relay paths. No pair has passed both relay tests yet", name)
		names := []string{name}
		if relaying {
			message = fmt.Sprintf("Route encrypted traffic via %s. The peers use UDP %d to reach that server", name, addresses.TransitPort)
			names = append(names, strconv.Itoa(addresses.TransitPort))
		}
		notes = append(notes, revision.Note{Reason: "mesh_relay", Names: names, Message: message})
	}
	for _, p := range pending {
		server := s.server(p.GetServerId())
		admit := usedPaths[p.GetServerId()] || len(pending) >= 2 && (initial || s.config.GetReviewedPaths() || p == relay)
		if !admit {
			note := skipped(server, "no tested path reaches another server. Check its paths or review an endpoint override")
			note.From, note.Names = "no_tested_path", []string{server.GetName()}
			notes = append(notes, note)
			// Keep an assigned slot until its server is removed.
			if p.GetSlot() != 0 {
				out.Members = append(out.Members, p)
			}
			continue
		}
		if p.GetSlot() == 0 {
			for n := uint32(1); n <= addresses.MaxServers; n++ {
				if !used[n] {
					p.Slot, used[n] = n, true
					break
				}
			}
		}
		if p.GetSlot() == 0 {
			notes = append(notes, skipped(server, "the fleet has used every mesh address. Remove an unused server to free one"))
			continue
		}
		out.Members = append(out.Members, p)
		ip, block := addresses.Server(hostRange, containerRange, p.GetSlot())
		notes = append(notes, revision.Note{Reason: "mesh_peer", Message: fmt.Sprintf("%s will use %s and route %s over WireGuard", server.GetName(), ip.Addr(), block)})
	}
	slices.SortFunc(out.Members, func(a, b *spec.FleetMeshMember) int { return cmp.Compare(a.GetServerId(), b.GetServerId()) })
	for i, a := range out.Members {
		for _, b := range out.Members[i+1:] {
			if path := selected[pairOf(a.GetServerId(), b.GetServerId())]; path != nil {
				out.Paths = append(out.Paths, prunePathHistory(path, out, relay))
			}
		}
	}
	if !initial && !s.config.GetReviewedPaths() &&
		!slices.ContainsFunc(out.GetPaths(), func(p *spec.FleetMeshPath) bool {
			return p.GetKind() != addresses.PathLegacy && p.GetKind() != addresses.PathRelay
		}) &&
		slices.EqualFunc(out.GetMembers(), s.config.GetMembers(), func(a, b *spec.FleetMeshMember) bool { return proto.Equal(a, b) }) &&
		out.GetRelayServer() == s.config.GetRelayServer() {
		out.ReviewedPaths, out.Paths = false, nil
	}
	if relay != nil && !slices.ContainsFunc(out.GetMembers(), func(m *spec.FleetMeshMember) bool { return m.GetServerId() == relay.GetServerId() }) {
		out.RelayServer, out.RelayAutomatic = "", false
	}
	notes = s.describeMembership(out, pending, selected, notes)
	if id := req.GetServerId(); id != "" && overrides[id] != s.config.GetEndpointOverrides()[id] {
		name := s.server(id).GetName()
		message := fmt.Sprintf("Clear the endpoint override for %s and test its detected candidates", name)
		if endpoint := overrides[id]; endpoint != "" {
			message = fmt.Sprintf("Allow private network tests to %s at %s", name, endpoint)
		}
		notes = append(notes, revision.Note{Reason: "mesh_endpoint", Message: message})
	}
	links, note, err := s.editLink(req)
	if err != nil {
		return nil, nil, err
	}
	out.Links = links
	if note != "" {
		notes = append(notes, revision.Note{Reason: "mesh_link", Message: note})
	}
	return out, notes, nil
}

func (s snapshot) server(id string) *v1.Server {
	i := slices.IndexFunc(s.servers, func(server *v1.Server) bool { return server.GetId() == id })
	if i < 0 {
		return nil
	}
	return s.servers[i]
}

func skipped(server *v1.Server, why string) revision.Note {
	return revision.Note{Reason: "mesh_skipped", Ref: resource.Ref{Scope: server.GetId()}, Message: fmt.Sprintf("%s won't join the mesh: %s", server.GetName(), why)}
}

func canPair(a, b *spec.FleetMeshMember) bool {
	return addresses.CanPair(a, b)
}

func networkAddress(n *v1.ServerNetwork, override string) (outer, endpoint string) {
	if override != "" {
		ep, _ := addresses.Endpoint(override)
		return ep.Addr().String(), override
	}
	for _, a := range []*v1.PublicAddress{n.GetIpv4(), n.GetIpv6()} {
		if ip, err := netip.ParseAddr(a.GetAddress()); err == nil && !a.GetUnproven() {
			return ip.String(), netip.AddrPortFrom(ip, addresses.Port).String()
		}
	}
	return "", ""
}

func overlappingRoute(rows []string, host, pool netip.Prefix) (local, reserved netip.Prefix) {
	for _, raw := range rows {
		p, err := netip.ParsePrefix(raw)
		if err != nil || p.Bits() == 0 {
			continue
		}
		if p.Overlaps(host) {
			return p, host
		}
		if p.Overlaps(pool) {
			return p, pool
		}
	}
	return local, reserved
}

// Status returns the planned addresses and latest agent observations.
func (m *Manager) Status(ctx context.Context) (*v1.GetServerMeshResponse, error) {
	s, err := m.load(ctx, m.fleet.List())
	if err != nil {
		return nil, err
	}
	linksErr := m.readPortLinks(ctx, &s)
	if err := m.collectNetworks(ctx, &s, false); err != nil {
		return nil, err
	}
	if err := m.collectPortPaths(ctx, &s, linksErr); err != nil {
		return nil, err
	}
	if err := m.describe(ctx, &s, false); err != nil {
		return nil, err
	}
	out := &v1.GetServerMeshResponse{RelayServerId: s.config.GetRelayServer(), RelayAutomatic: s.config.GetRelayAutomatic(), Overlay: s.config.GetOverlay(), ContainerPool: s.config.GetContainerPool()}
	m.mu.Lock()
	out.ChangeId = m.pending
	pending := m.pendingConfig
	m.mu.Unlock()
	if out.ChangeId != "" {
		p, err := m.engine.Change(ctx, out.ChangeId)
		if err != nil || p.State != store.ChangePlanned {
			out.ChangeId = ""
		}
	}
	for _, l := range s.config.GetLinks() {
		out.Links = append(out.Links, &v1.ServerMeshLink{
			FromSubnet: l.GetFirstSubnet(), ToSubnet: l.GetSecondSubnet(),
			From: s.network(l.GetFirstSubnet(), l.GetFirstScope()), To: s.network(l.GetSecondSubnet(), l.GetSecondScope()),
		})
	}
	for _, r := range s.config.GetRetired() {
		if waiting := s.waitingFor(r); len(waiting) > 0 {
			retirement := &v1.ServerMeshRetirement{Server: r.GetServerName(), WaitingServers: waiting}
			for _, id := range r.GetWaitFor() {
				server := s.server(id)
				if server != nil && s.acked[id] < r.GetGeneration() && server.GetConnection() != v1.Connection_CONNECTION_CONNECTED {
					retirement.AwayServers = append(retirement.AwayServers, server.GetName())
				}
			}
			out.Retirements = append(out.Retirements, retirement)
		}
	}
	members := s.effectiveMembers()
	host, pool, err := addresses.Ranges(out.Overlay, out.ContainerPool)
	if err != nil {
		return nil, err
	}
	if !s.usesPeerMTUs(s.config) {
		out.Mtu = meshPathMTU(s.config)
	}
	proposed, notes, _ := s.candidate(&v1.PlanServerMeshRequest{}, false)
	if !proto.Equal(pending, proposed) {
		out.ChangeId = ""
	}
	proposal := make(map[pathPair]*spec.FleetMeshPath)
	for _, p := range proposed.GetPaths() {
		proposal[pairOf(p.GetFirstServer(), p.GetSecondServer())] = p
	}
	for _, srv := range s.servers {
		out.Servers = append(out.Servers, s.serverStatus(srv, members, proposal, proposed.GetRelayServer(), notes, host, pool, out.GetChangeId()))
	}
	markProving(out.Servers, m.provingPairs())
	for _, row := range out.Servers {
		row.PortPaths = m.portPathStatus(&s, row.GetServerId())
		for _, peer := range row.GetPeers() {
			if rtt, ok := m.RTT(row.GetServerId(), peer.GetServerId()); ok {
				peer.RttMicros = rtt
			}
		}
	}
	return out, nil
}

func (s snapshot) peerStatus(peer *spec.FleetMeshMember, endpoint string, report *agentv1.MeshReport) *v1.ServerMeshPeer {
	id := peer.GetServerId()
	row := &v1.ServerMeshPeer{ServerId: id, Name: s.server(id).GetName()}
	for _, r := range report.GetPeers() {
		if r.GetServerId() != id {
			continue
		}
		row.ReceivedBytes, row.SentBytes = r.GetReceivedBytes(), r.GetSentBytes()
		row.ObservedEndpoint = r.GetObservedEndpoint()
		if t := r.GetLastHandshakeUnix(); t > 0 && t <= time.Now().Add(time.Minute).Unix() {
			row.LastHandshake = timestamppb.New(time.Unix(t, 0))
			row.Running = r.GetProbePassed() && r.GetProblem() == ""
		}
		switch r.GetProblem() {
		case "key":
			row.Problem, row.Reason = meshProblem("key_missing", "the peer key is missing. Review the mesh plan again")
		case "route":
			row.Problem, row.Reason = meshProblem("route_missing", "a mesh route is missing. Check for an overlapping route and reconnect the agent")
		}
		break
	}
	remote := s.reports[id].GetPublicKey()
	switch {
	case len(remote) > 0 && !bytes.Equal(remote, peer.GetPublicKey()):
		row.Running = false
		row.Problem, row.Reason = meshProblem("key_changed", "the peer's key changed. Review the mesh plan again")
	case row.Problem == "" && row.GetLastHandshake() == nil:
		if endpoint == "" {
			row.Problem, row.Reason = meshProblem("waiting_initiator", "the outbound-only peer hasn't reached this server. Check this server's public UDP endpoint and the peer's outbound route")
		} else {
			row.Problem, row.Reason = meshProblem("handshake_pending", "no handshake yet. Check the peer's advertised UDP endpoint and its upstream firewall")
		}
	case row.Problem == "" && !row.GetRunning():
		row.Problem, row.Reason = meshProblem("echo_failed", "WireGuard has a handshake, but its probe did not cross the tunnel. Check the mesh routes and firewall")
	case endpoint != "" && row.GetObservedEndpoint() != "" && row.GetObservedEndpoint() != endpoint:
		row.Problem, row.Reason = meshProblem("endpoint_changed", "WireGuard sees a different endpoint. Check address detection and the peer's endpoint override")
	}
	return row
}

// Heard says whether a server's agent has reported to this control plane on the
// stream it has now: until it has, what it holds isn't known here (ADR 0120).
func (m *Manager) Heard(server string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.streams[server]
	return s != nil && s.heardAny
}

// Applied are the fleet ingress paths a server's agent says its firewall holds now:
// those of the last policy it reported applied, which a newer one on its way
// doesn't take back (ADR 0120). Nothing while it holds none, or one this control
// plane doesn't know. known is false until there's something to go by: while
// the agent is away, and on its stream until it's been sent a policy or said one
// this control plane would send, as just after either starts. Its firewall keeps
// what it held meanwhile.
func (m *Manager) Applied(server string) (paths []*agentv1.MeshIngress, known bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.streams[server]
	if s == nil || s.applied == nil && s.last == nil {
		return nil, false
	}
	return s.applied.GetIngress(), true
}
