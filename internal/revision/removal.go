// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

// Removing a server (ADR 0090): a change with a plan whose edits take what's on the
// server off it, moved, stopped or let go of, and which revokes the server as its
// last act, or as it commits for a server that may be compromised. What it lets go
// of takes no step there: the engine treats the server as removed for it, as ADR
// 0014 does once a server is revoked.

// Removal is the server a change takes out of the fleet.
type Removal struct {
	Server string
	Name   string `json:",omitempty"`
	// Compromised revokes it as the change commits, and takes no step on it.
	Compromised bool `json:",omitempty"`
}

// What happens to the apps a server runs as it's removed.
const (
	// AppsLeave lets go of them, running: the default.
	AppsLeave = "leave"
	// AppsMove runs them on another server, and takes them off this one.
	AppsMove = "move"
	// AppsStop takes them off the server.
	AppsStop = "stop"
)

// RemoveServer is a removal a person asks for.
type RemoveServer struct {
	Server string
	// Apps is what happens to what the server runs: AppsLeave, AppsMove or
	// AppsStop. Empty is AppsLeave.
	Apps string
	// MoveTo is the server AppsMove runs them on.
	MoveTo      string
	Compromised bool
	Summary     string
	// Notes are what the plan says beside its steps, such as which certificates
	// it re-issues and revokes, which the control plane knows.
	Notes       []Note
	CloudDelete *Edit
	// CloudAt is the provider CloudDelete deletes it at, as the product names
	// it, such as "DigitalOcean"; empty is Hetzner.
	CloudAt string
	// RotateSetOnce gives a new password to the users of links whose app keeps the
	// password it installed with too, for a compromised server (ADR 0134).
	RotateSetOnce bool
}

// stopsOnServer are the kinds whose copy on a server a removal takes off it with a
// step when they stop or move: what runs, and what routes to it. The rest, data
// and the host's settings, stay as they are.
var stopsOnServer = []resource.Kind{"service", "container", "route", "task", "network", "link"}

// RemoveServer plans taking a server out of the fleet (ADR 0090).
func (e *Engine) RemoveServer(ctx context.Context, r RemoveServer, by By) (*Plan, error) {
	apps := cmp.Or(r.Apps, AppsLeave)
	switch {
	case apps != AppsLeave && apps != AppsMove && apps != AppsStop:
		return nil, fault.New(ErrInvalid, "%q isn't what can happen to a server's apps as it's removed: leave, move or stop", r.Apps)
	case r.Compromised && apps == AppsStop:
		return nil, fault.New(ErrInvalid, "a server that may be compromised can't be trusted to stop its apps, so it takes no step: leave them, or move them to another server")
	case apps == AppsMove && r.MoveTo == "":
		return nil, fault.New(ErrInvalid, "say which server the apps move to")
	case apps == AppsMove && r.MoveTo == r.Server:
		return nil, fault.New(ErrInvalid, "the apps can't move to the server that's removed. Choose another")
	}
	e.pmu.Lock()
	control := e.controlServer
	e.pmu.Unlock()
	if r.Server != "" && r.Server == control {
		return nil, fault.New(ErrInvalid, "the control plane runs on this server, so it can't be removed. Move the control plane to another server first")
	}
	var name, moveToName string
	var edits []Edit
	var replicaNotes, linkNotes []Note
	var meshNote *Note
	err := e.db.View(ctx, func(tx *store.Tx) error {
		srv, err := tx.GetServer(ctx, r.Server)
		if errors.Is(err, store.ErrNotFound) || err == nil && srv.RevokedAt != nil {
			return fault.New(ErrInvalid, "there's no server %s in the fleet. List them with ListServers", r.Server)
		}
		if err != nil {
			return err
		}
		name = srv.Name
		if apps == AppsMove {
			to, err := tx.GetServer(ctx, r.MoveTo)
			if errors.Is(err, store.ErrNotFound) || err == nil && to.RevokedAt != nil {
				return fault.New(ErrInvalid, "there's no server %s in the fleet to move the apps to. Choose one from ListServers", r.MoveTo)
			}
			if err != nil {
				return err
			}
			moveToName = cmp.Or(to.Name, r.MoveTo)
		}
		placed, err := tx.ListPlaced(ctx, r.Server)
		if err != nil {
			return err
		}
		loaded := make([]item, 0, len(placed))
		for i := range placed {
			ref := resource.Ref{Kind: resource.Kind(placed[i].Kind), Scope: placed[i].Scope, Name: placed[i].Name}
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			loaded = append(loaded, it)
		}
		// ADR 0137 M4 / H7 / C4 / D1: identify armed automatic-failover primary
		// databases on r.Server and their armed standbys up front. Only those
		// armed failover databases and standbys use the disarm-and-preserve path;
		// every non-failover replica keeps main's refusal behavior untouched.
		armedFailoverReplicas := map[resource.Ref][]item{}
		armedFailoverVolumes := map[resource.Ref]bool{}
		for i := range loaded {
			it := loaded[i]
			svc, ok := it.current.(*resourcev1.Service)
			if !ok || !svc.GetDatabaseFailover().GetEnabled() {
				continue
			}
			repRows, err := tx.ListResources(ctx, it.ref.Scope, string(pgreplica.Kind))
			if err != nil {
				return err
			}
			var armed []item
			for _, rr := range repRows {
				repRef := resource.Ref{Kind: pgreplica.Kind, Scope: rr.Scope, Name: rr.Name}
				repIt, rerr := e.load(ctx, tx, repRef)
				if rerr != nil {
					return rerr
				}
				rep, ok := repIt.current.(*resourcev1.PostgresReplica)
				if !ok || rep.GetPromoted() || !rep.GetAutomaticFailover() || rep.GetService() != it.ref.Name || rep.GetPrimaryServer() != r.Server {
					continue
				}
				armed = append(armed, repIt)
			}
			if len(armed) == 0 {
				continue
			}
			armedFailoverReplicas[it.ref] = armed
			if found, ok := database.FromSpec(svc); ok && found.Volume != "" && !found.External {
				armedFailoverVolumes[resource.Ref{Kind: "volume", Scope: it.ref.Scope, Name: found.Volume}] = true
			}
		}
		editedRefs := map[resource.Ref]bool{}
		for i := range loaded {
			it := loaded[i]
			ref := it.ref
			if ref.Kind == "volume" {
				retired, err := DatabaseRetiredCopy(ctx, tx, placed[i], e.decode)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if retired.ServerID == r.Server {
					left := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == r.Server })
					edits = append(edits, Edit{Ref: ref, Spec: it.current, Servers: left, Forget: true, keepUnplaced: len(left) == 0})
					editedRefs[ref] = true
					if r.CloudDelete == nil {
						replicaNotes = append(replicaNotes, Note{
							Reason: "database_retired_copy_kept", Ref: ref, Names: []string{name},
							Message: fmt.Sprintf("Keep %s on %s. The volume may contain writes missing from the new primary.", ref.Name, name),
						})
					}
					continue
				}
			}
			if armedReps, ok := armedFailoverReplicas[ref]; ok {
				svc := it.current.(*resourcev1.Service)
				ed := removalEdit(it, r.Server, apps, r.MoveTo, r.Compromised)
				nextSvc := proto.CloneOf(svc)
				nextSvc.DatabaseFailover = proto.CloneOf(svc.GetDatabaseFailover())
				nextSvc.DatabaseFailover.Enabled = false
				ed.Spec = nextSvc
				ed.SetsDatabaseFailover = true
				// E5: never start an empty primary on MoveTo while an armed
				// replica holds the database's data. Keep the database unplaced
				// in every removal mode (including move) so it stays visible on
				// the panel and waits for Promote replica on the replica server.
				if apps == AppsMove {
					ed.Servers = slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == r.Server })
				}
				if len(ed.Servers) == 0 {
					ed.keepUnplaced = true
				}
				edits = append(edits, ed)
				editedRefs[ref] = true
				var standbyNames []string
				for j := range armedReps {
					repIt := &armedReps[j]
					if editedRefs[repIt.ref] {
						continue
					}
					rep := repIt.current.(*resourcev1.PostgresReplica)
					nextRep := proto.CloneOf(rep)
					nextRep.AutomaticFailover = false
					nextRep.FailoverLeaseKey = nil
					edits = append(edits, Edit{
						Ref:     repIt.ref,
						Spec:    nextRep,
						Base:    repIt.base,
						Servers: repIt.placed,
					})
					editedRefs[repIt.ref] = true
					standbyName := rep.GetServer()
					if ss, serr := tx.GetServer(ctx, rep.GetServer()); serr == nil && ss.Name != "" {
						standbyName = ss.Name
					}
					standbyNames = append(standbyNames, standbyName)
				}
				standbyList := human.List(standbyNames)
				var noteMsg string
				switch {
				case apps == AppsMove && len(standbyNames) > 0:
					noteMsg = fmt.Sprintf("Automatic failover for %s turns off and its write leases are removed as %s leaves. %s stays unplaced instead of starting empty on %s, while its replica and data on %s stay untouched. Review Promote replica on %s afterwards to restore the database.", ref.Name, name, ref.Name, moveToName, standbyList, standbyList)
				case apps == AppsMove:
					noteMsg = fmt.Sprintf("Automatic failover for %s turns off and its write leases are removed as %s leaves. %s stays unplaced instead of starting empty on %s, while its replica and data stay untouched. Review Promote replica afterwards to restore the database.", ref.Name, name, ref.Name, moveToName)
				case len(standbyNames) > 0:
					noteMsg = fmt.Sprintf("Automatic failover for %s turns off and its write leases are removed as %s leaves. %s stays unplaced while its replica and data on %s stay untouched. Review Promote replica on %s afterwards to restore the database.", ref.Name, name, ref.Name, standbyList, standbyList)
				default:
					noteMsg = fmt.Sprintf("Automatic failover for %s turns off and its write leases are removed as %s leaves. %s stays unplaced while its replica and data stay untouched. Review Promote replica afterwards to restore the database.", ref.Name, name, ref.Name)
				}
				replicaNotes = append(replicaNotes, Note{
					Reason:  "database_failover_disarmed",
					Ref:     ref,
					Message: noteMsg,
				})
				continue
			}
			if keepUnplacedForArmedFailover(it, armedFailoverReplicas, armedFailoverVolumes) {
				ed := removalEdit(it, r.Server, apps, r.MoveTo, r.Compromised)
				if apps == AppsMove {
					ed.Servers = slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == r.Server })
				}
				if len(ed.Servers) == 0 {
					ed.Spec = it.current
					ed.keepUnplaced = true
				}
				edits = append(edits, ed)
				editedRefs[ref] = true
				continue
			}
			edits = append(edits, removalEdit(it, r.Server, apps, r.MoveTo, r.Compromised))
			editedRefs[ref] = true
			if replica, ok := it.current.(*resourcev1.PostgresReplica); ok && !replica.GetPromoted() {
				replicaNotes = append(replicaNotes, Note{
					Reason: "postgres_replica_revoke", Ref: ref,
					Message: "Drop the PostgreSQL replica's WAL slot on its primary. Repoint any app links that still read from the replica",
				})
				if replica.GetAutomaticFailover() {
					primaryRef := resource.Ref{Kind: "service", Scope: ref.Scope, Name: replica.GetService()}
					if !editedRefs[primaryRef] {
						primaryIt, err := e.load(ctx, tx, primaryRef)
						if err != nil {
							return err
						}
						if primarySvc, ok := primaryIt.current.(*resourcev1.Service); ok && primarySvc.GetDatabaseFailover().GetEnabled() {
							nextPrimary := proto.CloneOf(primarySvc)
							nextPrimary.DatabaseFailover = proto.CloneOf(primarySvc.GetDatabaseFailover())
							nextPrimary.DatabaseFailover.Enabled = false
							edits = append(edits, Edit{
								Ref:                  primaryRef,
								Spec:                 nextPrimary,
								Base:                 primaryIt.base,
								Servers:              primaryIt.placed,
								SetsDatabaseFailover: true,
							})
							editedRefs[primaryRef] = true
							replicaNotes = append(replicaNotes, Note{
								Reason: "database_failover_disarmed", Ref: primaryRef,
								Message: fmt.Sprintf("Automatic failover for %s turns off because its standby server %s is being removed.", replica.GetService(), name),
							})
						}
					}
				}
			}
		}
		// The links across servers the removal touches (ADR 0134).
		more, notes, err := e.removalLinks(ctx, tx, r, apps, name)
		if err != nil {
			return err
		}
		edits, linkNotes = append(edits, more...), notes
		org, err := tx.Organization(ctx)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		ref := resource.Ref{Kind: fleetmesh.Kind, Scope: org.ID, Name: fleetmesh.Name}
		row, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
		if errors.Is(err, store.ErrNotFound) || err == nil && len(row.Spec) == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		config := &resourcev1.FleetMesh{}
		if err := proto.Unmarshal(row.Spec, config); err != nil {
			return err
		}
		originalMembers := slices.Clone(config.Members)
		before := len(config.Members)
		_, hadOverride := config.EndpointOverrides[r.Server]
		delete(config.EndpointOverrides, r.Server)
		wasRelay := config.GetRelayServer() == r.Server
		if wasRelay {
			config.RelayServer = ""
		}
		config.Members = slices.DeleteFunc(config.Members, func(m *resourcev1.FleetMeshMember) bool { return m.GetServerId() == r.Server })
		config.Paths = slices.DeleteFunc(config.Paths, func(p *resourcev1.FleetMeshPath) bool {
			return p.GetFirstServer() == r.Server || p.GetSecondServer() == r.Server || wasRelay && p.GetKind() == mesh.PathRelay
		})
		candidates := len(config.Candidates)
		config.Candidates = slices.DeleteFunc(config.Candidates, func(c *resourcev1.FleetMeshCandidate) bool {
			return c.GetServerId() == r.Server
		})
		if len(config.Members) != before {
			index := slices.IndexFunc(originalMembers, func(m *resourcev1.FleetMeshMember) bool { return m.GetServerId() == r.Server })
			retired := &resourcev1.FleetMeshRetired{
				ServerId: r.Server, ServerName: name, Slot: originalMembers[index].GetSlot(),
				Generation: uint64(row.Revision) + 1, //nolint:gosec // stored revisions are positive
			}
			for _, m := range config.GetMembers() {
				retired.WaitFor = append(retired.WaitFor, m.GetServerId())
			}
			config.Retired = append(config.Retired, retired)
		}
		if len(config.Members) != before || hadOverride || len(config.Candidates) != candidates {
			config.Links = slices.DeleteFunc(config.Links, func(l *resourcev1.FleetMeshLink) bool {
				return l.GetFirstServer() == r.Server || l.GetSecondServer() == r.Server
			})
			edits = append(edits, Edit{Ref: ref, Spec: config, Base: row.Revision})
			meshNote = &Note{Reason: "mesh_remove", Message: "Remove " + name + "'s WireGuard key from every peer and hold its addresses until remaining peers confirm removal"}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	summary := strings.TrimSpace(r.Summary)
	if summary == "" {
		summary = "Remove " + name
		if r.Compromised {
			summary += ", which may be compromised"
		}
	}
	notes := slices.Concat(r.Notes, replicaNotes, linkNotes)
	if e.cloud != nil {
		entryEdits, entryNotes, err := e.cloud.PlanServerEntryRemoval(ctx, r.Server, r.Compromised)
		if err != nil {
			return nil, err
		}
		edits = append(edits, entryEdits...)
		notes = append(notes, entryNotes...)
	}
	if meshNote != nil {
		notes = append(notes, *meshNote)
	}
	if stays := stayNames(edits); len(stays) > 0 {
		note := Note{
			Reason: "stays_on_server", Names: stays,
			Message: fmt.Sprintf("Stays on %s as it is: %s", name, human.List(stays)),
		}
		if r.CloudDelete != nil {
			note = Note{
				Reason:  "cloud_disks_go",
				Message: fmt.Sprintf("Deleting the server at %s also deletes %s from %s's disks.", cmp.Or(r.CloudAt, "Hetzner"), human.List(stays), name),
			}
		}
		notes = append(notes, note)
	}
	notes = append(notes, Note{
		Reason: "removal_final", Names: []string{name},
		Message: name + " can't come back: to add it again, it joins as a new server",
	})
	if r.CloudDelete != nil {
		edits = append(edits, *r.CloudDelete)
	}
	return e.propose(ctx, Proposal{
		Summary: summary, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes,
		Removes: &Removal{Server: r.Server, Name: name, Compromised: r.Compromised},
	}, "", false)
}

// removalEdit is what a removal does to one resource on the server leaving: a
// host's own goes with it; what's in an environment moves, stops or is let go of,
// as apps says, keeping its copies on other servers.
func removalEdit(it item, server, apps, moveTo string, compromised bool) Edit {
	left := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return s == server })
	edit := Edit{Ref: it.ref, Spec: it.current, Servers: left, Forget: true}
	if rt, ok := it.current.(*resourcev1.Route); ok && rt.GetFleet().GetOwnerDns() {
		next := proto.CloneOf(rt)
		next.Fleet.Leaving = slices.DeleteFunc(next.Fleet.Leaving, func(l *resourcev1.RouteFleetLeaving) bool { return l.GetServerId() == server })
		next.Fleet.Awaiting = slices.DeleteFunc(next.Fleet.Awaiting, func(id string) bool { return id == server })
		edit.Spec = next
	}
	if _, replica := it.current.(*resourcev1.PostgresReplica); replica {
		edit.Spec = nil
		return edit
	}
	if it.level == resource.LevelServer {
		edit.Spec, edit.Servers = nil, nil
		return edit
	}
	stops := slices.Contains(stopsOnServer, it.ref.Kind)
	switch apps {
	case AppsMove:
		if !slices.Contains(edit.Servers, moveTo) {
			edit.Servers = append(edit.Servers, moveTo)
		}
		edit.Forget = compromised || !stops
	case AppsStop:
		edit.Forget = !stops
	}
	if len(edit.Servers) == 0 {
		edit.Spec, edit.Servers = nil, nil
	}
	return edit
}

// kindWords are what a plan calls each kind of what a removal lets go of. A
// server's host is its settings, said once.
var kindWords = map[resource.Kind]string{
	"service": "the app", "container": "the container", "volume": "the volume", "route": "the route", "task": "the task",
	"network": "the network", "link": "the link", "database.user": "the database user", "database.logical": "the database", "firewall.rule": "the firewall rule",
	"fail2ban.jail": "the jail",
}

// stayNames are what a removal lets go of on its server, in words.
func stayNames(edits []Edit) []string {
	var out []string
	for i := range edits {
		if !edits[i].Forget {
			continue
		}
		ref := edits[i].Ref
		switch words, ok := kindWords[ref.Kind]; {
		case ref.Kind == "server.host":
			out = append(out, "its host's settings")
		case ref.Kind == "firewall.policy":
			out = append(out, "its firewall's policy")
		case ok:
			out = append(out, words+" "+ref.Name)
		default:
			out = append(out, fmt.Sprintf("%s %s", ref.Kind, ref.Name))
		}
	}
	return out
}

// leaving is the server the items' change takes out of the fleet, r or else as
// its items say, if it does, and marks it removed for each item that takes no step
// there: those it lets go of, and every one where the server may be compromised. A
// removal of a server with nothing on it has no items at all, so r says it.
func leaving(items []item, r *Removal) *Removal {
	for i := range items {
		if r != nil {
			break
		}
		r = items[i].removal
	}
	if r == nil {
		return nil
	}
	for i := range items {
		it := &items[i]
		if (!it.forget && !r.Compromised) || slices.Contains(it.gone, r.Server) {
			continue
		}
		if slices.Contains(it.placed, r.Server) || slices.Contains(it.servers, r.Server) {
			it.gone = append(it.gone, r.Server)
		}
	}
	return r
}

// removalIn is the server change p takes out of the fleet, as its plan says.
func removalIn(p *planRead) *Removal {
	if p == nil || p.plan == nil {
		return nil
	}
	return p.plan.Removes
}

// forgetIn says change p lets go of ref on the server it removes.
func forgetIn(p *planRead, ref resource.Ref) bool {
	return p.first(ref, func(r *ResourcePlan) bool { return r.Forget }) != nil
}

// keepUnplacedIn says change p keeps ref in desired state without placement.
func keepUnplacedIn(p *planRead, ref resource.Ref) bool {
	return p.first(ref, func(r *ResourcePlan) bool { return r.KeepUnplaced }) != nil
}

// keepUnplacedForArmedFailover reports whether it is a volume, database user,
// or logical database belonging to an armed failover primary service whose
// server is leaving in leave/stop/compromised mode, so it stays in desired
// state alongside the database until the standby is promoted or removed.
func keepUnplacedForArmedFailover(it item, armedServices map[resource.Ref][]item, armedVolumes map[resource.Ref]bool) bool {
	switch it.ref.Kind {
	case "volume":
		return armedVolumes[it.ref]
	case database.UserKind:
		u, ok := it.current.(*resourcev1.DatabaseUser)
		if !ok {
			return false
		}
		_, found := armedServices[resource.Ref{Kind: serviceKind, Scope: it.ref.Scope, Name: u.GetService()}]
		return found
	case database.LogicalKind:
		l, ok := it.current.(*resourcev1.LogicalDatabase)
		if !ok {
			return false
		}
		_, found := armedServices[resource.Ref{Kind: serviceKind, Scope: it.ref.Scope, Name: l.GetService()}]
		return found
	default:
		return false
	}
}

// OnRemoved says what hears of each server a change took out of the fleet, as it's
// revoked: its agent's stream closes, and its certificates' keys are replaced.
func (e *Engine) OnRemoved(fn func(server string)) { e.onRemoved = fn }

// revoke takes server out of the fleet in tx, for the change c: it's refused from
// then on, what's said of it goes, and its timeline says so (ADR 0090).
func (e *Engine) revoke(ctx context.Context, tx *store.Tx, c store.Change, server string, compromised bool) error {
	srv, err := tx.GetServer(ctx, server)
	if err != nil {
		return err
	}
	if srv.RevokedAt != nil {
		return nil
	}
	now := e.now()
	if err := tx.RevokeServer(ctx, server, now); err != nil {
		return err
	}
	if err := tx.DeleteSetting(ctx, store.SettingPublicAddress(server)); err != nil {
		return err
	}
	if err := tx.DeleteSetting(ctx, store.SettingDomainProofs(server)); err != nil {
		return err
	}
	// What it had is revoked at once, without waiting for what replaces it (ADR 0090).
	if compromised {
		if err := tx.PutSetting(ctx, store.SettingCompromised(server), []byte(now.UTC().Format(time.RFC3339))); err != nil {
			return err
		}
	}
	actor, via := c.Actor, c.ProposedVia
	if c.AppliedBy != "" {
		actor, via = c.AppliedBy, c.AppliedVia
	}
	return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: now, Actor: actor, Action: "server.revoke", Subject: server, Target: server, Detail: c.ID, Surface: via})
}

// removed tells what hears of it that a server left the fleet.
func (e *Engine) removed(server string) {
	if e.onRemoved != nil {
		e.onRemoved(server)
	}
}
