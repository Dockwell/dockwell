// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/rand"
	"net"
	"net/netip"
	"slices"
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

func probePeerEchoesContext(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool) {
	samplePeerEchoes(ctx, desired, rows, full)
}

// samplePeerEchoes reports whether the observed endpoints stayed stable during
// the exchange. Stream reports also use the echo verdicts on roaming paths.
func samplePeerEchoes(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool) bool {
	if ctx.Err() != nil {
		return false
	}
	local, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil || !local.Addr().Is4() {
		return false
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
		return true
	}
	c, err := wgctrl.New()
	if err != nil {
		return false
	}
	defer c.Close()
	before, err := c.Device(fleet.Interface)
	if err != nil {
		return false
	}
	relayBefore := relayProbeEndpoint(c, desired)
	// Both sizes use independent nonces and share one deadline and endpoint
	// observation. A dead path costs one timeout for both checks.
	deadline := time.Now().Add(900 * time.Millisecond)
	smallPassed := make(map[netip.Addr]bool, len(small))
	fullPassed := make(map[netip.Addr]bool, len(ceilings))
	var fullDone chan struct{}
	if len(ceilings) != 0 {
		fullDone = make(chan struct{})
		go func() {
			probeEchoesContext(ctx, local.Addr(), deadline, ceilings, func(ip netip.Addr) { fullPassed[ip] = true })
			close(fullDone)
		}()
	}
	probeEchoesContext(ctx, local.Addr(), deadline, small, func(ip netip.Addr) { smallPassed[ip] = true })
	if fullDone != nil {
		<-fullDone
	}
	if ctx.Err() != nil {
		return false
	}
	after, err := c.Device(fleet.Interface)
	if err != nil {
		return false
	}
	relayAfter := relayProbeEndpoint(c, desired)
	stable := relayBefore == relayAfter
	for ip, i := range index {
		row, peer := rows[i], desired.GetPeers()[i]
		row.ProbePassed = smallPassed[ip]
		endpoint := endpointOf(after, peer.GetPublicKey())
		if endpoint != row.GetObservedEndpoint() || endpoint != endpointOf(before, peer.GetPublicKey()) {
			stable = false
			continue
		}
		if endpoint == "" {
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
	return stable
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
	m.sampleDNS(ctx, readKernelPath, samplePeerEchoes)
}

// cancelDNSProbe requires m.mu. The sampler clears its slot when it returns.
func (m *Manager) cancelDNSProbe() {
	if m.dnsProbeCancel != nil {
		m.dnsProbeCancel()
	}
}

func (m *Manager) sampleDNS(ctx context.Context,
	read func(*agentv1.MeshDesired, bool) ([]*agentv1.MeshHandshake, string, error),
	probe func(context.Context, *agentv1.MeshDesired, []*agentv1.MeshHandshake, bool) bool,
) {
	m.mu.Lock()
	if !m.running || m.dns.records.Load() == nil || m.dnsProbeCancel != nil || ctx.Err() != nil {
		m.mu.Unlock()
		return
	}
	// Installed policies are immutable. Re-pin under the lock because it can
	// write endpoints, then release the lock for the read-only echo exchange.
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

	stable := probe(ctx, desired, rows, false)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.dnsProbeCancel = nil
	if !stable || ctx.Err() != nil || !m.running || m.desired != desired || settledPolicy(desired, time.Now()) != desired {
		return
	}
	// WireGuard can roam while the echo runs, even without a policy update.
	current, currentRelay, err := read(desired, true)
	if err != nil || currentRelay != relay || !slices.EqualFunc(rows, current, sameProbePath) || ctx.Err() != nil {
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
