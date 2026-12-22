// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (m *Manager) runAddress(ctx context.Context, c store.Change, edit revision.CloudEdit, step resource.ProviderStep) error {
	claim := make(chan struct{})
	for {
		actual, busy := m.entryOperations.LoadOrStore(edit.ID, claim)
		if !busy {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-actual.(chan struct{}):
		}
	}
	defer func() { m.entryOperations.Delete(edit.ID); close(claim) }()
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	a, err := m.asset(ctx, edit.ID)
	if errors.Is(err, store.ErrNotFound) && step.Action != resource.ProviderCreateEntry {
		return nil
	}
	if err != nil {
		return err
	}
	if a.Provider != DigitalOcean || store.HistoricalEntry(a.State) {
		return revision.ErrStale
	}
	if step.Action == resource.ProviderDetachEntryTarget {
		if edit.RemovedServer != "" {
			return m.keepAddress(ctx, a, edit.RemovedServer, edit.Compromised, edit.AcceptedOutage)
		}
		return m.addressAlert(ctx, a, "", "")
	}
	_, _, p, err := m.addressClient(ctx, a.Account)
	if err != nil {
		return errors.Join(err, revision.ErrCloudCleanup)
	}
	switch step.Action {
	case resource.ProviderCreateEntry:
		if a.ChangeID != c.ID {
			return revision.ErrStale
		}
		if a.State == stateReady {
			return nil
		}
		if a.State != stateCreating || !a.AttemptedAt.IsZero() {
			// A restarted run must never repeat a create.
			if a.State == stateCreating {
				a.State = stateUnsure
				if a.ProviderKey != "" {
					a.State, a.FailedAt = stateCleanup, time.Now()
				}
				err = m.saveAddress(ctx, &a)
			}
			return errors.Join(err, revision.ErrCloudCleanup)
		}
		return m.createAddress(ctx, p, a, c, edit.After.(*spec.FleetEntry))
	case resource.ProviderDeleteEntry:
		return m.removeAddress(ctx, p, a, c, edit.Resolve)
	case resource.ProviderResolveCreate:
		return m.deleteCandidates(ctx, p, a)
	default:
		return revision.ErrInvalid
	}
}

// claimAddress is the first operation after a create. In particular it
// precedes following the assignment action, even if that action fails.
func (m *Manager) claimAddress(ctx context.Context, a *store.CloudAsset, ip string) error {
	a.ProviderKey = ip
	var collision *store.CloudAsset
	retired := false
	err := m.DB.Update(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
		if err != nil {
			return err
		}
		// A retirement may have moved this very receipt while the POST was
		// in flight. Preserve the late answer there without reviving the run.
		for i := range rows {
			row := &rows[i]
			if row.EntryRetired() && row.ChangeID == a.ChangeID && row.Marker == a.Marker && row.Provider == a.Provider {
				*a = *row
				a.ProviderKey = ip
				retired = true
				break
			}
		}
		for i := range rows {
			other := &rows[i]
			if other.Provider != a.Provider || other.Account != a.Account || other.ProviderClaim != ip || other.ResourceID == a.ResourceID {
				continue
			}
			collision = other
			if !retired {
				a.State = stateReview
			}
			if !retired && !store.HistoricalEntry(other.State) {
				other.State = stateReview
				if err := tx.PutCloudAsset(ctx, *other); err != nil {
					return err
				}
			}
			break
		}
		if collision == nil {
			a.ProviderClaim = ip
		}
		if ok, err := tx.PutCloudAssetIf(ctx, *a); err != nil {
			return err
		} else if !ok {
			return revision.ErrStale
		}
		return nil
	})
	if err != nil {
		return err
	}
	a.Version++
	if retired {
		return retiredError(*a)
	}
	if collision != nil {
		for _, row := range []*store.CloudAsset{a, collision} {
			if !store.HistoricalEntry(row.State) {
				_ = m.addressAlert(ctx, *row, "Needs review", ip+" is recorded on two DigitalOcean receipts.")
			}
		}
		return fmt.Errorf("another receipt already claims %s. Review the reserved IP on the Servers page: %w", ip, revision.ErrCloudCleanup)
	}
	return nil
}

func (m *Manager) createAddress(ctx context.Context, p Addresses, a store.CloudAsset, c store.Change, s *spec.FleetEntry) error {
	first, err := m.firstHolder(ctx, p, a, s.GetPool())
	if err != nil {
		return errors.Join(err, m.forgetUnsent(ctx, a))
	}
	if err := m.writable(ctx, a); err != nil {
		return errors.Join(err, m.forgetUnsent(ctx, a))
	}
	a.Configured, a.AttemptedAt = first.ServerID, time.Now().UTC()
	if err := m.saveAddress(ctx, &a); err != nil {
		return err
	}
	if !first.ProvenUntil.After(time.Now()) {
		// No request has gone out. A later attempt needs a new reviewed plan.
		return errors.Join(revision.ErrStale, m.forgetUnsent(ctx, a))
	}
	ip, action, createErr := p.CreateAddress(ctx, first.Droplet)
	persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout+10*time.Second)
	defer cancel()
	if ip == "" {
		a.State = stateUnsure
		return errors.Join(revision.ErrCloudCleanup, createErr, m.saveAddress(persist, &a))
	}
	if err := m.claimAddress(persist, &a, ip); err != nil {
		return errors.Join(err, revision.ErrCloudCleanup)
	}
	if createErr == nil {
		createErr = p.Wait(ctx, action)
	}
	_, holder, err := m.readAddress(ctx, p, a)
	if err != nil || holder != "" && holder != first.ServerID {
		a.State, a.FailedAt = stateCleanup, time.Now()
		if err == nil {
			err = errHolder
		}
		if errors.Is(err, ErrMissing) || errors.Is(err, errHolder) {
			return errors.Join(revision.ErrCloudCleanup, err, m.addressProblem(persist, a, err))
		}
		return errors.Join(revision.ErrCloudCleanup, err, m.saveAddress(persist, &a))
	}
	a.Configured = holder
	if holder == "" {
		err = errors.Join(createErr, errors.New("DigitalOcean left the reserved IP unassigned"))
	} else {
		a.IPv4 = ip
		err = m.probeAddress(ctx, a)
	}
	if err == nil {
		a.State, a.ExpiresAt = stateSwitching, time.Now().Add(operationTimeout)
		if err = m.saveAddress(ctx, &a); err == nil {
			err = m.EntryRoutes.DNS(ctx, a, true)
		}
	}
	if err == nil {
		a.State, a.ExpiresAt = stateReady, time.Time{}
		return m.finishAddress(ctx, a, c, "cloud_entry.create")
	}
	clean, stop := context.WithTimeout(context.WithoutCancel(ctx), operationTimeout)
	defer stop()
	if cleanup := m.removeAddress(clean, p, a, c, nil); cleanup != nil {
		return errors.Join(err, revision.ErrCloudCleanup, cleanup)
	}
	return fmt.Errorf("%w. Dockwell deleted the reserved IP at DigitalOcean", err)
}

func (m *Manager) forgetUnsent(ctx context.Context, a store.CloudAsset) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		current, err := tx.CloudAsset(ctx, a.ResourceID)
		if err != nil {
			return err
		}
		if current.ChangeID != a.ChangeID || current.Version != a.Version || current.State != stateCreating || current.ProviderKey != "" {
			return revision.ErrStale
		}
		return tx.DeleteCloudAsset(ctx, a.ResourceID)
	})
}

func (m *Manager) finishAddress(ctx context.Context, a store.CloudAsset, c store.Change, action string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		if store.HistoricalEntry(a.State) {
			a.Configured = ""
			if err := tx.ArchiveEntry(ctx, a); err != nil {
				return err
			}
		} else if ok, err := tx.PutCloudAssetIf(ctx, a); err != nil {
			return err
		} else if !ok {
			return revision.ErrStale
		}
		return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: time.Now(), Actor: actor(c), Surface: cmp.Or(c.AppliedVia, c.ProposedVia), Action: action, Subject: a.Name, Detail: a.ProviderKey})
	})
}

func (m *Manager) removeAddress(ctx context.Context, p Addresses, a store.CloudAsset, c store.Change, resolve *revision.CloudResolve) error {
	keep := resolve != nil && resolve.KeepAddress
	if a.IPv4 != "" && a.State != stateDraining && a.State != stateCleanup && a.State != stateCreating {
		if err := m.EntryRoutes.DNS(ctx, a, false); err != nil {
			return err
		}
		a.IPv4 = "" // DNS is direct again, even if deletion later needs review.
		a.State, a.ExpiresAt = stateDraining, time.Now().Add(cmp.Or(m.entryDrain, time.Minute))
		if err := m.saveAddress(ctx, &a); err != nil {
			return err
		}
	}
	if a.State == stateDraining {
		if err := pause(ctx, time.Until(a.ExpiresAt)); err != nil {
			return err
		}
	}
	action := "cloud_entry.release"
	if keep && resolve.ReleaseOnly {
		a.State = stateReleased
	} else {
		if a.State != stateConfirming {
			a.State, a.IPv4 = stateCleanup, ""
		}
		if err := m.saveAddress(ctx, &a); err != nil {
			return err
		}
		if err := m.vacateIP(ctx, p, &a, a.ProviderKey, false, keep); err != nil {
			a.FailedAt = time.Now()
			if errors.Is(err, errHolder) || errors.Is(err, ErrMissing) {
				a.State = stateReview
				_ = m.addressAlert(ctx, a, "Needs review", err.Error())
			}
			return errors.Join(err, revision.ErrCloudCleanup, m.saveAddress(context.WithoutCancel(ctx), &a))
		}
		a.State = stateReleased
		if !keep {
			action, a.State = "cloud_entry.delete", stateClosed
		}
	}
	if err := m.finishAddress(ctx, a, c, action); err != nil {
		return err
	}
	return m.addressAlert(ctx, a, "", "")
}

func (m *Manager) uncontested(ctx context.Context, a store.CloudAsset) error {
	rows, err := m.entries(ctx)
	if err != nil {
		return err
	}
	for i := range rows {
		other := &rows[i]
		if other.ResourceID != a.ResourceID && other.Provider == DigitalOcean && other.Account == a.Account && other.ProviderKey == a.ProviderKey && (other.ProviderClaim != "" || !store.HistoricalEntry(other.State)) {
			return errHolder
		}
	}
	return nil
}

func (m *Manager) vacateIP(ctx context.Context, p Addresses, a *store.CloudAsset, ip string, candidate, keep bool) error {
	if a.State == stateConfirming {
		return confirmDeleted(ctx, p, ip)
	}
	read := func() (Address, error) {
		if candidate {
			if err := m.unclaimedIP(ctx, a.Account, ip); err != nil {
				return Address{}, err
			}
			addr, err := p.Address(ctx, ip)
			if err != nil {
				return Address{}, err
			}
			if addr.Locked || addr.Region != a.Location || addr.IP != ip {
				return Address{}, errLocked
			}
			holder, err := m.serverFor(ctx, *a, addr.Droplet)
			if err != nil || holder != "" && holder != a.Configured {
				return Address{}, errHolder
			}
			return addr, nil
		}
		if err := m.uncontested(ctx, *a); err != nil {
			return Address{}, err
		}
		addr, holder, err := m.readAddress(ctx, p, *a)
		if err == nil && holder != "" && holder != a.Configured {
			return Address{}, errHolder
		}
		return addr, err
	}
	addr, err := read()
	if err != nil {
		return err
	}
	if addr.Droplet != "" {
		if err := m.writable(ctx, *a); err != nil {
			return err
		}
		action, err := p.Unassign(ctx, ip)
		if err == nil {
			err = p.Wait(ctx, action)
		}
		after, readErr := read()
		if readErr != nil || after.Droplet != "" {
			return errors.Join(err, readErr, errors.New("DigitalOcean hasn't confirmed that the address is unassigned"))
		}
	}
	// Preserve a confirmed vacancy even if DELETE fails. A later return
	// to the former holder is now an unexplained move. For a lost create,
	// Configured identifies the original Droplet across all candidates.
	if !candidate && a.Configured != "" {
		a.Configured = ""
		if err := m.saveAddress(ctx, a); err != nil {
			return err
		}
	}
	if keep {
		return nil
	}
	if err := m.writable(ctx, *a); err != nil {
		return err
	}
	if err := p.DeleteAddress(ctx, ip); err != nil {
		return err
	}
	// Only a documented 204 permits interpreting a later 404 as our delete.
	// Capture it before the read, including for a reviewed candidate list.
	a.State, a.FailedAt = stateConfirming, time.Now()
	if err := m.saveAddress(context.WithoutCancel(ctx), a); err != nil {
		return err
	}
	return confirmDeleted(ctx, p, ip)
}

func confirmDeleted(ctx context.Context, p Addresses, ip string) error {
	if _, err := p.Address(ctx, ip); !errors.Is(err, ErrMissing) {
		return errors.Join(err, errors.New("DigitalOcean hasn't confirmed the reserved IP is gone"))
	}
	return nil
}

// Even a reviewed Droplet delete waits for a live read of each entry. A
// released IP may still point at this Droplet.
func (m *Manager) offDroplet(ctx context.Context, p Servers, a store.CloudAsset, droplet string) error {
	if a.Provider != DigitalOcean {
		return nil
	}
	rows, err := m.entries(ctx)
	if err != nil {
		return err
	}
	for i := range rows {
		e := &rows[i]
		if e.Provider != DigitalOcean || e.Account != a.Account || e.EntryClosed() {
			continue
		}
		client, ok := p.(Addresses)
		if !ok {
			return errAddressRead
		}
		if e.ProviderKey == "" {
			if store.HistoricalEntry(e.State) {
				continue
			}
			if e.Configured == a.ServerID {
				return errHolder
			}
			continue
		}
		addr, err := client.Address(ctx, e.ProviderKey)
		if errors.Is(err, ErrMissing) && store.HistoricalEntry(e.State) {
			continue
		}
		if err != nil {
			return err
		}
		if addr.Locked || addr.Droplet == droplet {
			return fmt.Errorf("DigitalOcean hasn't shown %s off this Droplet. Move the reserved IP before deleting the server", e.ProviderKey)
		}
	}
	return nil
}
