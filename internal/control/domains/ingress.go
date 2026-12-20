// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"cmp"
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// The Ingress tab on Domains (ADR 0144, section 2): each ingress server of the
// fleet domains the caller can read, how it stands over them, its share of their
// connections, and the one thing it needs that the caller may do.

// ingressDomain is one readable fleet domain, as the tab reads it.
type ingressDomain struct {
	plan     *trafficDomainPlan
	project  string
	ownerDNS bool
	// leaving are the servers leaving it, for records you keep.
	leaving map[string]bool
}

// ListIngress lists the fleet's ingress servers over the caller's fleet domains.
func (h *Handler) ListIngress(ctx context.Context, _ *connect.Request[dockwellv1.ListIngressRequest]) (*connect.Response[dockwellv1.ListIngressResponse], error) {
	res := &dockwellv1.ListIngressResponse{Summary: &dockwellv1.IngressSummary{}}
	if h.Fleet == nil || h.Fleet.Servers == nil {
		return connect.NewResponse(res), nil
	}
	servers := map[string]*dockwellv1.Server{}
	for _, s := range h.Fleet.Servers() {
		servers[s.GetId()] = s
	}
	// Narrowed first: only fleet domains the caller can read go into anything below,
	// so no share, count or name carries another project's traffic.
	domains, keys, err := h.ingressDomains(ctx, servers)
	if err != nil {
		return nil, err
	}
	if len(domains) == 0 {
		return connect.NewResponse(res), nil
	}
	admin := callerIsInstallAdmin(ctx)
	// Each server's status through the cache Traffic path and a trace read, so the tab
	// asks no agent what they just asked.
	var reporters []string
	for _, d := range domains {
		for _, s := range d.plan.entries {
			if !slices.Contains(reporters, s) {
				reporters = append(reporters, s)
			}
		}
	}
	raw := h.fetchRawStatuses(ctx, reporters)
	mesh := h.Fleet.MeshRunning()
	now := h.now()

	rows := map[string]*dockwellv1.IngressServer{}
	row := func(id string) *dockwellv1.IngressServer {
		if r := rows[id]; r != nil {
			return r
		}
		srv := servers[id]
		r := &dockwellv1.IngressServer{ServerId: id, Name: cmp.Or(srv.GetName(), id), Region: srv.GetLabels()[fleetingress.RegionLabel]}
		for _, a := range publicAddrs(srv) {
			// Public addresses alone, as Traffic path shows a viewer; one that's
			// private, as a server at home can have, an install admin alone.
			if admin || netguard.ForbiddenAtDial(a, netguard.Options{}) == "" {
				r.Addresses = append(r.Addresses, a.String())
			}
		}
		if st := raw[id]; st != nil && !st.at.IsZero() {
			r.ReadAt = timestamppb.New(st.at)
		}
		rows[id] = r
		return r
	}
	providers := map[string]bool{}
	for _, d := range domains {
		plan := d.plan
		res.Summary.OwnerDns = res.Summary.GetOwnerDns() || d.ownerDNS
		for i := range plan.cfRecords {
			if k := plan.cfRecords[i].ProviderKind; k != "" {
				providers[k] = true
			}
		}
		remote := func(s string) bool {
			return slices.ContainsFunc(plan.replicas, func(r replicaAt) bool { return r.server != s })
		}
		for _, s := range plan.entries {
			srv := servers[s]
			r := row(s)
			healthy, known := h.Fleet.Standing(s, plan.domain)
			old := false
			if h.Agents != nil {
				if session, ok := h.Agents.Session(s); ok && !session.BalancesFleet() {
					old = true
				}
			}
			closed := raw[s] != nil && raw[s].ok && raw[s].res.GetRemotesClosed() && remote(s)
			problem, _ := ingressProblem(srv, old, closed, known, healthy)
			// Serving takes a check that passed: one not looked at yet is unchecked,
			// never counted as serving.
			serving := known && healthy && (problem == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED ||
				problem == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED)
			unchecked := !known && problem == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED
			r.Domains = append(r.Domains, &dockwellv1.IngressDomain{Domain: plan.domain, Serving: serving, Problem: problem, Leaving: d.leaving[s], Unchecked: unchecked})
			if serving {
				r.ServingCount++
			}
		}
		// The servers its plan left out that the control plane still waits for.
		leavingProxy := slices.ContainsFunc(plan.routes, func(br boundRoute) bool { return leavingProxyMove(br.spec.GetPublish()) })
		for i := range plan.routes {
			br := &plan.routes[i]
			for _, id := range br.spec.GetFleet().GetAwaiting() {
				srv := servers[id]
				if srv == nil || slices.Contains(plan.entries, id) {
					continue
				}
				r := row(id)
				if slices.ContainsFunc(r.GetDomains(), func(x *dockwellv1.IngressDomain) bool { return x.GetDomain() == plan.domain }) {
					continue
				}
				runs := slices.ContainsFunc(plan.replicas, func(x replicaAt) bool { return x.service == br.spec.GetService() && x.server == id })
				r.Domains = append(r.Domains, &dockwellv1.IngressDomain{
					Domain: plan.domain, Awaited: true,
					Problem: awaitedProblem(h.awaitedNow(srv, mesh, runs, leavingProxy)),
				})
			}
		}
	}
	for p := range providers {
		res.Summary.DnsProviders = append(res.Summary.DnsProviders, p)
	}
	slices.Sort(res.Summary.DnsProviders)

	for id, r := range rows {
		h.judgeIngress(ctx, r, servers[id], raw[id], domains, keys, mesh, admin, now)
		res.Servers = append(res.Servers, r)
	}
	// Servers offered for fleet domains they aren't on, counted over those the
	// caller may plan (ADR 0145): a row of its own for one on none of them, the
	// count beside its state for one that is.
	offered, err := h.offers(ctx)
	if err != nil {
		return nil, err
	}
	for id, n := range offered {
		if n == 0 {
			continue
		}
		if r := rows[id]; r != nil {
			r.Offered = n
			if r.GetNeed() == nil {
				r.Need = &dockwellv1.IngressNeed{Kind: dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_ADD}
			}
			continue
		}
		r := row(id)
		r.State, r.Offered = dockwellv1.IngressState_INGRESS_STATE_NOT_INGRESS, n
		r.Need = &dockwellv1.IngressNeed{Kind: dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_ADD}
		res.Servers = append(res.Servers, r)
	}
	h.shareIngress(res.Servers, raw, domains)
	slices.SortFunc(res.Servers, func(a, b *dockwellv1.IngressServer) int {
		return cmp.Or(cmp.Compare(a.GetRegion(), b.GetRegion()), cmp.Compare(a.GetName(), b.GetName()))
	})
	for _, r := range res.Servers {
		switch r.GetState() {
		case dockwellv1.IngressState_INGRESS_STATE_NOT_INGRESS:
			// Not ingress for any of them: not counted among the ingress servers.
			continue
		case dockwellv1.IngressState_INGRESS_STATE_SERVING, dockwellv1.IngressState_INGRESS_STATE_SERVING_SOME:
			res.Summary.Serving++
		default:
		}
		res.Summary.Total++
	}
	return connect.NewResponse(res), nil
}

// awaitedProblem is an awaited server's reason, as Traffic path's ingress problem.
func awaitedProblem(r dockwellv1.TrafficAwaitedReason) dockwellv1.TrafficProblem {
	switch r {
	case dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DOWN:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OFFLINE
	case dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_WAITING_AGENT:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_WAITING_AGENT
	case dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_OLD_AGENT, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_NO_FLEET_ADDRESS:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OLD_AGENT
	case dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_MESH_OFF:
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED
	case dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_UNSPECIFIED, dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_READY,
		dockwellv1.TrafficAwaitedReason_TRAFFIC_AWAITED_REASON_DNS_MOVE:
		// Ready, or held only while a DNS move ends: nothing of its own is wrong.
	}
	return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED
}

// ingressDomains reads the fleet domains the caller can read, each with its plan,
// and the certificate keys an admin confirmed.
func (h *Handler) ingressDomains(ctx context.Context, servers map[string]*dockwellv1.Server) ([]*ingressDomain, map[string]map[string]bool, error) {
	var out []*ingressDomain
	var keys map[string]map[string]bool
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		type envAt struct{ name, projectID, project string }
		envs := map[string]envAt{}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				envs[e.ID] = envAt{e.Name, p.ID, p.Name}
			}
		}
		stored, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		type grouped struct {
			env    string
			routes []boundRoute
			fleet  bool
		}
		byDomain := map[string]*grouped{}
		for i := range stored {
			r := stored[i]
			if r.Spec == nil {
				continue
			}
			// Nothing of a project the caller can't read is even opened.
			if checkDomainRole(ctx, &domainBinding{projectID: envs[r.Scope].projectID}, store.RoleViewer) != nil {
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
			g := byDomain[domain]
			if g == nil {
				g = &grouped{env: r.Scope}
				byDomain[domain] = g
			}
			g.fleet = g.fleet || rt.GetFleet() != nil
			placed, err := tx.Placement(ctx, r.ID, r.Revision)
			if err != nil {
				return err
			}
			g.routes = append(g.routes, boundRoute{res: r, spec: rt, placed: placed})
		}
		names := make([]string, 0, len(byDomain))
		for d, g := range byDomain {
			if g.fleet {
				names = append(names, d)
			}
		}
		slices.Sort(names)
		cache := map[svcPlacementKey]svcPlacement{}
		for _, d := range names {
			g := byDomain[d]
			at := envs[g.env]
			plan, err := h.buildTrafficPlan(ctx, tx, d, g.env, at.name, at.project, g.routes, servers, cache)
			if err != nil {
				return err
			}
			id := &ingressDomain{plan: plan, project: at.projectID, leaving: map[string]bool{}}
			for i := range g.routes {
				f := g.routes[i].spec.GetFleet()
				id.ownerDNS = id.ownerDNS || f.GetOwnerDns()
				for _, l := range f.GetLeaving() {
					id.leaving[l.GetServerId()] = true
				}
			}
			out = append(out, id)
		}
		keys, err = revision.KeysConfirmed(ctx, tx)
		return err
	})
	if err != nil {
		return nil, nil, connect.NewError(connect.CodeInternal, errors.Join(errors.New("couldn't read the fleet's domains"), err))
	}
	return out, keys, nil
}

// judgeIngress sets a server's state and need from its domains, its connection
// and its status's age, by the first that applies.
func (h *Handler) judgeIngress(ctx context.Context, r *dockwellv1.IngressServer, srv *dockwellv1.Server, st *rawFleetStatus, domains []*ingressDomain,
	keys map[string]map[string]bool, mesh map[string]bool, admin bool, now time.Time,
) {
	id := r.GetServerId()
	var placed, leaving []*ingressDomain
	for _, d := range domains {
		if slices.Contains(d.plan.entries, id) {
			placed = append(placed, d)
			if d.ownerDNS && d.leaving[id] {
				leaving = append(leaving, d)
			}
		}
	}
	firstProblem := func() dockwellv1.TrafficProblem {
		for _, d := range r.GetDomains() {
			if !d.GetServing() && d.GetProblem() != dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED {
				return d.GetProblem()
			}
		}
		return dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_NOT_SERVING
	}
	down := srv.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED
	stale := st == nil || st.at.IsZero() || now.Sub(st.at) > fleetingress.StatusStale
	switch {
	case down || len(placed) == 0:
		// Down, or awaited by its domains alone.
		r.State, r.Problem = dockwellv1.IngressState_INGRESS_STATE_NOT_SERVING, firstProblem()
	case len(leaving) > 0:
		r.State = dockwellv1.IngressState_INGRESS_STATE_LEAVING
	case stale:
		// Unknown never counts as serving.
		r.State, r.ServingCount = dockwellv1.IngressState_INGRESS_STATE_UNKNOWN, 0
	case int(r.GetServingCount()) == len(placed):
		r.State = dockwellv1.IngressState_INGRESS_STATE_SERVING
	case r.GetServingCount() > 0:
		r.State = dockwellv1.IngressState_INGRESS_STATE_SERVING_SOME
	case !slices.ContainsFunc(r.GetDomains(), func(d *dockwellv1.IngressDomain) bool { return !d.GetServing() && !d.GetUnchecked() && !d.GetAwaited() }):
		// Nothing failed, and nothing has been checked yet: it can't be told.
		r.State = dockwellv1.IngressState_INGRESS_STATE_UNKNOWN
	default:
		r.State, r.Problem = dockwellv1.IngressState_INGRESS_STATE_NOT_SERVING, firstProblem()
	}
	if r.GetProblem() == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_INGRESS {
		// The agent's own words can name private ranges and Docker networks: an
		// install admin reads them, anyone else the code.
		r.IngressProblem = srv.GetIngress().GetProblem()
		if admin {
			r.Message = srv.GetIngress().GetMessage()
		}
	}

	// Leaving: when it stops, and whether DNS still sends visitors there, as Traffic
	// path's owner DNS says it.
	var stillSent *ingressDomain
	var records []string
	if o := h.Fleet.Owner; o != nil {
		for _, d := range leaving {
			path, _, stored, err := o.Check(ctx, ownerRouteOf(d), fleetingress.TrafficOpen)
			if err != nil {
				continue
			}
			for _, s := range path.GetServers() {
				if s.GetServerId() == id {
					if at := s.GetStopsAt(); at != nil && (r.GetStopsAt() == nil || at.AsTime().Before(r.GetStopsAt().AsTime())) {
						r.StopsAt = at
					}
				}
			}
			// Still sent visitors by an address owner DNS last knew as this server's,
			// which outlives a change of its address (ADR 0143's stored ownership).
			sent := false
			for _, a := range stored.Addresses {
				sent = sent || a.ServerID == id && a.InReading
			}
			if stillSent == nil && sent {
				stillSent = d
				for _, rec := range path.GetRecords() {
					// A private address, as a server at home can have, reaches an
					// install admin alone, as the row's own addresses do.
					if ip, err := netip.ParseAddr(rec.GetAddress()); err == nil && !admin && netguard.ForbiddenAtDial(ip, netguard.Options{}) != "" {
						continue
					}
					records = append(records, d.plan.domain+". 60 IN "+rec.GetType()+" "+rec.GetAddress())
				}
			}
		}
	}

	// What it needs: at most one action, the first that applies, and only one the
	// caller may take. Acting on a server or a certificate is an install admin's;
	// copying records any reader of the domain may do.
	need := func(kind dockwellv1.IngressNeedKind, domain string) {
		r.Need = &dockwellv1.IngressNeed{Kind: kind, Domain: domain}
	}
	old := r.GetProblem() == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OLD_AGENT ||
		slices.ContainsFunc(r.GetDomains(), func(d *dockwellv1.IngressDomain) bool {
			return d.GetProblem() == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OLD_AGENT
		})
	var waitingKey string
	for _, d := range placed {
		if d.ownerDNS && !keys[id][certificate.FleetHolder(d.plan.domain)] {
			waitingKey = d.plan.domain
			break
		}
	}
	meshOff := !mesh[id] && slices.ContainsFunc(r.GetDomains(), func(d *dockwellv1.IngressDomain) bool {
		return d.GetProblem() == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED
	}) || st != nil && st.ok && st.res.GetRemotesClosed()
	switch {
	case admin && down:
		need(dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_BRING_BACK, "")
	case admin && old:
		need(dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_UPDATE_AGENT, "")
	case admin && waitingKey != "":
		need(dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_SEND_CERTIFICATE, waitingKey)
	case admin && meshOff:
		need(dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_PRIVATE_NETWORK, "")
	case stillSent != nil:
		need(dockwellv1.IngressNeedKind_INGRESS_NEED_KIND_COPY_RECORDS, stillSent.plan.domain)
		r.Need.Records = records
	}
}

// ownerRouteOf is a domain whose records you keep, as owner DNS checks it.
func ownerRouteOf(d *ingressDomain) *fleetingress.OwnerRoute {
	return &fleetingress.OwnerRoute{Domain: d.plan.domain, Servers: slices.Clone(d.plan.entries), Leaving: d.leaving}
}

// shareIngress sets each server's share of connections over the caller's domains:
// each connection sample counted once per ingress server and upstream address, so
// an upstream several routes or domains share isn't counted for each.
func (h *Handler) shareIngress(rows []*dockwellv1.IngressServer, raw map[string]*rawFleetStatus, domains []*ingressDomain) {
	type routeKey struct{ env, name string }
	visible := map[routeKey]bool{}
	for _, d := range domains {
		for i := range d.plan.routes {
			r := &d.plan.routes[i]
			visible[routeKey{r.res.Scope, r.res.Name}] = true
		}
	}
	sums := map[string]uint64{}
	var total uint64
	for _, r := range rows {
		st := raw[r.GetServerId()]
		if st == nil || !st.ok {
			continue
		}
		seen := map[string]bool{}
		for _, u := range st.res.GetUpstreams() {
			if !visible[routeKey{u.GetEnvironment(), u.GetName()}] {
				continue
			}
			// The agent samples by the upstream it dials: a local replica by its own
			// address, which several local replicas don't share though they share a
			// fleet address; one on another server by its address and fleet address.
			key := "local:" + cmp.Or(u.GetAddress(), u.GetFleetAddress())
			if u.GetServerId() != "" {
				key = u.GetServerId() + ":" + u.GetAddress() + "|" + u.GetFleetAddress()
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			sums[r.GetServerId()] += u.GetSampled()
			total += u.GetSampled()
		}
	}
	if total == 0 {
		return
	}
	for _, r := range rows {
		r.Share = float64(sums[r.GetServerId()]) / float64(total)
	}
}
