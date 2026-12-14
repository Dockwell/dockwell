// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func TestNameserversMatchAndProviderSelection(t *testing.T) {
	t.Parallel()
	cfNS := []string{"Ada.NS.Cloudflare.com.", "bob.ns.cloudflare.com."}
	hzNS := HetznerDefaultNameservers

	if !NameserversMatch([]string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"}, cfNS) {
		t.Fatal("expected exact Cloudflare NS match")
	}
	// Two of three Hetzner nameservers still match (some registrars cap NS count at 2).
	if !NameserversMatch([]string{"hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"}, hzNS) {
		t.Fatal("expected 2-of-3 Hetzner NS match")
	}
	// Mixed Cloudflare + Hetzner delegation must NOT match either provider.
	mixed := []string{"ada.ns.cloudflare.com", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"}
	if NameserversMatch(mixed, cfNS) || NameserversMatch(mixed, hzNS) {
		t.Fatal("mixed nameservers must match neither provider")
	}
	// Single NS for a 2+ NS provider must NOT match.
	if NameserversMatch([]string{"hydrogen.ns.hetzner.com"}, hzNS) {
		t.Fatal("single NS must not match a 3-NS provider")
	}

	candidates := []ProviderZoneCandidate{
		{Provider: "cf", Kind: "cloudflare", Zone: "example.com", ZoneID: "z-cf", Nameservers: NormalizeNameservers(cfNS)},
		{Provider: "hz", Kind: "hetzner", Zone: "example.com", ZoneID: "z-hz", Nameservers: NormalizeNameservers(hzNS)},
	}
	agreed := func(ns []string) DelegationResult {
		return DelegationResult{
			Zone: "example.com", State: DelegationAgreed, Nameservers: ns,
			ParentState: DelegationAgreed, ParentNameservers: ns,
		}
	}

	// Cloudflare delegation picks cf uniquely.
	got, ok := MatchDelegatedProvider(agreed(NormalizeNameservers(cfNS)), candidates)
	if !ok || got.Provider != "cf" {
		t.Fatalf("MatchDelegatedProvider(cf) = (%+v, %v), want cf", got, ok)
	}

	// Hetzner delegation picks hz uniquely.
	got, ok = MatchDelegatedProvider(agreed(NormalizeNameservers(hzNS)), candidates)
	if !ok || got.Provider != "hz" {
		t.Fatalf("MatchDelegatedProvider(hz) = (%+v, %v), want hz", got, ok)
	}

	// Split or unavailable delegation cannot tell.
	if _, ok := MatchDelegatedProvider(DelegationResult{Zone: "example.com", State: DelegationSplit}, candidates); ok {
		t.Fatal("split delegation must not pick a provider")
	}
	if _, ok := MatchDelegatedProvider(DelegationResult{Zone: "example.com", State: DelegationUnavailable}, candidates); ok {
		t.Fatal("unavailable delegation must not pick a provider")
	}
	mismatch := agreed(NormalizeNameservers(cfNS))
	mismatch.ParentNameservers = hzNS
	if _, ok := MatchDelegatedProvider(mismatch, candidates); ok {
		t.Fatal("parent and child point to different providers")
	}

	// Third-party delegation matches zero candidates ("can't tell").
	if _, ok := MatchDelegatedProvider(agreed([]string{"ns1.other.example", "ns2.other.example"}), candidates); ok {
		t.Fatal("unrelated delegation must not pick a provider")
	}

	// Two Hetzner projects sharing fixed Hetzner nameservers tie ("can't tell").
	twoHetzner := []ProviderZoneCandidate{
		{Provider: "hz-a", Kind: "hetzner", Zone: "example.com", ZoneID: "1001", Nameservers: NormalizeNameservers(hzNS)},
		{Provider: "hz-b", Kind: "hetzner", Zone: "example.com", ZoneID: "2002", Nameservers: NormalizeNameservers(hzNS)},
	}
	if _, ok := MatchDelegatedProvider(agreed(NormalizeNameservers(hzNS)), twoHetzner); ok {
		t.Fatal("two Hetzner projects sharing fixed NS must remain ambiguous")
	}

	// Two Cloudflare accounts with distinct zone nameservers ARE distinguished.
	twoCF := []ProviderZoneCandidate{
		{Provider: "cf-a", Kind: "cloudflare", Zone: "example.com", ZoneID: "z-a", Nameservers: []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"}},
		{Provider: "cf-b", Kind: "cloudflare", Zone: "example.com", ZoneID: "z-b", Nameservers: []string{"carl.ns.cloudflare.com", "dana.ns.cloudflare.com"}},
	}
	got, ok = MatchDelegatedProvider(agreed([]string{"carl.ns.cloudflare.com", "dana.ns.cloudflare.com"}), twoCF)
	if !ok || got.Provider != "cf-b" {
		t.Fatalf("MatchDelegatedProvider(two CF accounts) = (%+v, %v), want cf-b", got, ok)
	}
}

func startLoopbackDNS(t *testing.T, handler func(q dnsmessage.Message, tcp bool) dnsmessage.Message) string {
	t.Helper()
	var (
		udpConn net.PacketConn
		tcpLn   net.Listener
		addr    string
		err     error
	)
	for range 32 {
		udpConn, err = net.ListenPacket("udp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr = udpConn.LocalAddr().String()
		tcpLn, err = net.Listen("tcp", addr)
		if err == nil {
			break
		}
		_ = udpConn.Close()
		udpConn = nil
	}
	if err != nil {
		t.Fatalf("bind loopback UDP+TCP pair: %v", err)
	}
	t.Cleanup(func() {
		_ = udpConn.Close()
		_ = tcpLn.Close()
	})
	go func() {
		buf := make([]byte, 4096)
		for {
			n, peer, err := udpConn.ReadFrom(buf)
			if err != nil {
				return
			}
			var q dnsmessage.Message
			if err := q.Unpack(buf[:n]); err != nil {
				continue
			}
			resp := handler(q, false)
			resp.ID = q.ID
			resp.Response = true
			resp.Questions = q.Questions
			if raw, err := resp.Pack(); err == nil {
				_, _ = udpConn.WriteTo(raw, peer)
			}
		}
	}()
	go func() {
		for {
			conn, err := tcpLn.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				var lb [2]byte
				if _, err := io.ReadFull(c, lb[:]); err != nil {
					return
				}
				size := binary.BigEndian.Uint16(lb[:])
				buf := make([]byte, size)
				if _, err := io.ReadFull(c, buf); err != nil {
					return
				}
				var q dnsmessage.Message
				if err := q.Unpack(buf); err != nil {
					return
				}
				resp := handler(q, true)
				resp.ID = q.ID
				resp.Response = true
				resp.Questions = q.Questions
				if raw, err := resp.Pack(); err == nil {
					framed := make([]byte, 2+len(raw))
					binary.BigEndian.PutUint16(framed[:2], uint16(len(raw)))
					copy(framed[2:], raw)
					_, _ = c.Write(framed)
				}
			}(conn)
		}
	}()
	return addr
}

func nsReply(hosts ...string) dnsmessage.Message {
	z := dnsmessage.MustNewName("example.com.")
	var answers []dnsmessage.Resource
	for _, h := range hosts {
		answers = append(answers, dnsmessage.Resource{
			Header: dnsmessage.ResourceHeader{Name: z, Type: dnsmessage.TypeNS, Class: dnsmessage.ClassINET, TTL: 300},
			Body:   &dnsmessage.NSResource{NS: dnsmessage.MustNewName(strings.TrimRight(h, ".") + ".")},
		})
	}
	return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess}, Answers: answers}
}

func TestPublicDelegationReaderWireProtocolAndGuard(t *testing.T) {
	t.Parallel()
	// Test-mode guard must refuse dialing external resolvers like 1.1.1.1:53.
	pub := &PublicDelegationReader{QueryTimeout: 200 * time.Millisecond, OverallTimeout: 500 * time.Millisecond}
	res, err := pub.Delegation(t.Context(), "example.com")
	if err != nil {
		t.Fatalf("Delegation(external in test) unexpected error: %v", err)
	}
	if res.State != DelegationUnavailable || !strings.Contains(res.Detail, "non-loopback") {
		t.Fatalf("Delegation(external in test) = %+v, want unavailable mentioning non-loopback", res)
	}

	// Two loopback resolvers agree (one truncates UDP to force TCP fallback),
	// third returns SERVFAIL -> 2-of-3 quorum succeeds.
	r1 := startLoopbackDNS(t, func(q dnsmessage.Message, tcp bool) dnsmessage.Message {
		if !tcp {
			return dnsmessage.Message{Header: dnsmessage.Header{Truncated: true, RCode: dnsmessage.RCodeSuccess}}
		}
		return nsReply("hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com", "helium.ns.hetzner.de")
	})
	r2 := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		return nsReply("helium.ns.hetzner.de", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com")
	})
	r3 := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeServerFailure}}
	})
	reader := &PublicDelegationReader{
		Resolvers:      []string{r1, r2, r3},
		QueryTimeout:   time.Second,
		OverallTimeout: 2 * time.Second,
	}
	got, err := reader.Delegation(t.Context(), "example.com")
	if err != nil {
		t.Fatalf("Delegation(quorum): %v", err)
	}
	if got.State != DelegationAgreed || !slices.Equal(got.Nameservers, HetznerDefaultNameservers) {
		t.Fatalf("Delegation(quorum) = %+v, want agreed %v", got, HetznerDefaultNameservers)
	}

	// Split disagreement when third resolver answers Cloudflare NS.
	rSplit := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		return nsReply("ada.ns.cloudflare.com", "bob.ns.cloudflare.com")
	})
	splitReader := &PublicDelegationReader{
		Resolvers:      []string{r1, r2, rSplit},
		QueryTimeout:   time.Second,
		OverallTimeout: 2 * time.Second,
	}
	gotSplit, err := splitReader.Delegation(t.Context(), "example.com")
	if err != nil {
		t.Fatalf("Delegation(split): %v", err)
	}
	if gotSplit.State != DelegationSplit {
		t.Fatalf("Delegation(split) = %+v, want split", gotSplit)
	}
	wantSeen := NormalizeNameservers(append(slices.Clone(HetznerDefaultNameservers), "ada.ns.cloudflare.com", "bob.ns.cloudflare.com"))
	if !slices.Equal(gotSplit.SeenNameservers, wantSeen) {
		t.Fatalf("Delegation(split) saw %v, want %v", gotSplit.SeenNameservers, wantSeen)
	}

	// Direct authoritative lookup verifies RD=0, AA=1, A and AAAA parsing.
	authAddr := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		if q.RecursionDesired {
			t.Errorf("AuthoritativeLookup sent RD=1, want RD=0")
		}
		q0 := q.Questions[0]
		switch q0.Type {
		case dnsmessage.TypeA:
			return dnsmessage.Message{
				Header: dnsmessage.Header{Authoritative: true, RCode: dnsmessage.RCodeSuccess},
				Answers: []dnsmessage.Resource{
					{
						Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
						Body:   &dnsmessage.AResource{A: netip.MustParseAddr("203.0.113.10").As4()},
					},
					{
						Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
						Body:   &dnsmessage.AResource{A: netip.MustParseAddr("198.51.100.20").As4()},
					},
				},
			}
		case dnsmessage.TypeAAAA:
			return dnsmessage.Message{
				Header: dnsmessage.Header{Authoritative: true, RCode: dnsmessage.RCodeSuccess},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AAAAResource{AAAA: netip.MustParseAddr("2001:db8::10").As16()},
				}},
			}
		default:
			return dnsmessage.Message{Header: dnsmessage.Header{Authoritative: true, RCode: dnsmessage.RCodeNameError}}
		}
	})
	authReader := &PublicDelegationReader{
		QueryTimeout:   time.Second,
		OverallTimeout: 2 * time.Second,
		ResolveNS: func(_ context.Context, _ string) ([]string, error) {
			return []string{authAddr}, nil
		},
	}
	ansA, err := authReader.AuthoritativeLookup(t.Context(), "hydrogen.ns.hetzner.com", "app.example.com", "A")
	if err != nil || !ansA.Authoritative || ansA.RCode != 0 || !slices.Equal(ansA.Addresses, []string{"198.51.100.20", "203.0.113.10"}) {
		t.Fatalf("AuthoritativeLookup(A) = (%+v, %v)", ansA, err)
	}
	ansAAAA, err := authReader.AuthoritativeLookup(t.Context(), "hydrogen.ns.hetzner.com", "app.example.com", "AAAA")
	if err != nil || !ansAAAA.Authoritative || ansAAAA.RCode != 0 || !slices.Equal(ansAAAA.Addresses, []string{"2001:db8::10"}) {
		t.Fatalf("AuthoritativeLookup(AAAA) = (%+v, %v)", ansAAAA, err)
	}
}

func TestHTTPAndOffDelegationReaders(t *testing.T) {
	t.Parallel()
	off := OffDelegationReader{}
	res, err := off.Delegation(t.Context(), "example.com")
	if err != nil || res.State != DelegationUnavailable {
		t.Fatalf("OffDelegationReader.Delegation = (%+v, %v)", res, err)
	}
	if _, err := off.AuthoritativeLookup(t.Context(), "hydrogen.ns.hetzner.com", "app.example.com", "A"); err == nil {
		t.Fatal("OffDelegationReader.AuthoritativeLookup unexpectedly succeeded")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/delegation":
			_ = json.NewEncoder(w).Encode(DelegationResult{
				Zone:        r.URL.Query().Get("zone"),
				State:       DelegationAgreed,
				Nameservers: []string{"Hydrogen.NS.Hetzner.com.", "oxygen.ns.hetzner.com", "helium.ns.hetzner.de"},
			})
		case "/authoritative":
			_ = json.NewEncoder(w).Encode(AuthoritativeAnswer{
				Nameserver:    r.URL.Query().Get("ns"),
				Name:          r.URL.Query().Get("name"),
				Type:          r.URL.Query().Get("type"),
				Authoritative: true,
				RCode:         0,
				Addresses:     []string{"203.0.113.10"},
			})
		case "/dnskey":
			_ = json.NewEncoder(w).Encode(map[string]bool{"present": r.URL.Query().Get("zone") == "signed.example", "known": r.URL.Query().Get("zone") != "unknown.example"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	hr := &HTTPDelegationReader{Base: srv.URL, Client: srv.Client()}
	got, err := hr.Delegation(t.Context(), "example.com")
	if err != nil || got.State != DelegationAgreed || !slices.Equal(got.Nameservers, HetznerDefaultNameservers) {
		t.Fatalf("HTTPDelegationReader.Delegation = (%+v, %v)", got, err)
	}
	ans, err := hr.AuthoritativeLookup(t.Context(), "hydrogen.ns.hetzner.com", "app.example.com", "A")
	if err != nil || !ans.Authoritative || !slices.Equal(ans.Addresses, []string{"203.0.113.10"}) {
		t.Fatalf("HTTPDelegationReader.AuthoritativeLookup = (%+v, %v)", ans, err)
	}
	for zone, want := range map[string]bool{"example.com": false, "signed.example": true} {
		if present, err := hr.ZoneDNSKEY(t.Context(), nil, zone); err != nil || present != want {
			t.Fatalf("HTTPDelegationReader.ZoneDNSKEY(%s) = (%v, %v), want %v", zone, present, err, want)
		}
	}
	if _, err := hr.ZoneDNSKEY(t.Context(), nil, "unknown.example"); !errors.Is(err, ErrDNSKEYUnknown) {
		t.Fatalf("an unknown stand-in answer must stay unknown: %v", err)
	}
}

func TestPublicDelegationParentReferralTTLsDSAndReasons(t *testing.T) {
	t.Parallel()

	// Parent referral returns Hetzner NS with TTL 172800 in Authorities (RD=0).
	parentAddr := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		if q.RecursionDesired {
			t.Errorf("parent referral query sent RD=1, want RD=0")
		}
		q0 := q.Questions[0]
		if q0.Type == dnsTypeDS {
			return dnsmessage.Message{
				Header: dnsmessage.Header{Authoritative: true},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsTypeDS, Class: dnsmessage.ClassINET, TTL: 3600},
					Body:   &dnsmessage.UnknownResource{Type: dnsTypeDS, Data: []byte{0x12, 0x34, 0x0d, 0x02, 0xaa, 0xbb}},
				}},
			}
		}
		var auth []dnsmessage.Resource
		for _, ns := range []string{"helium.ns.hetzner.de", "hydrogen.ns.hetzner.com", "oxygen.ns.hetzner.com"} {
			auth = append(auth, dnsmessage.Resource{
				Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeNS, Class: dnsmessage.ClassINET, TTL: 172800},
				Body:   &dnsmessage.NSResource{NS: dnsmessage.MustNewName(ns + ".")},
			})
		}
		return dnsmessage.Message{
			Header:      dnsmessage.Header{RCode: dnsmessage.RCodeSuccess},
			Authorities: auth,
		}
	})

	// Recursive resolvers agree on Cloudflare NS. Their DS answers can lag the parent.
	makeRec := func(withDS bool) string {
		return startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
			q0 := q.Questions[0]
			switch q0.Type {
			case dnsmessage.TypeNS:
				return nsReply("ada.ns.cloudflare.com", "bob.ns.cloudflare.com")
			case dnsTypeDS:
				if !withDS {
					return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess}}
				}
				return dnsmessage.Message{
					Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess},
					Answers: []dnsmessage.Resource{{
						Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsTypeDS, Class: dnsmessage.ClassINET, TTL: 3600},
						Body:   &dnsmessage.UnknownResource{Type: dnsTypeDS, Data: []byte{0x12, 0x34, 0x0d, 0x02, 0xaa, 0xbb}},
					}},
				}
			default:
				return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess}}
			}
		})
	}
	r1 := makeRec(false)
	r2 := makeRec(false)
	reader := &PublicDelegationReader{
		Resolvers:      []string{r1, r2},
		QueryTimeout:   time.Second,
		OverallTimeout: 2 * time.Second,
		ParentServers: func(_ context.Context, _ string) ([]string, error) {
			return []string{parentAddr}, nil
		},
	}
	got, err := reader.Delegation(t.Context(), "example.com")
	if err != nil {
		t.Fatalf("Delegation: %v", err)
	}
	if got.State != DelegationAgreed || !slices.Equal(got.Nameservers, []string{"ada.ns.cloudflare.com", "bob.ns.cloudflare.com"}) {
		t.Fatalf("child NS = %+v", got)
	}
	if got.ParentState != DelegationAgreed || !slices.Equal(got.ParentNameservers, HetznerDefaultNameservers) || got.ParentTTL != 172800 {
		t.Fatalf("parent referral = %+v, want Hetzner NS with TTL 172800", got)
	}
	if !got.DSPresent || got.DSUnchecked || got.DSTTL != 3600 || got.ParentDSTTL != 3600 {
		t.Fatalf("expected a confirmed DS at the parent: %+v", got)
	}
	childAddr := startLoopbackDNS(t, func(_ dnsmessage.Message, _ bool) dnsmessage.Message {
		msg := nsReply("helium.ns.hetzner.de", "hydrogen.ns.hetzner.com")
		msg.Authoritative = true
		return msg
	})
	reader.ParentServers = func(context.Context, string) ([]string, error) { return []string{childAddr}, nil }
	got, err = reader.Delegation(t.Context(), "example.com")
	if err != nil || got.ParentState != DelegationUnavailable || !got.DSUnchecked {
		t.Fatalf("child apex reply counted as a parent referral: %+v, %v", got, err)
	}

	// ZoneNSAndSOATTL reads direct apex NS and SOA TTLs (RD=0) and takes the max.
	zoneNSAddr := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		if q.RecursionDesired {
			t.Errorf("ZoneNSAndSOATTL sent RD=1, want RD=0")
		}
		q0 := q.Questions[0]
		switch q0.Type {
		case dnsmessage.TypeNS:
			return dnsmessage.Message{
				Header: dnsmessage.Header{Authoritative: true, RCode: dnsmessage.RCodeSuccess},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeNS, Class: dnsmessage.ClassINET, TTL: 86400},
					Body:   &dnsmessage.NSResource{NS: dnsmessage.MustNewName("ada.ns.cloudflare.com.")},
				}},
			}
		case dnsmessage.TypeSOA:
			return dnsmessage.Message{
				Header: dnsmessage.Header{Authoritative: true, RCode: dnsmessage.RCodeSuccess},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeSOA, Class: dnsmessage.ClassINET, TTL: 3600},
					Body: &dnsmessage.SOAResource{
						NS:     dnsmessage.MustNewName("ada.ns.cloudflare.com."),
						MBox:   dnsmessage.MustNewName("dns.cloudflare.com."),
						MinTTL: 1800,
					},
				}},
			}
		default:
			return dnsmessage.Message{Header: dnsmessage.Header{Authoritative: true, RCode: dnsmessage.RCodeSuccess}}
		}
	})
	ttlReader := &PublicDelegationReader{
		QueryTimeout:   time.Second,
		OverallTimeout: 2 * time.Second,
		ResolveNS:      func(_ context.Context, _ string) ([]string, error) { return []string{zoneNSAddr}, nil },
	}
	ttl, err := ttlReader.ZoneNSAndSOATTL(t.Context(), []string{"ada.ns.cloudflare.com"}, "example.com")
	if err != nil || ttl != 86400 {
		t.Fatalf("ZoneNSAndSOATTL = (%d, %v), want 86400", ttl, err)
	}

	// Unavailable reason classification: SERVFAIL, NXDOMAIN, NO_NS.
	for _, tc := range []struct {
		name   string
		rcode  dnsmessage.RCode
		reason string
	}{
		{"servfail", dnsmessage.RCodeServerFailure, DelegationReasonServFail},
		{"nxdomain", dnsmessage.RCodeNameError, DelegationReasonNXDomain},
		{"no_ns", dnsmessage.RCodeSuccess, DelegationReasonNoNS},
	} {
		srv := startLoopbackDNS(t, func(_ dnsmessage.Message, _ bool) dnsmessage.Message {
			return dnsmessage.Message{Header: dnsmessage.Header{RCode: tc.rcode}}
		})
		r := &PublicDelegationReader{
			Resolvers:      []string{srv, srv},
			QueryTimeout:   time.Second,
			OverallTimeout: 2 * time.Second,
			ParentServers:  func(_ context.Context, _ string) ([]string, error) { return nil, nil },
		}
		res, err := r.Delegation(t.Context(), "example.com")
		if err != nil || res.State != DelegationUnavailable || res.Reason != tc.reason {
			t.Errorf("%s: Delegation = (%+v, %v), want unavailable/%s", tc.name, res, err, tc.reason)
		}
	}
}

// Q2: a zone counts as unsigned only when every authoritative nameserver
// answers without a DNSKEY. A signed or unreadable nameserver is not unsigned.
func TestPublicDelegationReaderZoneDNSKEY(t *testing.T) {
	t.Parallel()
	serve := func(signed bool, rcode dnsmessage.RCode) string {
		return startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
			if q.RecursionDesired {
				t.Errorf("ZoneDNSKEY sent RD=1, want RD=0")
			}
			q0 := q.Questions[0]
			msg := dnsmessage.Message{Header: dnsmessage.Header{Authoritative: true, RCode: rcode}}
			if signed && q0.Type == dnsTypeDNSKEY {
				msg.Answers = []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsTypeDNSKEY, Class: dnsmessage.ClassINET, TTL: 3600},
					Body:   &dnsmessage.UnknownResource{Type: dnsTypeDNSKEY, Data: []byte{0x01, 0x01, 0x03, 0x0d, 0xaa}},
				}}
			}
			return msg
		})
	}
	unsigned, signed, failing := serve(false, dnsmessage.RCodeSuccess), serve(true, dnsmessage.RCodeSuccess), serve(false, dnsmessage.RCodeServerFailure)
	reader := func(byName map[string]string) *PublicDelegationReader {
		return &PublicDelegationReader{
			QueryTimeout: time.Second, OverallTimeout: 2 * time.Second,
			ResolveNS: func(_ context.Context, ns string) ([]string, error) {
				if addr, ok := byName[ns]; ok {
					return []string{addr}, nil
				}
				return nil, errors.New("no address")
			},
		}
	}
	for _, tc := range []struct {
		name    string
		servers map[string]string
		present bool
		unknown bool
	}{
		{"unsigned at every nameserver", map[string]string{"a.ns.example": unsigned, "b.ns.example": unsigned}, false, false},
		{"one nameserver signs", map[string]string{"a.ns.example": unsigned, "b.ns.example": signed}, true, false},
		{"one nameserver fails", map[string]string{"a.ns.example": unsigned, "b.ns.example": failing}, false, true},
		{"one nameserver unresolvable", map[string]string{"a.ns.example": unsigned}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			present, err := reader(tc.servers).ZoneDNSKEY(t.Context(), []string{"a.ns.example", "b.ns.example"}, "example.com")
			if present != tc.present || errors.Is(err, ErrDNSKEYUnknown) != tc.unknown {
				t.Fatalf("ZoneDNSKEY = (%v, %v), want present %v, unknown %v", present, err, tc.present, tc.unknown)
			}
		})
	}
	if _, err := reader(nil).ZoneDNSKEY(t.Context(), nil, "example.com"); !errors.Is(err, ErrDNSKEYUnknown) {
		t.Fatalf("no nameservers should be unknown: %v", err)
	}
	if _, err := (OffDelegationReader{}).ZoneDNSKEY(t.Context(), nil, "example.com"); !errors.Is(err, ErrDNSKEYUnknown) {
		t.Fatalf("the off reader must treat DNSKEY as unknown: %v", err)
	}
}

// N7: resolving an authoritative nameserver's host queries resolvers in parallel
// so one dead resolver doesn't burn the budget, caches each host once per check
// under WithNameserverCache, and wraps failures in ErrNameserverUnresolved.
func TestResolveNameserverFallsBackCachesAndReportsUnresolved(t *testing.T) {
	t.Parallel()
	// Resolver 1 drops every UDP packet; resolver 2 answers immediately.
	deadPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = deadPC.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			if _, _, rerr := deadPC.ReadFrom(buf); rerr != nil {
				return
			}
		}
	}()

	var hits atomic.Int32
	good := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		q0 := q.Questions[0]
		if q0.Type == dnsmessage.TypeA && strings.EqualFold(q0.Name.String(), "ns1.example.net.") {
			hits.Add(1)
			return dnsmessage.Message{
				Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: q0.Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: netip.MustParseAddr("127.0.0.1").As4()},
				}},
			}
		}
		return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeNameError}}
	})

	r := &PublicDelegationReader{
		Resolvers:      []string{deadPC.LocalAddr().String(), good},
		QueryTimeout:   500 * time.Millisecond,
		OverallTimeout: 2 * time.Second,
	}
	ctx := WithNameserverCache(t.Context())
	start := time.Now()
	var wg sync.WaitGroup
	errs := make([]error, 2)
	eps := make([][]string, 2)
	for i := range 2 {
		wg.Go(func() {
			eps[i], errs[i] = r.resolveNameserver(ctx, "ns1.example.net")
		})
	}
	wg.Wait()
	if time.Since(start) >= 400*time.Millisecond {
		t.Fatalf("parallel fallback took %v, expected < 400ms despite dead first resolver", time.Since(start))
	}
	for i := range 2 {
		if errs[i] != nil || !slices.Equal(eps[i], []string{"127.0.0.1:53"}) {
			t.Fatalf("resolve[%d] = (%v, %v), want [127.0.0.1:53]", i, eps[i], errs[i])
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("WithNameserverCache resolved ns1.example.net %d times, want 1", got)
	}

	// All resolvers failing to resolve the nameserver wraps ErrNameserverUnresolved.
	failReader := &PublicDelegationReader{
		Resolvers:      []string{good},
		QueryTimeout:   200 * time.Millisecond,
		OverallTimeout: time.Second,
	}
	if _, aerr := failReader.AuthoritativeLookup(t.Context(), "missing.ns.example.net", "app.example.com", "A"); !errors.Is(aerr, ErrNameserverUnresolved) {
		t.Fatalf("AuthoritativeLookup with unresolvable NS = %v, want ErrNameserverUnresolved", aerr)
	}
}

// V3: LookupPublicAddresses queries public resolvers in parallel for A and AAAA
// (following CNAME chains), returns the union of addresses seen across
// answering resolvers so a still-caching resolver keeps a stale address visible,
// and fails closed when fewer than two resolvers answer.
func TestLookupPublicAddresses(t *testing.T) {
	t.Parallel()
	const domain = "manual-lb.example.com."
	const cnameTarget = "ingress.example.com."

	var r1Stale atomic.Bool
	r1Stale.Store(true)

	serveAddr := func(ip4 [4]byte, ip6 *[16]byte, viaCNAME bool) string {
		return startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
			if len(q.Questions) == 0 {
				return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeFormatError}}
			}
			qn := q.Questions[0]
			if !strings.EqualFold(qn.Name.String(), domain) {
				return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeNameError}}
			}
			var answers []dnsmessage.Resource
			owner := domain
			if viaCNAME {
				answers = append(answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(domain), Type: dnsmessage.TypeCNAME, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.CNAMEResource{CNAME: dnsmessage.MustNewName(cnameTarget)},
				})
				owner = cnameTarget
			}
			switch qn.Type {
			case dnsmessage.TypeA:
				answers = append(answers, dnsmessage.Resource{
					Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(owner), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: ip4},
				})
			case dnsmessage.TypeAAAA:
				if ip6 != nil {
					answers = append(answers, dnsmessage.Resource{
						Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(owner), Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET, TTL: 60},
						Body:   &dnsmessage.AAAAResource{AAAA: *ip6},
					})
				}
			default:
			}
			return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess}, Answers: answers}
		})
	}

	r1 := startLoopbackDNS(t, func(q dnsmessage.Message, _ bool) dnsmessage.Message {
		qn := q.Questions[0]
		if qn.Type == dnsmessage.TypeA {
			ip := [4]byte{198, 51, 100, 20}
			if r1Stale.Load() {
				ip = [4]byte{198, 51, 100, 8}
			}
			return dnsmessage.Message{
				Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess},
				Answers: []dnsmessage.Resource{{
					Header: dnsmessage.ResourceHeader{Name: dnsmessage.MustNewName(domain), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
					Body:   &dnsmessage.AResource{A: ip},
				}},
			}
		}
		return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeSuccess}}
	})
	v6 := netip.MustParseAddr("2001:db8::20").As16()
	r2 := serveAddr([4]byte{198, 51, 100, 20}, &v6, true)
	r3 := startLoopbackDNS(t, func(_ dnsmessage.Message, _ bool) dnsmessage.Message {
		return dnsmessage.Message{Header: dnsmessage.Header{RCode: dnsmessage.RCodeServerFailure}}
	})

	// While r1 still caches 198.51.100.8 and r2 returns CNAME -> 198.51.100.20 + 2001:db8::20
	// (2 of 3 answering), union includes both addresses so the stale entry IP is still seen.
	got, err := LookupPublicAddresses(t.Context(), "manual-lb.example.com", r1, r2, r3)
	if err != nil {
		t.Fatalf("LookupPublicAddresses(stale): %v", err)
	}
	if !slices.Equal(got, []string{"198.51.100.20", "198.51.100.8", "2001:db8::20"}) {
		t.Fatalf("LookupPublicAddresses(stale) = %v, want union with stale 198.51.100.8", got)
	}

	// Once r1 moves to 198.51.100.20, 198.51.100.8 is gone from all answering resolvers.
	r1Stale.Store(false)
	got, err = LookupPublicAddresses(t.Context(), "manual-lb.example.com", r1, r2, r3)
	if err != nil {
		t.Fatalf("LookupPublicAddresses(updated): %v", err)
	}
	if !slices.Equal(got, []string{"198.51.100.20", "2001:db8::20"}) {
		t.Fatalf("LookupPublicAddresses(updated) = %v, want [198.51.100.20 2001:db8::20]", got)
	}

	// Fewer than two answering resolvers fails closed.
	if _, err := LookupPublicAddresses(t.Context(), "manual-lb.example.com", r2, r3, r3); err == nil {
		t.Fatal("LookupPublicAddresses with only 1 answering resolver succeeded, want error")
	}

	// Default non-loopback resolvers are refused under go test / DOCKWELL_TEST=1.
	if _, err := LookupPublicAddresses(t.Context(), "manual-lb.example.com"); err == nil {
		t.Fatal("LookupPublicAddresses with default public resolvers succeeded in test mode, want refusal")
	}
}
