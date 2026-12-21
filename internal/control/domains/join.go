// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// A server that joins fleet ingress (ADR 0145): offered for the fleet domains it
// could serve, and added to them in one reviewed plan, never on its own.

// joinDomain is one fleet domain the caller may plan, as a join reads it.
type joinDomain struct {
	domain    string
	envID     string
	projectID string
	routes    []boundRoute
	// replicas are, by route ID, the servers its service runs on.
	replicas map[string][]string
	ownerDNS bool
	// published says a DNS provider keeps its records.
	published bool
	// entry says a Hetzner Cloud entry serves it, in any state but retired.
	entry bool
	// moving says a DNS provider move is active; leavingProxy that it leaves
	// Cloudflare's proxy.
	moving, leavingProxy bool
	// unsure is a record at the domain's name, of any type, that Dockwell can't
	// tell it made: nothing changes there until a person decides (ADR 0143).
	unsure *store.CloudflareRecord
}

// joinDomains reads the fleet domains the caller may plan: a developer's projects'
// alone, every one for an install admin. Nothing of another project is opened.
func (h *Handler) joinDomains(ctx context.Context) ([]*joinDomain, map[string]map[string]bool, bool, error) {
	var out []*joinDomain
	var keys map[string]map[string]bool
	held := false
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		projectOf := map[string]string{}
		for _, p := range tree.Projects {
			for _, e := range p.Environments {
				projectOf[e.ID] = p.ID
			}
		}
		stored, err := tx.ListKind(ctx, string(route.Kind))
		if err != nil {
			return err
		}
		byDomain := map[string]*joinDomain{}
		for i := range stored {
			r := stored[i]
			if r.Spec == nil {
				continue
			}
			project := projectOf[r.Scope]
			if checkDomainRole(ctx, &domainBinding{projectID: project}, store.RoleDeveloper) != nil {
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
			d := byDomain[domain]
			if d == nil {
				d = &joinDomain{domain: domain, envID: r.Scope, projectID: project, replicas: map[string][]string{}}
				byDomain[domain] = d
			}
			placed, err := tx.Placement(ctx, r.ID, r.Revision)
			if err != nil {
				return err
			}
			d.routes = append(d.routes, boundRoute{res: r, spec: rt, placed: placed})
			d.ownerDNS = d.ownerDNS || rt.GetFleet().GetOwnerDns()
			d.published = d.published || rt.GetPublish().GetProvider() != ""
			d.moving = d.moving || rt.GetPublish().GetMove() != nil
			d.leavingProxy = d.leavingProxy || leavingProxyMove(rt.GetPublish())
			svc, err := tx.GetResource(ctx, "service", r.Scope, rt.GetService())
			switch {
			case errors.Is(err, store.ErrNotFound) || err == nil && svc.Spec == nil:
			case err != nil:
				return err
			default:
				if d.replicas[r.ID], err = tx.Placement(ctx, svc.ID, svc.Revision); err != nil {
					return err
				}
			}
		}
		entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
		if err != nil {
			return err
		}
		receipts, err := tx.CloudflareRecordsAll(ctx)
		if err != nil {
			return err
		}
		for _, d := range byDomain {
			// Every route of the domain is a fleet route, or it isn't one to join.
			if slices.ContainsFunc(d.routes, func(br boundRoute) bool { return br.spec.GetFleet() == nil }) {
				continue
			}
			d.entry = slices.ContainsFunc(entries, func(a store.CloudAsset) bool {
				return strings.EqualFold(a.Name, d.domain) && !store.HistoricalEntry(a.State)
			})
			// The whole name, whatever type the server adds: an IPv6-only server
			// adds an AAAA beside an A no one can vouch for (the review's M5).
			if i := slices.IndexFunc(receipts, func(r store.CloudflareRecord) bool {
				return strings.EqualFold(strings.TrimSuffix(r.Name, "."), d.domain) && (r.State == store.DNSUnsure || r.State == store.DNSWriting)
			}); i >= 0 {
				d.unsure = &receipts[i]
			}
			out = append(out, d)
		}
		slices.SortFunc(out, func(a, b *joinDomain) int { return strings.Compare(a.domain, b.domain) })
		if keys, err = revision.KeysConfirmed(ctx, tx); err != nil {
			return err
		}
		held, err = tx.DNSWorkHeld(ctx)
		return err
	})
	if err != nil {
		return nil, nil, false, connect.NewError(connect.CodeInternal, errors.Join(errors.New("couldn't read the fleet's domains"), err))
	}
	return out, keys, held, nil
}

// serverCantJoin says why a server can't be added to any fleet domain now, or "":
// it must be connected, with an agent that balances fleet routes with fleet
// addresses, not cordoned, draining or being removed.
func (h *Handler) serverCantJoin(ctx context.Context, srv *dockwellv1.Server) (string, error) {
	name := srv.GetName()
	switch {
	case srv.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED:
		return name + " isn't connected, so it can't be added to fleet domains. Bring it back, then plan again", nil
	case srv.GetCordoned():
		return name + " is cordoned, so it can't be added to fleet domains. Uncordon it, then plan again", nil
	case srv.GetDrainChangeId() != "":
		return name + " is being drained, so it can't be added to fleet domains", nil
	}
	if h.Agents != nil {
		if s, ok := h.Agents.Session(srv.GetId()); ok && (!s.BalancesFleet() || !s.FleetAddress()) {
			return name + " can't serve fleet addresses, so it can't be added to fleet domains. Update its agent and check its network privileges, then plan again", nil
		}
	}
	removing := false
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		removing, err = tx.ServerRemovalPending(ctx, srv.GetId())
		return err
	}); err != nil {
		return "", err
	}
	if removing {
		return name + " is being removed from the fleet, so it can't be added to fleet domains", nil
	}
	return "", nil
}

// joinRefusal says why a server isn't offered for a domain, or "" when it is. on
// says it's on the domain already, or awaited by it.
func (h *Handler) joinRefusal(srv *dockwellv1.Server, d *joinDomain, mesh map[string]bool) (reason string, on bool) {
	id, name := srv.GetId(), srv.GetName()
	for i := range d.routes {
		br := &d.routes[i]
		if slices.Contains(br.placed, id) || slices.Contains(br.spec.GetFleet().GetAwaiting(), id) {
			return name + " already serves " + d.domain, true
		}
	}
	if d.entry {
		return d.domain + " is served through a Hetzner load balancer, so a server can't be added to it here", false
	}
	for i := range d.routes {
		br := &d.routes[i]
		if !mesh[id] && !slices.Contains(d.replicas[br.res.ID], id) {
			return name + " isn't on the private network and runs no replica of " + br.spec.GetService() + ", so it can't serve " + d.domain + ". Turn on the private network", false
		}
	}
	if d.ownerDNS && (h.Fleet.AnswersChallenges == nil || !h.Fleet.AnswersChallenges(id)) {
		return "Update the agent on " + name + ", then add it to " + d.domain, false
	}
	return "", false
}

// offers counts, for each server, the fleet domains it's offered for, over those
// the caller may plan.
func (h *Handler) offers(ctx context.Context) (map[string]uint32, error) {
	out := map[string]uint32{}
	if h.Fleet == nil || h.Fleet.Servers == nil {
		return out, nil
	}
	fleet := h.Fleet.Servers()
	if len(fleet) < 2 {
		return out, nil
	}
	domains, _, _, err := h.joinDomains(ctx)
	if err != nil || len(domains) == 0 {
		return out, err
	}
	mesh := h.Fleet.MeshRunning()
	for _, srv := range fleet {
		why, err := h.serverCantJoin(ctx, srv)
		if err != nil {
			return nil, err
		}
		if why != "" {
			continue
		}
		for _, d := range domains {
			if reason, _ := h.joinRefusal(srv, d, mesh); reason == "" {
				out[srv.GetId()]++
			}
		}
	}
	return out, nil
}

// PlanIngressJoin plans adding a server that joined to the fleet domains it's
// offered for, as one change (ADR 0145).
func (h *Handler) PlanIngressJoin(ctx context.Context, req *connect.Request[dockwellv1.PlanIngressJoinRequest]) (*connect.Response[dockwellv1.PlanIngressJoinResponse], error) {
	if h.Changes == nil || h.Fleet == nil || h.Fleet.Servers == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("this control plane doesn't serve domains from several servers"))
	}
	m := req.Msg
	var srv *dockwellv1.Server
	for _, s := range h.Fleet.Servers() {
		if s.GetId() == m.GetServerId() {
			srv = s
		}
	}
	if srv == nil {
		return nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no server %s in the fleet. Pick one of its servers", m.GetServerId()), authapi.ReasonNotFound)
	}
	why, err := h.serverCantJoin(ctx, srv)
	if err != nil {
		return nil, err
	}
	if why != "" {
		return nil, authapi.Invalid(errors.New(why))
	}
	domains, keys, held, err := h.joinDomains(ctx)
	if err != nil {
		return nil, err
	}
	// Requested domains resolve within the caller's projects first, before
	// anything else is read: one that doesn't exist and one the caller can't plan
	// refuse alike.
	asked := map[string]bool{}
	for _, raw := range m.GetDomains() {
		domain := strings.ToLower(strings.TrimSpace(raw))
		if !slices.ContainsFunc(domains, func(d *joinDomain) bool { return d.domain == domain }) {
			return nil, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("there's no fleet domain %s you can plan. Pick one Dockwell offers", domain), authapi.ReasonNotFound)
		}
		asked[domain] = true
	}
	name := srv.GetName()
	mesh := h.Fleet.MeshRunning()
	res := &dockwellv1.PlanIngressJoinResponse{}
	type candidate struct {
		d     *joinDomain
		line  *dockwellv1.IngressJoinDomain
		edits []*dockwellv1.Edit
		notes []revision.Note
	}
	var candidates []*candidate
	for _, d := range domains {
		if len(asked) > 0 && !asked[d.domain] {
			continue
		}
		line := &dockwellv1.IngressJoinDomain{Domain: d.domain, EnvironmentId: d.envID}
		reason, on := h.joinRefusal(srv, d, mesh)
		switch {
		case on && len(asked) == 0:
			// Not offered, and not asked for: nothing to say of it.
			continue
		case reason != "":
			line.Message = stop(reason)
		case d.leavingProxy:
			line.Message = stop(d.domain + " is moving off Cloudflare's proxy, so " + name + " isn't added to it. Add it once the move finishes")
		case d.moving:
			line.Message = stop(d.domain + " is moving to another DNS provider, so " + name + " isn't added to it. Add it once the move finishes")
		case d.unsure != nil:
			u := d.unsure
			line.Message = stop("Dockwell can't tell whether it made the " + u.Type + " record for " + u.Content + " at " + d.domain + ", so " + name + " isn't added to it. Decide on that record in Traffic path, then add it")
		case held && d.published:
			line.Message = stop("DNS changes are paused after the restore, so " + name + " isn't added to " + d.domain + ". Resume provider work in Integrations, then add it")
		}
		res.Domains = append(res.Domains, line)
		if line.GetMessage() != "" {
			continue
		}
		candidates = append(candidates, &candidate{d: d, line: line, edits: joinEdits(d, srv.GetId()), notes: joinNotes(d, srv, keys)})
	}
	summaryOf := func(added []*candidate) string {
		if s := strings.TrimSpace(m.GetSummary()); s != "" {
			return s
		}
		if len(added) == 1 {
			return "Add " + name + " to " + added[0].d.domain
		}
		return fmt.Sprintf("Add %s to %d domains", name, len(added))
	}
	// Each domain on its own first: one that refuses is left out with its words,
	// and costs the others nothing.
	preflight := func(c *candidate) bool {
		_, err := h.Changes.Preflight(ctx, summaryOf([]*candidate{c}), c.edits, changes.Also{Notes: c.notes, Join: srv.GetId()})
		if err != nil {
			c.line.Message = sentence(messageOf(err), name, c.d.domain)
			return false
		}
		return true
	}
	var added []*candidate
	for _, c := range candidates {
		if preflight(c) {
			added = append(added, c)
		}
	}
	// Then one change holds them all, its plan checked again for a join's own
	// steps. One that began to refuse since is left out, once.
	for attempt := 0; len(added) > 0; attempt++ {
		var edits []*dockwellv1.Edit
		var notes []revision.Note
		for _, c := range added {
			edits, notes = append(edits, c.edits...), append(notes, c.notes...)
		}
		change, err := h.Changes.Propose(ctx, summaryOf(added), edits, nil, changes.Also{Notes: notes, Join: srv.GetId()})
		if err == nil {
			res.Change = change
			break
		}
		if attempt > 0 {
			return nil, err
		}
		before := len(added)
		added = slices.DeleteFunc(added, func(c *candidate) bool { return !preflight(c) })
		if len(added) == before {
			return nil, err
		}
	}
	// Whether a domain sends a key is the change's own plan's to say, as it was
	// proposed, not a preflight's: an approval may have come or gone between them.
	sends := keyDomains(res.GetChange())
	for _, c := range added {
		c.line.Added = true
		c.line.SendsKey = sends[c.d.domain]
		c.line.Message = joinMessage(c.d, srv, keys)
	}
	return connect.NewResponse(res), nil
}

// keyDomains are the domains whose certificate key a change's plan sends a server
// for the first time.
func keyDomains(c *dockwellv1.Change) map[string]bool {
	out := map[string]bool{}
	mark := func(list []*dockwellv1.HostAccess) {
		for _, a := range list {
			if a.GetKind() == dockwellv1.HostAccessKind_HOST_ACCESS_KIND_CERTIFICATE_KEY {
				out[strings.ToLower(a.GetPath())] = true
			}
		}
	}
	for _, r := range c.GetPlan().GetResources() {
		mark(r.GetHostAccess())
	}
	for _, sp := range c.GetPlan().GetServers() {
		for _, st := range sp.GetSteps() {
			mark(st.GetHostAccess())
		}
	}
	return out
}

// joinEdits add the server to each of the domain's routes, their specs as they are,
// each from the revision read.
func joinEdits(d *joinDomain, server string) []*dockwellv1.Edit {
	var out []*dockwellv1.Edit
	for i := range d.routes {
		br := &d.routes[i]
		out = append(out, &dockwellv1.Edit{
			BaseRevision: int64(br.res.Revision),
			Resource:     &dockwellv1.ResourceRef{Kind: string(route.Kind), Scope: br.res.Scope, Name: br.res.Name},
			Spec:         &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: proto.CloneOf(br.spec)}},
			Servers:      slices.Sorted(slices.Values(append(slices.Clone(br.placed), server))),
		})
	}
	return out
}

// waitsForKey says a server has no confirmed key for an owner-kept domain's
// certificate, so it serves nothing there until an admin sends it (ADR 0143).
func waitsForKey(d *joinDomain, server string, keys map[string]map[string]bool) bool {
	return d.ownerDNS && !keys[server][certificate.FleetHolder(d.domain)]
}

// joinMessage is what a domain's line says of an added server, or "".
func joinMessage(d *joinDomain, srv *dockwellv1.Server, keys map[string]map[string]bool) string {
	notes := joinNotes(d, srv, keys)
	if len(notes) == 0 {
		return ""
	}
	return stop(notes[0].Message)
}

// joinNotes are what the plan says of a domain a server is added to, beyond its
// steps. A server waiting for its key gets no records to set: an address in DNS
// for it would send visitors nowhere (ADR 0145, the re-check's M4).
func joinNotes(d *joinDomain, srv *dockwellv1.Server, keys map[string]map[string]bool) []revision.Note {
	ref := resource.Ref{Kind: route.Kind, Scope: d.routes[0].res.Scope, Name: d.routes[0].res.Name}
	name := srv.GetName()
	switch {
	case waitsForKey(d, srv.GetId(), keys):
		return []revision.Note{ownerWaiting(ref, d.domain, name)}
	case d.ownerDNS:
		var out []revision.Note
		for _, a := range publicOf(srv) {
			out = append(out, ownerJoin(ref, d.domain, name, a.String()))
		}
		return out
	case d.published:
		return []revision.Note{{
			Reason: "ingress_join_records", Ref: ref, Names: []string{d.domain, name},
			Message: name + "'s records are written once it serves " + d.domain + " with its certificate.",
		}}
	}
	ips := make([]string, 0, 2)
	for _, a := range publicOf(srv) {
		ips = append(ips, a.String())
	}
	if len(ips) == 0 {
		return nil
	}
	return []revision.Note{{
		Reason: "ingress_join_by_hand", Ref: ref, Names: append([]string{d.domain, name}, ips...),
		Message: "Point " + d.domain + " at " + strings.Join(ips, " and ") + " too.",
	}}
}

// ownerWaiting is the note of a server added to an owner-kept domain that waits
// for its certificate: no records to set until it has it.
func ownerWaiting(ref resource.Ref, domain, name string) revision.Note {
	return revision.Note{
		Ref: ref, Reason: "owner_dns_waits_key", Names: []string{domain, name},
		Message: name + " waits for " + domain + "'s certificate. Once an install admin sends it, Traffic path gives the record to add.",
	}
}

// messageOf is an error's own words, as the API says them.
func messageOf(err error) string {
	if cerr := new(connect.Error); errors.As(err, &cerr) {
		return cerr.Message()
	}
	return err.Error()
}

// sentence is a refusal as the API says it, with a capital first letter, unless it
// starts with one of names, a server's or a domain's, which keep their case, and a
// full stop.
func sentence(s string, names ...string) string {
	s = strings.TrimSpace(s)
	if s == "" || slices.ContainsFunc(names, func(n string) bool { return n != "" && strings.HasPrefix(s, n) }) {
		return stop(s)
	}
	r, n := utf8.DecodeRuneInString(s)
	return stop(string(unicode.ToUpper(r)) + s[n:])
}

// stop is s with a full stop.
func stop(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && !strings.HasSuffix(s, ".") {
		s += "."
	}
	return s
}
