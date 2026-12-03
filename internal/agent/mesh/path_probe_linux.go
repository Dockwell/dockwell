// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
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
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	pathMagic          = "DWP2"
	pathReplyMagic     = "DWR2"
	pathSourceOffset   = len(pathMagic) + 16 + 16
	pathTagOffset      = pathSourceOffset + 16
	pathPacketSize     = pathTagOffset + sha256.Size
	pathMaxPacket      = fleet.PathMTUIPv4 + 32
	pathRefresh        = 30 * time.Second
	pathLease          = 70 * time.Second
	pathConntrackZone  = 51825
	pathRate           = 40
	pathReplyRate      = 6
	pathNonceLimit     = 2 * 60 * pathReplyRate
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
	nonces  map[[16]byte]struct{}
}

type pathListener struct {
	mu      sync.Mutex
	keys    map[[16]byte]*pathAuth
	receipt func(*agentv1.MeshPathReceipt)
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
	_, _ = mac.Write(packet[pathPacketSize:])
	mac.Sum(packet[:pathTagOffset:pathPacketSize])
}

func pathWireSize(length int) bool {
	switch length {
	case pathPacketSize, pathMaxPacket, fleet.PathMTUIPv6 + 32, fleet.TailscaleMTU + 32, fleet.TransitMTU + 32:
		return true
	default:
		return false
	}
}

func pathRequest(key []byte, ports ...uint16) [pathPacketSize]byte {
	var packet [pathPacketSize]byte
	copy(packet[:], pathMagic)
	id := probeKeyID(key)
	copy(packet[len(pathMagic):], id[:])
	_, _ = rand.Read(packet[len(pathMagic)+len(id) : pathSourceOffset])
	if len(ports) > 0 {
		binary.BigEndian.PutUint16(packet[pathSourceOffset:], ports[0])
	}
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
func (l *pathListener) respond(packet []byte, source netip.Addr, now time.Time) bool {
	return l.respondOn(packet, source, netip.Addr{}, false, now)
}

func (l *pathListener) respondOn(packet []byte, source, destination netip.Addr, tailnet bool, now time.Time) bool {
	if !source.IsValid() || !pathWireSize(len(packet)) || !bytes.Equal(packet[:len(pathMagic)], []byte(pathMagic)) {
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
	if entry.count >= pathReplyRate || len(entry.nonces) >= pathNonceLimit {
		return false
	}
	nonce := [16]byte(packet[pathSourceOffset-16:])
	if _, replay := entry.nonces[nonce]; replay {
		return false
	}
	var signed [pathMaxPacket]byte
	copy(signed[:], packet)
	signPath(signed[:len(packet)], entry.key, false)
	if !hmac.Equal(packet[pathTagOffset:pathPacketSize], signed[pathTagOffset:pathPacketSize]) {
		return false
	}
	if entry.nonces == nil {
		entry.nonces = make(map[[16]byte]struct{})
	}
	entry.nonces[nonce] = struct{}{}
	entry.count++
	port := binary.BigEndian.Uint16(packet[pathSourceOffset:])
	if l.receipt != nil && destination.IsValid() && (port == fleet.Port || port == fleet.TransitPort) {
		receipt := &agentv1.MeshPathReceipt{
			ServerId: entry.server, KeyId: id[:], Nonce: nonce[:],
			Destination: netip.AddrPortFrom(destination, port).String(), Source: source.String(), Tailscale: tailnet,
		}
		if len(packet) != pathPacketSize {
			receipt.PayloadSize = uint32(len(packet)) //nolint:gosec // validated wire sizes
		}
		l.receipt(receipt)
	}
	observed := source.As16()
	copy(packet, pathReplyMagic)
	copy(packet[pathSourceOffset:pathTagOffset], observed[:])
	signPath(packet, entry.key, true)
	return true
}

// pathRules puts the signed probe flow in its own conntrack zone before
// prerouting can create or find a NAT binding. A WireGuard packet with exactly
// the same addresses and ports stays in the ordinary zone. The reply joins the
// probe zone before conntrack reverses the redirect.
func pathRules(families []string, lease time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %[1]s {}\ndelete table %[1]s\ntable %[1]s {\n", pathTable)
	fmt.Fprintf(&b, "set outer_ports { type inet_service; flags timeout; elements = { %d timeout %s, %d timeout %s } }\n",
		fleet.Port, lease, fleet.TransitPort, lease)
	fmt.Fprintf(&b, "set listener { type inet_service; flags timeout; elements = { %d timeout %s } }\n", fleet.ProbePort, lease)
	b.WriteString("set sources4 { type ipv4_addr; flags dynamic,timeout; timeout 10s; size 4096; }\n")
	b.WriteString("set sources6 { type ipv6_addr; flags dynamic,timeout; timeout 10s; size 4096; }\n")
	family := "meta nfproto { " + strings.Join(families, ", ") + " }"
	sizes := fmt.Sprintf("{ %d, %d, %d, %d, %d }", pathPacketSize+8, pathMaxPacket+8, fleet.PathMTUIPv6+40, fleet.TailscaleMTU+40, fleet.TransitMTU+40)
	header := fmt.Sprintf("udp length %s @th,64,32 0x%x", sizes, pathMagic)
	reply := fmt.Sprintf("udp length %s @th,64,32 0x%x", sizes, pathReplyMagic)
	fmt.Fprintf(&b, "chain zone_in { type filter hook prerouting priority -310; policy accept;\n%s fib daddr type local udp dport @outer_ports %s ct zone set %d\n}\n",
		family, header, pathConntrackZone)
	fmt.Fprintf(&b, "chain zone_out { type filter hook output priority -310; policy accept;\n%s udp sport @listener %s ct zone set %d\n}\n",
		family, reply, pathConntrackZone)
	fmt.Fprintln(&b, "chain redirect_in { type nat hook prerouting priority -105; policy accept;")
	// Port-only DNAT preserves the observed host destination in IP_PKTINFO.
	// Older senders leave the signed port field zero.
	for _, port := range []int{fleet.Port, fleet.TransitPort} {
		fmt.Fprintf(&b, "%s ct zone %d udp dport @outer_ports udp dport %d %s @th,%d,16 { 0, %d } dnat to :%d\n",
			family, pathConntrackZone, port, header, 64+8*pathSourceOffset, port, fleet.ProbePort)
	}
	fmt.Fprintln(&b, "}")
	fmt.Fprintf(&b, "chain input { type filter hook input priority -161; policy accept;\n%s udp dport @listener meta mark set meta mark & %#x\n",
		family, ^uint32(nftables.MeshIngressMark))
	eligibleFor := func(f string) string {
		return fmt.Sprintf("meta nfproto %s udp dport @listener ct zone %d ct status dnat ct original proto-dst @outer_ports %s",
			f, pathConntrackZone, header)
	}
	// Check the signed port against conntrack even when a reused UDP tuple
	// skips the NAT chain on subsequent datagrams.
	for _, port := range []int{fleet.Port, fleet.TransitPort} {
		fmt.Fprintf(&b, "%s ct original proto-dst %d @th,%d,16 != { 0, %d } drop\n",
			fmt.Sprintf("%s udp dport @listener ct zone %d ct status dnat %s", family, pathConntrackZone, header), port, 64+8*pathSourceOffset, port)
	}
	eligible := fmt.Sprintf("%s udp dport @listener ct zone %d ct status dnat ct original proto-dst @outer_ports %s",
		family, pathConntrackZone, header)
	// A source bucket names one address family, so each family gets its own
	// rules, and only for the families this host listens on: nft refuses an
	// ip6 match in a rule that is limited to IPv4, and the reverse.
	sources := map[string]string{"ipv4": "ip saddr", "ipv6": "ip6 saddr & ffff:ffff:ffff:ffff::"}
	sets := map[string]string{"ipv4": "@sources4", "ipv6": "@sources6"}
	for _, f := range families {
		fmt.Fprintf(&b, "%s update %s { %s limit rate over 24/second burst 24 packets } counter drop\n", eligibleFor(f), sets[f], sources[f])
	}
	// If a dynamic set is full, it can't create a bucket for a new source.
	// Refuse that source before it can take shared capacity.
	for _, f := range families {
		fmt.Fprintf(&b, "%s %s != %s drop\n", eligibleFor(f), sources[f], sets[f])
	}
	fmt.Fprintf(&b, "%s limit rate 256/second burst 128 packets meta mark set meta mark | %#x accept\n", eligible, nftables.MeshIngressMark)
	fmt.Fprintf(&b, "%s udp dport @listener drop\n}\n}\n", family)
	return b.String()
}

func (m *Manager) deletePathRules(ctx context.Context) error {
	m.shadowSteerable.Store(false)
	return m.runNft(ctx, "table "+pathTable+" {}\ndelete table "+pathTable+"\n", false)
}

func readPathReply(req, reply, key []byte) netip.Addr {
	if !pathWireSize(len(req)) || len(reply) != len(req) || !bytes.Equal(reply[:len(pathReplyMagic)], []byte(pathReplyMagic)) ||
		!bytes.Equal(req[len(pathMagic):pathSourceOffset], reply[len(pathReplyMagic):pathSourceOffset]) {
		return netip.Addr{}
	}
	var signed [pathMaxPacket]byte
	copy(signed[:], reply)
	signPath(signed[:len(reply)], key, true)
	if !hmac.Equal(signed[pathTagOffset:pathPacketSize], reply[pathTagOffset:pathPacketSize]) {
		return netip.Addr{}
	}
	source := netip.AddrFrom16([16]byte(reply[pathSourceOffset:])).Unmap()
	if source.IsUnspecified() || source.IsMulticast() {
		return netip.Addr{}
	}
	return source
}

func listenPath(ctx context.Context, network string, port int, l *pathListener) (*net.UDPConn, error) {
	listen := net.ListenConfig{Control: pathSocketDF}
	pc, err := listen.ListenPacket(ctx, network, fmt.Sprintf(":%d", port))
	if err != nil {
		return nil, err
	}
	socket := pc.(*net.UDPConn)
	// Use the translated destination as the reply source so conntrack restores
	// the original endpoint, even on a host with more than one address.
	if network == "udp4" {
		p := ipv4.NewPacketConn(socket)
		if err = p.SetControlMessage(ipv4.FlagDst|ipv4.FlagInterface, true); err == nil {
			go func() {
				var packet [pathMaxPacket + 1]byte
				for ctx.Err() == nil {
					n, meta, src, err := p.ReadFrom(packet[:])
					if err != nil {
						return
					}
					if meta == nil {
						continue
					}
					dst, _ := netip.AddrFromSlice(meta.Dst)
					if l.respondOn(packet[:n], src.(*net.UDPAddr).AddrPort().Addr().Unmap(), dst.Unmap(), isTailnetIngress(meta.IfIndex, dst.Unmap()), time.Now()) {
						_, _ = p.WriteTo(packet[:n], &ipv4.ControlMessage{Src: meta.Dst, IfIndex: meta.IfIndex}, src)
					}
				}
			}()
		}
	} else {
		p := ipv6.NewPacketConn(socket)
		if err = p.SetControlMessage(ipv6.FlagDst|ipv6.FlagInterface, true); err == nil {
			go func() {
				var packet [pathMaxPacket + 1]byte
				for ctx.Err() == nil {
					n, meta, src, err := p.ReadFrom(packet[:])
					if err != nil {
						return
					}
					if meta == nil {
						continue
					}
					dst, _ := netip.AddrFromSlice(meta.Dst)
					if l.respondOn(packet[:n], src.(*net.UDPAddr).AddrPort().Addr().Unmap(), dst.Unmap(), isTailnetIngress(meta.IfIndex, dst.Unmap()), time.Now()) {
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

func pathSocketDF(network, _ string, c syscall.RawConn) error {
	var setErr error
	if err := c.Control(func(fd uintptr) {
		if network == "udp6" {
			setErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IPV6, unix.IPV6_DONTFRAG, 1)
		} else {
			setErr = unix.SetsockoptInt(int(fd), unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_DO)
		}
	}); err != nil {
		return err
	}
	return setErr
}

func isTailnetIngress(index int, addr netip.Addr) bool {
	if !fleet.IsTailscaleAddress(addr) {
		return false
	}
	link, err := net.InterfaceByIndex(index)
	return err == nil && link.Name == tailscaleInterface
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
	return testPathSize(ctx, grant, candidate, tailscale, fake, 0)
}

func testPathSize(ctx context.Context, grant *agentv1.MeshPathProbePeer, candidate *agentv1.MeshPathProbeEndpoint, tailscale []string, fake bool, size uint32) *agentv1.MeshPathProbeResult {
	addr, ok := probeEndpoint(candidate)
	if !ok || grant.GetServerId() == "" || len(grant.GetSendKey()) != sha256.Size ||
		!slices.ContainsFunc(grant.GetEndpoints(), func(ep *agentv1.MeshPathProbeEndpoint) bool {
			return ep.GetAddress() == candidate.GetAddress() && ep.GetKind() == candidate.GetKind() &&
				(size == 0 || ep.GetPadded() && size == fleet.PathProbePayload(candidate.GetKind()))
		}) {
		return nil
	}
	if candidate.InstalledRetryUntilUnix != nil {
		candidate = proto.CloneOf(candidate)
		candidate.InstalledRetryUntilUnix = nil
	}
	out := &agentv1.MeshPathProbeResult{ServerId: grant.GetServerId(), Endpoint: candidate, CheckedUnix: time.Now().Unix(), GrantId: grant.GetGrantId(), PayloadSize: size}
	ingressPort := uint16(fleet.Port)
	if candidate.GetKind() == fleet.PathRelay {
		ingressPort = fleet.TransitPort
	}
	small := pathRequest(grant.GetSendKey(), ingressPort)
	var packet [pathMaxPacket]byte
	req := packet[:max(pathPacketSize, int(size))]
	copy(req, small[:])
	if size != 0 {
		signPath(req, grant.GetSendKey(), false)
	}
	out.KeyId = slices.Clone(req[len(pathMagic) : len(pathMagic)+16])
	out.Nonce = slices.Clone(req[pathSourceOffset-16 : pathSourceOffset])
	if fake {
		out.Outcome, out.RttMicros = fleet.ProbePassed, 1000
		return out
	}
	dial := net.Dialer{Control: pathSocketDF}
	if candidate.GetKind() == fleet.PathTailscale {
		if len(tailscale) == 0 {
			out.Outcome = fleet.ProbeNoAddress
			return out
		}
		ip, _ := netip.ParseAddr(tailscale[0])
		dial.LocalAddr = net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0))
		dial.Control = func(network, addr string, c syscall.RawConn) error {
			if err := pathSocketDF(network, addr, c); err != nil {
				return err
			}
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
	start := time.Now()
	if _, err := conn.Write(req); err != nil {
		out.Outcome = probeFailure(err)
		return out
	}
	var reply [pathMaxPacket + 1]byte
	for {
		n, err := conn.Read(reply[:])
		if err != nil {
			out.Outcome = probeFailure(err)
			return out
		}
		if source := readPathReply(req, reply[:n], grant.GetSendKey()); source.IsValid() {
			out.Outcome, out.ObservedSource = fleet.ProbePassed, source.String()
			micros := max(1, min(time.Since(start).Microseconds(), int64(pathTimeout/time.Microsecond)))
			out.RttMicros = uint32(micros)
			return out
		}
	}
}

func testPathPair(ctx context.Context, peer *agentv1.MeshPathProbePeer, endpoint *agentv1.MeshPathProbeEndpoint, tail []string, fake bool) [2]*agentv1.MeshPathProbeResult {
	small := testPath(ctx, peer, endpoint, tail, fake)
	rows := [2]*agentv1.MeshPathProbeResult{small}
	if !endpoint.GetPadded() || small == nil {
		return rows
	}
	size := fleet.PathProbePayload(endpoint.GetKind())
	if small.GetOutcome() == fleet.ProbePassed {
		rows[1] = testPathSize(ctx, peer, endpoint, tail, fake, size)
	} else {
		// A small-probe failure also breaks the consecutive size proof.
		rows[1] = proto.CloneOf(small)
		rows[1].PayloadSize = size
	}
	return rows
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
	rows := make([]*agentv1.MeshPathProbeResult, len(jobs)*2)
	tail := tailscaleAddresses()
	work := make(chan int)
	var workers sync.WaitGroup
	for range min(40, len(jobs)) {
		workers.Go(func() {
			for i := range work {
				if ctx.Err() == nil && time.Now().Unix() < config.GetExpiresUnix() {
					job := jobs[i]
					result := testPathPair(ctx, job.peer, job.ep, tail, fake)
					copy(rows[2*i:], result[:])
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
