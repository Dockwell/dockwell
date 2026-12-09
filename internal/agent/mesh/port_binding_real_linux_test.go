// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The proof ADR 0134 asks for before anything else of slice 1: the bridge
// family's prerouting hook sees every frame a container sends, the frames to
// its bridge's own address too, and a mark set there reaches the inet forward
// chain. With that, a port path admits its readers alone: a container on the
// same bridge that doesn't read the link can't send as a reader, by address,
// MAC, ARP or an injected packet, and can't take a reader's replies, and the
// same holds at the database's end. Each attack is also run with the binding
// off, where it must work, so the test shows what the binding stops.
//
// The two servers here are network namespaces joined by a veth named as the
// private network's interface. WireGuard plays no part in what's proven, and
// the agent's own rules for port paths have their own test.

const (
	bindAppGW, bindAppMAC     = "10.112.0.1", "02:00:00:00:01:01"
	bindDBGW, bindDBMAC       = "10.112.16.1", "02:00:00:00:02:01"
	bindReader, bindReaderMAC = "10.112.0.10", "02:00:00:00:00:10"
	bindIntruder, bindIntrMAC = "10.112.0.11", "02:00:00:00:00:11"
	bindOther, bindOtherMAC   = "10.112.0.70", "02:00:00:00:00:70"
	bindDB, bindDBContMAC     = "10.112.16.10", "02:00:00:00:10:10"
	bindSquat, bindSquatMAC   = "10.112.16.11", "02:00:00:00:10:11"
	bindAppSubnet             = "10.112.0.0/26"
	bindPort                  = 5432
	bindForgedPort            = 40011
	bindForgedMACPort         = 40012
	bindHeldPort              = 40020
	bindInjectedID            = 0xbeef
	bindHelperPrefix          = "port-binding "
)

// portBindingCase is one instruction to the helper in a namespace.
type portBindingCase struct {
	Mode   string // serve, dial, arp, inject, sniff or resolve
	Addr   string // serve: where to listen; dial: what to dial; resolve: the resolver
	Local  string // dial: the local address and port
	Banner string // serve: what to say; resolve: the name
	Hold   time.Duration
	Iface  string
	// ARP and injected frames: the sender's MAC (the interface's own when
	// empty), the frame's destination, and a priority tag (VLAN 0).
	SrcMAC, DstMAC   string
	VLAN             bool
	Op               uint16
	SrcIP, DstIP     string
	SrcPort, DstPort uint16
	For              time.Duration
}

func TestMeshPortBindingHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_PORT_BINDING")
	if raw == "" {
		t.Skip("this helper runs inside the port binding test's namespaces")
	}
	var c portBindingCase
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	say := func(format string, args ...any) { fmt.Printf(bindHelperPrefix+format+"\n", args...) }
	switch c.Mode {
	case "serve":
		l, err := net.Listen("tcp4", c.Addr)
		if err != nil {
			t.Fatal(err)
		}
		say("ready")
		for {
			conn, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			go func() {
				defer conn.Close()
				_, _ = io.WriteString(conn, c.Banner+"\n")
				_ = conn.SetReadDeadline(time.Now().Add(30 * time.Second))
				_, _ = io.Copy(io.Discard, conn)
			}()
		}
	case "dial":
		d := net.Dialer{Timeout: 1500 * time.Millisecond}
		if c.Local != "" {
			local, err := net.ResolveTCPAddr("tcp4", c.Local)
			if err != nil {
				t.Fatal(err)
			}
			d.LocalAddr = local
		}
		conn, err := d.DialContext(t.Context(), "tcp4", c.Addr)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(1500 * time.Millisecond))
		line, err := bufio.NewReader(conn).ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		say("banner %s", strings.TrimSpace(line))
		if c.Hold > 0 {
			time.Sleep(c.Hold)
		}
	case "arp":
		frame := bindingARP(t, c)
		bindingSendFrame(t, c.Iface, frame)
	case "inject":
		bindingSendFrame(t, c.Iface, bindingTCP(t, c))
	case "sniff":
		say("count %d", bindingSniff(t, c))
	case "resolve":
		say("%s", resolveOnce(t, c))
	default:
		t.Fatalf("unknown mode %q", c.Mode)
	}
}

func bindingInterfaceMAC(t *testing.T, name string) net.HardwareAddr {
	t.Helper()
	iface, err := net.InterfaceByName(name)
	if err != nil {
		t.Fatal(err)
	}
	return iface.HardwareAddr
}

func bindingMAC(t *testing.T, raw, iface string) net.HardwareAddr {
	t.Helper()
	if raw == "" {
		return bindingInterfaceMAC(t, iface)
	}
	mac, err := net.ParseMAC(raw)
	if err != nil {
		t.Fatal(err)
	}
	return mac
}

func bindingEthernet(dst, src net.HardwareAddr, vlan bool, kind uint16) []byte {
	b := append(append([]byte{}, dst...), src...)
	if vlan {
		b = binary.BigEndian.AppendUint16(b, 0x8100)
		b = binary.BigEndian.AppendUint16(b, 0) // priority 0, VLAN 0
	}
	return binary.BigEndian.AppendUint16(b, kind)
}

func bindingARP(t *testing.T, c portBindingCase) []byte {
	t.Helper()
	src := bindingMAC(t, c.SrcMAC, c.Iface)
	dst := net.HardwareAddr{0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	if c.DstMAC != "" {
		dst = bindingMAC(t, c.DstMAC, c.Iface)
	}
	sender, target := netip.MustParseAddr(c.SrcIP).As4(), netip.MustParseAddr(c.DstIP).As4()
	b := bindingEthernet(dst, src, c.VLAN, unix.ETH_P_ARP)
	b = binary.BigEndian.AppendUint16(b, 1)      // Ethernet
	b = binary.BigEndian.AppendUint16(b, 0x0800) // IPv4
	b = append(b, 6, 4)
	b = binary.BigEndian.AppendUint16(b, c.Op)
	b = append(b, src...)
	b = append(b, sender[:]...)
	if c.Op == 2 {
		b = append(b, dst...)
	} else {
		b = append(b, 0, 0, 0, 0, 0, 0)
	}
	return append(b, target[:]...)
}

func bindingChecksum(parts ...[]byte) uint16 {
	var sum uint32
	for _, p := range parts {
		for i := 0; i+1 < len(p); i += 2 {
			sum += uint32(binary.BigEndian.Uint16(p[i:]))
		}
		if len(p)%2 == 1 {
			sum += uint32(p[len(p)-1]) << 8
		}
	}
	for sum > 0xffff {
		sum = sum>>16 + sum&0xffff
	}
	return ^uint16(sum)
}

// bindingTCP is a packet of an open connection: ACK and PSH with a payload, from
// SrcIP:SrcPort, with IP ID bindInjectedID so the far end can count it.
func bindingTCP(t *testing.T, c portBindingCase) []byte {
	t.Helper()
	src, dst := netip.MustParseAddr(c.SrcIP).As4(), netip.MustParseAddr(c.DstIP).As4()
	payload := []byte("injected\n")
	tcp := make([]byte, 20, 20+len(payload))
	binary.BigEndian.PutUint16(tcp[0:], c.SrcPort)
	binary.BigEndian.PutUint16(tcp[2:], c.DstPort)
	binary.BigEndian.PutUint32(tcp[4:], 1)
	binary.BigEndian.PutUint32(tcp[8:], 1)
	tcp[12] = 5 << 4
	tcp[13] = 0x18 // ACK, PSH
	binary.BigEndian.PutUint16(tcp[14:], 64240)
	tcp = append(tcp, payload...)
	pseudo := append(append(append([]byte{}, src[:]...), dst[:]...), 0, unix.IPPROTO_TCP)
	pseudo = binary.BigEndian.AppendUint16(pseudo, uint16(len(tcp)))
	binary.BigEndian.PutUint16(tcp[16:], bindingChecksum(pseudo, tcp))
	ip := make([]byte, 20)
	ip[0] = 0x45
	binary.BigEndian.PutUint16(ip[2:], uint16(20+len(tcp)))
	binary.BigEndian.PutUint16(ip[4:], bindInjectedID)
	ip[8] = 64
	ip[9] = unix.IPPROTO_TCP
	copy(ip[12:], src[:])
	copy(ip[16:], dst[:])
	binary.BigEndian.PutUint16(ip[10:], bindingChecksum(ip))
	frame := bindingEthernet(bindingMAC(t, c.DstMAC, c.Iface), bindingMAC(t, c.SrcMAC, c.Iface), c.VLAN, unix.ETH_P_IP)
	return append(append(frame, ip...), tcp...)
}

func bindingHtons(v uint16) uint16 { return v<<8 | v>>8 }

func bindingSocket(t *testing.T, iface string) (int, *unix.SockaddrLinklayer) {
	t.Helper()
	fd, err := unix.Socket(unix.AF_PACKET, unix.SOCK_RAW, int(bindingHtons(unix.ETH_P_ALL)))
	if err != nil {
		t.Fatal(err)
	}
	link, err := net.InterfaceByName(iface)
	if err != nil {
		t.Fatal(err)
	}
	addr := &unix.SockaddrLinklayer{Protocol: bindingHtons(unix.ETH_P_ALL), Ifindex: link.Index}
	if err := unix.Bind(fd, addr); err != nil {
		t.Fatal(err)
	}
	return fd, addr
}

func bindingSendFrame(t *testing.T, iface string, frame []byte) {
	t.Helper()
	fd, addr := bindingSocket(t, iface)
	defer unix.Close(fd)
	for range 3 {
		if err := unix.Sendto(fd, frame, 0, addr); err != nil {
			t.Fatal(err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// bindingSniff counts, for c.For, the IPv4 frames from c.SrcIP to c.DstIP that
// arrive on c.Iface in promiscuous mode, tagged or not.
func bindingSniff(t *testing.T, c portBindingCase) int {
	t.Helper()
	fd, addr := bindingSocket(t, c.Iface)
	defer unix.Close(fd)
	mreq := unix.PacketMreq{Ifindex: int32(addr.Ifindex), Type: unix.PACKET_MR_PROMISC}
	if err := unix.SetsockoptPacketMreq(fd, unix.SOL_PACKET, unix.PACKET_ADD_MEMBERSHIP, &mreq); err != nil {
		t.Fatal(err)
	}
	tv := unix.NsecToTimeval((100 * time.Millisecond).Nanoseconds())
	if err := unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		t.Fatal(err)
	}
	src, dst := netip.MustParseAddr(c.SrcIP).As4(), netip.MustParseAddr(c.DstIP).As4()
	fmt.Printf(bindHelperPrefix + "ready\n")
	var buf [2048]byte
	count := 0
	for until := time.Now().Add(c.For); time.Now().Before(until); {
		n, from, err := unix.Recvfrom(fd, buf[:], 0)
		if err != nil {
			continue
		}
		if ll, ok := from.(*unix.SockaddrLinklayer); ok && ll.Pkttype == unix.PACKET_OUTGOING {
			continue
		}
		frame := buf[:n]
		if len(frame) < 14 {
			continue
		}
		kind, off := binary.BigEndian.Uint16(frame[12:]), 14
		if kind == 0x8100 && len(frame) >= 18 {
			kind, off = binary.BigEndian.Uint16(frame[16:]), 18
		}
		if kind != unix.ETH_P_IP || len(frame) < off+20 {
			continue
		}
		if [4]byte(frame[off+12:off+16]) == src && [4]byte(frame[off+16:off+20]) == dst {
			count++
		}
	}
	return count
}

// bindingFixture is two servers and five containers. On the app's server, a
// reader and an intruder share the app environment's bridge, and another
// environment has a bridge of its own. On the database's server, the database
// and a squatter share the database environment's bridge.
type bindingFixture struct {
	t   *testing.T
	exe string
	ns  map[string]string
}

func (f *bindingFixture) run(args ...string) string {
	f.t.Helper()
	out, err := exec.CommandContext(f.t.Context(), args[0], args[1:]...).CombinedOutput()
	if err != nil {
		f.t.Fatalf("%s: %v: %s", strings.Join(args, " "), err, out)
	}
	return strings.TrimSpace(string(out))
}

func (f *bindingFixture) ip(role string, args ...string) string {
	f.t.Helper()
	return f.run(append([]string{"ip", "-n", f.ns[role]}, args...)...)
}

func (f *bindingFixture) nft(role, rules string) {
	f.t.Helper()
	cmd := exec.CommandContext(f.t.Context(), "ip", "netns", "exec", f.ns[role], "nft", "-f", "-")
	cmd.Stdin = strings.NewReader(rules)
	if out, err := cmd.CombinedOutput(); err != nil {
		f.t.Fatalf("load rules in %s: %v: %s\n%s", role, err, out, rules)
	}
}

func (f *bindingFixture) helper(ctx context.Context, role string, c portBindingCase) *exec.Cmd {
	f.t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		f.t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", f.ns[role], f.exe, "-test.run=^TestMeshPortBindingHelper$")
	cmd.Env = append(os.Environ(), "DOCKWELL_PORT_BINDING="+string(raw), "GORACE=atexit_sleep_ms=0")
	return cmd
}

// start runs a helper that prints "ready" before it does its work, and returns
// once it has. The helper ends with the test, or when wait reads it.
func (f *bindingFixture) start(role string, c portBindingCase) (wait func() string) {
	f.t.Helper()
	ctx, cancel := context.WithCancel(f.t.Context())
	cmd := f.helper(ctx, role, c)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		f.t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		f.t.Fatal(err)
	}
	lines := make(chan string, 4)
	go func() {
		scanner := bufio.NewScanner(stdout)
		for scanner.Scan() {
			if line, ok := strings.CutPrefix(scanner.Text(), bindHelperPrefix); ok {
				lines <- line
			}
		}
		close(lines)
	}()
	f.t.Cleanup(func() {
		cancel()
		_ = cmd.Wait()
	})
	select {
	case line := <-lines:
		if line != "ready" {
			f.t.Fatalf("%s's helper said %q", role, line)
		}
	case <-time.After(20 * time.Second):
		f.t.Fatalf("%s's helper didn't start", role)
	}
	return func() string {
		f.t.Helper()
		select {
		case line, ok := <-lines:
			if !ok {
				return ""
			}
			return line
		case <-time.After(20 * time.Second):
			f.t.Fatalf("%s's helper didn't finish", role)
			return ""
		}
	}
}

// dial connects from role to addr, from local if it's set, and returns the
// banner it read, or "" where it couldn't connect.
func (f *bindingFixture) dial(role, addr, local string) string {
	f.t.Helper()
	cmd := f.helper(f.t.Context(), role, portBindingCase{Mode: "dial", Addr: addr, Local: local})
	out, _ := cmd.CombinedOutput()
	if m := regexp.MustCompile(bindHelperPrefix + `banner (\S+)`).FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return ""
}

func (f *bindingFixture) send(role string, c portBindingCase) {
	f.t.Helper()
	if out, err := f.helper(f.t.Context(), role, c).CombinedOutput(); err != nil {
		f.t.Fatalf("send from %s: %v: %s", role, err, out)
	}
}

func (f *bindingFixture) counter(name string) int {
	f.t.Helper()
	out := f.run("ip", "netns", "exec", f.ns["b"], "nft", "list", "counter", "inet", "port_binding_count", name)
	m := regexp.MustCompile(`packets (\d+)`).FindStringSubmatch(out)
	if m == nil {
		f.t.Fatalf("read counter %s: %s", name, out)
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

// neighbor is the MAC a server's bridge holds for an address.
func (f *bindingFixture) neighbor(role, bridge, addr string) string {
	f.t.Helper()
	out := f.ip(role, "neigh", "show", addr, "dev", bridge)
	if m := regexp.MustCompile(`lladdr (\S+)`).FindStringSubmatch(out); m != nil {
		return m[1]
	}
	return ""
}

// flood has a server's bridge forget a port's MAC and learn it no more, so
// every frame to it goes to every port, until restore.
func (f *bindingFixture) flood(server, port, mac string) (restore func()) {
	f.t.Helper()
	f.run("ip", "netns", "exec", f.ns[server], "bridge", "link", "set", "dev", port, "learning", "off")
	_ = exec.CommandContext(f.t.Context(), "ip", "netns", "exec", f.ns[server], "bridge", "fdb", "del", mac, "dev", port, "master").Run()
	return func() {
		f.run("ip", "netns", "exec", f.ns[server], "bridge", "link", "set", "dev", port, "learning", "on")
	}
}

// setMAC gives the intruder another MAC, and its routes back.
func (f *bindingFixture) setMAC(mac string) {
	f.t.Helper()
	f.ip("intruder", "link", "set", "eth0", "down")
	f.ip("intruder", "link", "set", "eth0", "address", mac)
	f.ip("intruder", "link", "set", "eth0", "up")
	f.ip("intruder", "route", "replace", "default", "via", bindAppGW, "dev", "eth0", "src", bindIntruder)
	f.ip("intruder", "neigh", "replace", bindAppGW, "lladdr", bindAppMAC, "dev", "eth0", "nud", "permanent")
}

// bindingBridges name the fixture's three bridges: the app environment's and
// another environment's on the app's server, and the database environment's.
type bindingBridges struct{ app, other, db string }

func newBindingFixture(t *testing.T, bridgeNF string) *bindingFixture {
	t.Helper()
	return newBindingFixtureOf(t, bridgeNF, "bind", bindingBridges{"pbbr-app", "pbbr-other", "pbbr-db"})
}

func newBindingFixtureOf(t *testing.T, bridgeNF, prefix string, names bindingBridges) *bindingFixture {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := &bindingFixture{t: t, exe: exe, ns: map[string]string{}}
	for _, role := range []string{"a", "b", "reader", "intruder", "other", "db", "squat"} {
		name := fmt.Sprintf("dw-%s-%s-%d", prefix, role, os.Getpid())
		f.run("ip", "netns", "add", name)
		t.Cleanup(func() {
			if _, err := os.Stat("/var/run/netns/" + name); err != nil {
				return
			}
			if out, err := exec.Command("ip", "netns", "delete", name).CombinedOutput(); err != nil {
				t.Errorf("remove namespace %s: %v: %s", name, err, out)
			}
		})
		f.ns[role] = name
		f.ip(role, "link", "set", "lo", "up")
	}
	for _, server := range []string{"a", "b"} {
		f.run("ip", "netns", "exec", f.ns[server], "sysctl", "-qw", "net.ipv4.ip_forward=1",
			"net.ipv4.conf.all.rp_filter=0", "net.ipv4.conf.default.rp_filter=0")
		if bridgeNF != "" {
			f.run("ip", "netns", "exec", f.ns[server], "sysctl", "-qw",
				"net.bridge.bridge-nf-call-iptables="+bridgeNF, "net.bridge.bridge-nf-call-arptables="+bridgeNF)
		}
	}
	bridge := func(server, name, mac, cidr string) {
		f.ip(server, "link", "add", name, "type", "bridge")
		f.ip(server, "link", "set", name, "address", mac)
		f.ip(server, "addr", "add", cidr, "dev", name)
		f.ip(server, "link", "set", name, "up")
	}
	bridge("a", names.app, bindAppMAC, bindAppGW+"/26")
	bridge("a", names.other, "02:00:00:00:01:41", "10.112.0.65/26")
	bridge("b", names.db, bindDBMAC, bindDBGW+"/26")
	container := func(role, server, bridge, mac, address, gw string) {
		f.run("ip", "link", "add", "eth0", "netns", f.ns[role], "type", "veth", "peer", "name", "pbv-"+role, "netns", f.ns[server])
		f.ip(server, "link", "set", "pbv-"+role, "master", bridge, "up")
		f.ip(role, "link", "set", "eth0", "address", mac)
		f.ip(role, "addr", "add", address+"/26", "dev", "eth0")
		f.ip(role, "link", "set", "eth0", "up")
		f.ip(role, "route", "add", "default", "via", gw)
	}
	container("reader", "a", names.app, bindReaderMAC, bindReader, bindAppGW)
	container("intruder", "a", names.app, bindIntrMAC, bindIntruder, bindAppGW)
	container("other", "a", names.other, bindOtherMAC, bindOther, "10.112.0.65")
	container("db", "b", names.db, bindDBContMAC, bindDB, bindDBGW)
	container("squat", "b", names.db, bindSquatMAC, bindSquat, bindDBGW)
	f.run("ip", "link", "add", "dockwell-mesh", "netns", f.ns["a"], "type", "veth", "peer", "name", "dockwell-mesh", "netns", f.ns["b"])
	f.ip("a", "addr", "add", "192.0.2.1/30", "dev", "dockwell-mesh")
	f.ip("b", "addr", "add", "192.0.2.2/30", "dev", "dockwell-mesh")
	f.ip("a", "link", "set", "dockwell-mesh", "up")
	f.ip("b", "link", "set", "dockwell-mesh", "up")
	f.ip("a", "route", "add", "10.112.16.0/20", "via", "192.0.2.2")
	f.ip("b", "route", "add", "10.112.0.0/20", "via", "192.0.2.1")
	f.start("db", portBindingCase{Mode: "serve", Addr: bindDB + ":5432", Banner: "db"})
	f.start("db", portBindingCase{Mode: "serve", Addr: bindDB + ":5433", Banner: "db-other-port"})
	f.start("squat", portBindingCase{Mode: "serve", Addr: bindSquat + ":5432", Banner: "squatter"})
	f.start("reader", portBindingCase{Mode: "serve", Addr: bindReader + ":8080", Banner: "reader"})
	f.nft("b", fmt.Sprintf(`table inet port_binding_count {
counter forged {}
counter forged_mac {}
counter injected {}
chain count { type filter hook prerouting priority -400; policy accept;
iifname "dockwell-mesh" ip saddr %[1]s tcp sport %[2]d counter name forged
iifname "dockwell-mesh" ip saddr %[1]s tcp sport %[3]d counter name forged_mac
iifname "dockwell-mesh" ip saddr %[1]s ip id %#[4]x counter name injected
}
}
`, bindReader, bindForgedPort, bindForgedMACPort, bindInjectedID))
	return f
}

type boundPort struct{ port, mac, address string }

// bindingRules binds each member to its port on a bridge, as ADR 0134 says.
// Without mark, a reader's frames aren't marked, which the forward rule then
// refuses: the control for "the mark reaches the forward chain".
func bindingRules(bridge, gateway string, members []boundPort, mark bool) string {
	var b strings.Builder
	b.WriteString("table bridge port_binding {\nchain prerouting { type filter hook prerouting priority -300; policy accept;\n")
	fmt.Fprintf(&b, "meta mark set meta mark & %#x\n", ^uint32(0x0800))
	fmt.Fprintf(&b, "meta ibrname %q ether type { 8021q, 8021ad } drop\n", bridge)
	fmt.Fprintf(&b, "meta ibrname %q arp saddr ip %s drop\n", bridge, gateway)
	for _, m := range members {
		fmt.Fprintf(&b, "iifname %q ether saddr != %s drop\n", m.port, m.mac)
		fmt.Fprintf(&b, "iifname %q arp saddr ether != %s drop\n", m.port, m.mac)
		fmt.Fprintf(&b, "iifname %q arp saddr ip != %s drop\n", m.port, m.address)
		fmt.Fprintf(&b, "iifname %q ip saddr != %s drop\n", m.port, m.address)
		fmt.Fprintf(&b, "iifname != %q meta ibrname %q ether saddr %s drop\n", m.port, bridge, m.mac)
		fmt.Fprintf(&b, "iifname != %q meta ibrname %q ip saddr %s drop\n", m.port, bridge, m.address)
		fmt.Fprintf(&b, "iifname != %q meta ibrname %q arp saddr ip %s drop\n", m.port, bridge, m.address)
		if mark {
			fmt.Fprintf(&b, "iifname %q ether saddr %s ip saddr %s meta mark set meta mark | 0x0800\n", m.port, m.mac, m.address)
		}
	}
	b.WriteString("}\nchain output { type filter hook output priority -300; policy accept;\n")
	for _, m := range members {
		fmt.Fprintf(&b, "meta obrname %q ip daddr %s oifname != %q drop\n", bridge, m.address, m.port)
	}
	b.WriteString("}\n}\n")
	return b.String()
}

// bindingPathRules are the forward rules of ADR 0134 at the app's end and the
// database's. Without mark, they ask nothing of the bridge's binding: the
// world the ADR names if the binding can't be proven.
func bindingPathRules(end string, mark bool) string {
	marked := ""
	if mark {
		marked = "meta mark & 0x0800 == 0x0800 "
	}
	var path string
	if end == "app" {
		path = fmt.Sprintf(`set readers { type ipv4_addr; elements = { %[1]s } }
chain forward { type filter hook forward priority -160; policy accept;
iifname "dockwell-mesh" meta mark set meta mark & 0xfffffdff
oifname "dockwell-mesh" meta mark set meta mark & 0xfffffdff
iifname "pbbr-app" oifname "dockwell-mesh" %[2]sip saddr @readers ip daddr %[3]s tcp dport %[4]d ct state { new, established } meta mark set meta mark | 0x0200 accept
iifname "dockwell-mesh" oifname "pbbr-app" ip saddr %[3]s tcp sport %[4]d ip daddr @readers ct state established meta mark set meta mark | 0x0200 accept
`, bindReader, marked, bindDB, bindPort)
	} else {
		path = fmt.Sprintf(`chain forward { type filter hook forward priority -160; policy accept;
iifname "dockwell-mesh" meta mark set meta mark & 0xfffffdff
oifname "dockwell-mesh" meta mark set meta mark & 0xfffffdff
iifname "dockwell-mesh" oifname "pbbr-db" ip saddr %[1]s ip daddr %[2]s tcp dport %[3]d ct state { new, established } meta mark set meta mark | 0x0200 accept
iifname "pbbr-db" oifname "dockwell-mesh" %[4]sip saddr %[2]s tcp sport %[3]d ip daddr %[1]s ct state established meta mark set meta mark | 0x0200 accept
`, bindAppSubnet, bindDB, bindPort, marked)
	}
	return "table inet port_path {}\ndelete table inet port_path\ntable inet port_path {\n" + path +
		"iifname \"dockwell-mesh\" drop\noifname \"dockwell-mesh\" drop\n}\n}\n"
}

func TestMeshPortBindingOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("creating network namespaces needs DOCKWELL_TEST_REAL_MESH=1 and root")
	}
	for _, mode := range bridgeNetfilterModes(t) {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("bound", func(t *testing.T) { checkPortBinding(t, newBindingFixture(t, mode.value)) })
			t.Run("unbound", func(t *testing.T) { checkPortBindingControls(t, newBindingFixture(t, mode.value)) })
		})
	}
}

// bridgeNetfilterModes are the ways bridged frames go on this host: with
// br_netfilter loaded, through the IP hooks as well, sent there and not.
func bridgeNetfilterModes(t *testing.T) []struct{ name, value string } {
	t.Helper()
	kernel, _ := exec.CommandContext(t.Context(), "uname", "-r").Output()
	t.Logf("kernel %s", strings.TrimSpace(string(kernel)))
	if _, err := os.Stat("/proc/sys/net/bridge/bridge-nf-call-iptables"); err != nil {
		t.Log("br_netfilter isn't loaded, so only the kernel's own bridge is tried")
		return []struct{ name, value string }{{"without_bridge_netfilter", ""}}
	}
	// Docker loads br_netfilter on most hosts, which sends bridged frames through
	// the IP hooks too. Both ways must hold.
	return []struct{ name, value string }{{"bridge_netfilter_off", "0"}, {"bridge_netfilter_on", "1"}}
}

var (
	readerPort = boundPort{"pbv-reader", bindReaderMAC, bindReader}
	dbPort     = boundPort{"pbv-db", bindDBContMAC, bindDB}
)

func checkPortBinding(t *testing.T, f *bindingFixture) {
	f.nft("a", bindingPathRules("app", true)+bindingRules("pbbr-app", bindAppGW, []boundPort{readerPort}, true))
	f.nft("b", bindingPathRules("db", true)+bindingRules("pbbr-db", bindDBGW, []boundPort{dbPort}, true))
	db := bindDB + ":5432"
	steps := []struct {
		name string
		fn   func(t *testing.T)
	}{
		{"a_reader_connects", func(t *testing.T) {
			// The reader's frames go to its bridge's own address: the bridge's
			// prerouting hook marks them, and the forward rule asks for the mark.
			for until := time.Now().Add(10 * time.Second); ; {
				if got := f.dial("reader", db, ""); got == "db" {
					return
				} else if time.Now().After(until) {
					t.Fatalf("the reader read %q from the database", got)
				}
			}
		}},
		{"a_non-reader_is_refused", func(t *testing.T) {
			if got := f.dial("intruder", db, ""); got != "" {
				t.Fatalf("a container that doesn't read the link read %q", got)
			}
		}},
		{"another_environment_is_refused", func(t *testing.T) {
			if got := f.dial("other", db, ""); got != "" {
				t.Fatalf("another environment's container read %q", got)
			}
		}},
		{"another_port_and_address_are_refused", func(t *testing.T) {
			if got := f.dial("reader", bindDB+":5433", ""); got != "" {
				t.Fatalf("the reader reached another port: %q", got)
			}
			if got := f.dial("reader", bindSquat+":5432", ""); got != "" {
				t.Fatalf("the reader reached another address on the database's bridge: %q", got)
			}
		}},
		{"the_reverse_direction_is_refused", func(t *testing.T) {
			if got := f.dial("db", bindReader+":8080", ""); got != "" {
				t.Fatalf("the database reached the reader: %q", got)
			}
		}},
		{"a_forged_address_is_dropped", func(t *testing.T) {
			f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
			f.ip("intruder", "neigh", "replace", bindAppGW, "lladdr", bindAppMAC, "dev", "eth0", "nud", "permanent")
			defer f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
			f.dial("intruder", db, bindReader+":"+strconv.Itoa(bindForgedPort))
			if n := f.counter("forged"); n != 0 {
				t.Fatalf("%d packets from the intruder with the reader's address reached the database's server", n)
			}
		}},
		{"a_forged_address_and_MAC_are_dropped", func(t *testing.T) {
			f.setMAC(bindReaderMAC)
			f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
			defer func() {
				f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
				f.setMAC(bindIntrMAC)
			}()
			if got := f.dial("intruder", db, bindReader+":"+strconv.Itoa(bindForgedMACPort)); got != "" {
				t.Fatalf("the intruder, as the reader, read %q", got)
			}
			if n := f.counter("forged_mac"); n != 0 {
				t.Fatalf("%d packets from the intruder as the reader reached the database's server", n)
			}
			if got := f.dial("reader", db, ""); got != "db" {
				t.Fatalf("after the intruder posed as it, the reader read %q", got)
			}
		}},
		{"an_ARP_claim_takes_nothing", func(t *testing.T) {
			if mac := f.neighbor("a", "pbbr-app", bindReader); mac != bindReaderMAC {
				t.Fatalf("before the claim, the app's server holds %q for the reader", mac)
			}
			for _, claim := range []*portBindingCase{
				{Op: 1, SrcIP: bindReader, DstIP: bindAppGW},
				{Op: 2, SrcIP: bindReader, DstIP: bindReader},
				{Op: 1, SrcIP: bindReader, DstIP: bindAppGW, VLAN: true},
				{Op: 2, SrcIP: bindAppGW, DstIP: bindReader, DstMAC: bindReaderMAC},
			} {
				claim.Mode, claim.Iface = "arp", "eth0"
				f.send("intruder", *claim)
			}
			time.Sleep(200 * time.Millisecond)
			if mac := f.neighbor("a", "pbbr-app", bindReader); mac != bindReaderMAC {
				t.Fatalf("after the intruder's claim, the app's server holds %q for the reader", mac)
			}
			if mac := f.neighbor("reader", "eth0", bindAppGW); mac != "" && mac != bindAppMAC {
				t.Fatalf("after the intruder's claim, the reader holds %q for its gateway", mac)
			}
			if got := f.dial("reader", db, ""); got != "db" {
				t.Fatalf("after the intruder's claim, the reader read %q", got)
			}
		}},
		{"replies_stay_on_the_readers_port", func(t *testing.T) {
			// With the reader's MAC unknown, the bridge floods every frame to it to
			// every port.
			defer f.flood("a", "pbv-reader", bindReaderMAC)()
			wait := f.start("intruder", portBindingCase{Mode: "sniff", Iface: "eth0", SrcIP: bindDB, DstIP: bindReader, For: 3 * time.Second})
			if got := f.dial("reader", db, ""); got != "db" {
				t.Fatalf("on a flooding bridge, the reader read %q", got)
			}
			if got := wait(); got != "count 0" {
				t.Fatalf("the intruder saw the database's replies to the reader: %s", got)
			}
		}},
		{"an_injected_packet_is_dropped", func(t *testing.T) {
			held := make(chan string, 1)
			go func() {
				cmd := f.helper(t.Context(), "reader", portBindingCase{Mode: "dial", Addr: db, Local: bindReader + ":" + strconv.Itoa(bindHeldPort), Hold: 2 * time.Second})
				out, _ := cmd.CombinedOutput()
				held <- string(out)
			}()
			time.Sleep(time.Second)
			f.send("intruder", portBindingCase{
				Mode: "inject", Iface: "eth0", DstMAC: bindAppMAC, SrcIP: bindReader, DstIP: bindDB,
				SrcPort: bindHeldPort, DstPort: bindPort,
			})
			f.send("intruder", portBindingCase{
				Mode: "inject", Iface: "eth0", SrcMAC: bindReaderMAC, DstMAC: bindAppMAC, SrcIP: bindReader, DstIP: bindDB,
				SrcPort: bindHeldPort, DstPort: bindPort,
			})
			if out := <-held; !strings.Contains(out, bindHelperPrefix+"banner db") {
				t.Fatalf("the reader's held connection failed: %s", out)
			}
			if n := f.counter("injected"); n != 0 {
				t.Fatalf("%d packets the intruder injected into the reader's connection reached the database's server", n)
			}
		}},
		{"the_database_keeps_its_address", func(t *testing.T) {
			if mac := f.neighbor("b", "pbbr-db", bindDB); mac != bindDBContMAC {
				t.Fatalf("before the claim, the database's server holds %q for it", mac)
			}
			for _, claim := range []*portBindingCase{
				{Op: 1, SrcIP: bindDB, DstIP: bindDBGW},
				{Op: 2, SrcIP: bindDB, DstIP: bindDB},
				{Op: 1, SrcIP: bindDB, DstIP: bindDBGW, VLAN: true},
			} {
				claim.Mode, claim.Iface = "arp", "eth0"
				f.send("squat", *claim)
			}
			time.Sleep(200 * time.Millisecond)
			if mac := f.neighbor("b", "pbbr-db", bindDB); mac != bindDBContMAC {
				t.Fatalf("after the squatter's claim, the database's server holds %q for it", mac)
			}
			defer f.flood("b", "pbv-db", bindDBContMAC)()
			wait := f.start("squat", portBindingCase{Mode: "sniff", Iface: "eth0", SrcIP: bindReader, DstIP: bindDB, For: 3 * time.Second})
			if got := f.dial("reader", db, ""); got != "db" {
				t.Fatalf("with the squatter's claim and a flooding bridge, the reader read %q", got)
			}
			if got := wait(); got != "count 0" {
				t.Fatalf("the squatter saw the path's packets to the database: %s", got)
			}
		}},
	}
	for _, step := range steps {
		if !t.Run(step.name, step.fn) {
			return
		}
	}
}

// checkPortBindingControls runs each attack with the binding off, where it
// must work, and the reader without the mark, where it mustn't.
func checkPortBindingControls(t *testing.T, f *bindingFixture) {
	db := bindDB + ":5432"
	t.Run("the_mark_is_what_admits_the_reader", func(t *testing.T) {
		f.nft("a", bindingPathRules("app", true)+bindingRules("pbbr-app", bindAppGW, []boundPort{readerPort}, false))
		f.nft("b", bindingPathRules("db", true)+bindingRules("pbbr-db", bindDBGW, []boundPort{dbPort}, true))
		if got := f.dial("reader", db, ""); got != "" {
			t.Fatalf("with no mark from the bridge, the reader read %q", got)
		}
		f.nft("a", "delete table bridge port_binding\n")
		f.nft("b", "delete table bridge port_binding\n")
	})
	f.nft("a", bindingPathRules("app", false))
	f.nft("b", bindingPathRules("db", false))
	t.Run("a_reader_connects", func(t *testing.T) {
		if got := f.dial("reader", db, ""); got != "db" {
			t.Fatalf("with no binding, the reader read %q", got)
		}
	})
	t.Run("a_forged_address_reaches_the_database", func(t *testing.T) {
		f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
		f.ip("intruder", "neigh", "replace", bindAppGW, "lladdr", bindAppMAC, "dev", "eth0", "nud", "permanent")
		defer f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
		f.dial("intruder", db, bindReader+":"+strconv.Itoa(bindForgedPort))
		if n := f.counter("forged"); n == 0 {
			t.Fatal("with no binding, no packet with the reader's address reached the database's server")
		}
	})
	t.Run("a_forged_address_and_MAC_connect", func(t *testing.T) {
		f.setMAC(bindReaderMAC)
		f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
		defer func() {
			f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
			f.setMAC(bindIntrMAC)
		}()
		if got := f.dial("intruder", db, bindReader+":"+strconv.Itoa(bindForgedMACPort)); got != "db" {
			t.Fatalf("with no binding, the intruder as the reader read %q", got)
		}
	})
	t.Run("an_ARP_claim_takes_the_readers_address", func(t *testing.T) {
		if got := f.dial("reader", db, ""); got != "db" {
			t.Fatalf("with no binding, the reader read %q", got)
		}
		f.send("intruder", portBindingCase{Mode: "arp", Iface: "eth0", Op: 1, SrcIP: bindReader, DstIP: bindAppGW})
		time.Sleep(200 * time.Millisecond)
		if mac := f.neighbor("a", "pbbr-app", bindReader); mac != bindIntrMAC {
			t.Fatalf("with no binding, the app's server holds %q for the reader after the claim", mac)
		}
		f.ip("a", "neigh", "flush", "dev", "pbbr-app")
	})
	t.Run("replies_flood_to_the_intruder", func(t *testing.T) {
		defer f.flood("a", "pbv-reader", bindReaderMAC)()
		wait := f.start("intruder", portBindingCase{Mode: "sniff", Iface: "eth0", SrcIP: bindDB, DstIP: bindReader, For: 3 * time.Second})
		if got := f.dial("reader", db, ""); got != "db" {
			t.Fatalf("with no binding, the reader read %q", got)
		}
		if got := wait(); got == "count 0" || got == "" {
			t.Fatalf("with no binding, the intruder saw none of the replies: %q", got)
		}
	})
	t.Run("an_injected_packet_reaches_the_database", func(t *testing.T) {
		f.send("intruder", portBindingCase{
			Mode: "inject", Iface: "eth0", DstMAC: bindAppMAC, SrcIP: bindReader, DstIP: bindDB,
			SrcPort: bindHeldPort, DstPort: bindPort,
		})
		time.Sleep(200 * time.Millisecond)
		if n := f.counter("injected"); n == 0 {
			t.Fatal("with no binding, no injected packet reached the database's server")
		}
	})
	t.Run("an_ARP_claim_takes_the_databases_address", func(t *testing.T) {
		if got := f.dial("reader", db, ""); got != "db" {
			t.Fatalf("with no binding, the reader read %q", got)
		}
		f.send("squat", portBindingCase{Mode: "arp", Iface: "eth0", Op: 1, SrcIP: bindDB, DstIP: bindDBGW})
		time.Sleep(200 * time.Millisecond)
		if mac := f.neighbor("b", "pbbr-db", bindDB); mac != bindSquatMAC {
			t.Fatalf("with no binding, the database's server holds %q for it after the claim", mac)
		}
	})
}
