// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/certificates"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// Trace a request, computed (ADR 0144): where a request for a URL would go, from
// Dockwell's own state and a reading of public DNS. It sends nothing to any app,
// dials nothing itself, and keeps nothing.

// traceDeadline bounds a trace; what hasn't answered by then is shown as still
// reading. A test shortens it.
var traceDeadline = 5 * time.Second

const (
	// traceMaxHops is how many redirects a trace follows, as ADR 0070's loop
	// check does.
	traceMaxHops = 4
	// tracePerPerson and traceInstall are how many traces that read something
	// new a person, and the install, may start in a minute.
	tracePerPerson = 20
	traceInstall   = 120
	traceWindow    = time.Minute
	// certificateSoon is how close to its expiry a certificate that hasn't
	// renewed is a problem, as ADR 0143's alert has it.
	certificateSoon = 14 * 24 * time.Hour
)

// traceLimits are the trace's two sliding windows, per person and per install,
// checked and counted together under one lock so concurrent calls can't pass
// either between them. A person is their user ID, so their tokens and tabs
// share one count.
type traceLimits struct {
	mu      sync.Mutex
	person  map[string][]time.Time
	install []time.Time
}

// take counts a trace that reads something new, or says until when it can't.
func (l *traceLimits) take(user string, now time.Time) (bool, time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cut := now.Add(-traceWindow)
	keep := func(ts []time.Time) []time.Time {
		i := 0
		for i < len(ts) && !ts[i].After(cut) {
			i++
		}
		return ts[i:]
	}
	if l.person == nil {
		l.person = map[string][]time.Time{}
	}
	for u, ts := range l.person {
		if ts = keep(ts); len(ts) == 0 {
			delete(l.person, u)
		} else {
			l.person[u] = ts
		}
	}
	l.install = keep(l.install)
	mine := l.person[user]
	var until time.Time
	if len(mine) >= tracePerPerson {
		until = mine[len(mine)-tracePerPerson].Add(traceWindow)
	}
	if len(l.install) >= traceInstall {
		if u := l.install[len(l.install)-traceInstall].Add(traceWindow); u.After(until) {
			until = u
		}
	}
	if !until.IsZero() {
		return false, until
	}
	l.person[user] = append(mine, now)
	l.install = append(l.install, now)
	return true, time.Time{}
}

// tracedRoute is one route of the install, as a trace reads it.
type tracedRoute struct {
	res       store.Resource
	spec      *resourcev1.Route
	placed    []string
	projectID string
	project   string
	env       string
}

// traceWorld is what a trace reads of the store, once.
type traceWorld struct {
	byDomain map[string][]tracedRoute
	shared   []certificate.Shared
	keys     map[string]map[string]bool
	holdings map[string]certificates.Holding
	stored   *store.OwnerDNS
	// records are the DNS records Dockwell keeps for the domain's routes.
	records []store.CloudflareRecord
	// proofs are how each route left automatic last planned to prove its domain.
	proofs map[string]string
	// serviceID is the domain's first route's service, by ID.
	serviceID string
}

// TraceRequest says where a request for a URL would go (ADR 0144).
func (h *Handler) TraceRequest(ctx context.Context, req *connect.Request[dockwellv1.TraceRequestRequest]) (*connect.Response[dockwellv1.TraceRequestResponse], error) {
	domain, path, plain, err := parseTraceURL(req.Msg.GetUrl())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	ctx, cancel := context.WithTimeout(ctx, traceDeadline)
	defer cancel()
	w, err := h.traceWorld(ctx, domain)
	if err != nil {
		return nil, err
	}
	routes := w.byDomain[domain]
	if len(routes) == 0 || !mayRead(ctx, routes[0].projectID) {
		return nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("dockwell doesn't serve %s. Trace a domain from your Domains list", domain), authapi.ReasonNotFound)
	}
	t := &tracer{h: h, w: w, admin: callerIsInstallAdmin(ctx), now: h.now(), domain: domain, routes: routes}
	if c, ok := place.CallerFrom(ctx); ok {
		t.caller = &c
	}
	return connect.NewResponse(&dockwellv1.TraceRequestResponse{Trace: t.run(ctx, path, plain)}), nil
}

// parseTraceURL reads a URL to trace: a bare domain takes https and /. It refuses
// what isn't a request a browser would make to one of Dockwell's domains.
func parseTraceURL(raw string) (domain, path string, plain bool, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", false, errors.New("enter a URL to trace, such as https://example.com/cart")
	}
	if !strings.Contains(raw, "://") {
		raw = "https://" + raw
	}
	u, perr := url.Parse(raw)
	if perr != nil {
		return "", "", false, fmt.Errorf("%s isn't a URL. Enter one such as https://example.com/cart", raw)
	}
	switch {
	case u.Scheme != "https" && u.Scheme != "http":
		return "", "", false, fmt.Errorf("a trace follows web requests, and %s starts with %s. Start it with https://", raw, u.Scheme)
	case u.User != nil:
		return "", "", false, errors.New("the URL names a user, which a trace never sends. Leave the user and password out")
	}
	port := u.Port()
	if port != "" && port != "443" && port != "80" {
		return "", "", false, fmt.Errorf("dockwell serves domains on ports 80 and 443, and the URL names port %s. Leave the port out", port)
	}
	domain = strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if err := route.CheckDomain(domain); err != nil {
		return "", "", false, err
	}
	path = u.EscapedPath()
	if path == "" {
		path = "/"
	}
	return domain, path, u.Scheme == "http", nil
}

// mayRead says whether the caller can read a project's routes.
func mayRead(ctx context.Context, project string) bool {
	c, ok := place.CallerFrom(ctx)
	if !ok {
		return true
	}
	return project != "" && place.Holds(c.Grants, place.Place{Project: project}) != ""
}

// traceWorld reads every route, the shared certificates, the key approvals and
// what's held of each certificate a route of the domain could take, in one read.
func (h *Handler) traceWorld(ctx context.Context, domain string) (*traceWorld, error) {
	w := &traceWorld{byDomain: map[string][]tracedRoute{}}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		type envAt struct{ projectID, project, env string }
		envs := map[string]envAt{}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				envs[e.ID] = envAt{p.ID, p.Name, e.Name}
			}
		}
		stored, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		for i := range stored {
			r := stored[i]
			if r.Spec == nil {
				continue
			}
			plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			spec, err := h.kinds.Decode(route.Kind, plain)
			if err != nil {
				return err
			}
			rt := spec.(*resourcev1.Route)
			d := strings.ToLower(strings.TrimSpace(rt.GetDomain()))
			at := envs[r.Scope]
			tr := tracedRoute{res: r, spec: rt, projectID: at.projectID, project: at.project, env: at.env}
			if d == domain {
				if tr.placed, err = tx.Placement(ctx, r.ID, r.Revision); err != nil {
					return err
				}
			}
			w.byDomain[d] = append(w.byDomain[d], tr)
		}
		certs, err := tx.ListKind(ctx, string(certificate.Kind))
		if err != nil {
			return err
		}
		for i := range certs {
			c := &certs[i]
			if c.Spec == nil {
				continue
			}
			plain, err := tx.Open(ctx, store.InRevision(c.ID, c.Kind, c.Revision), c.Spec)
			if err != nil {
				return err
			}
			spec, err := h.kinds.Decode(certificate.Kind, plain)
			if err != nil {
				return err
			}
			if s, ok := spec.(*resourcev1.DnsCertificate); ok {
				w.shared = append(w.shared, certificate.Shared{ID: c.ID, Name: c.Name, Spec: s})
			}
		}
		if w.keys, err = revision.KeysConfirmed(ctx, tx); err != nil {
			return err
		}
		if w.proofs, err = revision.Proofs(ctx, tx); err != nil {
			return err
		}
		for i := range w.byDomain[domain] {
			r := &w.byDomain[domain][i]
			rows, err := tx.CloudflareRecordsOf(ctx, r.res.ID)
			if err != nil {
				return err
			}
			for j := range rows {
				if row := &rows[j]; strings.EqualFold(strings.TrimSuffix(row.Name, "."), domain) && (row.Type == "A" || row.Type == "AAAA") {
					w.records = append(w.records, *row)
				}
			}
			if w.serviceID == "" && r.spec.GetService() != "" {
				svc, err := tx.GetResource(ctx, "service", r.res.Scope, r.spec.GetService())
				if err == nil {
					w.serviceID = svc.ID
				} else if !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
		}
		// Every holder a route of the domain could take on any of its servers.
		holders := []string{certificate.FleetHolder(domain)}
		for i := range w.byDomain[domain] {
			holders = append(holders, w.byDomain[domain][i].placed...)
		}
		for _, c := range w.shared {
			holders = append(holders, c.ID)
		}
		if w.holdings, err = certificates.Holdings(ctx, tx, holders); err != nil {
			return err
		}
		for i := range w.byDomain[domain] {
			if w.byDomain[domain][i].spec.GetFleet().GetOwnerDns() {
				d, err := tx.OwnerDNS(ctx, domain)
				if err != nil {
					return err
				}
				w.stored = &d
				break
			}
		}
		return nil
	})
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, fmt.Errorf("couldn't read the routes to trace: %w", err))
	}
	return w, nil
}

// tracer computes one trace.
type tracer struct {
	h      *Handler
	w      *traceWorld
	admin  bool
	now    time.Time
	domain string
	routes []tracedRoute
	// caller is who asks; nil for a call with none, which may read everything.
	caller *place.Caller
	// paths are the private network's selected paths, read once.
	paths map[string]map[string]string
	// dnsAddress and dnsServer are what a DNS problem names.
	dnsAddress, dnsServer string
	// owner are the route servers' owner-DNS rows, for records you keep.
	owner map[string]*dockwellv1.OwnerDnsServer
	// judged says the DNS answer was read conclusively, so only the ingress
	// servers it reaches are judged.
	judged bool
}

func (t *tracer) run(ctx context.Context, path string, plain bool) *dockwellv1.RequestTrace {
	out := &dockwellv1.RequestTrace{Domain: t.domain, Path: path, PlainHttp: plain && t.routes[0].spec.GetTls() == ""}
	out.OwnerDns = slices.ContainsFunc(t.routes, func(r tracedRoute) bool { return r.spec.GetFleet().GetOwnerDns() })
	out.DnsMode = t.dnsMode()
	out.ServiceId, out.EnvironmentId = t.w.serviceID, t.routes[0].res.Scope
	servers := t.servers()
	ingress := t.ingressServers()
	fleet := slices.ContainsFunc(t.routes, func(r tracedRoute) bool { return r.spec.GetFleet() != nil })

	var reading *fleetingress.PublicReading
	if t.h.Fleet != nil {
		reading = t.h.Fleet.Reading
	}
	// Admission: the first new piece of work this trace would start, a DNS reading
	// or a status read, takes one count, under the lock that starts it; work it
	// shares, or finds fresh, costs nothing. Refused, nothing new starts.
	user := ""
	if t.caller != nil {
		user = t.caller.UserID
	}
	var admitOnce sync.Once
	var admitted bool
	var until time.Time
	admit := func() bool {
		admitOnce.Do(func() { admitted, until = t.h.traceLimits.take(user, t.now) })
		return admitted
	}

	// DNS and every status, side by side, within the deadline.
	var dns fleetingress.Reading
	var haveDNS, dnsPending, refused bool
	statuses := map[string]fleetingress.Status{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	if reading.CanRead() {
		wg.Go(func() {
			r, outcome := reading.Get(ctx, t.domain, admit)
			mu.Lock()
			defer mu.Unlock()
			switch outcome {
			case fleetingress.Got:
				dns, haveDNS = r, true
			case fleetingress.Waited:
				dnsPending = true
			case fleetingress.Refused:
				refused = true
			}
		})
	}
	if fleet {
		for _, s := range ingress {
			wg.Go(func() {
				st, no := t.h.Fleet.AdmittedStatus(ctx, s, admit)
				mu.Lock()
				statuses[s] = st
				refused = refused || no
				mu.Unlock()
			})
		}
	}
	wg.Wait()
	if refused {
		out.LimitedUntil = timestamppb.New(until)
	}
	if !haveDNS && !dnsPending {
		// Before #1275, while limited: the last reading kept, or the one stored for
		// owner-kept records, marked as such, at the time it was taken.
		out.DnsStored = true
		if r, ok := reading.Last(t.domain); ok {
			dns, haveDNS = r, true
		} else if d := t.w.stored; d != nil && d.Conclusive > 0 {
			dns = fleetingress.Reading{Addresses: map[string]uint32{}, Conclusive: true, At: time.UnixMilli(d.Conclusive)}
			for a, o := range d.Addresses {
				if o.InReading {
					dns.Addresses[a] = o.TTL
				}
			}
			haveDNS = true
		}
	}
	if haveDNS {
		out.ReadAt = timestamppb.New(dns.At)
	}

	if out.GetDnsMode() == dockwellv1.TraceDnsMode_TRACE_DNS_MODE_OWNER {
		t.owner = t.ownerRows(servers, ingress)
		out.OwnerRecords = t.ownerRecords(t.owner, ingress)
	}
	answered := t.dnsStep(out, dns, haveDNS, dnsPending, servers, ingress)
	if st := out.GetSteps()[len(out.GetSteps())-1]; st.GetState() == dockwellv1.TraceState_TRACE_STATE_OK || st.GetState() == dockwellv1.TraceState_TRACE_STATE_PROBLEM {
		t.judged = st.GetProblem() != dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_NO_ANSWER
	}
	routeStep, answering := t.routeStep(out, path)
	out.Steps = append(out.Steps, routeStep)

	for _, s := range ingress {
		srv := servers[s]
		ti := &dockwellv1.TraceIngress{ServerId: s, ServerName: srv.GetName(), Region: srv.GetLabels()[fleetingress.RegionLabel]}
		var reached []netip.Addr
		for _, a := range publicAddrs(srv) {
			if answered[a.String()] {
				reached = append(reached, a)
				if shown := t.shown(a.String()); shown != "" {
					ti.Addresses = append(ti.Addresses, shown)
				}
			}
		}
		ti.Reached = len(reached) > 0
		st, hasStatus := statuses[s]
		if hasStatus && !st.ReadAt.IsZero() {
			ti.StatusReadAt = timestamppb.New(st.ReadAt)
		}
		ti.Steps = append(ti.Steps, t.ingressStep(srv, st, fleet, reached), t.certificateStep(ctx, srv, answering))
		if answering != nil && answering.spec.GetRedirect() == nil && answering.spec.GetHostPort() == 0 {
			ti.Steps = append(ti.Steps, t.replicaStep(ctx, out, srv, st, fleet, answering))
		}
		ti.State = worst(ti.Steps)
		out.Ingress = append(out.Ingress, ti)
	}
	slices.SortStableFunc(out.Ingress, func(a, b *dockwellv1.TraceIngress) int {
		if a.GetReached() != b.GetReached() {
			if a.GetReached() {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(rank(b.GetState()), rank(a.GetState())); c != 0 {
			return c
		}
		return cmp.Compare(a.GetServerName(), b.GetServerName())
	})
	if answering != nil && answering.spec.GetRedirect() == nil && answering.spec.GetHostPort() == 0 {
		t.unknown(out, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_APP_ANSWER, "", "", time.Time{})
	}
	if t.routes[0].spec.GetTls() == "" {
		// The record keeper's look proves a valid certificate, not which.
		t.unknown(out, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_PRESENTED_CERTIFICATE, "", "", time.Time{})
	}
	out.Result = t.result(out)
	return out
}

// servers are the fleet's servers by ID.
func (t *tracer) servers() map[string]*dockwellv1.Server {
	out := map[string]*dockwellv1.Server{}
	if t.h.Fleet != nil && t.h.Fleet.Servers != nil {
		for _, s := range t.h.Fleet.Servers() {
			out[s.GetId()] = s
		}
		return out
	}
	for i := range t.routes {
		for _, id := range t.routes[i].placed {
			if t.h.servers == nil {
				out[id] = &dockwellv1.Server{Id: id, Name: id}
				continue
			}
			if s, err := t.h.servers.Get(id); err == nil {
				out[id] = s
			}
		}
	}
	return out
}

// ingressServers are the servers the domain's routes are on.
func (t *tracer) ingressServers() []string {
	var out []string
	for i := range t.routes {
		for _, s := range t.routes[i].placed {
			if !slices.Contains(out, s) {
				out = append(out, s)
			}
		}
	}
	slices.Sort(out)
	return out
}

func publicAddrs(s *dockwellv1.Server) []netip.Addr {
	var out []netip.Addr
	for _, p := range []*dockwellv1.PublicAddress{s.GetNetwork().GetIpv4(), s.GetNetwork().GetIpv6()} {
		if a, err := netip.ParseAddr(p.GetAddress()); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out
}

func (t *tracer) unknown(out *dockwellv1.RequestTrace, kind dockwellv1.TraceUnknownKind, server, name string, since time.Time) {
	for _, u := range out.GetUnknowns() {
		if u.GetKind() == kind && u.GetServerId() == server {
			return
		}
	}
	u := &dockwellv1.TraceUnknown{Kind: kind, ServerId: server, ServerName: name}
	if !since.IsZero() {
		u.Since = timestamppb.New(since)
	}
	out.Unknowns = append(out.Unknowns, u)
}

// ownerRows are the route servers' rows for a domain whose records you keep,
// built as Traffic path builds them (fleetingress.OwnerServer), so what the trace
// asks the owner to set, and expects in DNS, is what Traffic path says.
func (t *tracer) ownerRows(servers map[string]*dockwellv1.Server, ingress []string) map[string]*dockwellv1.OwnerDnsServer {
	leaving := map[string]bool{}
	for i := range t.routes {
		for _, l := range t.routes[i].spec.GetFleet().GetLeaving() {
			leaving[l.GetServerId()] = true
		}
	}
	var ready func(string, string) bool
	if t.h.Fleet != nil && t.h.Fleet.Owner != nil {
		ready = t.h.Fleet.Owner.Ready
	}
	// Failing looks count once the domain has a certificate, as Traffic path has it.
	_, certified := t.w.holdings[certificate.FleetHolder(t.domain)]
	out := map[string]*dockwellv1.OwnerDnsServer{}
	for _, id := range ingress {
		if srv := servers[id]; srv != nil {
			out[id] = fleetingress.OwnerServer(srv, t.domain, leaving[id], t.w.keys, ready, publicAddrs(srv), t.h.Fleet.FamilyStanding, certified)
		}
	}
	return out
}

// ownerRecords are the records to set, as zone-file lines.
func (t *tracer) ownerRecords(rows map[string]*dockwellv1.OwnerDnsServer, ingress []string) []string {
	var out []string
	for _, id := range ingress {
		row := rows[id]
		if row == nil {
			continue
		}
		for _, ip := range row.GetAddresses() {
			if !fleetingress.OwnerRecordEligible(row, ip) {
				continue
			}
			typ := "A"
			if a, err := netip.ParseAddr(ip); err == nil && a.Is6() {
				typ = "AAAA"
			}
			out = append(out, t.domain+". 60 IN "+typ+" "+ip)
		}
	}
	return out
}

// dnsMode is who keeps the domain's records: Dockwell at a provider, its owner
// for a fleet domain with no connected zone, or its owner pointing it at its one
// server.
func (t *tracer) dnsMode() dockwellv1.TraceDnsMode {
	switch {
	case slices.ContainsFunc(t.routes, func(r tracedRoute) bool { return r.spec.GetFleet().GetOwnerDns() }):
		return dockwellv1.TraceDnsMode_TRACE_DNS_MODE_OWNER
	case len(t.w.records) > 0, slices.ContainsFunc(t.routes, func(r tracedRoute) bool { return r.spec.GetFleet() != nil }):
		// A fleet domain's records are a connected provider's, as ADR 0120 has it.
		return dockwellv1.TraceDnsMode_TRACE_DNS_MODE_KEPT
	}
	return dockwellv1.TraceDnsMode_TRACE_DNS_MODE_POINTED
}

// kept are the records Dockwell keeps published for the domain, by address.
func (t *tracer) kept() map[string]store.CloudflareRecord {
	out := map[string]store.CloudflareRecord{}
	for i := range t.w.records {
		r := &t.w.records[i]
		if r.State != store.CloudflarePublished {
			continue
		}
		if a, err := netip.ParseAddr(r.Content); err == nil {
			out[a.Unmap().String()] = *r
		} else {
			out[r.Content] = *r
		}
	}
	return out
}

// hasRecord says whether Dockwell keeps any record, in any state, of a server's
// address of a's family: withdrawn or held, it isn't expected in DNS.
func (t *tracer) hasRecord(server string, a netip.Addr) bool {
	typ := "A"
	if a.Is6() {
		typ = "AAAA"
	}
	return slices.ContainsFunc(t.w.records, func(r store.CloudflareRecord) bool {
		return r.Type == typ && (r.ServerID == server || r.ServerID == "")
	})
}

func familyOf(a netip.Addr) fleetingress.Family {
	if a.Is6() {
		return fleetingress.IPv6
	}
	return fleetingress.IPv4
}

// dnsStep is what public DNS gives, each address with its server, judged against
// the route's own servers, per address family: by the records Dockwell keeps
// where it keeps them, by whether each server serves the domain at that family
// otherwise, and through Cloudflare's proxy only where Dockwell's records are
// proxied. It returns the addresses the request can reach.
func (t *tracer) dnsStep(out *dockwellv1.RequestTrace, dns fleetingress.Reading, have, pending bool, servers map[string]*dockwellv1.Server, ingress []string) map[string]bool {
	step := &dockwellv1.TraceStep{Kind: dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS}
	answered := map[string]bool{}
	defer func() { out.Steps = append(out.Steps, step) }()
	switch {
	case pending:
		step.State = dockwellv1.TraceState_TRACE_STATE_PENDING
		return answered
	case !have:
		step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
		t.unknown(out, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_DNS_NOT_READ, "", "", time.Time{})
		return answered
	}
	owner := map[string]*dockwellv1.Server{}
	for _, s := range servers {
		for _, a := range publicAddrs(s) {
			owner[a.String()] = s
		}
	}
	addrs := make([]string, 0, len(dns.Addresses))
	for a := range dns.Addresses {
		if ip, err := netip.ParseAddr(a); err == nil {
			a = ip.Unmap().String()
		}
		addrs = append(addrs, a)
	}
	slices.Sort(addrs)
	for _, a := range addrs {
		ta := &dockwellv1.TraceAddress{Address: t.shown(a)}
		ta.Private = ta.GetAddress() == ""
		if s := owner[a]; s != nil {
			ta.ServerId, ta.ServerName = s.GetId(), s.GetName()
		}
		step.Addresses = append(step.Addresses, ta)
	}
	if !dns.Conclusive {
		step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
		t.unknown(out, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_DNS_INCONCLUSIVE, "", "", dns.At)
		return answered
	}
	step.State = dockwellv1.TraceState_TRACE_STATE_OK
	problem := func(p dockwellv1.TraceProblem, address, server string) {
		if step.GetState() == dockwellv1.TraceState_TRACE_STATE_PROBLEM {
			return
		}
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, p
		t.dnsAddress, t.dnsServer = address, server
	}
	if len(addrs) == 0 {
		problem(dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_NO_ANSWER, "", "")
		return answered
	}
	kept := t.kept()
	onRoute := func(id string) bool { return slices.Contains(ingress, id) }
	proxied := false
	for k := range kept {
		proxied = proxied || kept[k].Proxied
	}
	if proxied {
		// Dockwell's records are proxied, so DNS answers with Cloudflare's own
		// addresses; one that isn't Cloudflare's means the records drifted.
		for _, a := range addrs {
			if ip, err := netip.ParseAddr(a); err != nil || !isCloudflare(ip) {
				problem(dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_PROXY_DRIFT, a, owner[a].GetName())
				return answered
			}
		}
		// Cloudflare's proxy sends on to the servers whose proxied records
		// Dockwell keeps.
		for k := range kept {
			r := kept[k]
			if !r.Proxied {
				continue
			}
			id := r.ServerID
			if id == "" && len(ingress) == 1 {
				id = ingress[0]
			}
			if onRoute(id) {
				for _, a := range publicAddrs(servers[id]) {
					if familyOf(a) == fleetingress.IPv4 && r.Type == "A" || familyOf(a) == fleetingress.IPv6 && r.Type == "AAAA" {
						answered[a.String()] = true
					}
				}
			}
		}
		return answered
	}
	for _, a := range addrs {
		s := owner[a]
		switch {
		case s == nil:
			problem(dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_FOREIGN, a, "")
		case !onRoute(s.GetId()):
			problem(dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_NOT_INGRESS, a, s.GetName())
		default:
			answered[a] = true
		}
	}
	mode := out.GetDnsMode()
	for _, id := range ingress {
		srv := servers[id]
		own := publicAddrs(srv)
		if mode == dockwellv1.TraceDnsMode_TRACE_DNS_MODE_POINTED {
			// A domain on one server you point yourself: one of its addresses will do.
			if len(own) > 0 && !slices.ContainsFunc(own, func(a netip.Addr) bool { return answered[a.String()] }) {
				problem(dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_MISSING_SERVER, own[0].String(), srv.GetName())
			}
			continue
		}
		for _, a := range own {
			// Expected where Dockwell keeps a published record of it, or, where it
			// keeps none for this server and family yet, where the server serves the
			// domain at that family; for records you keep, where ADR 0143 says to
			// keep one (fleetingress.OwnerRecordEligible).
			var expected bool
			if mode == dockwellv1.TraceDnsMode_TRACE_DNS_MODE_OWNER {
				expected = t.owner[id] != nil && fleetingress.OwnerRecordEligible(t.owner[id], a.String())
			} else if _, expected = kept[a.String()]; !expected && !t.hasRecord(id, a) {
				healthy, known := t.h.Fleet.FamilyStanding(id, t.domain, familyOf(a))
				expected = known && healthy
			}
			if expected && !answered[a.String()] {
				problem(dockwellv1.TraceProblem_TRACE_PROBLEM_DNS_MISSING_SERVER, a.String(), srv.GetName())
				step.Addresses = append(step.Addresses, &dockwellv1.TraceAddress{ServerId: id, ServerName: srv.GetName()})
			}
		}
	}
	return answered
}

// answeringRoute is the route of a domain that answers a path, by the longest path,
// as Caddy matches, exact host only.
func answeringRoute(routes []tracedRoute, path string) *tracedRoute {
	var best *tracedRoute
	for i := range routes {
		r := &routes[i]
		if !route.Covers(r.spec, path) {
			continue
		}
		if best == nil || len(r.spec.GetPath()) > len(best.spec.GetPath()) ||
			len(r.spec.GetPath()) == len(best.spec.GetPath()) && r.res.ID < best.res.ID {
			best = r
		}
	}
	return best
}

func traceRoute(r *tracedRoute) *dockwellv1.TraceRoute {
	tr := &dockwellv1.TraceRoute{
		Path: r.spec.GetPath(), Service: r.spec.GetService(), Environment: r.env, Project: r.project,
		SignIn:            r.spec.GetAccess().GetSignIn() != nil || len(r.spec.GetAccess().GetUsers()) > 0,
		Allow:             len(r.spec.GetAccess().GetAllow()) > 0,
		RequestsPerMinute: r.spec.GetRateLimit().GetRequestsPerMinute(),
		HostPort:          r.spec.GetHostPort(),
	}
	if d := r.spec.GetRedirect(); d != nil {
		tr.RedirectTo = d.GetTo()
		tr.RedirectStatus = 301
		if d.GetTemporary() {
			tr.RedirectStatus = 302
		}
		tr.Service = ""
	}
	return tr
}

// routeStep is the route that answers the path, its own answers told apart from
// the app's, and any redirects followed to a domain the caller can read.
func (t *tracer) routeStep(out *dockwellv1.RequestTrace, rawPath string) (*dockwellv1.TraceStep, *tracedRoute) {
	step := &dockwellv1.TraceStep{Kind: dockwellv1.TraceStepKind_TRACE_STEP_KIND_ROUTE, State: dockwellv1.TraceState_TRACE_STATE_OK}
	path := strings.TrimSuffix(route.AsMatched(rawPath), "/")
	r := answeringRoute(t.routes, path)
	if r == nil {
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_NONE
		return step, nil
	}
	step.Route = traceRoute(r)
	note := func(p dockwellv1.TraceProblem) {
		if step.State == dockwellv1.TraceState_TRACE_STATE_OK {
			step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_NOTE, p
		}
	}
	switch {
	case step.Route.GetSignIn():
		note(dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_SIGN_IN)
	case step.Route.GetAllow():
		note(dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_ALLOW)
	case step.Route.GetRequestsPerMinute() > 0:
		note(dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_RATE_LIMIT)
	case step.Route.GetHostPort() > 0:
		note(dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_HOST_PORT)
	}
	// Redirects, each hop checked for the caller's rights before it's read.
	cur, curPath := r, path
	for hop := 0; cur.spec.GetRedirect() != nil; hop++ {
		host, landed := route.Follow(cur.spec, curPath)
		th := &dockwellv1.TraceHop{Url: "https://" + host + cmp.Or(landed, "/"), Domain: host}
		out.Hops = append(out.Hops, th)
		if hop == traceMaxHops {
			th.Stopped = dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_TOO_MANY
			step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_TOO_MANY
			break
		}
		there := t.w.byDomain[host]
		readable := len(there) > 0 && (t.admin || mayReadIn(t, there[0].projectID))
		if !readable {
			// A domain Dockwell doesn't serve, or one the caller can't read, isn't
			// followed, and nothing of it is said.
			th.Stopped = dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_ELSEWHERE
			note(dockwellv1.TraceProblem_TRACE_PROBLEM_REDIRECT_ELSEWHERE)
			break
		}
		next := answeringRoute(there, landed)
		if next == nil {
			th.Stopped = dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_NONE
			step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_ROUTE_NONE
			break
		}
		th.Route = traceRoute(next)
		cur, curPath = next, landed
	}
	return step, r
}

// mayReadIn is mayRead for a hop, from the grants the request came with.
func mayReadIn(t *tracer, project string) bool {
	return t.caller == nil || project != "" && place.Holds(t.caller.Grants, place.Place{Project: project}) != ""
}
