// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// A server that joins fleet ingress (ADR 0145): a join adds one server to fleet
// domains it isn't on, and changes nothing else. Its plan is checked for that as
// it's proposed, each domain on its own first (Preflight), and again as the commit
// plans it again.

// joinWhen is when a join's plan is checked: as it's proposed, as it commits, or as
// it resumes after a restart, each refused in its own words.
type joinWhen int

const (
	joinProposed joinWhen = iota
	joinCommits
	joinResumes
)

// joinRefused is a join refused for holding more than a join's own steps, or for
// its server, which a resume fails the change for.
type joinRefused struct{ error }

func (j joinRefused) Unwrap() error { return j.error }

// plan plans items as the change would run them. Every plan of a change is made
// here, as it's proposed, as it commits and as it resumes after a restart, so this
// is the one place a join's plan is held to a join's own steps, whichever way it
// was planned again (ADR 0145). And a change that commits sends no certificate key
// its reviewed plan didn't: a key that appeared since, as a shared certificate
// made meanwhile gives, takes a new review, and perhaps an admin.
func (e *Engine) plan(ctx context.Context, changeID string, items []item, rollback bool, with planWith) (*Plan, error) {
	// A join's rollback, as it commits or resumes, undoes the join alone.
	undone := ""
	for _, p := range []*Plan{with.reviewed, with.resumed} {
		if p != nil && p.JoinUndone != "" {
			undone = p.JoinUndone
		}
	}
	join := with.join
	switch {
	case with.resumed != nil && with.resumed.Join != "":
		join = with.resumed.Join
	case with.reviewed != nil && with.reviewed.Join != "":
		join = with.reviewed.Join
	}
	plan, err := e.planItems(ctx, changeID, items, rollback, with)
	if err != nil {
		// A join that can't be planned again for a reason that stands, as a server
		// that stopped answering challenges, is refused as one that holds more than
		// its own steps is: a resume fails it and puts back what it committed.
		if join != "" && !rollback && definite(err) {
			return nil, joinRefused{err}
		}
		return nil, err
	}
	if undone != "" {
		if err := e.joinsOwnUndo(ctx, undone, plan); err != nil {
			return nil, err
		}
		plan.JoinUndone = undone
		return plan, nil
	}
	if rollback {
		return plan, nil
	}
	if with.reviewed != nil && with.resumed == nil {
		if err := sameKeys(plan, with.reviewed); err != nil {
			return nil, err
		}
	}
	when := joinProposed
	switch {
	case with.resumed != nil && with.resumed.Join != "":
		when = joinResumes
	case with.reviewed != nil && with.reviewed.Join != "":
		when = joinCommits
	}
	if join == "" {
		return plan, nil
	}
	if err := checkJoin(join, plan, items, when); err != nil {
		return nil, joinRefused{err}
	}
	plan.Join = join
	return plan, nil
}

// definite says a planning error stands until someone changes something, rather
// than passing, as a server that's away or a change that holds what this needs.
func definite(err error) bool {
	return !errors.Is(err, ErrPending) && !errors.Is(err, ErrInterrupted) && !errors.Is(err, ErrBusy) &&
		(errors.Is(err, ErrInvalid) || errors.Is(err, ErrStale) || errors.Is(err, ErrPlanChanged))
}

// joinsOwnUndo keeps, of the plan that rolls a join back, what the join did itself:
// its routes' placement as it was, and the steps at a DNS provider for the joining
// server's own records, its held receipts. A step for any other server's record is
// left out, and that record as it is, whatever has changed since (an address that
// moved, a record withdrawn): undoing a join is no occasion to rewrite the rest of
// the domain's DNS (ADR 0145, the re-check's high).
func (e *Engine) joinsOwnUndo(ctx context.Context, server string, plan *Plan) error {
	owners := map[string]string{}
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(ctx)
		for i := range rows {
			owners[rows[i].ID] = rows[i].ServerID
		}
		return err
	}); err != nil {
		return err
	}
	for si := range plan.Servers {
		sp := &plan.Servers[si]
		sp.Steps = slices.DeleteFunc(sp.Steps, func(s resource.Step) bool {
			ps := s.Provider
			if ps == nil {
				return false
			}
			if ps.Record == nil || ps.Rule != nil {
				return true
			}
			owner := ps.Record.Server
			if owner == "" {
				owner = owners[ps.Record.ID]
			}
			return owner != server
		})
	}
	return nil
}

// sameKeys refuses a plan that sends a server a certificate's key for the first
// time that the plan reviewed didn't.
func sameKeys(plan, reviewed *Plan) error {
	had := reviewed.KeyPairs()
	for server, holders := range plan.KeyPairs() {
		for _, h := range holders {
			if !slices.Contains(had[server], h) {
				name := server
				for i := range plan.Servers {
					if plan.Servers[i].Server == server && plan.Servers[i].Name != "" {
						name = plan.Servers[i].Name
					}
				}
				return fault.New(ErrPlanChanged, "%s would now be sent a certificate's key that the plan you reviewed didn't send it, so nothing changed. Plan it again", name)
			}
		}
	}
	return nil
}

// Preflight plans p in full, as Propose does, and stores nothing: no change, no
// record. A join asks it of each domain on its own, so one that can't take the
// server is left out with its words before one change holds the others. Only
// route edits are preflighted.
func (e *Engine) Preflight(ctx context.Context, p Proposal) (*Plan, error) {
	if len(p.Edits) == 0 || slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.Ref.Kind != routeKind }) || p.Removes != nil || p.PinDockerArchive != nil {
		return nil, fault.New(ErrInvalid, "only route edits can be planned without keeping the plan")
	}
	p.preflight = true
	return e.propose(ctx, p, "", true)
}

// dnsAccess are the kinds of access a step at a DNS provider asks for, none of
// which a join's own steps take: taking on, handing over, replacing or deleting a
// record, a zone's settings, a tunnel's rules.
var dnsAccess = map[resource.AccessKind]bool{
	resource.AccessCloudflareTakeover: true,
	resource.AccessDNSHandOver:        true,
	resource.AccessDNSMoveDelete:      true,
	resource.AccessDNSKeptCopy:        true,
	resource.AccessDNSSECOff:          true,
	resource.AccessCertificateProof:   true,
	resource.AccessDNSCancelDelete:    true,
	resource.AccessDNSDropDelete:      true,
	resource.AccessDNSRemovalDelete:   true,
	resource.AccessDNSTakeBack:        true,
	resource.AccessDNSUnproxy:         true,
	resource.AccessTunnelRule:         true,
	resource.AccessZoneMode:           true,
}

// checkJoin refuses a join's plan that holds anything but a join's own steps:
// each item a fleet route whose spec stays as it is, placed where it was and on
// the server joining; each step at a DNS provider a create of that server's own
// A or AAAA record, held until it serves; and no key but that server's. at says
// when words the refusal: a commit changed nothing, and a resume goes back.
func checkJoin(server string, plan *Plan, items []item, when joinWhen) error {
	name := server
	for i := range plan.Servers {
		if plan.Servers[i].Server == server && plan.Servers[i].Name != "" {
			name = plan.Servers[i].Name
		}
	}
	domainOf := func(ref resource.Ref) string {
		for i := range items {
			if items[i].ref == ref {
				if rt, ok := items[i].spec.(*resourcev1.Route); ok && rt.GetDomain() != "" {
					return rt.GetDomain()
				}
				if rt, ok := items[i].current.(*resourcev1.Route); ok && rt.GetDomain() != "" {
					return rt.GetDomain()
				}
			}
		}
		return ref.Name
	}
	more := func(ref resource.Ref) error {
		domain := domainOf(ref)
		switch when {
		case joinCommits:
			return fault.New(ErrStale, "adding %s would now change more than its own records at %s, so nothing changed. Plan it again", name, domain)
		case joinResumes:
			return fault.New(ErrStale, "adding %s would now change more than its own records at %s, so it stops here and what it changed goes back. Plan it again", name, domain)
		case joinProposed:
		}
		return fault.New(ErrInvalid, "adding %s to %s would change more than its own records, so it isn't added. Plan %s on its own", name, domain, domain)
	}
	if plan.Removes != nil || len(plan.Drains) > 0 || plan.SendCertificate != "" || plan.FleetMove != nil || plan.LossMove != nil {
		return more(resource.Ref{})
	}
	for i := range items {
		it := &items[i]
		rt, ok := it.spec.(*resourcev1.Route)
		cur, _ := it.current.(*resourcev1.Route)
		if it.ref.Kind != routeKind || !ok || cur == nil || rt.GetFleet() == nil || !proto.Equal(rt, cur) || slices.Contains(it.placed, server) {
			return more(it.ref)
		}
		want := slices.Sorted(slices.Values(append(slices.Clone(it.placed), server)))
		got := slices.Sorted(slices.Values(it.servers))
		if !slices.Equal(slices.Compact(want), slices.Compact(got)) {
			return more(it.ref)
		}
	}
	for si := range plan.Servers {
		sp := &plan.Servers[si]
		for j := range sp.Steps {
			s := &sp.Steps[j]
			for k := range s.HostAccess {
				if a := &s.HostAccess[k]; dnsAccess[a.Kind] || a.Kind == resource.AccessCertificateKey && sp.Server != server {
					return more(s.Ref)
				}
			}
			ps := s.Provider
			if ps == nil {
				continue
			}
			r := ps.Record
			if ps.Action != resource.ProviderCreateRecord || r == nil || r.Server != server || r.Type != "A" && r.Type != "AAAA" ||
				r.ID != "" || ps.Mode != "" || ps.Takeover || ps.Rule != nil || ps.HandOverTo != "" || ps.Reviewed != nil {
				return more(s.Ref)
			}
		}
	}
	for i := range plan.Resources {
		for k := range plan.Resources[i].HostAccess {
			if dnsAccess[plan.Resources[i].HostAccess[k].Kind] {
				return more(plan.Resources[i].Ref)
			}
		}
	}
	return nil
}

// stillJoins refuses, as change c commits, a join whose server was cordoned since
// it was planned, that another change applying drains, that's being removed or
// left the fleet, or that has no positive evidence it answers challenges for an
// owner-kept route it's added to: its connected agent's Hello, or, offline, its
// last stored report, read in this transaction (ADR 0145).
func (e *Engine) stillJoins(ctx context.Context, tx *store.Tx, c store.Change, plan *Plan, items []item) error {
	server := plan.Join
	if server == "" {
		return nil
	}
	srv, err := tx.GetServer(ctx, server)
	if errors.Is(err, store.ErrNotFound) || err == nil && srv.RevokedAt != nil {
		return fault.New(ErrStale, "the server this adds left the fleet after it was planned, so nothing changed")
	}
	if err != nil {
		return err
	}
	name := cmp.Or(srv.Name, server)
	hosts, err := e.hostsOf(ctx, tx)
	if err != nil {
		return err
	}
	if hosts[server].GetCordoned() {
		return fault.New(ErrStale, "%s was cordoned after this was planned, so it isn't added, and nothing changed. Plan it again once it's uncordoned", name)
	}
	ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if id == c.ID {
			continue
		}
		drains, err := e.drainsOfChange(ctx, tx, id)
		if err != nil {
			return err
		}
		if slices.Contains(drains, server) {
			return fault.New(ErrStale, "%s is being drained by %s, so it isn't added, and nothing changed. Plan it again once that ends", name, id)
		}
	}
	removing, err := tx.ServerRemovalPending(ctx, server)
	if err != nil {
		return err
	}
	if removing {
		return fault.New(ErrStale, "%s is being removed from the fleet, so it isn't added, and nothing changed", name)
	}
	// A record at a domain's name that Dockwell can't tell it made, of any type, as
	// one that became unsure since the join was planned: nothing changes there until
	// a person decides, so the server isn't added beside it (the re-check's M3).
	names := map[string]bool{}
	for i := range items {
		if rt, ok := items[i].spec.(*resourcev1.Route); ok && rt.GetDomain() != "" {
			names[strings.ToLower(rt.GetDomain())] = true
		}
	}
	if len(names) > 0 {
		rows, err := tx.CloudflareRecordsAll(ctx)
		if err != nil {
			return err
		}
		for i := range rows {
			r := &rows[i]
			if r.ServerID == server || r.State != store.DNSUnsure && r.State != store.DNSWriting || !names[strings.ToLower(strings.TrimSuffix(r.Name, "."))] {
				continue
			}
			domain := strings.TrimSuffix(r.Name, ".")
			return fault.New(ErrStale, "Dockwell can't tell whether it made the %s record for %s at %s, so %s isn't added to it, and nothing changed. Decide on that record in Traffic path, then plan again", r.Type, r.Content, domain, name)
		}
	}
	for i := range items {
		rt, ok := items[i].spec.(*resourcev1.Route)
		if !ok || !rt.GetFleet().GetOwnerDns() {
			continue
		}
		answers, err := e.answersNow(ctx, tx, server)
		if err != nil {
			return err
		}
		if !answers {
			return fault.New(ErrStale, "Dockwell can't tell whether %s answers certificate checks, so it isn't added to %s. Bring %s back, then plan again", name, rt.GetDomain(), name)
		}
		break
	}
	return nil
}

// answersNow says whether a server answers HTTP-01 challenges, on positive
// evidence alone: its connected agent's Hello, or its last stored report, read in
// tx. A report that doesn't say is no.
func (e *Engine) answersNow(ctx context.Context, tx *store.Tx, server string) (bool, error) {
	if e.agents != nil {
		if agent, connected := e.agents.Agent(server); connected {
			capable, ok := agent.(interface{ AnswersChallenges() bool })
			return ok && capable.AnswersChallenges(), nil
		}
	}
	supported, known, err := tx.ChallengeSupport(ctx, server)
	return known && supported, err
}
