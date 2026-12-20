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

	"github.com/dockwell/dockwell/internal/netguard"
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

// Structured reasons for DelegationUnavailable so callers can report the cause
// accurately without surfacing raw socket or DNS wire errors (ADR 0138).
const (
	DelegationReasonNoReply  = "no_reply"
	DelegationReasonServFail = "servfail"
	DelegationReasonNXDomain = "nxdomain"
	DelegationReasonNoNS     = "no_ns"
	DelegationReasonDisabled = "disabled"
)

// dnsTypeDS is the IANA DNS RR type code for DS (Delegation Signer, RFC 4034).
const dnsTypeDS = dnsmessage.Type(43)

// dnsTypeDNSKEY is the IANA DNS RR type code for DNSKEY (RFC 4034).
const dnsTypeDNSKEY = dnsmessage.Type(48)

// ErrDNSKEYUnknown says a zone's signing keys could not be read at every one of
// its authoritative nameservers, so Dockwell treats the zone as signed.
var ErrDNSKEYUnknown = errors.New("can't read the zone's DNSKEY records at every authoritative nameserver")

// ErrNameserverUnresolved says an authoritative nameserver's own host name
// could not be resolved through the public resolvers, so the lookup could not
// tell whether that nameserver answers (ADR 0138, N7).
var ErrNameserverUnresolved = errors.New("can't resolve nameserver")

type nsCacheKey struct{}

type nsCacheEntry struct {
	done      chan struct{}
	endpoints []string
	err       error
}

type nsCache struct {
	mu      sync.Mutex
	entries map[string]*nsCacheEntry
}

// WithNameserverCache returns a context that resolves each authoritative
// nameserver hostname at most once across the lookups in a single move check.
func WithNameserverCache(ctx context.Context) context.Context {
	if _, ok := ctx.Value(nsCacheKey{}).(*nsCache); ok {
		return ctx
	}
	return context.WithValue(ctx, nsCacheKey{}, &nsCache{entries: map[string]*nsCacheEntry{}})
}

// DelegationResult is the outcome of reading public NS delegation, parent
// referral delegation/TTL, and DS presence for one zone.
type DelegationResult struct {
	Zone              string          `json:"zone"`
	State             DelegationState `json:"state"`
	Reason            string          `json:"reason,omitempty"`
	Nameservers       []string        `json:"nameservers,omitempty"`
	ParentState       DelegationState `json:"parent_state,omitempty"`
	ParentNameservers []string        `json:"parent_nameservers,omitempty"`
	// SeenNameservers includes every NS answer, even without agreement.
	SeenNameservers      []string `json:"seen_nameservers,omitempty"`
	ParentTTL            uint32   `json:"parent_ttl,omitempty"`
	DSPresent            bool     `json:"ds_present,omitempty"`
	DSTTL                uint32   `json:"ds_ttl,omitempty"`
	ParentDSTTL          uint32   `json:"parent_ds_ttl,omitempty"`
	DSUnchecked          bool     `json:"ds_unchecked,omitempty"`
	DSRecursiveUnchecked bool     `json:"ds_recursive_unchecked,omitempty"`
	Detail               string   `json:"detail,omitempty"`
}

// AuthoritativeAnswer is a direct non-recursive (RD=0) answer from one
// authoritative nameserver for a domain and record type (A or AAAA).
type AuthoritativeAnswer struct {
	Nameserver    string            `json:"nameserver"`
	Name          string            `json:"name"`
	Type          string            `json:"type"`
	Authoritative bool              `json:"authoritative"`
	RCode         int               `json:"rcode"`
	TTLs          map[string]uint32 `json:"ttls,omitempty"`
	Addresses     []string          `json:"addresses,omitempty"`
}

// DelegationReader reads public DNS delegation (both recursive and parent-side
// referral), zone NS/SOA TTLs, DS presence, and direct authoritative answers
// (ADR 0138). Production uses PublicDelegationReader; tests inject
// FakeDelegationReader or HTTPDelegationReader so no test touches public
// resolvers.
type DelegationReader interface {
	Delegation(ctx context.Context, zone string) (DelegationResult, error)
	AuthoritativeLookup(ctx context.Context, nameserver, name, rrType string) (AuthoritativeAnswer, error)
	ZoneNSAndSOATTL(ctx context.Context, nameservers []string, zone string) (uint32, error)
	// ZoneDNSKEY asks each of nameservers directly (RD=0) for zone's apex DNSKEY
	// records. It reports present when any serves one and absent only when every
	// nameserver answers authoritatively without one. Anything else is an error,
	// which callers treat as signed (ADR 0138).
	ZoneDNSKEY(ctx context.Context, nameservers []string, zone string) (bool, error)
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
// nameservers match the parent referral and the recursive lookup. An
// inconclusive answer or anything but a unique match leaves the choice open.
func MatchDelegatedProvider(delegated DelegationResult, candidates []ProviderZoneCandidate) (ProviderZoneCandidate, bool) {
	if delegated.State != DelegationAgreed || delegated.ParentState != DelegationAgreed {
		return ProviderZoneCandidate{}, false
	}
	var matched []ProviderZoneCandidate
	for _, c := range candidates {
		if NameserversMatch(delegated.Nameservers, c.Nameservers) && NameserversMatch(delegated.ParentNameservers, c.Nameservers) {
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
// Otherwise it dials only addresses on the internet (netguard's defaults).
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
	// ParentServers optionally returns host:port endpoints for the parent zone's
	// authoritative servers (used in loopback unit tests). Nil discovers parent
	// NS via Resolvers and queries them non-recursively.
	ParentServers func(ctx context.Context, zone string) ([]string, error)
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
	return dialTarget(addr, isTestProcess())
}

// dialTarget says whether a DNS server may be asked. A test reaches only this
// machine. Otherwise a server must be on the internet, as netguard's defaults
// have it: a delegation can name a nameserver at any address, and the control
// plane asks nothing at a private, loopback, link-local or private-network
// address on a domain's say-so (#1275).
func dialTarget(addr string, test bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		host = addr
	}
	ip, err := netip.ParseAddr(strings.Trim(host, "[]"))
	if test {
		if err != nil || !ip.IsLoopback() {
			return fmt.Errorf("refusing to contact non-loopback DNS server %s in test mode", addr)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("DNS server %s isn't an address, so Dockwell didn't ask it", addr)
	}
	if why := netguard.ForbiddenAtDial(ip, netguard.Options{}); why != "" {
		return fmt.Errorf("DNS server %s is %s, so Dockwell didn't ask it. A domain's nameservers must be on the internet", ip.Unmap(), why)
	}
	return nil
}

// Delegation queries the configured public resolvers in parallel for zone's NS
// and DS records, and sends a non-recursive (RD=0) referral query to the parent
// zone's authoritative servers to verify parent-side delegation and referral TTL
// (ADR 0138).
func (r *PublicDelegationReader) Delegation(ctx context.Context, zone string) (DelegationResult, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	if z == "" {
		return DelegationResult{State: DelegationUnavailable, Reason: DelegationReasonNoNS, Detail: "zone is empty"}, nil
	}
	overallCtx, cancel := context.WithTimeout(ctx, r.overallTimeout())
	defer cancel()

	resolvers := r.resolvers()
	type nsRes struct {
		ns    []string
		rcode dnsmessage.RCode
		noNS  bool
		err   error
	}
	nsResults := make([]nsRes, len(resolvers))
	dsPresent := make([]bool, len(resolvers))
	dsChecked := make([]bool, len(resolvers))
	dsTTLs := make([]uint32, len(resolvers))
	var parent parentReferral

	var wg sync.WaitGroup
	for i, srv := range resolvers {
		wg.Go(func() {
			qctx, qcancel := context.WithTimeout(overallCtx, r.queryTimeout())
			defer qcancel()
			ns, rcode, err := r.queryNS(qctx, srv, z)
			nsResults[i] = nsRes{ns: ns, rcode: rcode, noNS: err == nil && len(ns) == 0, err: err}
		})
		wg.Go(func() {
			qctx, qcancel := context.WithTimeout(overallCtx, r.queryTimeout())
			defer qcancel()
			dsPresent[i], dsChecked[i], dsTTLs[i] = queryDS(qctx, srv, z, true)
		})
	}
	wg.Go(func() {
		parent = r.queryParentReferral(overallCtx, z)
	})
	wg.Wait()

	out := DelegationResult{
		Zone:                 z,
		ParentState:          parent.state,
		ParentNameservers:    parent.nameservers,
		ParentTTL:            parent.ttl,
		DSPresent:            parent.dsPresent || slices.Contains(dsPresent, true),
		DSTTL:                max(parent.dsTTL, slices.Max(dsTTLs)),
		ParentDSTTL:          parent.dsTTL,
		DSUnchecked:          !parent.dsChecked,
		DSRecursiveUnchecked: slices.Contains(dsChecked, false),
		SeenNameservers:      parent.seen,
	}

	var agreed [][]string
	var lastErr error
	sawServFail, sawNXDomain, sawNoNS := false, false, false
	for _, one := range nsResults {
		if one.err != nil {
			lastErr = one.err
			switch one.rcode {
			case dnsmessage.RCodeServerFailure:
				sawServFail = true
			case dnsmessage.RCodeNameError:
				sawNXDomain = true
			default:
			}
			continue
		}
		if one.noNS {
			sawNoNS = true
			continue
		}
		agreed = append(agreed, one.ns)
		out.SeenNameservers = append(out.SeenNameservers, one.ns...)
	}
	out.SeenNameservers = NormalizeNameservers(out.SeenNameservers)
	if len(agreed) < 2 {
		out.State = DelegationUnavailable
		switch {
		case sawServFail:
			out.Reason = DelegationReasonServFail
		case sawNXDomain:
			out.Reason = DelegationReasonNXDomain
		case sawNoNS:
			out.Reason = DelegationReasonNoNS
		default:
			out.Reason = DelegationReasonNoReply
		}
		if lastErr != nil {
			out.Detail = lastErr.Error()
		} else {
			out.Detail = "fewer than two public resolvers answered NS records for " + z
		}
		return out, nil
	}
	first := agreed[0]
	for _, other := range agreed[1:] {
		if !slices.Equal(first, other) {
			out.State = DelegationSplit
			out.Detail = "public resolvers disagree on NS records for " + z
			return out, nil
		}
	}
	out.State = DelegationAgreed
	out.Nameservers = first
	return out, nil
}

// ZoneNSAndSOATTL queries one of nameservers directly (RD=0) for zone's apex NS
// and SOA records and returns the maximum TTL among the apex NS TTL, SOA RR TTL,
// and SOA minimum TTL (ADR 0138).
func (r *PublicDelegationReader) ZoneNSAndSOATTL(ctx context.Context, nameservers []string, zone string) (uint32, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	nsList := NormalizeNameservers(nameservers)
	if z == "" || len(nsList) == 0 {
		return 0, errors.New("zone TTL lookup needs zone and nameservers")
	}
	overallCtx, cancel := context.WithTimeout(ctx, r.overallTimeout())
	defer cancel()

	want := z + "."
	var lastErr error
	for _, ns := range nsList {
		endpoints, err := r.resolveNameserver(overallCtx, ns)
		if err != nil {
			lastErr = err
			continue
		}
		for _, ep := range endpoints {
			var maxTTL uint32
			gotNS, gotSOA := false, false

			qctx, qcancel := context.WithTimeout(overallCtx, r.queryTimeout())
			nsMsg, nsErr := exchangeDNS(qctx, ep, z, dnsmessage.TypeNS, false)
			qcancel()
			if nsErr == nil && nsMsg.Authoritative && nsMsg.RCode == dnsmessage.RCodeSuccess {
				for i := range nsMsg.Answers {
					ans := &nsMsg.Answers[i]
					if strings.EqualFold(ans.Header.Name.String(), want) && ans.Header.Type == dnsmessage.TypeNS {
						if ans.Header.TTL > maxTTL {
							maxTTL = ans.Header.TTL
						}
						gotNS = true
					}
				}
			} else if nsErr != nil {
				lastErr = nsErr
			}

			qctx2, qcancel2 := context.WithTimeout(overallCtx, r.queryTimeout())
			soaMsg, soaErr := exchangeDNS(qctx2, ep, z, dnsmessage.TypeSOA, false)
			qcancel2()
			if soaErr == nil && soaMsg.Authoritative && soaMsg.RCode == dnsmessage.RCodeSuccess {
				for i := range soaMsg.Answers {
					ans := &soaMsg.Answers[i]
					if strings.EqualFold(ans.Header.Name.String(), want) {
						if soa, ok := ans.Body.(*dnsmessage.SOAResource); ok {
							if ans.Header.TTL > maxTTL {
								maxTTL = ans.Header.TTL
							}
							if soa.MinTTL > maxTTL {
								maxTTL = soa.MinTTL
							}
							gotSOA = true
						}
					}
				}
			} else if soaErr != nil {
				lastErr = soaErr
			}

			if gotNS && gotSOA && maxTTL > 0 {
				return maxTTL, nil
			}
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("could not read both authoritative NS and SOA TTLs for %s", z)
	}
	return 0, lastErr
}

// ZoneDNSKEY asks every one of nameservers directly (RD=0) for zone's apex
// DNSKEY records, in parallel within the overall timeout (ADR 0138).
func (r *PublicDelegationReader) ZoneDNSKEY(ctx context.Context, nameservers []string, zone string) (bool, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	nsList := NormalizeNameservers(nameservers)
	if z == "" || len(nsList) == 0 {
		return false, ErrDNSKEYUnknown
	}
	overallCtx, cancel := context.WithTimeout(ctx, r.overallTimeout())
	defer cancel()
	type answer struct{ present, known bool }
	answers := make([]answer, len(nsList))
	var wg sync.WaitGroup
	for i, ns := range nsList {
		wg.Add(1)
		go func() {
			defer wg.Done()
			endpoints, err := r.resolveNameserver(overallCtx, ns)
			if err != nil {
				return
			}
			for _, ep := range endpoints {
				qctx, qcancel := context.WithTimeout(overallCtx, r.queryTimeout())
				msg, err := exchangeDNS(qctx, ep, z, dnsTypeDNSKEY, false)
				qcancel()
				if err != nil || !msg.Authoritative || msg.RCode != dnsmessage.RCodeSuccess {
					continue
				}
				present := slices.ContainsFunc(msg.Answers, func(rr dnsmessage.Resource) bool {
					return rr.Header.Type == dnsTypeDNSKEY && strings.EqualFold(rr.Header.Name.String(), z+".")
				})
				answers[i] = answer{present: present, known: true}
				return
			}
		}()
	}
	wg.Wait()
	known := true
	for _, a := range answers {
		if a.present {
			return true, nil
		}
		known = known && a.known
	}
	if !known {
		return false, ErrDNSKEYUnknown
	}
	return false, nil
}

type parentReferral struct {
	state       DelegationState
	nameservers []string
	ttl         uint32
	dsPresent   bool
	dsChecked   bool
	dsTTL       uint32
	seen        []string
}

func (r *PublicDelegationReader) queryParentReferral(ctx context.Context, zone string) parentReferral {
	endpoints := r.parentEndpoints(ctx, zone)
	peers := make([]parentReferral, min(4, len(endpoints)))
	var wg sync.WaitGroup
	for i := range peers {
		wg.Go(func() {
			qctx, cancel := context.WithTimeout(ctx, r.queryTimeout())
			defer cancel()
			msg, err := exchangeDNS(qctx, endpoints[i], zone, dnsmessage.TypeNS, false)
			// A provider that hosts both parent and child may return the child's
			// authoritative apex answer. Only a referral proves a parent NS cut.
			if err != nil || msg.RCode != dnsmessage.RCodeSuccess || msg.Authoritative || len(msg.Answers) != 0 {
				return
			}
			peer := &peers[i]
			for j := range msg.Authorities {
				rr := &msg.Authorities[j]
				if ns, ok := rr.Body.(*dnsmessage.NSResource); ok && strings.EqualFold(rr.Header.Name.String(), zone+".") {
					peer.nameservers = append(peer.nameservers, ns.NS.String())
					peer.ttl = max(peer.ttl, rr.Header.TTL)
				}
			}
			peer.nameservers = NormalizeNameservers(peer.nameservers)
			if len(peer.nameservers) > 0 {
				peer.dsPresent, peer.dsChecked, peer.dsTTL = queryDS(qctx, endpoints[i], zone, false)
			}
		})
	}
	wg.Wait()
	out := parentReferral{state: DelegationUnavailable}
	for _, peer := range peers {
		if len(peer.nameservers) == 0 {
			continue
		}
		switch {
		case out.state == DelegationUnavailable:
			out.nameservers, out.state = peer.nameservers, DelegationAgreed
			out.dsChecked = true
		case !slices.Equal(out.nameservers, peer.nameservers):
			out.state = DelegationSplit
		}
		out.ttl = max(out.ttl, peer.ttl)
		out.seen = append(out.seen, peer.nameservers...)
		out.dsPresent = out.dsPresent || peer.dsPresent
		out.dsTTL = max(out.dsTTL, peer.dsTTL)
		out.dsChecked = out.dsChecked && peer.dsChecked
	}
	return out
}

func (r *PublicDelegationReader) parentEndpoints(ctx context.Context, zone string) []string {
	if r.ParentServers != nil {
		eps, err := r.ParentServers(ctx, zone)
		if err != nil {
			return nil
		}
		return eps
	}
	// Look for the nearest ancestor with an exact NS answer. Intermediate
	// labels needn't be zone cuts. The overall timeout bounds the search.
	cur := zone
	for ctx.Err() == nil {
		dot := strings.IndexByte(cur, '.')
		if dot < 0 || dot+1 >= len(cur) {
			break
		}
		parent := cur[dot+1:]
		cur = parent
		var parentNS []string
		for _, srv := range r.resolvers() {
			qctx, cancel := context.WithTimeout(ctx, r.queryTimeout())
			ns, _, err := r.queryNS(qctx, srv, parent)
			cancel()
			if err == nil && len(ns) > 0 {
				parentNS = ns
				break
			}
		}
		if len(parentNS) == 0 {
			continue
		}
		var endpoints []string
		limit := min(2, len(parentNS))
		for _, ns := range parentNS[:limit] {
			eps, err := r.resolveNameserver(ctx, ns)
			if err != nil {
				continue
			}
			for _, ep := range eps {
				if !slices.Contains(endpoints, ep) {
					endpoints = append(endpoints, ep)
				}
			}
		}
		return endpoints
	}
	return nil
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
		return out, fmt.Errorf("%w %s: %w", ErrNameserverUnresolved, ns, err)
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
		out.TTLs = addressTTLs(msg, host, qtype)
		out.Addresses = extractAddresses(msg, host, qtype)
		return out, nil
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("no addresses found for nameserver %s", ns)
	}
	return out, lastErr
}

func (r *PublicDelegationReader) resolveNameserver(ctx context.Context, ns string) ([]string, error) {
	if _, _, err := net.SplitHostPort(ns); err == nil {
		return []string{ns}, nil
	}
	if ip, err := netip.ParseAddr(strings.Trim(ns, "[]")); err == nil {
		return []string{net.JoinHostPort(ip.Unmap().String(), "53")}, nil
	}
	cache, _ := ctx.Value(nsCacheKey{}).(*nsCache)
	if cache == nil {
		return r.resolveNameserverUncached(ctx, ns)
	}
	key := strings.TrimRight(strings.ToLower(strings.TrimSpace(ns)), ".")
	cache.mu.Lock()
	if entry, ok := cache.entries[key]; ok {
		cache.mu.Unlock()
		select {
		case <-entry.done:
			return slices.Clone(entry.endpoints), entry.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	entry := &nsCacheEntry{done: make(chan struct{})}
	cache.entries[key] = entry
	cache.mu.Unlock()

	eps, err := r.resolveNameserverUncached(ctx, ns)
	entry.endpoints, entry.err = eps, err
	if err != nil && ctx.Err() != nil {
		cache.mu.Lock()
		if cache.entries[key] == entry {
			delete(cache.entries, key)
		}
		cache.mu.Unlock()
	}
	close(entry.done)
	return slices.Clone(eps), err
}

func (r *PublicDelegationReader) resolveNameserverUncached(ctx context.Context, ns string) ([]string, error) {
	if r.ResolveNS != nil {
		return r.ResolveNS(ctx, ns)
	}
	// Resolve NS host using the configured public resolvers in parallel (A first,
	// then AAAA), so one dead resolver doesn't burn the lookup's whole budget (N7).
	resolvers := r.resolvers()
	for _, qtype := range []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA} {
		if endpoints := r.resolveNameserverType(ctx, resolvers, ns, qtype); len(endpoints) > 0 {
			return endpoints, nil
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, fmt.Errorf("no address records found for %s", ns)
}

func (r *PublicDelegationReader) resolveNameserverType(ctx context.Context, resolvers []string, ns string, qtype dnsmessage.Type) []string {
	tctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan []string, len(resolvers))
	var wg sync.WaitGroup
	for _, srv := range resolvers {
		wg.Go(func() {
			qctx, qcancel := context.WithTimeout(tctx, r.queryTimeout())
			msg, err := exchangeDNS(qctx, srv, ns, qtype, true)
			qcancel()
			if err != nil || msg.RCode != dnsmessage.RCodeSuccess {
				results <- nil
				return
			}
			var eps []string
			for _, ip := range extractAddresses(msg, ns, qtype) {
				ep := net.JoinHostPort(ip, "53")
				if !slices.Contains(eps, ep) {
					eps = append(eps, ep)
				}
			}
			results <- eps
		})
	}
	var found []string
	for range resolvers {
		eps := <-results
		if len(eps) > 0 {
			found = eps
			cancel()
			break
		}
	}
	wg.Wait()
	return found
}

func (r *PublicDelegationReader) queryNS(ctx context.Context, server, zone string) ([]string, dnsmessage.RCode, error) {
	msg, err := exchangeDNS(ctx, server, zone, dnsmessage.TypeNS, true)
	if err != nil {
		return nil, 0, err
	}
	if msg.RCode != dnsmessage.RCodeSuccess {
		return nil, msg.RCode, fmt.Errorf("%s answered rcode %d for NS %s", server, msg.RCode, zone)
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
	return NormalizeNameservers(out), msg.RCode, nil
}

func queryDS(ctx context.Context, server, zone string, recursive bool) (present, checked bool, ttl uint32) {
	msg, err := exchangeDNS(ctx, server, zone, dnsTypeDS, recursive)
	if err != nil || msg.RCode != dnsmessage.RCodeSuccess || (!recursive && !msg.Authoritative) {
		return false, false, 0
	}
	want := zone + "."
	for i := range msg.Answers {
		ans := &msg.Answers[i]
		if strings.EqualFold(ans.Header.Name.String(), want) && ans.Header.Type == dnsTypeDS {
			present = true
			ttl = max(ttl, ans.Header.TTL)
		}
	}
	if present {
		return true, true, ttl
	}
	// For a direct negative answer require the parent SOA. An empty packet
	// or a child-zone SOA does not establish absence at the parent.
	for i := range msg.Authorities {
		rr := &msg.Authorities[i]
		owner := strings.ToLower(rr.Header.Name.String())
		if rr.Header.Type == dnsmessage.TypeSOA && owner != want && strings.HasSuffix("."+want, "."+owner) {
			return false, true, 0
		}
	}
	return false, false, 0
}

func extractResolvedAddresses(msg dnsmessage.Message, host string, qtype dnsmessage.Type) []string {
	target := strings.TrimRight(strings.ToLower(host), ".") + "."
	for range len(msg.Answers) {
		advanced := false
		for i := range msg.Answers {
			ans := &msg.Answers[i]
			if !strings.EqualFold(ans.Header.Name.String(), target) {
				continue
			}
			if cn, ok := ans.Body.(*dnsmessage.CNAMEResource); ok {
				next := strings.ToLower(cn.CNAME.String())
				if next != target {
					target = next
					advanced = true
					break
				}
			}
		}
		if !advanced {
			break
		}
	}
	return extractAddresses(msg, target, qtype)
}

// LookupPublicAddresses queries independent public recursive resolvers (default
// 1.1.1.1, 8.8.8.8, 9.9.9.9) for name's A and AAAA records and returns the
// union of canonical addresses answered across all responding resolvers. At
// least min(2, len(resolvers)) resolvers must answer conclusively (NOERROR or
// NXDOMAIN) for both A and AAAA, so an offline or failing lookup never looks
// like an empty record set. Under DOCKWELL_TEST=1 / go test, non-loopback
// resolvers are refused by checkDialTarget.
func LookupPublicAddresses(ctx context.Context, name string, resolvers ...string) ([]string, error) {
	host := strings.TrimRight(strings.ToLower(strings.TrimSpace(name)), ".")
	if host == "" {
		return nil, errors.New("domain name is empty")
	}
	if len(resolvers) == 0 {
		resolvers = DefaultPublicResolvers
	}
	overallCtx, cancel := context.WithTimeout(ctx, DelegationOverallTimeout)
	defer cancel()

	type res struct {
		addrs []string
		ok    bool
		err   error
	}
	qtypes := []dnsmessage.Type{dnsmessage.TypeA, dnsmessage.TypeAAAA}
	got := make([][]res, len(qtypes))
	var wg sync.WaitGroup
	for qi, qt := range qtypes {
		got[qi] = make([]res, len(resolvers))
		for ri, srv := range resolvers {
			wg.Go(func() {
				qctx, qcancel := context.WithTimeout(overallCtx, DelegationQueryTimeout)
				msg, err := exchangeDNS(qctx, srv, host, qt, true)
				qcancel()
				if err != nil {
					got[qi][ri] = res{err: err}
					return
				}
				switch msg.RCode {
				case dnsmessage.RCodeSuccess:
					got[qi][ri] = res{addrs: extractResolvedAddresses(msg, host, qt), ok: true}
				case dnsmessage.RCodeNameError:
					got[qi][ri] = res{ok: true}
				default:
					got[qi][ri] = res{err: fmt.Errorf("%s answered rcode %d for %s", srv, msg.RCode, host)}
				}
			})
		}
	}
	wg.Wait()

	need := min(2, len(resolvers))
	var out []string
	for qi := range qtypes {
		answered := 0
		var lastErr error
		for _, r := range got[qi] {
			if r.ok {
				answered++
				out = append(out, r.addrs...)
			} else if r.err != nil {
				lastErr = r.err
			}
		}
		if answered < need {
			if lastErr == nil {
				lastErr = fmt.Errorf("fewer than %d public resolvers answered for %s", need, host)
			}
			return nil, lastErr
		}
	}
	slices.Sort(out)
	return slices.Compact(out), nil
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
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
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
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()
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
		Zone:        strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), "."),
		State:       DelegationUnavailable,
		Reason:      DelegationReasonDisabled,
		ParentState: DelegationUnavailable,
		Detail:      reason,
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

// ZoneNSAndSOATTL returns an error without touching the network.
func (o OffDelegationReader) ZoneNSAndSOATTL(_ context.Context, _ []string, _ string) (uint32, error) {
	reason := o.Reason
	if reason == "" {
		reason = "zone TTL lookups are disabled in test mode"
	}
	return 0, errors.New(reason)
}

// ZoneDNSKEY returns an error without touching the network.
func (o OffDelegationReader) ZoneDNSKEY(_ context.Context, _ []string, _ string) (bool, error) {
	return false, ErrDNSKEYUnknown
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
	got.ParentNameservers = NormalizeNameservers(got.ParentNameservers)
	if got.State == "" {
		got.State = DelegationUnavailable
	}
	if got.State == DelegationUnavailable && got.Reason == "" {
		got.Reason = DelegationReasonNoReply
	}
	if got.State == DelegationAgreed && got.ParentState == "" && len(got.ParentNameservers) == 0 {
		got.ParentState = DelegationAgreed
		got.ParentNameservers = slices.Clone(got.Nameservers)
	}
	return got, nil
}

// ZoneNSAndSOATTL queries GET <Base>/zone-ttl?zone=<zone>.
func (h *HTTPDelegationReader) ZoneNSAndSOATTL(ctx context.Context, _ []string, zone string) (uint32, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	u := strings.TrimRight(h.Base, "/") + "/zone-ttl?zone=" + url.QueryEscape(z)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return 0, err
	}
	resp, err := h.doer().Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return 0, fmt.Errorf("zone-ttl stand-in returned %d", resp.StatusCode)
	}
	var got struct {
		TTL uint32 `json:"ttl"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&got); err != nil {
		return 0, err
	}
	if got.TTL == 0 {
		return 0, errors.New("zone TTL unavailable")
	}
	return got.TTL, nil
}

// ZoneDNSKEY queries GET <Base>/dnskey?zone=<zone>.
func (h *HTTPDelegationReader) ZoneDNSKEY(ctx context.Context, _ []string, zone string) (bool, error) {
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	u := strings.TrimRight(h.Base, "/") + "/dnskey?zone=" + url.QueryEscape(z)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, http.NoBody)
	if err != nil {
		return false, err
	}
	resp, err := h.doer().Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		return false, fmt.Errorf("dnskey stand-in returned %d", resp.StatusCode)
	}
	var got struct {
		Present bool `json:"present"`
		Known   bool `json:"known"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&got); err != nil {
		return false, err
	}
	if !got.Known {
		return false, ErrDNSKEYUnknown
	}
	return got.Present, nil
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
	zoneTTLs    map[string]uint32
	dnskeys     map[string]DNSKEYState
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
		zoneTTLs:    map[string]uint32{},
	}
}

// SetDelegation configures the public NS delegation returned for zone.
// When State is DelegationAgreed and ParentState/ParentNameservers are omitted,
// the parent referral defaults to matching Nameservers so tests that specifically
// exercise parent-vs-child disagreement can set ParentState/ParentNameservers
// explicitly.
func (f *FakeDelegationReader) SetDelegation(zone string, res DelegationResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	res.Zone = z
	res.Nameservers = NormalizeNameservers(res.Nameservers)
	res.ParentNameservers = NormalizeNameservers(res.ParentNameservers)
	if res.State == DelegationAgreed && res.ParentState == "" && len(res.ParentNameservers) == 0 {
		res.ParentState = DelegationAgreed
		res.ParentNameservers = slices.Clone(res.Nameservers)
	}
	if res.State == DelegationUnavailable && res.Reason == "" {
		res.Reason = DelegationReasonNoReply
	}
	if f.delegations == nil {
		f.delegations = map[string]DelegationResult{}
	}
	f.delegations[z] = res
}

// DNSKEYState is what FakeDelegationReader reports for a zone's DNSKEY records.
type DNSKEYState string

// The DNSKEY states a test can set. Absent is the default: an unsigned zone.
const (
	DNSKEYAbsent  DNSKEYState = ""
	DNSKEYPresent DNSKEYState = "present"
	DNSKEYUnknown DNSKEYState = "unknown"
)

// SetDNSKEY configures what ZoneDNSKEY reports for zone.
func (f *FakeDelegationReader) SetDNSKEY(zone string, state DNSKEYState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.dnskeys == nil {
		f.dnskeys = map[string]DNSKEYState{}
	}
	f.dnskeys[strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")] = state
}

// ZoneDNSKEY returns the seeded DNSKEY state for zone, absent by default.
func (f *FakeDelegationReader) ZoneDNSKEY(_ context.Context, _ []string, zone string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch f.dnskeys[strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")] {
	case DNSKEYPresent:
		return true, nil
	case DNSKEYUnknown:
		return false, ErrDNSKEYUnknown
	case DNSKEYAbsent:
	}
	return false, nil
}

// SetZoneTTL configures the apex NS/SOA TTL (seconds) returned for zone by
// ZoneNSAndSOATTL. Setting 0 clears the TTL (simulating an unreadable source).
func (f *FakeDelegationReader) SetZoneTTL(zone string, ttl uint32) {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	if f.zoneTTLs == nil {
		f.zoneTTLs = map[string]uint32{}
	}
	if ttl == 0 {
		delete(f.zoneTTLs, z)
	} else {
		f.zoneTTLs[z] = ttl
	}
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
		cp.ParentNameservers = slices.Clone(res.ParentNameservers)
		return cp, nil
	}
	return DelegationResult{Zone: z, State: DelegationUnavailable, Reason: DelegationReasonNoReply, ParentState: DelegationUnavailable, Detail: "no delegation configured for " + z}, nil
}

// ZoneNSAndSOATTL returns the seeded zone NS/SOA TTL, or an error when unset.
func (f *FakeDelegationReader) ZoneNSAndSOATTL(_ context.Context, _ []string, zone string) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	z := strings.TrimRight(strings.ToLower(strings.TrimSpace(zone)), ".")
	if ttl, ok := f.zoneTTLs[z]; ok && ttl > 0 {
		return ttl, nil
	}
	return 0, fmt.Errorf("no zone TTL configured for %s", z)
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
