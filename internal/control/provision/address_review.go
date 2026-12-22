// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (m *Manager) candidates(ctx context.Context, p Addresses, a store.CloudAsset) ([]*api.CloudCandidate, error) {
	list, err := p.Addresses(ctx)
	if err != nil {
		return nil, err
	}
	entries, err := m.entries(ctx)
	if err != nil {
		return nil, err
	}
	var out []*api.CloudCandidate
	for _, ip := range list {
		if ip.Region != a.Location || recordedIP(entries, a.Account, ip.IP) != nil {
			continue
		}
		holder, err := m.serverFor(ctx, a, ip.Droplet)
		if errors.Is(err, errHolder) || holder != "" && holder != a.Configured {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, &api.CloudCandidate{Id: ip.IP, Ipv4: ip.IP, Holder: holder})
	}
	return out, nil
}

func (m *Manager) unclaimedIP(ctx context.Context, account, ip string) error {
	return m.DB.View(ctx, func(tx *store.Tx) error { return unclaimedIPIn(ctx, tx, account, ip) })
}

func unclaimedIPIn(ctx context.Context, tx *store.Tx, account, ip string) error {
	all, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	if a := recordedIP(all, account, ip); a != nil {
		return fault.New(revision.ErrStale, "%s is already recorded for %s. Review that receipt first", ip, a.Name)
	}
	return nil
}

// Released addresses are deliberately kept. A subsequent lost create cannot
// make one of them a deletion candidate, even though its claim was cleared.
func recordedIP(all []store.CloudAsset, account, ip string) *store.CloudAsset {
	for i := range all {
		a := &all[i]
		if a.Provider == DigitalOcean && a.Account == account && (a.ProviderClaim == ip || a.ProviderKey == ip && !a.EntryClosed()) {
			return a
		}
	}
	return nil
}

func candidateIDs(list []*api.CloudCandidate) []string {
	var ids []string
	for _, c := range list {
		ids = append(ids, c.GetId())
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (m *Manager) planLostAddress(ctx context.Context, row store.Resource, a store.CloudAsset, deletes []string, by revision.By) (*revision.Plan, error) {
	if a.State != stateUnsure || a.ProviderKey != "" {
		return nil, revision.ErrStale
	}
	_, _, p, err := m.addressClient(ctx, a.Account)
	if err != nil {
		return nil, err
	}
	list, err := m.candidates(ctx, p, a)
	if err != nil {
		return nil, err
	}
	shown := candidateIDs(list)
	ref := resource.Ref{Kind: cloud.EntryKind, Scope: row.Scope, Name: row.Name}
	var notes []revision.Note
	for _, ip := range deletes {
		if !slices.Contains(shown, ip) {
			return nil, fault.New(revision.ErrInvalid, "choose an address from this receipt's candidates")
		}
		if err := m.unclaimedIP(ctx, a.Account, ip); err != nil {
			return nil, err
		}
		notes = append(notes, revision.Note{Ref: ref, Message: "Unassign and delete " + ip + " at DigitalOcean. Check that it is the address you mean."})
	}
	for _, ip := range shown {
		if !slices.Contains(deletes, ip) {
			notes = append(notes, revision.Note{Ref: ref, Message: ip + " stays at DigitalOcean. It's billed $5.00 a month while it isn't assigned to a Droplet."})
		}
	}
	if len(shown) == 0 {
		notes = append(notes, revision.Note{Ref: ref, Message: "No address was found. An address that appears later stays at DigitalOcean and can still be billed."})
	}
	return m.Engine.Propose(ctx, revision.Proposal{Actor: by.Actor, Via: by.Via, Summary: "Resolve the reserved IP create for " + a.Name, Edits: []revision.Edit{{Ref: ref, Base: row.Revision}}, Notes: notes, CloudResolve: &revision.CloudResolve{Entry: true, Receipt: a.ResourceID, Version: a.Version, Shown: shown, Delete: union(deletes)}})
}

// A missing or disputed address can be released without a provider write.
// A locked address or a failed read must wait for a fresh observation.
func (m *Manager) removalHolder(ctx context.Context, p Addresses, a store.CloudAsset) (string, bool, error) {
	_, holder, err := m.readAddress(ctx, p, a)
	if err == nil {
		err = m.uncontested(ctx, a)
	}
	if errors.Is(err, ErrMissing) || errors.Is(err, errHolder) {
		return "", true, nil
	}
	return holder, false, err
}

func (m *Manager) checkAddressReview(ctx context.Context, r revision.CloudResolve) (func(*store.Tx) error, error) {
	a, err := m.asset(ctx, r.Receipt)
	if err != nil || a.Kind != string(cloud.EntryKind) || a.Provider != DigitalOcean || a.Version != r.Version || store.HistoricalEntry(a.State) {
		return nil, revision.ErrStale
	}
	_, _, p, err := m.addressClient(ctx, a.Account)
	if err != nil {
		return nil, err
	}
	if r.RemoveAddress || r.AcceptHolder != "" {
		holder, releaseOnly, err := m.removalHolder(ctx, p, a)
		if err != nil || releaseOnly != r.ReleaseOnly || releaseOnly && !r.KeepAddress {
			return nil, fault.New(revision.ErrStale, "Dockwell can't verify %s. Keep it at DigitalOcean instead", a.ProviderKey)
		}
		if r.AcceptHolder != "" {
			if a.State != stateReview || holder != r.AcceptHolder || !m.acceptable(ctx, a, holder) {
				return nil, fault.New(revision.ErrStale, "the reserved IP holder changed or is no longer eligible. Review a new plan")
			}
		} else if holder != r.ObservedHolder || holder != "" && holder != a.Configured && a.State != stateReview {
			return nil, fault.New(revision.ErrStale, "the reserved IP moved. Review its holder or keep it at DigitalOcean")
		}
	} else {
		if a.State != stateUnsure || a.ProviderKey != "" {
			return nil, revision.ErrStale
		}
		found, err := m.candidates(ctx, p, a)
		if err != nil {
			return nil, err
		}
		if !slices.Equal(candidateIDs(found), r.Shown) {
			return nil, revision.ErrStale
		}
	}
	return func(tx *store.Tx) error {
		current, err := tx.CloudAsset(ctx, r.Receipt)
		if err != nil || current.Version != r.Version || current.ChangeID != a.ChangeID {
			return revision.ErrStale
		}
		switch {
		case r.AcceptHolder != "":
			a.Configured, a.State, a.FailedAt = r.AcceptHolder, stateReady, time.Time{}
		case r.RemoveAddress:
			// Pin the holder the admin just reviewed for removal. This is
			// the last actual read, never an assignment destination.
			if !r.ReleaseOnly {
				a.Configured = r.ObservedHolder
			}
		default:
			for _, ip := range r.Delete {
				if !slices.Contains(r.Shown, ip) {
					return revision.ErrStale
				}
				if err := unclaimedIPIn(ctx, tx, a.Account, ip); err != nil {
					return err
				}
			}
			if err := tx.DeleteSetting(ctx, "cloud.entry.candidates."+a.Marker); err != nil {
				return err
			}
			if len(r.Delete) == 0 {
				a.State, a.Configured = stateReleased, ""
				return tx.ArchiveEntry(ctx, a)
			}
			a.State, a.PendingDelete = stateDeleting, strings.Join(r.Delete, ",")
		}
		return tx.PutCloudAsset(ctx, a)
	}, nil
}

func (m *Manager) deleteCandidates(ctx context.Context, p Addresses, a store.CloudAsset) error {
	if a.State != stateDeleting && a.State != stateConfirming || a.ProviderKey != "" {
		return revision.ErrStale
	}
	pending := ids(a.PendingDelete)
	for len(pending) > 0 {
		if err := m.vacateIP(ctx, p, &a, pending[0], true, false); err != nil {
			if a.FailedAt.IsZero() {
				a.FailedAt = time.Now()
				_ = m.saveAddress(context.WithoutCancel(ctx), &a)
			}
			return errors.Join(err, revision.ErrCloudCleanup)
		}
		a.State = stateDeleting
		pending = pending[1:]
		a.PendingDelete = strings.Join(pending, ",")
		if len(pending) > 0 {
			if err := m.saveAddress(ctx, &a); err != nil {
				return err
			}
		}
	}
	a.State, a.Configured = stateClosed, ""
	return m.DB.Update(ctx, func(tx *store.Tx) error { return tx.ArchiveEntry(ctx, a) })
}

func (m *Manager) searchAddresses(ctx context.Context, now time.Time) {
	rows, err := m.entries(ctx)
	if err != nil {
		return
	}
	for i := range rows {
		a := rows[i]
		if a.Provider != DigitalOcean {
			continue
		}
		if a.State == stateCreating && !a.AttemptedAt.IsZero() && now.Sub(a.AttemptedAt) > operationTimeout {
			a.State = stateUnsure
			if a.ProviderKey != "" {
				a.State, a.FailedAt = stateCleanup, now
			}
			if m.saveAddress(ctx, &a) != nil {
				continue
			}
		}
		if a.State != stateDeleting && a.State != stateConfirming && !a.EntryRetired() && (a.State != stateUnsure || now.Sub(a.AttemptedAt) > searchFor) {
			continue
		}
		_, _, p, err := m.addressClient(ctx, a.Account)
		if err != nil {
			continue
		}
		switch {
		case a.EntryRetired():
			if a.Account == "" || a.ProviderKey == "" {
				continue
			}
			if _, err := p.Address(ctx, a.ProviderKey); errors.Is(err, ErrMissing) {
				a.State, a.ProviderClaim, a.Configured = stateClosed, "", ""
				m.putIf(ctx, a)
			}
		case a.State == stateDeleting || a.State == stateConfirming && a.ProviderKey == "":
			claim := make(chan struct{})
			if _, busy := m.entryOperations.LoadOrStore(a.ResourceID, claim); busy {
				continue
			}
			if m.heldAfterRestore(ctx, a) == nil {
				if err := m.deleteCandidates(ctx, p, a); err != nil {
					m.log().WarnContext(ctx, "could not delete the reviewed reserved IP", "domain", a.Name, "error", err)
				}
			}
			m.entryOperations.Delete(a.ResourceID)
			close(claim)
		case a.State == stateUnsure:
			found, err := m.candidates(ctx, p, a)
			if err != nil {
				continue
			}
			// A quarantined list is only evidence for review. PendingDelete is
			// populated exclusively by an approved resolution.
			if err := m.rememberCandidates(ctx, a, candidateIDs(found)); err != nil {
				m.log().WarnContext(ctx, "could not record reserved IP candidates", "domain", a.Name, "error", err)
			}
		}
	}
}

func (m *Manager) rememberCandidates(ctx context.Context, a store.CloudAsset, list []string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		current, err := tx.CloudAsset(ctx, a.ResourceID)
		if err != nil || current.ChangeID != a.ChangeID || current.Version != a.Version {
			return revision.ErrStale
		}
		return tx.PutSetting(ctx, "cloud.entry.candidates."+a.Marker, []byte(strings.Join(list, ",")))
	})
}

func (m *Manager) reviewAddresses(ctx context.Context, out *api.ListCloudReviewResponse) error {
	rows, err := m.entries(ctx)
	if err != nil {
		return err
	}
	for i := range rows {
		a := rows[i]
		if a.Provider != DigitalOcean || a.EntryClosed() || store.HistoricalEntry(a.State) && !a.EntryRetired() {
			continue
		}
		if !store.HistoricalEntry(a.State) {
			e := &api.CloudTrafficEntry{Provider: DigitalOcean, Name: a.Name, Location: a.Location, FloatingIp: true, Holder: a.Configured, NeedsReview: a.State == stateReview, CleanupNeeded: a.State == stateCleanup, RemovalPending: a.State == stateDraining}
			if a.ProviderKey != "" {
				e.Addresses = []string{a.ProviderKey}
			}
			if s, err := m.entrySpec(ctx, a.ResourceID); err == nil {
				e.Pool = s.GetPool()
			}
			out.Entries = append(out.Entries, e)
		}
		item := &api.UnresolvedCloudCreate{Provider: DigitalOcean, Name: a.Name, Domain: a.Name, Receipt: a.ResourceID, AttemptedAt: timestamppb.New(a.AttemptedAt), Deleting: ids(a.PendingDelete)}
		switch {
		case a.EntryRetired():
			item.Failure = "Retired at DigitalOcean. Check whether " + a.ProviderKey + " is still billed."
		case a.State == stateCleanup:
			item.Failure = "Review deletion of " + a.ProviderKey + " at DigitalOcean."
		case a.State == stateReview:
			item.Failure = "Review " + a.ProviderKey + " in Traffic path."
		case a.State == stateDeleting || a.State == stateConfirming:
			if a.ProviderKey != "" {
				item.Deleting = []string{a.ProviderKey}
			}
			item.Failure = "DigitalOcean hasn't confirmed deletion."
		case a.State == stateUnsure:
			_, _, p, err := m.addressClient(ctx, a.Account)
			if err == nil {
				item.Candidates, err = m.candidates(ctx, p, a)
			}
			if err != nil {
				item.Failure = "DigitalOcean couldn't be read. Check the account before reviewing."
				_ = m.DB.View(ctx, func(tx *store.Tx) error {
					b, err := tx.GetSetting(ctx, "cloud.entry.candidates."+a.Marker)
					for _, ip := range ids(string(b)) {
						item.Candidates = append(item.Candidates, &api.CloudCandidate{Id: ip, Ipv4: ip})
					}
					return err
				})
			}
		default:
			continue
		}
		out.Unresolved = append(out.Unresolved, item)
	}
	return nil
}

func entryDisconnect(a store.CloudAsset) error {
	return fmt.Errorf("%s's reserved IP at DigitalOcean is still managed. Remove the entry, or keep the address and stop managing it, then disconnect", a.Name)
}
