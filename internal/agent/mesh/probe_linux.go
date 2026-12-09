// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl"

	fleet "github.com/dockwell/dockwell/internal/mesh"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// probePeers verifies a data packet arrived through each authenticated peer.
// Only the peer's exact WireGuard /32 may exchange ICMP echo in the firewall.
func probePeers(desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake) {
	probePeerEchoes(desired, rows, true)
}

func probePeerEchoes(desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool) {
	probePeerEchoesContext(context.Background(), desired, rows, full)
}

// probePeerEchoesContext sends every echo at once. It suits an echo on this
// agent's own clock, which the other end isn't likely to be sending at the
// same moment.
func probePeerEchoesContext(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool) {
	exchangePeerEchoes(ctx, desired, rows, full, nil)
}

// probePeerEchoesHolding is for an echo the other end may be sending at the
// same moment, after an event both see: it holds the echoes holdsFirstEcho
// names (#1086). keySet is when this agent last gave the interface a new
// private key.
func probePeerEchoesHolding(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool, keySet time.Time) {
	exchangePeerEchoes(ctx, desired, rows, full, &keySet)
}

// exchangePeerEchoes holds the first echoes when keySet isn't nil.
func exchangePeerEchoes(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool, keySet *time.Time) {
	if ctx.Err() != nil {
		return
	}
	local, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil || !local.Addr().Is4() {
		return
	}
	small := map[netip.Addr]int{}
	ceilings := map[netip.Addr]int{}
	index := map[netip.Addr]int{}
	for i, row := range rows {
		if row.GetProblem() != "" {
			continue
		}
		peer := desired.GetPeers()[i]
		remote, err := netip.ParsePrefix(peer.GetAddress())
		if err == nil {
			ip := remote.Addr()
			small[ip], index[ip] = 44, i
			if mtu := peer.GetRouteMtu(); full && mtu >= 576 && mtu <= fleet.PathMTUIPv4 {
				ceilings[ip] = int(mtu)
			}
		}
	}
	if len(small) == 0 {
		return
	}
	c, err := wgctrl.New()
	if err != nil {
		return
	}
	defer c.Close()
	before, err := c.Device(fleet.Interface)
	if err != nil {
		return
	}
	relayBefore := relayProbeEndpoint(c, desired)
	// Both sizes use independent nonces and share one deadline and endpoint
	// observation. A dead path costs one timeout for both checks. Echoes this
	// end holds until the other end has started the tunnel (#1086) go out
	// together after the hold, with their own deadline.
	now := time.Now()
	later := now
	var held map[netip.Addr]bool
	if keySet != nil {
		held = heldEchoes(before, desired.GetPeers(), index, now, *keySet)
	}
	if len(held) != 0 {
		later = now.Add(firstEchoDelay())
	}
	smallGroups, fullGroups := splitEchoes(small, held, now, later), splitEchoes(ceilings, held, now, later)
	var wg sync.WaitGroup
	for _, group := range slices.Concat(smallGroups, fullGroups) {
		wg.Go(func() { group.run(ctx, local.Addr()) })
	}
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	smallPassed, fullPassed := passedIn(smallGroups), passedIn(fullGroups)
	rtts := rttIn(smallGroups)
	after, err := c.Device(fleet.Interface)
	if err != nil {
		return
	}
	relayAfter := relayProbeEndpoint(c, desired)
	for ip, i := range index {
		row, peer := rows[i], desired.GetPeers()[i]
		row.ProbePassed = smallPassed[ip]
		if d, ok := rtts[ip]; ok && row.ProbePassed {
			row.RttMicros = uint32(max(1, min(d.Microseconds(), int64(^uint32(0)))))
		}
		endpoint := endpointOf(after, peer.GetPublicKey())
		if endpoint == "" || endpoint != row.GetObservedEndpoint() || endpoint != endpointOf(before, peer.GetPublicKey()) {
			continue
		}
		relay := ""
		if remote, err := netip.ParseAddrPort(peer.GetEndpoint()); err == nil &&
			slices.Contains(desired.GetTransit().GetForward(), netip.PrefixFrom(remote.Addr(), 32).String()) {
			if relayBefore == "" || relayBefore != relayAfter {
				continue
			}
			relay = relayBefore
		}
		row.ProbeEndpoint, row.ProbeRelayEndpoint, row.ProbeGeneration = endpoint, relay, desired.GetGeneration()
		if ceilings[ip] != 0 {
			row.ProbeMtu, row.FullProbePassed = peer.GetRouteMtu(), fullPassed[ip]
		}
	}
}

func relayProbeEndpoint(c *wgctrl.Client, desired *agentv1.MeshDesired) string {
	transit := desired.GetTransit()
	if len(transit.GetPeers()) == 1 && transit.GetPeers()[0].GetKeepAlive() {
		if device, err := c.Device(fleet.TransitInterface); err == nil {
			return endpointOf(device, transit.GetPeers()[0].GetPublicKey())
		}
	}
	return ""
}

// run sends the group's echoes at its time, unless ctx ends first, and
// waits for their replies until echoTimeout after it.
func (g *echoGroup) run(ctx context.Context, local netip.Addr) {
	if wait := time.Until(g.at); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
	}
	sent := time.Now()
	probeEchoesContext(ctx, local, g.at.Add(echoTimeout), g.sizes, func(ip netip.Addr) {
		g.passed[ip] = true
		if g.rtt != nil {
			g.rtt[ip] = time.Since(sent)
		}
	})
}

// probeEchoes requires an exact, nonce-bound reply at the requested IP size.
func probeEchoes(local netip.Addr, deadline time.Time, sizes map[netip.Addr]int, pass func(netip.Addr)) {
	probeEchoesContext(context.Background(), local, deadline, sizes, pass)
}

func probeEchoesContext(ctx context.Context, local netip.Addr, deadline time.Time, sizes map[netip.Addr]int, pass func(netip.Addr)) {
	lc := net.ListenConfig{Control: func(_, _ string, conn syscall.RawConn) error {
		var setErr error
		err := conn.Control(func(fd uintptr) {
			if setErr = unix.BindToDevice(int(fd), fleet.Interface); setErr != nil {
				return
			}
			setErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
		})
		if err != nil {
			return err
		}
		return setErr
	}}
	sock, err := lc.ListenPacket(ctx, "ip4:icmp", local.String())
	if err != nil {
		return
	}
	exchangeEchoes(ctx, sock, deadline, sizes, pass)
}

func exchangeEchoes(ctx context.Context, sock net.PacketConn, deadline time.Time, sizes map[netip.Addr]int, pass func(netip.Addr)) {
	defer sock.Close()
	stop := context.AfterFunc(ctx, func() { _ = sock.Close() })
	defer stop()
	if err := sock.SetDeadline(deadline); err != nil {
		return
	}
	pending := make(map[netip.Addr][]byte, len(sizes))
	for ip, mtu := range sizes {
		payload := make([]byte, mtu-28)
		if _, err := rand.Read(payload); err != nil {
			return
		}
		msg, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{Data: payload}}).Marshal(nil)
		if err != nil {
			return
		}
		if _, err := sock.WriteTo(msg, &net.IPAddr{IP: net.IP(ip.AsSlice())}); err == nil {
			pending[ip] = payload
		}
	}
	buf := make([]byte, fleet.PathMTUIPv4)
	for len(pending) != 0 {
		n, from, err := sock.ReadFrom(buf)
		if err != nil {
			return
		}
		ip, err := netip.ParseAddr(from.String())
		if err != nil || pending[ip] == nil {
			continue
		}
		m, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		reply, ok := m.Body.(*icmp.Echo)
		if ok && bytes.Equal(reply.Data, pending[ip]) {
			pass(ip)
			delete(pending, ip)
		}
	}
}

// probeDNS follows data-plane reachability even when there is no control stream.
func (m *Manager) probeDNS(ctx context.Context) {
	m.sampleDNS(ctx, readKernelPath, probePeerEchoesContext)
}

// cancelDNSProbe requires m.mu. The sampler clears its slot when it returns.
func (m *Manager) cancelDNSProbe() {
	if m.dnsProbeCancel != nil {
		m.dnsProbeCancel()
	}
}

func (m *Manager) sampleDNS(ctx context.Context,
	read func(*agentv1.MeshDesired, bool) ([]*agentv1.MeshHandshake, string, error),
	probe func(context.Context, *agentv1.MeshDesired, []*agentv1.MeshHandshake, bool),
) {
	m.mu.Lock()
	if !m.running || m.dns.records.Load() == nil || m.dnsProbeCancel != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	// Re-pin under the lock because it can write endpoints, then release the
	// lock for the read-only echo exchange.
	desired := m.desired
	if err := repinOverlap(desired); err != nil {
		m.mu.Unlock()
		return
	}
	rows, relay, err := read(desired, true)
	if err != nil {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	m.dnsProbeCancel = cancel
	m.mu.Unlock()

	probe(ctx, desired, rows, false)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.dnsProbeCancel = nil
	if ctx.Err() != nil || !m.running || m.desired != desired {
		return
	}
	if slices.ContainsFunc(rows, func(row *agentv1.MeshHandshake) bool { return row.GetProbeEndpoint() != "" }) {
		// WireGuard can roam after the echo's last endpoint read. Keep the
		// reachability verdict and withhold attribution to a path that changed.
		current, currentRelay, err := read(desired, true)
		for i, row := range rows {
			if row.GetProbeEndpoint() == "" {
				continue
			}
			echoRelay := row.GetProbeRelayEndpoint()
			if err != nil || i >= len(current) || !sameProbePath(row, current[i]) ||
				echoRelay != "" && (echoRelay != relay || echoRelay != currentRelay) {
				row.ProbeEndpoint, row.ProbeRelayEndpoint, row.ProbeGeneration = "", "", 0
			}
		}
	}
	if ctx.Err() != nil || settledPolicy(desired, time.Now()) != desired {
		return
	}
	m.rememberPeerProbes(desired, rows)
}

func sameProbePath(before, after *agentv1.MeshHandshake) bool {
	return before.GetServerId() == after.GetServerId() && before.GetProblem() == after.GetProblem() &&
		before.GetObservedEndpoint() == after.GetObservedEndpoint()
}

// Record under the same lock used for trial activation. Activation can run its
// own settled-path check when a maintenance echo is still in flight.
func (m *Manager) rememberPeerProbes(desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake) {
	settled := desired.GetPathLease().GetSettled()
	if settled == nil {
		settled = desired
	}
	digest := fleet.PolicyDigest(settled)
	if !bytes.Equal(m.echoPolicy, digest) {
		m.echoPolicy = digest
		m.recentEchoes = make(map[string]time.Time)
	}
	now := time.Now()
	for _, row := range rows {
		if pinnedSettledEcho(settled, row) {
			m.recentEchoes[row.GetServerId()] = now
		}
	}
	if m.dns.records.Load() == nil {
		return
	}
	if m.dnsFailures == nil {
		m.dnsFailures = map[string]uint8{}
	}
	down := map[string]bool{}
	for _, row := range rows {
		id := row.GetServerId()
		switch {
		case row.GetProblem() != "":
			m.dnsFailures[id] = 2
		case row.GetProbePassed():
			delete(m.dnsFailures, id)
		case m.dnsFailures[id] < 2:
			m.dnsFailures[id]++
		}
		if m.dnsFailures[id] >= 2 {
			down[id] = true
		}
	}
	m.dns.reach.Store(&down)
}
