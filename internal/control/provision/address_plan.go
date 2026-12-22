// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	stateReview     = "review"
	stateConfirming = "confirming"
	stateReleased   = "released"
	// DigitalOcean Reserved IPs, Pricing, verified 2026-12-10 (ADR 0148).
	reservedIPPrice = "DigitalOcean lists a reserved IP as free while it's assigned to a Droplet, and $5.00 a month while it isn't. It's billed until Dockwell deletes it."
	addressRisk     = "DigitalOcean gives a reserved IP no name or tag. If it's deleted outside Dockwell and the same address is reserved again in this account, Dockwell can't tell them apart."
	addressNote     = "IPv4 visitors reach one server through the reserved IP. IPv6 visitors keep their direct records. Moving it to another server can interrupt IPv4 connections."
)

func (m *Manager) addressClient(ctx context.Context, account string) (store.Resource, string, Addresses, error) {
	row, project, err := m.projectAt(ctx, DigitalOcean, true)
	if err != nil {
		return row, "", nil, err
	}
	binding := project.GetAccountId()
	if binding == "" || account != "" && binding != account {
		return row, "", nil, errors.New("the DigitalOcean account changed")
	}
	p, ok := m.serversFor(DigitalOcean, project.GetApiToken()).(Addresses)
	if !ok {
		return row, "", nil, errors.New("reserved IPs are unavailable")
	}
	return row, binding, p, nil
}

func (m *Manager) addressTargets(ctx context.Context, a store.CloudAsset, pool string, proof bool) ([]Target, error) {
	routes, ok := m.EntryRoutes.(interface {
		AddressTargets(context.Context, string, string, string, string, bool) ([]Target, error)
	})
	if !ok {
		return nil, errors.New("reserved IP targets are unavailable")
	}
	return routes.AddressTargets(ctx, a.Name, pool, a.Location, a.Account, proof)
}

func (m *Manager) entries(ctx context.Context) ([]store.CloudAsset, error) {
	var rows []store.CloudAsset
	err := m.DB.View(ctx, func(tx *store.Tx) (err error) { rows, err = tx.CloudAssets(ctx, string(cloud.EntryKind)); return err })
	return rows, err
}

func checkRegion(ctx context.Context, tx *store.Tx, a store.CloudAsset) error {
	rows, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	for i := range rows {
		b := &rows[i]
		if store.HistoricalEntry(b.State) {
			continue
		}
		if b.Name == a.Name {
			return fault.New(revision.ErrInvalid, "%s already has an entry. Review its removal first", a.Name)
		}
		if b.Provider == DigitalOcean && b.Account == a.Account && b.Location == a.Location {
			return fault.New(revision.ErrInvalid, "This DigitalOcean account already has a reserved IP entry in %s, for %s. Dockwell runs one per account and region, so %s can't have another there. Choose another region, or remove that entry first", a.Location, b.Name, a.Name)
		}
	}
	return nil
}

func (m *Manager) planAddress(ctx context.Context, r *api.PlanFleetEntryRequest, ref resource.Ref, by revision.By) (*revision.Plan, error) {
	if r.GetKeepAddress() && !r.GetRemove() || r.GetAcceptHolder() != "" && r.GetRemove() {
		return nil, fault.New(revision.ErrInvalid, "choose one reserved IP action")
	}
	if r.GetRemove() || r.GetAcceptHolder() != "" {
		row, a, err := m.namedAsset(ctx, cloud.EntryKind, ref.Name)
		if err != nil || a.Provider != DigitalOcean || a.State == stateUnsure || a.State == stateDeleting || a.State == stateConfirming || a.State == stateCreating {
			return nil, fault.New(revision.ErrInvalid, "review the reserved IP on the Servers page first")
		}
		edit := revision.Edit{Ref: ref, Base: row.Revision}
		review := &revision.CloudResolve{Entry: true, Receipt: a.ResourceID, Version: a.Version, KeepAddress: r.GetKeepAddress(), RemoveAddress: r.GetRemove(), AcceptHolder: r.GetAcceptHolder()}
		summary := "Use servers' own records for " + a.Name
		reason := "reserved_ip_delete"
		words := "Restore healthy direct records, wait 60 s for cached lookups, then unassign and delete " + a.ProviderKey + " at DigitalOcean."
		if review.RemoveAddress {
			_, _, client, err := m.addressClient(ctx, a.Account)
			if err != nil {
				return nil, err
			}
			holder, releaseOnly, err := m.removalHolder(ctx, client, a)
			if err != nil {
				return nil, fault.New(revision.ErrInvalid, "Dockwell can't read %s at DigitalOcean. Check again before removing it", a.ProviderKey)
			}
			if releaseOnly && !review.KeepAddress {
				return nil, fault.New(revision.ErrInvalid, "Dockwell can't verify %s. Keep it at DigitalOcean instead", a.ProviderKey)
			}
			review.ObservedHolder, review.ReleaseOnly = holder, releaseOnly
		}
		if review.KeepAddress {
			reason = "reserved_ip_keep"
			words = fmt.Sprintf("Restore healthy direct records and wait 60 s. Unassign %s and keep it at DigitalOcean. DigitalOcean lists $5.00 a month while unassigned.", a.ProviderKey)
			if review.ReleaseOnly {
				reason = "reserved_ip_release"
				words = fmt.Sprintf("Stop managing %s without changing it at DigitalOcean. DigitalOcean lists $5.00 a month while unassigned.", a.ProviderKey)
			}
		}
		if review.AcceptHolder != "" {
			s := &spec.FleetEntry{}
			if row.Spec == nil || proto.Unmarshal(row.Spec, s) != nil {
				return nil, fault.New(revision.ErrInvalid, "the entry is being removed")
			}
			edit.Spec = s
			summary = "Keep " + a.ProviderKey + " on " + review.AcceptHolder
			reason = "reserved_ip_risk"
			words = addressRisk
		}
		if _, err := m.checkAddressReview(ctx, *review); err != nil {
			return nil, err
		}
		return m.Engine.Propose(ctx, revision.Proposal{Actor: by.Actor, Via: by.Via, Summary: summary, Edits: []revision.Edit{edit}, Notes: []revision.Note{{Ref: ref, Reason: reason, Names: []string{a.ProviderKey}, Message: words}}, CloudResolve: review})
	}
	if !r.GetFloatingIp() || r.GetLoadBalancerType() != "" {
		return nil, fault.New(revision.ErrInvalid, "Only Hetzner load balancers can be a fleet entry. Use a reserved IP at DigitalOcean, or keep %s's servers' own records", ref.Name)
	}
	row, account, p, err := m.addressClient(ctx, "")
	if err != nil {
		return nil, fault.New(revision.ErrInvalid, "connect DigitalOcean in Integrations first")
	}
	a := store.CloudAsset{Provider: DigitalOcean, Account: account, Name: ref.Name, Location: r.GetLocation()}
	if err := m.DB.View(ctx, func(tx *store.Tx) error { return checkRegion(ctx, tx, a) }); err != nil {
		return nil, err
	}
	if err := m.EntryRoutes.CheckDNS(ctx, a.Name); err != nil {
		return nil, fault.New(revision.ErrInvalid, "%w", err)
	}
	if _, err := m.firstHolder(ctx, p, a, r.GetPool()); err != nil {
		return nil, err
	}
	s := &spec.FleetEntry{
		Provider: DigitalOcean, Location: a.Location, Pool: r.GetPool(), FloatingIp: true, Cost: reservedIPPrice,
		ConnectionRevision: int32(row.Revision), //nolint:gosec // the revision fits the public API
	}
	return m.propose(ctx, by, "Add a reserved IP at DigitalOcean for "+a.Name, revision.Edit{Ref: ref, MustCreate: true, Spec: s}, revision.Note{Ref: ref, Reason: "reserved_ip_price", Message: reservedIPPrice}, revision.Note{Ref: ref, Reason: "reserved_ip_risk", Message: addressRisk}, revision.Note{Ref: ref, Reason: "reserved_ip_traffic", Message: addressNote})
}

func (m *Manager) firstHolder(ctx context.Context, p Addresses, a store.CloudAsset, pool string) (Target, error) {
	targets, err := m.addressTargets(ctx, a, pool, true)
	if err != nil {
		return Target{}, err
	}
	if len(targets) < 2 {
		return Target{}, fault.New(revision.ErrInvalid, "choose a DigitalOcean region and pool with two eligible servers")
	}
	room, err := p.Room(ctx, a.Location)
	if err != nil {
		return Target{}, fault.New(revision.ErrInvalid, "Dockwell can't check room for a reserved IP at DigitalOcean. Check reserved_ip:read and byoip_prefix:read")
	}
	if t := replacement(targets, room, "", time.Now()); t.ServerID != "" {
		return t, nil
	}
	return Target{}, fault.New(revision.ErrInvalid, "no proven server in %s has room for a reserved IP", a.Location)
}

// CheckEntryCommit repeats the reads before committing. Write transactions
// serialize the count and the new receipt, including across control processes.
func (m *Manager) CheckEntryCommit(ctx context.Context, c store.Change, edit revision.CloudEdit) (func(*store.Tx) error, error) {
	s := edit.After.(*spec.FleetEntry)
	row, account, p, err := m.addressClient(ctx, "")
	if err != nil {
		return nil, err
	}
	if row.Revision != int(s.GetConnectionRevision()) {
		return nil, revision.ErrStale
	}
	a := m.newAsset(c, edit, s.GetLocation())
	a.Provider, a.Account = DigitalOcean, account
	if err := m.EntryRoutes.CheckDNS(ctx, a.Name); err != nil {
		return nil, err
	}
	if _, err := m.firstHolder(ctx, p, a, s.GetPool()); err != nil {
		return nil, err
	}
	return func(tx *store.Tx) error {
		cur, err := tx.GetResourceByID(ctx, row.ID)
		if err != nil || cur.Revision != row.Revision {
			return revision.ErrStale
		}
		if err := checkRegion(ctx, tx, a); err != nil {
			return fault.New(revision.ErrStale, "%w", err)
		}
		if held, err := tx.DNSWorkHeld(ctx); err != nil {
			return err
		} else if held {
			return store.ErrDNSHeld
		}
		return tx.PutCloudAsset(ctx, a)
	}, nil
}

func (m *Manager) addressSteps(ctx context.Context, change string, edit revision.CloudEdit) ([]resource.Step, error) {
	step := providerSteps(DigitalOcean, edit)
	if edit.RemovedServer != "" {
		return []resource.Step{step(resource.ActionUpdate, resource.ProviderDetachEntryTarget, "Take the server out of the reserved IP entry")}, nil
	}
	if r := edit.Resolve; r != nil && r.Entry {
		if r.AcceptHolder != "" {
			return []resource.Step{step(resource.ActionUpdate, resource.ProviderDetachEntryTarget, "Keep the reserved IP on "+r.AcceptHolder)}, nil
		}
		if r.RemoveAddress {
			moving, _, err := m.entryMoveAndManualState(ctx, edit.Ref.Name)
			if err != nil {
				return nil, err
			}
			if moving {
				return nil, fault.New(revision.ErrInvalid, "finish or cancel the DNS move first")
			}
			to := "Restore direct DNS and delete the reserved IP"
			if r.KeepAddress {
				to = "Restore direct DNS and keep the reserved IP at DigitalOcean"
			}
			return []resource.Step{step(resource.ActionDelete, resource.ProviderDeleteEntry, to)}, nil
		}
		s := step(resource.ActionDelete, resource.ProviderResolveCreate, "Resolve the reserved IP create at DigitalOcean")
		s.Destroys = len(r.Delete) > 0
		return []resource.Step{s}, nil
	}
	s, ok := edit.After.(*spec.FleetEntry)
	if !ok || edit.Before != nil {
		return nil, fault.New(revision.ErrInvalid, "review a reserved IP plan first")
	}
	if a, err := m.asset(ctx, edit.ID); err == nil && a.ChangeID != change {
		return nil, fault.New(revision.ErrInvalid, "review the previous reserved IP first")
	} else if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	return []resource.Step{step(resource.ActionCreate, resource.ProviderCreateEntry, s.GetLocation()+" · "+reservedIPPrice)}, nil
}

// AddressEntry reads every key afresh at both guard boundaries. Even an
// unreadable, held or unresolved receipt protects the IPv4 family.
func (m *Manager) AddressEntry(ctx context.Context, domain string) (fleetguard.Entry, bool, error) {
	row, a, err := m.namedAsset(ctx, cloud.EntryKind, domain)
	if errors.Is(err, store.ErrNotFound) || err == nil && a.Provider != DigitalOcean {
		return fleetguard.Entry{}, false, nil
	}
	if err != nil {
		return fleetguard.Entry{}, false, err
	}
	e := fleetguard.Entry{Provider: DigitalOcean, Location: a.Location, IPv4: true}
	// A failed observation still protects IPv4. Returning an error would
	// discard the provider and the family at the guard boundary.
	unknown := func() (fleetguard.Entry, bool, error) { return e, true, nil }
	s := &spec.FleetEntry{}
	if a.State != stateReady || row.Spec == nil || proto.Unmarshal(row.Spec, s) != nil || m.heldAfterRestore(ctx, a) != nil {
		return unknown()
	}
	e.Pool = s.GetPool()
	_, _, p, err := m.addressClient(ctx, a.Account)
	if err != nil {
		return unknown()
	}
	_, holder, err := m.readAddress(ctx, p, a)
	if err == nil && holder != "" && holder != a.Configured {
		err = errHolder
	}
	if err != nil {
		m.reviewObservation(ctx, a, err)
		return unknown()
	}
	e.Holder = holder
	targets, err := m.addressTargets(ctx, a, e.Pool, false)
	if err != nil {
		return unknown()
	}
	room, err := p.Room(ctx, a.Location)
	if err != nil {
		return unknown()
	}
	for _, t := range targets {
		e.Eligible = append(e.Eligible, t.ServerID)
		if room.free(t.Droplet) || t.ServerID == holder {
			e.Free = append(e.Free, t.ServerID)
		}
	}
	if holder != "" && !slices.Contains(e.Free, holder) {
		e.Free = append(e.Free, holder)
	}
	e.Known = m.stillAt(ctx, a, true) == nil
	return e, true, nil
}
