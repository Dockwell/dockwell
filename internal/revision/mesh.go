// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/store"
)

// MeshImplicitServices names placed services whose next deployment would
// move from Docker's default bridge to an environment bridge.
func (e *Engine) MeshImplicitServices(ctx context.Context, tx *store.Tx, server string) ([]resource.Ref, error) {
	rows, err := tx.ListPlaced(ctx, server)
	if err != nil {
		return nil, err
	}
	var refs []resource.Ref
	var stored []store.StoredSpec
	for i := range rows {
		r := &rows[i]
		if r.Kind == "service" {
			refs = append(refs, resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name})
			stored = append(stored, store.StoredSpec{At: store.InRevision(r.ID, r.Kind, r.Revision), Spec: r.Spec})
		}
	}
	if len(stored) == 0 {
		return nil, nil
	}
	services, err := e.decodeAll(ctx, tx, stored)
	if err != nil {
		return nil, err
	}
	var implicit []resource.Ref
	for i, service := range services {
		if app, ok := service.(*spec.Service); ok && fleetmesh.UsesDefaultBridge(app) {
			implicit = append(implicit, refs[i])
		}
	}
	return implicit, nil
}

func (e *Engine) meshNotes(ctx context.Context, plan *Plan, items []item, notes []Note) ([]Note, error) {
	byRef := map[resource.Ref]*item{}
	for i := range items {
		it := &items[i]
		if meshPlacement(it.ref) {
			byRef[it.ref] = it
		}
	}
	if len(byRef) == 0 {
		return notes, nil
	}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		org, err := tx.Organization(ctx)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		row, err := tx.GetResource(ctx, string(fleetmesh.Kind), org.ID, fleetmesh.Name)
		if errors.Is(err, store.ErrNotFound) || err == nil && row.Spec == nil {
			return nil
		}
		if err != nil {
			return err
		}
		var config spec.FleetMesh
		if err := proto.Unmarshal(row.Spec, &config); err != nil {
			return err
		}
		overlay, pool, err := mesh.Ranges(config.GetOverlay(), config.GetContainerPool())
		if err != nil {
			return err
		}
		for _, server := range plan.Servers {
			if server.Removed || !slices.ContainsFunc(config.GetMembers(), func(m *spec.FleetMeshMember) bool {
				return m.GetServerId() == server.Server
			}) {
				continue
			}
			for i := range server.Steps {
				step := &server.Steps[i]
				it := byRef[step.Ref]
				if it == nil || (step.Action != resource.ActionCreate && step.Action != resource.ActionReplace && step.Action != resource.ActionUpdate) {
					continue
				}
				switch wanted := it.desiredOn(server.Server).(type) {
				case *spec.Service:
					if step.Action != resource.ActionUpdate && fleetmesh.UsesDefaultBridge(wanted) {
						notes = append(notes, Note{Reason: "mesh_default_bridge", Ref: step.Ref, Message: fmt.Sprintf(
							"%s will use its environment bridge on %s. Check any dependency on Docker's default bridge", step.Ref.Name, server.Name)})
					}
				case *spec.Network:
					subnets := []string{wanted.GetSubnet()}
					for _, p := range wanted.GetIpam().GetPools() {
						subnets = append(subnets, p.GetSubnet())
					}
					for _, subnet := range subnets {
						if p, err := netip.ParsePrefix(subnet); err == nil && (overlay.Overlaps(p) || pool.Overlaps(p)) {
							return fault.New(ErrInvalid, "network %s on %s overlaps a fleet mesh range. Choose a subnet outside %s and %s", step.Ref.Name, server.Name, overlay, pool)
						}
					}
				}
			}
			released, err := meshWithdrawals(ctx, tx, server, items, byRef)
			if err != nil {
				return err
			}
			notes = append(notes, released...)
		}
		return nil
	})
	return notes, err
}

// meshWithdrawals describes a scope only when the change takes its last
// placement off the server.
func meshWithdrawals(ctx context.Context, tx *store.Tx, server ServerPlan, items []item, byRef map[resource.Ref]*item) ([]Note, error) {
	var leaving []string
	for i := range items {
		it := &items[i]
		if byRef[it.ref] != nil && it.currentOn(server.Server) != nil && it.desiredOn(server.Server) == nil && !slices.Contains(leaving, it.ref.Scope) {
			leaving = append(leaving, it.ref.Scope)
		}
	}
	if len(leaving) == 0 {
		return nil, nil
	}
	placed, err := tx.ListPlaced(ctx, server.Server)
	if err != nil {
		return nil, err
	}
	stays := map[string]bool{}
	for i := range items {
		it := &items[i]
		if byRef[it.ref] != nil && it.desiredOn(server.Server) != nil {
			stays[it.ref.Scope] = true
		}
	}
	for i := range placed {
		r := &placed[i]
		ref := resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}
		if meshPlacement(ref) && byRef[ref] == nil {
			stays[r.Scope] = true
		}
	}
	var notes []Note
	for _, env := range leaving {
		if stays[env] {
			continue
		}
		row, err := tx.GetResourceByID(ctx, env)
		if err != nil {
			return nil, err
		}
		notes = append(notes, Note{Reason: "mesh_withdraw_subnets", Message: fmt.Sprintf(
			"%s's mesh subnets on %s will be withdrawn. They can be reused after the bridges are gone and the other servers confirm the new policy", row.Name, server.Name)})
	}
	return notes, nil
}

func meshPlacement(ref resource.Ref) bool {
	if ref.Kind != "service" && ref.Kind != "network" && ref.Kind != "database.replica" {
		return false
	}
	_, err := id.Parse(id.Environment, ref.Scope)
	return err == nil
}

// SetMeshPathCheck binds live probe validation to the revision commit boundary.
func (e *Engine) SetMeshPathCheck(check func(*spec.FleetMesh, *spec.FleetMesh, bool) error) {
	e.meshPathCheck = check
}

// ApplyMeasuredMeshPaths records and commits an automatic path-only change
// together, so a restart cannot leave a draft behind.
func (e *Engine) ApplyMeasuredMeshPaths(ctx context.Context, ref resource.Ref, base int, next *spec.FleetMesh, notes []Note) error {
	if ref.Kind != fleetmesh.Kind || base <= 0 || !next.GetReviewedPaths() {
		return fault.New(ErrInvalid, "automatic private network changes require an applied mesh and reviewed destinations")
	}
	c := store.Change{
		ID: id.New(id.Change), Summary: "Select measured private network paths", Actor: SystemActor,
		State: store.ChangePlanned, CreatedAt: e.now(), ProposedVia: ViaAutomatic,
	}
	if !e.enter() {
		return stopping(c.ID)
	}
	defer e.exit()
	items, err := e.items(ctx, []Edit{{Ref: ref, Base: base, Spec: next}}, false)
	if err != nil {
		return err
	}
	before, _ := items[0].current.(*spec.FleetMesh)
	if !before.GetReviewedPaths() || !items[0].changes() || !meshPathsOnly(before, items[0].spec) || !approvedMeshDestinations(before, next) {
		return fault.New(ErrInvalid, "automatic private network changes may only select paths within the applied mesh")
	}
	e.own(c.ID)
	if err := e.claim(c.ID, "", items, false); err != nil {
		e.letGo(ctx, c.ID)
		return err
	}
	r, err := e.commitOwned(ctx, c, nil, items, By{Actor: SystemActor, Via: ViaAutomatic}, &newChangePlan{notes: notes})
	if err != nil {
		e.letGo(ctx, c.ID)
		return err
	}
	return e.run(context.WithoutCancel(ctx), r)
}

func (e *Engine) checkMeshPaths(items []item, reviewed bool) error {
	if e.meshPathCheck == nil {
		return nil
	}
	for i := range items {
		it := &items[i]
		if next, ok := it.spec.(*spec.FleetMesh); ok {
			before, _ := it.current.(*spec.FleetMesh)
			if legacyMeshDraft(before, next) {
				return StaleMeshDraft()
			}
			if err := e.meshPathCheck(before, next, reviewed); err != nil {
				return err
			}
		}
	}
	return nil
}

// StaleMeshDraft is the refusal shared by the public apply gate and the revision boundary.
func StaleMeshDraft() error {
	return fault.New(ErrStale, "this private network draft is out of date and cannot be applied. Review a new private network plan")
}

func legacyMeshDraft(before, after *spec.FleetMesh) bool {
	return !after.GetReviewedPaths() && len(after.GetMembers()) > 0 &&
		(before.GetReviewedPaths() || !slices.EqualFunc(before.GetMembers(), after.GetMembers(), func(a, b *spec.FleetMeshMember) bool {
			return proto.Equal(a, b)
		}))
}

func (e *Engine) staleMeshDraft(ctx context.Context, tx *store.Tx, c store.Change) (bool, error) {
	if e.meshPathCheck == nil || c.State != store.ChangePlanned {
		return false, nil
	}
	for i := range c.Items {
		ci := &c.Items[i]
		if ci.Kind != string(fleetmesh.Kind) || len(ci.Spec) == 0 {
			continue
		}
		raw, err := e.open(ctx, tx, store.InChange(ci.ResourceID, ci.Kind, c.ID, i), ci.Spec)
		if err != nil {
			return false, err
		}
		var draft spec.FleetMesh
		if err := proto.Unmarshal(raw, &draft); err != nil {
			return false, err
		}
		if draft.GetReviewedPaths() || len(draft.GetMembers()) == 0 {
			continue
		}
		it, err := e.load(ctx, tx, resource.Ref{Kind: fleetmesh.Kind, Scope: ci.Scope, Name: ci.Name})
		if err != nil {
			return false, err
		}
		current, _ := it.current.(*spec.FleetMesh)
		return it.base != ci.BaseRevision || legacyMeshDraft(current, &draft), nil
	}
	return false, nil
}

func meshPathsOnly(before, after proto.Message) bool {
	a, aok := before.(*spec.FleetMesh)
	b, bok := after.(*spec.FleetMesh)
	if !aok || !bok || a == nil || b == nil {
		return false
	}
	x, y := proto.CloneOf(a), proto.CloneOf(b)
	x.Paths, x.ReviewedPaths = nil, false
	y.Paths, y.ReviewedPaths = nil, false
	return proto.Equal(x, y)
}

func meshReviewedSwitch(before, after proto.Message) bool {
	live, _ := before.(*spec.FleetMesh)
	next, _ := after.(*spec.FleetMesh)
	for _, current := range live.GetPaths() {
		selected := mesh.ReviewedPath(next, current.GetFirstServer(), current.GetSecondServer())
		if selected.GetPrevious() == nil {
			continue
		}
		if selected.GetKind() != current.GetKind() || selected.GetFirstEndpoint() != current.GetFirstEndpoint() ||
			selected.GetSecondEndpoint() != current.GetSecondEndpoint() || selected.GetRelayEndpoint() != current.GetRelayEndpoint() {
			return true
		}
	}
	return false
}

// The automatic actor can use only destinations from the applied review.
// Keep prior selections valid even when a newer review replaced their inputs.
func approvedMeshDestinations(before, after *spec.FleetMesh) bool {
	type pair struct{ first, second string }
	var relay *spec.FleetMeshMember
	for _, member := range before.GetMembers() {
		if member.GetServerId() == before.GetRelayServer() {
			relay = member
			break
		}
	}
	prior := make(map[pair]*spec.FleetMeshPath, len(before.GetPaths()))
	for _, path := range before.GetPaths() {
		prior[pair{path.GetFirstServer(), path.GetSecondServer()}] = path
	}
	for _, path := range after.GetPaths() {
		key := pair{path.GetFirstServer(), path.GetSecondServer()}
		old := prior[key]
		delete(prior, key)
		if proto.Equal(old, path) {
			continue
		}
		if recordedTrialRejection(old, path) {
			continue // The live checker requires the exact rejected candidate and deadline.
		}
		if prev := path.GetPrevious(); prev != nil {
			if old == nil {
				return false
			}
			selected := proto.CloneOf(old)
			selected.Previous, selected.LastGood, selected.SwitchedUnix, selected.SwitchReason, selected.SwitchBackoff = nil, nil, 0, "", 0
			selected.Rejected, selected.RetryAfterUnix, selected.TrialRetrySeconds = nil, 0, 0
			selected.PreviousRelayIdentity, selected.RejectedTrials = nil, nil
			if !proto.Equal(prev, selected) || prev.GetKind() == mesh.PathRelay && !bytes.Equal(path.GetPreviousRelayIdentity(), mesh.RelayIdentity(relay)) || path.GetLastGood() != nil &&
				!proto.Equal(path.GetLastGood(), selected) && !proto.Equal(path.GetLastGood(), old.GetLastGood()) {
				return false
			}
			if rejected := path.GetRejected(); rejected != nil {
				retained := proto.Equal(rejected, old.GetRejected()) && path.GetRetryAfterUnix() == old.GetRetryAfterUnix() && path.GetTrialRetrySeconds() == old.GetTrialRetrySeconds()
				newFailure := proto.Equal(rejected, selected) && path.GetRetryAfterUnix() > path.GetSwitchedUnix() && path.GetTrialRetrySeconds() == 0
				if !retained && !newFailure {
					return false
				}
			} else if path.GetRetryAfterUnix() != 0 || path.GetTrialRetrySeconds() != 0 {
				return false
			}
		} else if old != nil || path.GetLastGood() != nil || path.GetRejected() != nil || path.GetRetryAfterUnix() != 0 || path.GetTrialRetrySeconds() != 0 {
			return false
		}
		selection := proto.CloneOf(path)
		selection.Previous, selection.LastGood, selection.SwitchedUnix, selection.SwitchReason, selection.SwitchBackoff = nil, nil, 0, "", 0
		selection.Rejected, selection.RetryAfterUnix, selection.TrialRetrySeconds = nil, 0, 0
		selection.PreviousRelayIdentity, selection.RejectedTrials = nil, nil
		if path.GetPrevious() != nil &&
			(path.GetSwitchReason() == mesh.PathFailed || path.GetSwitchReason() == mesh.PathRelayMoved || path.GetSwitchReason() == mesh.PathRestored) &&
			proto.Equal(selection, mesh.PreviousPath(old, relay)) {
			continue // The live verifier bounds the exact previously authorized selection.
		}
		kind := path.GetKind()
		if kind == mesh.PathRelay && (kind != old.GetKind() || path.GetRelayEndpoint() != old.GetRelayEndpoint()) &&
			!mesh.PathDestinationApproved(before, before.GetRelayServer(), kind, path.GetRelayEndpoint()) {
			return false
		}
		for _, server := range []string{key.first, key.second} {
			endpoint := mesh.PathEndpoint(path, server)
			if endpoint != "" && (kind != old.GetKind() || endpoint != mesh.PathEndpoint(old, server)) &&
				!mesh.PathDestinationApproved(before, server, kind, endpoint) {
				return false
			}
		}
	}
	return len(prior) == 0
}

func recordedTrialRejection(old, next *spec.FleetMeshPath) bool {
	delay := next.GetTrialRetrySeconds()
	if old == nil || delay < 600 || delay > 86400 || next.GetRejected() == nil || next.GetRetryAfterUnix() <= 0 {
		return false
	}
	base := proto.CloneOf(next)
	base.Rejected, base.RetryAfterUnix, base.TrialRetrySeconds = old.GetRejected(), old.GetRetryAfterUnix(), old.GetTrialRetrySeconds()
	base.RejectedTrials = old.GetRejectedTrials()
	return proto.Equal(base, old)
}
