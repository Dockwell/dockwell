// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// HetznerDefaultNameservers are Hetzner Cloud DNS's fixed primary authoritative
// nameservers (ADR 0138). Used when a zone response omits authoritative_nameservers.assigned.
var HetznerDefaultNameservers = []string{
	"helium.ns.hetzner.de",
	"hydrogen.ns.hetzner.com",
	"oxygen.ns.hetzner.com",
}

// DefaultPublicResolvers are the three independent public recursive resolvers
// queried in parallel to determine a zone's public NS delegation (ADR 0138).
var DefaultPublicResolvers = []string{
	"1.1.1.1:53",
	"8.8.8.8:53",
	"9.9.9.9:53",
}

// Timeouts bounding public delegation and authoritative verification queries (ADR 0138).
const (
	DelegationQueryTimeout   = 3 * time.Second
	DelegationOverallTimeout = 5 * time.Second
)

// DelegationState summarizes the result of reading a zone's public NS delegation
// across independent public resolvers.
type DelegationState string

const (
	// DelegationUnavailable means fewer than two resolvers answered NOERROR
	// with NS records (network blocked, timeout, NXDOMAIN or SERVFAIL).
	DelegationUnavailable DelegationState = "unavailable"
	// DelegationAgreed means at least two independent public resolvers answered
	// NOERROR with identical normalized NS sets and no answering resolver disagreed.
	DelegationAgreed DelegationState = "agreed"
	// DelegationSplit means answering public resolvers returned different NS sets
	// (delegation change is still in transit).
	DelegationSplit DelegationState = "split"
)

// DelegationResult is the outcome of reading public NS delegation for one zone.
type DelegationResult struct {
	Zone        string          `json:"zone"`
	State       DelegationState `json:"state"`
	Nameservers []string        `json:"nameservers,omitempty"`
	Detail      string          `json:"detail,omitempty"`
}

// AuthoritativeAnswer is a direct non-recursive (RD=0) answer from one
// authoritative nameserver for a domain and record type (A or AAAA).
type AuthoritativeAnswer struct {
	Nameserver    string   `json:"nameserver"`
	Name          string   `json:"name"`
	Type          string   `json:"type"`
	Authoritative bool     `json:"authoritative"`
	RCode         int      `json:"rcode"`
	Addresses     []string `json:"addresses,omitempty"`
}

// DelegationReader reads public DNS delegation and verifies answers directly on
// authoritative nameservers (ADR 0138). Production uses PublicDelegationReader;
// tests inject FakeDelegationReader or HTTPDelegationReader so no test touches
// public resolvers.
type DelegationReader interface {
	Delegation(ctx context.Context, zone string) (DelegationResult, error)
	AuthoritativeLookup(ctx context.Context, nameserver, name, rrType string) (AuthoritativeAnswer, error)
}

// ProviderZoneCandidate pairs a connected DNS provider with its zone's assigned
// authoritative nameservers for delegation matching.
type ProviderZoneCandidate struct {
	Provider    string
	Kind        string
	Zone        string
	ZoneID      string
	Nameservers []string
}

// NormalizeNameservers lowercases, trims whitespace and trailing dots, drops
// empty entries, sorts and deduplicates a list of nameserver hostnames.
func NormalizeNameservers(list []string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, raw := range list {
		s := strings.TrimRight(strings.ToLower(strings.TrimSpace(raw)), ".")
		if s != "" {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// SameNameserverSet reports whether a and b normalize to the same non-empty set
// of nameserver hostnames.
func SameNameserverSet(a, b []string) bool {
	na, nb := NormalizeNameservers(a), NormalizeNameservers(b)
	return len(na) > 0 && slices.Equal(na, nb)
}

// NameserversMatch reports whether a conclusive public delegation set matches a
// provider zone's assigned authoritative nameservers (ADR 0138):
//   - both sets must be non-empty;
//   - every delegated nameserver must belong to assigned (no foreign/old NS);
//   - at least min(2, len(assigned)) assigned nameservers must be delegated.
func NameserversMatch(delegated, assigned []string) bool {
	d := NormalizeNameservers(delegated)
	n := NormalizeNameservers(assigned)
	if len(d) == 0 || len(n) == 0 {
		return false
	}
	if len(d) < min(2, len(n)) {
		return false
	}
	for _, ns := range d {
		if !slices.Contains(n, ns) {
			return false
		}
	}
	return true
}

// MatchDelegatedProvider returns the single candidate provider whose assigned
// nameservers match delegated. When delegation is not agreed, or zero or more
// than one candidate matches ("can't tell"), ok is false.
func MatchDelegatedProvider(delegated DelegationResult, candidates []ProviderZoneCandidate) (ProviderZoneCandidate, bool) {
	if delegated.State != DelegationAgreed || len(delegated.Nameservers) == 0 {
		return ProviderZoneCandidate{}, false
	}
	var matched []ProviderZoneCandidate
	for _, c := range candidates {
		if NameserversMatch(delegated.Nameservers, c.Nameservers) {
			matched = append(matched, c)
		}
	}
	if len(matched) != 1 {
		return ProviderZoneCandidate{}, false
	}
	return matched[0], true
}

// PublicDelegationReader reads public NS delegation from multiple independent
// public recursive resolvers and verifies A/AAAA answers directly against
// authoritative nameservers over UDP (with TCP fallback on truncation).
//
// In tests and under DOCKWELL_TEST=1, PublicDelegationReader refuses to dial
// any non-loopback address so tests never send packets beyond the machine.
type PublicDelegationReader struct {
	// Resolvers are the public recursive resolvers (host:port) queried in
	// parallel for NS delegation. Nil uses DefaultPublicResolvers.
	Resolvers []string
	// QueryTimeout bounds each individual UDP/TCP DNS exchange (3 s default).
	QueryTimeout time.Duration
	// OverallTimeout bounds a multi-resolver or multi-address lookup (5 s default).
	OverallTimeout time.Duration
	// ResolveNS optionally resolves a nameserver hostname to host:port
	// endpoints (used in loopback unit tests). Nil resolves via Resolvers on port 53.
	ResolveNS func(ctx context.Context, host string) ([]string, error)
}

var _ DelegationReader = (*PublicDelegationReader)(nil)

func (r *PublicDelegationReader) resolvers() []string {
	if len(r.Resolvers) > 0 {
		return r.Resolvers
	}
	return DefaultPublicResolvers
}

func (r *PublicDelegationReader) queryTimeout() time.Duration {
	if r.QueryTimeout > 0 {
		return r.QueryTimeout
	}
	return DelegationQueryTimeout
}

func (r *PublicDelegationReader) overallTimeout() time.Duration {
	if r.OverallTimeout > 0 {
		return r.OverallTimeout
	}
	return DelegationOverallTimeout
}

func isTestProcess() bool {
	return testing.Testing() || os.Getenv("DOCKWELL_TEST") != ""
}

func checkDialTarget(addr string) error {
	if !isTestProcess() {
		return nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if err != nil || !ip.IsLoopback() {
		return fmt.Errorf("refusing to contact non-loopback DNS server %s in test mode", addr)
	}
	return nil
}

// Delegation queries the configured public resolvers in parallel for zone's NS
// records and requires at least two agreeing answers with zero disagreements.
func (r *PublicDelegationReader) Delegation(ctx context.Context, zone string) (DelegationResult, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	if z == "" {
		return DelegationResult{State: DelegationUnavailable, Detail: "zone is empty"}, nil
	}
	overallCtx, cancel := context.WithTimeout(ctx, r.overallTimeout())
	defer cancel()

	resolvers := r.resolvers()
	type res struct {
		ns  []string
		err error
	}
	results := make([]res, len(resolvers))
	var wg sync.WaitGroup
	for i, srv := range resolvers {
		wg.Go(func() {
			qctx, qcancel := context.WithTimeout(overallCtx, r.queryTimeout())
			defer qcancel()
			ns, err := r.queryNS(qctx, srv, z)
			results[i] = res{ns: ns, err: err}
		})
	}
	wg.Wait()

	var agreed [][]string
	var lastErr error
	for _, one := range results {
		if one.err != nil {
			lastErr = one.err
			continue
		}
		if len(one.ns) == 0 {
			continue
		}
		agreed = append(agreed, one.ns)
	}
	if len(agreed) < 2 {
		detail := "fewer than two public resolvers answered NS records for " + z
		if lastErr != nil {
			detail = lastErr.Error()
		}
		return DelegationResult{Zone: z, State: DelegationUnavailable, Detail: detail}, nil
	}
	first := agreed[0]
	for _, other := range agreed[1:] {
		if !slices.Equal(first, other) {
			return DelegationResult{
				Zone:   z,
				State:  DelegationSplit,
				Detail: "public resolvers disagree on NS records for " + z,
			}, nil
		}
	}
	return DelegationResult{
		Zone:        z,
		State:       DelegationAgreed,
		Nameservers: first,
	}, nil
}

// AuthoritativeLookup queries nameserver directly (RD=0) for name and rrType ("A" or "AAAA").
func (r *PublicDelegationReader) AuthoritativeLookup(ctx context.Context, nameserver, name, rrType string) (AuthoritativeAnswer, error) {
	ns := strings.TrimRight(strings.ToLower(strings.TrimSpace(nameserver)), ".")
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".")
	typ := strings.ToUpper(strings.TrimSpace(rrType))
	out := AuthoritativeAnswer{Nameserver: ns, Name: host, Type: typ}
	if ns == "" || host == "" {
		return out, errors.New("authoritative lookup needs nameserver and name")
	}
	var qtype dnsmessage.Type
	switch typ {
	case "A":
		qtype = dnsmessage.TypeA
	case "AAAA":
		qtype = dnsmessage.TypeAAAA
	default:
		return out, fmt.Errorf("unsupported authoritative lookup record type %q", rrType)
	}
	overallCtx, cancel := context.WithTimeout(ctx, r.overallTimeout())
	defer cancel()

	endpoints, err := r.resolveNameserver(overallCtx, ns)
	if err != nil {
		return out, fmt.Errorf("can't resolve nameserver %s: %w", ns, err)
	}
	var lastErr error
	for _, ep := range endpoints {
		qctx, qcancel := context.WithTimeout(overallCtx, r.queryTimeout())
		msg, err := exchangeDNS(qctx, ep, host, qtype, false)
		qcancel()
		if err != nil {
			lastErr = err
			continue
		}
		out.Authoritative = msg.Authoritative
		out.RCode = int(msg.RCode)
		out.Addresses = extractAddresses(msg, host, qtype)
		return out, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no addresses found for nameserver %s", ns)
	}
	return out, lastErr
}

func (r *PublicDelegationReader) resolveNameserver(ctx context.Context, ns string) ([]string, error) {
	if r.ResolveNS != nil {
		return r.ResolveNS(ctx, ns)
	}
	if _, _, err := net.SplitHostPort(ns); err == nil {
		return []string{ns}, nil
	}
	if ip, err := netip.ParseAddr(strings.Trim(ns, "[]")); err == nil {
		return []string{net.JoinHostPort(ip.Unmap().String(), "53")}, nil
	}
	// Resolve NS host using the configured public resolvers (A first, then AAAA).
	var endpoints []string
	for _, qtype := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		for _, srv := range r.resolvers() {
			qctx, cancel := context.WithTimeout(ctx, r.queryTimeout())
			msg, err := exchangeDNS(qctx, srv, ns, qtype, true)
			cancel()
			if err != nil || msg.RCode != dnsmessage.RCodeSuccess {
				continue
			}
			for _, ip := range extractAddresses(msg, ns, qtype) {
				ep := net.JoinHostPort(ip, "53")
				if !slices.Contains(endpoints, ep) {
					endpoints = append(endpoints, ep)
				}
			}
			if len(endpoints) > 0 {
				break
			}
		}
		if len(endpoints) > 0 {
			break
		}
	}
	if len(endpoints) == 0 {
		return nil, fmt.Errorf("no address records found for %s", ns)
	}
	return endpoints, nil
}

func (r *PublicDelegationReader) queryNS(ctx context.Context, server, zone string) ([]string, error) {
	msg, err := exchangeDNS(ctx, server, zone, dnsmessage.TypeNS, true)
	if err != nil {
		return nil, err
	}
	if msg.RCode != dnsmessage.RCodeSuccess {
		return nil, fmt.Errorf("%s answered rcode %d for NS %s", server, msg.RCode, zone)
	}
	want := zone + "."
	var out []string
	for i := range msg.Answers {
		ans := &msg.Answers[i]
		if !strings.EqualFold(ans.Header.Name.String(), want) {
			continue
		}
		if ns, ok := ans.Body.(*dnsmessage.NSResource); ok {
			out = append(out, ns.NS.String())
		}
	}
	return NormalizeNameservers(out), nil
}

func extractAddresses(msg dnsmessage.Message, host string, qtype dnsmessage.Type) []string {
	want := strings.TrimRight(strings.ToLower(host), ".") + "."
	var out []string
	for i := range msg.Answers {
		ans := &msg.Answers[i]
		if !strings.EqualFold(ans.Header.Name.String(), want) {
			continue
		}
		switch b := ans.Body.(type) {
		case *dnsmessage.AResource:
			if qtype == dnsmessage.TypeA {
				out = append(out, netip.AddrFrom4(b.A).String())
			}
		case *dnsmessage.AAAAResource:
			if qtype == dnsmessage.TypeAAAA {
				out = append(out, netip.AddrFrom16(b.AAAA).String())
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func randomQueryID() uint16 {
	var b [2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return 1
	}
	return binary.BigEndian.Uint16(b[:])
}

func exchangeDNS(ctx context.Context, server, name string, qtype dnsmessage.Type, recursionDesired bool) (dnsmessage.Message, error) {
	if err := checkDialTarget(server); err != nil {
		return dnsmessage.Message{}, err
	}
	fqdn := strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".") + "."
	qname, err := dnsmessage.NewName(fqdn)
	if err != nil {
		return dnsmessage.Message{}, fmt.Errorf("invalid DNS name %q: %w", name, err)
	}
	id := randomQueryID()
	q := dnsmessage.Question{Name: qname, Type: qtype, Class: dnsmessage.ClassINET}
	req := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: id, RecursionDesired: recursionDesired},
		Questions: []dnsmessage.Question{q},
	}
	wire, err := req.Pack()
	if err != nil {
		return dnsmessage.Message{}, err
	}
	reply, err := exchangeUDP(ctx, server, wire)
	if err == nil && reply.ID == id && questionMatches(reply, q) {
		if !reply.Truncated {
			return reply, nil
		}
		// TC=1: fall back to TCP so large NS or address sets are never clipped.
		tcpReply, tcpErr := exchangeTCP(ctx, server, wire)
		if tcpErr != nil {
			return dnsmessage.Message{}, tcpErr
		}
		if tcpReply.ID != id || !questionMatches(tcpReply, q) {
			return dnsmessage.Message{}, fmt.Errorf("mismatched TCP DNS reply from %s", server)
		}
		return tcpReply, nil
	}
	// If UDP failed (for example UDP blocked or packet mismatch), try TCP once before giving up.
	tcpReply, tcpErr := exchangeTCP(ctx, server, wire)
	if tcpErr != nil {
		if err != nil {
			return dnsmessage.Message{}, err
		}
		return dnsmessage.Message{}, tcpErr
	}
	if tcpReply.ID != id || !questionMatches(tcpReply, q) {
		return dnsmessage.Message{}, fmt.Errorf("mismatched DNS reply from %s", server)
	}
	return tcpReply, nil
}

func questionMatches(msg dnsmessage.Message, want dnsmessage.Question) bool {
	if !msg.Response || len(msg.Questions) == 0 {
		return false
	}
	got := msg.Questions[0]
	return strings.EqualFold(got.Name.String(), want.Name.String()) && got.Type == want.Type && got.Class == want.Class
}

func exchangeUDP(ctx context.Context, server string, wire []byte) (dnsmessage.Message, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", server)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write(wire); err != nil {
		return dnsmessage.Message{}, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf[:n]); err != nil {
		return dnsmessage.Message{}, err
	}
	return msg, nil
}

func exchangeTCP(ctx context.Context, server string, wire []byte) (dnsmessage.Message, error) {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", server)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	framed := make([]byte, 2+len(wire))
	binary.BigEndian.PutUint16(framed[:2], uint16(len(wire))) //nolint:gosec // DNS wire messages fit in 16 bits
	copy(framed[2:], wire)
	if _, err := conn.Write(framed); err != nil {
		return dnsmessage.Message{}, err
	}
	var lenBuf [2]byte
	if _, err := io.ReadFull(conn, lenBuf[:]); err != nil {
		return dnsmessage.Message{}, err
	}
	size := int(binary.BigEndian.Uint16(lenBuf[:]))
	if size == 0 || size > 65535 {
		return dnsmessage.Message{}, fmt.Errorf("invalid TCP DNS reply length %d", size)
	}
	buf := make([]byte, size)
	if _, err := io.ReadFull(conn, buf); err != nil {
		return dnsmessage.Message{}, err
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf); err != nil {
		return dnsmessage.Message{}, err
	}
	return msg, nil
}

// OffDelegationReader refuses external DNS reads under DOCKWELL_TEST=1 when no
// DOCKWELL_TEST_DELEGATION stand-in is configured.
type OffDelegationReader struct {
	Reason string
}

var _ DelegationReader = OffDelegationReader{}

// Delegation returns DelegationUnavailable without touching the network.
func (o OffDelegationReader) Delegation(_ context.Context, zone string) (DelegationResult, error) {
	reason := o.Reason
	if reason == "" {
		reason = "public DNS delegation checks are disabled in test mode"
	}
	return DelegationResult{
		Zone:   strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), "."),
		State:  DelegationUnavailable,
		Detail: reason,
	}, nil
}

// AuthoritativeLookup returns an error without touching the network.
func (o OffDelegationReader) AuthoritativeLookup(_ context.Context, nameserver, name, rrType string) (AuthoritativeAnswer, error) {
	reason := o.Reason
	if reason == "" {
		reason = "authoritative DNS lookups are disabled in test mode"
	}
	return AuthoritativeAnswer{Nameserver: nameserver, Name: name, Type: rrType}, errors.New(reason)
}

// HTTPDelegationReader reads delegation and authoritative answers from a local
// test HTTP stand-in named by DOCKWELL_TEST_DELEGATION (ADR 0138).
type HTTPDelegationReader struct {
	Base   string
	Client Doer
}

var _ DelegationReader = (*HTTPDelegationReader)(nil)

func (h *HTTPDelegationReader) doer() Doer {
	if h.Client != nil {
		return h.Client
	}
	return &http.Client{Timeout: DelegationOverallTimeout}
}

// Delegation queries GET <Base>/delegation?zone=<zone>.
func (h *HTTPDelegationReader) Delegation(ctx context.Context, zone string) (DelegationResult, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	u := strings.TrimRight(h.Base, "/") + "/delegation?zone=" + url.QueryEscape(z)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return DelegationResult{Zone: z, State: DelegationUnavailable, Detail: err.Error()}, nil
	}
	resp, err := h.doer().Do(req)
	if err != nil {
		return DelegationResult{Zone: z, State: DelegationUnavailable, Detail: err.Error()}, nil
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return DelegationResult{Zone: z, State: DelegationUnavailable, Detail: fmt.Sprintf("delegation stand-in returned %d", resp.StatusCode)}, nil
	}
	var got DelegationResult
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&got); err != nil {
		return DelegationResult{Zone: z, State: DelegationUnavailable, Detail: err.Error()}, nil
	}
	got.Zone = z
	got.Nameservers = NormalizeNameservers(got.Nameservers)
	if got.State == "" {
		got.State = DelegationUnavailable
	}
	return got, nil
}

// AuthoritativeLookup queries GET <Base>/authoritative?ns=<ns>&name=<name>&type=<type>.
func (h *HTTPDelegationReader) AuthoritativeLookup(ctx context.Context, nameserver, name, rrType string) (AuthoritativeAnswer, error) {
	ns := strings.TrimRight(strings.ToLower(strings.TrimSpace(nameserver)), ".")
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".")
	typ := strings.ToUpper(strings.TrimSpace(rrType))
	q := url.Values{"ns": {ns}, "name": {host}, "type": {typ}}
	u := strings.TrimRight(h.Base, "/") + "/authoritative?" + q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return AuthoritativeAnswer{Nameserver: ns, Name: host, Type: typ}, err
	}
	resp, err := h.doer().Do(req)
	if err != nil {
		return AuthoritativeAnswer{Nameserver: ns, Name: host, Type: typ}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return AuthoritativeAnswer{Nameserver: ns, Name: host, Type: typ}, fmt.Errorf("authoritative stand-in returned %d", resp.StatusCode)
	}
	var got AuthoritativeAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&got); err != nil {
		return AuthoritativeAnswer{Nameserver: ns, Name: host, Type: typ}, err
	}
	got.Nameserver, got.Name, got.Type = ns, host, typ
	return got, nil
}

// FakeDelegationReader is a thread-safe in-memory DelegationReader for unit and
// integration tests (ADR 0138).
type FakeDelegationReader struct {
	mu          sync.Mutex
	delegations map[string]DelegationResult
	auth        map[string]AuthoritativeAnswer
	// AuthFunc, when set, answers AuthoritativeLookup dynamically when no
	// explicit entry was seeded via SetAuthoritative.
	AuthFunc func(nameserver, name, rrType string) (AuthoritativeAnswer, error)
}

var _ DelegationReader = (*FakeDelegationReader)(nil)

// NewFakeDelegationReader returns an empty in-memory FakeDelegationReader.
func NewFakeDelegationReader() *FakeDelegationReader {
	return &FakeDelegationReader{
		delegations: map[string]DelegationResult{},
		auth:        map[string]AuthoritativeAnswer{},
	}
}

// SetDelegation configures the public NS delegation returned for zone.
func (f *FakeDelegationReader) SetDelegation(zone string, res DelegationResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	res.Zone = z
	res.Nameservers = NormalizeNameservers(res.Nameservers)
	if f.delegations == nil {
		f.delegations = map[string]DelegationResult{}
	}
	f.delegations[z] = res
}

// SetAuthoritative configures the direct authoritative answer for (ns, name, rrType).
func (f *FakeDelegationReader) SetAuthoritative(nameserver, name, rrType string, ans AuthoritativeAnswer) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := authKey(nameserver, name, rrType)
	ans.Nameserver = strings.TrimRight(strings.ToLower(strings.TrimSpace(nameserver)), ".")
	ans.Name = strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".")
	ans.Type = strings.ToUpper(strings.TrimSpace(rrType))
	if f.auth == nil {
		f.auth = map[string]AuthoritativeAnswer{}
	}
	f.auth[k] = ans
}

// ClearAuthoritative removes all seeded authoritative entries.
func (f *FakeDelegationReader) ClearAuthoritative() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.auth = map[string]AuthoritativeAnswer{}
}

func authKey(ns, name, rrType string) string {
	return strings.TrimRight(strings.ToLower(strings.TrimSpace(ns)), ".") + "\x00" +
		strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".") + "\x00" +
		strings.ToUpper(strings.TrimSpace(rrType))
}

// Delegation returns the seeded DelegationResult for zone, or DelegationUnavailable.
func (f *FakeDelegationReader) Delegation(_ context.Context, zone string) (DelegationResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	if res, ok := f.delegations[z]; ok {
		cp := res
		cp.Nameservers = slices.Clone(res.Nameservers)
		return cp, nil
	}
	return DelegationResult{Zone: z, State: DelegationUnavailable, Detail: "no delegation configured for " + z}, nil
}

// AuthoritativeLookup returns the seeded authoritative answer, falls back to
// AuthFunc if set, or returns an authoritative NXDOMAIN/empty error.
func (f *FakeDelegationReader) AuthoritativeLookup(_ context.Context, nameserver, name, rrType string) (AuthoritativeAnswer, error) {
	f.mu.Lock()
	ans, ok := f.auth[authKey(nameserver, name, rrType)]
	fn := f.AuthFunc
	f.mu.Unlock()
	if ok {
		ans.Addresses = slices.Clone(ans.Addresses)
		return ans, nil
	}
	if fn != nil {
		return fn(nameserver, name, rrType)
	}
	return AuthoritativeAnswer{
		Nameserver:    strings.TrimRight(strings.ToLower(strings.TrimSpace(nameserver)), "."),
		Name:          strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), "."),
		Type:          strings.ToUpper(strings.TrimSpace(rrType)),
		Authoritative: true,
		RCode:         int(dnsmessage.RCodeNameError),
	}, nil
}
