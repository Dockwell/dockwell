// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource"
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

// Withdraw takes a fleet route's record of one server out at its DNS provider,
// keeping what it was so PutBack writes it again (ADR 0120). Before removing
// automatically, it checks live values at the provider for that pinned zone,
// name, and record family: it never removes an operator-replaced record (H2) and
// never removes the last live value of that family (H4).
func (p *Publisher) Withdraw(ctx context.Context, id string) error {
	return p.withdraw(ctx, id, false)
}

func (p *Publisher) withdraw(ctx context.Context, id string, allowLast bool) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if row.State == store.CloudflareWithdrawn {
		return nil
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return err
	}
	if row.ZoneID != "" && t.zone.ID != row.ZoneID {
		return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
	if err != nil {
		return fmt.Errorf("can't read live records for %s at %s before withdrawal: %w", row.Name, t.displayName, err)
	}
	ownedIdx := -1
	replacedByHand := false
	otherLive := 0
	for i, x := range there {
		if !strings.EqualFold(x.Name, row.Name) || !strings.EqualFold(x.Type, row.Type) {
			continue
		}
		if x.ID == row.ID && x.Content == row.Content && x.Proxied == row.Proxied && x.Comment == row.Comment {
			ownedIdx = i
			continue
		}
		if x.Content == row.Content && x.Comment != row.Comment {
			replacedByHand = true
		}
		otherLive++
	}
	if ownedIdx < 0 {
		if replacedByHand {
			// An operator replaced this address under a different comment (H2):
			// leave it untouched and mark our receipt changed.
			return p.DB.Update(ctx, func(tx *store.Tx) error {
				return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareChanged, p.now())
			})
		}
		// Already absent at the provider.
		if err := p.DB.Update(ctx, func(tx *store.Tx) error {
			return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareWithdrawn, p.now())
		}); err != nil {
			return err
		}
		p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
		return nil
	}
	if !allowLast && otherLive == 0 {
		// Never remove the last live value of this family at the provider,
		// regardless of what local receipts or drift state say (H4).
		return nil
	}
	if err := t.dns.Delete(ctx, t.zone, row.ID); err != nil {
		if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return p.DB.Update(ctx, func(tx *store.Tx) error {
				return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareChanged, p.now())
			})
		}
		if !notFound(err) {
			return fmt.Errorf("can't take %s's record of an unhealthy server out at %s: %w", row.Name, t.displayName, err)
		}
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareWithdrawn, p.now())
	}); err != nil {
		return err
	}
	p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
	return nil
}

// PutBack writes a withdrawn record again, as it was, under the ID the provider
// gives it now, reconciling TTL in place if a partial write left a wrong TTL (M1).
func (p *Publisher) PutBack(ctx context.Context, id string) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if row.State != store.CloudflareWithdrawn {
		return nil
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return err
	}
	if row.ZoneID != "" && t.zone.ID != row.ZoneID {
		return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
	}
	want := dnsproviders.Record{Type: row.Type, Name: row.Name, Content: row.Content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment}
	there, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
	if err != nil {
		return fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, row.Name, err)
	}
	var got dnsproviders.Record
	if i := slices.IndexFunc(there, func(x dnsproviders.Record) bool {
		return x.Type == want.Type && x.Content == want.Content && x.Comment == want.Comment
	}); i >= 0 {
		got = there[i]
		// Reconcile TTL in place if an earlier partial write left a different TTL (M1).
		if !want.Proxied && want.TTL > 0 && got.TTL != want.TTL {
			if ttlUp, ok := t.dns.(dnsproviders.TTLUpdater); ok {
				got, err = ttlUp.ChangeTTL(ctx, t.zone, got, want.TTL)
				if err != nil {
					return fmt.Errorf("can't reconcile TTL for %s at %s: %w", row.Name, t.displayName, err)
				}
			}
		}
	} else if got, err = t.dns.CreateRecord(ctx, t.zone, want); err != nil {
		return fmt.Errorf("can't put %s's record of a server that's healthy again back at %s: %w", row.Name, t.displayName, err)
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteCloudflareRecord(ctx, row.ID); err != nil {
			return err
		}
		next := row
		next.ID, next.TTL, next.State, next.CheckedAt, next.CreatedAt = got.ID, got.TTL, store.CloudflarePublished, nil, p.now()
		return tx.PutCloudflareRecord(ctx, next)
	}); err != nil {
		return err
	}
	p.note(ctx, ActionRestored, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderCreateRecord)})
	return nil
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
			return w.Provider == s.Provider && w.ZoneID == t.zone.ID && strings.EqualFold(w.Name, r.Name) && w.Type == r.Type && w.Content == r.Content
		}) {
			return nil
		}
		now := p.now()
		return tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
			ID: heldID(route.ID, s.Provider, r), Provider: s.Provider, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: r.Name, Type: r.Type, Content: r.Content,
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
// one held or taken out changes in the store alone. It verifies pinned zone and
// ownership comment before removing the old address (H2).
func (p *Publisher) Readdress(ctx context.Context, id, content string) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		return err
	}
	if row.Content == content {
		return nil
	}
	newID := id
	if row.State != store.CloudflareWithdrawn {
		t, err := p.target(ctx, row.Provider, row.Name)
		if err != nil {
			return err
		}
		if row.ZoneID != "" && t.zone.ID != row.ZoneID {
			return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
		}
		got, err := t.dns.CreateRecord(ctx, t.zone, dnsproviders.Record{Type: row.Type, Name: row.Name, Content: content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment})
		if err != nil {
			return fmt.Errorf("can't point %s's record at its server's new address at %s: %w", row.Name, t.displayName, err)
		}
		// Only remove the old record if it still carries our ownership comment (H2).
		if old, readErr := t.dns.RecordByID(ctx, t.zone, row.ID); readErr == nil && old.Comment == row.Comment {
			if err := t.dns.Delete(ctx, t.zone, row.ID); err != nil && !notFound(err) && !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
				return fmt.Errorf("can't take %s's record of the server's old address out at %s: %w", row.Name, t.displayName, err)
			}
		} else if readErr != nil && !notFound(readErr) {
			return fmt.Errorf("can't check %s's old record before removing it at %s: %w", row.Name, t.displayName, readErr)
		}
		newID = got.ID
	} else if strings.HasPrefix(id, "held:") {
		r := &resource.ProviderRecord{Type: row.Type, Content: content}
		newID = heldID(row.RouteID, row.Provider, r)
	}
	return p.DB.Update(ctx, func(tx *store.Tx) error { return tx.ReaddressCloudflareRecord(ctx, id, newID, content) })
}
