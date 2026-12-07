// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net"
	"net/netip"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/vishvananda/netlink"
	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// Shadow recovery (#1031). The proof runs on a WireGuard interface in a
// namespace only this process holds; timed elements in the probe table steer
// the candidate's exact outer tuple to it. It never writes the production
// interface, its peers, routes or admission. Prepare also admits the
// candidate source on the production listener by kernel timeout, so the
// committed move finds both paths admitted at both ends.
const (
	shadowZone       = fleet.ShadowZone
	shadowSteerTime  = 4 * time.Second
	shadowHandshake  = 5 * time.Second
	shadowRounds     = 30
	shadowNeeded     = 29
	shadowLastNeeded = 3
	shadowLifetime   = 37 * time.Second
	shadowEchoWait   = 800 * time.Millisecond
)

type shadowProof struct {
	lease   string
	tunnel  *shadowTunnel
	public  wgtypes.Key
	started bool
	cancel  chan struct{}
	timer   *time.Timer
}

// shadowLeg is a validated MeshShadowLeg.
type shadowLeg struct {
	server        string
	key           wgtypes.Key
	remote, local netip.AddrPort
	inner, peer   netip.Addr
	mtu           int
	initiate      bool
}

func parseShadowLegs(rows []*agentv1.MeshShadowLeg, keys bool) ([]shadowLeg, error) {
	if len(rows) == 0 || len(rows) > fleet.MaxServers {
		return nil, fmt.Errorf("a shadow lease needs 1 to %d legs, not %d", fleet.MaxServers, len(rows))
	}
	var legs []shadowLeg
	for _, row := range rows {
		leg := shadowLeg{server: row.GetServerId(), initiate: row.GetInitiate(), mtu: int(row.GetMtu())}
		var err error
		if leg.remote, err = netip.ParseAddrPort(row.GetRemote()); err != nil {
			return nil, fmt.Errorf("shadow leg to %s has remote %q: %w", leg.server, row.GetRemote(), err)
		}
		if leg.local, err = netip.ParseAddrPort(row.GetLocal()); err != nil {
			return nil, fmt.Errorf("shadow leg to %s has local ingress %q: %w", leg.server, row.GetLocal(), err)
		}
		leg.remote = netip.AddrPortFrom(leg.remote.Addr().Unmap(), leg.remote.Port())
		leg.local = netip.AddrPortFrom(leg.local.Addr().Unmap(), leg.local.Port())
		port := leg.local.Port()
		// A responder learns a far port a NAT chose (port 0); an initiator
		// sends from the address its route picks (unspecified local).
		learned := leg.remote.Port() == 0 && !leg.initiate
		routed := leg.local.Addr().IsUnspecified() && leg.initiate
		if port != fleet.Port && port != fleet.TransitPort || leg.remote.Port() != port && !learned ||
			leg.remote.Addr().Is4() != leg.local.Addr().Is4() || leg.remote.Addr() == leg.local.Addr() ||
			!leg.remote.Addr().IsGlobalUnicast() && !leg.remote.Addr().IsPrivate() || leg.local.Addr().IsUnspecified() && !routed {
			return nil, fmt.Errorf("shadow leg to %s pairs %s with %s; both need the same family and WireGuard port", leg.server, leg.remote, leg.local)
		}
		if leg.inner, err = netip.ParseAddr(row.GetAddress()); err != nil || !leg.inner.Is4() {
			return nil, fmt.Errorf("shadow leg to %s has inner address %q", leg.server, row.GetAddress())
		}
		if leg.peer, err = netip.ParseAddr(row.GetPeerAddress()); err != nil || !leg.peer.Is4() || leg.peer == leg.inner {
			return nil, fmt.Errorf("shadow leg to %s has peer inner address %q", leg.server, row.GetPeerAddress())
		}
		if leg.mtu < 1220 || leg.mtu > fleet.PathMTUIPv4 {
			return nil, fmt.Errorf("shadow leg to %s asks for %d-byte echoes", leg.server, leg.mtu)
		}
		if keys {
			if leg.key, err = wgtypes.NewKey(row.GetPublicKey()); err != nil {
				return nil, fmt.Errorf("shadow leg to %s has no public key: %w", leg.server, err)
			}
		}
		if len(legs) > 0 && (legs[0].inner != leg.inner || legs[0].mtu != leg.mtu) {
			return nil, errors.New("every shadow leg of one agent needs the same inner address and size")
		}
		legs = append(legs, leg)
	}
	return legs, nil
}

// shadowPrepared is the production policy a shadow lease asks for: the
// prepared lease without the parts that only start the proof.
func shadowPrepared(desired *agentv1.MeshDesired) *agentv1.MeshDesired {
	prepared := proto.CloneOf(desired)
	lease := prepared.GetPathLease()
	lease.TrialStart = false
	for _, leg := range lease.GetShadowLegs() {
		leg.PublicKey = nil
	}
	return prepared
}

func (m *Manager) logShadow(msg string, args ...any) {
	if m.Log != nil {
		m.Log.Warn("private network recovery", append([]any{"event", msg}, args...)...)
	}
}

// applyShadowLease prepares, starts or keeps a shadow proof. The caller
// holds m.mu.
func (m *Manager) applyShadowLease(ctx context.Context, desired *agentv1.MeshDesired) error {
	lease := desired.GetPathLease()
	if m.shadow != nil && m.shadow.lease != lease.GetId() {
		m.closeShadowLocked()
	}
	if m.trialID == lease.GetId() {
		// This lease already finished here. Keep the prepared policy for the
		// commit, or the settled one after a refusal.
		if m.trialPassed {
			return m.applyPolicy(ctx, shadowPrepared(desired))
		}
		return m.applyPolicy(ctx, lease.GetSettled())
	}
	prepared := shadowPrepared(desired)
	if !lease.GetTrialStart() {
		if m.shadow == nil {
			if problem := m.shadowEligible(prepared); problem != nil {
				m.logShadow("private network recovery refused this lease", "lease", lease.GetId(), "error", problem)
				m.shadowRefused(lease.GetId())
				return m.applyPolicy(ctx, lease.GetSettled())
			}
		}
		if err := m.applyPolicy(ctx, prepared); err != nil {
			return err
		}
		if err := m.admitShadowCandidates(ctx, prepared); err != nil {
			m.logShadow("can't admit the recovery candidate on the WireGuard listener", "lease", lease.GetId(), "error", err)
			m.shadowRefused(lease.GetId())
			return m.applyPolicy(ctx, lease.GetSettled())
		}
		if m.shadow == nil {
			return m.openShadowProof(prepared)
		}
		return nil
	}
	if m.shadow == nil {
		// Restarted or refused: this proof can't run.
		m.logShadow("a recovery proof started without its prepared shadow", "lease", lease.GetId())
		m.shadowRefused(lease.GetId())
		return m.applyPolicy(ctx, lease.GetSettled())
	}
	// Production and the shadow are independent: a policy update that isn't a
	// new revision (networks, DNS, ingress) applies at once, proof or not.
	if !proto.Equal(m.desired, prepared) {
		if err := m.applyPolicy(ctx, prepared); err != nil {
			return err
		}
	}
	if m.shadow.started {
		return nil
	}
	legs, err := parseShadowLegs(lease.GetShadowLegs(), true)
	if err != nil {
		m.logShadow("a recovery proof has unusable legs", "lease", lease.GetId(), "error", err)
		m.shadowRefused(lease.GetId())
		return nil
	}
	m.shadow.started = true
	proof := m.shadow
	if m.Fake {
		m.trialID, m.trialPassed = lease.GetId(), true
		m.closeShadowLocked()
		m.signalChange()
		return nil
	}
	// The proof outlives the message that started it; the lease's timer
	// and proof.cancel bound it.
	go m.runShadowProof(context.WithoutCancel(ctx), proof, legs)
	return nil
}

// shadowEligible repeats the controller's rule on this end: the production
// tunnel runs, every candidate source is exclusive on its listener, no
// listener admits any source, and no peer's kernel endpoint is a candidate.
func (m *Manager) shadowEligible(prepared *agentv1.MeshDesired) error {
	if m.Fake {
		return nil
	}
	lease := prepared.GetPathLease()
	settled := lease.GetSettled()
	if !m.running || !sameInnerPolicy(m.desired, settled) && !sameInnerPolicy(m.desired, prepared) {
		return errors.New("the production tunnel is not running the settled policy")
	}
	legs, err := parseShadowLegs(lease.GetShadowLegs(), false)
	if err != nil {
		return err
	}
	if _, usable := trialSources(prepared); !usable {
		return errors.New("a candidate source is already admitted on its WireGuard listener, or the listener admits any source")
	}
	c, err := wgctrl.New()
	if err != nil {
		return fmt.Errorf("open WireGuard control: %w", err)
	}
	defer c.Close()
	devices := map[string][]wgtypes.Peer{}
	for _, link := range []string{fleet.Interface, fleet.TransitInterface} {
		if !slices.ContainsFunc(legs, func(leg shadowLeg) bool { return shadowLegLink(&leg) == link }) {
			continue
		}
		device, err := c.Device(link)
		if err != nil {
			return fmt.Errorf("read %s: %w", link, err)
		}
		devices[link] = device.Peers
	}
	return checkShadowLegs(legs, settled, devices)
}

func shadowLegLink(leg *shadowLeg) string {
	if leg.local.Port() == fleet.TransitPort {
		return fleet.TransitInterface
	}
	return fleet.Interface
}

// checkShadowLegs is the exclusivity rule for each leg against the
// production peers and their kernel endpoints on that leg's listener.
func checkShadowLegs(legs []shadowLeg, settled *agentv1.MeshDesired, devices map[string][]wgtypes.Peer) error {
	for i := range legs {
		leg := &legs[i]
		link := shadowLegLink(leg)
		if link == fleet.TransitInterface && !leg.initiate {
			// The relay end learns each client's port, so it steers by
			// address. No other client may send from a moving client's address.
			endpoints := make(map[wgtypes.Key]netip.Addr, len(devices[link]))
			for j := range devices[link] {
				if ep := devices[link][j].Endpoint; ep != nil {
					endpoints[devices[link][j].PublicKey] = ep.AddrPort().Addr().Unmap()
				}
			}
			if err := relayLegConflict(legs, transitPeers(settled.GetTransit()), endpoints); err != nil {
				return err
			}
			continue
		}
		peers := settled.GetPeers()
		if link == fleet.TransitInterface {
			peers = transitPeers(settled.GetTransit())
		}
		if slices.ContainsFunc(peers, func(p *agentv1.MeshPeer) bool { return p.GetRoaming() }) {
			return fmt.Errorf("%s admits any source, so the candidate %s can't be shown unused", link, leg.remote)
		}
		for j := range devices[link] {
			peer := &devices[link][j]
			if peer.Endpoint != nil && peer.Endpoint.AddrPort().Addr().Unmap() == leg.remote.Addr() && peer.Endpoint.AddrPort().Port() == leg.remote.Port() {
				return fmt.Errorf("a production peer on %s already uses the candidate %s", link, leg.remote)
			}
		}
	}
	return nil
}

func (m *Manager) openShadowProof(prepared *agentv1.MeshDesired) error {
	lease := prepared.GetPathLease()
	legs, err := parseShadowLegs(lease.GetShadowLegs(), false)
	if err != nil {
		return err
	}
	private, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		return fmt.Errorf("make a shadow lease key: %w", err)
	}
	defer clear(private[:])
	proof := &shadowProof{lease: lease.GetId(), public: private.PublicKey(), cancel: make(chan struct{})}
	if !m.Fake {
		tunnel, err := openShadow(legs[0].inner, legs[0].mtu, &private)
		if err != nil {
			m.logShadow("can't open the recovery shadow tunnel", "lease", lease.GetId(), "error", err)
			namespaceProbe.Store(0)
			m.shadowRefused(lease.GetId())
			return nil
		}
		proof.tunnel = tunnel
	}
	until := time.Until(time.Unix(lease.GetExpiresUnix(), 0))
	proof.timer = time.AfterFunc(max(until, 0), func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.shadow == proof {
			m.closeShadowLocked()
		}
	})
	m.shadow = proof
	m.signalChange()
	return nil
}

// closeShadowLocked stops a proof and closes its namespace. The caller holds m.mu.
func (m *Manager) closeShadowLocked() {
	proof := m.shadow
	if proof == nil {
		return
	}
	m.shadow = nil
	close(proof.cancel)
	if proof.timer != nil {
		proof.timer.Stop()
	}
	if proof.tunnel != nil {
		if err := proof.tunnel.Close(); err != nil {
			m.logShadow("can't delete the recovery shadow tunnel; it goes with the namespace", "lease", proof.lease, "error", err)
		}
	}
}

// relayLegConflict refuses a relay-end proof when a transit peer that isn't
// one of the moving clients sends from a moving client's address, as behind
// one NAT: steering by address would capture its production packets.
func relayLegConflict(legs []shadowLeg, peers []*agentv1.MeshPeer, endpoints map[wgtypes.Key]netip.Addr) error {
	moving := make(map[string]bool, len(legs))
	for i := range legs {
		moving[legs[i].server] = true
	}
	for _, peer := range peers {
		key, err := wgtypes.NewKey(peer.GetPublicKey())
		if err != nil || moving[peer.GetServerId()] {
			continue
		}
		addr, ok := endpoints[key]
		if !ok {
			continue
		}
		for i := range legs {
			if legs[i].remote.Addr() == addr {
				return fmt.Errorf("transit peer %s also sends from %s, a moving client's address", peer.GetServerId(), addr)
			}
		}
	}
	return nil
}

// shadowRefused reports a lease as failed without a verdict: a refusal or a
// local error says nothing about the candidate, so the controller holds it
// without recording a rejection. The caller holds m.mu.
func (m *Manager) shadowRefused(lease string) {
	m.trialID, m.trialPassed, m.inconclusiveLease = lease, false, lease
	m.closeShadowLocked()
	m.signalChange()
}

// shadowCapable says whether this agent can run a proof: the probe table
// carries the shadow declarations and network namespaces can be made.
func (m *Manager) shadowCapable() bool {
	return m.Fake || m.shadowSteerable.Load() && namespacesWork()
}

// namespaceProbe caches whether network namespaces can be made: 0 unknown,
// 1 yes, 2 no. A failed openShadow sets it back to unknown.
var namespaceProbe atomic.Int32

func namespacesWork() bool {
	if v := namespaceProbe.Load(); v != 0 {
		return v == 1
	}
	done := make(chan bool, 1)
	go func() {
		// The goroutine returns with its thread locked, so Go retires the
		// thread and the namespace with it.
		runtime.LockOSThread()
		done <- unix.Unshare(unix.CLONE_NEWNET) == nil
	}()
	ok := <-done
	if ok {
		namespaceProbe.Store(1)
	} else {
		namespaceProbe.Store(2)
	}
	return ok
}

// shadowReport adds the open shadow's key to a report. The caller holds m.mu.
func (m *Manager) shadowReport(out *agentv1.MeshReport) {
	out.SupportsShadowRecovery = m.shadowCapable()
	out.ShadowInconclusive = m.inconclusiveLease != "" && m.inconclusiveLease == m.trialID && !m.trialPassed
	if p := m.shadow; p != nil && !p.started {
		out.ShadowLease = p.lease
		out.ShadowPublicKey = bytes.Clone(p.public[:])
	} else if p != nil {
		out.ShadowLease = p.lease
	}
}

func (m *Manager) finishShadowProof(proof *shadowProof, passed, conclusive bool, problem error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if problem != nil {
		m.logShadow("the recovery proof failed", "lease", proof.lease, "conclusive", conclusive, "error", problem)
	}
	if !passed && !conclusive {
		m.inconclusiveLease = proof.lease
	}
	if m.shadow == proof {
		m.closeShadowLocked()
	}
	select {
	case <-proof.cancel:
		if m.trialID != proof.lease {
			// Cancelled by a newer policy or the lease's expiry: it never passed.
			m.trialID, m.trialPassed = proof.lease, false
		}
	default:
	}
	if m.trialID != proof.lease || passed {
		m.trialID, m.trialPassed = proof.lease, passed
	}
	m.signalChange()
}

// runShadowProof steers the candidate tuple to the shadow, waits for the
// handshake and sends one full-size DF echo a second on every leg.
func (m *Manager) runShadowProof(ctx context.Context, proof *shadowProof, legs []shadowLeg) {
	started := time.Now()
	deadline := started.Add(shadowLifetime)
	passed, conclusive, err := m.proveShadow(ctx, proof, legs, started, deadline)
	cleanup, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	m.steering.Store(nil)
	if clearErr := m.runNft(cleanup, shadowSteerClear(), false); clearErr != nil {
		// The elements expire on their own within shadowSteerTime.
		m.logShadow("can't clear the recovery steering elements; they expire in 4 s", "lease", proof.lease, "error", clearErr)
	}
	if err := clearShadowConntrack(); err != nil {
		m.logShadow("can't clear the recovery flows; the next proof clears them first", "lease", proof.lease, "error", err)
	}
	m.finishShadowProof(proof, passed && err == nil, conclusive, err)
}

func (m *Manager) proveShadow(ctx context.Context, proof *shadowProof, legs []shadowLeg, started, deadline time.Time) (passed, conclusive bool, err error) {
	for i := range legs {
		if !legs[i].local.Addr().IsUnspecified() {
			continue
		}
		routes, err := netlink.RouteGet(net.IP(legs[i].remote.Addr().AsSlice()))
		if err != nil {
			return false, false, fmt.Errorf("find the source address toward the candidate %s: %w", legs[i].remote.Addr(), err)
		}
		if len(routes) == 0 || routes[0].Src == nil {
			return false, false, fmt.Errorf("the route toward the candidate %s has no source address", legs[i].remote.Addr())
		}
		src, _ := netip.AddrFromSlice(routes[0].Src)
		legs[i].local = netip.AddrPortFrom(src.Unmap(), legs[i].local.Port())
	}
	// A flow from an earlier proof on this tuple, or one an agent killed
	// mid-proof left, would hold the reply tuple for up to 120 s.
	if err := clearShadowConntrack(); err != nil {
		return false, false, err
	}
	steer := shadowSteerScript(legs, proof.tunnel.ListenPort())
	refresh := func() error {
		local, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		defer cancel()
		m.steering.Store(&steer)
		if err := m.runNft(local, steer, false); err != nil {
			return fmt.Errorf("steer the candidate tuple to shadow port %d: %w", proof.tunnel.ListenPort(), err)
		}
		return nil
	}
	if err := refresh(); err != nil {
		return false, false, err
	}
	for i := range legs {
		leg := &legs[i]
		if err := proof.tunnel.addShadowPeer(shadowPeer{key: leg.key, endpoint: leg.remote, inner: leg.peer, keepalive: leg.remote.Port() != 0}); err != nil {
			return false, false, err
		}
	}
	stopped := func() bool {
		select {
		case <-proof.cancel:
			return true
		default:
			return !time.Now().Before(deadline)
		}
	}
	// Handshake within 5 s on every leg. Every end that knows the far port
	// sends one early initiation when it adds its peer. Only the leg's
	// initiator starts its peer again, on a growing, jittered interval, so a
	// response slower than one interval still lands and crossed initiations
	// don't repeat in lockstep.
	refreshed := time.Now()
	restarts := make([]restartSchedule, len(legs))
	for i := range restarts {
		restarts[i] = newRestartSchedule(time.Now(), mrand.Float64)
	}
	for {
		if stopped() {
			return false, false, errors.New("the recovery proof was cancelled before its handshake")
		}
		state, err := proof.tunnel.peers()
		if err != nil {
			return false, false, err
		}
		if !slices.ContainsFunc(legs, func(leg shadowLeg) bool { return state[leg.key].handshake.IsZero() }) {
			break
		}
		if time.Since(started) > shadowHandshake {
			var missing []string
			for i := range legs {
				leg := &legs[i]
				if st := state[leg.key]; st.handshake.IsZero() {
					missing = append(missing, fmt.Sprintf("%s at %s from %s (initiator %t, endpoint %q, %d bytes sent, %d received)",
						leg.server, leg.remote, leg.local, leg.initiate, st.endpoint, st.tx, st.rx))
				}
			}
			return false, false, fmt.Errorf("no shadow handshake within 5 s on shadow port %d with %s", proof.tunnel.ListenPort(), strings.Join(missing, ", "))
		}
		time.Sleep(100 * time.Millisecond)
		if now := time.Now(); slices.ContainsFunc(restarts, func(r restartSchedule) bool { return !now.Before(r.next) }) {
			// Decide from the state after the sleep: a handshake that completed
			// meanwhile is kept.
			if state, err = proof.tunnel.peers(); err != nil {
				return false, false, err
			}
			for i := range legs {
				leg := &legs[i]
				if restarts[i].due(now, leg.initiate && leg.remote.Port() != 0, !state[leg.key].handshake.IsZero()) {
					if err := proof.tunnel.restartShadowPeer(shadowPeer{key: leg.key, endpoint: leg.remote, inner: leg.peer, keepalive: true}); err != nil {
						return false, false, err
					}
				}
			}
		}
		if err := refreshIfDue(refresh, &refreshed); err != nil {
			return false, false, err
		}
	}
	results := make(map[netip.Addr][]bool, len(legs))
	next := time.Now()
	for round := range shadowRounds {
		if stopped() {
			return false, false, fmt.Errorf("the recovery proof stopped after %d of %d echoes", round, shadowRounds)
		}
		if err := refresh(); err != nil {
			return false, false, err
		}
		sizes := make(map[netip.Addr]int, len(legs))
		for i := range legs {
			sizes[legs[i].peer] = legs[i].mtu
		}
		answered, err := shadowDo(proof.tunnel, func() (map[netip.Addr]bool, error) {
			return shadowEchoes(legs[0].inner, sizes, time.Now().Add(shadowEchoWait))
		})
		if err != nil {
			return false, false, err
		}
		state, err := proof.tunnel.peers()
		if err != nil {
			return false, false, err
		}
		for i := range legs {
			leg := &legs[i]
			got := state[leg.key].endpoint
			if leg.remote.Port() == 0 {
				// A learned far port: the address has to stay the candidate's.
				if ep, err := netip.ParseAddrPort(got); err == nil && ep.Addr().Unmap() == leg.remote.Addr() {
					got = leg.remote.String()
				}
			}
			if got != leg.remote.String() {
				return false, true, fmt.Errorf("the shadow endpoint for %s left the candidate %s for %q in echo %d", leg.server, leg.remote, got, round+1)
			}
			results[leg.peer] = append(results[leg.peer], answered[leg.peer])
			if misses := len(results[leg.peer]) - countTrue(results[leg.peer]); misses > shadowRounds-shadowNeeded {
				return false, true, fmt.Errorf("%d-byte shadow echoes with %s at %s missed %d of the first %d", leg.mtu, leg.server, leg.remote, misses, round+1)
			}
		}
		next = next.Add(time.Second)
		time.Sleep(time.Until(next))
	}
	for i := range legs {
		leg := &legs[i]
		rows := results[leg.peer]
		count := countTrue(rows)
		if count < shadowNeeded || slices.Contains(rows[len(rows)-shadowLastNeeded:], false) {
			return false, true, fmt.Errorf("%d-byte shadow echoes with %s at %s answered %d of %d, last three %v", leg.mtu, leg.server, leg.remote, count, len(rows), rows[len(rows)-shadowLastNeeded:])
		}
	}
	return true, true, nil
}

// restartSchedule paces an initiator's restarts of its shadow peer: 600 ms,
// then doubling, each within 25% either way.
type restartSchedule struct {
	next     time.Time
	interval time.Duration
	jitter   func() float64
}

func newRestartSchedule(start time.Time, jitter func() float64) restartSchedule {
	r := restartSchedule{interval: 600 * time.Millisecond, jitter: jitter}
	r.next = start.Add(r.spread())
	return r
}

func (r *restartSchedule) spread() time.Duration {
	return time.Duration(float64(r.interval) * (0.75 + 0.5*r.jitter()))
}

// due says whether to restart now, and moves the schedule on when it does.
// A responder, or a leg that has its handshake, never restarts.
func (r *restartSchedule) due(now time.Time, initiator, handshook bool) bool {
	if !initiator || handshook || now.Before(r.next) {
		return false
	}
	r.interval *= 2
	r.next = now.Add(r.spread())
	return true
}

func countTrue(rows []bool) int {
	count := 0
	for _, ok := range rows {
		if ok {
			count++
		}
	}
	return count
}

func refreshIfDue(refresh func() error, last *time.Time) error {
	if time.Since(*last) < time.Second {
		return nil
	}
	*last = time.Now()
	return refresh()
}

// shadowEchoes runs inside the shadow: one DF echo to each peer, with a
// random nonce the reply must carry back. The socket is open only for the
// round trip.
func shadowEchoes(local netip.Addr, sizes map[netip.Addr]int, deadline time.Time) (map[netip.Addr]bool, error) {
	lc := net.ListenConfig{Control: func(_, _ string, conn syscall.RawConn) error {
		var setErr error
		if err := conn.Control(func(fd uintptr) {
			setErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
		}); err != nil {
			return err
		}
		return setErr
	}}
	sock, err := lc.ListenPacket(context.Background(), "ip4:icmp", local.String())
	if err != nil {
		return nil, fmt.Errorf("open an echo socket in the shadow: %w", err)
	}
	defer sock.Close()
	if err := sock.SetDeadline(deadline); err != nil {
		return nil, err
	}
	pending := make(map[netip.Addr][]byte, len(sizes))
	for ip, size := range sizes {
		payload := make([]byte, size-28)
		if _, err := rand.Read(payload); err != nil {
			return nil, err
		}
		msg, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{Data: payload}}).Marshal(nil)
		if err != nil {
			return nil, err
		}
		if _, err := sock.WriteTo(msg, &net.IPAddr{IP: net.IP(ip.AsSlice())}); err == nil {
			pending[ip] = payload
		}
	}
	answered := make(map[netip.Addr]bool, len(sizes))
	buf := make([]byte, fleet.PathMTUIPv4)
	for len(pending) != 0 {
		n, from, err := sock.ReadFrom(buf)
		if err != nil {
			break
		}
		ip, err := netip.ParseAddr(from.String())
		if err != nil || pending[ip] == nil {
			continue
		}
		msg, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || msg.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		if reply, ok := msg.Body.(*icmp.Echo); ok && bytes.Equal(reply.Data, pending[ip]) {
			answered[ip] = true
			delete(pending, ip)
		}
	}
	return answered, nil
}

// clearShadowConntrack deletes every flow in the shadow zone, in both
// families. Only steering elements put a flow there.
func clearShadowConntrack() error {
	for _, family := range []netlink.InetFamily{netlink.FAMILY_V4, netlink.FAMILY_V6} {
		if _, err := netlink.ConntrackDeleteFilters(netlink.ConntrackTable, family, shadowZoneFlows{}); err != nil {
			return fmt.Errorf("delete the recovery flows in conntrack zone %d: %w", shadowZone, err)
		}
	}
	return nil
}

type shadowZoneFlows struct{}

func (shadowZoneFlows) MatchConntrackFlow(flow *netlink.ConntrackFlow) bool {
	return flow.Zone == shadowZone
}

// shadowDeclarations adds the shadow's sets, maps and rules to the probe
// table. Nothing selects the shadow zone without an element. Each proven leg
// has three elements: its arriving tuple, that tuple's shadow port for the
// redirect, and the shadow's own sending tuple, in the set for its
// WireGuard port. A NAT in front of the far end may change its port, so the
// sending tuple leaves the far port out.
func shadowDeclarations() string {
	var b strings.Builder
	for _, f := range []struct{ suffix, family, addr string }{{"4", "ip", "ipv4_addr"}, {"6", "ip6", "ipv6_addr"}} {
		fmt.Fprintf(&b, "add set %s shadow_in%s { type %s . %s . inet_service; flags timeout; }\n", pathTable, f.suffix, f.addr, f.addr)
		fmt.Fprintf(&b, "add map %s shadow_port%s { type %s . %s . inet_service : inet_service; flags timeout; }\n", pathTable, f.suffix, f.addr, f.addr)
		for _, port := range []int{fleet.Port, fleet.TransitPort} {
			fmt.Fprintf(&b, "add set %s shadow_out%s_%d { type %s . inet_service . %s; flags timeout; }\n", pathTable, f.suffix, port, f.addr, f.addr)
		}
	}
	b.WriteString("add chain " + pathTable + " shadow_nat_in { type nat hook prerouting priority -104; policy accept; }\n")
	b.WriteString("add chain " + pathTable + " shadow_nat_out { type nat hook postrouting priority 95; policy accept; }\n")
	for _, f := range []struct{ suffix, family string }{{"4", "ip"}, {"6", "ip6"}} {
		in := fmt.Sprintf("%[1]s saddr . %[1]s daddr . udp dport", f.family)
		out := fmt.Sprintf("%[1]s saddr . udp sport . %[1]s daddr", f.family)
		back := fmt.Sprintf("%[1]s daddr . udp dport . %[1]s saddr", f.family)
		fmt.Fprintf(&b, "add rule %s zone_in %s @shadow_in%s counter ct zone set %d\n", pathTable, in, f.suffix, shadowZone)
		fmt.Fprintf(&b, "add rule %s shadow_nat_in ct zone %d %s @shadow_in%s counter dnat to :%s map @shadow_port%s\n", pathTable, shadowZone, in, f.suffix, in, f.suffix)
		for _, port := range []int{fleet.Port, fleet.TransitPort} {
			set := fmt.Sprintf("@shadow_out%s_%d", f.suffix, port)
			fmt.Fprintf(&b, "add rule %s zone_out meta l4proto udp %s %s counter ct zone set %d\n", pathTable, out, set, shadowZone)
			fmt.Fprintf(&b, "add rule %s shadow_nat_out ct zone %d meta l4proto udp %s %s counter snat to :%d\n", pathTable, shadowZone, out, set, port)
			fmt.Fprintf(&b, "add rule %s input ct zone %d meta l4proto udp %s %s counter meta mark set meta mark | %#x\n", pathTable, shadowZone, back, set, nftables.MeshIngressMark)
		}
	}
	return b.String()
}

func shadowSteerClear() string {
	var b strings.Builder
	for _, suffix := range []string{"4", "6"} {
		fmt.Fprintf(&b, "flush set %[1]s shadow_in%[2]s\nflush map %[1]s shadow_port%[2]s\n", pathTable, suffix)
		for _, port := range []int{fleet.Port, fleet.TransitPort} {
			fmt.Fprintf(&b, "flush set %s shadow_out%s_%d\n", pathTable, suffix, port)
		}
	}
	return b.String()
}

// shadowSteerScript replaces every steering element with fresh 4 s ones.
func shadowSteerScript(legs []shadowLeg, port int) string {
	var b strings.Builder
	b.WriteString(shadowSteerClear())
	timeout := shadowSteerTime.Milliseconds()
	for i := range legs {
		leg := &legs[i]
		suffix := "4"
		if leg.local.Addr().Is6() {
			suffix = "6"
		}
		remote, local, wg := leg.remote.Addr(), leg.local.Addr(), leg.local.Port()
		fmt.Fprintf(&b, "add element %s shadow_in%s { %s . %s . %d timeout %dms }\n", pathTable, suffix, remote, local, wg, timeout)
		fmt.Fprintf(&b, "add element %s shadow_port%s { %s . %s . %d timeout %dms : %d }\n", pathTable, suffix, remote, local, wg, timeout, port)
		fmt.Fprintf(&b, "add element %s shadow_out%s_%d { %s . %d . %s timeout %dms }\n", pathTable, suffix, wg, local, port, remote, timeout)
	}
	return b.String()
}

// loadPathRules installs the probe table with the shadow declarations and
// any live steering, in one transaction. If this kernel or nft refuses the
// shadow part, probes still load without it, and recovery fails its proof.
func (m *Manager) loadPathRules(ctx context.Context, families []string, lease time.Duration) error {
	base := pathRules(families, lease)
	steer := ""
	if current := m.steering.Load(); current != nil {
		steer = *current
	}
	err := m.runNft(ctx, base+shadowDeclarations()+steer, false)
	m.shadowSteerable.Store(err == nil)
	if err == nil {
		return nil
	}
	m.logShadow("the probe table loaded without recovery steering", "error", err)
	return m.runNft(ctx, base, false)
}

// shadowAdmission admits each candidate source on the production listener
// until the shadow lease expires, by kernel timeout.
func shadowAdmission(policy *agentv1.MeshDesired) string {
	lease := policy.GetPathLease()
	if !lease.GetShadow() {
		return ""
	}
	sources, ok := trialSources(policy)
	if !ok {
		return ""
	}
	return trialElements(sources, false, time.Until(time.Unix(lease.GetExpiresUnix(), 0)))
}

func (m *Manager) admitShadowCandidates(ctx context.Context, prepared *agentv1.MeshDesired) error {
	if m.Fake {
		return nil
	}
	script := shadowAdmission(prepared)
	if script == "" {
		return nil
	}
	local, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return m.runNft(local, script, false)
}

// selfRestore runs when an automatic return's previous-ingress lease
// expires. It sends this agent's own pinned full-size echoes; a peer that
// misses as many in a row as confirmation counts (3, about a second apart)
// gets its previous endpoint back, still admitted. A connected controller
// already restores at 30 s; this covers a stream that is gone.
func (m *Manager) selfRestore(lease *agentv1.MeshPathLease, settled *agentv1.MeshDesired) *agentv1.MeshDesired {
	if len(lease.GetRestorePeers()) == 0 || m.Fake || !m.running {
		return settled
	}
	sample := func() []*agentv1.MeshHandshake {
		// The lease has expired, but its overlap rules remain in the kernel
		// until this check decides which policy to install.
		if err := repinMovedPeers(m.desired); err != nil {
			m.logShadow("can't restore the selected endpoint to confirm an automatic return", "error", err)
			return nil
		}
		rows, err := readKernel(settled)
		if err != nil {
			m.logShadow("can't read WireGuard to confirm an automatic return", "error", err)
			return nil
		}
		// Both ends' leases end together, so the other end may echo now too.
		exchangePeerEchoes(context.Background(), settled, rows, true, m.firstEchoHold(echoInStep))
		return rows
	}
	out, restored := restoreAfterMisses(lease, settled, sample, func() { time.Sleep(time.Second) })
	for _, id := range restored {
		m.logShadow("no full-size echo on the returned path in 3 tries; wrote the previous endpoint back", "peer", id)
	}
	return out
}

// selfRestoreMisses is the miss count the controller's confirmation uses.
const selfRestoreMisses = 3

// restoreAfterMisses probes until every restore peer has confirmed once or
// missed selfRestoreMisses full-size echoes in a row.
func restoreAfterMisses(lease *agentv1.MeshPathLease, settled *agentv1.MeshDesired,
	sample func() []*agentv1.MeshHandshake, wait func(),
) (*agentv1.MeshDesired, []string) {
	confirmed := map[string]bool{}
	misses := map[string]int{}
	for try := range selfRestoreMisses {
		if try > 0 {
			wait()
		}
		for _, row := range sample() {
			if row.GetProbeMtu() == 0 || !measuredSettledPath(settled, row) {
				continue
			}
			id := row.GetServerId()
			if row.GetFullProbePassed() {
				confirmed[id] = true
			} else {
				misses[id]++
			}
		}
		pending := false
		for _, restore := range lease.GetRestorePeers() {
			pending = pending || !confirmed[restore.GetServerId()]
		}
		if !pending {
			return settled, nil
		}
	}
	for _, restore := range lease.GetRestorePeers() {
		id := restore.GetServerId()
		if misses[id] < selfRestoreMisses {
			// An echo off the selected endpoint supplies no rollback evidence.
			confirmed[id] = true
		}
	}
	return restoreUnconfirmed(lease, settled, confirmed)
}

// restoreUnconfirmed keeps each confirmed restore peer and writes the
// previous endpoint back for the rest.
func restoreUnconfirmed(lease *agentv1.MeshPathLease, settled *agentv1.MeshDesired, confirmed map[string]bool) (*agentv1.MeshDesired, []string) {
	out := settled
	var restored []string
	for _, restore := range lease.GetRestorePeers() {
		previous, err := fleet.Endpoint(restore.GetEndpoint())
		if err != nil || confirmed[restore.GetServerId()] {
			continue
		}
		if out == settled {
			out = proto.CloneOf(settled)
		}
		for _, peer := range out.GetPeers() {
			if peer.GetServerId() != restore.GetServerId() {
				continue
			}
			peer.Endpoint = previous.String()
			if ip := previous.Addr().String(); ip != peer.GetOuterAddress() && !slices.Contains(peer.GetAlternateOuterAddresses(), ip) {
				peer.AlternateOuterAddresses = append(peer.AlternateOuterAddresses, ip)
			}
			restored = append(restored, peer.GetServerId())
		}
	}
	return out, restored
}
