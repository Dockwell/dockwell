// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netif"
)

// probeDNSBridges tests a running injected container on each occupied bridge.
// A socket opened on the host itself would bypass the bridge's INPUT firewall.
func (m *Manager) probeDNSBridges(ctx context.Context) {
	m.mu.Lock()
	rules := m.dnsRules
	var bridges []network
	for bridge := range m.dns.sockets {
		bridges = append(bridges, bridge)
	}
	m.mu.Unlock()
	if len(bridges) == 0 || rules == "" {
		return
	}
	rows, err := m.Docker.ListContainers(ctx, map[string][]string{"label": {docker.LabelMeshDNS}, "status": {"running"}})
	if err != nil {
		return
	}
	var blocked atomic.Bool
	var probes sync.WaitGroup
	slots := make(chan struct{}, 8)
	for _, bridge := range bridges {
		alias := fleet.DNSAddress(bridge.subnet, 0)
		for i := range rows {
			row := &rows[i]
			endpoint := row.NetworkSettings.Networks[bridge.name]
			if endpoint == nil || endpoint.NetworkID != bridge.id {
				continue
			}
			source, _ := netip.ParseAddr(endpoint.IPAddress)
			if !bridge.subnet.Contains(source) {
				continue
			}
			slots <- struct{}{}
			probes.Go(func() {
				defer func() { <-slots }()
				c, err := m.Docker.InspectContainer(ctx, row.ID)
				if err != nil || c.State.Pid <= 0 || len(c.HostConfig.DNS) == 0 || c.HostConfig.DNS[0] != alias.String() {
					return
				}
				ok, err := probeDNSPath(ctx, c.State.Pid, source, alias)
				if err == nil && !ok {
					blocked.Store(true)
				}
			})
			break
		}
	}
	probes.Wait()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.dnsRules == rules && m.dnsBlocked != blocked.Load() {
		m.dnsBlocked = blocked.Load()
		m.signalChange()
	}
}

func probeDNSPath(ctx context.Context, pid int, source, destination netip.Addr) (bool, error) {
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/net", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	defer unix.Close(fd)
	return netif.InNetwork(fd, func() (bool, error) {
		address := netip.AddrPortFrom(destination, dnsPort).String()
		question := dnsmessage.Question{Name: dnsmessage.MustNewName(fleet.DNSZone + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
		request := dnsmessage.Message{Header: dnsmessage.Header{ID: 1}, Questions: []dnsmessage.Question{question}}
		wire, err := request.Pack()
		if err != nil {
			return false, err
		}
		check, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		return probeDNSTransport(check, "udp4", net.UDPAddrFromAddrPort(netip.AddrPortFrom(source, 0)), address, wire, question) &&
			probeDNSTransport(check, "tcp4", net.TCPAddrFromAddrPort(netip.AddrPortFrom(source, 0)), address, wire, question), nil
	})
}

func probeDNSTransport(ctx context.Context, transport string, source net.Addr, destination string, wire []byte, question dnsmessage.Question) bool {
	dial := net.Dialer{LocalAddr: source}
	conn, err := dial.DialContext(ctx, transport, destination)
	if err != nil {
		return false
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if transport == "tcp4" {
		if writeDNSFrame(conn, wire) != nil {
			return false
		}
		reply, err := readDNSFrame(conn, dnsMessageLimit)
		return err == nil && dnsReplyMatches(reply, 1, question)
	}
	if _, err := conn.Write(wire); err != nil {
		return false
	}
	var buf [512]byte
	n, err := conn.Read(buf[:])
	return err == nil && dnsReplyMatches(buf[:n], 1, question)
}
