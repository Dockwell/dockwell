// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

var (
	errHolder = errors.New("the reserved IP changed holders at DigitalOcean")
	errLocked = errors.New("DigitalOcean hasn't finished its reserved IP action")
)

func (m *Manager) saveAddress(ctx context.Context, a *store.CloudAsset) error {
	err := m.DB.Update(ctx, func(tx *store.Tx) error {
		if ok, err := tx.PutCloudAssetIf(ctx, *a); err != nil {
			return err
		} else if !ok {
			return revision.ErrStale
		}
		return nil
	})
	if err == nil {
		a.Version++
	}
	return err
}

// serverFor maps only create-answer claims in this account. Labels, IPs and
// marker searches are never evidence of ownership.
func (m *Manager) serverFor(ctx context.Context, a store.CloudAsset, droplet string) (string, error) {
	if droplet == "" {
		return "", nil
	}
	rows, err := m.assetsAt(ctx, DigitalOcean)
	if err != nil {
		return "", err
	}
	for i := range rows {
		s := &rows[i]
		if s.Account == a.Account && s.Location == a.Location && s.ProviderClaim == droplet && s.ProviderKey == droplet && s.ServerID != "" && !settled(*s) {
			return s.ServerID, nil
		}
	}
	return "", errHolder
}

func (m *Manager) readAddress(ctx context.Context, p Addresses, a store.CloudAsset) (Address, string, error) {
	if a.ProviderClaim == "" || a.ProviderKey != a.ProviderClaim {
		return Address{}, "", errHolder
	}
	ip, err := p.Address(ctx, a.ProviderKey)
	if err != nil {
		return Address{}, "", err
	}
	if ip.Locked {
		return ip, "", errLocked
	}
	if ip.IP != a.ProviderKey || ip.Region != a.Location {
		return ip, "", errHolder
	}
	holder, err := m.serverFor(ctx, a, ip.Droplet)
	return ip, holder, err
}

func (m *Manager) writable(ctx context.Context, a store.CloudAsset) error {
	if err := m.heldAfterRestore(ctx, a); err != nil {
		return err
	}
	return m.stillAt(ctx, a, true)
}

func retainsAddress(targets []Target, holder, leaving string, compromised bool) bool {
	return holder != "" && holder != leaving && !compromised && slices.ContainsFunc(targets, func(t Target) bool { return t.ServerID == holder && !t.Failed })
}

func replacement(targets []Target, room AddressRoom, exclude string, now time.Time) Target {
	var best Target
	for _, t := range targets {
		if t.ServerID == exclude || t.Failed || !t.ProvenUntil.After(now) || !room.free(t.Droplet) {
			continue
		}
		if best.ServerID == "" || t.ServerID < best.ServerID {
			best = t
		}
	}
	return best
}

func (m *Manager) reconcileAddress(ctx context.Context, a store.CloudAsset) {
	if store.HistoricalEntry(a.State) {
		if a.EntryClosed() && a.Configured == "" {
			_ = m.forget(ctx, a.ResourceID)
		}
		return
	}
	switch a.State {
	case stateReady:
		if m.heldAfterRestore(ctx, a) != nil {
			return
		}
	case stateConfirming:
		if a.ProviderKey == "" {
			return // The lost-create search confirms its named candidates.
		}
	case stateSwitching:
	default:
		return
	}
	claim := make(chan struct{})
	if _, busy := m.entryOperations.LoadOrStore(a.ResourceID, claim); busy {
		return
	}
	defer func() { m.entryOperations.Delete(a.ResourceID); close(claim) }()
	ctx, cancel := context.WithTimeout(ctx, operationTimeout)
	defer cancel()
	if a.State == stateSwitching {
		if a.ExpiresAt.IsZero() {
			a.ExpiresAt = a.AttemptedAt.Add(operationTimeout)
		}
		if !time.Now().Before(a.ExpiresAt) {
			// DNS may already have changed. Only a person may resolve this.
			a.State, a.FailedAt = stateReview, time.Now()
			if err := m.saveAddress(ctx, &a); err != nil {
				m.log().WarnContext(ctx, "could not record interrupted reserved IP cutover", "error", err)
			}
		}
		return
	}
	if a.State == stateConfirming {
		_, _, p, err := m.addressClient(ctx, a.Account)
		if err == nil && confirmDeleted(ctx, p, a.ProviderKey) == nil {
			a.State = stateClosed
			if err := m.finishAddress(ctx, a, store.Change{ID: a.ChangeID}, "cloud_entry.delete"); err == nil {
				_ = m.addressAlert(ctx, a, "", "")
			}
		}
		return
	}
	if err := m.keepAddress(ctx, a, "", false, false); err != nil && ctx.Err() == nil {
		m.log().WarnContext(ctx, "could not check the DigitalOcean reserved IP", "domain", a.Name, "error", err)
	}
}

func (m *Manager) addressProblem(ctx context.Context, a store.CloudAsset, err error) error {
	if errors.Is(err, ErrMissing) || errors.Is(err, errHolder) {
		a.State = stateReview
		if save := m.saveAddress(ctx, &a); save != nil {
			return save
		}
		return m.addressAlert(ctx, a, "Needs review", a.ProviderKey+" disappeared or moved at DigitalOcean without Dockwell.")
	}
	if a.FailedAt.IsZero() {
		a.FailedAt = time.Now()
		return m.saveAddress(ctx, &a)
	}
	if time.Since(a.FailedAt) >= 20*time.Minute {
		return m.addressAlert(ctx, a, "Can't tell at DigitalOcean", err.Error())
	}
	return nil
}

func (m *Manager) addressAlert(ctx context.Context, a store.CloudAsset, title, detail string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		prior, err := tx.OpenAlertFor(ctx, store.CloudEntryTargetsAlert, a.ResourceID)
		if err == nil {
			if prior.Title == title && prior.Detail == detail {
				return nil
			}
			if err := tx.ResolveAlert(ctx, prior.ID, time.Now(), "", true); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if title == "" {
			return nil
		}
		return tx.OpenAlert(ctx, store.Alert{ID: id.New(id.Alert), RuleID: store.CloudEntryTargetsAlert, RuleName: "DigitalOcean entry health", Thing: a.ResourceID, Severity: int32(spec.AlertRule_SEVERITY_CRITICAL), SubjectID: a.ResourceID, SubjectName: a.Name, Title: title, Detail: detail, Path: "/domains", Facts: `{"variant":"reserved_ip"}`, OpenedAt: time.Now()})
	})
}

func (m *Manager) noHolder(ctx context.Context, a store.CloudAsset) error {
	return m.addressAlert(ctx, a, a.Name+"'s reserved IP at DigitalOcean reaches no server", "Visitors on IPv4 get no answer.")
}

// keepAddress is level triggered. The chosen destination lives only on this
// stack. After a crash a different nonempty holder always requires review.
func (m *Manager) keepAddress(ctx context.Context, a store.CloudAsset, leaving string, compromised, acceptedOutage bool) error {
	if a.State != stateReady {
		return nil
	}
	if err := m.heldAfterRestore(ctx, a); err != nil {
		return err
	}
	s, err := m.entrySpec(ctx, a.ResourceID)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	_, _, p, err := m.addressClient(ctx, a.Account)
	if err != nil {
		return m.addressProblem(ctx, a, err)
	}
	_, holder, err := m.readAddress(ctx, p, a)
	if err == nil && holder != "" && holder != a.Configured {
		err = errHolder
	}
	if err != nil {
		return m.addressProblem(ctx, a, err)
	}
	if holder != a.Configured || !a.FailedAt.IsZero() {
		a.Configured, a.FailedAt = holder, time.Time{}
		if err := m.saveAddress(ctx, &a); err != nil {
			return err
		}
	}
	// A revocation can affect a non-holder in the same pool.
	compromised = compromised && holder == leaving
	if holder != "" {
		if err := m.DB.View(ctx, func(tx *store.Tx) error {
			_, err := tx.GetSetting(ctx, store.SettingCompromised(holder))
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err == nil {
				compromised = true
			}
			return err
		}); err != nil {
			return err
		}
	}
	mustDetach := compromised || acceptedOutage && holder != "" && holder == leaving
	targets, err := m.addressTargets(ctx, a, s.GetPool(), true)
	if err != nil && !mustDetach {
		return m.addressProblem(ctx, a, err)
	}
	if err != nil {
		targets = nil
	}
	if retainsAddress(targets, holder, leaving, compromised) {
		return m.addressAlert(ctx, a, "", "")
	}
	if holder == "" {
		if err := m.noHolder(ctx, a); err != nil {
			return err
		}
	}
	// Re-read immediately before the occupancy lists. Never overwrite a
	// concurrent reassignment even to a server in this very pool.
	_, again, err := m.readAddress(ctx, p, a)
	if err != nil {
		return m.addressProblem(ctx, a, err)
	}
	if again != holder {
		return m.addressProblem(ctx, a, errHolder)
	}
	room, roomErr := p.Room(ctx, a.Location)
	if roomErr != nil {
		if !mustDetach {
			return errors.Join(roomErr, m.noHolder(ctx, a))
		}
		room = AddressRoom{}
	}
	targets = slices.DeleteFunc(targets, func(t Target) bool { return t.ServerID == leaving })
	next := replacement(targets, room, holder, time.Now())
	if next.ServerID == "" && (!mustDetach || holder == "") {
		return m.noHolder(ctx, a)
	}
	if _, err := m.entrySpec(ctx, a.ResourceID); err != nil {
		return err
	}
	if err := m.writable(ctx, a); err != nil {
		return err
	}
	if next.ServerID != "" && !next.ProvenUntil.After(time.Now()) {
		if !mustDetach {
			return m.noHolder(ctx, a)
		}
		next = Target{}
	}
	var action string
	if next.ServerID != "" {
		action, err = p.Assign(ctx, a.ProviderKey, next.Droplet)
	} else {
		action, err = p.Unassign(ctx, a.ProviderKey)
	}
	if err == nil {
		err = p.Wait(ctx, action)
	}
	// The action, even if errored, is never the read-back.
	_, after, readErr := m.readAddress(ctx, p, a)
	if readErr != nil {
		return m.addressProblem(ctx, a, readErr)
	}
	if after != "" && after != holder && after != next.ServerID {
		return m.addressProblem(ctx, a, errHolder)
	}
	if after == holder {
		return errors.Join(err, m.noHolder(ctx, a))
	}
	a.Configured = after
	if err := m.saveAddress(ctx, &a); err != nil {
		return err
	}
	if after == "" {
		return m.noHolder(ctx, a)
	}
	if err := m.addressAlert(ctx, a, "", ""); err != nil {
		return err
	}
	return m.probeAddress(ctx, a)
}

func (m *Manager) probeAddress(ctx context.Context, a store.CloudAsset) error {
	// Only a live HTTPS check is shown as moving. No destination or
	// operation survives this call.
	m.probingAddress.Store(a.ResourceID, struct{}{})
	defer m.probingAddress.Delete(a.ResourceID)
	good := 0
	for {
		if m.EntryRoutes.Probe(ctx, a) {
			good++
		} else {
			good = 0
		}
		if good == 2 {
			return nil
		}
		if err := pause(ctx, cmp.Or(m.entryProbeInterval, 2*time.Second)); err != nil {
			return fmt.Errorf("the reserved IP at DigitalOcean didn't serve %s over HTTPS: %w", a.Name, err)
		}
	}
}

// Traffic path's Check again re-reads only. It can clear review only on
// the prior holder, never on a new holder or a conflicting claim.
func (m *Manager) addressTraffic(ctx context.Context, row store.Resource, a store.CloudAsset) (*api.CloudTrafficEntry, error) {
	out := &api.CloudTrafficEntry{Provider: DigitalOcean, Name: a.Marker, Location: a.Location, FloatingIp: true, RemovalPending: row.Spec == nil, CleanupNeeded: a.State == stateCleanup || a.State == stateConfirming, NeedsReview: a.State == stateReview}
	s := &spec.FleetEntry{}
	if row.Spec != nil {
		if err := proto.Unmarshal(row.Spec, s); err != nil {
			return nil, err
		}
		out.Pool = s.GetPool()
	}
	if a.ProviderKey != "" {
		out.Addresses = []string{a.ProviderKey}
	}
	if _, checking := m.probingAddress.Load(a.ResourceID); checking {
		out.Holder = a.Configured
		out.StateReason = "moving"
		return out, nil
	}
	if a.State == stateConfirming || a.State == stateDeleting {
		out.StateReason = "deleting"
		return out, nil
	}
	if a.State != stateReady && a.State != stateReview {
		return out, nil
	}
	_, _, p, err := m.addressClient(ctx, a.Account)
	var holder string
	if err == nil {
		_, holder, err = m.readAddress(ctx, p, a)
	}
	if err != nil {
		if errors.Is(err, errHolder) || errors.Is(err, ErrMissing) {
			m.reviewObservation(ctx, a, err)
			out.NeedsReview = true
			out.StateReason = "ownership"
		} else {
			out.StateReason = "unreadable"
		}
		return out, nil
	}
	if a.InterruptedCutover() {
		out.StateReason = "cutover"
		return out, nil
	}
	out.Holder = holder
	if a.State == stateReview && holder == a.Configured && holder != "" && a.IPv4 != "" && m.uncontested(ctx, a) == nil {
		a.State = stateReady
		if err := m.saveAddress(ctx, &a); err != nil {
			return nil, err
		}
		out.NeedsReview = false
		if err := m.addressAlert(ctx, a, "", ""); err != nil {
			return nil, err
		}
	}
	switch {
	case out.NeedsReview || holder != "" && holder != a.Configured:
		m.reviewObservation(ctx, a, errHolder)
		out.NeedsReview = true
		out.StateReason = "ownership"
		if !m.acceptable(ctx, a, holder) {
			out.Holder = ""
		}
	case holder == "":
		out.StateReason = "unassigned"
	}
	return out, nil
}

// A provider read outside the keeper can discover an unexplained move.
// A concurrent keeper owns its own read-back, including its crash boundary.
func (m *Manager) reviewObservation(ctx context.Context, a store.CloudAsset, err error) {
	if a.State != stateReady || (!errors.Is(err, errHolder) && !errors.Is(err, ErrMissing)) {
		return
	}
	claim := make(chan struct{})
	if _, busy := m.entryOperations.LoadOrStore(a.ResourceID, claim); busy {
		return
	}
	defer func() { m.entryOperations.Delete(a.ResourceID); close(claim) }()
	if save := m.addressProblem(ctx, a, err); save != nil && !errors.Is(save, revision.ErrStale) {
		m.log().WarnContext(ctx, "could not record the reserved IP review", "error", save)
	}
}

func (m *Manager) acceptable(ctx context.Context, a store.CloudAsset, holder string) bool {
	s, err := m.entrySpec(ctx, a.ResourceID)
	if err != nil || a.InterruptedCutover() || a.IPv4 == "" || holder == "" || m.uncontested(ctx, a) != nil {
		return false
	}
	targets, err := m.addressTargets(ctx, a, s.GetPool(), false)
	return err == nil && slices.ContainsFunc(targets, func(t Target) bool { return t.ServerID == holder })
}
