// SPDX-License-Identifier: AGPL-3.0-only

// Package netguard is the one guarded way to an address a person names, such as a
// webhook, a chat channel's server, a catalog source or a task's request (#341). It
// refuses what such a request must never reach: link-local, multicast, unspecified,
// broadcast and reserved addresses, and where clouds keep their metadata services,
// and, unless a caller allows them, this server's own addresses and its private
// networks. It checks the address a connection is about to be made to, after any
// name is resolved, so DNS that answers one thing when a plan is made and another
// when a request is sent gets nothing. It takes no proxy from the environment,
// through which the check would see the proxy alone, follows no redirect, bounds
// how long an answer takes, and caps what an answer reads.
//
// It knows NAT64's well-known prefix, 64:ff9b::/96, and checks the address one
// carries. A network-specific NAT64 prefix can't be known without asking the network
// (RFC 7050), so an address under one is checked as the IPv6 address it is.
//
// A test that needs a server on loopback passes its own client to what it tests,
// rather than the guard making an exception.
package netguard

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// Options say what a caller allows beyond the public internet. The zero Options
// allow the internet alone, with DefaultMaxBody and DefaultTimeout.
type Options struct {
	// Private allows the private networks a server is on: RFC 1918, unique local
	// IPv6 and carrier-grade NAT, for a caller where an admin named one, such as a
	// webhook on the install's own network. What nothing may reach stays refused
	// whatever it says.
	Private bool
	// Loopback allows this server's own addresses as well, and names under
	// localhost, for a caller where an admin named one.
	Loopback bool
	// Local refuses the internet, for a connection without TLS, which mustn't
	// cross it whatever a name led to: what's left is what Private and Loopback
	// allow.
	Local bool
	// Allow takes these networks though they're private or loopback, as a check
	// run on an app's own networks reaches what the app does (ADR 0099). Refuse
	// refuses these whatever else allows them, as the server's own addresses are to
	// that check. Neither changes what nothing may reach.
	Allow, Refuse []netip.Prefix
	// MaxBody caps what an answer's body reads, in bytes: past it, reading fails
	// with ErrTooLarge. 0 is DefaultMaxBody.
	MaxBody int64
	// Timeout bounds waiting for an answer's headers, and the whole request, body
	// and all. 0 is DefaultTimeout.
	Timeout time.Duration
}

const (
	// DefaultMaxBody is what an answer reads unless the caller says.
	DefaultMaxBody = 1 << 20
	// DefaultTimeout is how long a request takes at most unless the caller says.
	DefaultTimeout = 30 * time.Second
	// DialTimeout bounds connecting, and the TLS handshake.
	DialTimeout = 10 * time.Second
	// maxHeaderBytes caps an answer's headers.
	maxHeaderBytes = 64 << 10
)

var (
	// ErrForbidden is a connection refused for where it led: errors.Is finds it in
	// what a client or dialer returns. Its words are a *Refused's.
	ErrForbidden = errors.New("the address is one Dockwell sends nothing to")
	// ErrTooLarge is an answer longer than the client reads.
	ErrTooLarge = errors.New("the answer is longer than Dockwell reads")
)

// Refused is a connection refused for where it led, with why in words.
type Refused struct {
	Addr netip.Addr
	// Why is what the address is, such as "a link-local address".
	Why    string
	reason RefusalReason
}

func (r *Refused) Error() string {
	out := fmt.Sprintf("%s is %s, so Dockwell sends nothing there", r.Addr, r.Why)
	if fix := fixFor(r.Why); fix != "" {
		out += ". " + fix
	}
	return out
}

// fixFor is what to do about an address refused for why, where there's something.
func fixFor(why string) string {
	switch why {
	case whyMesh:
		return meshFix
	case whyReserved:
		return reservedFix
	default:
		return ""
	}
}

// Is makes a Refused ErrForbidden.
func (r *Refused) Is(target error) bool { return target == ErrForbidden }

// Words that say what an address is.
const (
	whyMetadata   = "where a cloud keeps its metadata service"
	whyLinkLocal  = "a link-local address"
	whyMulticast  = "a multicast address"
	whyUnset      = "an unspecified address"
	whyBroadcast  = "a broadcast address"
	whyReserved   = "a reserved address"
	whyLoopback   = "this server's own address"
	whyServer     = "one of this server's own addresses"
	whyPrivate    = "an address on a private network"
	whyMetaOnLink = "a link-local address, where a cloud keeps its metadata service"
	whyInternet   = "on the internet, where nothing goes without TLS"
	whyMesh       = "an address on the fleet's private network, which only the ingress proxy and its probes reach"
	// meshFix is what to do about whyMesh (N29).
	meshFix = "Use its domain, or an address on this server's own network"
	// reservedFix is what to do about whyReserved (N32).
	reservedFix = "Use its domain, or the server's public or private address"
)

// RefusalReason identifies why a destination was blocked.
type RefusalReason uint8

// Refusal reasons shared by live errors and their historical wording.
const (
	RefusalUnknown RefusalReason = iota
	RefusalMetadata
	RefusalLinkLocal
	RefusalMulticast
	RefusalUnspecified
	RefusalBroadcast
	RefusalReserved
	RefusalThisServer
	RefusalPrivate
	RefusalRequiresTLS
	RefusalFleetNetwork
)

// Reason identifies the restriction that refused this address.
func (r *Refused) Reason() RefusalReason {
	if r.reason != RefusalUnknown {
		return r.reason
	}
	return RefusalReasonOf(r.Why)
}

func refusedAddress(addr netip.Addr, why string) *Refused {
	return &Refused{Addr: addr, Why: why, reason: RefusalReasonOf(why)}
}

var refusalReasons = map[string]RefusalReason{
	whyMetadata: RefusalMetadata, whyMetaOnLink: RefusalMetadata,
	whyLinkLocal: RefusalLinkLocal, whyMulticast: RefusalMulticast,
	whyUnset: RefusalUnspecified, whyBroadcast: RefusalBroadcast,
	whyReserved: RefusalReserved, whyLoopback: RefusalThisServer, whyServer: RefusalThisServer,
	whyPrivate: RefusalPrivate, whyInternet: RefusalRequiresTLS, whyMesh: RefusalFleetNetwork,
}

// RefusalReasonOf identifies a restriction from Forbidden's wording, including
// the wording kept in older delivery records and its unambiguous clipped forms.
func RefusalReasonOf(why string) RefusalReason {
	if head, clipped := strings.CutSuffix(why, "…"); clipped && len(head) >= 8 {
		if reason := refusalReasons[head]; reason != RefusalUnknown {
			return reason
		}
		var match RefusalReason
		for words, reason := range refusalReasons {
			if strings.HasPrefix(words, head) {
				if match != RefusalUnknown && match != reason {
					return RefusalUnknown
				}
				match = reason
			}
		}
		return match
	}
	return refusalReasons[why]
}

// metadataNames are the names clouds give their metadata services.
var metadataNames = []string{"metadata.google.internal", "metadata.goog", "metadata"}

// metadata are the addresses clouds keep their metadata services at: AWS's, GCP's,
// Azure's and most others' link-local one, AWS's over IPv6, and Alibaba Cloud's.
var metadata = map[netip.Addr]string{
	netip.MustParseAddr("169.254.169.254"): whyMetaOnLink,
	netip.MustParseAddr("fd00:ec2::254"):   whyMetadata,
	netip.MustParseAddr("100.100.100.200"): whyMetadata,
}

var (
	cgnat     = netip.MustParsePrefix("100.64.0.0/10")
	thisNet   = netip.MustParsePrefix("0.0.0.0/8")
	broadcast = netip.MustParseAddr("255.255.255.255")
	// nat64 carries an IPv4 address in its last 32 bits, which a gateway reaches.
	nat64 = netip.MustParsePrefix("64:ff9b::/96")
	// reserved are ranges no request a person names has any business with, which a
	// host with a tunnel up could reach: IPv4-compatible IPv6, site-local, 6to4,
	// Teredo, local-use NAT64, the discard prefix, IETF assignments, and class E.
	reserved = []netip.Prefix{
		netip.MustParsePrefix("::/96"),
		netip.MustParsePrefix("fec0::/10"),
		netip.MustParsePrefix("2002::/16"),
		netip.MustParsePrefix("2001::/32"),
		netip.MustParsePrefix("64:ff9b:1::/48"),
		netip.MustParsePrefix("100::/64"),
		netip.MustParsePrefix("192.0.0.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"),
	}
)

// Forbidden says why options refuse a host, an address or a name, with or without
// a port, or "" when they allow it, for a check when a plan is made. A name is
// refused here only as a metadata service's, or under localhost where this server's
// own addresses aren't allowed; what it resolves to is checked as it's dialed.
func Forbidden(host string, o Options) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if addr, err := netip.ParseAddr(host); err == nil {
		return refuses(addr, o, false)
	}
	for _, name := range metadataNames {
		if host == name {
			return whyMetadata
		}
	}
	if (host == "localhost" || strings.HasSuffix(host, ".localhost") ||
		host == "ip6-localhost" || host == "ip6-loopback" || host == "localhost.localdomain") && !o.Loopback {
		return whyLoopback
	}
	return ""
}

// LookupFunc resolves a hostname to IP addresses, matching net.Resolver.LookupNetIP.
type LookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

// CheckResolved checks host both lexically (via Forbidden) and by resolving it to
// IP addresses (using lookup, or net.DefaultResolver.LookupNetIP when nil), refusing
// any address that options forbid (such as metadata, loopback, link-local or private
// networks). When DNS resolution returns no addresses (for example in an offline
// environment before DNS exists), lexical checks still apply and no error is returned.
func CheckResolved(ctx context.Context, host string, o Options, lookup LookupFunc) error {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.ToLower(strings.Trim(host, "[]")), ".")
	if why := Forbidden(host, o); why != "" {
		if addr, err := netip.ParseAddr(host); err == nil {
			return refusedAddress(addr.Unmap().WithZone(""), why)
		}
		return fmt.Errorf("%s is %s, so Dockwell sends nothing there: %w", host, why, ErrForbidden)
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return nil
	}
	if lookup == nil {
		lookup = net.DefaultResolver.LookupNetIP
	}
	resolveCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	addrs, err := lookup(resolveCtx, "ip", host)
	if err != nil {
		return nil
	}
	for _, addr := range addrs {
		if why := refuses(addr, o, false); why != "" {
			return refusedAddress(addr.Unmap().WithZone(""), why)
		}
	}
	return nil
}

// ForbiddenAtDial says why options refuse an address as it's about to be dialed,
// or "": what Forbidden says, and the fleet's private network too while this
// server is on it, for a caller with a dialer of its own.
func ForbiddenAtDial(addr netip.Addr, o Options) string {
	return refuses(addr, o, true)
}

// RefusesMeshAtDial checks only the fleet's remote ranges. The bridge DNS
// forwarder also uses configured local, link-local and loopback resolvers.
func RefusesMeshAtDial(addr netip.Addr) bool {
	return onMesh(dialAddress(addr))
}

func dialAddress(addr netip.Addr) netip.Addr {
	addr = addr.Unmap().WithZone("")
	// A NAT64 address is what it carries, which its gateway reaches.
	if nat64.Contains(addr) {
		b := addr.As16()
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return addr
}

// refuses says why options refuse an address, or "". dial says it's about to be
// dialed, which alone refuses the private network: what a plan checks doesn't
// depend on whether this process's mesh runs (N27).
func refuses(addr netip.Addr, o Options, dial bool) string {
	addr = dialAddress(addr)
	if why, ok := metadata[addr]; ok {
		return why
	}
	switch {
	case addr.IsLinkLocalUnicast():
		return whyLinkLocal
	case addr.IsMulticast():
		return whyMulticast
	case addr.IsUnspecified(), thisNet.Contains(addr):
		return whyUnset
	case addr == broadcast:
		return whyBroadcast
	case !addr.IsLoopback() && reservedAddr(addr):
		return whyReserved
	case inAny(o.Refuse, addr):
		return whyServer
	case inAny(o.Allow, addr):
		return ""
	case dial && onMesh(addr):
		// A replica on another server is reached over the private network by the
		// ingress proxy alone, whose paths admit this process's cgroup too: what a
		// person names never goes there (ADR 0120).
		return whyMesh
	}
	private := addr.IsPrivate() || cgnat.Contains(addr)
	switch {
	case o.Local && !addr.IsLoopback() && !private:
		return whyInternet
	case addr.IsLoopback() && !o.Loopback:
		return whyLoopback
	case private && !o.Private:
		return whyPrivate
	}
	return ""
}

// mesh is the fleet's private network as RefuseMesh set it last: its servers'
// overlay and its containers' pool (ADR 0117), which every dial refuses, private
// ones included, but this server's own block, whose containers are on its own
// bridges and never reached over a path, and what a caller names in Allow.
var mesh atomic.Pointer[meshNet]

type meshNet struct {
	ranges []netip.Prefix
	own    netip.Prefix
}

// RefuseMesh sets the private network's ranges every dial refuses, as the agent
// learns them from its mesh policy, but own, this server's container block. No
// ranges clears them, as the mesh stops.
func RefuseMesh(own netip.Prefix, ranges ...netip.Prefix) {
	n := &meshNet{}
	if own.IsValid() {
		n.own = own.Masked()
	}
	for _, p := range ranges {
		if p.IsValid() {
			n.ranges = append(n.ranges, p.Masked())
		}
	}
	mesh.Store(n)
}

// onMesh says whether a dial to addr would go over the private network to
// another server: none until this server's private network runs, as a server off
// it may have a network of its own there.
func onMesh(addr netip.Addr) bool {
	n := mesh.Load()
	if n == nil || n.own.IsValid() && n.own.Contains(addr) {
		return false
	}
	return inAny(n.ranges, addr)
}

func inAny(prefixes []netip.Prefix, addr netip.Addr) bool {
	for _, p := range prefixes {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

func reservedAddr(addr netip.Addr) bool {
	for _, p := range reserved {
		if p.Contains(addr) {
			return true
		}
	}
	return false
}

// DialFunc connects as a net.Dialer's DialContext does, through the guard.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// Dialer connects only where options allow, checked on the address it's about to
// connect to, whatever a name resolved to: for what isn't HTTP, such as SMTP. It's
// a func, so nothing can take the check off it.
func Dialer(o Options) DialFunc {
	d := &net.Dialer{
		Timeout: DialTimeout,
		Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("%s isn't an address to connect to: %w", host, ErrForbidden)
			}
			if why := refuses(addr, o, true); why != "" {
				return refusedAddress(addr.Unmap().WithZone(""), why)
			}
			return nil
		},
	}
	return d.DialContext
}

// FleetImageDialer is the exception for a reviewed image pull. The receiving
// agent supplies the builder's literal mesh endpoint from its live peer policy
// and rechecks that policy for each connection. This permits only that endpoint
// and still checks the address against the ordinary non-mesh restrictions.
func FleetImageDialer(local netip.Addr, builder netip.AddrPort, approved func() bool) DialFunc {
	d := &net.Dialer{
		Timeout:   8 * time.Second,
		LocalAddr: net.TCPAddrFromAddrPort(netip.AddrPortFrom(local, 0)),
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		if (network != "tcp" && network != "tcp4") || address != builder.String() ||
			!local.Is4() || !builder.Addr().Is4() || builder.Port() == 0 || !approved() {
			return nil, ErrForbidden
		}
		if why := refuses(builder.Addr(), Options{Private: true, Loopback: true, Local: true}, false); why != "" {
			return nil, refusedAddress(builder.Addr(), why)
		}
		return d.DialContext(ctx, "tcp4", address)
	}
}

// HTTP is a client for addresses people name. Its errors name a URL by its scheme
// and host alone, as a webhook's path or query can hold what signs in to it.
type HTTP struct {
	c *http.Client
}

// Client is an HTTP client for addresses people name: it dials as Dialer does,
// takes no proxy from the environment, verifies certificates with TLS 1.2 or later,
// follows no redirect, as a far end that moves says so in its answer, waits Timeout
// at most, reads 64 KiB of headers and MaxBody of a body at most, and its errors
// hold no byte of an answer. Say an error with Words.
//
// It asks for an answer compressed and reads it decompressed, so MaxBody caps what
// it decompresses to. A caller that sets Accept-Encoding itself gets the compressed
// bytes, which MaxBody caps as they come, and must cap its own decompression.
func Client(o Options) *HTTP {
	limit := o.MaxBody
	if limit <= 0 {
		limit = DefaultMaxBody
	}
	timeout := o.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &HTTP{c: &http.Client{
		Timeout: timeout,
		Transport: &capped{
			limit: limit,
			next: &http.Transport{
				DialContext:            Dialer(o),
				TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
				TLSHandshakeTimeout:    DialTimeout,
				ResponseHeaderTimeout:  timeout,
				MaxResponseHeaderBytes: maxHeaderBytes,
				DisableKeepAlives:      true,
				// No proxy from the environment: through one, the dial check would
				// see the proxy alone, and the name could lead anywhere.
				Proxy: nil,
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Do sends a request, as http.Client's Do does.
func (h *HTTP) Do(req *http.Request) (*http.Response, error) {
	resp, err := h.c.Do(req)
	var u *url.Error
	if errors.As(err, &u) {
		u.URL = req.URL.Scheme + "://" + req.URL.Host
	}
	return resp, err
}

// Words say why a request or a connection didn't go, in a few words a person can
// read and a log can keep: never a URL, which can hold what signs in, and nothing
// of an answer.
func Words(err error) string {
	var refused *Refused
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var op *net.OpError
	switch {
	case err == nil:
		return ""
	case errors.As(err, &refused):
		return refused.Error()
	case errors.Is(err, ErrTooLarge):
		return ErrTooLarge.Error()
	case errors.As(err, &dns) && dns.IsNotFound:
		return "no such host: " + dns.Name
	case errors.Is(err, syscall.ECONNREFUSED):
		return "connection refused"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		return "no answer in time"
	case errors.As(err, &cert):
		return "its certificate isn't valid: " + cert.Err.Error()
	case errors.As(err, &op) && op.Err != nil:
		return op.Err.Error()
	}
	return "it couldn't be reached"
}

// capped is a transport whose answers read at most limit bytes.
type capped struct {
	next  http.RoundTripper
	limit int64
}

func (c *capped) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := c.next.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	resp.Body = &cappedBody{ReadCloser: resp.Body, left: c.limit}
	return resp, nil
}

// cappedBody fails once more than its limit has come, rather than ending early, so
// a caller never takes part of an answer for all of it.
type cappedBody struct {
	io.ReadCloser
	left int64
}

func (b *cappedBody) Read(p []byte) (int, error) {
	if b.left < 0 {
		return 0, ErrTooLarge
	}
	// One byte past the limit says there's more; compared so a limit near the
	// largest int64 doesn't overflow.
	if int64(len(p))-1 > b.left {
		p = p[:b.left+1]
	}
	n, err := b.ReadCloser.Read(p)
	b.left -= int64(n)
	if b.left < 0 {
		return n + int(b.left), ErrTooLarge
	}
	return n, err
}
