// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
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

// sameRecordScope reports whether a saved receipt w belongs to the same
// provider/zone scope as target t. Cloudflare matches by zone ID across
// Cloudflare connections as on main (C5); Hetzner and cross-provider cutovers
// require matching both provider name and zone ID.
func (p *Publisher) sameRecordScope(ctx context.Context, w store.CloudflareRecord, t *target) bool {
	if w.Provider == t.provider {
		return w.ZoneID == "" || t.zone.ID == "" || w.ZoneID == t.zone.ID
	}
	if t.providerKind == dnsprovider.Cloudflare && t.zone.ID != "" && w.ZoneID == t.zone.ID {
		return p.providerKindOf(ctx, w.Provider) == dnsprovider.Cloudflare
	}
	return false
}

// Withdraw takes a fleet route's record of one server out at its DNS provider,
// keeping what it was so PutBack writes it again (ADR 0120).
//
// Cloudflare keeps main's withdrawal behavior (C5). On Hetzner, deletion goes
// through GuardedDeleter.DeleteKeepingOne so ownership comment verification and
// the keep-one sibling check come from the exact same final RRSet read (C2);
// if an operator edited the record's comment, Dockwell lets go cleanly, emits
// ActionLetGo, leaves the live value untouched, and returns ErrOwnershipChanged
// so automated withdrawal stops retrying it (C4).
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
	// Cloudflare keeps main's withdrawal path (C5).
	if t.providerKind != dnsprovider.Hetzner {
		if err := t.dns.Delete(ctx, t.zone, row.ID); err != nil && !notFound(err) {
			return fmt.Errorf("can't take %s's record of an unhealthy server out at %s: %w", row.Name, t.displayName, err)
		}
		if err := p.DB.Update(ctx, func(tx *store.Tx) error {
			return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareWithdrawn, p.now())
		}); err != nil {
			return err
		}
		p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
		return nil
	}
	if row.ZoneID != "" && t.zone.ID != row.ZoneID {
		return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
	}
	var delErr error
	if !allowLast {
		if guarded, ok := t.dns.(dnsproviders.GuardedDeleter); ok {
			delErr = guarded.DeleteKeepingOne(ctx, t.zone, row.ID)
		} else {
			delErr = t.dns.Delete(ctx, t.zone, row.ID)
		}
	} else {
		delErr = t.dns.Delete(ctx, t.zone, row.ID)
	}
	if delErr != nil {
		if errors.Is(delErr, dnsproviders.ErrLastLiveRecord) {
			return delErr
		}
		if errors.Is(delErr, dnsproviders.ErrOwnershipChanged) {
			// C4: Operator edited the live record's comment. Let go of our
			// receipt cleanly so automated withdrawal never retries it, keep
			// any backup, leave the live value intact, and record Activity.
			if err := p.DB.Update(ctx, func(tx *store.Tx) error {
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
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareWithdrawn, p.now())
	}); err != nil {
		return err
	}
	p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
	return nil
}

// ConfirmPublished verifies against the provider that a fleet route's published
// receipt is actually live in its pinned zone before retiring a source provider
// during a make-before-break provider cutover (C1).
func (p *Publisher) ConfirmPublished(ctx context.Context, id string) (bool, error) {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return false, nil
		}
		return false, err
	}
	if row.State != store.CloudflarePublished {
		return false, nil
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return false, err
	}
	if row.ZoneID != "" && t.zone.ID != row.ZoneID {
		return false, nil
	}
	got, err := t.dns.RecordByID(ctx, t.zone, row.ID)
	if err != nil {
		if notFound(err) || errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return false, nil
		}
		return false, err
	}
	return got.Type == row.Type && sameCanonicalValue(row.Type, got.Content, row.Content), nil
}

// RetireSource removes a source-provider fleet record after the destination
// provider is confirmed live during a make-before-break provider cutover,
// restoring any pre-existing backup in its original provider and zone. If
// removal fails transiently, the row stays in the store so the next keeper tick
// resumes retirement automatically (C1).
func (p *Publisher) RetireSource(ctx context.Context, id string) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, id)
		return err
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	t, err := p.target(ctx, row.Provider, row.Name)
	if err != nil {
		return err
	}
	if row.ZoneID != "" && t.zone.ID != row.ZoneID {
		return fmt.Errorf("%s is in another zone at %s than when the source fleet record was created", row.Name, t.displayName)
	}
	hetzner := t.providerKind == dnsprovider.Hetzner
	letGo := false
	if row.State != store.CloudflareWithdrawn {
		there, readErr := t.dns.RecordByID(ctx, t.zone, row.ID)
		switch {
		case errors.Is(readErr, dnsproviders.ErrOwnershipChanged):
			letGo = true
		case notFound(readErr):
		case readErr != nil:
			return fmt.Errorf("can't read %s's source record at %s before retiring it: %w", row.Name, t.displayName, readErr)
		case there.Type != row.Type || !sameCanonicalValue(row.Type, there.Content, row.Content) || there.Proxied != row.Proxied || (hetzner && there.Comment != row.Comment):
			letGo = true
		default:
			if err := t.dns.Delete(ctx, t.zone, row.ID); err != nil {
				if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
					letGo = true
				} else if !notFound(err) {
					return fmt.Errorf("can't retire %s's source record at %s: %w", row.Name, t.displayName, err)
				}
			}
		}
	}
	if letGo {
		if err := p.DB.Update(ctx, func(tx *store.Tx) error {
			if err := p.keepBackup(ctx, tx, row.ID); err != nil {
				return err
			}
			return tx.DeleteCloudflareRecord(ctx, row.ID)
		}); err != nil {
			return err
		}
		p.note(ctx, ActionLetGo, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
		return nil
	}
	// Restore any pre-existing hand-made backup in its own original provider and zone (C1).
	restored := false
	keepBackupRow := false
	if row.Replaced != "" {
		var old dnsproviders.Record
		if json.Unmarshal([]byte(row.Replaced), &old) == nil {
			there, readErr := t.dns.RecordsAt(ctx, t.zone, old.Name)
			if readErr != nil {
				return fmt.Errorf("can't check %s at %s before restoring its backup: %w", old.Name, t.displayName, readErr)
			}
			if slices.ContainsFunc(there, func(x dnsproviders.Record) bool { return addressLike(x.Type) }) {
				keepBackupRow = true
			} else if _, err := t.dns.CreateRecord(ctx, t.zone, old); err != nil {
				if conflict(err) {
					keepBackupRow = true
				} else {
					return fmt.Errorf("can't put back %s's backup at %s: %w", old.Name, t.displayName, err)
				}
			} else {
				restored = true
			}
		}
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		if keepBackupRow {
			if err := p.keepBackup(ctx, tx, row.ID); err != nil {
				return err
			}
		}
		return tx.DeleteCloudflareRecord(ctx, row.ID)
	}); err != nil {
		return err
	}
	p.note(ctx, ActionWrite, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
	if restored {
		p.note(ctx, ActionWrite, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderRestoreRecord)})
	} else if keepBackupRow {
		p.note(ctx, ActionKept, row.RouteID, told{Provider: row.Provider, ProviderKind: t.providerKind, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderRestoreRecord)})
	}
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
		return x.Type == want.Type && sameCanonicalValue(want.Type, x.Content, want.Content) && x.Comment == want.Comment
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
		next.ID, next.Content, next.TTL, next.State, next.CheckedAt, next.CreatedAt = got.ID, got.Content, got.TTL, store.CloudflarePublished, nil, p.now()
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
			return p.sameRecordScope(ctx, w, t) && strings.EqualFold(w.Name, r.Name) && w.Type == r.Type && sameCanonicalValue(r.Type, w.Content, r.Content)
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
// one held or taken out changes in the store alone. Cloudflare keeps main's
// behavior (C5); Hetzner verifies pinned zone and ownership comment before
// removing the old address (H2, C4).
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
	newID := id
	savedContent := content
	if row.State != store.CloudflareWithdrawn {
		t, err := p.target(ctx, row.Provider, row.Name)
		if err != nil {
			return err
		}
		if t.providerKind == dnsprovider.Hetzner && row.ZoneID != "" && t.zone.ID != row.ZoneID {
			return fmt.Errorf("%s is in another zone at %s than when the fleet record was created", row.Name, t.displayName)
		}
		got, err := t.dns.CreateRecord(ctx, t.zone, dnsproviders.Record{Type: row.Type, Name: row.Name, Content: content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment})
		if err != nil {
			return fmt.Errorf("can't point %s's record at its server's new address at %s: %w", row.Name, t.displayName, err)
		}
		if err := t.dns.Delete(ctx, t.zone, row.ID); err != nil {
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
	return p.DB.Update(ctx, func(tx *store.Tx) error { return tx.ReaddressCloudflareRecord(ctx, id, newID, savedContent) })
}
