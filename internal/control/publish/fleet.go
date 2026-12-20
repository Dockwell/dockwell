// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	ids "github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// What fleet ingress does to a fleet route's records as its servers' health
// changes, within what the route's plan wrote (ADR 0120).
const (
	// ActionWithdrawn is a server's record of a fleet route taken out at the DNS
	// provider while the server is unhealthy.
	ActionWithdrawn = "cloudflare.withdrawn"
	// ActionRestored is one put back once its server is healthy again.
	ActionRestored = "cloudflare.restored"
)

func sameCanonicalValue(rrType, a, b string) bool {
	switch strings.ToUpper(rrType) {
	case "A", "AAAA":
		pa, errA := netip.ParseAddr(strings.TrimSpace(a))
		pb, errB := netip.ParseAddr(strings.TrimSpace(b))
		if errA == nil && errB == nil {
			return pa.Unmap() == pb.Unmap()
		}
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	case "CNAME":
		return strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(a), "."), strings.TrimSuffix(strings.TrimSpace(b), "."))
	default:
		return a == b
	}
}

// recordKindOf returns a receipt's provider kind from the receipt itself (F2,
// F4), never from looking up the connection by name, so removing and
// reconnecting a name as another kind cannot misclassify old rows and drift
// makes zero per-row database lookups.
func recordKindOf(w store.CloudflareRecord) string {
	if w.ProviderKind != "" {
		return w.ProviderKind
	}
	if strings.HasPrefix(w.ID, "hz:") {
		return dnsprovider.Hetzner
	}
	return dnsprovider.Cloudflare
}

// sameRecordScope reports whether a saved receipt w belongs to the same
// (providerKind, zoneID) scope as target t. Two Cloudflare connections for the
// same zone ID share one scope (C5, E7); different provider kinds or different
// zone IDs are distinct scopes.
func sameRecordScope(w store.CloudflareRecord, t *target) bool {
	if recordKindOf(w) != t.providerKind {
		return false
	}
	if w.ZoneID != "" && t.zone.ID != "" {
		return w.ZoneID == t.zone.ID
	}
	return w.Provider == t.provider
}

// Withdraw takes a fleet route's record of one server out at its DNS provider,
// keeping what it was so PutBack writes it again (ADR 0120).
//
// Both providers check the live identity and keep a sibling. Hetzner
// records an in-progress withdrawal to reconcile ambiguous action results.
func (p *Publisher) Withdraw(ctx context.Context, id string) error {
	return p.withdrawRecord(ctx, id, false)
}

// WithdrawCompromised removes a compromised server's direct fleet record during
// emergency fleet-entry fallback (F1), allowing removal even when it is the
// last live record of its family so a compromised server is never
// left in public DNS. Ordinary health withdrawals always call Withdraw.
func (p *Publisher) WithdrawCompromised(ctx context.Context, id string) error {
	return p.withdrawRecord(ctx, id, true)
}

func (p *Publisher) withdrawRecord(ctx context.Context, id string, compromised bool) (result error) {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if compromised {
		defer func() {
			if err := p.emergencyAlert(context.WithoutCancel(ctx), row, result != nil); err != nil {
				result = errors.Join(result, err)
			}
		}()
	}
	if dnsprovider.IsGuarded(row.ProviderKind) {
		return p.GuardedBatch(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Withdraw, KeepOne: !compromised}})
	}
	return p.withFleetRecord(ctx, &row, compromised, func(ctx context.Context, commit receiptCommit) error {
		return p.withdrawLeased(ctx, row, compromised, commit)
	})
}

func (p *Publisher) withdrawLeased(ctx context.Context, row store.CloudflareRecord, compromised bool, commit receiptCommit) error {
	if row.State == store.CloudflareWithdrawn && !compromised {
		return nil
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return err
	}
	if t.providerKind != recordKindOf(row) {
		return fmt.Errorf("%s's provider %s is now %s, not %s", row.Name, row.Provider, t.displayName, dnsprovider.DisplayName(recordKindOf(row)))
	}
	if !sameRecordScope(row, t) {
		return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
	}
	if row.State == store.CloudflareWithdrawn {
		// A held receipt can no longer authorize a delete. On emergency
		// fallback, verify the address really is absent before declaring success.
		records, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
		if err != nil {
			return err
		}
		for _, x := range records {
			if x.Type == row.Type && sameCanonicalValue(row.Type, x.Content, row.Content) {
				return p.markEdited(ctx, commit, row, dnsproviders.ErrOwnershipChanged)
			}
		}
		return nil
	}
	if row.State == store.CloudflareChanged && !compromised {
		return dnsproviders.ErrOwnershipChanged
	}
	policy := keepSibling
	if compromised {
		policy = removeCompromised
	}
	delErr := p.removeWithReceipt(ctx, t, row, policy, commit)
	if delErr != nil {
		if errors.Is(delErr, dnsproviders.ErrLastLiveRecord) {
			return delErr
		}
		if errors.Is(delErr, dnsproviders.ErrOwnershipChanged) {
			if t.providerKind == dnsprovider.Cloudflare || compromised {
				return p.markEdited(ctx, commit, row, delErr)
			}
			// C4: Let go of the Hetzner
			// receipt cleanly so automated withdrawal never retries it, keep
			// any backup, leave the live value intact, and record Activity.
			if err := commit(ctx, func(tx *store.Tx) error {
				if err := p.keepBackup(ctx, tx, row.ID); err != nil {
					return err
				}
				return tx.DeleteCloudflareRecord(ctx, row.ID)
			}); err != nil {
				return err
			}
			p.note(ctx, ActionLetGo, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
			return delErr
		}
		if !notFound(delErr) {
			return fmt.Errorf("can't take %s's record of an unhealthy server out at %s: %w", row.Name, t.displayName, delErr)
		}
	}
	if err := commit(ctx, func(tx *store.Tx) error {
		return tx.SetWithdrawal(ctx, row.ID, store.CloudflareWithdrawn, 0, nil, p.now())
	}); err != nil {
		return err
	}
	p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
	return nil
}

// Keep the original address and provider scope even if a later release
// retires its receipt or the server is readdressed.
type emergencyDNSFacts struct {
	Provider, ProviderKind, ZoneID, Name, Type, Content string
}

// A failed emergency withdrawal can leave a compromised server reachable.
// Keep one critical alert per record until a successful retry.
func (p *Publisher) emergencyAlert(ctx context.Context, row store.CloudflareRecord, failed bool) error {
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		a, err := tx.OpenAlertFor(ctx, store.CompromisedDNSAlert, row.ID)
		if err == nil {
			if failed {
				return nil
			}
			return tx.ResolveAlert(ctx, a.ID, p.now(), "", true)
		}
		if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if !failed {
			return nil
		}
		facts, err := json.Marshal(emergencyDNSFacts{row.Provider, recordKindOf(row), row.ZoneID, row.Name, row.Type, row.Content})
		if err != nil {
			return err
		}
		return tx.OpenAlert(ctx, store.Alert{
			Facts: string(facts),
			ID:    ids.New(ids.Alert), RuleID: store.CompromisedDNSAlert, RuleName: "Emergency DNS withdrawal", Thing: row.ID,
			Severity: int32(resourcev1.AlertRule_SEVERITY_CRITICAL), SubjectName: row.Name, ServerID: row.ServerID,
			Title:  "A compromised server may still receive traffic",
			Detail: fmt.Sprintf("Dockwell couldn't withdraw %s from %s. Check the records at %s and remove this address immediately.", row.Content, row.Name, dnsprovider.DisplayName(recordKindOf(row))),
			Path:   "/domains?traffic=" + url.QueryEscape(row.Name), OpenedAt: p.now(),
		})
	})
}

// A conflict ends automatic management. Keep the receipt visible for review.
func (p *Publisher) markEdited(ctx context.Context, commit receiptCommit, row store.CloudflareRecord, cause error) error {
	if err := commit(ctx, func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareChanged, p.now())
	}); err != nil {
		return err
	}
	if row.State != store.CloudflareChanged {
		p.note(ctx, ActionLetGo, row.RouteID, told{Provider: row.Provider, ProviderKind: recordKindOf(row), Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord), Drift: true})
	}
	return cause
}

// PutBack writes a withdrawn record under its new provider ID, once the
// previous address is confirmed absent.
func (p *Publisher) PutBack(ctx context.Context, id string) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if dnsprovider.IsGuarded(row.ProviderKind) {
		return p.GuardedBatch(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Publish, Existing: true}})
	}
	return p.withFleetRecord(ctx, &row, false, func(ctx context.Context, commit receiptCommit) error {
		return p.putBackLeased(ctx, row, commit)
	})
}

func (p *Publisher) putBackLeased(ctx context.Context, row store.CloudflareRecord, commit receiptCommit) error {
	if row.State != store.CloudflareWithdrawn {
		return nil
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return err
	}
	if !sameRecordScope(row, t) {
		return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
	}
	want := dnsproviders.Record{Type: row.Type, Name: row.Name, Content: row.Content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment}
	there, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
	if err != nil {
		return fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, row.Name, err)
	}
	expected := receiptRecord(row)
	for _, x := range there {
		if x.Type != want.Type {
			continue
		}
		if sameCanonicalValue(want.Type, x.Content, want.Content) {
			// A completed withdrawal has no live identity, even when a
			// replacement has the same deterministic Hetzner ID.
			return p.markEdited(ctx, commit, row, dnsproviders.ErrOwnershipChanged)
		}
		if t.providerKind == dnsprovider.Hetzner && want.TTL > 1 {
			// Hetzner's TTL belongs to the whole set. Omit it if even
			// one sibling is not ours, retaining the provider's current TTL.
			if _, err := p.recordedLive(ctx, t, row.RouteID, x); errors.Is(err, dnsproviders.ErrOwnershipChanged) {
				want.TTL = 0
			} else if err != nil {
				return err
			}
		}
	}
	got, err := t.dns.CreateRecord(ctx, t.zone, want)
	if err != nil {
		if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return p.markEdited(ctx, commit, row, err)
		}
		return fmt.Errorf("can't put %s's record of a server that's healthy again back at %s: %w", row.Name, t.displayName, err)
	}
	expected.ID = got.ID
	if !ownsLive(expected, got) {
		return p.markEdited(ctx, commit, row, dnsproviders.ErrOwnershipChanged)
	}
	var saved, orphaned bool
	if err := commit(ctx, func(tx *store.Tx) error {
		current, err := tx.CloudflareRecordByID(ctx, row.ID)
		if errors.Is(err, store.ErrNotFound) {
			// A removal or release took the receipt while the record went back:
			// what was written stays only where something still accounts for it.
			orphaned, err = putBackOrphaned(ctx, tx, row, t, got)
			return err
		}
		if err == nil && (current.RouteID != row.RouteID || current.State != row.State || current.Content != row.Content) {
			return nil
		}
		if err != nil {
			return err
		}
		if row.ID != got.ID {
			if err := tx.DeleteCloudflareRecord(ctx, row.ID); err != nil {
				return err
			}
		}
		next := current
		next.ID, next.ProviderKind, next.Content, next.TTL, next.State, next.CheckedAt, next.CreatedAt = got.ID, t.providerKind, got.Content, got.TTL, store.CloudflarePublished, nil, p.now()
		saved = true
		return saveLive(ctx, tx, expected, next)
	}); err != nil {
		return err
	}
	if orphaned {
		if err := t.deleteOwned(ctx, expected, removeOwned, nil); err != nil && !notFound(err) && !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return fmt.Errorf("can't take back %s's record that went back after its receipt was removed at %s: %w", row.Name, t.displayName, err)
		}
		return nil
	}
	if saved {
		p.note(ctx, ActionRestored, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderCreateRecord)})
	}
	return nil
}

// putBackOrphaned says whether a record PutBack wrote has nothing left that
// accounts for it: no receipt of the route at that value and scope, and no
// address the route handed to the operator (Q6).
func putBackOrphaned(ctx context.Context, tx *store.Tx, row store.CloudflareRecord, t *target, got dnsproviders.Record) (bool, error) {
	rows, err := tx.CloudflareRecordsOf(ctx, row.RouteID)
	if err != nil {
		return false, err
	}
	if slices.ContainsFunc(rows, func(w store.CloudflareRecord) bool {
		return sameRecordScope(w, t) && strings.EqualFold(w.Name, row.Name) && w.Type == row.Type && sameCanonicalValue(w.Type, w.Content, got.Content)
	}) {
		return false, nil
	}
	released, err := tx.ReleasedDNSRecordsOf(ctx, row.RouteID)
	if err != nil {
		return false, err
	}
	return !slices.ContainsFunc(released, func(m store.ReleasedDNSRecord) bool {
		return m.Provider == row.Provider && m.ZoneID == t.zone.ID && strings.EqualFold(m.Name, row.Name) &&
			m.Type == row.Type && sameCanonicalValue(m.Type, m.Address, got.Content)
	}), nil
}

// holdRecord keeps a fleet route's new record of one server, held, writing nothing
// at the DNS provider: the record keeper writes it once that server serves the
// domain, its certificate there (ADR 0120). A step run again finds its row in the
// same provider and zone (H5).
func (p *Publisher) holdRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep, t *target) error {
	r := s.Record
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(ctx, route.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(rows, func(w store.CloudflareRecord) bool {
			return sameRecordScope(w, t) && strings.EqualFold(w.Name, r.Name) && w.Type == r.Type && sameCanonicalValue(r.Type, w.Content, r.Content)
		}) {
			return nil
		}
		now := p.now()
		return saveInactive(ctx, tx, store.CloudflareRecord{
			ID: heldID(route.ID, s.Provider, r), Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: r.Name, Type: r.Type, Content: r.Content,
			Proxied: r.Proxied, TTL: r.TTL, Comment: r.Comment, RouteID: route.ID, ChangeID: changeID, State: store.CloudflareWithdrawn,
			CheckedAt: &now, CreatedAt: now, Fleet: true, ServerID: r.Server,
		})
	})
}

// heldID names a record not yet at its DNS provider, by route, provider, type and content (H5).
func heldID(route, provider string, r *resource.ProviderRecord) string {
	return "held:" + route + ":" + provider + ":" + r.Type + ":" + r.Content
}

// Readdress points a fleet route's record of one server at the address the server
// has now, as it changed (ADR 0120): one at the provider is written there again,
// one held or taken out changes in the store alone.
func (p *Publisher) Readdress(ctx context.Context, id, content string) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if sameCanonicalValue(row.Type, row.Content, content) {
		return nil
	}
	if dnsprovider.IsGuarded(row.ProviderKind) {
		return p.GuardedBatch(ctx, []dnswork.Intent{{Row: row, Goal: dnswork.Readdress, NextValue: content, Existing: true}})
	}
	return p.withFleetRecord(ctx, &row, false, func(ctx context.Context, commit receiptCommit) error {
		newID := id
		savedContent := content
		if row.State != store.CloudflareWithdrawn {
			t, err := p.target(ctx, row.Provider, row.Name)
			if err != nil {
				return err
			}
			if t.providerKind != recordKindOf(row) {
				return fmt.Errorf("%s's provider %s is now %s, not %s", row.Name, row.Provider, t.displayName, dnsprovider.DisplayName(recordKindOf(row)))
			}
			if !sameRecordScope(row, t) {
				return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
			}
			want := dnsproviders.Record{Type: row.Type, Name: row.Name, Content: content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment}
			got, err := t.dns.CreateRecord(ctx, t.zone, want)
			if err != nil {
				return fmt.Errorf("can't point %s's record at its server's new address at %s: %w", row.Name, t.displayName, err)
			}
			want.ID = got.ID
			if !ownsLive(want, got) {
				return dnsproviders.ErrOwnershipChanged
			}
			if err := t.deleteOwned(ctx, receiptRecord(row), removeOwned, nil); err != nil {
				if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
					p.note(ctx, ActionLetGo, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
				} else if !notFound(err) {
					return fmt.Errorf("can't take %s's record of the server's old address out at %s: %w", row.Name, t.displayName, err)
				}
			}
			newID = got.ID
			savedContent = got.Content
		} else if strings.HasPrefix(id, "held:") {
			r := &resource.ProviderRecord{Type: row.Type, Content: content}
			newID = heldID(row.RouteID, row.Provider, r)
		}
		return commit(ctx, func(tx *store.Tx) error { return tx.ReaddressCloudflareRecord(ctx, id, newID, savedContent) })
	})
}
