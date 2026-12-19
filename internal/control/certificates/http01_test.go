// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/store"
)

// Only Docker is absent. Caddy reads its real bootstrap and listens on a
// distinct loopback address at the one port Pebble validates.
type testIngress struct {
	caddy.Runtime
	paths caddy.Paths
	t     *testing.T
}

func (r *testIngress) Paths() caddy.Paths { return r.paths }
func (r *testIngress) Status(context.Context) (ingress.Status, error) {
	return ingress.Status{Running: true, Exists: true}, nil
}

func (r *testIngress) Run(_ context.Context, config string) error {
	cmd := exec.Command(os.Getenv("DOCKWELL_TEST_CADDY"), "run", "--config", config, "--resume")
	cmd.Env = append(os.Environ(), "XDG_DATA_HOME="+r.paths.Data, "XDG_CONFIG_HOME="+r.paths.Config, caddy.AdminEnv(r.paths))
	if err := cmd.Start(); err != nil {
		return err
	}
	r.t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return nil
}

func TestFleetHTTP01OnEveryIngressOnRealCaddy(t *testing.T) {
	bins := os.Getenv("DOCKWELL_TEST_PEBBLE")
	if bins == "" || os.Getenv("DOCKWELL_TEST_CADDY") == "" {
		t.Skip("set DOCKWELL_TEST_PEBBLE and DOCKWELL_TEST_CADDY")
	}
	p := startPebble(t, bins)
	port := strconv.Itoa(p.httpPort)
	dns := challtest{mgmt: p.management}
	ips := []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"}
	proxies := map[string]*caddy.Caddy{}
	var servers []*dockwellv1.OwnerDnsServer
	for i, ip := range ips {
		dir, err := os.MkdirTemp("", "dw-acme-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		runtime := &testIngress{t: t, paths: caddy.Paths{Data: filepath.Join(dir, "data"), Config: filepath.Join(dir, "config"), Boot: filepath.Join(dir, "boot"), Run: filepath.Join(dir, "run")}}
		c := &caddy.Caddy{Dir: dir, Runtime: runtime, HTTPPort: p.httpPort, HTTPSPort: freePort(t), HTTPListen: []string{net.JoinHostPort(ip, port)}}
		if i == 2 {
			c.HTTPListen = append(c.HTTPListen, net.JoinHostPort("::1", port))
		}
		if err = c.Start(t.Context(), nil, true); err != nil {
			t.Fatal(err)
		}
		proxies[ip] = c
		servers = append(servers, &dockwellv1.OwnerDnsServer{ServerId: ip, Name: fmt.Sprintf("web-%d", i+1), Addresses: []string{ip}})
	}
	fresh := ips
	ingressCount := 3
	offline, silent := "", ""
	var mu sync.Mutex
	tokens := map[string]string{}
	h := &HTTP01{IPv6: func() bool { return false }}
	h.Fresh = func(_ context.Context, domain string) (*dockwellv1.TrafficOwnerDns, error) {
		return &dockwellv1.TrafficOwnerDns{Servers: servers[:ingressCount], Seen: fresh, CheckedAt: timestamppb.Now()}, nil
	}
	h.Put = func(ctx context.Context, id string, v *agentv1.PutChallengeCall) error {
		if id == offline {
			return errors.New("disconnected")
		}
		if !v.GetRemove() {
			mu.Lock()
			tokens[v.GetToken()] = v.GetDomain()
			mu.Unlock()
			if id == silent {
				return nil
			}
		}
		return proxies[id].PutChallenge(ctx, ingress.Challenge{Domain: v.GetDomain(), Token: v.GetToken(), Answer: v.GetKeyAuthorization(), Expires: v.GetExpiresAt().AsTime(), Remove: v.GetRemove()})
	}
	read := func(ctx context.Context, ip, domain, token string) string {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(ip, port)+"/.well-known/acme-challenge/"+token, http.NoBody)
		if err != nil {
			return ""
		}
		req.Host = domain
		// A connection opened under a prior Caddy config may still be
		// draining. Like the production pre-check, use a new connection.
		req.Close = true
		resp, err := (&http.Client{Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}).Do(req)
		if err != nil {
			return ""
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	var join bool
	overlap := make(chan struct{}, 2)
	h.check = func(ctx context.Context, domain string, ip netip.Addr, v *agentv1.PutChallengeCall) checkResult {
		if ip.Is6() {
			t.Error("pre-checked an unreachable address family")
			return wrongAnswer
		}
		if ip.String() == ips[0] && strings.HasPrefix(domain, "parallel") {
			overlap <- struct{}{}
			deadline := time.Now().Add(20 * time.Second)
			for len(overlap) < 2 {
				if time.Now().After(deadline) || ctx.Err() != nil {
					t.Error("orders did not overlap")
					return wrongAnswer
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if join && ip.String() == ips[0] {
			h.Refresh(ctx, domain, ips[2])
			if !h.Ready(domain, ips[2]) {
				t.Error("join never acknowledged")
			} else if got := read(ctx, ips[2], domain, v.GetToken()); got != v.GetKeyAuthorization() {
				t.Errorf("acknowledged join returned %q instead of its key authorization", got)
			}
		}
		return checkVia(ctx, domain, ip, v, func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		})
	}
	order := func(domain string) error {
		m := newManager(t)
		m.Directory, m.HTTP, m.HTTP01 = p.directory, p.client, h
		if err := dns.post("/add-a", map[string]any{"host": domain + ".", "addresses": slices.Clone(ips[:ingressCount])}); err != nil {
			return err
		}
		w := &want{Names: []string{domain}, OwnerDNS: true}
		got, err := m.orderFor(t.Context(), w, w.Names, nil, nil)
		if err == nil && leafOf([]byte(got.Chain)).VerifyHostname(domain) != nil {
			return errors.New("wrong certificate")
		}
		return err
	}
	must := func(domain string) {
		t.Helper()
		if err := order(domain); err != nil {
			t.Fatal(err)
		}
	}
	must("first.example.com")
	offline = ips[2]
	if err := order("offline.example.com"); waitingOn(err).GetKind() != dockwellv1.CertificateWait_KIND_AGENT_UNREACHABLE || waitingOn(err).GetServer() != "web-3" || !strings.Contains(err.Error(), "web-3 can't be reached") {
		t.Fatalf("offline: %v", err)
	}
	offline, silent = "", ips[2]
	if err := order("silent.example.com"); waitingOn(err).GetKind() != dockwellv1.CertificateWait_KIND_WRONG_ANSWER || waitingOn(err).GetAddress() != ips[2] || !strings.Contains(err.Error(), "check what answers on port 80 on web-3") {
		t.Fatalf("silent: %v", err)
	}
	fresh = ips[:2]
	ingressCount = 2
	must("silent.example.com")
	silent = ""
	join = true
	must("join.example.com")
	join = false
	ingressCount = 3
	servers[2].Addresses = append(servers[2].Addresses, "::1")
	fresh = append(slices.Clone(ips), "::1")
	if err := dns.post("/add-aaaa", map[string]any{"host": "ipv6.example.com.", "addresses": []string{"::1"}}); err != nil {
		t.Fatal(err)
	}
	must("ipv6.example.com")
	fresh = ips
	var wg sync.WaitGroup
	for _, domain := range []string{"parallel1.example.com", "parallel2.example.com"} {
		wg.Go(func() {
			if err := order(domain); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	for token, domain := range tokens {
		for _, ip := range ips {
			if strings.HasPrefix(read(t.Context(), ip, domain, token), token+".") {
				t.Errorf("challenge still served at %s for %s", ip, domain)
			}
		}
	}
}

func TestHTTP01UnknownAddressAndJoin(t *testing.T) {
	const name = "shop.example.com"
	path := &dockwellv1.TrafficOwnerDns{CheckedAt: timestamppb.Now(), Seen: []string{"192.0.2.1", "198.51.100.7"}, Servers: []*dockwellv1.OwnerDnsServer{{ServerId: "a", Addresses: []string{"192.0.2.1"}}}}
	fail := true
	sent := map[string]bool{}
	h := &HTTP01{
		Fresh: func(context.Context, string) (*dockwellv1.TrafficOwnerDns, error) { return path, nil },
		Put: func(_ context.Context, id string, c *agentv1.PutChallengeCall) error {
			if id == "b" && !c.GetRemove() {
				if fail {
					return errors.New("no acknowledgement")
				}
				sent[c.GetToken()] = true
			}
			return nil
		},
		check: func(_ context.Context, _ string, ip netip.Addr, _ *agentv1.PutChallengeCall) checkResult {
			if ip.String() != "192.0.2.1" {
				t.Errorf("dialed %s", ip)
			}
			return checkOK
		},
	}
	cleanup, err := h.present(t.Context(), name, "unknown", "unknown.answer", nil)
	cleanup()
	if waitingOn(err).GetKind() != dockwellv1.CertificateWait_KIND_UNKNOWN_ADDRESS || waitingOn(err).GetAddress() != "198.51.100.7" || !strings.Contains(err.Error(), "198.51.100.7") {
		t.Fatalf("unknown: %v", err)
	}
	path.Seen = path.Seen[:1]
	for _, token := range []string{"one", "two"} {
		clean, err := h.present(t.Context(), name, token, token+".answer", nil)
		t.Cleanup(clean)
		if err != nil {
			t.Fatal(err)
		}
	}
	if h.Ready(name, "b") || len(sent) > 0 {
		t.Fatal("an ordinary read admitted a new server or sent a challenge")
	}
	h.Refresh(t.Context(), name, "b")
	if h.Ready(name, "b") {
		t.Fatal("join before acknowledgement")
	}
	fail = false
	h.Refresh(t.Context(), name, "b")
	if !h.Ready(name, "b") || !sent["one"] || !sent["two"] {
		t.Fatal("join didn't receive both open tokens")
	}
}

func TestOwnerKeyDeliveryAndRenewal(t *testing.T) {
	m := newManager(t)
	agents := fakeAgents{"first": {loads: true}, "back": {loads: true}}
	m.Agents = agents
	const domain = "shop.owner.test"
	h := certificate.FleetHolder(domain)
	wanted := map[Holder]*want{h: {Holder: h, Name: domain, OwnerDNS: true, Servers: []string{"first", "back"}, Serves: map[string][]string{"first": {domain}, "back": {domain}}}}
	confirm(t, m, map[string][]string{"first": {h}})
	st := storeIssued(t, m, h, domain)
	m.deliver(t.Context(), wanted, st)
	if got := agents["back"].given; len(got) != 0 {
		t.Fatal("key given before approval")
	}
	confirm(t, m, map[string][]string{"back": {h}})
	m.deliver(t.Context(), wanted, st)
	if len(agents["back"].given) != 1 {
		t.Fatal("key missing after approval")
	}
	before := len(agents["back"].puts)
	st = storeIssued(t, m, h, domain)
	m.deliver(t.Context(), wanted, st)
	if len(agents["back"].puts) != before+1 || !slices.Equal(agents["back"].puts[before], []string{h}) {
		t.Fatal("renewal lost confirmation")
	}
}

func TestHTTP01LeavesUnreachableAddressesToCA(t *testing.T) {
	const domain, private, hairpin = "shop.example.com", "10.0.0.1", "192.0.2.2"
	ctx := t.Context()
	ips := []string{private, hairpin}
	h := &HTTP01{
		Fresh: func(context.Context, string) (*dockwellv1.TrafficOwnerDns, error) {
			return &dockwellv1.TrafficOwnerDns{CheckedAt: timestamppb.Now(), Seen: ips, Servers: []*dockwellv1.OwnerDnsServer{{ServerId: "web", Addresses: ips}}}, nil
		},
		Put: func(context.Context, string, *agentv1.PutChallengeCall) error { return nil },
		check: func(ctx context.Context, name string, ip netip.Addr, v *agentv1.PutChallengeCall) checkResult {
			if ip.IsPrivate() {
				return precheck(ctx, name, ip, v)
			}
			return checkVia(ctx, name, ip, v, func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("no hairpin NAT") })
		},
	}
	var skipped []string
	closeToken, err := h.present(ctx, domain, "token", "token.answer", func(ip string) { skipped = append(skipped, ip) })
	closeToken()
	if err != nil || !slices.Equal(skipped, ips) {
		t.Fatalf("unchecked %v, error %v", skipped, err)
	}
}

func TestOwnerCertificateReportsStoredProof(t *testing.T) {
	m := newManager(t)
	ctx := t.Context()
	const domain = "shop.example.com"
	st := &held{Gen: 1, NotAfter: time.Now().Add(time.Hour)}
	read := func() *dockwellv1.TrafficCertificateRenewal {
		t.Helper()
		if err := m.DB.Update(ctx, func(tx *store.Tx) error {
			return putJSON(ctx, tx, stateSetting, map[string]*held{certificate.FleetHolder(domain): st})
		}); err != nil {
			t.Fatal(err)
		}
		r, err := m.OwnerCertificate(ctx, domain)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if got := read(); got.GetProof() != dockwellv1.CertificateProof_CERTIFICATE_PROOF_DNS || !got.GetExpiresAt().AsTime().Equal(st.NotAfter) {
		t.Fatalf("legacy generation: %v", got)
	}
	st.Proof = "http-01"
	st.WaitingOn = &dockwellv1.CertificateWait{Kind: dockwellv1.CertificateWait_KIND_WRONG_ANSWER, Address: "192.0.2.10", Server: "web-1"}
	st.Unchecked = []string{"192.0.2.11"}
	got := read()
	if got.GetProof() != dockwellv1.CertificateProof_CERTIFICATE_PROOF_HTTP_ON_EVERY_INGRESS || got.GetWaitingOn().GetAddress() != "192.0.2.10" || got.GetWaitingOn().GetServer() != "web-1" || got.GetWaitingOn().GetKind() != st.WaitingOn.GetKind() || !slices.Equal(got.GetUncheckedAddresses(), st.Unchecked) {
		t.Fatalf("owner generation: %v", got)
	}
}
