// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netguard"
)

const (
	dnsPort         = 53
	dnsWorkers      = 8
	dnsMessageLimit = 4096
)

type dnsSockets struct {
	udp    net.PacketConn
	tcp    net.Listener
	cancel context.CancelFunc
}

type meshDNS struct {
	records atomic.Pointer[map[string][]*agentv1.MeshDNSRecord]
	// The manager serializes changes to listeners. Queries only read records.
	sockets   map[network]dnsSockets
	upstreams atomic.Pointer[[]netip.AddrPort]
	reach     atomic.Pointer[map[string]bool]
	reverse   atomic.Pointer[[]netip.Prefix]
	// ports are the names of links across servers, answered to their readers
	// alone, and portRead reads a path's bridge again for an address not seen
	// yet, at most once a second, saying whether it did (ADR 0134).
	ports    atomic.Pointer[map[string][]portName]
	portRead atomic.Pointer[func(bridge string) bool]
}

func (d *meshDNS) install(records []*agentv1.MeshDNSRecord) {
	if len(records) == 0 {
		d.records.Store(nil)
		return
	}
	book := make(map[string][]*agentv1.MeshDNSRecord)
	for _, record := range records {
		name := strings.ToLower(record.GetName()) + "."
		book[name] = append(book[name], record)
	}
	d.records.Store(&book)
}

func (d *meshDNS) listeners(ctx context.Context, networks []network) error {
	if d.sockets == nil {
		if len(networks) == 0 {
			return nil
		}
		d.sockets = make(map[network]dnsSockets)
	}
	for n, sockets := range d.sockets {
		if !slices.Contains(networks, n) {
			sockets.cancel()
			_ = sockets.udp.Close()
			_ = sockets.tcp.Close()
			delete(d.sockets, n)
		}
	}
	var failures []error
	for _, n := range networks {
		if _, exists := d.sockets[n]; exists {
			continue
		}
		addr := netip.AddrPortFrom(n.subnet.Addr().Next(), fleet.DNSPort).String()
		lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
			var bindErr error
			err := c.Control(func(fd uintptr) { bindErr = unix.BindToDevice(int(fd), n.bridge) })
			return errors.Join(err, bindErr)
		}}
		udp, err := lc.ListenPacket(ctx, "udp4", addr)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		tcp, err := lc.Listen(ctx, "tcp4", addr)
		if err != nil {
			_ = udp.Close()
			failures = append(failures, err)
			continue
		}
		lifetime, cancel := context.WithCancel(context.Background())
		d.sockets[n] = dnsSockets{udp: udp, tcp: tcp, cancel: cancel}
		go d.serveUDP(lifetime, udp, n.subnet)
		go d.serveTCP(lifetime, tcp, n.subnet)
	}
	return errors.Join(failures...)
}

func (d *meshDNS) serveUDP(ctx context.Context, conn net.PacketConn, subnet netip.Prefix) {
	workers := make(chan *dnsUDP, dnsWorkers)
	for range dnsWorkers {
		workers <- &dnsUDP{}
	}
	defer func() {
		for range dnsWorkers {
			(<-workers).close()
		}
	}()
	var buf [dnsMessageLimit]byte
	for {
		n, from, err := conn.ReadFrom(buf[:])
		if err != nil {
			return
		}
		src, ok := from.(*net.UDPAddr)
		if !ok || !subnet.Contains(src.AddrPort().Addr().Unmap()) {
			continue
		}
		source := src.AddrPort().Addr().Unmap()
		select {
		case worker := <-workers:
			packet := slices.Clone(buf[:n])
			go func() {
				defer func() { workers <- worker }()
				reply := d.answer(packet, subnet, source, false, func(query dnsmessage.Message) []byte {
					return d.forward(ctx, packet, query, worker)
				})
				if reply != nil {
					_, _ = conn.WriteTo(reply, from)
				}
			}()
		default:
			if reply := dnsError(buf[:n], dnsmessage.RCodeServerFailure); reply != nil {
				_, _ = conn.WriteTo(reply, from)
			}
		}
	}
}

func (d *meshDNS) serveTCP(ctx context.Context, l net.Listener, subnet netip.Prefix) {
	workers := make(chan struct{}, dnsWorkers)
	// Excess clients can still present a query and receive SERVFAIL. Its own
	// bounded queue prevents idle TCP clients from holding unlimited sockets.
	refusals := make(chan struct{}, dnsWorkers)
	for {
		conn, err := l.Accept()
		if err != nil {
			return
		}
		src, ok := conn.RemoteAddr().(*net.TCPAddr)
		if !ok || !subnet.Contains(src.AddrPort().Addr().Unmap()) {
			_ = conn.Close()
			continue
		}
		source := src.AddrPort().Addr().Unmap()
		select {
		case workers <- struct{}{}:
			go func() {
				defer func() { <-workers }()
				d.tcpQuery(conn, func(raw []byte) []byte {
					return d.answer(raw, subnet, source, true, func(query dnsmessage.Message) []byte {
						return d.forward(ctx, raw, query, nil)
					})
				})
			}()
		default:
			select {
			case refusals <- struct{}{}:
				go func() {
					defer func() { <-refusals }()
					d.tcpQuery(conn, func(raw []byte) []byte { return dnsError(raw, dnsmessage.RCodeServerFailure) })
				}()
			default:
				_ = conn.Close()
			}
		}
	}
}

func (*meshDNS) tcpQuery(conn net.Conn, answer func([]byte) []byte) {
	defer conn.Close()
	_ = conn.SetReadDeadline(time.Now().Add(time.Second))
	query, err := readDNSFrame(conn, dnsMessageLimit)
	if err == nil {
		if reply := answer(query); reply != nil {
			_ = conn.SetWriteDeadline(time.Now().Add(time.Second))
			_ = writeDNSFrame(conn, reply)
		}
	}
}

func dnsError(raw []byte, code dnsmessage.RCode) []byte {
	var parser dnsmessage.Parser
	header, err := parser.Start(raw)
	if err != nil || header.Response {
		return nil
	}
	p := dnsmessage.Message{Header: dnsmessage.Header{
		ID: header.ID, Response: true, OpCode: header.OpCode,
		RecursionDesired: header.RecursionDesired, RecursionAvailable: true, RCode: code,
	}}
	if q, err := parser.Question(); err == nil {
		p.Questions = []dnsmessage.Question{q}
	}
	reply, _ := p.Pack()
	return reply
}

func (d *meshDNS) answer(raw []byte, subnet netip.Prefix, source netip.Addr, tcp bool, forward func(dnsmessage.Message) []byte) []byte {
	var query dnsmessage.Message
	if query.Unpack(raw) != nil || query.OpCode != 0 || len(query.Questions) != 1 {
		return dnsError(raw, dnsmessage.RCodeFormatError)
	}
	if query.Response {
		return nil
	}
	q := query.Questions[0]
	name := strings.ToLower(q.Name.String())
	p := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: query.ID, Response: true, RecursionDesired: query.RecursionDesired, RecursionAvailable: true},
		Questions: query.Questions,
	}
	if !fleet.OwnsDNSName(name) && !d.ownsReverse(name) {
		if forward != nil {
			if reply := forward(query); reply != nil {
				return reply
			}
		}
		p.RCode = dnsmessage.RCodeServerFailure
	} else {
		p.Authoritative = true
		p.RCode = dnsmessage.RCodeNameError
		if name == fleet.DNSZone+"." {
			p.RCode = dnsmessage.RCodeSuccess
		}
		if address, rcode, ok := d.answerPort(name, subnet, source); ok {
			p.RCode = rcode
			if address.IsValid() && q.Class == dnsmessage.ClassINET && (q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL) {
				p.Answers = append(p.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: uint32(fleet.DNSTTL / time.Second)},
					Body:   &dnsmessage.AResource{A: address.As4()},
				})
			}
			reply, _ := p.Pack()
			return reply
		}
		d.eachAddress(name, subnet, func(ip netip.Addr) bool {
			p.RCode = dnsmessage.RCodeSuccess
			if q.Class == dnsmessage.ClassINET && (q.Type == dnsmessage.TypeA || q.Type == dnsmessage.TypeALL) {
				p.Answers = append(p.Answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: q.Name, Class: dnsmessage.ClassINET, TTL: uint32(fleet.DNSTTL / time.Second)},
					Body:   &dnsmessage.AResource{A: ip.As4()},
				})
			}
			return true
		})
	}
	reply, _ := p.Pack()
	if !tcp && len(reply) > 512 {
		p.Truncated, p.Answers = true, nil
		reply, _ = p.Pack()
	}
	return reply
}

// eachAddress visits the ordinary mesh answers visible from a bridge.
func (d *meshDNS) eachAddress(name string, subnet netip.Prefix, visit func(netip.Addr) bool) {
	book := d.records.Load()
	if book == nil {
		return
	}
	down := d.reach.Load()
	for _, record := range (*book)[name] {
		if !slices.Contains(record.GetSources(), subnet.String()) || down != nil && (*down)[record.GetServerId()] {
			continue
		}
		if ip, err := netip.ParseAddr(record.GetAddress()); err == nil && ip.Is4() && !visit(ip) {
			return
		}
	}
}

func (d *meshDNS) ownsReverse(name string) bool {
	ranges := d.reverse.Load()
	if ranges == nil {
		return false
	}
	reversed, ok := strings.CutSuffix(name, ".in-addr.arpa.")
	if !ok {
		return false
	}
	labels := strings.Split(reversed, ".")
	if len(labels) != 4 {
		return false
	}
	slices.Reverse(labels)
	ip, err := netip.ParseAddr(strings.Join(labels, "."))
	return err == nil && slices.ContainsFunc(*ranges, func(r netip.Prefix) bool { return r.Contains(ip) })
}

func readDNSFrame(r io.Reader, limit uint16) ([]byte, error) {
	var size [2]byte
	if _, err := io.ReadFull(r, size[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint16(size[:])
	if n < 12 || n > limit {
		return nil, errors.New("invalid DNS message length")
	}
	raw := make([]byte, n)
	_, err := io.ReadFull(r, raw)
	return raw, err
}

func writeDNSFrame(w io.Writer, raw []byte) error {
	if len(raw) > 65535 {
		return errors.New("DNS response exceeds the frame size")
	}
	_, err := w.Write(binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(raw)), uint16(len(raw)))) //nolint:gosec // bounded above
	if err == nil {
		_, err = w.Write(raw)
	}
	return err
}

// reloadUpstreams follows Docker's daemon DNS configuration or the host's
// resolv.conf, including resolvers listening on the host's loopback.
func (d *meshDNS) reloadUpstreams() bool {
	data, _ := os.ReadFile("/etc/docker/daemon.json")
	resolv, _ := os.ReadFile("/etc/resolv.conf")
	ups := dnsUpstreams(data, resolv)
	if old := d.upstreams.Load(); old != nil && slices.Equal(*old, ups) {
		return false
	}
	d.upstreams.Store(&ups)
	return true
}

func dnsUpstreams(daemon, resolv []byte) []netip.AddrPort {
	var config struct {
		DNS []string `json:"dns"`
	}
	collect := func(names []string) []netip.AddrPort {
		var ups []netip.AddrPort
		for _, raw := range names {
			ip, err := netip.ParseAddr(raw)
			ip = ip.Unmap()
			addr := netip.AddrPortFrom(ip, dnsPort)
			if err == nil && !ip.IsUnspecified() && !ip.IsMulticast() && !slices.Contains(ups, addr) {
				ups = append(ups, addr)
			}
		}
		return ups
	}
	if json.Unmarshal(daemon, &config) == nil {
		if ups := collect(config.DNS); len(ups) > 0 {
			return ups
		}
	}
	return collect(nameservers(resolv))
}

func nameservers(data []byte) []string {
	var result []string
	for line := range strings.SplitSeq(string(data), "\n") {
		v := strings.Fields(line)
		if len(v) >= 2 && v[0] == "nameserver" {
			result = append(result, v[1])
		}
	}
	return result
}

func (d *meshDNS) forward(parent context.Context, raw []byte, query dnsmessage.Message, udp *dnsUDP) []byte {
	upstreams := d.upstreams.Load()
	if upstreams == nil || len(*upstreams) == 0 {
		return nil
	}
	var nonce [2]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	packet := slices.Clone(raw)
	copy(packet, nonce[:])
	matches := func(reply []byte) bool {
		return dnsReplyMatches(reply, binary.BigEndian.Uint16(nonce[:]), query.Questions[0])
	}
	for _, ip := range *upstreams {
		// The agent's cgroup can reach fleet ingress paths. Bridge DNS clients
		// may forward to host resolvers, but can't use that access.
		if netguard.RefusesMeshAtDial(ip.Addr()) {
			continue
		}
		probe, stop := context.WithTimeout(ctx, 800*time.Millisecond)
		var answer []byte
		if udp == nil {
			answer = exchangeTCP(probe, packet, ip)
			if !matches(answer) {
				answer = nil
			}
		} else {
			answer = udp.exchange(probe, packet, ip, matches)
		}
		stop()
		if answer != nil {
			binary.BigEndian.PutUint16(answer, query.ID)
			return answer
		}
	}
	return nil
}

func dnsReplyMatches(raw []byte, id uint16, want dnsmessage.Question) bool {
	if len(raw) < 12 || binary.BigEndian.Uint16(raw[4:6]) != 1 {
		return false
	}
	var parser dnsmessage.Parser
	header, err := parser.Start(raw)
	if err != nil || !header.Response || header.ID != id || header.OpCode != 0 {
		return false
	}
	q, err := parser.Question()
	return err == nil && q.Type == want.Type && q.Class == want.Class && strings.EqualFold(q.Name.String(), want.Name.String())
}

type dnsUDP struct {
	conn net.Conn
	addr netip.AddrPort
	buf  []byte
}

func (u *dnsUDP) close() {
	if u.conn != nil {
		_ = u.conn.Close()
		u.conn = nil
	}
}

func (u *dnsUDP) exchange(ctx context.Context, raw []byte, addr netip.AddrPort, matches func([]byte) bool) []byte {
	if u.addr != addr || u.conn == nil {
		u.close()
		dial := net.Dialer{}
		conn, err := dial.DialContext(ctx, "udp", addr.String())
		if err != nil {
			return nil
		}
		u.conn, u.addr = conn, addr
	}
	deadline, _ := ctx.Deadline()
	_ = u.conn.SetDeadline(deadline)
	if _, err := u.conn.Write(raw); err != nil {
		u.close()
		return nil
	}
	if u.buf == nil {
		u.buf = make([]byte, dnsMessageLimit)
	}
	for {
		n, err := u.conn.Read(u.buf)
		if err != nil {
			u.close()
			return nil
		}
		if matches(u.buf[:n]) {
			return u.buf[:n]
		}
	}
}

func exchangeTCP(ctx context.Context, raw []byte, upstream netip.AddrPort) []byte {
	dial := net.Dialer{}
	conn, err := dial.DialContext(ctx, "tcp", upstream.String())
	if err != nil {
		return nil
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	if writeDNSFrame(conn, raw) != nil {
		return nil
	}
	reply, _ := readDNSFrame(conn, 65535)
	return reply
}

// ConfigureDNS sets the mesh listener and host fallbacks on Docker's embedded
// resolver. An explicit per-container DNS choice continues to take priority.
func (m *Manager) ConfigureDNS(ctx context.Context, req *docker.CreateRequest) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running || m.Fake || len(req.HostConfig.DNS) != 0 {
		return nil
	}
	if err := m.refreshDNS(ctx); err != nil && m.dnsRules == "" {
		return nil
	}
	var chosen network
	for n := range m.dns.sockets {
		if n.name != req.HostConfig.NetworkMode && n.id != req.HostConfig.NetworkMode &&
			req.NetworkingConfig.EndpointsConfig[n.name] == nil && req.NetworkingConfig.EndpointsConfig[n.id] == nil {
			continue
		}
		if n.name == req.HostConfig.NetworkMode || n.id == req.HostConfig.NetworkMode {
			chosen = n
			break
		}
		if chosen.name == "" || n.subnet.Addr().Less(chosen.subnet.Addr()) {
			chosen = n
		}
	}
	if chosen.name != "" {
		var ups []netip.AddrPort
		if current := m.dns.upstreams.Load(); current != nil {
			ups = *current
		}
		if slices.Contains(ups, netip.MustParseAddrPort("127.0.0.53:53")) {
			// systemd-resolved binds its stub to the loopback device. During
			// an outage Docker uses the host's own upstreams from resolved.
			file, _ := os.ReadFile("/run/systemd/resolve/resolv.conf")
			ups = fallbackUpstreams(ups, file)
		}
		req.HostConfig.DNS = dnsContainerServers(chosen.subnet, ups, m.dnsLoopback[chosen])
		if req.Labels == nil {
			req.Labels = map[string]string{}
		}
		req.Labels[docker.LabelMeshDNS] = strings.Join(req.HostConfig.DNS, ",")
	}
	return nil
}

func fallbackUpstreams(ups []netip.AddrPort, resolved []byte) []netip.AddrPort {
	var out []netip.AddrPort
	stub := netip.MustParseAddrPort("127.0.0.53:53")
	for _, upstream := range dnsUpstreams(nil, resolved) {
		if !upstream.Addr().IsLoopback() {
			out = append(out, upstream)
		}
	}
	if len(out) == 0 {
		return ups
	}
	// Keep each IPv4 loopback alias tied to the same slot installed by nft.
	// Insert the direct fallbacks before the stub rather than deleting it.
	if i := slices.Index(ups, stub); i >= 0 {
		return slices.Insert(slices.Clone(ups), i, out...)
	}
	return ups
}

func dnsContainerServers(bridge netip.Prefix, ups []netip.AddrPort, loopback bool) []string {
	servers := []string{fleet.DNSAddress(bridge, 0).String()}
	var slot uint32
	for _, upstream := range ups {
		ip := upstream.Addr()
		if ip.IsLoopback() {
			if !loopback || !ip.Is4() {
				continue
			}
			slot++
			ip = fleet.DNSAddress(bridge, slot)
		}
		if !slices.Contains(servers, ip.String()) {
			servers = append(servers, ip.String())
		}
		if len(servers) == 3 { // Docker's embedded resolver uses at most three upstreams.
			break
		}
	}
	return servers
}

func (m *Manager) maintainDNS(ctx context.Context) {
	if len(m.dns.sockets) > 0 {
		m.dnsRetry = m.dns.reloadUpstreams() || m.dnsRetry
		res, err := m.Tools.Run(ctx, nftables.Tool, 5*time.Second, nil, "list", "table", "ip", "dockwell_mesh_dns")
		if err != nil || res.Code != 0 {
			m.dnsRules, m.dnsRetry = "", true
		}
	}
	if m.dnsRetry {
		_ = m.refreshDNS(ctx)
	}
}

func (m *Manager) refreshDNS(ctx context.Context) (err error) {
	defer func() {
		m.dnsRetry = err != nil
		if err != nil {
			m.dnsProblem = "Private DNS couldn't prepare every bridge. Check Docker, nftables and the host firewall."
		} else {
			m.dnsProblem = ""
		}
	}()
	// Keep serving ordinary DNS on previously configured bridges if the
	// mesh is removed. Containers keep their DNS settings until replaced.
	local, err := m.localNetworks(ctx)
	if err != nil {
		return err
	}
	if m.dns.upstreams.Load() == nil {
		m.dns.reloadUpstreams()
	}
	listenErr := m.dns.listeners(ctx, local)
	for n := range m.dnsLoopback {
		if slices.Contains(local, n) {
			continue
		}
		var cleanup error
		for _, rule := range dnsLoopbackGuard(n) {
			cleanup = errors.Join(cleanup, m.setRule(ctx, iptablesLegacy, rule, false))
		}
		if cleanup == nil {
			delete(m.dnsLoopback, n)
		}
		listenErr = errors.Join(listenErr, cleanup)
	}
	var active []network
	for n := range m.dns.sockets {
		active = append(active, n)
	}
	slices.SortFunc(active, func(a, b network) int { return a.subnet.Addr().Compare(b.subnet.Addr()) })
	var loopbacks []netip.Addr
	if ups := m.dns.upstreams.Load(); ups != nil {
		for _, upstream := range *ups {
			ip := upstream.Addr()
			if ip.Is4() && ip.IsLoopback() {
				loopbacks = append(loopbacks, ip)
				if len(loopbacks) == 2 {
					break
				}
			}
		}
	}
	if len(loopbacks) != 0 && m.guard != guardBPF {
		if m.dnsLoopback == nil {
			m.dnsLoopback = map[network]bool{}
		}
		for _, n := range active {
			if !m.dnsLoopback[n] {
				if err := m.allowLoopbackDNS(ctx, n); err != nil {
					listenErr = errors.Join(listenErr, err)
				} else {
					m.dnsLoopback[n] = true
				}
			}
		}
	}
	script := dnsNAT(active, m.dnsLoopback, loopbacks)
	if m.dnsRules != script {
		var err error
		if m.running {
			err = m.applyFirewall(ctx, local, false, script)
		} else {
			err = m.runNft(ctx, script, false)
		}
		if err != nil {
			m.dnsRules = ""
			return errors.Join(err, listenErr)
		}
		m.dnsRules = script
	}
	return listenErr
}

func (m *Manager) dnsStatus() string {
	if !m.running {
		return ""
	}
	problem := m.dnsProblem
	if m.dnsBlocked {
		problem = "Containers can't reach private DNS. Allow TCP and UDP port 1053 from Dockwell bridges in the host firewall."
	}
	if ups := m.dns.upstreams.Load(); ups != nil && len(*ups) == 0 {
		return strings.TrimSpace(problem + " Private DNS has no host nameservers. Configure a resolver on this server to look up other names.")
	}
	if ups := m.dns.upstreams.Load(); ups != nil && problem == "" && !slices.ContainsFunc(*ups, func(upstream netip.AddrPort) bool {
		return !upstream.Addr().IsLoopback() || upstream.Addr().Is4() && m.guard != guardBPF
	}) {
		return "Host DNS is on loopback. Add a resolver reachable from Docker bridges to keep public lookups working during agent downtime."
	}
	return problem
}

const dnsTable = "ip dockwell_mesh_dns"

func dnsLoopbackGuard(n network) []iptablesRule {
	return []iptablesRule{
		{"raw", "PREROUTING", []string{"-s", "127.0.0.0/8", "-i", n.bridge, "-j", "DROP"}},
		{"raw", "PREROUTING", []string{"-d", "127.0.0.0/8", "-i", n.bridge, "-j", "DROP"}},
	}
}

func (m *Manager) allowLoopbackDNS(ctx context.Context, n network) error {
	// Guard direct loopback traffic independently before permitting scoped DNS
	// DNAT to loopback. An nftables reload must not expose other host sockets.
	for _, rule := range dnsLoopbackGuard(n) {
		if err := m.setRule(ctx, iptablesLegacy, rule, true); err != nil {
			return err
		}
	}
	path := "/proc/sys/net/ipv4/conf/" + n.bridge + "/route_localnet"
	return os.WriteFile(path, []byte("1\n"), 0o600)
}

func dnsNAT(active []network, loopback map[network]bool, upstreams []netip.Addr) string {
	var b strings.Builder
	fmt.Fprintf(&b, "table %s {}\ndelete table %s\n", dnsTable, dnsTable)
	if len(active) == 0 {
		return b.String()
	}
	fmt.Fprintf(&b, "table %s {\nchain bridge_dns { type nat hook prerouting priority -110; policy accept;\n", dnsTable)
	var input strings.Builder
	fmt.Fprintf(&input, "chain bridge_input { type filter hook input priority -155; policy accept;\nmeta mark set meta mark & %#x\n", ^uint32(nftables.MeshDNSMark))
	for _, n := range active {
		write := func(from, to netip.Addr, port uint16) {
			for _, transport := range []string{"udp", "tcp"} {
				fmt.Fprintf(&b, "iifname %q ip saddr %s ip daddr %s %s dport %d dnat to %s:%d\n",
					n.bridge, n.subnet, from, transport, dnsPort, to, port)
				fmt.Fprintf(&input, "iifname %q ip saddr %s ip daddr %s %s dport %d ct original ip daddr %s ct original proto-dst 53 meta mark set meta mark | %#x\n",
					n.bridge, n.subnet, to, transport, port, from, nftables.MeshDNSMark)
			}
		}
		write(fleet.DNSAddress(n.subnet, 0), n.subnet.Addr().Next(), fleet.DNSPort)
		if loopback[n] {
			for i, ip := range upstreams {
				write(fleet.DNSAddress(n.subnet, uint32(i)+1), ip, dnsPort)
			}
		}
	}
	fmt.Fprintf(&b, "}\n%s}\n}\n", input.String())
	return b.String()
}

func sameExceptDNS(a, b *agentv1.MeshDesired) bool {
	if a == nil || b == nil {
		return a == b
	}
	x, y := proto.CloneOf(a), proto.CloneOf(b)
	x.DnsRecords, y.DnsRecords = nil, nil
	return proto.Equal(x, y)
}

// portAnswerWait is how long the resolver waits for a container just started on a
// path's bridge to be bound before it answers SERVFAIL, and portAnswerPoll how
// often it looks again meanwhile.
var (
	portAnswerWait = 2 * time.Second
	portAnswerPoll = 50 * time.Millisecond
)

// answerPort answers a link's name across servers (ADR 0134): its database's
// address to one of the link's readers, once its set is loaded; for an address on
// the path's bridge the agent hasn't seen yet, as a reader just started, the
// answer once the agent has read that bridge and bound it, waiting up to 2 s, or
// SERVFAIL, which resolvers try again, and never NXDOMAIN, which an app takes as
// final. A container known not to read the link gets what any
// other name it can't see gets: ok is false.
func (d *meshDNS) answerPort(name string, subnet netip.Prefix, source netip.Addr) (netip.Addr, dnsmessage.RCode, bool) {
	look := func() (netip.Addr, string, bool) {
		names := d.ports.Load()
		if names == nil {
			return netip.Addr{}, "", false
		}
		for _, n := range (*names)[name] {
			if n.subnet != subnet {
				continue
			}
			switch {
			case n.readers[source]:
				return n.address, "", true
			case !n.known[source]:
				return netip.Addr{}, n.bridge, true
			}
		}
		return netip.Addr{}, "", false
	}
	address, pending, ok := look()
	if !ok || address.IsValid() {
		return address, dnsmessage.RCodeSuccess, ok
	}
	// A container just started asks before the agent has bound it, as its first
	// act can be to connect: the answer waits until it has, for up to 2 s, so
	// that first connection gets through, as an app whose driver gives up on its
	// first try needs (ADR 0134). It reads the bridge itself, at most once a
	// second, so the answer doesn't wait on Docker's event.
	for until := time.Now().Add(portAnswerWait); ; {
		if read := d.portRead.Load(); read != nil {
			(*read)(pending)
		}
		if address, _, ok = look(); !ok || address.IsValid() {
			return address, dnsmessage.RCodeSuccess, ok
		}
		if time.Now().After(until) {
			return netip.Addr{}, dnsmessage.RCodeServerFailure, true
		}
		time.Sleep(portAnswerPoll)
	}
}
