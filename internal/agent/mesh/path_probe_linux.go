// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
	"golang.org/x/sys/unix"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	pathMagic          = "DWP1"
	pathTagOffset      = len(pathMagic) + 16 + 16
	pathPacketSize     = pathTagOffset + sha256.Size
	pathInterval       = 25 * time.Second
	pathTimeout        = time.Second
	pathTable          = "inet dockwell_mesh_probe"
	tailscaleInterface = "tailscale0"
)

type pathAuth struct {
	key     []byte
	server  string
	expires time.Time
	window  time.Time
	count   int
}

type pathListener struct {
	mu   sync.Mutex
	keys map[[16]byte]*pathAuth
}

// probeKeyID lets the receiver look up the single HMAC key to check.
func probeKeyID(key []byte) [16]byte {
	sum := sha256.Sum256(key)
	return [16]byte(sum[:16])
}

func signPath(packet, key []byte, response bool) {
	mac := hmac.New(sha256.New, key)
	direction := byte(0)
	if response {
		direction = 1
	}
	_, _ = mac.Write([]byte{direction})
	_, _ = mac.Write(packet[:pathTagOffset])
	mac.Sum(packet[:pathTagOffset])
}

func pathRequest(key []byte) [pathPacketSize]byte {
	var packet [pathPacketSize]byte
	copy(packet[:], pathMagic)
	id := probeKeyID(key)
	copy(packet[len(pathMagic):], id[:])
	_, _ = rand.Read(packet[len(pathMagic)+len(id) : pathTagOffset])
	signPath(packet[:], key, false)
	return packet
}

func (l *pathListener) install(config *agentv1.MeshPathProbeConfig) {
	l.mu.Lock()
	defer l.mu.Unlock()
	keys := make(map[[16]byte]*pathAuth, len(config.GetPeers()))
	servers := make(map[string]bool, len(config.GetPeers()))
	expires := time.Unix(config.GetExpiresUnix(), 0)
	for _, peer := range config.GetPeers() {
		if len(peer.GetReceiveKey()) != sha256.Size || peer.GetServerId() == "" {
			continue
		}
		key := peer.GetReceiveKey()
		id := probeKeyID(key)
		entry := l.keys[id]
		if entry == nil {
			entry = &pathAuth{key: key, server: peer.GetServerId(), expires: expires}
		}
		keys[id] = entry
		servers[entry.server] = true
	}
	// The two streams can receive a renewal at different times. Keep the
	// preceding grant to its own deadline only for peers still authorized.
	now := time.Now()
	for id, entry := range l.keys {
		if keys[id] == nil && servers[entry.server] && now.Before(entry.expires) {
			keys[id] = entry
		}
	}
	l.keys = keys
}

// A response has the same length as the request. Bad packets and excess packets
// from an authorized peer are silently discarded.
func (l *pathListener) respond(packet []byte, now time.Time) bool {
	if len(packet) != pathPacketSize || !bytes.Equal(packet[:len(pathMagic)], []byte(pathMagic)) {
		return false
	}
	id := [16]byte(packet[len(pathMagic):])
	l.mu.Lock()
	defer l.mu.Unlock()
	entry := l.keys[id]
	if entry == nil || !now.Before(entry.expires) {
		return false
	}
	if now.Sub(entry.window) >= time.Second {
		entry.window, entry.count = now, 0
	}
	if entry.count >= 6 {
		return false
	}
	signed := [pathPacketSize]byte(packet)
	signPath(signed[:], entry.key, false)
	if !hmac.Equal(packet[pathTagOffset:], signed[pathTagOffset:]) {
		return false
	}
	entry.count++
	signPath(packet, entry.key, true)
	return true
}

func pathRules(families []string) string {
	return fmt.Sprintf(`table %[1]s {}
delete table %[1]s
table %[1]s {
	set outer_ports {
		type inet_service
		flags timeout
		elements = { %[2]d timeout 70s, %[3]d timeout 70s }
	}
	chain redirect_in {
		type nat hook prerouting priority -105; policy accept;
		meta nfproto { %[9]s } fib daddr type local udp dport @outer_ports udp length %[4]d @th,64,32 0x%[5]x redirect to :%[6]d
	}
	chain input {
		type filter hook input priority -161; policy accept;
		meta nfproto { %[9]s } udp dport %[6]d meta mark set meta mark & %#[7]x
		meta nfproto { %[9]s } udp dport %[6]d ct status dnat ct original proto-dst @outer_ports udp length %[4]d @th,64,32 0x%[5]x limit rate 256/second burst 128 packets meta mark set meta mark | %#[8]x accept
		meta nfproto { %[9]s } udp dport %[6]d drop
	}
}
`, pathTable, fleet.Port, fleet.TransitPort, pathPacketSize+8, pathMagic, fleet.ProbePort, ^uint32(nftables.MeshIngressMark), nftables.MeshIngressMark, strings.Join(families, ", "))
}

func listenPath(ctx context.Context, network string, port int, l *pathListener) (*net.UDPConn, error) {
	socket, err := net.ListenUDP(network, &net.UDPAddr{Port: port})
	if err != nil {
		return nil, err
	}
	// Use the translated destination as the reply source so conntrack restores
	// the original endpoint, even on a host with more than one address.
	if network == "udp4" {
		p := ipv4.NewPacketConn(socket)
		if err = p.SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true); err == nil {
			go func() {
				var packet [pathPacketSize + 1]byte
				for ctx.Err() == nil {
					n, meta, src, err := p.ReadFrom(packet[:])
					if err != nil {
						return
					}
					if meta != nil && l.respond(packet[:n], time.Now()) {
						_, _ = p.WriteTo(packet[:n], &ipv4.ControlMessage{Src: meta.Dst, IfIndex: meta.IfIndex}, src)
					}
				}
			}()
		}
	} else {
		p := ipv6.NewPacketConn(socket)
		if err = p.SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface, true); err == nil {
			go func() {
				var packet [pathPacketSize + 1]byte
				for ctx.Err() == nil {
					n, meta, src, err := p.ReadFrom(packet[:])
					if err != nil {
						return
					}
					if meta != nil && l.respond(packet[:n], time.Now()) {
						_, _ = p.WriteTo(packet[:n], &ipv6.ControlMessage{Src: meta.Dst, IfIndex: meta.IfIndex}, src)
					}
				}
			}()
		}
	}
	if err != nil {
		_ = socket.Close()
		return nil, err
	}
	return socket, nil
}

func tailscaleAddresses() []string {
	link, err := net.InterfaceByName(tailscaleInterface)
	if err != nil || link.Flags&net.FlagUp == 0 {
		return nil
	}
	addrs, err := link.Addrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, addr := range addrs {
		if p, err := netip.ParsePrefix(addr.String()); err == nil && fleet.IsTailscaleAddress(p.Addr()) {
			out = append(out, p.Addr().String())
		}
	}
	slices.Sort(out)
	return out[:min(len(out), fleet.MaxTailscaleIPs)]
}

func probeEndpoint(ep *agentv1.MeshPathProbeEndpoint) (netip.AddrPort, bool) {
	p, err := fleet.Endpoint(ep.GetAddress())
	if err != nil {
		return p, false
	}
	switch ep.GetKind() {
	case fleet.PathTailscale:
		return p, p.Port() == fleet.Port && fleet.IsTailscaleAddress(p.Addr())
	case fleet.PathIPv4:
		return p, p.Addr().Is4()
	case fleet.PathIPv6:
		return p, p.Addr().Is6()
	case fleet.PathRelay:
		return p, p.Port() == fleet.TransitPort
	default:
		return p, false
	}
}

func probeFailure(err error) string {
	switch {
	case errors.Is(err, unix.ECONNREFUSED):
		return fleet.ProbeRefused
	case errors.Is(err, unix.EAFNOSUPPORT), errors.Is(err, unix.EADDRNOTAVAIL):
		return fleet.ProbeNoAddress
	case errors.Is(err, unix.ENETUNREACH), errors.Is(err, unix.EHOSTUNREACH),
		errors.Is(err, unix.ENODEV), errors.Is(err, unix.EACCES), errors.Is(err, unix.EPERM):
		return fleet.ProbeNoRoute
	default:
		return fleet.ProbeNoAnswer
	}
}

// testPath selects only a validated candidate from an unexpired control-plane
// grant. Connected UDP bounds the reply to the exact tested endpoint.
func testPath(ctx context.Context, grant *agentv1.MeshPathProbePeer, candidate *agentv1.MeshPathProbeEndpoint, tailscale []string, fake bool) *agentv1.MeshPathProbeResult {
	addr, ok := probeEndpoint(candidate)
	if !ok || grant.GetServerId() == "" || len(grant.GetSendKey()) != sha256.Size ||
		!slices.ContainsFunc(grant.GetEndpoints(), func(ep *agentv1.MeshPathProbeEndpoint) bool {
			return ep.GetAddress() == candidate.GetAddress() && ep.GetKind() == candidate.GetKind()
		}) {
		return nil
	}
	out := &agentv1.MeshPathProbeResult{ServerId: grant.GetServerId(), Endpoint: candidate, CheckedUnix: time.Now().Unix()}
	if fake {
		out.Outcome, out.RttMicros = fleet.ProbePassed, 1000
		return out
	}
	dial := net.Dialer{}
	if candidate.GetKind() == fleet.PathTailscale {
		if len(tailscale) == 0 {
			out.Outcome = fleet.ProbeNoAddress
			return out
		}
		ip, _ := netip.ParseAddr(tailscale[0])
		dial.LocalAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0))
		dial.Control = func(_, _ string, c syscall.RawConn) error {
			var bind error
			if err := c.Control(func(fd uintptr) {
				bind = unix.SetsockoptString(int(fd), unix.SOL_SOCKET, unix.SO_BINDTODEVICE, tailscaleInterface)
			}); err != nil {
				return err
			}
			return bind
		}
	}
	ctx, cancel := context.WithTimeout(ctx, pathTimeout)
	defer cancel()
	network := "udp4"
	if addr.Addr().Is6() {
		network = "udp6"
	}
	conn, err := dial.DialContext(ctx, network, addr.String())
	if err != nil {
		out.Outcome = probeFailure(err)
		return out
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	req := pathRequest(grant.GetSendKey())
	start := time.Now()
	if _, err := conn.Write(req[:]); err != nil {
		out.Outcome = probeFailure(err)
		return out
	}
	signPath(req[:], grant.GetSendKey(), true)
	var reply [pathPacketSize + 1]byte
	for {
		n, err := conn.Read(reply[:])
		if err != nil {
			out.Outcome = probeFailure(err)
			return out
		}
		if hmac.Equal(req[:], reply[:n]) {
			out.Outcome = fleet.ProbePassed
			micros := max(1, min(time.Since(start).Microseconds(), int64(pathTimeout/time.Microsecond)))
			out.RttMicros = uint32(micros)
			return out
		}
	}
}

type pathResults struct {
	rows []*agentv1.MeshPathProbeResult
}

func probeRound(ctx context.Context, config *agentv1.MeshPathProbeConfig, fake bool) []*agentv1.MeshPathProbeResult {
	type job struct {
		peer *agentv1.MeshPathProbePeer
		ep   *agentv1.MeshPathProbeEndpoint
	}
	var jobs []job
	for _, peer := range config.GetPeers()[:min(len(config.GetPeers()), fleet.MaxServers-1)] {
		eps := peer.GetEndpoints()
		for _, ep := range eps[:min(len(eps), 6)] {
			jobs = append(jobs, job{peer, ep})
		}
	}
	rows := make([]*agentv1.MeshPathProbeResult, len(jobs))
	tail := tailscaleAddresses()
	work := make(chan int)
	var workers sync.WaitGroup
	for range min(40, len(jobs)) {
		workers.Go(func() {
			for i := range work {
				if ctx.Err() == nil && time.Now().Unix() < config.GetExpiresUnix() {
					rows[i] = testPath(ctx, jobs[i].peer, jobs[i].ep, tail, fake)
				}
			}
		})
	}
	pacing := time.NewTicker(25 * time.Millisecond)
	defer pacing.Stop()
schedule:
	for i := range jobs {
		if !fake {
			select {
			case <-ctx.Done():
				break schedule
			case <-pacing.C:
			}
		}
		select {
		case <-ctx.Done():
			break schedule
		case work <- i:
		}
	}
	close(work)
	workers.Wait()
	return slices.DeleteFunc(rows, func(r *agentv1.MeshPathProbeResult) bool { return r == nil })
}

// RunPathProbes owns the short-lived listener and outgoing tests for one
// authenticated stream. Its configuration never reaches the mesh checkpoint.
func (m *Manager) RunPathProbes(ctx context.Context, configs <-chan *agentv1.MeshPathProbeConfig) {
	var config *agentv1.MeshPathProbeConfig
	var sockets []*net.UDPConn
	var families []string
	listener := new(pathListener)
	start := time.NewTimer(pathInterval)
	defer start.Stop()
	var active context.CancelFunc
	var finished <-chan pathResults
	closeListener := func() {
		listener.install(nil)
		if active != nil {
			active()
			active, finished = nil, nil
		}
		if len(sockets) != 0 {
			for _, socket := range sockets {
				_ = socket.Close()
			}
			sockets, families = nil, nil
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			_ = m.runNft(cleanup, "table "+pathTable+" {}\ndelete table "+pathTable+"\n", false)
		}
	}
	defer closeListener()
	defer m.pathResults.Store(nil)
	serve := func() {
		if m.Fake {
			return
		}
		if len(sockets) == 0 {
			for _, family := range [][2]string{{"udp4", "ipv4"}, {"udp6", "ipv6"}} {
				if socket, err := listenPath(ctx, family[0], fleet.ProbePort, listener); err == nil {
					sockets = append(sockets, socket)
					families = append(families, family[1])
				}
			}
		}
		if len(sockets) != 0 {
			if m.runNft(ctx, pathRules(families), false) == nil {
				listener.install(config)
			} else {
				listener.install(nil)
			}
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case next := <-configs:
			config = next
			if len(config.GetPeers()) == 0 || time.Now().Unix() >= config.GetExpiresUnix() ||
				time.Until(time.Unix(config.GetExpiresUnix(), 0)) > fleet.ProbeLifetime {
				closeListener()
				m.pathResults.Store(nil)
				continue
			}
			if active != nil {
				active()
				active, finished = nil, nil
			}
			serve()
			start.Reset(time.Second) // let the other agents install their listeners
		case <-start.C:
			if len(config.GetPeers()) == 0 || time.Now().Unix() >= config.GetExpiresUnix() {
				closeListener()
				continue
			}
			serve()
			round, cancel := context.WithCancel(ctx)
			active = cancel
			done := make(chan pathResults, 1)
			finished = done
			selected := config
			go func() { done <- pathResults{rows: probeRound(round, selected, m.Fake)} }()
		case results := <-finished:
			active()
			active, finished = nil, nil
			m.pathResults.Store(&results)
			m.mu.Lock()
			m.signalChange()
			m.mu.Unlock()
			start.Reset(pathInterval)
		}
	}
}
