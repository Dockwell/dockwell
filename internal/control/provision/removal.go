// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	variantUnavailable    = "cloud_entry_unavailable"
	variantManualDetached = "cloud_entry_manual_detached"
	variantManualRemoved  = "cloud_entry_manual_removed"
)

// manualUnavailableFacts persists the alert variant and the watched stale
// addresses (entry + removed server) so resolveUnavailable can check public DNS
// even after the server is revoked and the entry is retired (V2, V3).
type manualUnavailableFacts struct {
	Variant string   `json:"variant"`
	Where   string   `json:"where,omitempty"`
	Server  string   `json:"server,omitempty"`
	Watched []string `json:"watched,omitempty"`
}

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
		if a.State == stateCleanup || store.HistoricalEntry(a.State) || !slices.Contains(configured(*a), server) {
			continue
		}
		if a.Provider == DigitalOcean {
			s, err := m.entrySpec(ctx, a.ResourceID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, nil, err
			}
			ref, err := m.ref(ctx, cloud.EntryKind, a.Name)
			if err != nil {
				return nil, nil, err
			}
			edits = append(edits, revision.Edit{Ref: ref, Spec: s})
			notes = append(notes, revision.Note{Ref: ref, Message: "DigitalOcean may interrupt IPv4 connections while the reserved IP moves. A compromised server loses the address even if no replacement is ready."})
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
		words := "Take the server out of the Hetzner Cloud entry before evacuation. Other entry targets keep serving " + a.Name + "."
		if compromised {
			words = "Take the compromised server out of the Hetzner Cloud entry immediately and clear its listener settings. Other targets keep serving " + a.Name + "."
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
	return fault.New(revision.ErrInvalid, "no other ingress server can serve %s, so removing this server would leave the domain without a working entry. Add a server to pool %s or remove the Hetzner Cloud entry first", domain, pool)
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
		return Entry{}, errors.New("the Hetzner Cloud entry's ownership marker changed. Check it in the connected project")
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
		if err := m.fallback(ctx, a, s, edit, false); err != nil {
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

func (m *Manager) fallback(ctx context.Context, a *store.CloudAsset, s *spec.FleetEntry, edit revision.CloudEdit, entryRemoved bool) error {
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
			title, detail, facts := m.manualCompromisedAlert(ctx, *a, edit.RemovedServer, entryRemoved)
			return m.openUnavailableAlert(ctx, a.Name, title, detail, "/domains?traffic="+url.QueryEscape(a.Name), facts)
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
	return m.fallback(ctx, a, s, edit, true)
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

func (m *Manager) serverPublicAddresses(serverID string) []string {
	if m.Fleet == nil || serverID == "" {
		return nil
	}
	var out []string
	for _, s := range m.Fleet() {
		if s.GetId() != serverID {
			continue
		}
		for _, raw := range []string{s.GetNetwork().GetIpv4().GetAddress(), s.GetNetwork().GetIpv6().GetAddress()} {
			if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil && resource.IsPublicAddress(ip.Unmap()) {
				canonical := ip.Unmap().String()
				if !slices.Contains(out, canonical) {
					out = append(out, canonical)
				}
			}
		}
	}
	return out
}

func (m *Manager) manualWatchedAddresses(a store.CloudAsset, removedServer string) (entryAddrs, watched []string) {
	add := func(list *[]string, raw string) {
		if ip, err := netip.ParseAddr(strings.TrimSpace(raw)); err == nil {
			canonical := ip.Unmap().String()
			if !slices.Contains(*list, canonical) {
				*list = append(*list, canonical)
			}
		}
	}
	add(&entryAddrs, a.IPv4)
	add(&entryAddrs, a.IPv6)
	watched = slices.Clone(entryAddrs)
	for _, addr := range m.serverPublicAddresses(removedServer) {
		add(&watched, addr)
	}
	return entryAddrs, watched
}

func (m *Manager) manualCompromisedAlert(ctx context.Context, a store.CloudAsset, removedServer string, entryRemoved bool) (title, detail, factsJSON string) {
	entryAddrs, watched := m.manualWatchedAddresses(a, removedServer)
	remainingAddrs := m.manualDNSIngressAddresses(ctx, a.Name, removedServer)

	variant := variantManualDetached
	title = a.Name + "'s DNS points at a Hetzner Cloud entry with no servers"
	fact := fmt.Sprintf("Dockwell disconnected the compromised server, leaving the Hetzner Cloud entry with no servers; the entry stays at Hetzner and keeps billing until you review its removal. DNS for %s is managed outside Dockwell", a.Name)
	if entryRemoved {
		variant = variantManualRemoved
		title = a.Name + "'s DNS may still point at the removed Hetzner Cloud entry"
		fact = fmt.Sprintf("Dockwell disconnected the compromised server and removed the Hetzner Cloud entry, but DNS for %s is managed outside Dockwell", a.Name)
	}
	if len(entryAddrs) > 0 {
		fact += ", so its records may still point at " + strings.Join(entryAddrs, ", ")
	}
	fact += "."

	var fix string
	switch {
	case entryRemoved && len(remainingAddrs) > 0:
		fix = fmt.Sprintf("Update your DNS records by hand to point %s at %s.", a.Name, strings.Join(remainingAddrs, ", "))
	case entryRemoved:
		fix = fmt.Sprintf("Restore a healthy ingress server and update your DNS records by hand to point %s at it.", a.Name)
	case len(remainingAddrs) > 0:
		fix = fmt.Sprintf("Update your DNS records by hand to point %s at %s, and review entry removal to stop billing.", a.Name, strings.Join(remainingAddrs, ", "))
	default:
		fix = fmt.Sprintf("Restore a healthy ingress server, update your DNS records by hand to point %s at it, and review entry removal to stop billing.", a.Name)
	}

	var check string
	if len(watched) > 0 {
		check = fmt.Sprintf("Dockwell checks public DNS (1.1.1.1, 8.8.8.8, 9.9.9.9) and closes this alert once %s no longer resolves to %s.", a.Name, strings.Join(watched, ", "))
	} else {
		check = "Dockwell closes this alert once the Hetzner Cloud entry is retired."
	}

	facts, _ := json.Marshal(manualUnavailableFacts{
		Variant: variant,
		Where:   strings.Join(watched, ", "),
		Server:  strings.Join(remainingAddrs, ", "),
		Watched: watched,
	})
	return title, fact + " " + fix + " " + check, string(facts)
}

func (m *Manager) unavailableAlert(ctx context.Context, domain string, firing bool) error {
	if !firing {
		return m.resolveUnavailableAlert(ctx, domain)
	}
	return m.openUnavailableAlert(ctx, domain,
		domain+" has no ingress server to serve it",
		"Dockwell withdrew the Hetzner Cloud entry after removing a compromised server. Restore a healthy ingress server to bring the domain back.",
		"/domains",
		`{"variant":"`+variantUnavailable+`"}`,
	)
}

func (m *Manager) resolveUnavailableAlert(ctx context.Context, domain string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		a, err := tx.OpenAlertFor(ctx, store.CloudEntryUnavailableAlert, domain)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		return tx.ResolveAlert(ctx, a.ID, time.Now(), "", true)
	})
}

func (m *Manager) openUnavailableAlert(ctx context.Context, domain, title, detail, path, facts string) error {
	return m.DB.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.OpenAlertFor(ctx, store.CloudEntryUnavailableAlert, domain)
		if err == nil {
			return nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.OpenAlert(ctx, store.Alert{
			ID: id.New(id.Alert), RuleID: store.CloudEntryUnavailableAlert, RuleName: "Hetzner Cloud entry health", Thing: domain,
			Severity: int32(spec.AlertRule_SEVERITY_CRITICAL), SubjectName: domain,
			Title: title, Detail: detail, Path: path, Facts: facts, OpenedAt: time.Now(),
		})
	})
}

func (m *Manager) manualUnavailableCleared(ctx context.Context, domain string, watched []string) bool {
	if len(watched) == 0 {
		_, asset, err := m.namedAsset(ctx, cloud.EntryKind, domain)
		return errors.Is(err, store.ErrNotFound) || (err == nil && store.HistoricalEntry(asset.State))
	}
	lookup := m.LookupPublic
	if lookup == nil {
		lookup = func(ctx context.Context, name string) ([]string, error) {
			return dnsproviders.LookupPublicAddresses(ctx, name)
		}
	}
	qctx, cancel := context.WithTimeout(ctx, dnsproviders.DelegationOverallTimeout)
	defer cancel()
	got, err := lookup(qctx, domain)
	if err != nil {
		return false
	}
	seen := make(map[string]bool, len(got))
	for _, raw := range got {
		if ip, perr := netip.ParseAddr(strings.TrimSpace(raw)); perr == nil {
			seen[ip.Unmap().String()] = true
		}
	}
	for _, w := range watched {
		if ip, perr := netip.ParseAddr(strings.TrimSpace(w)); perr == nil {
			if seen[ip.Unmap().String()] {
				return false
			}
		}
	}
	return true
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
		var mf manualUnavailableFacts
		_ = json.Unmarshal([]byte(a.Facts), &mf)
		if mf.Variant == variantManualDetached || mf.Variant == variantManualRemoved {
			if m.manualUnavailableCleared(ctx, a.SubjectName, mf.Watched) {
				_ = m.resolveUnavailableAlert(ctx, a.SubjectName)
			}
			continue
		}
		if live, err := m.EntryRoutes.Fallback(ctx, store.CloudAsset{Name: a.SubjectName}, "", CheckDirectDNS); err == nil && live {
			_ = m.resolveUnavailableAlert(ctx, a.SubjectName)
		}
	}
}
