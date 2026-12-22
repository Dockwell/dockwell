// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// statusWait bounds asking each ingress server how its replicas are.
const statusWait = 3 * time.Second

// serverWords names servers for a note: "web-1, web-2 and web-3".
func serverWords(names []string) string {
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	}
	return strings.Join(names[:len(names)-1], ", ") + " and " + names[len(names)-1]
}

// connectedIngress picks the fleet's connected servers as ingress for domain, and
// says why each other one isn't: down, or joined with its agent not connected yet,
// in the words the server list has for each. A note names the domain, the server
// and its ID, for the panel's words and its way to the server.
//
// Each server it leaves out is awaited: the route keeps its ID in
// RouteFleet.awaiting, and Returns adds it once it connects (ADR 0120). Its note
// names "awaited" fourth, so the panel says so only of a plan that does it.
func connectedIngress(domain string, ref resource.Ref, fleet []*dockwellv1.Server) (chosen, awaiting []string, notes []revision.Note) {
	for _, s := range fleet {
		switch s.GetConnection() {
		case dockwellv1.Connection_CONNECTION_CONNECTED:
			chosen = append(chosen, s.GetId())
		case dockwellv1.Connection_CONNECTION_PENDING:
			awaiting = append(awaiting, s.GetId())
			notes = append(notes, revision.Note{
				Reason: "fleet_ingress_waiting", Ref: ref, Names: []string{domain, s.GetName(), s.GetId(), "awaited"},
				Message: s.GetName() + " is waiting for its agent, so it isn't ingress for " + domain + " yet. Dockwell adds it once its agent connects",
			})
		default:
			awaiting = append(awaiting, s.GetId())
			notes = append(notes, revision.Note{
				Reason: "fleet_ingress_away", Ref: ref, Names: []string{domain, s.GetName(), s.GetId(), "awaited"},
				Message: s.GetName() + " is down, so it isn't ingress for " + domain + " now. Dockwell adds it once it's back",
			})
		}
	}
	slices.Sort(awaiting)
	return chosen, awaiting, notes
}

// PlanFleetDomain plans serving a domain from every server as ingress, or back
// from that to one server (ADR 0120).
func (h *Handler) PlanFleetDomain(ctx context.Context, req *connect.Request[dockwellv1.PlanFleetDomainRequest]) (*connect.Response[dockwellv1.PlanFleetDomainResponse], error) {
	if h.Changes == nil || h.Fleet == nil || h.Fleet.Servers == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane doesn't serve domains from several servers"))
	}
	m := req.Msg
	b, err := h.findDomain(ctx, m.GetDomain())
	if err != nil {
		return nil, err
	}
	if err := checkDomainRole(ctx, b, store.RoleDeveloper); err != nil {
		return nil, err
	}
	domain := strings.ToLower(strings.TrimSpace(m.GetDomain()))
	fleet := h.Fleet.Servers()
	names := map[string]string{}
	for _, s := range fleet {
		names[s.GetId()] = s.GetName()
	}
	if m.GetSendCertificate() != "" || m.GetStopLeaving() != "" {
		return h.ownerAction(ctx, b, m, names)
	}
	nameOf := func(id string) string {
		if n := names[id]; n != "" {
			return n
		}
		return id
	}
	replicas := map[string][]string{} // a route's service's servers, by route ID
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		for iBr := range b.routes {
			br := &b.routes[iBr]
			svc, err := tx.GetResource(ctx, "service", br.res.Scope, br.spec.GetService())
			if errors.Is(err, store.ErrNotFound) || err == nil && svc.Spec == nil {
				continue
			}
			if err != nil {
				return err
			}
			if replicas[br.res.ID], err = tx.Placement(ctx, svc.ID, svc.Revision); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var edits []*dockwellv1.Edit
	type addressOwner struct{ environment, service string }
	predicted := map[addressOwner]uint32{}
	proposed := map[uint32]bool{}
	var notes []revision.Note
	ref := resource.Ref{Kind: route.Kind, Scope: b.envID, Name: b.routes[0].res.Name}
	summary := strings.TrimSpace(m.GetSummary())
	if !m.GetFleet() {
		for iBr := range b.routes {
			if mv := b.routes[iBr].spec.GetPublish().GetMove(); mv != nil {
				return nil, authapi.Invalid(fmt.Errorf("finish or cancel the active DNS provider move for %s to %s before serving it from one server", domain, mv.GetProvider()))
			}
		}
		for iBr := range b.routes {
			br := &b.routes[iBr]
			next := proto.CloneOf(br.spec)
			next.Fleet = nil
			one := br.placed
			if r := replicas[br.res.ID]; len(r) > 0 {
				i := slices.IndexFunc(br.placed, func(s string) bool { return slices.Contains(r, s) })
				one = []string{r[0]}
				if i >= 0 {
					one = []string{br.placed[i]}
				}
			} else if len(one) > 1 {
				one = one[:1]
			}
			edits = append(edits, &dockwellv1.Edit{
				Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: br.res.Scope, Name: br.res.Name},
				Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}}, Servers: one,
			})
		}
		if summary == "" {
			summary = "Serve " + domain + " from one server"
		}
		c, err := h.Changes.Propose(ctx, summary, edits, nil, changes.Also{})
		if err != nil {
			return nil, err
		}
		return connect.NewResponse(&dockwellv1.PlanFleetDomainResponse{Change: c}), nil
	}
	if len(fleet) < 2 {
		return nil, authapi.Invalid(fmt.Errorf("%s runs on the one server there is, which serves it already. Add a server to serve it from every one", domain))
	}
	for iBr := range b.routes {
		br := &b.routes[iBr]
		if br.spec.GetService() == "" || br.spec.GetHostPort() != 0 || br.spec.GetRedirect() != nil {
			return nil, authapi.Invalid(fmt.Errorf("%s has a route that doesn't send to a service, so it can't be served from every server. Send each of its routes to a service first", domain))
		}
	}
	var chosen, awaiting []string
	if ids := m.GetServerIds(); len(ids) > 0 {
		for _, id := range ids {
			if _, ok := names[id]; !ok {
				return nil, authapi.Invalid(fmt.Errorf("there's no server %s in the fleet. Pick one of its servers", id))
			}
			if !slices.Contains(chosen, id) {
				chosen = append(chosen, id)
			}
		}
	} else {
		var away []revision.Note
		chosen, awaiting, away = connectedIngress(domain, ref, fleet)
		notes = append(notes, away...)
	}
	// With the private network off at a server, it reaches its own replicas alone,
	// so it's ingress for a route only where it runs that route's service (L7).
	mesh := h.Fleet.MeshRunning()
	slices.Sort(chosen)
	// One key for the domain's sign-in cookies on every server: the one it has, or a
	// new one when it has none or a rotation asks (ADR 0120).
	key, fingerprint := "", ""
	for iBr := range b.routes {
		if f := b.routes[iBr].spec.GetFleet(); f.GetSignInKey() != "" && !m.GetRotateSignInKey() {
			key, fingerprint = f.GetSignInKey(), f.GetSignInKeyFingerprint()
		}
	}
	if key == "" {
		var err error
		if key, fingerprint, err = route.NewSignInKey(); err != nil {
			return nil, err
		}
	}
	var all []string
	var slots []revision.Note
	meshOff, published := false, false
	explicitProvider := strings.TrimSpace(m.GetDnsProvider())
	var explicitKind string
	if explicitProvider != "" {
		if h.DNS == nil {
			return nil, authapi.Invalid(errors.New("this control plane keeps no DNS providers"))
		}
		saved, err := h.DNS.Named(ctx, explicitProvider)
		if err != nil {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s isn't connected", explicitProvider))
		}
		if !dnsprovider.Serves(saved.Spec, b.projectID) {
			return nil, authapi.Invalid(fmt.Errorf("the DNS provider %s doesn't serve this route's project", explicitProvider))
		}
		if !slices.ContainsFunc(saved.Spec.GetZones(), func(z string) bool { return dnsprovider.Covers(z, domain) }) {
			return nil, authapi.Invalid(fmt.Errorf("%s is in none of %s's zones", domain, explicitProvider))
		}
		explicitKind = saved.Spec.GetProvider()
	}
	// M2: For routes with no publishing config (leaving explicit ROUTE_WAY_FRONT
	// untouched), auto-pick when a single eligible DNS provider holds the most
	// specific zone, and refuse asking for dns_provider on a tie.
	var autoProvider string
	var resolved bool
	if explicitProvider == "" && h.DNS != nil {
		needsAuto := false
		for iBr := range b.routes {
			if b.routes[iBr].spec.GetPublish() == nil {
				needsAuto = true
				break
			}
		}
		if needsAuto {
			picked, tied, err := h.resolveFleetProvider(ctx, b.projectID, domain)
			if err != nil {
				return nil, err
			}
			if len(tied) > 1 {
				return nil, authapi.Invalid(fmt.Errorf("both %s hold %s. Pick one with dns_provider to serve %s from every server", strings.Join(tied, " and "), domain, domain))
			}
			autoProvider = picked
			resolved = true
		}
	}
	owner := false
	if explicitProvider == "" && autoProvider == "" {
		owner, err = h.ownerEligible(ctx, b)
		if err != nil {
			return nil, err
		}
		if owner && !resolved && h.DNS != nil {
			picked, tied, err := h.resolveFleetProvider(ctx, b.projectID, domain)
			if err != nil {
				return nil, err
			}
			if len(tied) > 1 {
				return nil, authapi.Invalid(fmt.Errorf("both %s hold %s. Pick one with dns_provider to serve %s from every server", strings.Join(tied, " and "), domain, domain))
			}
			if picked != "" {
				autoProvider = picked
				owner = false
			}
		}
	}
	if m.GetOwnerDns() && !owner {
		return nil, authapi.Invalid(fmt.Errorf("%s needs its connected DNS provider", domain))
	}
	// Which servers an admin let have the domain's certificate key: one added to a
	// route that keeps owner DNS already waits for it (ADR 0143, ADR 0145).
	var keys map[string]map[string]bool
	if owner {
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			var err error
			keys, err = revision.KeysConfirmed(ctx, tx)
			return err
		}); err != nil {
			return nil, err
		}
	}
	if owner {
		if strings.HasPrefix(domain, "*.") {
			return nil, authapi.Invalid(errors.New(domain + " needs a connected DNS provider. Without one, its certificate can't be issued. Connect the zone in Integrations."))
		}
		before := len(notes)
		chosen = slices.DeleteFunc(chosen, func(id string) bool {
			if h.Fleet.AnswersChallenges != nil && h.Fleet.AnswersChallenges(id) {
				return false
			}
			notes = append(notes, revision.Note{Reason: "owner_dns_old_agent", Ref: ref, Names: []string{nameOf(id)}, Message: "Update the agent on " + nameOf(id) + ", then plan this again"})
			return true
		})
		if len(chosen) == 0 && len(notes) > before {
			return nil, authapi.Invalid(errors.New(notes[before].Message))
		}
	}
	// A server whose agent can't balance fleet routes serves its own replicas alone,
	// or none, so it isn't an entry point and gets no record (the review's M6).
	var able []string
	for _, srv := range chosen {
		if h.Agents != nil {
			if session, ok := h.Agents.Session(srv); ok && (!session.BalancesFleet() || !session.FleetAddress()) {
				notes = append(notes, revision.Note{
					Reason: "fleet_ingress_old_agent", Ref: ref, Names: []string{domain, nameOf(srv), srv},
					Message: nameOf(srv) + " cannot serve fleet addresses, so it isn't ingress for " + domain + ". Update its agent and check its network privileges, then plan this again",
				})
				continue
			}
		}
		able = append(able, srv)
	}
	chosen = able
	for iBr := range b.routes {
		br := &b.routes[iBr]
		var on []string
		for _, srv := range chosen {
			if !mesh[srv] && !slices.Contains(replicas[br.res.ID], srv) {
				notes = append(notes, revision.Note{
					Reason: "fleet_ingress_unreached", Ref: ref, Names: []string{domain, nameOf(srv), br.spec.GetService(), route.Where(br.spec)},
					Message: nameOf(srv) + " isn't on the private network and runs no replica of " + br.spec.GetService() + ", so it isn't ingress for " + route.Where(br.spec),
				})
				continue
			}
			on = append(on, srv)
			meshOff = meshOff || !mesh[srv]
			if !slices.Contains(all, srv) {
				all = append(all, srv)
			}
		}
		if len(on) == 0 {
			return nil, authapi.Invalid(fmt.Errorf("no server can serve %s: none is on the private network or runs %s. Turn on the private network from Servers", route.Where(br.spec), br.spec.GetService()))
		}
		next := proto.CloneOf(br.spec)
		switch {
		case explicitProvider != "":
			// H5: An explicit dns_provider on an already-published route plans a
			// deliberate cutover to the requested provider rather than keeping
			// the old publisher.
			cutoverWay := resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
			if cur := next.GetPublish(); cur != nil && cur.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY && explicitKind == dnsprovider.Cloudflare {
				cutoverWay = resourcev1.RouteWay_ROUTE_WAY_PROXY
			}
			if next.GetPublish() == nil || next.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT || next.GetPublish().GetProvider() != explicitProvider {
				next.Publish = &resourcev1.RoutePublish{
					Provider: explicitProvider,
					Way:      cutoverWay,
				}
			}
		case autoProvider != "" && (next.GetPublish() == nil || next.GetFleet().GetOwnerDns()):
			next.Publish = &resourcev1.RoutePublish{
				Provider: autoProvider,
				Way:      resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS,
			}
		}
		way := next.GetPublish().GetWay()
		published = published || way == resourcev1.RouteWay_ROUTE_WAY_PROXY || way == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
		next.Fleet = &resourcev1.RouteFleet{Sticky: m.GetSticky(), SignInKey: key, SignInKeyFingerprint: fingerprint, Awaiting: awaiting}
		if owner {
			next.Fleet.OwnerDns = true
			var membership []revision.Note
			on, membership = ownerMembership(br, next, on, mesh, fleet, h.now(), func(id string) bool {
				return !keys[id][certificate.FleetHolder(domain)]
			})
			notes = append(notes, membership...)
		}
		owner := addressOwner{br.res.Scope, br.spec.GetService()}
		slot := predicted[owner]
		if slot == 0 {
			if err := h.db.View(ctx, func(tx *store.Tx) error {
				var err error
				slot, err = tx.PreviewFleetAddress(ctx, owner.environment, owner.service, proposed)
				return err
			}); err != nil {
				return nil, authapi.Invalid(err)
			}
			predicted[owner], proposed[slot] = slot, true
		}
		next.Fleet.AddressSlot = slot
		// Said after what the plan does, which leads the plan's notes.
		slots = append(slots, revision.Note{
			Reason: "fleet_address_slot", Ref: ref, Names: []string{domain, br.spec.GetService(), strconv.FormatUint(uint64(slot), 10)},
			Message: fmt.Sprintf("%s uses fleet address slot %d on each replica server", br.spec.GetService(), slot),
		})
		next.Proof = ""
		edits = append(edits, &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: br.res.Scope, Name: br.res.Name},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: next}}, Servers: on,
		})
	}
	slices.Sort(all)
	var shown []string
	for _, srv := range all {
		shown = append(shown, nameOf(srv))
	}
	notes = append(notes, revision.Note{
		Reason: "fleet_route", Ref: ref, Names: append([]string{domain}, shown...),
		Message: domain + " is served from " + serverWords(shown) + ", each sending requests to the healthy replicas wherever they run",
	})
	notes = append(notes, slots...)
	if meshOff {
		notes = append(notes, revision.Note{
			Reason: "fleet_local_only", Ref: ref, Names: []string{domain},
			Message: "The private network is off on some of these servers, so each of them sends " + domain + " to its own replicas alone",
		})
	}
	switch {
	case owner:
		notes = append(notes, revision.Note{Reason: "owner_dns", Ref: ref, Names: []string{domain}, Message: "You keep the records. Dockwell checks public DNS and proves the certificate by HTTP on every ingress."})
	case published:
		// What the record keeper does is reviewed here (L8).
		notes = append(notes, revision.Note{
			Reason: "fleet_records_follow", Ref: ref, Names: []string{domain},
			Message: "Each server's record is written once it serves " + domain + " with its certificate. A server that stops serving it leaves its records within 30 s, and is back once it serves it again",
		})
	default:
		// The note names, after the domain, whether a connected zone holds it, and the
		// addresses to point it at, for the panel's Copy and Connect (#1049, D3).
		zone := ""
		if h.Cloudflare != nil {
			if _, in, err := h.Cloudflare.ZoneRecordsAt(ctx, domain); err == nil && in {
				zone = "zone"
			}
		}
		notes = append(notes, revision.Note{
			Reason: "fleet_records_by_hand", Ref: ref, Names: byHandNames(domain, zone, all, fleet),
			Message: "Dockwell doesn't keep " + domain + "'s DNS records, so they stay as they are. Its traffic path lists the addresses to point it at",
		})
	}
	if summary == "" {
		summary = "Serve " + domain + " from every server"
	}
	c, err := h.Changes.Propose(ctx, summary, edits, nil, changes.Also{Notes: notes})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanFleetDomainResponse{Change: c}), nil
}

// awaitedNow is why an awaited server isn't ingress yet, as Returns judges it: down or
// waiting for its agent, an agent that can't serve fleet routes, its private network off
// with no replica of its own, DNS_MOVE while a move off Cloudflare's proxy holds it, or
// READY, which Returns adds within a minute.
func (h *Handler) awaitedNow(srv *dockwellv1.Server, mesh map[string]bool, runsReplica, leavingProxy bool) dockwellv1.TrafficAwaitedReason {
	switch srv.GetConnection() {
	case dockwellv1.Connection_CONNECTION_CONNECTED:
	case dockwellv1.Connection_CONNECTION_PENDING:
		return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_WAITING_AGENT
	default:
		return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DOWN
	}
	if h.Agents != nil {
		session, ok := h.Agents.Session(srv.GetId())
		switch {
		case !ok:
			return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DOWN
		case !session.BalancesFleet():
			return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_OLD_AGENT
		case !session.FleetAddress():
			return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_NO_FLEET_ADDRESS
		}
	}
	var replicas []string
	if runsReplica {
		replicas = []string{srv.GetId()}
	}
	r := awaitedReason(srv.GetId(), func(string) bool { return true }, mesh, replicas)
	if r == dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_READY && leavingProxy {
		return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DNS_MOVE
	}
	return r
}

// byHandNames are what the note of records kept by hand names: the domain, "zone"
// where a connected zone holds it or "", then each public address of the servers
// it's served from, once.
func byHandNames(domain, zone string, on []string, fleet []*dockwellv1.Server) []string {
	byID := map[string]*dockwellv1.Server{}
	for _, s := range fleet {
		byID[s.GetId()] = s
	}
	names := []string{domain, zone}
	for _, srv := range on {
		for _, a := range publicOf(byID[srv]) {
			if !slices.Contains(names[2:], a.String()) {
				names = append(names, a.String())
			}
		}
	}
	return names
}

type replicaAt struct {
	route   boundRoute
	service string
	server  string
}

type trafficDomainPlan struct {
	domain        string
	envID         string
	routes        []boundRoute
	entries       []string
	trafficRoutes []*dockwellv1.TrafficRoute
	replicas      []replicaAt
	cfRecords     []store.CloudflareRecord
}

type rawFleetStatus struct {
	server string
	ok     bool
	res    *agentv1.FleetStatusResult
	// at is when res was read, which a failed read leaves as it was.
	at time.Time
}

type svcPlacementKey struct {
	scope, service string
}

type svcPlacement struct {
	id     string
	placed []string
}

func (h *Handler) statusWaitDuration() time.Duration {
	if h.statusTimeout > 0 {
		return h.statusTimeout
	}
	return statusWait
}

func (h *Handler) buildTrafficPlan(
	ctx context.Context,
	tx *store.Tx,
	domain, envID, envName, projectName string,
	routes []boundRoute,
	servers map[string]*dockwellv1.Server,
	svcCache map[svcPlacementKey]svcPlacement,
) (*trafficDomainPlan, error) {
	plan := &trafficDomainPlan{
		domain: domain,
		envID:  envID,
		routes: routes,
	}
	for iBr := range routes {
		br := &routes[iBr]
		for _, s := range br.placed {
			if !slices.Contains(plan.entries, s) {
				plan.entries = append(plan.entries, s)
			}
		}
		tr := &dockwellv1.TrafficRoute{
			Path:        br.spec.GetPath(),
			Service:     br.spec.GetService(),
			Environment: envName,
			Project:     projectName,
			Sticky:      br.spec.GetFleet().GetSticky(),
		}
		key := svcPlacementKey{scope: br.res.Scope, service: br.spec.GetService()}
		sp, cached := svcCache[key]
		if !cached {
			if svc, err := tx.GetResource(ctx, "service", br.res.Scope, br.spec.GetService()); err == nil && svc.Spec != nil {
				sp.id = svc.ID
				placed, err := tx.Placement(ctx, svc.ID, svc.Revision)
				if err != nil {
					return nil, err
				}
				sp.placed = placed
			}
			svcCache[key] = sp
		}
		tr.ServiceId = sp.id
		placed := slices.Clone(sp.placed)
		for id := range servers {
			if !slices.Contains(placed, id) && len(h.Fleet.Addresses(fleetingress.Replica{Server: id, Environment: br.res.Scope, Service: br.spec.GetService()})) > 0 {
				placed = append(placed, id)
			}
		}
		slices.Sort(placed)
		for _, s := range placed {
			if !slices.ContainsFunc(plan.replicas, func(r replicaAt) bool { return r.service == br.spec.GetService() && r.server == s }) {
				plan.replicas = append(plan.replicas, replicaAt{route: *br, service: br.spec.GetService(), server: s})
			}
		}
		plan.trafficRoutes = append(plan.trafficRoutes, tr)
		rows, err := tx.CloudflareRecordsOf(ctx, br.res.ID)
		if err != nil {
			return nil, err
		}
		plan.cfRecords = append(plan.cfRecords, rows...)
	}
	// DNS-01 receipts belong to the order, not a route. Show a held
	// challenge alongside the domain's address records.
	if h.DNS != nil {
		uncertain, err := tx.UncertainDNSChallenges(ctx, plan.domain)
		if err != nil {
			return nil, err
		}
		plan.cfRecords = append(plan.cfRecords, uncertain...)
	}
	slices.Sort(plan.entries)
	return plan, nil
}

func (h *Handler) fetchRawStatuses(ctx context.Context, reporters []string) map[string]*rawFleetStatus {
	wait := h.statusWaitDuration()
	results := make([]*rawFleetStatus, len(reporters))
	var wg sync.WaitGroup
	for i, s := range reporters {
		wg.Go(func() {
			cctx, cancel := context.WithTimeout(ctx, wait)
			defer cancel()
			st := h.Fleet.CachedStatus(cctx, s)
			results[i] = &rawFleetStatus{server: s, ok: st.Err == nil && st.Result != nil, res: st.Result, at: st.ReadAt}
		})
	}
	wg.Wait()
	byServer := make(map[string]*rawFleetStatus, len(reporters))
	for _, r := range results {
		byServer[r.server] = r
	}
	return byServer
}

func domainStatuses(plan *trafficDomainPlan, raw map[string]*rawFleetStatus) []*fleetStatus {
	reporters := slices.Clone(plan.entries)
	for i := range plan.replicas {
		if s := plan.replicas[i].server; !slices.Contains(reporters, s) {
			reporters = append(reporters, s)
		}
	}
	byRoute := make(map[string]string, len(plan.routes))
	for i := range plan.routes {
		r := &plan.routes[i]
		byRoute[r.res.Name] = r.spec.GetService()
	}
	statuses := make([]*fleetStatus, len(reporters))
	for i, s := range reporters {
		r := raw[s]
		if r == nil || !r.ok {
			statuses[i] = &fleetStatus{server: s, ok: false}
			continue
		}
		fs := &fleetStatus{
			server:        s,
			ok:            true,
			remotesClosed: r.res.GetRemotesClosed(),
			targets:       r.res.GetTargets(),
		}
		for _, u := range r.res.GetUpstreams() {
			service := byRoute[u.GetName()]
			if u.GetEnvironment() != plan.envID || service == "" {
				continue
			}
			to := u.GetServerId()
			if to == "" {
				to = s
			}
			fs.sampled += u.GetSampled()
			fs.to = append(fs.to, sampledAt{
				server: to, service: service, sampled: u.GetSampled(),
				direct: u.GetFleetAddress() != "", ready: u.GetFleetAddressReady(),
				legacy: u.GetAddress() != "" && !u.GetFleetAddressSelected(),
			})
		}
		statuses[i] = fs
	}
	return statuses
}

func (h *Handler) buildTrafficPath(
	ctx context.Context,
	plan *trafficDomainPlan,
	servers map[string]*dockwellv1.Server,
	mesh map[string]bool,
	raw map[string]*rawFleetStatus,
	mayOpenNetworks bool,
	refreshMove bool,
	forceMoveCheck bool,
	allRoutes []zoneRoute,
) (*dockwellv1.TrafficPath, error) {
	path := &dockwellv1.TrafficPath{
		Domain:        plan.domain,
		EnvironmentId: plan.envID,
		Balancing:     dockwellv1.TrafficBalancing_TRAFFIC_BALANCING_LEAST_CONNECTIONS,
		ProbeSeconds:  uint32(ingress.FleetProbeEvery / time.Second),
		DrainSeconds:  uint32(fleetingress.DrainFor / time.Second),
		Routes:        plan.trafficRoutes,
		OneServer:     !slices.ContainsFunc(plan.routes, func(br boundRoute) bool { return br.spec.GetFleet() != nil }),
	}
	if h.DNS != nil {
		held, err := h.DNS.Held(ctx)
		if err != nil {
			return nil, err
		}
		path.DnsWorkHeld = held
	}
	// A change the fleet guard keeps refusing here, and why (ADR 0147).
	if h.FleetRefusal != nil {
		r, ok, err := h.FleetRefusal(ctx, plan.domain)
		if err != nil {
			return nil, err
		}
		if ok {
			path.RefusedChange, path.RefusedReason, path.RefusedServerIds = r.Summary, r.Message, r.ServerIDs
			if r.Reason != "" {
				path.RefusedGapReason, path.RefusedGapFamily, path.RefusedGapAddress = r.Reason, 4, r.Address
				if r.Family == 6 {
					path.RefusedGapFamily = 6
				}
				if r.Until > 0 {
					path.RefusedGapUntil = timestamppb.New(time.UnixMilli(r.Until))
				}
			}
		}
	}
	for iBr := range plan.routes {
		br := &plan.routes[iBr]
		if br.spec.GetFleet().GetSticky() {
			path.Balancing = dockwellv1.TrafficBalancing_TRAFFIC_BALANCING_STICKY
		}
	}
	statuses := domainStatuses(plan, raw)
	var total uint64
	for _, st := range statuses[:len(plan.entries)] {
		total += st.sampled
	}
	share := func(n uint64) float64 {
		if total == 0 {
			return 0
		}
		return float64(n) / float64(total)
	}
	for i, s := range plan.entries {
		srv := servers[s]
		ti := &dockwellv1.TrafficIngress{ServerId: s, ServerName: srv.GetName(), Region: srv.GetLabels()[fleetingress.RegionLabel], Share: share(statuses[i].sampled)}
		ti.Stale = srv.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED
		healthy, known := h.Fleet.Standing(s, plan.domain)
		old := false
		if h.Agents != nil {
			if session, ok := h.Agents.Session(s); ok && !session.BalancesFleet() {
				old = true
			}
		}
		remotesClosed := statuses[i].remotesClosed && slices.ContainsFunc(plan.replicas, func(r replicaAt) bool { return r.server != s })
		ti.Problem, ti.Message = ingressProblem(srv, old, remotesClosed, known, healthy)
		ti.Healthy = ti.Problem == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED ||
			ti.Problem == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED && (!known || healthy)
		h.provenOn(ti, plan.domain)
		if !path.OneServer && byHand(plan.routes) {
			ti.UnprovenReason = UnprovenByHand
		}
		path.Ingress = append(path.Ingress, ti)
	}
	for iR := range plan.replicas {
		r := &plan.replicas[iR]
		srv := servers[r.server]
		n := replicaSampled(statuses[:len(plan.entries)], r.server, r.service)
		replica := fleetingress.Replica{Server: r.server, Environment: plan.envID, Service: r.service}
		tr := &dockwellv1.TrafficReplica{
			Service: r.service, ServerId: r.server, ServerName: srv.GetName(), Region: srv.GetLabels()[fleetingress.RegionLabel],
			Health:        h.Fleet.Replica(resource.Ref{Kind: "service", Scope: plan.envID, Name: r.service}, r.server),
			Draining:      fleetReplicaDraining(replica, statuses),
			Share:         share(n),
			Reachable:     mesh[r.server],
			EnvironmentId: plan.envID,
		}
		if !path.OneServer {
			problem := fleetAddressProblem(h.fleetAddressAgent(r.server), replica, srv.GetName(), statuses)
			tr.FleetAddressProblem = problem.text
			tr.FleetAddressReason = problem.reason
			tr.RangeConflict = shownConflict(problem.conflict, mayOpenNetworks)
			tr.ReplicaNetworks = problem.networks
			tr.AgentOutdated = problem.reason == dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_AGENT_OUTDATED
			tr.LinkHold = trafficLinkHold(h.Fleet, replica, servers)
		}
		path.Replicas = append(path.Replicas, tr)
		path.Mesh = path.GetMesh() || mesh[r.server]
	}
	if h.CloudTrafficEntry != nil {
		entry, err := h.CloudTrafficEntry(ctx, plan.domain)
		if err != nil {
			return nil, err
		}
		if entry != nil {
			blockReason := publish.CloudEntryNotBlocked
			if h.db != nil {
				_ = h.db.View(ctx, func(tx *store.Tx) error {
					if states, serr := publish.BlockingCloudEntryStates(ctx, tx); serr == nil {
						blockReason = states[strings.ToLower(strings.TrimSpace(plan.domain))]
					}
					return nil
				})
			}
			switch {
			case len(entry.GetAddresses()) == 0 || entry.GetCleanupNeeded():
				// Creating, draining, or cleanup: direct DNS carries traffic,
				// and pending_cloud_entry holds Move actions and renders status (E4).
				path.PendingCloudEntry = entry
			case entry.GetRemovalPending() || blockReason != publish.CloudEntryNotBlocked:
				// Switching or removal-committed-not-yet-restored: the entry
				// still carries traffic (cloud_entry), AND pending_cloud_entry
				// marks it in transition so Move actions stay hidden (E4).
				path.CloudEntry = entry
				path.PendingCloudEntry = &dockwellv1.CloudTrafficEntry{
					Provider:       entry.GetProvider(),
					Name:           entry.GetName(),
					Location:       entry.GetLocation(),
					Pool:           entry.GetPool(),
					FloatingIp:     entry.GetFloatingIp(),
					RemovalPending: entry.GetRemovalPending(),
					CleanupNeeded:  entry.GetCleanupNeeded() || blockReason == publish.CloudEntryNeedsCleanup,
				}
			default:
				path.CloudEntry = entry
			}
		}
	}
	kinds := h.providerKinds(ctx)
	var moveView *publish.MoveView
	if h.Cloudflare != nil {
		if mv, err := h.Cloudflare.MoveStatus(ctx, plan.domain, refreshMove, forceMoveCheck); err == nil && mv != nil {
			moveView = mv
		}
	}
	if moveView != nil {
		var fromRecs, toRecs []store.CloudflareRecord
		for i := range plan.cfRecords {
			row := plan.cfRecords[i]
			if row.Provider == moveView.Move.ToProvider {
				toRecs = append(toRecs, row)
			} else {
				fromRecs = append(fromRecs, row)
			}
		}
		path.Entry = h.trafficEntryForProvider(plan, fromRecs, moveView.Move.FromProvider, moveView.Move.FromProviderKind, moveView.Move.FromZone, false, servers, kinds, true, path.CloudEntry, true)
		destEntry := h.trafficEntryForProvider(plan, toRecs, moveView.Move.ToProvider, moveView.Move.ToProviderKind, moveView.Move.ToZone, resourcev1.RouteWay(moveView.Move.ToWay) == resourcev1.RouteWay_ROUTE_WAY_PROXY, servers, kinds, true, path.CloudEntry, false)
		path.DnsMove = trafficDNSMoveProto(moveView, destEntry, servers)
		if moveView.Move.BatchID != "" && refreshMove && h.Cloudflare != nil {
			if bv, berr := h.Cloudflare.BatchViewByID(ctx, moveView.Move.BatchID); berr != nil {
				if h.logger != nil {
					h.logger.WarnContext(ctx, "couldn't read DNS move batch state", slog.String("domain", plan.domain), slog.String("batch_id", moveView.Move.BatchID), slog.String("error", berr.Error()))
				}
				// Z12: fail closed rather than exposing member nameservers on batch read error.
				path.DnsMove.ExpectedNameservers = nil
			} else if bv != nil {
				batchProto := h.trafficMoveBatchProto(ctx, bv, allRoutes)
				path.DnsMove.Batch = batchProto
				// Prompt the registrar switch only once every active member
				// in the zone batch has live destination records and no
				// unjoined/tunnel/cloud-entry domain remains in the zone (D7, Z1).
				path.DnsMove.ExpectedNameservers = slices.Clone(batchProto.GetExpectedNameservers())
			} else {
				path.DnsMove.ExpectedNameservers = nil
			}
		} else if moveView.Move.BatchID == "" && refreshMove {
			// Z5: hold Copy nameservers on a standalone move when other
			// Dockwell domains in the same zone are still on from_provider.
			h.applyStandaloneZoneSiblingHold(ctx, path, moveView, allRoutes)
		}
		// One domain's path, asked for itself, says which provider renews the
		// moving domain's single-domain DNS-01 certificate (ADR 0138, part d1, D8).
		// On a store or decode error, log it and leave only that line out so the
		// admin keeps Traffic path with Finish, Cancel and Check again (K3).
		if refreshMove {
			renewal, err := h.moveCertificateRenewal(ctx, plan, moveView)
			if err != nil {
				if h.logger != nil {
					h.logger.WarnContext(ctx, "couldn't read the moving domain's certificate renewal line", slog.String("domain", plan.domain), slog.String("error", err.Error()))
				}
			} else {
				path.DnsMove.CertificateRenewal = renewal
			}
		}
	} else {
		path.Entry = h.trafficEntryFromRecords(plan, servers, kinds, path.CloudEntry)
	}
	// A spent share of a guarded provider's request budget holds up the
	// keeper's restores or drift's checks: Traffic path says until when (ADR 0143).
	if e := path.Entry; e != nil && h.DNS != nil && e.GetProvider() != "" && dnsprovider.IsGuarded(e.GetProviderKind()) {
		until, err := h.DNS.BudgetUntil(ctx, e.GetProvider(), e.GetZone())
		switch {
		case err != nil:
			// Traffic path still says the rest; the budget's reading is logged.
			h.logger.WarnContext(ctx, "couldn't read a DNS provider's request budget", slog.String("provider", e.GetProvider()), slog.String("error", err.Error()))
		case !until.IsZero():
			e.BudgetUntil = timestamppb.New(until)
		}
	}
	// One domain's path, asked for itself, says which provider renews the
	// certificate of a domain whose DNS management was released (ADR 0138).
	if refreshMove && h.Cloudflare != nil {
		for iBr := range plan.routes {
			br := &plan.routes[iBr]
			pub := br.spec.GetPublish()
			if br.spec.GetFleet() == nil || pub.GetWay() != resourcev1.RouteWay_ROUTE_WAY_FRONT || pub.GetCertificateDnsProvider() == "" {
				continue
			}
			if renewal, err := h.Cloudflare.RenewalOf(ctx, br.res.ID, br.res.Scope, plan.domain, pub, forceMoveCheck); err == nil {
				path.CertificateRenewal = trafficRenewalProto(renewal)
			}
			break
		}
	}
	// The servers its plan left out and the control plane still waits for, each with why it isn't ingress yet
	// (#1049's review, M4): what the plan promised, kept in sight until it's kept.
	leavingProxy := slices.ContainsFunc(plan.routes, func(br boundRoute) bool {
		return leavingProxyMove(br.spec.GetPublish())
	})
	for iBr := range plan.routes {
		br := &plan.routes[iBr]
		for _, id := range br.spec.GetFleet().GetAwaiting() {
			srv := servers[id]
			if srv == nil || slices.Contains(br.placed, id) || slices.ContainsFunc(path.Awaiting, func(a *dockwellv1.TrafficAwaited) bool { return a.GetServerId() == id }) {
				continue
			}
			runs := slices.ContainsFunc(plan.replicas, func(r replicaAt) bool { return r.service == br.spec.GetService() && r.server == id })
			path.Awaiting = append(path.Awaiting, &dockwellv1.TrafficAwaited{
				ServerId: id, ServerName: srv.GetName(), Reason: h.awaitedNow(srv, mesh, runs, leavingProxy),
			})
		}
	}
	slices.SortFunc(path.Awaiting, func(a, b *dockwellv1.TrafficAwaited) int {
		return strings.Compare(a.GetServerName(), b.GetServerName())
	})
	return path, nil
}

// GetTrafficPath says how a request for a fleet domain travels (ADR 0120).
func (h *Handler) GetTrafficPath(ctx context.Context, req *connect.Request[dockwellv1.GetTrafficPathRequest]) (*connect.Response[dockwellv1.GetTrafficPathResponse], error) {
	b, err := h.findDomain(ctx, req.Msg.GetDomain())
	if err != nil {
		return nil, err
	}
	if err := checkDomainRole(ctx, b, store.RoleViewer); err != nil {
		return nil, err
	}
	if req.Msg.GetCheckGuardedDns() && h.DNS != nil {
		if err := checkDomainRole(ctx, b, store.RoleDeveloper); err != nil {
			return nil, err
		}
		if err := h.DNS.Recheck(ctx, strings.ToLower(strings.TrimSpace(req.Msg.GetDomain()))); err != nil {
			return nil, err
		}
	}
	if req.Msg.GetCheckDnsMove() && !callerIsInstallAdmin(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only an install admin can force a DNS move check"))
	}
	domain := strings.ToLower(strings.TrimSpace(req.Msg.GetDomain()))
	// A domain served from one server has a traffic path while Dockwell
	// publishes it at a DNS provider, or while an active DNS move (including
	// an interrupted release) remains on it (ADR 0138, section 8, part b, B6).
	hasTraffic := slices.ContainsFunc(b.routes, func(br boundRoute) bool {
		return br.spec.GetFleet() != nil || movable(br.spec.GetPublish())
	})
	if !hasTraffic {
		if err := h.db.View(ctx, func(tx *store.Tx) error {
			move, err := tx.DNSProviderMoveOf(ctx, domain)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			hasTraffic = store.IsActiveDNSMovePhase(move.Phase)
			return nil
		}); err != nil {
			return nil, err
		}
	}
	if !hasTraffic {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s is served from one server, so it has no traffic path across servers", domain))
	}
	if h.Fleet == nil || h.Fleet.Servers == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane doesn't serve domains from several servers"))
	}
	servers := map[string]*dockwellv1.Server{}
	for _, s := range h.Fleet.Servers() {
		servers[s.GetId()] = s
	}
	var plan *trafficDomainPlan
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		envName, projectName := "", ""
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				if e.ID == b.envID {
					envName, projectName = e.Name, p.Name
				}
			}
		}
		plan, err = h.buildTrafficPlan(ctx, tx, domain, b.envID, envName, projectName, b.routes, servers, map[svcPlacementKey]svcPlacement{})
		return err
	}); err != nil {
		return nil, err
	}
	reporters := slices.Clone(plan.entries)
	for i := range plan.replicas {
		if s := plan.replicas[i].server; !slices.Contains(reporters, s) {
			reporters = append(reporters, s)
		}
	}
	raw := h.fetchRawStatuses(ctx, reporters)
	path, err := h.buildTrafficPath(ctx, plan, servers, h.Fleet.MeshRunning(), raw, callerIsInstallAdmin(ctx), true, req.Msg.GetCheckDnsMove(), b.allRoutes)
	if err != nil {
		return nil, err
	}
	if err := h.ownerTraffic(ctx, path, plan, req.Msg.GetCheckOwnerDns()); err != nil {
		return nil, err
	}
	var preview *dockwellv1.DnsZoneBatchPreview
	if path.GetDnsMove() == nil && path.GetPendingCloudEntry() == nil {
		var pub *resourcev1.RoutePublish
		for i := range b.routes {
			if p := b.routes[i].spec.GetPublish(); p != nil && (pub == nil || b.routes[i].spec.GetFleet() != nil) {
				pub = p
			}
		}
		if p, perr := h.zoneBatchPreview(ctx, domain, b.projectID, pub, path.GetEntry().GetZone(), b.allRoutes); perr == nil {
			preview = p
		}
	}
	return connect.NewResponse(&dockwellv1.GetTrafficPathResponse{Path: path, ZoneBatchPreview: preview}), nil
}

// ListTrafficPaths returns the traffic path of every fleet domain the caller
// may see, reading routes once and asking each involved server's agent for
// status once per call (ADR 0120, #1049).
func (h *Handler) ListTrafficPaths(ctx context.Context, req *connect.Request[dockwellv1.ListTrafficPathsRequest]) (*connect.Response[dockwellv1.ListTrafficPathsResponse], error) {
	env, svc := req.Msg.GetEnvironment(), req.Msg.GetService()
	if svc != "" && env == "" {
		return nil, connect.NewError(connect.CodeInvalidArgument, errors.New("a service's name is unique only in its environment, so name the environment too"))
	}
	servers := map[string]*dockwellv1.Server{}
	if h.Fleet != nil && h.Fleet.Servers != nil {
		for _, s := range h.Fleet.Servers() {
			servers[s.GetId()] = s
		}
	}
	type groupedDomain struct {
		envID       string
		envName     string
		projectID   string
		projectName string
		routes      []boundRoute
		fleet       bool
	}
	var plans []*trafficDomainPlan
	var allRoutes []zoneRoute
	var batchedDomains map[string]bool
	hasFleet := false
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		type envInfo struct {
			envName     string
			projectID   string
			projectName string
		}
		envs := map[string]envInfo{}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				envs[e.ID] = envInfo{envName: e.Name, projectID: p.ID, projectName: p.Name}
			}
		}
		stored, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		activeMoves := map[string]bool{}
		batchedDomains = map[string]bool{}
		moves, err := tx.DNSProviderMovesActive(ctx)
		if err != nil {
			return err
		}
		for i := range moves {
			dom := strings.ToLower(moves[i].Domain)
			activeMoves[dom] = true
			if moves[i].BatchID != "" {
				batchedDomains[dom] = true
			}
		}
		hasActiveMove := len(moves) > 0
		var cloudEntries map[string]publish.CloudEntryBlockReason
		if hasActiveMove {
			cloudEntries = activeCloudEntryStates(ctx, tx)
		}
		zoneByDomain := map[string]*zoneRoute{}
		byDomain := map[string]*groupedDomain{}
		for i := range stored {
			r := stored[i]
			if r.Spec == nil {
				continue
			}
			// Y5: skip decrypting routes outside the requested environment when
			// no DNS move is active to need cross-environment zone holds.
			if env != "" && !hasActiveMove && r.Scope != env {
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
			domain := strings.ToLower(strings.TrimSpace(rt.GetDomain()))
			if domain == "" {
				continue
			}
			info := envs[r.Scope]
			if hasActiveMove {
				collectZoneRoute(zoneByDomain, r, rt, info.projectID, cloudEntries[domain])
			}
			if env != "" && r.Scope != env {
				continue
			}
			g := byDomain[domain]
			if g == nil {
				g = &groupedDomain{envID: r.Scope, envName: info.envName, projectID: info.projectID, projectName: info.projectName}
				byDomain[domain] = g
			}
			g.fleet = g.fleet || rt.GetFleet() != nil
			g.routes = append(g.routes, boundRoute{res: r, spec: rt})
		}
		allRoutes = sortZoneRoutes(zoneByDomain)
		var names []string
		for domain, g := range byDomain {
			if !g.fleet && !activeMoves[domain] {
				continue
			}
			if svc != "" && !slices.ContainsFunc(g.routes, func(br boundRoute) bool { return br.spec.GetService() == svc }) {
				continue
			}
			if err := checkDomainRole(ctx, &domainBinding{projectID: g.projectID}, store.RoleViewer); err != nil {
				continue
			}
			names = append(names, domain)
		}
		if len(names) == 0 {
			return nil
		}
		hasFleet = true
		if h.Fleet == nil || h.Fleet.Servers == nil {
			return nil
		}
		slices.Sort(names)
		svcCache := map[svcPlacementKey]svcPlacement{}
		for _, domain := range names {
			g := byDomain[domain]
			for i := range g.routes {
				placed, err := tx.Placement(ctx, g.routes[i].res.ID, g.routes[i].res.Revision)
				if err != nil {
					return err
				}
				g.routes[i].placed = placed
			}
			plan, err := h.buildTrafficPlan(ctx, tx, domain, g.envID, g.envName, g.projectName, g.routes, servers, svcCache)
			if err != nil {
				return err
			}
			plans = append(plans, plan)
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if !hasFleet {
		return connect.NewResponse(&dockwellv1.ListTrafficPathsResponse{}), nil
	}
	if h.Fleet == nil || h.Fleet.Servers == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane doesn't serve domains from several servers"))
	}
	var reporters []string
	for _, plan := range plans {
		for _, s := range plan.entries {
			if !slices.Contains(reporters, s) {
				reporters = append(reporters, s)
			}
		}
		for i := range plan.replicas {
			if s := plan.replicas[i].server; !slices.Contains(reporters, s) {
				reporters = append(reporters, s)
			}
		}
	}
	raw := h.fetchRawStatuses(ctx, reporters)
	mesh := h.Fleet.MeshRunning()
	mayOpenNetworks := callerIsInstallAdmin(ctx)
	res := &dockwellv1.ListTrafficPathsResponse{Paths: make([]*dockwellv1.TrafficPath, 0, len(plans))}
	for _, plan := range plans {
		path, err := h.buildTrafficPath(ctx, plan, servers, mesh, raw, mayOpenNetworks, false, false, allRoutes)
		if err != nil {
			return nil, err
		}
		// The detail view offers only ready, approved addresses.
		for i := range plan.routes {
			if plan.routes[i].spec.GetFleet().GetOwnerDns() {
				path.Entry.PointAt = nil
				break
			}
		}
		res.Paths = append(res.Paths, path)
	}
	if h.Cloudflare != nil {
		pathByDomain := make(map[string]*dockwellv1.TrafficPath, len(res.Paths))
		returnedDomains := make(map[string]bool, len(res.Paths))
		for _, p := range res.Paths {
			dom := strings.ToLower(p.GetDomain())
			returnedDomains[dom] = true
			pathByDomain[dom] = p
		}
		if activeBatches, berr := h.Cloudflare.ActiveBatchViews(ctx); berr != nil {
			if h.logger != nil {
				h.logger.WarnContext(ctx, "couldn't read active DNS move batches", slog.String("error", berr.Error()))
			}
			// Z12, Y5: fail closed on batch read error only for paths whose move
			// belongs to a batch; standalone moves keep their own sibling hold.
			for _, p := range res.Paths {
				if p.GetDnsMove() != nil && batchedDomains[strings.ToLower(p.GetDomain())] {
					p.DnsMove.ExpectedNameservers = nil
				}
			}
		} else if len(activeBatches) > 0 {
			for _, bv := range activeBatches {
				pb := h.trafficMoveBatchProto(ctx, bv, allRoutes)
				if pb == nil || len(pb.GetMembers()) == 0 {
					continue
				}
				if env != "" && !slices.ContainsFunc(pb.GetMembers(), func(m *dockwellv1.TrafficDnsMoveBatchMember) bool {
					return returnedDomains[strings.ToLower(m.GetDomain())]
				}) {
					continue
				}
				res.MoveBatches = append(res.MoveBatches, pb)
				for _, m := range pb.GetMembers() {
					if p := pathByDomain[strings.ToLower(m.GetDomain())]; p != nil && p.GetDnsMove() != nil {
						p.DnsMove.Batch = pb
						p.DnsMove.ExpectedNameservers = slices.Clone(pb.GetExpectedNameservers())
					}
				}
			}
		}
		// Z5, X7c: apply standalone sibling hold on any single-domain move in
		// ListTrafficPaths, and fail closed (clearing nameservers) if a batched
		// move's batch was absent from ActiveBatchViews or MoveStatus fails.
		for _, p := range res.Paths {
			if p.GetDnsMove() == nil || p.GetDnsMove().GetBatch() != nil {
				continue
			}
			dom := strings.ToLower(p.GetDomain())
			if batchedDomains[dom] {
				p.DnsMove.ExpectedNameservers = nil
				continue
			}
			mv, err := h.Cloudflare.MoveStatus(ctx, p.GetDomain(), false, false)
			if err != nil || mv == nil || mv.Move.BatchID != "" {
				p.DnsMove.ExpectedNameservers = nil
				continue
			}
			h.applyStandaloneZoneSiblingHold(ctx, p, mv, allRoutes)
		}
	}
	return connect.NewResponse(res), nil
}

// ingressProblem is why an ingress server doesn't serve a fleet domain, with its
// agent's words for an ingress problem. One that isn't connected is down, or, if
// its agent never connected, waiting for it, as the server list says them (#1049).
// remotesClosed is for one that can't reach replicas on other servers while there
// are some; known and healthy are what the domain check last said of it.
func ingressProblem(srv *dockwellv1.Server, old, remotesClosed, known, healthy bool) (dockwellv1.TrafficProblem, string) {
	switch {
	case srv.GetConnection() == dockwellv1.Connection_CONNECTION_PENDING:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_WAITING_AGENT, ""
	case srv.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OFFLINE, ""
	case old:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OLD_AGENT, ""
	case srv.GetIngress() != nil && srv.GetIngress().GetProblem() != dockwellv1.IngressProblem_INGRESS_PROBLEM_UNSPECIFIED:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_INGRESS, srv.GetIngress().GetMessage()
	case remotesClosed:
		// It may serve still, from its own replicas: the domain check says.
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED, ""
	case known && !healthy:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_NOT_SERVING, ""
	}
	return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED, ""
}

// replicaSampled counts what the ingress servers sent to one app's replica on a
// server: a domain whose routes reach two apps on that server shares its requests
// between them, so each counts only its own app's.
func replicaSampled(ingresses []*fleetStatus, server, service string) uint64 {
	var n uint64
	for _, st := range ingresses {
		for _, to := range st.to {
			if to.server == server && to.service == service {
				n += to.sampled
			}
		}
	}
	return n
}

type sampledAt struct {
	server, service string
	sampled         uint64
	direct, ready   bool
	legacy          bool
}

type fleetStatus struct {
	server  string
	ok      bool
	sampled uint64
	to      []sampledAt
	targets []*agentv1.FleetTargetStatus
	// remotesClosed says its proxy lists no replica on another server now.
	remotesClosed bool
}

// trafficLinkHold is why fleet ingress holds a replica for its link to a database
// on another server, or nil while its links answer (ADR 0134).
func trafficLinkHold(v *fleetingress.View, replica fleetingress.Replica, servers map[string]*dockwellv1.Server) *dockwellv1.TrafficLinkHold {
	h, ok := v.LinkHold(replica)
	if !ok {
		return nil
	}
	out := &dockwellv1.TrafficLinkHold{
		Link: h.Link, Database: h.Database, DatabaseId: h.DatabaseID,
		DatabaseServerId: h.DatabaseServer, DatabaseServer: servers[h.DatabaseServer].GetName(),
		Problem: h.Problem, ProblemPort: h.Port, PassedOver: h.PassedOver, KeptAlone: h.KeptAlone,
	}
	if !h.Since.IsZero() {
		out.Since = timestamppb.New(h.Since)
	}
	return out
}

func fleetReplicaDraining(replica fleetingress.Replica, statuses []*fleetStatus) bool {
	for _, status := range statuses {
		if status.server != replica.Server || !status.ok {
			continue
		}
		for _, target := range status.targets {
			if target.GetEnvironment() == replica.Environment && target.GetService() == replica.Service && target.GetDraining() && target.GetFence() != "" {
				return true
			}
		}
	}
	return false
}

// shownConflict is a range conflict as a caller sees it: a Docker network's Engine
// ID only for one who may open Docker networks, an install admin, as the server's
// networks aren't the caller's project's (#1041's review, L4). The name stays, as
// the agent's words, which every caller sees, give it too.
func shownConflict(c *dockwellv1.FleetRangeConflict, mayOpenNetworks bool) *dockwellv1.FleetRangeConflict {
	if c == nil || mayOpenNetworks || c.GetNetworkId() == "" {
		return c
	}
	shown := proto.CloneOf(c)
	shown.NetworkId = ""
	return shown
}

// fleetAddressAgent is what a replica's server's agent said of fleet addresses as
// it connected.
type fleetAddressAgent interface {
	FleetAddress() bool
	FleetAddressProblem() string
	FleetAddressReason() dockwellv1.FleetAddressReason
}

// fleetAddressAgent is a server's connected agent, or nil.
func (h *Handler) fleetAddressAgent(server string) fleetAddressAgent {
	if h.Agents != nil {
		if session, ok := h.Agents.Session(server); ok {
			return session
		}
	}
	return nil
}

// fleetAddressProblem says what to check when a replica can't use its fleet address,
// with the code for it, which an agent's own problem carries as it said it, and
// unspecified from an agent older than the codes: an agent that reports no fleet
// address support and no reason of its own is too old to have one. A range
// conflict comes with what conflicts (#1041), and a replica on no Docker bridge
// with the networks it's on (#1060). agent is the replica's server's agent, nil
// while it's away.
func fleetAddressProblem(agent fleetAddressAgent, replica fleetingress.Replica, serverName string, statuses []*fleetStatus) addressProblem {
	if agent != nil && !agent.FleetAddress() {
		if problem := agent.FleetAddressProblem(); problem != "" {
			return addressProblem{text: problem, reason: agent.FleetAddressReason()}
		}
		return addressProblem{text: "Update the agent on " + serverName + " to check its replicas", reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_AGENT_OUTDATED}
	}
	checked, ready, legacy := false, false, false
	for _, st := range statuses {
		if st.server == replica.Server {
			for _, target := range st.targets {
				if target.GetEnvironment() == replica.Environment && target.GetService() == replica.Service && target.GetProblem() != "" {
					return addressProblem{text: target.GetProblem(), reason: target.GetReason(), conflict: target.GetRangeConflict(), networks: target.GetNetworks()}
				}
			}
		}
		for _, up := range st.to {
			if up.server == replica.Server && up.service == replica.Service {
				checked = checked || up.direct
				ready = ready || up.ready
				legacy = legacy || up.legacy
			}
		}
	}
	if legacy {
		return addressProblem{
			text:   "An ingress still has this replica's Docker address during handoff. Verify the fleet address before replacing the replica",
			reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_DOCKER_ADDRESS_HELD,
		}
	}
	if checked && !ready {
		return addressProblem{
			text:   "The replica's fleet address has not answered. Check its private network path and that the app listens on all IPv4 addresses",
			reason: dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NOT_ANSWERING,
		}
	}
	return addressProblem{}
}

// addressProblem is what fleetAddressProblem says: its words, its code, and what
// the code names, where it names something.
type addressProblem struct {
	text     string
	reason   dockwellv1.FleetAddressReason
	conflict *dockwellv1.FleetRangeConflict
	networks []*dockwellv1.FleetReplicaNetwork
}

func cloudEntryOwnership(ce *dockwellv1.CloudTrafficEntry) (ownsV4, ownsV6 bool, addrs []netip.Addr) {
	if ce == nil || len(ce.GetAddresses()) == 0 {
		return false, false, nil
	}
	for _, raw := range ce.GetAddresses() {
		a, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		a = a.Unmap()
		if a.Is4() {
			ownsV4 = true
			addrs = append(addrs, a)
		} else if a.Is6() && !ce.GetFloatingIp() {
			ownsV6 = true
			addrs = append(addrs, a)
		}
	}
	return ownsV4, ownsV6, addrs
}

func cloudEntryMatchesAddr(addrs []netip.Addr, recType, content string) bool {
	if len(addrs) == 0 {
		return false
	}
	a, err := netip.ParseAddr(strings.TrimSpace(content))
	if err != nil {
		return false
	}
	a = a.Unmap()
	if (recType == "A" && !a.Is4()) || (recType == "AAAA" && !a.Is6()) {
		return false
	}
	return slices.Contains(addrs, a)
}

func appendMissingCloudEntryRecords(entry *dockwellv1.TrafficEntry, addrs []netip.Addr) {
	for _, a := range addrs {
		typ := "A"
		if a.Is6() {
			typ = "AAAA"
		}
		addrStr := a.String()
		if !slices.ContainsFunc(entry.Records, func(r *dockwellv1.TrafficRecord) bool {
			return r.GetType() == typ && r.GetAddress() == addrStr
		}) {
			entry.Records = append(entry.Records, &dockwellv1.TrafficRecord{Type: typ, Address: addrStr})
		}
	}
}

// trafficEntryFromRecords is how clients find an ingress server: the records
// Dockwell keeps at its DNS provider, each with its server, or the addresses to
// point the domain at.
func (h *Handler) trafficEntryFromRecords(plan *trafficDomainPlan, servers map[string]*dockwellv1.Server, providerKinds map[string]string, cloudEntry *dockwellv1.CloudTrafficEntry) *dockwellv1.TrafficEntry {
	entry := &dockwellv1.TrafficEntry{}
	byAddress := map[netip.Addr]string{}
	var pointAt []string
	for _, s := range plan.entries {
		for _, a := range publicOf(servers[s]) {
			byAddress[a] = s
			if !slices.Contains(pointAt, a.String()) {
				pointAt = append(pointAt, a.String())
			}
		}
	}
	for iBr := range plan.routes {
		br := &plan.routes[iBr]
		switch br.spec.GetPublish().GetWay() {
		case resourcev1.RouteWay_ROUTE_WAY_SERVER_TUNNEL, resourcev1.RouteWay_ROUTE_WAY_OWN_TUNNEL:
			entry.Tunnel = true
		case resourcev1.RouteWay_ROUTE_WAY_PROXY:
			entry.Proxied = true
		case resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED, resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS, resourcev1.RouteWay_ROUTE_WAY_FRONT:
		}
		if p := br.spec.GetPublish().GetProvider(); p != "" {
			entry.Provider = p
		}
	}
	ownsV4, ownsV6, entryAddrs := cloudEntryOwnership(cloudEntry)
	for iRow := range plan.cfRecords {
		row := &plan.cfRecords[iRow]
		if row.Type == "TXT" && row.Provider == entry.Provider && (row.State == store.DNSUnsure || row.State == store.DNSWriting) {
			entry.UnsureRecords = append(entry.UnsureRecords, &dockwellv1.TrafficForeignRecord{Name: row.Name, Type: row.Type, Value: row.Content})
		}
		if row.Type != "A" && row.Type != "AAAA" {
			continue
		}
		entry.Zone, entry.Ttl = row.Zone, uint32(max(row.TTL, 0)) //nolint:gosec // a TTL
		if entry.ProviderKind == "" {
			if row.ProviderKind != "" {
				entry.ProviderKind = row.ProviderKind
			} else if strings.HasPrefix(row.ID, "hz:") {
				entry.ProviderKind = dnsprovider.Hetzner
			}
		}
		// While a Hetzner Cloud entry owns IPv4 (and IPv6 for a load balancer),
		// direct per-server receipts are held as fallback and must not appear
		// as withdrawn/unhealthy in Step 1 (ADR 0138, part e). Skip server
		// attribution ONLY for entry receipts or entry addresses so older
		// single-server records written before #1189 (ServerID == "") keep
		// naming their server (E3).
		isEntryRow := (row.Fleet && row.ServerID == "") || cloudEntryMatchesAddr(entryAddrs, row.Type, row.Content)
		if !isEntryRow && ((row.Type == "A" && ownsV4) || (row.Type == "AAAA" && ownsV6)) {
			continue
		}
		rec := &dockwellv1.TrafficRecord{Type: row.Type, Address: row.Content, Withdrawn: row.State == store.CloudflareWithdrawn, ExternallyEdited: row.State == store.CloudflareChanged}
		if rec.Withdrawn && row.CheckedAt != nil {
			rec.WithdrawnAt = timestamppb.New(*row.CheckedAt)
		}
		if !isEntryRow {
			if a, err := netip.ParseAddr(row.Content); err == nil {
				if s, ok := byAddress[a.Unmap()]; ok {
					rec.ServerId, rec.ServerName = s, servers[s].GetName()
				}
			}
		}
		if row.State == store.DNSUnsure || row.State == store.DNSWriting || row.ForeignValue {
			issue := &dockwellv1.TrafficForeignRecord{Name: row.Name, Type: row.Type, Value: row.Content, Server: rec.ServerName}
			if row.ForeignValue {
				entry.ForeignRecords = append(entry.ForeignRecords, issue)
			} else {
				entry.UnsureRecords = append(entry.UnsureRecords, issue)
				continue
			}
		}
		entry.Records = append(entry.Records, rec)
	}
	if entry.Provider != "" && len(entryAddrs) > 0 {
		appendMissingCloudEntryRecords(entry, entryAddrs)
	}
	if entry.Ttl == 0 && len(entry.Records) > 0 {
		entry.Ttl = publish.FleetTTL
	}
	// A provider's TTL floor above a fleet record's 60 s keeps a failed server
	// in some visitors' DNS that long (ADR 0143, section 3).
	if dnsprovider.IsGuarded(cmp.Or(entry.ProviderKind, providerKinds[entry.Provider])) && entry.Ttl > publish.FleetTTL {
		entry.TtlFloor = entry.Ttl
	}
	if len(entry.Records) == 0 && len(entry.UnsureRecords) == 0 && !entry.Tunnel {
		entry.Provider = ""
		entry.ProviderKind = ""
		entry.PointAt = pointAt
	} else if entry.ProviderKind == "" && entry.Provider != "" {
		entry.ProviderKind = providerKinds[entry.Provider]
	}
	entry.Ipv6Unchecked = h.Fleet.IPv6Unchecked() && slices.ContainsFunc(entry.GetRecords(), func(r *dockwellv1.TrafficRecord) bool { return r.GetType() == "AAAA" })
	return entry
}

func (h *Handler) trafficEntryForProvider(
	plan *trafficDomainPlan,
	records []store.CloudflareRecord,
	provider, providerKind, zone string,
	proxied bool,
	servers map[string]*dockwellv1.Server,
	providerKinds map[string]string,
	keepProviderWhenEmpty bool,
	cloudEntry *dockwellv1.CloudTrafficEntry,
	synthesizeCloudEntry bool,
) *dockwellv1.TrafficEntry {
	entry := &dockwellv1.TrafficEntry{
		Provider:     provider,
		ProviderKind: providerKind,
		Zone:         zone,
		Proxied:      proxied,
	}
	byAddress := map[netip.Addr]string{}
	for _, s := range plan.entries {
		for _, a := range publicOf(servers[s]) {
			byAddress[a] = s
		}
	}
	for iBr := range plan.routes {
		br := &plan.routes[iBr]
		if br.spec.GetPublish().GetProvider() == provider && br.spec.GetPublish().GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY {
			entry.Proxied = true
		}
	}
	ownsV4, ownsV6, entryAddrs := cloudEntryOwnership(cloudEntry)
	for iRow := range records {
		row := &records[iRow]
		if row.Type != "A" && row.Type != "AAAA" {
			continue
		}
		if row.Zone != "" {
			entry.Zone = row.Zone
		}
		entry.Ttl = uint32(max(row.TTL, 0)) //nolint:gosec // a TTL
		if entry.ProviderKind == "" {
			if row.ProviderKind != "" {
				entry.ProviderKind = row.ProviderKind
			} else if strings.HasPrefix(row.ID, "hz:") {
				entry.ProviderKind = dnsprovider.Hetzner
			}
		}
		isEntryRow := (row.Fleet && row.ServerID == "") || cloudEntryMatchesAddr(entryAddrs, row.Type, row.Content)
		if !isEntryRow && ((row.Type == "A" && ownsV4) || (row.Type == "AAAA" && ownsV6)) {
			continue
		}
		rec := &dockwellv1.TrafficRecord{Type: row.Type, Address: row.Content, Withdrawn: row.State == store.CloudflareWithdrawn, ExternallyEdited: row.State == store.CloudflareChanged}
		if rec.Withdrawn && row.CheckedAt != nil {
			rec.WithdrawnAt = timestamppb.New(*row.CheckedAt)
		}
		if !isEntryRow {
			if a, err := netip.ParseAddr(row.Content); err == nil {
				if s, ok := byAddress[a.Unmap()]; ok {
					rec.ServerId, rec.ServerName = s, servers[s].GetName()
				}
			}
		}
		entry.Records = append(entry.Records, rec)
	}
	if synthesizeCloudEntry && entry.Provider != "" && len(entryAddrs) > 0 {
		appendMissingCloudEntryRecords(entry, entryAddrs)
	}
	if entry.Ttl == 0 && len(entry.Records) > 0 {
		entry.Ttl = publish.FleetTTL
	}
	if entry.ProviderKind == "" && entry.Provider != "" {
		entry.ProviderKind = providerKinds[entry.Provider]
	}
	if len(entry.Records) == 0 && !keepProviderWhenEmpty {
		entry.Provider = ""
		entry.ProviderKind = ""
	}
	entry.Ipv6Unchecked = h.Fleet.IPv6Unchecked() && slices.ContainsFunc(entry.GetRecords(), func(r *dockwellv1.TrafficRecord) bool { return r.GetType() == "AAAA" })
	return entry
}

// resolveFleetProvider picks the single eligible connected DNS provider holding
// the most-specific covering zone for domain in projectID, using public NS
// delegation to break ties when delegation tells (ADR 0138), or returns tied
// provider names when delegation can't tell (M2).
func (h *Handler) resolveFleetProvider(ctx context.Context, projectID, domain string) (picked string, tied []string, err error) {
	all, err := h.DNS.All(ctx)
	if err != nil {
		return "", nil, err
	}
	bestZone := ""
	var best []string
	for _, s := range all {
		z := certificate.FleetZone(s.Spec, projectID, domain)
		switch {
		case z == "":
			continue
		case len(z) > len(bestZone):
			bestZone = z
			best = []string{s.Name}
		case z == bestZone:
			best = append(best, s.Name)
		}
	}
	slices.Sort(best)
	if len(best) == 1 {
		return best[0], nil, nil
	}
	if len(best) > 1 {
		if h.Cloudflare != nil {
			if delegated, ok := h.Cloudflare.ResolveProviderByDelegation(ctx, projectID, domain, true); ok && slices.Contains(best, delegated) {
				return delegated, nil, nil
			}
		}
		return "", best, nil
	}
	return "", nil, nil
}

// publicOf is a server's public addresses, as the fleet knows them.
func publicOf(s *dockwellv1.Server) []netip.Addr {
	var out []netip.Addr
	for _, p := range []*dockwellv1.PublicAddress{s.GetNetwork().GetIpv4(), s.GetNetwork().GetIpv6()} {
		if a, err := netip.ParseAddr(p.GetAddress()); err == nil {
			out = append(out, a.Unmap())
		}
	}
	return out
}

// movable says a route's publishing writes A or AAAA records at a DNS
// provider, or moves them, so its DNS provider can move.
func movable(pub *resourcev1.RoutePublish) bool {
	if pub.GetMove() != nil {
		return true
	}
	way := pub.GetWay()
	return pub.GetProvider() != "" && (way == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS || way == resourcev1.RouteWay_ROUTE_WAY_PROXY)
}

// provenOn says on ti when its server was last shown to serve domain over each
// family it has an address of, as the fleet guard counts it, and why not where
// it isn't (ADR 0147).
func (h *Handler) provenOn(ti *dockwellv1.TrafficIngress, domain string) {
	var has4, has6 bool
	if h.Fleet != nil && h.Fleet.Records != nil && h.Fleet.Records.Addresses != nil {
		for _, a := range h.Fleet.Records.Addresses()[ti.GetServerId()] {
			has4, has6 = has4 || a.Unmap().Is4(), has6 || !a.Unmap().Is4()
		}
	}
	if at, ok := h.Fleet.ShownAt(ti.GetServerId(), domain, fleetingress.IPv4); ok {
		ti.ProvenIpv4At = timestamppb.New(at)
	}
	if at, ok := h.Fleet.ShownAt(ti.GetServerId(), domain, fleetingress.IPv6); ok {
		ti.ProvenIpv6At = timestamppb.New(at)
	}
	switch {
	case has6 && ti.ProvenIpv6At == nil && h.Fleet.IPv6Unchecked():
		ti.UnprovenReason = UnprovenNoLook6
	case has4 && ti.ProvenIpv4At == nil || has6 && ti.ProvenIpv6At == nil:
		ti.UnprovenReason = "It hasn't passed two looks in a row in the last 15 s"
	}
}

// Why Traffic path says a server isn't shown to serve a domain, beside its
// looks (ADR 0147), as the panel words each.
const (
	// UnprovenNoLook6 is a server whose IPv6 nothing looked at: not the control
	// server, which can't reach IPv6, and no other server, as only the fleet
	// guard asks one, while it checks a change.
	UnprovenNoLook6 = "No look over IPv6 from here"
	// UnprovenByHand is every server of a domain whose records Dockwell doesn't
	// read.
	UnprovenByHand = "Dockwell doesn't read this domain's DNS"
	// UnprovenUnclear is every server of a domain whose records its owner keeps,
	// while Dockwell has no clear reading of them.
	UnprovenUnclear = "Dockwell has no clear reading of this domain's DNS"
	// UnprovenNotSeen is a server whose address isn't in the last clear reading.
	UnprovenNotSeen = "Its address isn't in this domain's DNS"
)

// byHand says nothing Dockwell reads keeps the domain's records: a fleet route
// of it is published through no provider, and none says its owner keeps them.
func byHand(routes []boundRoute) bool {
	fleet := false
	for i := range routes {
		spec := routes[i].spec
		if spec.GetFleet() == nil {
			continue
		}
		if spec.GetFleet().GetOwnerDns() || spec.GetPublish().GetProvider() != "" {
			return false
		}
		fleet = true
	}
	return fleet
}
