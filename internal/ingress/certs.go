// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/lazyre"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
)

// CertPhase is where a certificate stands.
type CertPhase int

// Certificate phases.
const (
	CertPending CertPhase = iota
	CertIssued
	CertFailed
)

// Problem is why a certificate failed.
type Problem int

// Problems.
const (
	ProblemNone Problem = iota
	ProblemDNS
	ProblemConnection
	ProblemWrongServer
	ProblemRateLimited
	ProblemCAA
	ProblemRefused
	// ProblemCantReachCA is this server failing to reach the certificate
	// authority at all, so nothing about the domain is known yet.
	ProblemCantReachCA
	ProblemOther
)

// CertState is where a domain's certificate stands on the proxy.
type CertState struct {
	Phase CertPhase
	// Problem and Detail say why the last try failed, Detail in the
	// certificate authority's words. They can go with an issued certificate,
	// when renewing it fails while it still serves.
	Problem Problem
	Detail  string
	// NotAfter is when an issued certificate expires.
	NotAfter time.Time
	// NotBefore is when an issued certificate became valid.
	NotBefore time.Time
	// Issuer, Subject and SANs describe the active leaf certificate.
	Issuer, Subject string
	SANs            []string
	// Custom is true when an operator uploaded a custom certificate for this domain.
	Custom bool
	// None says it has no certificate and asks for none, as TLS ends before this
	// server. Phase says nothing then.
	None bool
	// ByDNS names the certificate by DNS that serves it, if one does, and Warning
	// says what's wrong with it, such as its nearing its end unrenewed (ADR 0088).
	ByDNS   string
	Warning string
}

// acmeProblem finds an ACME problem type (RFC 8555) in what a proxy logs,
// which goes by type, as the wording varies by certificate authority and the
// type doesn't.
var acmeProblem = lazyre.Regexp(`urn:ietf:params:acme:error:([A-Za-z]+)(?: - )?(.*)`)

// ClassifyFailure reads a proxy's word on a failed try. A try cancelled by a
// reload, which starts it again, isn't a failure, and says false.
func ClassifyFailure(text string) (Problem, string, bool) {
	if strings.Contains(text, "context canceled") {
		return ProblemNone, "", false
	}
	const limit = 400
	m := acmeProblem().FindStringSubmatch(text)
	if m == nil {
		if cantReachCA(text) {
			return ProblemCantReachCA, cut(text, limit), true
		}
		return ofWords(text), cut(text, limit), true
	}
	detail := cut(strings.TrimSpace(m[2]), limit)
	switch m[1] {
	case "dns":
		return ProblemDNS, detail, true
	case "connection", "tls":
		return ProblemConnection, detail, true
	case "unauthorized", "incorrectResponse":
		return ProblemWrongServer, detail, true
	case "rateLimited":
		return ProblemRateLimited, detail, true
	case "caa":
		return ProblemCAA, detail, true
	case "rejectedIdentifier":
		return ProblemRefused, detail, true
	}
	return ofWords(detail), detail, true
}

// dnsWords are how a certificate authority says DNS failed under a problem
// type that doesn't, as Pebble says "malformed".
var dnsWords = []string{"could not resolve", "error occurred while resolving", "nxdomain", "no valid a records", "no such host", "dns problem", "servfail"}

// localWords are what this server's own request to the certificate authority
// fails with, which never carries an ACME problem type: the authority didn't
// answer, so it has said nothing of the domain. Each is a part of a Go network
// error, or of what the ACME client wraps one in.
var localWords = []string{"dial tcp", "dial udp", "lookup ", "connection refused", "connection reset", "network is unreachable", "no route to host", "i/o timeout", "tls handshake", "x509:", "performing request", "making new acme client", "registering account"}

// cantReachCA reports a failure of this server's own request to the
// certificate authority. It is asked only of words with no ACME problem type,
// so a resolver failure here isn't blamed on the domain's DNS.
func cantReachCA(text string) bool {
	lower := strings.ToLower(text)
	return slices.ContainsFunc(localWords, func(w string) bool { return strings.Contains(lower, w) })
}

// lookupFailed are how a certificate authority says its DNS lookup broke, as
// opposed to finding no record: the domain's nameservers didn't answer, so no
// A record would help.
var lookupFailed = []string{"servfail", "looking up caa", "timeout", "refused", "nameservers may be malfunctioning"}

func dnsLookupFailed(detail string) bool {
	lower := strings.ToLower(detail)
	return slices.ContainsFunc(lookupFailed, func(w string) bool { return strings.Contains(lower, w) })
}

// ofWords is the problem a message without a telling type describes.
func ofWords(text string) Problem {
	lower := strings.ToLower(text)
	if slices.ContainsFunc(dnsWords, func(w string) bool { return strings.Contains(lower, w) }) {
		return ProblemDNS
	}
	return ProblemOther
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// certMessage says where a certificate stands, for people: what is happening
// or went wrong, what follows, and how to fix it.
func certMessage(domain string, st CertState, check *resource.DomainCheck) string {
	retry := "Dockwell tries again by itself."
	switch {
	case st.Warning != "":
		return st.Warning
	case st.None:
		return "None: TLS ends before this server, so it has no certificate here and asks for none."
	case st.Phase == CertIssued && st.Problem == ProblemNone:
		return ""
	case st.Phase == CertIssued:
		return fmt.Sprintf("Renewing the certificate for %s failed, though the one it has still serves for %s. %s %s",
			domain, daysLeft(time.Until(st.NotAfter)), upperFirst(problemWords(domain, st, check)), retry)
	case st.Phase == CertPending:
		if check != nil && check.Proxied {
			return fmt.Sprintf("DNS for %s points at Cloudflare's proxy, which can block the certificate authority's check, so its certificate may not come and it may not answer over HTTPS here. Set the record to DNS only, and Dockwell tries as soon as it sees it.", domain)
		}
		if check != nil && check.State == resource.DomainNoRecord {
			return fmt.Sprintf("%s has no DNS record yet, so its certificate can't come and it doesn't answer over HTTPS. %s Dockwell tries as soon as it sees the record.", domain, pointHere(check))
		}
		if check != nil && check.State == resource.DomainElsewhere {
			return fmt.Sprintf("DNS for %s points at %s, not this server, so its certificate can't come and it doesn't answer over HTTPS here. %s Dockwell tries as soon as it sees the record.",
				domain, human.List(check.Found), pointHere(check))
		}
		return fmt.Sprintf("Getting a certificate for %s. It answers over HTTPS once that's done, which usually takes under a minute.", domain)
	}
	return fmt.Sprintf("%s doesn't answer over HTTPS yet: %s %s", domain, problemWords(domain, st, check), retry)
}

// problemWords says what went wrong, and how to fix it.
func problemWords(domain string, st CertState, check *resource.DomainCheck) string {
	switch st.Problem {
	case ProblemCantReachCA:
		return fmt.Sprintf("this server couldn't reach the certificate authority: %s Nothing is known yet about %s, so its DNS may be fine. Check this server's own DNS resolver and outbound network.", sentence(st.Detail), domain)
	case ProblemDNS:
		if dnsLookupFailed(st.Detail) {
			return fmt.Sprintf("the certificate authority's DNS lookup for %s failed: %s Check that the domain's nameservers answer; adding an A record won't help until they do.", domain, sentence(st.Detail))
		}
		return fmt.Sprintf("the certificate authority couldn't find %s in DNS. %s", domain, pointHere(check))
	case ProblemConnection:
		return connectionWords(domain, check)
	case ProblemWrongServer:
		return fmt.Sprintf("something other than this server answered for %s. %s If a CDN or another proxy is in front, turn it off until the certificate comes.", domain, pointHere(check))
	case ProblemRateLimited:
		return fmt.Sprintf("the certificate authority's rate limit was hit: %s Wait until it lifts.", sentence(st.Detail))
	case ProblemCAA:
		return fmt.Sprintf("a CAA record on %s forbids this certificate authority. Add one that allows it, such as issue \"letsencrypt.org\", or remove the record.", domain)
	case ProblemRefused:
		return fmt.Sprintf("the certificate authority won't issue for %s: %s Choose another name.", domain, sentence(st.Detail))
	case ProblemNone, ProblemOther:
	}
	return fmt.Sprintf("the certificate authority couldn't issue it: %s Clients can't use this certificate for HTTPS. If this goes on, read Caddy's log with %s.", sentence(st.Detail), LogCommand)
}

// connectionWords say what's likely in the way of the certificate authority reaching
// this server. Behind NAT that's a cloud's firewalls or a router's forward, and under
// carrier-grade NAT nothing here can open a way in at all.
func connectionWords(domain string, check *resource.DomainCheck) string {
	lead := fmt.Sprintf("the certificate authority couldn't reach this server for %s on port 80 or 443", domain)
	own := check.Own()
	switch {
	case check != nil && check.Firewalls != "":
		return lead + ". " + check.Firewalls
	case check != nil && check.Carrier, resource.BehindCarrierNAT(own):
		return lead + ". It's behind carrier-grade NAT, so no forwarded port can reach it, and a tunnel is the way."
	case check.BehindNAT():
		words := lead + ". It has only private addresses, so it's behind NAT, and two firewalls can each stop this: the cloud provider's and the machine's own, such as ufw or iptables. Open both ports in each."
		if to := resource.ForwardTo(own); len(to) > 0 {
			words += " Behind a home or office router, forward both to this machine's private address, " + human.Either(to) + "."
		}
		return words
	}
	return lead + ", which a firewall often blocks. Open both, in the server's firewall and at your provider."
}

// offWords say what a route's domain can do instead, when its certificate can't
// come because something in front of the server answers for it. They aren't for
// the panel's own domain, which can't be served this way.
const offWords = "If this server sits behind a tunnel, or a proxy that ends TLS, it needs no certificate: set tls to off on its routes."

// routeCertMessage is certMessage for a route's domain, which also says when the
// setting for a server behind a tunnel or a proxy may be the fix. A limit, a CAA
// record and a refused name aren't what a tunnel causes.
func routeCertMessage(domain string, st CertState, check *resource.DomainCheck) string {
	msg := certMessage(domain, st, check)
	switch {
	case st.None, msg == "", st.ByDNS != "":
		return msg
	case st.Phase == CertPending:
		if check == nil || (check.State != resource.DomainElsewhere && !check.Proxied) {
			return msg
		}
	case st.Problem == ProblemRateLimited, st.Problem == ProblemCAA, st.Problem == ProblemRefused:
		return msg
	}
	return msg + " " + offWords
}

func pointHere(check *resource.DomainCheck) string { return check.PointHere() }

// upperFirst starts a sentence made of words that may follow a colon elsewhere.
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

func sentence(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "it gave no reason."
	}
	if !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}

var phases = map[CertPhase]dockwellv1.CertificateState{
	CertPending: dockwellv1.CertificateState_CERTIFICATE_STATE_PENDING,
	CertIssued:  dockwellv1.CertificateState_CERTIFICATE_STATE_ISSUED,
	CertFailed:  dockwellv1.CertificateState_CERTIFICATE_STATE_FAILED,
}

var problems = map[Problem]dockwellv1.CertificateProblem{
	ProblemNone:        dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_UNSPECIFIED,
	ProblemDNS:         dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_DNS,
	ProblemConnection:  dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_CONNECTION,
	ProblemWrongServer: dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_WRONG_SERVER,
	ProblemRateLimited: dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_RATE_LIMITED,
	ProblemCAA:         dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_CAA,
	ProblemRefused:     dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_REFUSED,
	ProblemCantReachCA: dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_CANT_REACH_CA,
	ProblemOther:       dockwellv1.CertificateProblem_CERTIFICATE_PROBLEM_OTHER,
}

// statusBoard is what the agent last said of each domain, and tells the agent
// when it changes.
type statusBoard struct {
	mu      sync.Mutex
	list    []*dockwellv1.DomainStatus
	checks  map[string]*resource.DomainCheck
	checked map[string]time.Time
	// expires is when each domain's certificate last read as expiring, which shows
	// a new one.
	expires map[string]time.Time
	signal  chan struct{}
	// panel is what was last logged of the panel's own certificate.
	panel string
	// problem is why the ingress isn't serving, as Reconcile last found it.
	problem *problem
	// outdated is whether the proxy read as outdated when it was last looked at.
	outdated bool
	// ownPorts is what was last logged of routes to ports Dockwell listens on.
	ownPorts string
	// restarts is how many times the proxy had been started again when it was
	// last looked at, once restartsKnown.
	restarts      int
	restartsKnown bool
	// ingress is what was last published of the ingress.
	ingress *dockwellv1.IngressStatus
	// known is what the control plane said of this server's public addresses
	// (SetPublicAddress).
	known *agentv1.PublicAddress
}

// problem is why a server's ingress isn't serving.
type problem struct {
	kind               dockwellv1.IngressProblem
	message            string
	holders            []string
	portHolders        []*dockwellv1.IngressPortHolder
	conflictingNetwork string
}

// report keeps why the ingress isn't serving, or nil once it is.
func (m *Manager) report(p *problem) {
	m.status.mu.Lock()
	defer m.status.mu.Unlock()
	m.status.problem = p
}

// Ingress is where this server's ingress stands, or nil for a server with no
// routes, whose ports nothing here wants.
func (m *Manager) Ingress() *dockwellv1.IngressStatus {
	m.status.mu.Lock()
	defer m.status.mu.Unlock()
	return m.status.ingress
}

// publishIngress reads where the ingress stands, and signals if that changed.
func (m *Manager) publishIngress(ctx context.Context) {
	var out *dockwellv1.IngressStatus
	if Active(m.Dir) {
		st, err := m.Proxy.Status(ctx)
		if err != nil {
			return // Docker is down, and the agent says so already
		}
		out = &dockwellv1.IngressStatus{
			Proxy: m.Proxy.Name(), Running: st.Running, Outdated: st.Outdated, Version: st.Version, PinnedVersion: st.Pinned,
			HasLog: proto.Bool(st.Exists),
		}
		m.status.mu.Lock()
		p := m.status.problem
		m.status.mu.Unlock()
		switch {
		case p != nil:
			out.Problem, out.Message, out.Holders = p.kind, p.message, p.holders
			out.PortHolders, out.ConflictingNetwork = p.portHolders, p.conflictingNetwork
		case !st.Running:
			out.Problem = dockwellv1.IngressProblem_INGRESS_PROBLEM_NOT_RUNNING
			out.Message = StoppedMessage(m.Proxy.Name())
		}
	}
	b := &m.status
	b.mu.Lock()
	defer b.mu.Unlock()
	if proto.Equal(b.ingress, out) {
		return
	}
	b.ingress = out
	if b.signal == nil {
		b.signal = make(chan struct{}, 1)
	}
	select {
	case b.signal <- struct{}{}:
	default:
	}
}

func (s *statusBoard) changed() chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.signal == nil {
		s.signal = make(chan struct{}, 1)
	}
	return s.signal
}

// publish keeps a new list, and signals if it differs.
func (s *statusBoard) publish(list []*dockwellv1.DomainStatus) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.EqualFunc(s.list, list, func(a, b *dockwellv1.DomainStatus) bool { return proto.Equal(a, b) }) {
		return
	}
	s.list = list
	if s.signal == nil {
		s.signal = make(chan struct{}, 1)
	}
	select {
	case s.signal <- struct{}{}:
	default:
	}
}

// Domains is where each of this server's routes' domains stands, sorted.
func (m *Manager) Domains() []*dockwellv1.DomainStatus {
	m.status.mu.Lock()
	defer m.status.mu.Unlock()
	return slices.Clone(m.status.list)
}

// DomainsChanged signals when Domains differs from the last time it did.
func (m *Manager) DomainsChanged() <-chan struct{} { return m.status.changed() }

// Timing of watching certificates: quick while one is on its way, as that is
// when someone is waiting for it.
const (
	watchPending = 5 * time.Second
	watchSettled = time.Minute
	// dnsEvery is how often DNS is read for a domain without a certificate.
	dnsEvery = 30 * time.Second
	// IssuedDNSEvery is how often DNS is read for one with a certificate, as what
	// that proves goes stale as a record moves (ADR 0034).
	IssuedDNSEvery = 6 * time.Hour
	// rereadsPerWatch bounds how many of those one pass makes, as they run one after
	// another and a server's domains can come due together. At one pass a minute that
	// gets through 3,600 domains in IssuedDNSEvery, with 1,000 the most a server takes.
	rereadsPerWatch = 10
)

// Watch keeps Domains up to date until ctx is done.
func (m *Manager) Watch(ctx context.Context) {
	for {
		wait := watchSettled
		if m.watchOnce(ctx) {
			wait = watchPending
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		case <-m.watchWakes():
		}
	}
}

// watchWakes signals Watch to read again now, as someone waits on what a route that
// has just changed says of itself, and a settled server otherwise waits a minute.
func (m *Manager) watchWakes() chan struct{} {
	m.wakesOnce.Do(func() { m.wakes = make(chan struct{}, 1) })
	return m.wakes
}

// SetPublicAddress keeps what the control plane knows of this server's public
// addresses, and has what's said of a domain with no certificate read again by it, as
// its record may now read as pointing here. One with a certificate waits for its next
// read: what it says doesn't hang on what's known, and it proves nothing new by being
// read sooner.
func (m *Manager) SetPublicAddress(known *agentv1.PublicAddress) {
	b := &m.status
	b.mu.Lock()
	b.known = known
	if b.checked != nil {
		clear(b.checked)
	}
	b.mu.Unlock()
	m.watchNow()
}

// check reads what DNS says of a domain, as far as this server knows itself.
func (m *Manager) check(ctx context.Context, domain string) *resource.DomainCheck {
	d := *m.dns()
	b := &m.status
	b.mu.Lock()
	d.Know(b.known)
	b.mu.Unlock()
	return d.Check(ctx, domain)
}

// watchNow has Watch read again now, without waiting for it.
func (m *Manager) watchNow() {
	select {
	case m.watchWakes() <- struct{}{}:
	default:
	}
}

// watchOnce reads where each domain stands, says so if that changed, and has
// the proxy try again for a domain whose DNS has just come to point here, as
// it may otherwise wait hours between tries. It reports whether any domain is
// still without a certificate.
func (m *Manager) watchOnce(ctx context.Context) (waiting bool) {
	m.publishIngress(ctx)
	if !Active(m.Dir) {
		m.status.publish(nil)
		return false
	}
	routes, err := m.Proxy.Routes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			m.logger().DebugContext(ctx, "can't read the ingress's routes", slog.String("error", err.Error()))
		}
		return false
	}
	// A domain has a certificate if any of its routes wants one, as a plan refuses
	// the two together, and it can only be for the moment a plan's steps take.
	domains := map[string]bool{}
	for i := range routes {
		domains[routes[i].Domain] = domains[routes[i].Domain] || !routes[i].Plain
	}
	var names []string
	for _, name := range slices.Sorted(maps.Keys(domains)) {
		if domains[name] {
			names = append(names, name)
		}
	}
	certs, err := m.Proxy.Certificates(ctx, names)
	if err != nil {
		if ctx.Err() == nil {
			m.logger().WarnContext(ctx, "can't read where the ingress's certificates stand", slog.String("error", err.Error()))
		}
		return false
	}
	var strangers map[string][]*dockwellv1.StrangerCheck
	if asker, ok := m.Proxy.(Asker); ok {
		strangers = AskStrangers(ctx, asker, routes)
	}
	retry, rereads := false, rereadsPerWatch
	byDNS, now := m.servedByDNS(), m.now()
	checks := map[string]*resource.DomainCheck{}
	list := make([]*dockwellv1.DomainStatus, 0, len(domains))
	for _, name := range slices.Sorted(maps.Keys(domains)) {
		if !domains[name] {
			// Its DNS points at whatever is in front, which says nothing here.
			list = append(list, &dockwellv1.DomainStatus{Domain: name, Certificate: certProto(name, CertState{None: true}, nil), Strangers: strangers[name]})
			continue
		}
		st := certs[name]
		c, served := byDNS[name]
		if served {
			st = dnsState(c, now)
		}
		check, nowHere := m.domainCheck(ctx, name, st, &rereads)
		checks[name] = check
		retry = retry || (nowHere && st.Phase != CertIssued && !served)
		waiting = waiting || st.Phase != CertIssued
		list = append(list, &dockwellv1.DomainStatus{Domain: name, Certificate: certProto(name, st, check), Dns: resourcepb.DomainCheck(check), Strangers: strangers[name]})
	}
	m.status.publish(list)
	// A name given back to the proxy goes from the certificates it skips now, and
	// reads as the proxy has it at once.
	if m.watchCertificates(ctx, checks) && m.mu.lock(ctx) == nil {
		err := m.applyCertificates(ctx)
		m.mu.unlock()
		if err != nil && ctx.Err() == nil {
			m.logger().WarnContext(ctx, "can't give a name back to the ingress to get its own certificate for; it tries again", slog.String("error", err.Error()))
		}
		m.watchNow()
	}
	m.reportPanel(ctx)
	if pruner, ok := m.Proxy.(RenewedCertPruner); ok && m.mu.lock(ctx) == nil {
		err := pruner.PruneRenewedCerts(ctx, names)
		m.mu.unlock()
		if err != nil && ctx.Err() == nil {
			m.logger().WarnContext(ctx, "can't clean up temporary forced-renewal certificate pins; it tries again", slog.String("error", err.Error()))
		}
	}
	if retry {
		m.logger().InfoContext(ctx, "a domain's DNS now points here, so the ingress tries for its certificate at once")
		if err := m.Proxy.Retry(ctx); err != nil && ctx.Err() == nil {
			m.logger().WarnContext(ctx, "can't have the ingress try for a certificate now; it tries again by itself", slog.String("error", err.Error()))
		}
	}
	return waiting
}

// reportPanel logs where the panel's own certificate stands when that changes.
// It isn't a route, so the API has no word of it, and someone who can't reach
// the panel by its domain reads the server's log.
func (m *Manager) reportPanel(ctx context.Context) {
	site := m.panelSite(ctx)
	if site == nil {
		return
	}
	certs, err := m.Proxy.Certificates(ctx, []string{site.Domain})
	if err != nil {
		return
	}
	st := certs[site.Domain]
	msg := certMessage(site.Domain, st, nil)
	b := &m.status
	b.mu.Lock()
	changed := msg != b.panel
	b.panel = msg
	b.mu.Unlock()
	if !changed || msg == "" {
		return
	}
	if st.Phase == CertFailed {
		m.logger().WarnContext(ctx, "the panel's domain doesn't answer over HTTPS; reach the panel through an SSH tunnel", slog.String("why", msg))
		return
	}
	m.logger().InfoContext(ctx, "the panel's certificate is on its way", slog.String("domain", site.Domain))
}

// domainCheck is what DNS says of a domain, read again every dnsEvery while it
// has no certificate, and every IssuedDNSEvery once it has, as far as rereads lets,
// as a certificate proves where a server answers only while its record stays put.
// nowHere says this read found it pointing here, as the one before didn't.
func (m *Manager) domainCheck(ctx context.Context, name string, st CertState, rereads *int) (check *resource.DomainCheck, nowHere bool) {
	b := &m.status
	b.mu.Lock()
	if b.checks == nil {
		b.checks, b.checked, b.expires = map[string]*resource.DomainCheck{}, map[string]time.Time{}, map[string]time.Time{}
	}
	last, read := b.checks[name], b.checked[name]
	// A certificate that's new is read at once, as what it shows is the record now.
	renewed := st.Phase == CertIssued && !b.expires[name].Equal(st.NotAfter)
	if st.Phase == CertIssued {
		b.expires[name] = st.NotAfter
	}
	b.mu.Unlock()
	switch {
	case last == nil || renewed:
	case st.Phase == CertIssued:
		if time.Since(last.ReadAt) < IssuedDNSEvery || *rereads == 0 {
			return last, false
		}
		*rereads--
	case time.Since(read) < dnsEvery:
		return last, false
	}
	check = m.check(ctx, name)
	b.mu.Lock()
	b.checks[name], b.checked[name] = check, time.Now()
	b.mu.Unlock()
	return check, last != nil && last.State != resource.DomainHere && check.State == resource.DomainHere
}

func certProto(domain string, st CertState, check *resource.DomainCheck) *dockwellv1.Certificate {
	out := &dockwellv1.Certificate{
		State:   phases[st.Phase],
		Problem: problems[st.Problem],
		Message: routeCertMessage(domain, st, check),
		ByDns:   st.ByDNS,
		Custom:  st.Custom,
		Issuer:  st.Issuer,
		Subject: st.Subject,
		Sans:    slices.Clone(st.SANs),
	}
	if st.None {
		out.State = dockwellv1.CertificateState_CERTIFICATE_STATE_NONE
	}
	if !st.NotAfter.IsZero() {
		out.ExpireTime = timestamppb.New(st.NotAfter)
	}
	if !st.NotBefore.IsZero() {
		out.NotBefore = timestamppb.New(st.NotBefore)
	}
	return out
}
