// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/store"
)

// HTTP01 coordinates only live orders. Each token has its own acknowledgements
// and cleanup, including any server admitted while the CA is checking it.
type HTTP01 struct {
	Fresh func(context.Context, string) (*dockwellv1.TrafficOwnerDns, error)
	Put   func(context.Context, string, *agentv1.PutChallengeCall) error
	IPv6  func() bool
	check func(context.Context, string, netip.Addr, *agentv1.PutChallengeCall) checkResult
	mu    sync.Mutex
	open  map[string]*answer
}
type answer struct {
	mu     sync.Mutex
	put    *agentv1.PutChallengeCall
	sent   map[string]*delivery
	closed bool
}

// One generation per call. Concurrent readers share the result, and a
// failed call may be retried while its token is still open.
type delivery struct {
	done chan struct{}
	ack  bool
}

// Ready reads the last acknowledgement without waiting for a stream call.
func (h *HTTP01) Ready(domain, server string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, a := range h.open {
		if a.put.GetDomain() != domain {
			continue
		}
		a.mu.Lock()
		d, closed := a.sent[server], a.closed
		a.mu.Unlock()
		if closed {
			continue
		}
		if d == nil {
			return false
		}
		select {
		case <-d.done:
			if !d.ack {
				return false
			}
		default:
			return false
		}
	}
	return true
}

// Refresh sends a joining server each open challenge. Only a scheduled
// or explicitly requested check can start a call for an existing order.
func (h *HTTP01) Refresh(ctx context.Context, domain, server string) {
	h.mu.Lock()
	var open []*answer
	for _, a := range h.open {
		if a.put.GetDomain() == domain {
			open = append(open, a)
		}
	}
	h.mu.Unlock()
	for _, a := range open {
		h.send(ctx, a, server)
	}
}

func (h *HTTP01) send(ctx context.Context, a *answer, server string) bool {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return true
	}
	if d := a.sent[server]; d != nil {
		a.mu.Unlock()
		select {
		case <-d.done:
			return d.ack
		case <-ctx.Done():
			return false
		}
	}
	d := &delivery{done: make(chan struct{})}
	a.sent[server] = d
	a.mu.Unlock()

	d.ack = h.Put(ctx, server, a.put) == nil
	a.mu.Lock()
	if !d.ack && !a.closed {
		// Keep every attempted destination for cleanup, even on timeout.
		a.sent[server] = nil
	}
	close(d.done)
	a.mu.Unlock()
	return d.ack
}

func (h *HTTP01) close(ctx context.Context, a *answer) {
	a.mu.Lock()
	a.closed = true
	a.mu.Unlock()
	h.mu.Lock()
	delete(h.open, a.put.GetToken())
	h.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for id, d := range a.sent {
		wg.Go(func() {
			if d != nil {
				select {
				case <-d.done:
				case <-ctx.Done():
					return
				}
			}
			_ = h.Put(ctx, id, &agentv1.PutChallengeCall{Domain: a.put.GetDomain(), Token: a.put.GetToken(), Remove: true})
		})
	}
	wg.Wait()
}

type waitingAddress struct {
	message string
	wait    *dockwellv1.CertificateWait
}

func (e *waitingAddress) Error() string { return e.message }

func (h *HTTP01) present(ctx context.Context, domain, token, value string, unchecked func(string)) (func(), error) {
	a := &answer{put: &agentv1.PutChallengeCall{Domain: domain, Token: token, KeyAuthorization: value, ExpiresAt: timestamppb.New(time.Now().Add(10 * time.Minute))}, sent: map[string]*delivery{}}
	h.mu.Lock()
	if h.open == nil {
		h.open = map[string]*answer{}
	}
	h.open[token] = a
	h.mu.Unlock()
	cleanup := func() { h.close(ctx, a) }
	path, err := h.Fresh(ctx, domain)
	if err != nil {
		return cleanup, err
	}
	if path.GetCheckedAt() == nil || len(path.GetSeen()) == 0 {
		return cleanup, fmt.Errorf("DNS doesn't point at any server for %s yet. Set its records in Traffic path", domain)
	}
	members := map[string]*dockwellv1.OwnerDnsServer{}
	for _, s := range path.GetServers() {
		for _, ip := range s.GetAddresses() {
			members[ip] = s
		}
	}
	for _, ip := range path.GetSeen() {
		if members[ip] == nil {
			return cleanup, &waitingAddress{wait: &dockwellv1.CertificateWait{Kind: dockwellv1.CertificateWait_KIND_UNKNOWN_ADDRESS, Address: ip}, message: fmt.Sprintf("DNS points %s at %s, which isn't one of your servers. %s's certificate can't be renewed while it does. Remove %s from %s's DNS.", domain, ip, domain, ip, domain)}
		}
	}
	// One slow agent must not spend the other members' timeouts too.
	// Only addresses in this reading gate acceptance.
	var wg sync.WaitGroup
	var acknowledged sync.Map
	slots := make(chan struct{}, 10)
	for _, s := range path.GetServers() {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if h.send(ctx, a, s.GetServerId()) {
				acknowledged.Store(s.GetServerId(), true)
			}
		})
	}
	wg.Wait()
	for _, ip := range path.GetSeen() {
		s := members[ip]
		if _, ok := acknowledged.Load(s.GetServerId()); !ok {
			return cleanup, &waitingAddress{wait: &dockwellv1.CertificateWait{Kind: dockwellv1.CertificateWait_KIND_AGENT_UNREACHABLE, Server: s.GetName(), Address: ip}, message: fmt.Sprintf("%s can't be reached, so %s's certificate can't be renewed while DNS sends visitors to %s. Bring %s back, or remove its address from %s's DNS.", s.GetName(), domain, ip, s.GetName(), domain)}
		}
	}
	for _, ip := range path.GetSeen() {
		addr, err := netip.ParseAddr(ip)
		if err != nil {
			return cleanup, err
		}
		if addr.Is6() && h.IPv6 != nil && !h.IPv6() {
			continue
		}
		check := h.check
		if check == nil {
			check = precheck
		}
		result := check(ctx, domain, addr, a.put)
		if err := ctx.Err(); err != nil {
			return cleanup, err
		}
		switch result {
		case checkOK:
			continue
		case noConnection:
			if unchecked != nil {
				unchecked(ip)
			}
		case wrongAnswer:
			name := members[ip].GetName()
			return cleanup, &waitingAddress{wait: &dockwellv1.CertificateWait{Kind: dockwellv1.CertificateWait_KIND_WRONG_ANSWER, Server: name, Address: ip}, message: fmt.Sprintf("%s doesn't answer the certificate check at %s. %s's certificate can't be renewed while DNS sends visitors there. Remove %s from %s's DNS, or check what answers on port 80 on %s.", name, ip, domain, ip, domain, name)}
		}
	}
	return cleanup, nil
}

type checkResult int

const (
	wrongAnswer checkResult = iota
	noConnection
	checkOK
)

func precheck(ctx context.Context, domain string, addr netip.Addr, put *agentv1.PutChallengeCall) checkResult {
	return checkVia(ctx, domain, addr, put, netguard.Dialer(netguard.Options{}))
}

func checkVia(ctx context.Context, domain string, addr netip.Addr, put *agentv1.PutChallengeCall, dial netguard.DialFunc) checkResult {
	// Leave an unreachable address to the CA. Once connected, even a
	// timeout reading the HTTP response is a failed check.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	transport := &http.Transport{DialContext: dial, DisableKeepAlives: true}
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort(addr.String(), "80")+"/.well-known/acme-challenge/"+put.GetToken(), http.NoBody)
	if err != nil {
		return wrongAnswer
	}
	req.Host = domain
	resp, err := client.Do(req)
	if err != nil {
		if !connected.Load() {
			return noConnection
		}
		return wrongAnswer
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024))
	if err == nil && resp.StatusCode == http.StatusOK && string(body) == put.GetKeyAuthorization() {
		return checkOK
	}
	return wrongAnswer
}

// OwnerCertificate returns the proof of the stored generation and the
// outcome of the last attempt, including addresses left to the CA.
func (m *Manager) OwnerCertificate(ctx context.Context, domain string) (*dockwellv1.TrafficCertificateRenewal, error) {
	out := &dockwellv1.TrafficCertificateRenewal{Proof: dockwellv1.CertificateProof_CERTIFICATE_PROOF_HTTP_ON_EVERY_INGRESS}
	err := m.DB.View(ctx, func(tx *store.Tx) error {
		all, err := states(ctx, tx)
		if st := all[certificate.FleetHolder(domain)]; st != nil {
			if st.Proof == "dns" {
				out.Proof = dockwellv1.CertificateProof_CERTIFICATE_PROOF_DNS
			}
			if !st.NotAfter.IsZero() {
				out.ExpiresAt = timestamppb.New(st.NotAfter)
			}
			out.WaitingOn, out.UncheckedAddresses = st.WaitingOn, st.Unchecked
		}
		return err
	})
	return out, err
}

func waitingOn(err error) *dockwellv1.CertificateWait {
	var w *waitingAddress
	if errors.As(err, &w) {
		return w.wait
	}
	return nil
}
