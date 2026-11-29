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
	// ActionWithdrawn is a server's record of a fleet route taken out at Cloudflare
	// while the server is unhealthy.
	ActionWithdrawn = "cloudflare.withdrawn"
	// ActionRestored is one put back once its server is healthy again.
	ActionRestored = "cloudflare.restored"
)

// Withdraw takes a fleet route's record of one server out at Cloudflare, keeping
// what it was, so PutBack writes it again (ADR 0120). One already gone at
// Cloudflare is only marked.
func (p *Publisher) Withdraw(ctx context.Context, id string) error {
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
	var api *dnsproviders.APIError
	if err := t.cf.Delete(ctx, t.zone, row.ID); err != nil && (!errors.As(err, &api) || api.Code != 81044) {
		return fmt.Errorf("can't take %s's record of an unhealthy server out at Cloudflare: %w", row.Name, err)
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.MarkCloudflareRecord(ctx, row.ID, store.CloudflareWithdrawn, p.now())
	}); err != nil {
		return err
	}
	p.note(ctx, ActionWithdrawn, row.RouteID, told{Provider: row.Provider, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderDeleteRecord)})
	return nil
}

// PutBack writes a withdrawn record again, as it was, under the ID Cloudflare gives
// it now.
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
	want := dnsproviders.Record{Type: row.Type, Name: row.Name, Content: row.Content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment}
	there, err := t.cf.RecordsAt(ctx, t.zone, row.Name)
	if err != nil {
		return fmt.Errorf("can't read what Cloudflare holds at %s: %w", row.Name, err)
	}
	var got dnsproviders.Record
	if i := slices.IndexFunc(there, func(x dnsproviders.Record) bool {
		return x.Type == want.Type && x.Content == want.Content && x.Comment == want.Comment
	}); i >= 0 {
		got = there[i]
	} else if got, err = t.cf.CreateRecord(ctx, t.zone, want); err != nil {
		return fmt.Errorf("can't put %s's record of a server that's healthy again back at Cloudflare: %w", row.Name, err)
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteCloudflareRecord(ctx, row.ID); err != nil {
			return err
		}
		next := row
		next.ID, next.State, next.CheckedAt, next.CreatedAt = got.ID, store.CloudflarePublished, nil, p.now()
		return tx.PutCloudflareRecord(ctx, next)
	}); err != nil {
		return err
	}
	p.note(ctx, ActionRestored, row.RouteID, told{Provider: row.Provider, Target: row.Zone, Name: row.Name, Action: int(resource.ProviderCreateRecord)})
	return nil
}

// holdRecord keeps a fleet route's new record of one server, held, writing nothing
// at Cloudflare: the record keeper writes it once that server serves the domain,
// its certificate there (ADR 0120). A step run again finds its row.
func (p *Publisher) holdRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep, t *target) error {
	r := s.Record
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsOf(ctx, route.ID)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(rows, func(w store.CloudflareRecord) bool {
			return strings.EqualFold(w.Name, r.Name) && w.Type == r.Type && w.Content == r.Content
		}) {
			return nil
		}
		now := p.now()
		return tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
			ID: heldID(route.ID, r), Provider: s.Provider, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: r.Name, Type: r.Type, Content: r.Content,
			Proxied: r.Proxied, TTL: r.TTL, Comment: r.Comment, RouteID: route.ID, ChangeID: changeID, State: store.CloudflareWithdrawn,
			CheckedAt: &now, CreatedAt: now, Fleet: true, ServerID: r.Server,
		})
	})
}

// heldID names a record not yet at Cloudflare, by its route, type and content.
func heldID(route string, r *resource.ProviderRecord) string {
	return "held:" + route + ":" + r.Type + ":" + r.Content
}

// Readdress points a fleet route's record of one server at the address the server
// has now, as it changed (ADR 0120): one at Cloudflare is written there again, one
// held or taken out changes in the store alone.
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
		got, err := t.cf.CreateRecord(ctx, t.zone, dnsproviders.Record{Type: row.Type, Name: row.Name, Content: content, Proxied: row.Proxied, TTL: row.TTL, Comment: row.Comment})
		if err != nil {
			return fmt.Errorf("can't point %s's record at its server's new address at Cloudflare: %w", row.Name, err)
		}
		var api *dnsproviders.APIError
		if err := t.cf.Delete(ctx, t.zone, row.ID); err != nil && (!errors.As(err, &api) || api.Code != 81044) {
			return fmt.Errorf("can't take %s's record of the server's old address out at Cloudflare: %w", row.Name, err)
		}
		newID = got.ID
	} else if strings.HasPrefix(id, "held:") {
		r := &resource.ProviderRecord{Type: row.Type, Content: content}
		newID = heldID(row.RouteID, r)
	}
	return p.DB.Update(ctx, func(tx *store.Tx) error { return tx.ReaddressCloudflareRecord(ctx, id, newID, content) })
}
