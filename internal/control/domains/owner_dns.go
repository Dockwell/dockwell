// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (h *Handler) ownerAction(ctx context.Context, b *domainBinding, m *dockwellv1.PlanFleetDomainRequest, names map[string]string) (*connect.Response[dockwellv1.PlanFleetDomainResponse], error) {
	send, stop := m.GetSendCertificate(), m.GetStopLeaving()
	if send != "" && !callerIsInstallAdmin(ctx) {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only an install admin can send a certificate"))
	}
	if send != "" && stop != "" || len(m.GetServerIds()) > 0 || m.GetRotateSignInKey() || m.GetDnsProvider() != "" {
		return nil, authapi.Invalid(errors.New("plan one certificate delivery or departure at a time"))
	}
	var edits []*dockwellv1.Edit
	var notes []revision.Note
	var summary string
	for i := range b.routes {
		br := &b.routes[i]
		if !br.spec.GetFleet().GetOwnerDns() {
			continue
		}
		domain := br.spec.GetDomain()
		ref := resource.Ref{Kind: route.Kind, Scope: br.res.Scope, Name: br.res.Name}
		ed := &dockwellv1.Edit{BaseRevision: int64(br.res.Revision), Resource: &dockwellv1.ResourceRef{Kind: string(ref.Kind), Scope: ref.Scope, Name: ref.Name}, Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: br.spec}}, Servers: br.placed}
		if send != "" {
			if !slices.Contains(br.placed, send) || names[send] == "" {
				continue
			}
			summary = "Send " + names[send] + " the certificate for " + domain
			edits = append(edits, ed)
			break
		}
		next := proto.CloneOf(br.spec)
		if !dropLeaving(next, stop) {
			continue
		}
		ed.Spec.Kind = &resourcev1.Spec_Route{Route: next}
		ed.Servers = slices.DeleteFunc(slices.Clone(br.placed), func(id string) bool { return id == stop })
		if len(ed.Servers) == 0 {
			return nil, authapi.Invalid(errors.New("keep at least one server for the domain"))
		}
		summary = "Stop serving " + domain + " on " + names[stop]
		edits = append(edits, ed)
		for _, srv := range h.Fleet.Servers() {
			if srv.GetId() == stop {
				for _, ip := range publicOf(srv) {
					notes = append(notes, revision.Note{Ref: ref, Reason: "owner_dns_stop", Names: []string{domain, ip.String()}, Message: "Visitors DNS still sends to " + ip.String() + " get no answer."})
				}
			}
		}
	}
	if len(edits) == 0 {
		return nil, authapi.Invalid(errors.New("this server isn't waiting for that action. Refresh Traffic path"))
	}
	c, err := h.Changes.Propose(ctx, summary, edits, nil, changes.Also{Notes: notes, SendCertificate: send})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.PlanFleetDomainResponse{Change: c}), nil
}

func dropLeaving(rt *resourcev1.Route, id string) bool {
	old := rt.GetFleet().GetLeaving()
	rt.Fleet.Leaving = slices.DeleteFunc(old, func(l *resourcev1.RouteFleetLeaving) bool { return l.GetServerId() == id })
	return len(old) != len(rt.Fleet.Leaving)
}

// returnWaiting is the note of a server back on an owner-kept domain that waits
// for its certificate: no records to set yet, and where to send it.
func returnWaiting(ref resource.Ref, domain, name string) revision.Note {
	return revision.Note{
		Ref: ref, Reason: "owner_dns_return_waits_key", Names: []string{domain, name},
		Message: name + " is back, and waits for " + domain + "'s certificate. Send it from Traffic path.",
	}
}

func ownerJoin(ref resource.Ref, domain, name, ip string) revision.Note {
	return revision.Note{Ref: ref, Reason: "owner_dns_join", Names: []string{domain, name, ip}, Message: fmt.Sprintf("Add %s to %s's DNS. Until you do, %s serves no visitors.", ip, domain, name)}
}

// ownerMembership marks servers leaving an owner-kept route and notes each one
// added or leaving. waits, when set, says a server added to a route that keeps
// owner DNS already has no key for its certificate, so it gets no records to set
// until it has (ADR 0145).
func ownerMembership(br *boundRoute, next *resourcev1.Route, on []string, mesh map[string]bool, fleet []*dockwellv1.Server, now time.Time, waits func(string) bool) ([]string, []revision.Note) {
	var notes []revision.Note
	domain := next.GetDomain()
	for _, s := range fleet {
		id, name := s.GetId(), s.GetName()
		had := br.spec.GetFleet().GetOwnerDns() && slices.Contains(br.placed, id)
		has := slices.Contains(on, id)
		if had == has {
			continue
		}
		if !has && mesh[id] {
			on = append(on, id)
			since := now.Unix()
			for _, l := range br.spec.GetFleet().GetLeaving() {
				if l.GetServerId() == id {
					since = l.GetSinceUnix()
				}
			}
			next.Fleet.Leaving = append(next.Fleet.Leaving, &resourcev1.RouteFleetLeaving{ServerId: id, SinceUnix: since})
		}
		if has && br.spec.GetFleet().GetOwnerDns() && waits != nil && waits(id) {
			notes = append(notes, ownerWaiting(resource.Ref{Kind: route.Kind, Name: br.res.Name, Scope: br.res.Scope}, domain, name))
			continue
		}
		for _, a := range publicOf(s) {
			ip := a.String()
			n := revision.Note{Ref: resource.Ref{Kind: route.Kind, Name: br.res.Name, Scope: br.res.Scope}, Names: []string{domain, name, ip}}
			if has {
				n = ownerJoin(n.Ref, domain, name, ip)
			} else {
				n = revision.OwnerDeparture(n.Ref, domain, name, ip, mesh[id])
			}
			notes = append(notes, n)
		}
	}
	slices.Sort(on)
	return on, notes
}

func (h *Handler) ownerEligible(ctx context.Context, b *domainBinding) (bool, error) {
	eligible := true
	err := h.db.View(ctx, func(tx *store.Tx) error {
		for i := range b.routes {
			br := &b.routes[i]
			if certificate.RouteProver(br.spec) != "" {
				eligible = false
				return nil
			}
			rows, err := tx.CloudflareRecordsOf(ctx, br.res.ID)
			if err != nil {
				return err
			}
			released, err := tx.ReleasedDNSRecordsOf(ctx, br.res.ID)
			if err != nil {
				return err
			}
			if len(rows)+len(released) > 0 {
				eligible = false
				return nil
			}
		}
		return nil
	})
	return eligible, err
}

func (h *Handler) ownerTraffic(ctx context.Context, path *dockwellv1.TrafficPath, plan *trafficDomainPlan, force bool) error {
	if h.Fleet.Owner == nil {
		return nil
	}
	r := &fleetingress.OwnerRoute{Domain: plan.domain, Servers: plan.entries, Leaving: map[string]bool{}}
	owner := false
	for i := range plan.routes {
		f := plan.routes[i].spec.GetFleet()
		owner = owner || f.GetOwnerDns()
		for _, l := range f.GetLeaving() {
			r.Leaving[l.GetServerId()] = true
		}
	}
	if !owner {
		return nil
	}
	reason := fleetingress.TrafficOpen
	if force {
		reason = fleetingress.CheckAgain
	}
	p, renewal, d, err := h.Fleet.Owner.Check(ctx, r, reason)
	if err != nil {
		return err
	}
	path.OwnerDns, path.CertificateRenewal = p, renewal
	// What the fleet guard needs beside its looks: its address in a clear
	// reading of the domain's DNS (ADR 0147).
	var addresses map[string][]netip.Addr
	if h.Fleet.Records != nil && h.Fleet.Records.Addresses != nil {
		addresses = h.Fleet.Records.Addresses()
	}
	inDNS := func(is4 bool) bool {
		return slices.ContainsFunc(p.GetSeen(), func(ip string) bool { a, err := netip.ParseAddr(ip); return err == nil && a.Unmap().Is4() == is4 })
	}
	// Only the zone's own nameservers' answer shows a server in DNS: a
	// resolver's cached sighting doesn't. Where that answer isn't known, as
	// after a restart until the next reading, the line is an HTTPS check alone.
	auth, known := h.Fleet.Owner.Authoritative(plan.domain, d.Checked)
	answered := func(a netip.Addr) bool {
		for ip, ok := range auth {
			if b, err := netip.ParseAddr(ip); ok && err == nil && b.Unmap() == a {
				return true
			}
		}
		return false
	}
	for _, ti := range path.GetIngress() {
		if d.Conclusive == 0 || d.Blind != 0 || !known {
			ti.UnprovenReason = UnprovenUnclear
			continue
		}
		// Only a family DNS holds asks it: one it doesn't hold isn't protected.
		for _, a := range addresses[ti.GetServerId()] {
			if a = a.Unmap(); inDNS(a.Is4()) && !answered(a) {
				ti.UnprovenReason = UnprovenNotSeen
			}
		}
	}
	path.Entry.PointAt = nil
	return nil
}
