// SPDX-License-Identifier: AGPL-3.0-only

// Package route is the "route" kind: a domain, or a path under it, sent to a
// port of a service in the route's environment or a port on the server itself,
// over HTTPS, or over plain HTTP when TLS ends before the server. What runs it on
// a server is an Ingress, which names no proxy (internal/ingress). See
// docs/adr/0024-the-caddy-ingress-driver.md and
// docs/adr/0030-routes-behind-a-tunnel-or-a-proxy.md.
package route

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/lazyre"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
)

// Kind is the route kind.
const Kind resource.Kind = "route"

// RestartDowntime is how long what a proxy serves is down as it restarts on a
// newer version, at most: the 30 s it gets to stop before Docker kills it, for
// what is in flight, and 5 s to start again.
const RestartDowntime = 35 * time.Second

// Ingress is what runs routes on a server. On the control plane, which only
// reads and checks specs, there is none.
type Ingress interface {
	// Observe returns the route as the proxy has it, or nil if it has none.
	Observe(ctx context.Context, ref resource.Ref) (*resourcev1.Route, error)
	// Check refuses what stops the route running on this server, such as
	// another proxy holding its public ports.
	Check(ctx context.Context, ref resource.Ref, desired []resource.Desired) error
	// Judge says what the step does to the ingress, given every resource the
	// plan touches on this server, and what DNS says of the domain.
	Judge(ctx context.Context, ref resource.Ref, spec *resourcev1.Route, desired []resource.Desired) (*resource.IngressEffect, *resource.DomainCheck, error)
	// Returning names stopped containers that Docker starts again when it next
	// restarts, and that may then take the proxy's ports. It only warns.
	Returning(ctx context.Context, ref resource.Ref, spec *resourcev1.Route, desired []resource.Desired) []string
	// Goes says what someone visiting the route finds once the plan takes it away,
	// or nil if the proxy doesn't have it. It only informs.
	Goes(ctx context.Context, ref resource.Ref, desired []resource.Desired) *resource.RouteGoes
	// Listening names what listens on a port on the server, or says nothing does.
	// With neither, it couldn't say. It only informs.
	Listening(ctx context.Context, port uint32) (who string, nothing bool)
	// Apply makes the proxy serve the route, or stop serving it when spec is
	// nil, and keeps connections up across the change.
	Apply(ctx context.Context, ref resource.Ref, spec *resourcev1.Route, effect *resource.IngressEffect) error
	// Verify confirms the proxy is up and has the route.
	Verify(ctx context.Context, ref resource.Ref) error
	// Ready says why the ingress can't run on this server now.
	Ready(ctx context.Context) error
	// ReadyKey is what the answer is about, shared with what else asks it.
	ReadyKey() any
}

// handEdited is an Ingress that says which routes beside one that signs people in
// it won't write again, as they were edited by hand (ADR 0087).
type handEdited interface {
	HandEditedBeside(ctx context.Context, ref resource.Ref, spec *resourcev1.Route) []string
}

// Driver is the route kind. Reserved is the panel's domain, on the control
// plane and on the agent beside it: no route may claim it or a name under it.
// Saved, on the control plane, is a domain saved for the panel and not served
// yet, as during the restart that serves it (ADR 0063): no route may claim that
// either. Hash, on the control plane alone, hashes a password a route's user is
// given (ADR 0087).
type Driver struct {
	Ingress  Ingress
	Reserved string
	Saved    func() string
	Hash     Hasher
}

var (
	_ resource.Driver        = (*Driver)(nil)
	_ resource.Referrer      = (*Driver)(nil)
	_ resource.Claimer       = (*Driver)(nil)
	_ resource.TakesOver     = (*Driver)(nil)
	_ resource.SingleServer  = (*Driver)(nil)
	_ resource.Spreads       = (*Driver)(nil)
	_ resource.Checker       = (*Driver)(nil)
	_ resource.Judge         = (*Driver)(nil)
	_ resource.Readier       = (*Driver)(nil)
	_ resource.SharedReadier = (*Driver)(nil)
	_ resource.HostAccesser  = (*Driver)(nil)
	_ resource.WeakensClaims = (*Driver)(nil)
	_ resource.Transient     = (*Driver)(nil)
)

// Kind returns "route".
func (*Driver) Kind() resource.Kind { return Kind }

// Level is the environment: a route serves one of its services.
func (*Driver) Level() resource.Level { return resource.LevelEnvironment }

// IDPrefix is "rte".
func (*Driver) IDPrefix() string { return id.Route }

// New returns an empty Route.
func (*Driver) New() proto.Message { return &resourcev1.Route{} }

// CheckName requires a DNS label, such as www or api-v2.
func (*Driver) CheckName(name string) error { return resource.CheckLabel("route", name, "www") }

// reservedTLDs are names no public certificate authority issues for, by the
// special-use lists of RFC 6761 and 9476, and ICANN's .internal.
var reservedTLDs = map[string]bool{
	"localhost": true, "local": true, "internal": true, "test": true, "example": true,
	"invalid": true, "onion": true, "alt": true, "arpa": true,
}

// CheckDomain refuses what can't be a route's domain, saying what to write
// instead. Only letters, digits, dashes and dots get through it, so a domain
// can't carry a Caddy placeholder or any other config.
func CheckDomain(d string) error {
	switch {
	case d == "":
		return errors.New("a route needs a domain, such as app.example.com")
	case strings.HasPrefix(d, "*"):
		return fmt.Errorf("%s is a wildcard, which needs a DNS-01 certificate, and Dockwell gets certificates over HTTP-01 and TLS-ALPN-01. Add a route for each name, such as app.example.com", d)
	case net.ParseIP(strings.Trim(d, "[]")) != nil:
		return fmt.Errorf("%s is an IP address, and a route needs a name that a certificate authority issues for. Point a domain's DNS record at this server, and use that, such as app.example.com", d)
	case strings.HasSuffix(d, "."):
		return fmt.Errorf("%s ends in a dot. Leave it off, as in %s", d, strings.TrimSuffix(d, "."))
	case len(d) > 253:
		return fmt.Errorf("the domain %s… is longer than the 253 characters DNS allows. Use a shorter name", d[:40])
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%s needs a dot, such as app.example.com, as a certificate authority issues only for public names", d)
	}
	for _, l := range labels {
		if err := checkLabel(d, l); err != nil {
			return err
		}
	}
	last := labels[len(labels)-1]
	if _, err := strconv.Atoi(last); err == nil {
		return fmt.Errorf("%s ends in a number, as an IP address does, and a route needs a name that a certificate authority issues for, such as app.example.com", d)
	}
	if reservedTLDs[last] {
		return fmt.Errorf("%s is under .%s, which is reserved, so no public certificate authority issues for it. Use a public domain, such as app.example.com", d, last)
	}
	return nil
}

// checkDomainFor is CheckDomain for a route, whose tls says whether a certificate
// has anything to do with it: a reserved name is refused either way, and it isn't
// for want of a certificate when the route asks for none.
func checkDomainFor(r *resourcev1.Route) error {
	d := r.GetDomain()
	err := CheckDomain(d)
	if err == nil || r.GetTls() != ingress.TLSOff {
		return err
	}
	if last := d[strings.LastIndex(d, ".")+1:]; reservedTLDs[last] {
		return fmt.Errorf("%s is under .%s, which is reserved, and a route takes only a public domain, with a certificate here or without. On a private network, use a public name whose DNS points at this server's private address, such as app.example.com", d, last)
	}
	return err
}

func checkLabel(domain, l string) error {
	if l == "" || len(l) > 63 || l[0] == '-' || l[len(l)-1] == '-' {
		return fmt.Errorf("%s isn't a valid domain: each part between dots has 1 to 63 characters, and starts and ends with a letter or digit, as in app.example.com", domain)
	}
	for _, r := range l {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		case r >= 'A' && r <= 'Z':
			return fmt.Errorf("%s has capitals. Write it in lowercase, as in %s", domain, strings.ToLower(domain))
		case r > 127:
			return fmt.Errorf("%s isn't plain ASCII. Write an international name in punycode, as in xn--bcher-kva.example", domain)
		default:
			return fmt.Errorf("%s has a %q, and a domain takes only letters, digits, dashes and dots, as in app.example.com", domain, r)
		}
	}
	return nil
}

// CheckPath refuses what can't be a route's path, saying what to write
// instead. Only unreserved characters get through it, so a path can't carry
// a Caddy placeholder or wildcard, and capitals can't compare differently
// here and in Caddy's matcher, which ignores case.
func CheckPath(p string) error {
	if p == "" {
		return nil
	}
	if !strings.HasPrefix(p, "/") {
		return fmt.Errorf("the path %s needs to start with a /, as in /api", p)
	}
	if len(p) > 1024 {
		return fmt.Errorf("the path %s… is longer than 1024 characters. Use a shorter one", p[:40])
	}
	if strings.HasSuffix(p, "/") {
		return fmt.Errorf("the path %s ends in a /. Leave it off: %s also covers what is under it", p, strings.TrimSuffix(p, "/"))
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" {
			return fmt.Errorf("the path %s has an empty part. Write it with one / between parts, as in /api/v1", p)
		}
		if seg == "." || seg == ".." {
			return fmt.Errorf("the path %s has a %s in it, which browsers remove before they send it. Write the path it means, as in /api/v1", p, seg)
		}
		for _, r := range seg {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.', r == '~':
			case r >= 'A' && r <= 'Z':
				return fmt.Errorf("the path %s has capitals, and paths match whatever their case. Write it in lowercase, as in %s", p, strings.ToLower(p))
			default:
				return fmt.Errorf("the path %s has a %q, and a path takes only lowercase letters, digits, dashes, underscores, dots and tildes between its slashes, as in /api/v1", p, r)
			}
		}
	}
	return nil
}

// PanelDomains are the panel's domain as it's served and as it's saved, either of
// which may be empty.
func (d *Driver) PanelDomains() []string {
	out := []string{d.Reserved}
	if d.Saved != nil {
		out = append(out, d.Saved())
	}
	return out
}

// UnderOrIs reports a domain that is name, or under it.
func UnderOrIs(domain, name string) bool {
	return domain == name || strings.HasSuffix(domain, "."+name)
}

// Validate checks a route and normalizes its path: / is the whole domain, as
// empty is.
func (d *Driver) Validate(spec proto.Message) error {
	r := spec.(*resourcev1.Route)
	if r.GetPath() == "/" {
		r.Path = ""
	}
	switch r.GetProof() {
	case "", ProofHTTP, ProofDNS:
	default:
		return fmt.Errorf("a route proves its domain by %q, which isn't a way: leave it empty for automatic, or say http or dns", r.GetProof())
	}
	if r.GetProof() != "" && plain(r) {
		return fmt.Errorf("%s takes no certificate, as its tls is off, so it proves nothing. Leave proof empty", Where(r))
	}
	if err := checkDomainFor(r); err != nil {
		return err
	}
	if err := CheckPath(r.GetPath()); err != nil {
		return err
	}
	if err := checkTLS(r); err != nil {
		return err
	}
	reserved := []string{d.Reserved}
	if d.Saved != nil {
		reserved = append(reserved, d.Saved())
	}
	for _, panel := range reserved {
		if panel == "" || !UnderOrIs(r.GetDomain(), panel) {
			continue
		}
		if r.GetTls() == ingress.TLSOff {
			return fmt.Errorf("%s can't be served without a certificate, as the panel's passkeys and cookies need HTTPS on its own domain, %s, and the names under it. Choose another name for this route", r.GetDomain(), panel)
		}
		if r.GetDomain() == panel {
			return fmt.Errorf("%s is the panel's own domain, so no route can claim it: the panel's sign-in depends on it. Choose another name for this route", r.GetDomain())
		}
		return fmt.Errorf("%s is under the panel's own domain, %s, where browsers offer the panel's passkeys to anything that asks. Choose a name that isn't under it", r.GetDomain(), panel)
	}
	proxies, err := ingress.NormalizeTrustedProxies(r.GetTrustedProxies())
	if err != nil {
		return err
	}
	r.TrustedProxies = proxies
	if len(proxies) == 0 {
		r.TrustedProxies = nil
	}
	if r.GetPlainForAnyone() && r.GetTls() != ingress.TLSOff {
		return errors.New("a route's plain_for_anyone says who answers over plain HTTP, and this route takes a certificate. Set tls to off with it, or leave it out")
	}
	if err := d.checkAccess(r); err != nil {
		return err
	}
	if err := checkRateLimit(r); err != nil {
		return err
	}
	if err := checkCustomCertOnRoute(r); err != nil {
		return err
	}
	if err := checkPublish(r); err != nil {
		return err
	}
	if err := checkFleet(r); err != nil {
		return err
	}
	if r.GetRedirect() != nil {
		return checkRedirect(r)
	}
	if r.GetHostPort() != 0 {
		return checkHostPort(r)
	}
	// A route that names nothing to send to keeps the redirect it has: whoever wrote
	// it whole didn't know the field (Keep). A new one is refused (CheckNew).
	if r.GetService() == "" && r.GetPort() == 0 {
		return nil
	}
	if err := resource.CheckLabel("service", r.GetService(), "web"); err != nil {
		if r.GetService() == "" {
			return errNoTarget
		}
		return err
	}
	if p := r.GetPort(); p == 0 || p > 65535 {
		return fmt.Errorf("a route needs the port its service listens on inside its container, from 1 to 65535, such as 8080, not %d", p)
	}
	return nil
}

// errNoTarget is a route that sends nowhere, and has no redirect to keep.
var errNoTarget = errors.New("a route needs a service to send to, in its environment, such as web, or a port on the server itself in host_port")

// dockerAPIPorts are Docker's own ports for its API over TCP. Nothing else has a
// claim on them, and a route to one is root for whoever finds it.
var dockerAPIPorts = []uint32{2375, 2376}

// checkTLS refuses a tls that means nothing: a certificate is what a route gets
// unless it says TLS ends before this server.
func checkTLS(r *resourcev1.Route) error {
	if t := r.GetTls(); t != "" && t != ingress.TLSOff {
		return fmt.Errorf("a route's tls is %q, and it takes only %q, when TLS ends before this server, as at a tunnel or a proxy in front of it. Leave it empty to get a certificate", t, ingress.TLSOff)
	}
	return nil
}

// checkHostPort refuses a route that names a port on the server and a port in a
// container too, as only one of them can be where it dials. It may name a service:
// that says whose route this is, as for a service on the server's own network, which
// nothing can dial by name. Which ports are Dockwell's own is the server's to say
// (Ingress.Check).
func checkHostPort(r *resourcev1.Route) error {
	if r.GetHostPort() > 65535 {
		return fmt.Errorf("a route's host_port is a port on the server itself, from 1 to 65535, such as 8080, not %d", r.GetHostPort())
	}
	if slices.Contains(dockerAPIPorts, r.GetHostPort()) {
		return fmt.Errorf("port %d is Docker's API, which is root on the server to anyone who reaches it, so no route may send to it. If you run something else there, move it to another port", r.GetHostPort())
	}
	if r.GetPort() != 0 {
		return fmt.Errorf("this route names port %d in a container and the server's port %d, and it can dial only one of them. Leave out port, or host_port", r.GetPort(), r.GetHostPort())
	}
	if r.GetService() != "" {
		return resource.CheckLabel("service", r.GetService(), "web")
	}
	return nil
}

// References is the service the route sends to, or whose route it is when it
// dials a port on the server. What that service reaches on its server isn't the
// route's: it sends traffic there, and has no part in what the service mounts.
func (*Driver) References(spec proto.Message) []resource.Reference {
	s := spec.(*resourcev1.Route).GetService()
	if s == "" {
		return nil
	}
	// A fleet route reaches its service's replicas wherever they run (ADR 0120).
	fleet := spec.(*resourcev1.Route).GetFleet() != nil
	return []resource.Reference{{Kind: service.Kind, Name: s, Verb: "serve", Apart: true, Anywhere: fleet}}
}

// ReferenceKinds is services, the one kind a route names.
func (*Driver) ReferenceKinds() []resource.Kind { return []resource.Kind{service.Kind} }

// HostAccess is what a person approves of a route: a port on the server itself,
// which reaches past containers, and each proxy it believes on where a request
// came from. Everything else a route does, a token can (ADR 0030).
func (*Driver) HostAccess(spec proto.Message) []resource.Access {
	r := spec.(*resourcev1.Route)
	var out []resource.Access
	if p := r.GetHostPort(); p != 0 {
		a := resource.Access{Kind: resource.AccessServerPort, Path: ingress.ServerHost + ":" + strconv.FormatUint(uint64(p), 10), Detail: Where(r)}
		if r.GetTls() == ingress.TLSOff {
			a.Type = "http"
		}
		out = append(out, a)
	}
	for _, proxy := range r.GetTrustedProxies() {
		out = append(out, resource.Access{Kind: resource.AccessTrustedProxy, Path: proxy})
	}
	if r.GetPlainForAnyone() {
		out = append(out, resource.Access{Kind: resource.AccessPlainForAnyone, Path: r.GetDomain()})
	}
	return out
}

// Weak reports a route that takes no certificate, against one that does.
func (*Driver) Weak(spec proto.Message) bool { return plain(spec) }

// Weakens is what a person approves as a domain with a certificate goes off HTTPS.
func (*Driver) Weakens(group string) resource.Access {
	return resource.Access{Kind: resource.AccessHTTPSOff, Path: group}
}

// Claims are the route's domain and path, which one route alone may hold, and
// its domain, which one environment alone may.
func (*Driver) Claims(spec proto.Message) []resource.Claim {
	r := spec.(*resourcev1.Route)
	c := resource.Claim{
		Key: r.GetDomain() + r.GetPath(), Group: r.GetDomain(),
		Words: Where(r), GroupWords: "the domain " + r.GetDomain(), MannerWords: "takes a certificate",
	}
	switch {
	case plain(r):
		c.Manner, c.MannerWords = ingress.TLSOff, "takes none"
	case r.GetProof() == ProofDNS:
		c.Manner, c.MannerWords = ProofDNS, "proves itself by DNS"
	case r.GetProof() == ProofHTTP:
		c.Manner, c.MannerWords = ProofHTTP, "proves itself over HTTP"
	}
	return []resource.Claim{c}
}

// TakesOver is what a person approves as an environment claims a domain
// another one held.
func (*Driver) TakesOver(group, held string) resource.Access {
	return resource.Access{Kind: resource.AccessDomain, Path: group, Detail: held}
}

// OneServer says a route runs on one server, but a fleet route, whose certificate
// the control plane issues once for every server (ADR 0120).
func (*Driver) OneServer() string {
	return "a certificate comes over HTTP-01 or TLS-ALPN-01 to the server its domain points at, which fails some of the time from two. Serve it from every server instead, as a fleet route"
}

// Spreads says a fleet route runs on several servers, each of them ingress for it.
func (*Driver) Spreads(spec proto.Message) bool {
	r, ok := spec.(*resourcev1.Route)
	return ok && r.GetFleet() != nil
}

// How a route's domain proves itself for its certificate (ADR 0088). Empty is
// automatic.
const (
	ProofHTTP = "http"
	ProofDNS  = "dns"
)

// Where is a route's domain and path, as people read them.
func Where(r *resourcev1.Route) string { return r.GetDomain() + r.GetPath() }

// Observe asks the ingress.
func (d *Driver) Observe(ctx context.Context, ref resource.Ref) (proto.Message, error) {
	if d.Ingress == nil {
		return nil, errors.New("this control plane has no ingress of its own to read")
	}
	r, err := d.Ingress.Observe(ctx, ref)
	if err != nil || r == nil {
		return nil, err
	}
	return r, nil
}

// ObserveBatch reads a set of routes from the same ingress snapshot.
func (d *Driver) ObserveBatch(ctx context.Context, refs []resource.Ref) ([]proto.Message, error) {
	out := make([]proto.Message, len(refs))
	if batch, ok := d.Ingress.(interface {
		ObserveRoutes(context.Context, []resource.Ref) ([]*resourcev1.Route, error)
	}); ok {
		routes, err := batch.ObserveRoutes(ctx, refs)
		if err != nil {
			return nil, err
		}
		for i, route := range routes {
			if route != nil {
				out[i] = route
			}
		}
		return out, nil
	}
	for i, ref := range refs {
		var err error
		out[i], err = d.Observe(ctx, ref)
		if err != nil {
			return nil, fmt.Errorf("can't read %s: %w", ref, err)
		}
	}
	return out, nil
}

// Plan is what a route's step is, from the specs alone, as the control plane
// plans an offline server. A route changes in place, with nothing stopped,
// whatever about it changes. It says when a route starts serving plain HTTP,
// which a plan says plainly, and needs no person.
func (*Driver) Plan(actual, desired proto.Message, _ []resource.Change) (resource.Decision, error) {
	switch {
	case desired == nil:
		dec := resource.Decision{Action: resource.ActionDelete}
		if r, ok := actual.(*resourcev1.Route); ok && r != nil {
			dec.Goes = &resource.RouteGoes{Where: Where(r), Domain: r.GetDomain()}
		}
		return dec, nil
	case actual == nil:
		dec := withAnswers(resource.Decision{Action: resource.ActionCreate, Unencrypted: unencrypted(desired)}, desired)
		dec.Redirects = redirectsOf(nil, desired)
		return dec, nil
	}
	dec := withAnswers(resource.Decision{Action: resource.ActionUpdate, Unencrypted: unencrypted(desired) && !plain(actual)}, desired)
	dec.Moves = moveOf(actual, desired)
	if !proto.Equal(actual.(*resourcev1.Route).GetRedirect(), desired.(*resourcev1.Route).GetRedirect()) {
		dec.Redirects = redirectsOf(actual, desired)
	}
	return dec, nil
}

// redirectsOf says what a route that redirects answers with, and the service it
// leaves to do so, or nil for a route that doesn't redirect.
func redirectsOf(actual, desired proto.Message) *resource.RouteRedirects {
	now := desired.(*resourcev1.Route)
	d := now.GetRedirect()
	was, _ := actual.(*resourcev1.Route)
	if d == nil {
		// One that stops redirecting says where it sends now, in place of where it sent.
		if was.GetRedirect() == nil {
			return nil
		}
		return &resource.RouteRedirects{Where: Where(now), To: was.GetRedirect().GetTo(), Stops: true, SendsTo: now.GetService(), SendsToPort: now.GetHostPort()}
	}
	out := &resource.RouteRedirects{Where: Where(now), To: d.GetTo(), Temporary: d.GetTemporary(), DropPath: d.GetDropPath(), KeepPrefix: d.GetKeepPrefix()}
	if was != nil {
		out.Leaves = was.GetService()
	}
	return out
}

// moveOf says a route leaves the service it sent to, or nil if it doesn't.
func moveOf(actual, desired proto.Message) *resource.RouteMove {
	was, now := actual.(*resourcev1.Route), desired.(*resourcev1.Route)
	// One that starts redirecting says so, and the service it leaves, itself.
	if was.GetService() == "" || was.GetService() == now.GetService() || now.GetRedirect() != nil {
		return nil
	}
	return &resource.RouteMove{Where: Where(now), From: was.GetService(), To: now.GetService(), ToPort: now.GetHostPort()}
}

// withAnswers says who a route answers, when it isn't what every route answers:
// anyone, over HTTPS, sent to its service.
func withAnswers(dec resource.Decision, spec proto.Message) resource.Decision {
	r := spec.(*resourcev1.Route)
	port := r.GetHostPort()
	if !plain(r) && port == 0 {
		return dec
	}
	dec.Answers = &resource.RouteAnswers{Reach: resource.ReachAnyone, Plain: plain(r)}
	switch {
	case !plain(r) || r.GetPlainForAnyone():
	case len(r.GetTrustedProxies()) > 0:
		dec.Answers.Reach, dec.Answers.Proxies = resource.ReachProxies, r.GetTrustedProxies()
	default:
		dec.Answers.Reach = resource.ReachThisServer
	}
	if port != 0 {
		dec.ServerPort = &resource.ServerPortCheck{Port: port}
	}
	return dec
}

// plain reports a route that takes no certificate.
func plain(spec proto.Message) bool { return spec.(*resourcev1.Route).GetTls() == ingress.TLSOff }

// unencrypted says the plan says a route takes traffic unencrypted: not one Dockwell
// publishes through a tunnel it proved runs on the server, which carries it there
// encrypted (ADR 0104, the review's B-M8).
func unencrypted(spec proto.Message) bool {
	switch spec.(*resourcev1.Route).GetPublish().GetWay() {
	case resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL:
		return false
	case resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED, resourcev1.RouteWay_ROUTE_WAY_PROXY, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_FRONT:
	}
	return plain(spec)
}

// Judge is Plan with what the server knows: what the step does to its
// ingress, how long that takes, and what DNS says of the domain.
func (d *Driver) Judge(ctx context.Context, ref resource.Ref, actual, desired proto.Message, changes []resource.Change) (resource.Decision, error) {
	dec, err := d.Plan(actual, desired, changes)
	if err != nil || d.Ingress == nil {
		return dec, err
	}
	var spec *resourcev1.Route
	if desired != nil {
		spec = desired.(*resourcev1.Route)
	}
	effect, check, err := d.Ingress.Judge(ctx, ref, spec, resource.DesiredIn(ctx))
	if err != nil {
		return dec, err
	}
	dec.Ingress, dec.Domain = effect, check
	dec.Returning = d.Ingress.Returning(ctx, ref, spec, resource.DesiredIn(ctx))
	if b, ok := d.Ingress.(handEdited); ok {
		dec.HandEditedBeside = b.HandEditedBeside(ctx, ref, spec)
	}
	if spec == nil {
		if goes := d.Ingress.Goes(ctx, ref, resource.DesiredIn(ctx)); goes != nil {
			dec.Goes = goes
		}
	}
	if c := dec.ServerPort; c != nil {
		c.Listening, c.Nothing = d.Ingress.Listening(ctx, c.Port)
	}
	if effect != nil && effect.Change == resource.IngressRestarts {
		dec.Effect = resource.EffectRestart
		dec.Downtime = RestartDowntime
	}
	return dec, nil
}

// Check refuses what stops the route running here, for the whole of what
// the plan touches on this server.
func (d *Driver) Check(ctx context.Context, ref resource.Ref, _ proto.Message) error {
	if d.Ingress == nil {
		return nil
	}
	return d.Ingress.Check(ctx, ref, resource.DesiredIn(ctx))
}

// Apply makes the ingress serve the route, or stop serving it.
func (d *Driver) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if d.Ingress == nil {
		return errors.New("this control plane has no ingress of its own to change")
	}
	var spec *resourcev1.Route
	if desired != nil {
		spec = desired.(*resourcev1.Route)
	}
	return d.Ingress.Apply(ctx, step.Ref, spec, step.Ingress)
}

// Verify confirms the ingress is up and has the route.
func (d *Driver) Verify(ctx context.Context, ref resource.Ref, _ proto.Message) error {
	if d.Ingress == nil {
		return errors.New("this control plane has no ingress of its own to check")
	}
	return d.Ingress.Verify(ctx, ref)
}

// Ready says why routes can't run on this server now.
func (d *Driver) Ready(ctx context.Context) error {
	if d.Ingress == nil {
		return nil
	}
	return d.Ingress.Ready(ctx)
}

// ReadyKey is the ingress's.
func (d *Driver) ReadyKey() any {
	if d.Ingress == nil {
		return d
	}
	return d.Ingress.ReadyKey()
}

// ServedFor says what a route serves, in words a person reads of a domain held
// already: the app, a redirect and where to, or a port on the server. Never the
// route's own name, which stays out of sight (ADR 0070).
func ServedFor(rt *resourcev1.Route) string {
	switch {
	case rt.GetRedirect() != nil:
		to := rt.GetRedirect().GetTo()
		if u, err := url.Parse(to); err == nil && u.Host != "" {
			to = u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
		}
		return "a redirect to " + to
	case rt.GetService() != "":
		return "the app " + rt.GetService()
	case rt.GetHostPort() != 0:
		return fmt.Sprintf("port %d on the server", rt.GetHostPort())
	}
	return ""
}

// UntrustedCustomCertError says a proxied domain's custom certificate isn't
// trusted by browsers, so moving it to DNS-only records would fail HTTPS for
// visitors until the custom certificate is replaced with a full trusted chain,
// removed for automatic HTTPS, or the move stays proxied.
type UntrustedCustomCertError struct {
	Domain              string
	MissingIntermediate bool
}

func (e *UntrustedCustomCertError) Error() string {
	if e.MissingIntermediate {
		return e.Domain + "'s certificate at its server isn't trusted by browsers, so visitors who reach it there after it leaves Cloudflare's proxy would get a certificate error. Upload it with its intermediate certificates, remove the custom certificate so Dockwell gets one, or move it to another Cloudflare connection and keep the proxy"
	}
	return e.Domain + "'s certificate at its server isn't trusted by browsers, so visitors who reach it there after it leaves Cloudflare's proxy would get a certificate error. Remove the custom certificate so Dockwell gets one, or move it to another Cloudflare connection and keep the proxy"
}

// checkPublish checks how a route's domain is published at Cloudflare, if it is
// (ADR 0104).
func checkPublish(r *resourcev1.Route) error {
	p := r.GetPublish()
	if p == nil {
		return nil
	}
	if p.GetCertificateDnsProvider() != "" || p.GetCertificateDnsZoneId() != "" {
		if r.GetFleet() == nil || p.GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT || p.GetCertificateDnsZoneId() == "" {
			return errors.New("a pinned DNS certificate provider and zone apply to a fleet domain with manual DNS")
		}
		if err := resource.CheckLabel("certificate DNS provider", p.GetCertificateDnsProvider(), "cloudflare"); err != nil {
			return err
		}
	}
	switch p.GetWay() {
	case resourcev1.RouteWay_ROUTE_WAY_FRONT:
		if p.GetReleaseDnsMove() && p.GetProvider() != "" {
			return errors.New("releasing DNS management requires no managed provider")
		}
		// A domain served from one server proves its certificate through the
		// provider that publishes it, so with none it couldn't renew (part b).
		if p.GetReleaseDnsMove() && r.GetFleet() == nil && r.GetProof() == ProofDNS && r.GetTls() != ingress.TLSOff {
			return fmt.Errorf("%s proves its certificate through its DNS provider, so releasing DNS management would stop it renewing. Finish or cancel the move instead, or set its proof to HTTP first", r.GetDomain())
		}
		// Nothing written at Cloudflare: nothing more to say.
		if p.GetTunnel() != "" || len(p.GetTakesOver()) > 0 || p.GetMove() != nil || p.GetReleasePrevious() || p.GetReleaseMove() || p.GetFinishDnsMove() || p.GetDisableMoveDnssec() || p.GetCancelDnsMove() {
			return errors.New("a route published with something else in front writes nothing at a DNS provider, so it names no tunnel, move or takeover. Leave them out")
		}
		return nil
	case resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL:
		if !tunnelID().MatchString(p.GetTunnel()) {
			return fmt.Errorf("a route published through its server's tunnel names the tunnel by its ID at Cloudflare, such as 327d9d41-b009-413d-8494-7eeeefb3ed2a, not %q", p.GetTunnel())
		}
		p.Tunnel = strings.ToLower(p.GetTunnel())
	case resourcev1.RouteWay_ROUTE_WAY_PROXY, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS:
		if p.GetTunnel() != "" {
			return errors.New("a route published through Cloudflare's proxy, or its server's own HTTPS, names no tunnel. Leave it out")
		}
	case resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL:
		return errors.New("a tunnel of Dockwell's own on the server comes in a later version. Publish through the server's tunnel, Cloudflare's proxy or its own HTTPS for now")
	case resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED:
		return errors.New("a route's publish needs its way in: the server's tunnel, Cloudflare's proxy, the server's own HTTPS, or something else in front")
	}
	if p.GetReleaseDnsMove() {
		return errors.New("release DNS management as a separate change to manual DNS")
	}
	if p.GetProvider() == "" {
		return errors.New("a route's publish names the DNS provider whose token writes its record, by name")
	}
	if r.GetPath() != "" && r.GetPath() != "/" {
		return errors.New("a domain is published once, by its route at /. Publish it there, and leave this route's publish out")
	}
	for _, t := range p.GetTakesOver() {
		record, rule := t.GetRecordId() != "", t.GetHostname() != "" || t.GetTunnel() != ""
		switch {
		case record == rule:
			return errors.New("a route takes over a DNS record by its ID, or a tunnel's rule by its tunnel and hostname: one, not both")
		case rule && (!tunnelID().MatchString(t.GetTunnel()) || t.GetHostname() == ""):
			return errors.New("a tunnel's rule to take over names its tunnel by ID and its hostname")
		}
	}
	if m := p.GetMove(); m != nil {
		// A domain served from one server moves too (ADR 0138, section 8, part b).
		if p.GetWay() != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS && p.GetWay() != resourcev1.RouteWay_ROUTE_WAY_PROXY {
			return errors.New("a DNS provider move only applies to a domain published with direct A or AAAA records")
		}
		// Visitors who follow a proxied domain to DNS-only records reach its
		// server directly, so it has to answer HTTPS itself with a certificate
		// browsers trust (ADR 0138, section 8, part b).
		if p.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && m.GetWay() == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS {
			if r.GetTls() == ingress.TLSOff {
				return fmt.Errorf("%s serves plain HTTP at its server, so visitors who reach it there directly after a move to DNS-only records would get no HTTPS. Turn on HTTPS for %s first, or move it to another Cloudflare connection and keep the proxy", r.GetDomain(), r.GetDomain())
			}
			if cc := r.GetCustomCert(); cc != nil {
				if warning, missingIntermediate := CustomCertTrustCheck(r.GetDomain(), cc.GetCertPem(), time.Now()); warning != "" {
					return &UntrustedCustomCertError{Domain: r.GetDomain(), MissingIntermediate: missingIntermediate}
				}
			}
		}
		if m.GetProvider() == "" {
			return errors.New("a DNS provider move needs the destination DNS provider, by name")
		}
		if m.GetProvider() == p.GetProvider() {
			return fmt.Errorf("a DNS provider move needs a different destination provider from %s", p.GetProvider())
		}
		if m.GetWay() != resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS && m.GetWay() != resourcev1.RouteWay_ROUTE_WAY_PROXY {
			return errors.New("a DNS provider move publishes the destination with the server's own HTTPS or Cloudflare's proxy")
		}
		for _, t := range m.GetTakesOver() {
			if t.GetRecordId() == "" || t.GetHostname() != "" || t.GetTunnel() != "" {
				return errors.New("a DNS provider move takes over a destination DNS record by its ID alone")
			}
		}
		if bid := m.GetBatchId(); bid != "" && (len(bid) > 64 || strings.TrimSpace(bid) != bid || strings.ContainsAny(bid, " \t\r\n")) {
			return errors.New("a DNS provider move batch ID cannot contain spaces")
		}
	}
	if p.GetReleasePrevious() || p.GetFinishDnsMove() {
		if p.GetMove() != nil {
			return errors.New("releasing old DNS records without deleting them only applies when finishing a domain's DNS provider move")
		}
	}
	if p.GetDisableMoveDnssec() && p.GetMove() == nil {
		return errors.New("turning off DNSSEC for a move requires an active DNS provider move")
	}
	if p.GetCancelDnsMove() && p.GetMove() != nil {
		return errors.New("retrying DNS cancellation requires a domain whose destination cleanup is pending")
	}
	if p.GetReleaseMove() {
		if p.GetMove() != nil {
			return errors.New("releasing destination DNS records without deleting them only applies when cancelling a domain's DNS provider move")
		}
	}
	return nil
}

// StripTransient keeps one-time DNS move actions out of the route revision (ADR 0138).
func (*Driver) StripTransient(spec proto.Message) proto.Message {
	r, ok := spec.(*resourcev1.Route)
	if !ok || (!r.GetPublish().GetReleasePrevious() && !r.GetPublish().GetReleaseMove() && !r.GetPublish().GetFinishDnsMove() && !r.GetPublish().GetDisableMoveDnssec() && !r.GetPublish().GetCancelDnsMove() && !r.GetPublish().GetReleaseDnsMove()) {
		return spec
	}
	out := proto.CloneOf(r)
	out.Publish.ReleasePrevious = false
	out.Publish.ReleaseMove = false
	out.Publish.FinishDnsMove = false
	out.Publish.CancelDnsMove = false
	out.Publish.ReleaseDnsMove = false
	out.Publish.DisableMoveDnssec = false
	return out
}

// tunnelID is a Cloudflare tunnel's ID.
var tunnelID = lazyre.Regexp(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// OnServer is a route as its server sees it: how it's published at Cloudflare
// (ADR 0104), how its certificate is proven (ADR 0088), and whether its domain
// is watched (#835), are the control plane's alone.
func (*Driver) OnServer(spec proto.Message) proto.Message {
	r := spec.(*resourcev1.Route) //nolint:forcetypeassert // the kind's own message
	if r.GetPublish() == nil && !r.GetUnwatched() && r.GetProof() == "" {
		return spec
	}
	out := proto.CloneOf(r)
	out.Publish, out.Unwatched, out.Proof = nil, false, ""
	return out
}

// Readopted keeps how a route is published, how its certificate is proven, and
// whether it's watched, which its server never had, on what the server has read
// back, and restores the stored custom certificate private key when the observed
// fingerprint matches.
func (*Driver) Readopted(current, observed proto.Message) proto.Message {
	cur, _ := current.(*resourcev1.Route)
	obs, ok := observed.(*resourcev1.Route)
	if !ok {
		return observed
	}
	restoreKey := obs.GetCustomCert() != nil && obs.GetCustomCert().GetKeyPem() == "" &&
		cur.GetCustomCert() != nil && cur.GetCustomCert().GetKeyPem() != "" &&
		obs.GetCustomCert().GetKeyFingerprint() != "" &&
		obs.GetCustomCert().GetKeyFingerprint() == cur.GetCustomCert().GetKeyFingerprint()
	if cur.GetPublish() == nil && !cur.GetUnwatched() && cur.GetProof() == "" && !restoreKey {
		return observed
	}
	out := proto.CloneOf(obs)
	out.Publish = proto.CloneOf(cur.GetPublish())
	out.Unwatched = cur.GetUnwatched()
	out.Proof = cur.GetProof()
	if restoreKey {
		out.CustomCert.KeyPem = cur.GetCustomCert().GetKeyPem()
	}
	return out
}

// AsObserved strips custom_cert.key_pem while keeping cert_pem and key_fingerprint
// so Plan and Drift comparisons match Observe without sending the private key back
// from the agent or over Plan calls.
func (*Driver) AsObserved(spec proto.Message) proto.Message {
	r, ok := spec.(*resourcev1.Route)
	if !ok || r.GetCustomCert() == nil || r.GetCustomCert().GetKeyPem() == "" {
		return spec
	}
	out := proto.CloneOf(r)
	if out.CustomCert.KeyFingerprint == "" {
		out.CustomCert.KeyFingerprint = ingress.KeyFingerprint([]byte(out.CustomCert.KeyPem))
	}
	out.CustomCert.KeyPem = ""
	return out
}

// WatchAddress is the address of the uptime check Dockwell makes for a route, and
// false where it makes none (#835): one for a route that serves a whole domain, as /
// is the whole domain as an empty path is (Validate), isn't a redirect, names a
// domain rather than a wildcard, and doesn't say not to. It asks over HTTPS, or over
// plain HTTP where TLS ends before the server, as the Domains list says.
func WatchAddress(r *resourcev1.Route) (string, bool) {
	if r == nil || r.GetUnwatched() {
		return "", false
	}
	return watchable(r)
}

// watchable is WatchAddress, whatever the route says of being watched.
func watchable(r *resourcev1.Route) (string, bool) {
	if r == nil || r.GetPath() != "" && r.GetPath() != "/" || r.GetRedirect() != nil || r.GetDomain() == "" || strings.Contains(r.GetDomain(), "*") {
		return "", false
	}
	scheme := "https://"
	if r.GetTls() == ingress.TLSOff {
		scheme = "http://"
	}
	return scheme + r.GetDomain() + "/", true
}

// Watchable is the address of the check Dockwell would make for a route if it
// didn't say not to watch it, as a person turning watching back on asks for
// (#835).
func Watchable(r *resourcev1.Route) (string, bool) { return watchable(r) }

// WatchAddress is the route's (resource.WatchedRoute).
func (*Driver) WatchAddress(spec proto.Message) (string, bool) {
	r, _ := spec.(*resourcev1.Route)
	return WatchAddress(r)
}

// checkFleet refuses a fleet route that every server can't serve the same way: one
// that sends to a port on one server, redirects, ends TLS before the server, or
// proves itself by HTTP, which one server can't do for all of them (ADR 0120).
func checkFleet(r *resourcev1.Route) error {
	if r.GetFleet() == nil {
		return nil
	}
	where := Where(r)
	switch {
	case r.GetHostPort() != 0:
		return fmt.Errorf("%s sends to a port on its server, so it can't be served from every server. Send it to a service's port instead", where)
	case r.GetRedirect() != nil:
		return fmt.Errorf("%s redirects, which any one server does as well as all of them. Serve it from one server", where)
	case r.GetService() == "" || r.GetPort() == 0:
		return fmt.Errorf("%s is served from every server, and needs the service and port to send to, such as web on 8080", where)
	case plain(r):
		return fmt.Errorf("%s has tls off, and a route served from every server takes the certificate the control plane gets for it. Turn tls back on, or serve it from one server", where)
	case r.GetProof() == ProofHTTP:
		return fmt.Errorf("%s is served from every server, so no one of them can prove it by HTTP for the rest. Leave proof empty, and the control plane proves it by DNS", where)
	case r.GetCustomCert() != nil:
		return fmt.Errorf("%s has a certificate of its own, which goes to one server. Remove it to serve the route from every server, or serve it from one", where)
	}
	return checkSignInKey(r)
}

// signInKeySize is the size of a fleet route's sign-in cookie key.
const signInKeySize = 32

// NewSignInKey makes a fleet route's sign-in cookie key, in base64, with its
// fingerprint (ADR 0120).
func NewSignInKey() (key, fingerprint string, err error) {
	b := make([]byte, signInKeySize)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	key = base64.StdEncoding.EncodeToString(b)
	return key, SignInKeyFingerprint(b), nil
}

// SignInKeyFingerprint is a sign-in key's SHA-256, in hex.
func SignInKeyFingerprint(key []byte) string {
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])
}

// checkSignInKey refuses a fleet route that signs people in without the key every
// server shares, or with one that isn't what its fingerprint says.
func checkSignInKey(r *resourcev1.Route) error {
	f := r.GetFleet()
	if f.GetSignInKey() == "" {
		if r.GetAccess().GetSignIn() != nil && f.GetSignInKeyFingerprint() == "" {
			return fmt.Errorf("%s signs people in from every server, and needs the key they share for its cookies. Plan it with Serve from every server, which makes one", Where(r))
		}
		return nil
	}
	b, err := base64.StdEncoding.DecodeString(f.GetSignInKey())
	if err != nil || len(b) != signInKeySize {
		return fmt.Errorf("%s's sign-in key isn't %d bytes in base64. Plan the domain again with a new key", Where(r), signInKeySize)
	}
	if fp := SignInKeyFingerprint(b); f.GetSignInKeyFingerprint() != fp {
		f.SignInKeyFingerprint = fp
	}
	return nil
}
