// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// keysSetting is where the pairs of a server and a certificate an admin has let go
// there are kept (ADR 0088): a server's own certificate by the server's ID, a shared
// one by its own.
const keysSetting = "certificates.confirmed"

// KeysConfirmed are, for each server, the certificates an admin has let it have a
// key of: the server's own by its ID, a shared one by its own.
func KeysConfirmed(ctx context.Context, tx *store.Tx) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	b, err := tx.GetSetting(ctx, keysSetting)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}

// ConfirmKeys records that an admin let each server have the certificates pairs name.
func ConfirmKeys(ctx context.Context, tx *store.Tx, pairs map[string][]string) error {
	if len(pairs) == 0 {
		return nil
	}
	had, err := KeysConfirmed(ctx, tx)
	if err != nil {
		return err
	}
	for server, holders := range pairs {
		if had[server] == nil {
			had[server] = map[string]bool{}
		}
		for _, h := range holders {
			had[server][h] = true
		}
	}
	b, err := json.Marshal(had)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, keysSetting, b)
}

// ForgetKeys drops what an admin let a server have, as it goes.
func ForgetKeys(ctx context.Context, tx *store.Tx, servers ...string) error {
	had, err := KeysConfirmed(ctx, tx)
	if err != nil {
		return err
	}
	for _, s := range servers {
		delete(had, s)
	}
	b, err := json.Marshal(had)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, keysSetting, b)
}

// ForgetKeyPairs drops specific (server, certificate) confirmations from
// certificates.confirmed, e.g. when a preview policy is disabled or moved off a
// server (ADR 0088, ADR 0139).
func ForgetKeyPairs(ctx context.Context, tx *store.Tx, pairs map[string][]string) error {
	if len(pairs) == 0 {
		return nil
	}
	had, err := KeysConfirmed(ctx, tx)
	if err != nil {
		return err
	}
	changed := false
	for server, holders := range pairs {
		cur := had[server]
		if len(cur) == 0 {
			continue
		}
		for _, h := range holders {
			if cur[h] {
				delete(cur, h)
				changed = true
			}
		}
		if len(cur) == 0 {
			delete(had, server)
		}
	}
	if !changed {
		return nil
	}
	b, err := json.Marshal(had)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, keysSetting, b)
}

// PanelDomains is what a route kind says of the panel's domains, as it's served and
// as it's saved.
type PanelDomains interface {
	PanelDomains() []string
}

// keyContext is what a plan reads once to say which certificate's key a route
// proven by DNS takes to its server (ADR 0088).
type keyContext struct {
	confirmed map[string]map[string]bool
	shared    []certificate.Shared
	providers map[string]*resourcev1.DnsProvider
	panels    []string
	projects  map[string]string
	// own counts the names each server's own certificate holds now, once ownRead
	// has it read from the store.
	own     map[string]map[string]bool
	ownRead bool
}

// keys reads what a plan needs to say which key goes where.
func (e *Engine) keys(ctx context.Context) *keyContext {
	k := &keyContext{confirmed: map[string]map[string]bool{}, providers: map[string]*resourcev1.DnsProvider{}, projects: map[string]string{}, own: map[string]map[string]bool{}}
	if t, err := e.kinds.Type("route"); err == nil {
		if p, ok := t.(PanelDomains); ok {
			k.panels = p.PanelDomains()
		}
	}
	_ = e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		if k.confirmed, err = KeysConfirmed(ctx, tx); err != nil {
			return err
		}
		for _, kind := range []resource.Kind{certificate.Kind, dnsprovider.Kind} {
			stored, err := tx.ListKind(ctx, string(kind))
			if err != nil {
				return err
			}
			for i := range stored {
				r := &stored[i]
				if r.Spec == nil {
					continue
				}
				spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				switch s := spec.(type) {
				case *resourcev1.DnsCertificate:
					k.shared = append(k.shared, certificate.Shared{ID: r.ID, Name: r.Name, Spec: s})
				case *resourcev1.DnsProvider:
					dnsprovider.ClearCredentials(s)
					k.providers[r.Name] = s
				}
			}
		}
		slices.SortFunc(k.shared, func(a, b certificate.Shared) int { return strings.Compare(a.Name, b.Name) })
		return nil
	})
	return k
}

// keysWith is keys as the change will leave them: a DNS provider it makes or
// changes counts as it will be, and an environment it makes is in its project, so
// a new website proven by DNS through a provider that serves its project from the
// same change can plan (ADR 0104, the review's B-H1).
func (e *Engine) keysWith(ctx context.Context, items []item) *keyContext {
	k := e.keys(ctx)
	for i := range items {
		it := &items[i]
		if it.ref.Kind == dnsprovider.Kind {
			p, _ := it.spec.(*resourcev1.DnsProvider)
			k.providers[it.ref.Name] = p
		}
		if it.ref.Kind == certificate.Kind {
			c, _ := it.spec.(*resourcev1.DnsCertificate)
			k.shared = slices.DeleteFunc(k.shared, func(s certificate.Shared) bool { return s.Name == it.ref.Name })
			if c != nil {
				k.shared = append(k.shared, certificate.Shared{ID: it.id, Name: it.ref.Name, Spec: c})
				slices.SortFunc(k.shared, func(a, b certificate.Shared) int { return strings.Compare(a.Name, b.Name) })
			}
		}
		if it.ref.Kind == scope.EnvironmentKind && it.id != "" {
			k.projects[it.id] = it.ref.Scope
		}
	}
	return k
}

// CertificateHeld reads where a route's own reviewed DNS publishing holds its
// name, for certificate.RouteProof: a committed receipt, a fleet route's held or
// withdrawn receipt, or an address the route handed to the operator through a
// reviewed release or let-go (ADR 0138).
func CertificateHeld(ctx context.Context, tx *store.Tx, routeID string, rt *resourcev1.Route) (certificate.Held, error) {
	held := certificate.Held{}
	records, err := tx.CloudflareRecordsOf(ctx, routeID)
	if err != nil {
		return nil, err
	}
	pub := rt.GetPublish()
	for i := range records {
		r := &records[i]
		if !strings.EqualFold(r.Name, rt.GetDomain()) {
			continue
		}
		fleetKept := rt.GetFleet() != nil && r.Fleet && (r.State == store.CloudflareWithdrawn || r.State == store.CloudflareWithdrawing)
		if r.State != store.CloudflarePublished && !fleetKept {
			continue
		}
		var ok bool
		way := pub.GetWay()
		if mv := pub.GetMove(); mv != nil && r.Provider == mv.GetProvider() {
			way = mv.GetWay()
		}
		if way == resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL {
			ok = r.Type == "CNAME" && r.Content == pub.GetTunnel()+".cfargotunnel.com"
		} else {
			ok = (r.Type == "A" || r.Type == "AAAA") && r.Proxied == (way == resourcev1.RouteWay_ROUTE_WAY_PROXY)
		}
		if _, seen := held[r.Provider]; ok && !seen {
			held[r.Provider] = r.ZoneID
		}
	}
	released, err := tx.ReleasedDNSRecordsOf(ctx, routeID)
	if err != nil {
		return nil, err
	}
	for i := range released {
		r := &released[i]
		if _, seen := held[r.Provider]; !seen && strings.EqualFold(r.Name, rt.GetDomain()) {
			held[r.Provider] = r.ZoneID
		}
	}
	return held, nil
}

// proven says whether a provider proves domain for project.
func (k *keyContext) proven(rt *resourcev1.Route, project string) bool {
	return certificate.ProvingProvider(k.providers, rt.GetDomain(), project, certificate.RouteProver(rt)) != ""
}

func (k *keyContext) provingChoice(rt *resourcev1.Route, project string) (picked string, tied []string) {
	return certificate.ProvingProviderChoice(k.providers, rt.GetDomain(), project, certificate.RouteProver(rt))
}

// checkPublishingCertificates runs on every plan that changes a fleet route's
// DNS publishing, whether or not it has a step on a server, and asks
// certificate.RouteProof of the store as the plan leaves it: the question the
// certificate manager asks of the store once it applies. A plan after which the
// route's HTTPS certificate would have no provider to prove it is refused, so
// plan and runtime can't disagree (ADR 0138).
func (e *Engine) checkPublishingCertificates(ctx context.Context, items []item, routes []PublishRoute, steps map[resource.Ref][]resource.Step) error {
	var keys *keyContext
	for i := range routes {
		r := &routes[i]
		if r.After == nil || r.After.GetFleet() == nil || r.After.GetTls() != "" ||
			proto.Equal(r.Before.GetPublish(), r.After.GetPublish()) && r.Before.GetTls() == r.After.GetTls() {
			continue
		}
		if keys == nil {
			keys = e.keysWith(ctx, items)
		}
		project := cmp.Or(r.Project, e.projectOf(ctx, keys, r.Ref.Scope))
		proven := false
		for _, server := range r.Servers {
			if pub := r.After.GetPublish(); pub.GetReleaseDnsMove() {
				if c, ok := certificate.Serving(keys.shared, r.After.GetDomain(), project, server, e.controlServer, keys.panels); ok &&
					c.Spec.GetDnsProvider() != pub.GetCertificateDnsProvider() {
					return fault.New(ErrInvalid, "%s uses shared certificate %s. Review changing that certificate to the provider public DNS points at before releasing DNS management", r.After.GetDomain(), c.Name)
				}
			}
			if _, shared := certificate.Serving(keys.shared, r.After.GetDomain(), project, server, e.controlServer, keys.panels); !shared && !proven {
				if err := e.checkFleetProof(ctx, keys, r, project, steps[r.Ref]); err != nil {
					return err
				}
				proven = true
			}
			if _, _, err := e.keyFor(ctx, keys, r.After, r.Ref, server); err != nil {
				return err
			}
		}
	}
	return nil
}

// Prefer a connected agent's Hello. Undo and direct edits may add an
// offline server, so check its last report too. A build version alone
// cannot identify the capabilities of a development build. known says there was
// evidence either way: only a report that says so allows it, as a server whose
// last report doesn't say may not answer, and would hold up the domain's
// renewals (ADR 0145).
func (e *Engine) canAddChallengeServer(ctx context.Context, id string) (supported, known bool, err error) {
	if e.agents != nil {
		if agent, connected := e.agents.Agent(id); connected {
			capable, ok := agent.(interface{ AnswersChallenges() bool })
			return ok && capable.AnswersChallenges(), true, nil
		}
	}
	if e.db == nil {
		return true, true, nil
	}
	err = e.db.View(ctx, func(tx *store.Tx) error {
		supported, known, err = tx.ChallengeSupport(ctx, id)
		return err
	})
	return supported && known, known, err
}

// serverName is a server's name for what a person reads, or its ID when the store
// can't say.
func (e *Engine) serverName(ctx context.Context, id string) string {
	name := id
	if e.db != nil {
		_ = e.db.View(ctx, func(tx *store.Tx) error {
			if s, err := tx.GetServer(ctx, id); err == nil && s.Name != "" {
				name = s.Name
			}
			return nil
		})
	}
	return name
}

// checkFleetProof checks a single control-plane proof for the entire fleet.
// Provider-backed routes count the records the plan writes or takes on.
func (e *Engine) checkFleetProof(ctx context.Context, keys *keyContext, r *PublishRoute, project string, steps []resource.Step) error {
	held := certificate.Held{}
	if r.ID != "" {
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			held, err = CertificateHeld(ctx, tx, r.ID, r.After)
			return err
		}); err != nil {
			return err
		}
	}
	domain := r.After.GetDomain()
	if r.After.GetFleet().GetOwnerDns() {
		if strings.HasPrefix(domain, "*.") {
			return fault.New(ErrInvalid, "%s needs a connected DNS provider. Without one, its certificate can't be issued. Connect the zone in Integrations.", domain)
		}
		if len(held) != 0 || certificate.RouteProver(r.After) != "" || certificate.RouteProver(r.Before) != "" {
			return fault.New(ErrInvalid, "%s was published through a DNS provider. Keep its existing certificate proof", domain)
		}
		if !r.Before.GetFleet().GetOwnerDns() || !strings.EqualFold(domain, r.Before.GetDomain()) {
			if e.db != nil {
				if err := e.checkOwnerHistory(ctx, domain); err != nil {
					return err
				}
			}
			for _, p := range keys.providers {
				if certificate.FleetZone(p, project, domain) != "" {
					return fault.New(ErrInvalid, "%s has a connected zone. Plan it with its DNS provider", domain)
				}
			}
		}
		for _, id := range r.Servers {
			if slices.Contains(r.PreviousServers, id) {
				continue
			}
			supported, known, err := e.canAddChallengeServer(ctx, id)
			if err != nil {
				return err
			}
			name := e.serverName(ctx, id)
			if !known {
				return fault.New(ErrInvalid, "Dockwell can't tell whether %s answers certificate checks. Bring %s back, then plan this again", name, name)
			}
			if !supported {
				return fault.New(ErrInvalid, "Update the agent on %s, then plan this again", name)
			}
		}
		return nil
	}
	for i := range steps {
		ps := steps[i].Provider
		if ps == nil || !strings.EqualFold(ps.Name, domain) {
			continue
		}
		switch ps.Action {
		case resource.ProviderCreateRecord, resource.ProviderReplaceRecord, resource.ProviderTakeOnRecord:
			if _, seen := held[ps.Provider]; !seen {
				held[ps.Provider] = ps.ZoneID
			}
		default:
		}
	}
	provider, _, tied := certificate.RouteProof(keys.providers, r.After, project, held)
	switch {
	case provider != "":
		return nil
	case len(tied) > 1:
		return fault.New(ErrInvalid, "both %s hold %s's zone, so Dockwell can't tell which DNS provider should prove its certificate. Pick one provider when publishing %s, or create a shared certificate naming one",
			strings.Join(tied, " and "), domain, domain)
	}
	if publisher := certificate.RoutePublisher(r.After); publisher != "" && keys.providers[publisher].GetEveryProject() {
		return fault.New(ErrInvalid, "%s's HTTPS certificate would have no DNS provider to prove it: %s reaches this project as every project's provider, so it proves only names Dockwell publishes there, and this change leaves no record of %s there. "+
			"Publish %s's server records at %s, or have an admin name the project on %s under Integrations", domain, publisher, domain, domain, publisher, publisher)
	}
	return fault.New(ErrInvalid, "%s is served from every server, so the control plane gets its certificate by DNS, once, for all of them, and no DNS provider proves it for its project. "+
		"Have an admin connect its zone's DNS provider under Integrations, naming the project", domain)
}

// ownNames counts, for each server, the names its own certificate holds now: those
// of its routes proven by DNS that a provider proves and no shared certificate
// serves. It reads them once, as the first route that needs them asks.
func (e *Engine) ownNames(ctx context.Context, k *keyContext) error {
	if k.ownRead {
		return nil
	}
	k.ownRead = true
	return e.db.View(ctx, func(tx *store.Tx) error { return e.readOwnNames(ctx, tx, k) })
}

func (e *Engine) readOwnNames(ctx context.Context, tx *store.Tx, k *keyContext) error {
	routes, err := tx.ListKind(ctx, "route")
	if err != nil {
		return err
	}
	autos, err := Proofs(ctx, tx)
	if err != nil {
		return err
	}
	for i := range routes {
		r := &routes[i]
		if r.Spec == nil {
			continue
		}
		spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		rt, ok := spec.(*resourcev1.Route)
		// A fleet route's certificate is its domain's own, not its servers' (ADR 0120).
		if !ok || rt.GetTls() == ingress.TLSOff || rt.GetFleet() != nil || cmp.Or(rt.GetProof(), autos[r.Scope+"/"+r.Name]) != "dns" {
			continue
		}
		project := ""
		if env, err := tx.GetResourceByID(ctx, r.Scope); err == nil {
			project = env.Scope
		}
		k.projects[r.Scope] = project
		if !k.proven(rt, project) {
			continue
		}
		placed, err := tx.Placement(ctx, r.ID, r.Revision)
		if err != nil {
			return err
		}
		for _, server := range placed {
			if _, shared := certificate.Serving(k.shared, rt.GetDomain(), project, server, e.controlServer, k.panels); shared {
				continue
			}
			if k.own[server] == nil {
				k.own[server] = map[string]bool{}
			}
			k.own[server][rt.GetDomain()] = true
		}
	}
	return nil
}

// projectOf is the project an environment is in.
func (e *Engine) projectOf(ctx context.Context, k *keyContext, env string) string {
	if p, ok := k.projects[env]; ok {
		return p
	}
	p := ""
	_ = e.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, env)
		if err == nil {
			p = r.Scope
		}
		return err
	})
	k.projects[env] = p
	return p
}

// keyFor says what a route proven by DNS on server takes: the access an admin
// confirms, or a note where no key goes, or neither where the server has its key. A
// name no provider proves for its project refuses the plan, as it could get no
// certificate.
func (e *Engine) keyFor(ctx context.Context, k *keyContext, rt *resourcev1.Route, ref resource.Ref, server string) (*resource.Access, *Note, error) {
	domain := rt.GetDomain()
	project := e.projectOf(ctx, k, ref.Scope)
	names := []string{domain}
	kind, holder, c := certificate.HolderOf(rt, k.shared, project, server, e.controlServer, k.panels)
	switch kind {
	case certificate.HolderOwnerFleet:
	case certificate.HolderShared:
		names = c.Spec.GetDomains()
	case certificate.HolderFleet:
		// Every server that serves a fleet route gets the one certificate the
		// control plane gets for its domain (ADR 0120).
		picked, tied := k.provingChoice(rt, project)
		if picked == "" {
			if len(tied) > 1 {
				return nil, nil, fault.New(ErrInvalid, "both %s hold %s's zone, so Dockwell can't tell which DNS provider should prove its certificate. Pick one provider when publishing %s, or create a shared certificate naming one",
					strings.Join(tied, " and "), domain, domain)
			}
			return nil, nil, fault.New(ErrInvalid, "%s is served from every server, so the control plane gets its certificate by DNS, once, for all of them, and no DNS provider proves it for its project. "+
				"Have an admin connect its zone's DNS provider under Integrations, naming the project", domain)
		}
	default:
		picked, tied := k.provingChoice(rt, project)
		if picked == "" {
			if len(tied) > 1 {
				return nil, nil, fault.New(ErrInvalid, "both %s hold %s's zone, so Dockwell can't tell which DNS provider should prove its certificate. Publish %s through one of them, create a shared certificate naming one, or prove it by HTTP",
					strings.Join(tied, " and "), domain, domain)
			}
			return nil, nil, fault.New(ErrInvalid, "%s is proven by DNS, and no DNS provider proves it for its project, so it can't get a certificate. "+
				"Have an admin connect one whose zones hold it and that names the project, or prove it by HTTP", domain)
		}
		if err := e.ownNames(ctx, k); err != nil {
			return nil, nil, err
		}
		if k.own[server] == nil {
			k.own[server] = map[string]bool{}
		}
		k.own[server][domain] = true
		if len(k.own[server]) > certificate.MaxNames {
			return nil, &Note{
				Reason: "too_many_dns_names", Ref: ref, Names: []string{domain},
				Message: domain + " is proven by DNS, and its server's certificate holds the 100 names a certificate can, so it gets none. Share a wildcard for its zone",
			}, nil
		}
	}
	if k.confirmed[server][holder] {
		return nil, nil, nil
	}
	a := resource.Access{Kind: resource.AccessCertificateKey, Path: domain, Address: holder}
	if holder != server {
		a.Detail = strings.Join(names, ", ")
	}
	return &a, nil, nil
}

// autoProof is how a route left automatic proves its domain: by DNS where HTTP
// can't reach its server, as DNS says as this is planned, and a provider proves the
// name for its project; by HTTP otherwise (ADR 0088). Proof by DNS comes with a
// note saying why.
func (e *Engine) autoProof(ctx context.Context, k *keyContext, rt *resourcev1.Route, ref resource.Ref, check *resource.DomainCheck) (string, *Note) {
	if len(k.providers) == 0 || check == nil {
		return "http", nil
	}
	var why string
	switch {
	case check.State == resource.DomainNoRecord:
		why = "it has no DNS record yet"
	case check.State == resource.DomainElsewhere:
		why = "its DNS points elsewhere, as at a tunnel or a proxy"
	case check.State == resource.DomainCantTell, check.Carrier:
		why = "its server has private addresses alone"
	default:
		return "http", nil
	}
	if !k.proven(rt, e.projectOf(ctx, k, ref.Scope)) {
		return "http", nil
	}
	return "dns", &Note{
		Reason: "proof_by_dns", Ref: ref, Names: []string{rt.GetDomain()},
		Message: rt.GetDomain() + " gets its certificate by DNS, as " + why + ", so the certificate authority can't reach this server over HTTP",
	}
}

// proofsSetting is how each route left automatic was last planned to prove its
// domain, by its scope and name, as the certificates by DNS read it (ADR 0088).
const proofsSetting = "certificates.proofs"

// Proofs are how each route left automatic proves its domain, as its last plan
// applied decided: "dns" or "http", by its scope and name.
func Proofs(ctx context.Context, tx *store.Tx) (map[string]string, error) {
	out := map[string]string{}
	b, err := tx.GetSetting(ctx, proofsSetting)
	if errors.Is(err, store.ErrNotFound) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	err = json.Unmarshal(b, &out)
	return out, err
}

// KeepProofs keeps how the routes left automatic in a plan the engine took prove
// their domains.
func KeepProofs(ctx context.Context, tx *store.Tx, proofs map[string]string) error {
	if len(proofs) == 0 {
		return nil
	}
	had, err := Proofs(ctx, tx)
	if err != nil {
		return err
	}
	maps.Copy(had, proofs)
	b, err := json.Marshal(had)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, proofsSetting, b)
}

// checkCertificates refuses a shared certificate with a name none of its provider's
// zones holds, as its provider's token is used in those zones alone (ADR 0088). A
// provider in the same change counts as it will be.
func (e *Engine) checkCertificates(ctx context.Context, items []item) error {
	var k *keyContext
	for i := range items {
		c, ok := items[i].spec.(*resourcev1.DnsCertificate)
		if !ok {
			continue
		}
		if k == nil {
			k = e.keys(ctx)
			for j := range items {
				if p, ok := items[j].spec.(*resourcev1.DnsProvider); ok {
					k.providers[items[j].ref.Name] = p
				}
			}
		}
		p := k.providers[c.GetDnsProvider()]
		if p == nil {
			continue // the reference check names a provider that isn't there
		}
		if out := certificate.Outside(c.GetDomains(), p.GetZones()); out != "" {
			return fault.New(ErrInvalid, "the certificate %s names %s, which none of the DNS provider %s's zones holds, and its token writes in those alone. Add its zone to the provider, or name another",
				items[i].ref.Name, out, c.GetDnsProvider())
		}
	}
	return nil
}

// A provider release or deletion does not turn a previously published name
// into a new one. Check this on entry to owner DNS in the engine, including
// direct route edits and a name reused under another route. Page sealed
// revisions so an install's history never has to fit in memory.
func (e *Engine) checkOwnerHistory(ctx context.Context, domain string) error {
	return e.db.View(ctx, func(tx *store.Tx) error {
		var id string
		var number int
		for {
			batch, err := tx.RouteHistory(ctx, id, number, 64)
			if err != nil {
				return err
			}
			if len(batch) == 0 {
				return nil
			}
			for i := range batch {
				r := &batch[i]
				id, number = r.ID, r.Revision
				plain, err := tx.Open(ctx, store.InRevision(id, r.Kind, number), r.Spec)
				if err != nil {
					return err
				}
				spec, err := e.kinds.Decode(routeKind, plain)
				if err != nil {
					return err
				}
				rt := spec.(*resourcev1.Route)
				if strings.EqualFold(domain, rt.GetDomain()) && certificate.RouteProver(rt) != "" {
					return fault.New(ErrInvalid, "%s was published through a DNS provider. Keep its existing certificate proof", domain)
				}
			}
		}
	})
}
