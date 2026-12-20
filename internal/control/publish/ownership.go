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
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// ownsLive compares an independent receipt or reviewed identity with the
// provider's answer in the pinned zone. Cloudflare IDs survive edits. Hetzner
// IDs include the wire value and comment digest. Neither a label nor a value
// alone proves ownership. TTL is a property of the whole set on Hetzner.
func ownsLive(expected, live dnsproviders.Record) bool {
	return expected.ID != "" && expected.ID == live.ID &&
		strings.EqualFold(expected.Name, live.Name) && expected.Type == live.Type &&
		sameCanonicalValue(expected.Type, expected.Content, live.Content) &&
		expected.Proxied == live.Proxied && expected.Comment == live.Comment
}

func receiptRecord(r store.CloudflareRecord) dnsproviders.Record {
	return dnsproviders.Record{ID: r.ID, Name: r.Name, Type: r.Type, Content: r.Content, Proxied: r.Proxied, Comment: r.Comment, TTL: r.TTL}
}

func reviewedRecord(r dnsproviders.Record) *resource.ProviderRecord {
	return &resource.ProviderRecord{ID: r.ID, Name: r.Name, Type: r.Type, Content: r.Content, Proxied: r.Proxied, Comment: r.Comment, TTL: r.TTL}
}

func plannedRecord(r *resource.ProviderRecord) dnsproviders.Record {
	x := asRecord(r)
	x.ID = r.ID
	return x
}

func (t *target) changedSinceReview(name string) error {
	return fmt.Errorf("%s's record changed at %s after review. Dockwell left it alone. Check the record and plan again", name, t.displayName)
}

// saveLive is the only way to adopt a live record. expected comes from a
// receipt, the reviewed plan, or our own create with its returned ID.
func saveLive(ctx context.Context, tx *store.Tx, expected dnsproviders.Record, row store.CloudflareRecord) error {
	if !ownsLive(expected, receiptRecord(row)) {
		return dnsproviders.ErrOwnershipChanged
	}
	return tx.PutCloudflareRecord(ctx, row)
}

// saveInactive keeps a backup or a held address, never a live receipt.
func saveInactive(ctx context.Context, tx *store.Tx, row store.CloudflareRecord) error {
	if row.Type != store.CloudflarePendingType && row.State != store.CloudflareWithdrawn {
		return dnsproviders.ErrOwnershipChanged
	}
	return tx.PutCloudflareRecord(ctx, row)
}

type deletePolicy int

const (
	removeOwned deletePolicy = iota
	keepSibling
	removeCompromised
)

// deleteOwned is the only provider delete in publish. Read again here, even
// when a caller already read the record to save a backup. Hetzner repeats
// its final value, comment and sibling check under the provider's RRSet lock.
func (t *target) deleteOwned(ctx context.Context, expected dnsproviders.Record, policy deletePolicy, started func(int64) error) error {
	live, err := t.dns.RecordByID(ctx, t.zone, expected.ID)
	if policy == removeCompromised && t.providerKind == dnsprovider.Hetzner && errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		records, readErr := t.dns.RecordsAt(ctx, t.zone, expected.Name)
		if readErr != nil {
			return readErr
		}
		for _, x := range records {
			if dnsproviders.SameHetznerAddressID(expected.ID, x.ID) {
				if err == nil {
					return dnsproviders.ErrOwnershipChanged
				}
				live, err = x, nil
			}
		}
		// Delete rechecks the fresh digest under the RRSet lock.
		expected.ID = live.ID
	}
	if notFound(err) && t.providerKind == dnsprovider.Cloudflare {
		// A replacement at the same address is an edit, not a withdrawal
		// the keeper may later undo.
		records, readErr := t.dns.RecordsAt(ctx, t.zone, expected.Name)
		if readErr != nil {
			return readErr
		}
		if slices.ContainsFunc(records, func(x dnsproviders.Record) bool {
			return x.Type == expected.Type && sameCanonicalValue(x.Type, x.Content, expected.Content)
		}) {
			return dnsproviders.ErrOwnershipChanged
		}
	}
	if err != nil {
		return err
	}
	if policy == removeCompromised && (expected.Type == "A" || expected.Type == "AAAA") {
		// Neither a comment nor proxy mode makes a compromised IP safe.
		expected.Comment, expected.Proxied = live.Comment, live.Proxied
	}
	if !ownsLive(expected, live) {
		return dnsproviders.ErrOwnershipChanged
	}
	if hz, ok := t.dns.(*dnsproviders.Hetzner); ok && started != nil {
		return hz.DeleteTracked(ctx, t.zone, expected.ID, policy == keepSibling, started)
	}
	if policy == keepSibling {
		if guard, ok := t.dns.(dnsproviders.GuardedDeleter); ok {
			return guard.DeleteKeepingOne(ctx, t.zone, expected.ID)
		}
		records, err := t.dns.RecordsAt(ctx, t.zone, expected.Name)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(records, func(x dnsproviders.Record) bool { return ownsLive(expected, x) }) {
			return dnsproviders.ErrOwnershipChanged
		}
		if !slices.ContainsFunc(records, func(x dnsproviders.Record) bool {
			return x.ID != expected.ID && x.Type == expected.Type && !sameCanonicalValue(x.Type, x.Content, expected.Content)
		}) {
			return dnsproviders.ErrLastLiveRecord
		}
	}
	return t.dns.Delete(ctx, t.zone, expected.ID)
}

// recordedLive reads the receipt afresh before accepting a record left by
// a previous attempt. A held or withdrawn row doesn't describe a live write.
func (p *Publisher) recordedLive(ctx context.Context, t *target, routeID string, live dnsproviders.Record) (store.CloudflareRecord, error) {
	var row store.CloudflareRecord
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, live.ID)
		return err
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return row, err
	}
	if err != nil || row.RouteID != routeID || !sameRecordScope(row, t) || row.State == store.CloudflareWithdrawn || row.State == store.CloudflareChanged || !ownsLive(receiptRecord(row), live) {
		return row, dnsproviders.ErrOwnershipChanged
	}
	return row, nil
}

func releasedIdentity(m store.ReleasedDNSRecord) dnsproviders.Record {
	return dnsproviders.Record{ID: m.RecordID, Name: m.Name, Type: m.Type, Content: m.Address, Proxied: m.Proxied, Comment: m.Comment}
}

func liveReceipts(written []store.CloudflareRecord, t *target) func(dnsproviders.Record) *store.CloudflareRecord {
	return func(x dnsproviders.Record) *store.CloudflareRecord {
		for i := range written {
			w := &written[i]
			if w.State != store.CloudflareWithdrawn && w.State != store.CloudflareChanged && sameRecordScope(*w, t) && ownsLive(receiptRecord(*w), x) {
				return w
			}
		}
		return nil
	}
}

func (p *Publisher) checkPendingDeletion(ctx context.Context, t *target, routeID, changeID, id, name string) error {
	return p.DB.View(ctx, func(tx *store.Tx) error {
		backup, err := tx.CloudflareRecordByID(ctx, pending(id))
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if err != nil || backup.Type != store.CloudflarePendingType || backup.RouteID != routeID || backup.ChangeID != changeID || !sameRecordScope(backup, t) || !strings.EqualFold(backup.Name, name) {
			return t.changedSinceReview(name)
		}
		return nil
	})
}
