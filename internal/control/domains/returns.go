// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// ReturnsEvery is how often Returns looks again for an awaited server that can
// serve its fleet routes now, beside each time an agent connects: a server's
// private network reports a moment after its agent does.
var ReturnsEvery = time.Minute

// ReturnedReason is the plan note of a server added back to a fleet route,
// naming the domain, the server and its ID, which the panel words.
const ReturnedReason = "fleet_ingress_returned"

// returnsEngine is what Returns asks of the revision engine.
type returnsEngine interface {
	Propose(ctx context.Context, p revision.Proposal) (*revision.Plan, error)
	Apply(ctx context.Context, change string) error
	Discard(ctx context.Context, change string, by revision.By) error
	// FleetRefuses asks the fleet guard first, and records a refusal alone.
	FleetRefuses(ctx context.Context, p revision.Proposal) (bool, error)
	// ApplyAutomatic records and commits an automatic change in one step.
	ApplyAutomatic(ctx context.Context, p revision.Proposal) error
}

// Returns adds a server that a plan serving a domain from every server left out,
// as down or waiting for its agent, to that domain's routes once it's back and
// can serve them, in a change of its own (ADR 0120): what the plan said it would
// do, so nobody has to plan the domain again.
type Returns struct {
	Owner   *fleetingress.OwnerDNS
	Answers func(string) bool
	DB      *store.DB
	// Decoder opens a stored route, whose sign-in key is sealed at rest.
	Decoder fleetingress.Decoder
	Engine  returnsEngine
	// Ready says whether a server is connected and its agent can serve fleet routes.
	Ready func(server string) bool
	// Mesh says which servers' private network runs.
	Mesh   func() map[string]bool
	Logger *slog.Logger
	// OnConnect, when set, calls back as each agent connects.
	OnConnect func(func(string))

	// seen is, by route ID, the revision Once last unsealed and whether it awaited
	// anyone then, so each look unseals only the routes that changed since.
	mu   sync.Mutex
	seen map[string]seenRoute
}

type seenRoute struct {
	revision int
	awaits   bool
}

// Run looks now, again as each agent connects, and every ReturnsEvery, until ctx ends.
func (r *Returns) Run(ctx context.Context) {
	connected := make(chan struct{}, 1)
	if r.OnConnect != nil {
		r.OnConnect(func(string) {
			select {
			case connected <- struct{}{}:
			default:
			}
		})
	}
	t := time.NewTicker(ReturnsEvery)
	defer t.Stop()
	for {
		if err := r.Once(ctx); err != nil && ctx.Err() == nil {
			r.Logger.WarnContext(ctx, "can't add a server that's back to the domains served from every server; it's tried again in a minute", slog.String("error", err.Error()))
		}
		// Keep reading even when the alert rule has been disabled.
		if r.Owner != nil {
			if _, err := r.Owner.Problems(ctx); err != nil && ctx.Err() == nil {
				r.Logger.WarnContext(ctx, "couldn't check owner-kept DNS records", slog.String("error", err.Error()))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-connected:
		}
	}
}

// awaited is a fleet route that waits for a server, as Once reads it.
type awaited struct {
	ref      resource.Ref
	revision int
	spec     *resourcev1.Route
	// placed are the servers it's on, replicas those its service runs on.
	placed, replicas []string
}

// Once adds every awaited server that's ready to its routes, proposing and
// applying one change per domain so a refusal on one domain (for example, a
// Hetzner Cloud entry domain) does not block returning servers for the others
// (ADR 0138, V4).
func (r *Returns) Once(ctx context.Context) error {
	var routes []awaited
	// The fleet as the store has it, by ID: a server not in it has left, and isn't awaited any more.
	fleet := map[string]string{}
	if err := r.DB.View(ctx, func(tx *store.Tx) error {
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		for i := range servers {
			if s := &servers[i]; s.RevokedAt == nil {
				fleet[s.ID] = s.Name
			}
		}
		rows, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		// A route that's gone is forgotten here too, so seen holds no more than the routes there are (the re-check's N7).
		listed := make(map[string]bool, len(rows))
		for i := range rows {
			listed[rows[i].ID] = rows[i].Spec != nil
		}
		r.mu.Lock()
		for id := range r.seen {
			if !listed[id] {
				delete(r.seen, id)
			}
		}
		r.mu.Unlock()
		for i := range rows {
			row := &rows[i]
			if row.Spec == nil {
				continue
			}
			// A route unchanged since it last awaited nobody needs no unsealing.
			r.mu.Lock()
			was, known := r.seen[row.ID]
			r.mu.Unlock()
			if known && was.revision == row.Revision && !was.awaits {
				continue
			}
			spec, err := r.Decoder.Decode(ctx, tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				return err
			}
			rt, ok := spec.(*resourcev1.Route)
			awaits := ok && (len(rt.GetFleet().GetAwaiting()) > 0 || len(rt.GetFleet().GetLeaving()) > 0)
			r.mu.Lock()
			if r.seen == nil {
				r.seen = map[string]seenRoute{}
			}
			r.seen[row.ID] = seenRoute{revision: row.Revision, awaits: awaits}
			r.mu.Unlock()
			if !awaits {
				continue
			}
			a := awaited{ref: resource.Ref{Kind: route.Kind, Scope: row.Scope, Name: row.Name}, revision: row.Revision, spec: rt}
			if a.placed, err = tx.Placement(ctx, row.ID, row.Revision); err != nil {
				return err
			}
			svc, err := tx.GetResource(ctx, "service", row.Scope, rt.GetService())
			switch {
			case errors.Is(err, store.ErrNotFound) || err == nil && svc.Spec == nil:
			case err != nil:
				return err
			default:
				if a.replicas, err = tx.Placement(ctx, svc.ID, svc.Revision); err != nil {
					return err
				}
			}
			routes = append(routes, a)
		}
		return nil
	}); err != nil || len(routes) == 0 {
		return err
	}
	mesh := map[string]bool{}
	if r.Mesh != nil {
		mesh = r.Mesh()
	}
	byDomain := map[string][]awaited{}
	var order []string
	for _, a := range routes {
		domain := strings.ToLower(route.Where(a.spec))
		if a.spec.GetFleet().GetOwnerDns() {
			// Only owner-kept DNS shares the same absence clock across paths.
			domain = strings.ToLower(a.spec.GetDomain())
		}
		if _, ok := byDomain[domain]; !ok {
			order = append(order, domain)
		}
		byDomain[domain] = append(byDomain[domain], a)
	}
	slices.Sort(order)
	by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
	var errs []error
	for _, domain := range order {
		group := byDomain[domain]
		edits, notes, summary, err := r.stopDeparted(ctx, domain, group)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		stops := len(edits) > 0
		if len(edits) == 0 {
			ready := r.Ready
			if group[0].spec.GetFleet().GetOwnerDns() {
				ready = func(id string) bool { return r.Ready(id) && r.Answers != nil && r.Answers(id) }
			}
			edits, notes, summary = returning(group, ready, mesh, fleet)
			if group[0].spec.GetFleet().GetOwnerDns() && r.Owner != nil && len(edits) > 0 {
				// A return may still need its key. Describe the DNS step
				// instead of claiming this server already serves visitors, and
				// for one still waiting for its key, no records to set: an
				// address in DNS for it would send visitors nowhere (ADR 0145).
				addresses := r.Owner.Records.Addresses()
				var keys map[string]map[string]bool
				if err := r.DB.View(ctx, func(tx *store.Tx) error {
					var err error
					keys, err = revision.KeysConfirmed(ctx, tx)
					return err
				}); err != nil {
					errs = append(errs, err)
					continue
				}
				var updated []revision.Note
				for i := range notes {
					n := &notes[i]
					if n.Reason != ReturnedReason {
						updated = append(updated, *n)
						continue
					}
					if !keys[n.Names[2]][certificate.FleetHolder(domain)] {
						updated = append(updated, returnWaiting(n.Ref, domain, n.Names[1]))
						continue
					}
					for _, ip := range addresses[n.Names[2]] {
						updated = append(updated, ownerJoin(n.Ref, domain, n.Names[1], ip.String()))
					}
				}
				notes = updated
			}
		}
		if len(edits) == 0 {
			continue
		}
		proposal := revision.Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes}
		// The fleet guard is asked before anything is saved: a refused change
		// leaves only its refusal, for Traffic path and the alert, never a plan,
		// and it's tried again on the next tick. It never accepts an outage (ADR
		// 0147).
		refused, err := r.Engine.FleetRefuses(ctx, proposal)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", domain, err))
			continue
		}
		if refused {
			r.Logger.InfoContext(ctx, "a change waits until another server is shown to serve a domain", slog.String("domain", domain), slog.String("change", summary))
			continue
		}
		if stops {
			// The stop is recorded and committed in one transaction: refused by
			// the guard at commit, as when the address came back since, it leaves
			// only its refusal, and waits for the next tick.
			if err := r.Engine.ApplyAutomatic(ctx, proposal); err != nil {
				if errors.Is(err, revision.ErrFleetOutage) {
					r.Logger.InfoContext(ctx, "a server waits to stop serving a domain until another is shown to serve it", slog.String("domain", domain), slog.String("reason", err.Error()))
					continue
				}
				errs = append(errs, fmt.Errorf("%s: %w", domain, err))
			}
			continue
		}
		plan, err := r.Engine.Propose(ctx, proposal)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", domain, err))
			continue
		}
		if err := r.Engine.Apply(ctx, plan.Change); err != nil {
			// A plan that didn't apply isn't left behind: the next look makes another.
			_ = r.Engine.Discard(context.WithoutCancel(ctx), plan.Change, by)
			if errors.Is(err, revision.ErrFleetOutage) {
				// The fleet guard refused it, as nothing else is shown to serve the
				// domain yet. It never accepts an outage: it waits, and the engine
				// keeps the refusal for Traffic path and the alert (ADR 0147).
				r.Logger.InfoContext(ctx, "a server waits to stop serving a domain until another is shown to serve it", slog.String("domain", domain), slog.String("reason", err.Error()))
				continue
			}
			errs = append(errs, fmt.Errorf("%s: %w", domain, err))
			continue
		}
		r.Logger.InfoContext(ctx, "updated the servers the domains served from every server wait for", slog.String("domain", domain), slog.String("change", plan.Change))
	}
	return errors.Join(errs...)
}

// leavingProxyMove reports whether pub has an active DNS provider move off
// Cloudflare's proxy to DNS-only records.
func leavingProxyMove(pub *resourcev1.RoutePublish) bool {
	return pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_PROXY &&
		pub.GetMove().GetWay() == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
}

// returning decides what Once changes: each route gets each awaited server that's
// ready, and that reaches the route's replicas, by the private network or by
// running one itself, as PlanFleetDomain asks of a server it makes ingress.
// Each server added comes off the route's awaited list; one not yet ready stays on
// it; one that left the fleet comes off it too. fleet is the fleet by ID, with
// names; read empty, it says nothing of who left, and nothing is dropped.
func returning(routes []awaited, ready func(string) bool, mesh map[string]bool, fleet map[string]string) ([]revision.Edit, []revision.Note, string) {
	var edits []revision.Edit
	var notes []revision.Note
	var domains, servers, left []string
	for _, a := range routes {
		// While a fleet move is leaving Cloudflare's proxy for DNS-only records,
		// do not silently add returning servers and expose their addresses
		// without passkey review (ADR 0138, B12).
		leavingProxy := leavingProxyMove(a.spec.GetPublish())
		var back, still, gone []string
		for _, id := range a.spec.GetFleet().GetAwaiting() {
			_, inFleet := fleet[id]
			switch {
			case slices.Contains(a.placed, id):
				// Planned onto it since: nothing to add, and nothing to wait for.
			case len(fleet) > 0 && !inFleet:
				gone = append(gone, id)
			case !leavingProxy && awaitedReason(id, ready, mesh, a.replicas) == dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_READY:
				back = append(back, id)
			default:
				still = append(still, id)
			}
		}
		if len(back) == 0 && len(gone) == 0 {
			continue
		}
		next := proto.CloneOf(a.spec)
		next.Fleet.Awaiting = still
		on := slices.Concat(a.placed, back)
		slices.Sort(on)
		edits = append(edits, revision.Edit{Ref: a.ref, Spec: next, Base: a.revision, Servers: on})
		domain := route.Where(a.spec)
		for _, id := range back {
			name := cmp.Or(fleet[id], id)
			notes = append(notes, revision.Note{
				Reason: ReturnedReason, Ref: a.ref, Names: []string{domain, name, id},
				Message: name + " is back, so it serves " + domain + " again, as the plan that served it from every server said",
			})
			if !slices.Contains(servers, name) {
				servers = append(servers, name)
			}
		}
		for _, id := range gone {
			notes = append(notes, revision.Note{
				Reason: ForgottenReason, Ref: a.ref, Names: []string{domain, id},
				Message: "A server that left the fleet isn't awaited for " + domain + " any more",
			})
		}
		if len(back) > 0 && !slices.Contains(domains, domain) {
			domains = append(domains, domain)
		}
		if len(gone) > 0 && !slices.Contains(left, domain) {
			left = append(left, domain)
		}
	}
	if len(edits) == 0 {
		return nil, nil, ""
	}
	slices.Sort(domains)
	slices.Sort(servers)
	slices.Sort(left)
	if len(domains) == 0 {
		return edits, notes, "Stop waiting for removed servers to serve " + serverWords(left)
	}
	summary := "Serve " + serverWords(domains) + " from " + serverWords(servers) + " again"
	if len(domains) > 3 {
		summary = "Serve " + strings.Join(domains[:2], ", ") + " and more from " + serverWords(servers) + " again"
	}
	return edits, notes, summary
}

// ForgottenReason is the plan note of a server that left the fleet, taken off a fleet
// route's awaited list, naming the domain and the server's ID.
const ForgottenReason = "fleet_ingress_forgotten"

// awaitedReason is why an awaited server isn't added to a route yet, or READY once
// it can be: connected with an agent that serves fleet routes, and reaching the
// route's replicas by the private network or by running one.
func awaitedReason(id string, ready func(string) bool, mesh map[string]bool, replicas []string) dockwellv1.TrafficAwaitedReason {
	switch {
	case ready == nil || !ready(id):
		return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_UNSPECIFIED
	case !mesh[id] && !slices.Contains(replicas, id):
		return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_MESH_OFF
	}
	return dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_READY
}

// stopDeparted is separate from adding a returned server. Its revision is
// based on exactly the route and addresses whose wait was checked.
func (r *Returns) stopDeparted(ctx context.Context, domain string, routes []awaited) ([]revision.Edit, []revision.Note, string, error) {
	if r.Owner == nil {
		return nil, nil, "", nil
	}
	current := &fleetingress.OwnerRoute{Domain: domain, Leaving: map[string]bool{}}
	for _, a := range routes {
		current.Servers = append(current.Servers, a.placed...)
		for _, l := range a.spec.GetFleet().GetLeaving() {
			current.Leaving[l.GetServerId()] = true
		}
	}
	if len(current.Leaving) == 0 {
		return nil, nil, "", nil
	}
	path, _, d, err := r.Owner.Check(ctx, current, fleetingress.Scheduled)
	if err != nil || d.Blind != 0 {
		return nil, nil, "", err
	}
	var edits []revision.Edit
	var notes []revision.Note
	for _, a := range routes {
		next := proto.CloneOf(a.spec)
		placed := slices.Clone(a.placed)
		for _, s := range path.GetServers() {
			if !s.GetLeaving() || s.GetStopsAt() == nil || s.GetStopsAt().AsTime().After(time.UnixMilli(d.Conclusive)) || len(placed) < 2 || !dropLeaving(next, s.GetServerId()) {
				continue
			}
			placed = slices.DeleteFunc(placed, func(id string) bool { return id == s.GetServerId() })
			notes = append(notes, revision.Note{Ref: a.ref, Reason: "owner_dns_departed", Names: []string{domain, s.GetName()}, Message: "DNS no longer points " + domain + " at " + s.GetName() + ", so it stops serving the domain"})
		}
		if len(placed) < len(a.placed) {
			edits = append(edits, revision.Edit{Ref: a.ref, Spec: next, Base: a.revision, Servers: placed})
		}
	}
	return edits, notes, "Stop serving " + domain + " on servers that left DNS", nil
}
