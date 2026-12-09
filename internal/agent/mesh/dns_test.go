// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netguard"
)

func TestMeshDNSAnswersOnlyForTheSourceSubnet(t *testing.T) {
	dns := &meshDNS{}
	service := "api.production.dockwell.internal."
	from := netip.MustParsePrefix("10.112.0.0/26")
	other := netip.MustParsePrefix("10.112.0.64/26")
	dns.install([]*agentv1.MeshDNSRecord{
		{Name: "api.production.dockwell.internal", Address: "10.112.0.9", Sources: []string{from.String()}},
		{Name: "api.production.dockwell.internal", Address: "10.112.16.9", Sources: []string{from.String()}, ServerId: "remote"},
	})
	query := func(name string, typ dnsmessage.Type, source netip.Prefix) dnsmessage.Message {
		t.Helper()
		message := dnsmessage.Message{Header: dnsmessage.Header{ID: 17}, Questions: []dnsmessage.Question{
			{Name: dnsmessage.MustNewName(name), Type: typ, Class: dnsmessage.ClassINET},
		}}
		raw, err := message.Pack()
		if err != nil {
			t.Fatal(err)
		}
		var got dnsmessage.Message
		if err := got.Unpack(dns.answer(raw, source, source.Addr().Next(), false, nil)); err != nil || !got.Response || got.ID != 17 {
			t.Fatalf("invalid reply: %v %v", got, err)
		}
		return got
	}
	got := query("API.production.dockwell.internal.", dnsmessage.TypeA, from)
	if got.RCode != dnsmessage.RCodeSuccess || len(got.Answers) != 2 || got.Answers[0].Header.TTL != uint32(fleet.DNSTTL/time.Second) {
		t.Fatalf("wanted two short-lived IPv4 answers: %v", got)
	}
	for _, got := range []dnsmessage.Message{
		query(service, dnsmessage.TypeA, other), query(service, dnsmessage.TypeAAAA, other),
		query("unknown.production.dockwell.internal.", dnsmessage.TypeA, from),
	} {
		if got.RCode != dnsmessage.RCodeNameError || len(got.Answers) != 0 {
			t.Fatalf("a name outside the caller's scope was visible: %v", got)
		}
	}
	if got := query(service, dnsmessage.TypeAAAA, from); got.RCode != dnsmessage.RCodeSuccess || len(got.Answers) != 0 {
		t.Fatalf("wanted NODATA for an authorized IPv4-only name: %v", got)
	}
	down := map[string]bool{"remote": true}
	dns.reach.Store(&down)
	if got := query(service, dnsmessage.TypeA, from); len(got.Answers) != 1 || got.Answers[0].Body.(*dnsmessage.AResource).A != [4]byte{10, 112, 0, 9} {
		t.Fatalf("expected only the reachable replica in the cached view: %v", got)
	}
	dns.install(nil)
	if got := query(service, dnsmessage.TypeA, from); got.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("a withdrawn address was served: %v", got)
	}
}

func TestDNSOverloadIsContainedToTheSourceBridge(t *testing.T) {
	ctx := t.Context()
	lc := net.ListenConfig{}
	listen := func(ip string) net.PacketConn {
		t.Helper()
		conn, err := lc.ListenPacket(ctx, "udp4", ip+":0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = conn.Close() })
		return conn
	}
	upstream := listen("127.0.0.3")
	ups := []netip.AddrPort{upstream.LocalAddr().(*net.UDPAddr).AddrPort()}
	dns := &meshDNS{}
	dns.upstreams.Store(&ups)
	a, b := netip.MustParsePrefix("127.0.0.0/26"), netip.MustParsePrefix("127.0.0.64/26")
	one, two := listen("127.0.0.2"), listen("127.0.0.66")
	go dns.serveUDP(ctx, one, a)
	go dns.serveUDP(ctx, two, b)
	const private = "api.production.dockwell.internal."
	dns.install([]*agentv1.MeshDNSRecord{{Name: strings.TrimSuffix(private, "."), Address: "10.112.0.7", Sources: []string{b.String()}}})

	query := func(name string, id uint16) []byte {
		t.Helper()
		msg := dnsmessage.Message{Header: dnsmessage.Header{ID: id}, Questions: []dnsmessage.Question{
			{Name: dnsmessage.MustNewName(name), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
		}}
		raw, err := msg.Pack()
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	send := func(client net.PacketConn, target net.Addr, payload []byte) {
		t.Helper()
		if _, err := client.WriteTo(payload, target); err != nil {
			t.Fatal(err)
		}
	}
	read := func(client net.PacketConn) dnsmessage.Message {
		t.Helper()
		_ = client.SetReadDeadline(time.Now().Add(3 * time.Second))
		var data [512]byte
		n, _, err := client.ReadFrom(data[:])
		if err != nil {
			t.Fatal(err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(data[:n]); err != nil {
			t.Fatal(err)
		}
		return msg
	}

	noisy, quiet := listen("127.0.0.4"), listen("127.0.0.67")
	// Fill A's workers with provider-private queries. Wait for the upstream
	// to receive them, then withhold its answers until the assertions finish.
	_ = upstream.SetReadDeadline(time.Now().Add(3 * time.Second))
	providers := []string{"metadata.google.internal.", "host.ec2.internal."}
	for i := range dnsWorkers {
		send(noisy, one.LocalAddr(), query(providers[i%len(providers)], 1))
	}
	seen := map[string]bool{}
	for range dnsWorkers {
		var data [512]byte
		n, _, err := upstream.ReadFrom(data[:])
		var msg dnsmessage.Message
		if err != nil || msg.Unpack(data[:n]) != nil || len(msg.Questions) != 1 {
			t.Fatalf("the provider-private query didn't reach the ordinary upstream: %v", err)
		}
		seen[msg.Questions[0].Name.String()] = true
	}
	for _, name := range providers {
		if !seen[name] {
			t.Fatalf("%s did not reach the ordinary upstream", name)
		}
	}
	send(noisy, one.LocalAddr(), query("host.ec2.internal.", 9))
	if got := read(noisy); got.ID != 9 || got.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("an overloaded bridge should answer SERVFAIL: %v", got)
	}
	send(quiet, two.LocalAddr(), query(private, 10))
	if got := read(quiet); got.ID != 10 || got.RCode != dnsmessage.RCodeSuccess || len(got.Answers) != 1 {
		t.Fatalf("another bridge lost its answer under load: %v", got)
	}
}

func TestBridgeDNSRulesMatchOnlyTheCallingGateway(t *testing.T) {
	n := network{bridge: "br-example", subnet: netip.MustParsePrefix("10.112.0.0/26")}
	script := dnsNAT([]network{n}, map[network]bool{n: true}, []netip.Addr{netip.MustParseAddr("127.0.0.53")})
	alias, fallback := fleet.DNSAddress(n.subnet, 0), fleet.DNSAddress(n.subnet, 1)
	for _, proto := range []string{"udp", "tcp"} {
		rule := fmt.Sprintf("iifname \"br-example\" ip saddr 10.112.0.0/26 ip daddr %s %s dport 53 dnat to 10.112.0.1:1053", alias, proto)
		if !strings.Contains(script, rule) {
			t.Fatalf("the rule can misdirect host or other-bridge DNS: %s", script)
		}
		rule = fmt.Sprintf("iifname \"br-example\" ip saddr 10.112.0.0/26 ip daddr %s %s dport 53 dnat to 127.0.0.53:53", fallback, proto)
		if !strings.Contains(script, rule) || strings.Contains(script, fmt.Sprintf("ip daddr 10.112.0.1 %s dport 53 dnat", proto)) {
			t.Fatalf("loopback fallback could intercept explicit gateway DNS: %s", script)
		}
	}
	want := []string{alias.String(), fallback.String(), "192.0.2.53"}
	ups := dnsUpstreams(nil, []byte("nameserver 127.0.0.53\nnameserver 192.0.2.53\n"))
	if got := dnsContainerServers(n.subnet, ups, true); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("upstreams %v, want %v", got, want)
	}
	fallbacks := fallbackUpstreams(ups, []byte("nameserver 192.0.2.54\n"))
	want = []string{alias.String(), "192.0.2.54", fallback.String()}
	if got := dnsContainerServers(n.subnet, fallbacks, true); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("systemd outage fallbacks %v, want %v", got, want)
	}
}

func TestDNSWorkerDiscardsStaleRepliesFromTheHostLoopback(t *testing.T) {
	ctx := t.Context()
	upstreams := dnsUpstreams(nil, []byte("nameserver 127.0.0.53\n"))
	if len(upstreams) != 1 || upstreams[0].String() != "127.0.0.53:53" {
		t.Fatalf("lost the host stub: %v", upstreams)
	}
	lc := net.ListenConfig{}
	upstream, err := lc.ListenPacket(ctx, "udp4", "127.0.0.53:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	upstreams[0] = upstream.LocalAddr().(*net.UDPAddr).AddrPort()
	dns := &meshDNS{}
	dns.upstreams.Store(&upstreams)
	const queries = 24
	done := make(chan error, 1)
	go func() {
		var raw [512]byte
		for i := range queries {
			n, from, err := upstream.ReadFrom(raw[:])
			if err != nil {
				done <- err
				return
			}
			var q dnsmessage.Message
			if err := q.Unpack(raw[:n]); err != nil {
				done <- err
				return
			}
			q.Response = true
			answer, _ := q.Pack()
			if i == 1 {
				q.Questions[0].Name = dnsmessage.MustNewName("different.example.")
				wrong, _ := q.Pack()
				_, _ = upstream.WriteTo(wrong, from)
			}
			if _, err := upstream.WriteTo(answer, from); err != nil {
				done <- err
				return
			}
			if i == 0 {
				_, _ = upstream.WriteTo(answer, from)
			}
		}
		done <- nil
	}()
	worker := &dnsUDP{}
	defer worker.close()
	for i := range queries {
		question := dnsmessage.Question{Name: dnsmessage.MustNewName(fmt.Sprintf("q%d.example.", i)), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
		q := dnsmessage.Message{Header: dnsmessage.Header{ID: 17}, Questions: []dnsmessage.Question{question}}
		raw, err := q.Pack()
		if err != nil {
			t.Fatal(err)
		}
		if reply := dns.forward(ctx, raw, q, worker); !dnsReplyMatches(reply, q.ID, question) {
			t.Fatalf("query %d lost its answer after a stale datagram", i)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}

	// The same resolver must stop receiving queries, including on a reused
	// socket, if a new policy makes it another server's mesh address.
	netguard.RefuseMesh(netip.Prefix{}, netip.PrefixFrom(upstreams[0].Addr(), 32))
	t.Cleanup(func() { netguard.RefuseMesh(netip.Prefix{}) })
	q := dnsmessage.Message{Questions: []dnsmessage.Question{
		{Name: dnsmessage.MustNewName("blocked.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET},
	}}
	raw, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	dns.forward(ctx, raw, q, worker)
	if err := upstream.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := upstream.ReadFrom(make([]byte, 512)); !os.IsTimeout(err) {
		t.Fatalf("unexpected read from a blocked upstream: %v", err)
	}
}

func TestDNSWithNoHostNameservers(t *testing.T) {
	ups := dnsUpstreams(nil, []byte("# no nameserver\n"))
	m := &Manager{running: true}
	m.dns.upstreams.Store(&ups)
	if len(ups) != 0 || !strings.Contains(m.dnsStatus(), "no host nameservers") {
		t.Fatalf("upstreams %v, status %q", ups, m.dnsStatus())
	}
	q := dnsmessage.Message{Questions: []dnsmessage.Question{{Name: dnsmessage.MustNewName("something.example."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}}}
	raw, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	var got dnsmessage.Message
	answer := m.dns.answer(raw, netip.Prefix{}, netip.Addr{}, false, func(q dnsmessage.Message) []byte { return m.dns.forward(t.Context(), raw, q, nil) })
	if err := got.Unpack(answer); err != nil || got.RCode != dnsmessage.RCodeServerFailure {
		t.Fatalf("wanted SERVFAIL: %v %v", got, err)
	}
}
