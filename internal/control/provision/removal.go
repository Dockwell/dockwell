// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// FallbackMode is how an entry inspects or returns to direct DNS.
type FallbackMode int

// A fallback can be checked, applied, or verified after an emergency.
const (
	CheckFallback FallbackMode = iota
	ApplyFallback
	EmergencyFallback
	CheckDirectDNS
)

// PlanServerEntryRemoval includes each entry that could send traffic to the server.
func (m *Manager) PlanServerEntryRemoval(ctx context.Context, server string, compromised bool) ([]revision.Edit, []revision.Note, error) {
	if m.EntryRoutes == nil {
		return nil, nil, nil
	}
	var assets []store.CloudAsset
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		assets, err = tx.CloudAssets(ctx, string(cloud.EntryKind))
		return err
	}); err != nil {
		return nil, nil, err
	}
	var p Provider
	var edits []revision.Edit
	var notes []revision.Note
	for i := range assets {
		a := &assets[i]
		if a.State == stateCleanup || a.State == stateRetired || !slices.Contains(configured(*a), server) {
			continue
		}
		if p == nil {
			var err error
			_, p, err = m.connected(ctx)
			if err != nil {
				return nil, nil, err
			}
		}
		edit, note, err := m.planEntryDetach(ctx, p, a, server, compromised)
		if err != nil {
			return nil, nil, err
		}
		edits, notes = append(edits, edit), append(notes, note)
	}
	return edits, notes, nil
}

func (m *Manager) planEntryDetach(ctx context.Context, p Provider, a *store.CloudAsset, server string, compromised bool) (revision.Edit, revision.Note, error) {
	row, _, err := m.namedAsset(ctx, cloud.EntryKind, a.Name)
	if err != nil {
		return revision.Edit{}, revision.Note{}, err
	}
	ref := resource.Ref{Kind: cloud.EntryKind, Scope: row.Scope, Name: row.Name}
	edit := revision.Edit{Ref: ref, Base: row.Revision}
	s := &spec.FleetEntry{}
	if row.Spec != nil {
		err = proto.Unmarshal(row.Spec, s)
	} else {
		s, err = m.deletedEntrySpec(ctx, a.ResourceID)
	}
	if err != nil {
		return edit, revision.Note{}, err
	}
	entry, err := ownedEntry(ctx, p, a, s)
	if err != nil && !errors.Is(err, ErrMissing) {
		return edit, revision.Note{}, err
	}
	healthy, err := m.otherTarget(ctx, a, s, entry, server)
	if err != nil {
		return edit, revision.Note{}, err
	}
	if healthy && row.Spec != nil && a.State == stateReady {
		edit.Spec = s
		words := "Take the server out of the Hetzner entry before evacuation. Other entry targets keep serving " + a.Name + "."
		if compromised {
			words = "Take the compromised server out of the Hetzner entry immediately and clear its listener settings. Other targets keep serving " + a.Name + "."
		}
		return edit, revision.Note{Ref: ref, Message: words}, nil
	}
	direct, err := m.EntryRoutes.Fallback(ctx, *a, server, CheckFallback)
	if err != nil {
		return edit, revision.Note{}, err
	}
	if !direct && !compromised {
		return edit, revision.Note{}, entryRemovalRefusal(a.Name, s.GetPool())
	}
	_, manualDNS, _ := m.entryMoveAndManualState(ctx, a.Name)
	words := "Restore direct DNS to the other ingress servers for " + a.Name + ", wait 60 s for cached DNS, then remove the Hetzner Cloud entry before evacuating this server."
	if manualDNS {
		if addrs := m.manualDNSIngressAddresses(ctx, a.Name, server); len(addrs) > 0 {
			words = fmt.Sprintf("DNS for %s is managed outside Dockwell. Point %s at %s before removing the Hetzner Cloud entry, then evacuate this server.", a.Name, a.Name, strings.Join(addrs, ", "))
		} else {
			words = fmt.Sprintf("DNS for %s is managed outside Dockwell. Update %s's DNS records by hand before removing the Hetzner Cloud entry, then evacuate this server.", a.Name, a.Name)
		}
	}
	if compromised {
		if manualDNS {
			if addrs := m.manualDNSIngressAddresses(ctx, a.Name, server); len(addrs) > 0 {
				words = fmt.Sprintf("Disconnect the compromised target immediately and remove the Hetzner Cloud entry. DNS for %s is managed outside Dockwell, so update its records by hand to point at %s.", a.Name, strings.Join(addrs, ", "))
			} else {
				words = fmt.Sprintf("Disconnect the compromised target immediately and remove the Hetzner Cloud entry. DNS for %s is managed outside Dockwell, so Dockwell cannot change its records; restore a healthy ingress server and update DNS by hand.", a.Name)
			}
		} else {
			words = "Disconnect the compromised target immediately. Restore other ingress servers' direct DNS for " + a.Name + " or withdraw the entry records if none can serve."
		}
	}
	return edit, revision.Note{Ref: ref, Message: words}, nil
}

func entryRemovalRefusal(domain, pool string) error {
	return fault.New(revision.ErrInvalid, "no other ingress server can serve %s, so removing this server would leave the domain without a working entry. Add a server to pool %s or remove the Hetzner entry first", domain, pool)
}

func (m *Manager) otherTarget(ctx context.Context, a *store.CloudAsset, s *spec.FleetEntry, entry Entry, server string) (bool, error) {
	targets, err := m.EntryRoutes.Targets(ctx, a.Name, s.GetPool(), s.GetLocation(), s.GetFloatingIp())
	return slices.ContainsFunc(targets, func(t Target) bool {
		return t.ServerID != server && t.Healthy && slices.Contains(entry.Targets, t.ProviderID)
	}), err
}

func ownedEntry(ctx context.Context, p Provider, a *store.CloudAsset, s *spec.FleetEntry) (Entry, error) {
	var entry Entry
	err := ErrMissing
	if a.ProviderID > 0 {
		entry, err = p.Entry(ctx, a.ProviderID, s.GetFloatingIp())
	}
	if errors.Is(err, ErrMissing) {
		entry, err = p.FindEntry(ctx, a.Marker, s.GetFloatingIp())
	}
	if err == nil && entry.Owner != a.Marker {
		return Entry{}, errors.New("the Hetzner entry's ownership marker changed. Check it in the connected project")
	}
	return entry, err
}

func (m *Manager) detachEntryTarget(ctx context.Context, p Provider, a *store.CloudAsset, s *spec.FleetEntry, edit revision.CloudEdit) error {
	entry, err := ownedEntry(ctx, p, a, s)
	if err != nil && !errors.Is(err, ErrMissing) {
		return err
	}
	if !edit.Compromised {
		healthy, err := m.otherTarget(ctx, a, s, entry, edit.RemovedServer)
		if err != nil {
			return err
		}
		if !healthy {
			return entryRemovalRefusal(a.Name, s.GetPool())
		}
	}
	if err := m.removeTarget(ctx, p, s, &entry, edit.RemovedServer); err != nil {
		return err
	}
	if edit.Compromised && len(entry.Targets) == 0 && a.State != stateCleanup {
		if err := m.fallback(ctx, a, s, edit); err != nil {
			return err
		}
		// The reviewed action detached a target. The provider entry itself
		// stays available for cleanup if the other targets disappeared.
		a.State = stateCleanup
		if err := m.record(ctx, *a); err != nil {
			return err
		}
	}
	return m.clearTarget(ctx, a, edit.RemovedServer)
}

func (m *Manager) removeTarget(ctx context.Context, p Provider, s *spec.FleetEntry, entry *Entry, server string) error {
	var providerID int64
	if err := m.DB.View(ctx, func(tx *store.Tx) error {
		assets, err := tx.CloudAssets(ctx, string(cloud.ServerKind))
		for i := range assets {
			if assets[i].ServerID == server {
				providerID = assets[i].ProviderID
				break
			}
		}
		return err
	}); err != nil {
		return err
	}
	if slices.Contains(entry.Targets, providerID) {
		action, err := p.SetTarget(ctx, entry.ID, providerID, false, s.GetFloatingIp())
		if err != nil {
			return err
		}
		if err := p.Wait(ctx, action); err != nil {
			return err
		}
		entry.Targets = slices.DeleteFunc(entry.Targets, func(id int64) bool { return id == providerID })
	}
	return nil
}

func (m *Manager) fallback(ctx context.Context, a *store.CloudAsset, s *spec.FleetEntry, edit revision.CloudEdit) error {
	mode := ApplyFallback
	if edit.Compromised {
		mode = EmergencyFallback
	}
	direct, err := m.EntryRoutes.Fallback(ctx, *a, edit.RemovedServer, mode)
	if err != nil {
		return err
	}
	if !direct && !edit.Compromised {
		return entryRemovalRefusal(a.Name, s.GetPool())
	}
	if !direct {
		if _, manualDNS, merr := m.entryMoveAndManualState(ctx, a.Name); merr == nil && manualDNS {
			return m.unavailableAlertWithDetail(ctx, a.Name, true, m.manualCompromisedAlertDetail(ctx, *a, edit.RemovedServer))
		}
	}
	return m.unavailableAlert(ctx, a.Name, !direct)
}

func (m *Manager) removeEntryForServer(ctx context.Context, p Provider, a *store.CloudAsset, s *spec.FleetEntry, edit revision.CloudEdit) error {
	if edit.Compromised {
		entry, err := ownedEntry(ctx, p, a, s)
		if err != nil && !errors.Is(err, ErrMissing) {
			return err
		}
		if err := m.removeTarget(ctx, p, s, &entry, edit.RemovedServer); err != nil {
			return err
		}
	}
	return m.fallback(ctx, a, s, edit)
}

// recoverCompromisedTargets retries an interrupted emergency detach before the
// ordinary last-target rule can keep a revoked server in service.
func (m *Manager) recoverCompromisedTargets(ctx context.Context, p Provider, a *store.CloudAsset, s *spec.FleetEntry) error {
	for _, server := range configured(*a) {
		var compromised bool
		if err := m.DB.View(ctx, func(tx *store.Tx) error {
			_, err := tx.GetSetting(ctx, store.SettingCompromised(server))
			compromised = err == nil
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			return err
		}
		if compromised {
			if err := m.detachEntryTarget(ctx, p, a, s, revision.CloudEdit{RemovedServer: server, Compromised: true}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) manualCompromisedAlertDetail(ctx context.Context, a store.CloudAsset, removedServer string) string {
	var entryAddrs []string
	if a.IPv4 != "" {
		entryAddrs = append(entryAddrs, a.IPv4)
	}
	if a.IPv6 != "" {
		entryAddrs = append(entryAddrs, a.IPv6)
	}
	fact := fmt.Sprintf("Dockwell disconnected the compromised server and removed the Hetzner Cloud entry, but DNS for %s is managed outside Dockwell", a.Name)
	if len(entryAddrs) > 0 {
		fact += " so its records may still point at " + strings.Join(entryAddrs, ", ")
	}
	fact += "."
	if addrs := m.manualDNSIngressAddresses(ctx, a.Name, removedServer); len(addrs) > 0 {
		return fmt.Sprintf("%s Update your DNS records by hand to point %s at %s.", fact, a.Name, strings.Join(addrs, ", "))
	}
	return fmt.Sprintf("%s Restore a healthy ingress server and update your DNS records by hand to point %s at it.", fact, a.Name)
}

func (m *Manager) unavailableAlert(ctx context.Context, domain string, firing bool) error {
	return m.unavailableAlertWithDetail(ctx, domain, firing, "Dockwell withdrew the Hetzner Cloud entry after removing a compromised server. Restore a healthy ingress server to bring the domain back.")
}

func (m *Manager) unavailableAlertWithDetail(ctx context.Context, domain string, firing bool, detail string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		a, err := tx.OpenAlertFor(ctx, store.CloudEntryUnavailableAlert, domain)
		if err == nil {
			if firing {
				return nil
			}
			return tx.ResolveAlert(ctx, a.ID, time.Now(), "", true)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if !firing {
			return nil
		}
		return tx.OpenAlert(ctx, store.Alert{
			ID: id.New(id.Alert), RuleID: store.CloudEntryUnavailableAlert, RuleName: "Hetzner entry health", Thing: domain,
			Severity: int32(spec.AlertRule_SEVERITY_CRITICAL), SubjectName: domain,
			Title:  domain + " has no ingress server to serve it",
			Detail: detail,
			Path:   "/domains", Facts: `{"variant":"cloud_entry_unavailable"}`, OpenedAt: time.Now(),
		})
	})
}

func (m *Manager) resolveUnavailable(ctx context.Context) {
	var list []store.Alert
	if err := m.DB.View(ctx, func(tx *store.Tx) (err error) {
		list, err = tx.OpenAlerts(ctx)
		return err
	}); err != nil {
		return
	}
	for i := range list {
		a := &list[i]
		if a.RuleID != store.CloudEntryUnavailableAlert {
			continue
		}
		if live, err := m.EntryRoutes.Fallback(ctx, store.CloudAsset{Name: a.SubjectName}, "", CheckDirectDNS); err == nil && live {
			_ = m.unavailableAlert(ctx, a.SubjectName, false)
		}
	}
}
