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
	local, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil || !local.Addr().Is4() {
		return
	}
	results := map[netip.Addr]int{}
	index := map[netip.Addr]int{}
	for i, row := range rows {
		if row.GetProblem() != "" {
			continue
		}
		remote, err := netip.ParsePrefix(desired.GetPeers()[i].GetAddress())
		if err == nil {
			results[remote.Addr()] = 44 // 20 bytes IPv4, 8 bytes ICMP and a 16-byte nonce.
			index[remote.Addr()] = i
		}
	}
	c, err := wgctrl.New()
	if err != nil {
		return
	}
	defer c.Close()
	relayBefore := relayProbeEndpoint(c, desired)
	probeEchoes(local.Addr(), "", time.Now().Add(900*time.Millisecond), results, func(ip netip.Addr) {
		i := index[ip]
		row, peer := rows[i], desired.GetPeers()[i]
		row.ProbePassed = true
		device, err := c.Device(fleet.Interface)
		if err != nil {
			return
		}
		endpoint := endpointOf(device, peer.GetPublicKey())
		if endpoint == "" || endpoint != row.GetObservedEndpoint() {
			return
		}
		if remote, err := netip.ParseAddrPort(peer.GetEndpoint()); err == nil &&
			slices.Contains(desired.GetTransit().GetForward(), netip.PrefixFrom(remote.Addr(), 32).String()) {
			if relayBefore == "" || relayBefore != relayProbeEndpoint(c, desired) {
				return
			}
			row.ProbeRelayEndpoint = relayBefore
		}
		row.ProbeEndpoint, row.ProbeGeneration = endpoint, desired.GetGeneration()
	})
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
func probeEchoes(local netip.Addr, link string, deadline time.Time, sizes map[netip.Addr]int, pass func(netip.Addr)) {
	lc := net.ListenConfig{Control: func(_, _ string, conn syscall.RawConn) error {
		var setErr error
		err := conn.Control(func(fd uintptr) {
			if link != "" {
				if setErr = unix.BindToDevice(int(fd), link); setErr != nil {
					return
				}
			}
			setErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
		})
		if err != nil {
			return err
		}
		return setErr
	}}
	sock, err := lc.ListenPacket(context.Background(), "ip4:icmp", local.String())
	if err != nil {
		return
	}
	defer sock.Close()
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
func (m *Manager) probeDNS() {
	m.mu.Lock()
	if !m.running || m.dns.records.Load() == nil {
		m.mu.Unlock()
		return
	}
	desired := m.desired
	rows, err := readKernel(desired)
	m.mu.Unlock()
	if err == nil {
		probePeers(desired, rows)
		m.rememberPeerProbes(desired, rows)
	}
}

func (m *Manager) rememberPeerProbes(desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.desired != desired || !m.running || m.dns.records.Load() == nil {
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
