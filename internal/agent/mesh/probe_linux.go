// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"crypto/rand"
	"net"
	"net/netip"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
)

// probePeers verifies a data packet arrived through each authenticated peer.
// Only the peer's exact WireGuard /32 may exchange ICMP echo in the firewall.
func probePeers(desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake) {
	local, err := netip.ParsePrefix(desired.GetAddress())
	if err != nil || !local.Addr().Is4() {
		return
	}
	sock, err := icmp.ListenPacket("ip4:icmp", local.Addr().String())
	if err != nil {
		return
	}
	defer sock.Close()
	if err := sock.SetDeadline(time.Now().Add(900 * time.Millisecond)); err != nil {
		return
	}
	results := map[netip.Addr]*agentv1.MeshHandshake{}
	for i, row := range rows {
		if row.GetProblem() != "" {
			continue
		}
		remote, err := netip.ParsePrefix(desired.GetPeers()[i].GetAddress())
		if err == nil {
			results[remote.Addr()] = row
		}
	}
	nonce := make([]byte, 16)
	if _, err := rand.Read(nonce); err != nil {
		return
	}
	msg, err := (&icmp.Message{Type: ipv4.ICMPTypeEcho, Body: &icmp.Echo{Data: nonce}}).Marshal(nil)
	if err != nil {
		return
	}
	for ip := range results {
		if _, err := sock.WriteTo(msg, &net.IPAddr{IP: net.IP(ip.AsSlice())}); err != nil {
			delete(results, ip)
		}
	}
	buf := make([]byte, 256)
	for len(results) != 0 {
		n, from, err := sock.ReadFrom(buf)
		if err != nil {
			return
		}
		ip, err := netip.ParseAddr(from.String())
		if err != nil || results[ip] == nil {
			continue
		}
		m, err := icmp.ParseMessage(1, buf[:n])
		if err != nil || m.Type != ipv4.ICMPTypeEchoReply {
			continue
		}
		reply, ok := m.Body.(*icmp.Echo)
		if !ok || !bytes.Equal(reply.Data, nonce) {
			continue
		}
		results[ip].ProbePassed = true
		delete(results, ip)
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
