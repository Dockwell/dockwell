// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

type writeIdentity struct {
	Provider, Kind, ZoneID, OldID string
	Record                        dnsproviders.Record
}

// Bind retry evidence to the exact planned request, including the old ID on
// a replacement. A delete and its subsequent create can fail independently.
func (t *target) writeIntent(routeID, changeID, operation, oldID string, want dnsproviders.Record) (store.DNSWriteIntent, error) {
	b, err := json.Marshal(writeIdentity{t.provider, t.providerKind, t.zone.ID, oldID, want})
	return store.DNSWriteIntent{RouteID: routeID, ChangeID: changeID, Operation: operation, IdentityJSON: string(b)}, err
}

func (p *Publisher) rememberWrite(ctx context.Context, w store.DNSWriteIntent) error {
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		return tx.PutDNSWriteIntent(ctx, w)
	})
}

func (p *Publisher) startedWrite(ctx context.Context, w store.DNSWriteIntent) (bool, error) {
	if w.ChangeID == "" {
		return false, nil
	}
	var found bool
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		found, err = tx.HasDNSWriteIntent(ctx, w)
		return err
	})
	return found, err
}

func (p *Publisher) createWithIntent(ctx context.Context, t *target, w store.DNSWriteIntent, want dnsproviders.Record) (dnsproviders.Record, error) {
	if err := p.rememberWrite(ctx, w); err != nil {
		return dnsproviders.Record{}, err
	}
	got, err := t.dns.CreateRecord(ctx, t.zone, want)
	// A definitive refusal can't have created a record. Never use it as
	// evidence to adopt a later, identical write by the operator.
	var api *dnsproviders.APIError
	if errors.As(err, &api) && api.Status >= 400 && api.Status < 500 && api.Status != http.StatusRequestTimeout {
		clearErr := p.DB.Update(ctx, func(tx *store.Tx) error {
			return tx.DeleteDNSWriteIntent(ctx, w)
		})
		return got, errors.Join(err, clearErr)
	}
	return got, err
}

// recoverCreate is only for an interrupted write with no receipt. Require a
// unique address, including where one of two copies has a different comment.
func (p *Publisher) recoverCreate(ctx context.Context, t *target, w store.DNSWriteIntent, want, live dnsproviders.Record, there []dnsproviders.Record) error {
	started, err := p.startedWrite(ctx, w)
	if err != nil {
		return err
	}
	want.ID = live.ID
	if !started || !ownsLive(want, live) {
		return dnsproviders.ErrOwnershipChanged
	}
	ttl := want.TTL
	if t.providerKind == dnsprovider.Hetzner {
		if ttl <= 1 {
			ttl = live.TTL // zone default
		} else {
			ttl = max(60, ttl)
		}
	}
	if live.TTL != ttl {
		return dnsproviders.ErrOwnershipChanged
	}
	matches := 0
	for _, x := range there {
		if x.Type == want.Type && sameCanonicalValue(want.Type, want.Content, x.Content) {
			matches++
		}
	}
	if matches != 1 {
		return dnsproviders.ErrOwnershipChanged
	}
	return nil
}
