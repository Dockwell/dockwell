// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/store"
)

// Journal shares crash recovery between publishing and DNS-01.
type Journal struct {
	DB       *store.DB
	API      Guarded
	Zone     Zone
	Provider string
	Changed  func(context.Context, store.CloudflareRecord)
}

const markerPrefix = "_dockwell-create-"

func marker(r store.CloudflareRecord) Identity {
	return Identity{Kind: r.ProviderKind, ZoneID: r.ZoneID, Name: markerPrefix + r.CreateNonce + "." + r.Zone, Type: "TXT", TTL: 60, Value: r.CreateNonce}
}
func setKey(id Identity) RRSet { return RRSet{Name: id.Name, Type: id.Type} }

// Run leases every affected set before deciding which changes are still needed.
func (j Journal) Run(ctx context.Context, intents []dnswork.Intent) error {
	if len(intents) == 0 {
		return nil
	}
	var keys []RRSet
	attempts := slices.Clone(intents)
	for i := range attempts {
		r := &attempts[i].Row
		if r.ZoneID != j.Zone.ID || r.Zone != j.Zone.Name || r.Provider != j.Provider {
			return Receipt(*r).notOurs()
		}
		keys = append(keys, setKey(Receipt(*r)))
		if r.CreateNonce != "" {
			keys = append(keys, setKey(marker(*r)))
		}
		if attempts[i].Goal == dnswork.Publish || attempts[i].Goal == dnswork.Readdress {
			r.CreateNonce = strings.ToLower(rand.Text())
			keys = append(keys, setKey(marker(*r)))
		}
	}
	return WithLeases(ctx, j.DB, j.Provider, j.Zone.ID, keys, func(ctx context.Context, ls *Leases) error {
		b := batch{Journal: j, ls: ls, sets: map[recordKey]RRSet{}, known: map[string]store.CloudflareRecord{}}
		var rows []store.CloudflareRecord
		if err := j.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			rows, err = tx.CloudflareRecordsInProvider(ctx, j.Provider, j.Zone.ID)
			return err
		}); err != nil {
			return err
		}
		for idx := range rows {
			row := rows[idx]
			b.known[row.ID] = row
		}
		for idx := range attempts {
			intent := attempts[idx]
			// A plan made before the hold didn't lease the original marker.
			// Only a caller carrying that nonce can reconcile the attempt.
			if old := b.known[intent.Row.ID]; old.State == store.DNSUnsure && old.CreateNonce != intents[idx].Row.CreateNonce {
				return ErrUnsure
			}
			if err := b.plan(ctx, intent); err != nil {
				return err
			}
		}
		return b.send(ctx)
	})
}

type (
	recordKey struct{ name, typ string }
	batch     struct {
		Journal
		ls            *Leases
		sets          map[recordKey]RRSet
		known         map[string]store.CloudflareRecord
		changes       []Change
		before, after []store.CloudflareRecord
		markers       []Identity
	}
)

func (b *batch) read(ctx context.Context, id Identity) (RRSet, error) {
	k := recordKey{id.Name, id.Type}
	if s, ok := b.sets[k]; ok {
		return s, nil
	}
	s, err := b.API.Read(ctx, b.Zone, id.Name, id.Type)
	if err == nil {
		b.sets[k] = s
	}
	return s, err
}

func (b *batch) save(ctx context.Context, r store.CloudflareRecord) error {
	err := b.ls.Commit(ctx, func(tx *store.Tx) error {
		if r.State == "" {
			return tx.DeleteCloudflareRecord(ctx, r.ID)
		}
		return tx.PutCloudflareRecord(ctx, r)
	})
	if err == nil {
		b.known[r.ID] = r
		if r.State == store.CloudflareChanged && b.Changed != nil {
			b.Changed(ctx, r)
		}
	}
	return err
}

// recoverCreate keeps the original nonce across transport failures and holds.
// Only the marker from this attempt can establish ownership.
func (b *batch) recoverCreate(ctx context.Context, r *store.CloudflareRecord, live RRSet, goal string) error {
	if r.CreateNonce == "" {
		r.State = store.DNSUnsure
		return b.save(ctx, *r)
	}
	m := marker(*r)
	if !slices.ContainsFunc(b.ls.rows, func(l store.DNSLease) bool { return l.Name == m.Name && l.Type == m.Type }) {
		return store.ErrDNSLease
	}
	proof, err := b.read(ctx, m)
	if err != nil {
		return err
	}
	switch {
	case proof.Holds(m):
		r.State = store.CloudflarePublished
		r.ForeignValue = false
		b.markers = append(b.markers, m)
	case r.State == store.DNSUnsure:
		return nil
	case r.AttemptUntil == nil || time.Now().Before(r.AttemptUntil.Add(2*time.Minute)):
		return ErrUnsure
	case slices.Contains(live.Values, r.Content) || len(proof.Values) > 0:
		r.State = store.DNSUnsure
	default:
		r.State = ""
		if r.Fleet && goal != dnswork.Remove {
			r.State = store.CloudflareWithdrawn
		}
	}
	if err := b.ls.Commit(ctx, func(tx *store.Tx) error {
		if err := tx.RememberDNSMarker(ctx, *r); err != nil {
			return err
		}
		if r.State != store.DNSUnsure {
			r.CreateNonce = ""
			r.AttemptUntil = nil
		}
		if r.State == "" {
			return tx.DeleteCloudflareRecord(ctx, r.ID)
		}
		return tx.PutCloudflareRecord(ctx, *r)
	}); err != nil {
		return err
	}
	b.known[r.ID] = *r
	return nil
}

func (b *batch) reconcile(ctx context.Context, r *store.CloudflareRecord, live RRSet, goal string) error {
	id := Receipt(*r)
	if r.State == store.DNSWriting || r.State == store.DNSUnsure && r.CreateNonce != "" {
		if err := b.recoverCreate(ctx, r, live, goal); err != nil || r.State == "" {
			return err
		}
	}
	if r.State == store.CloudflareWithdrawing {
		if !slices.Contains(live.Values, id.Value) {
			r.State = store.CloudflareWithdrawn
			if err := b.save(ctx, *r); err != nil {
				return err
			}
		}
	}
	if r.State == store.DNSUnsure {
		if goal == dnswork.Remove || goal == dnswork.Recheck && !slices.Contains(live.Values, id.Value) {
			r.State = ""
			r.CreateNonce = ""
			r.AttemptUntil = nil
			if goal == dnswork.Recheck && r.Fleet {
				r.State = store.CloudflareWithdrawn
			}
			return b.save(ctx, *r)
		}
		return ErrUnsure
	}
	if r.State == store.CloudflarePublished || r.State == store.CloudflareWithdrawing {
		if !live.Holds(id) {
			r.State = store.CloudflareChanged
			if err := b.save(ctx, *r); err != nil {
				return err
			}
		}
	}
	if r.State == store.CloudflareChanged {
		if goal == dnswork.Remove {
			r.State = ""
			return b.save(ctx, *r)
		}
		if goal == dnswork.Inspect || goal == dnswork.Recheck {
			return nil
		}
		return id.notOurs()
	}
	return nil
}

func (b *batch) hasPublishedSibling(id Identity) bool {
	for k := range b.known {
		r := b.known[k]
		if r.Name == id.Name && r.Type == id.Type && r.State == store.CloudflarePublished {
			return true
		}
	}
	return false
}

func (b *batch) plan(ctx context.Context, in dnswork.Intent) error {
	r := in.Row
	id := Receipt(r)
	if r.ID != id.Key() {
		return id.notOurs()
	}
	old, exists := b.known[r.ID]
	if exists && (old.RouteID != r.RouteID || Receipt(old).Key() != r.ID) {
		return id.notOurs()
	}
	if in.Existing && (!exists || old.ServerID != r.ServerID || old.ChangeID != r.ChangeID) {
		return id.notOurs()
	}
	if exists && in.Goal == dnswork.Remove && in.Row.ChangeID != old.ChangeID {
		return id.notOurs()
	}
	if !exists && in.Goal != dnswork.Publish && in.Goal != dnswork.Hold {
		return nil
	}

	live, err := b.read(ctx, id)
	if err != nil {
		return err
	}
	nonce := r.CreateNonce
	if exists {
		r = old
		id = Receipt(r)
		if err := b.reconcile(ctx, &r, live, in.Goal); err != nil {
			return err
		}
		if r.State == "" || r.State == store.CloudflareChanged {
			return nil
		}
		if in.Goal == dnswork.Readdress {
			// This pair is one intent even when a larger batch is split.
			if r.State != store.CloudflarePublished && r.State != store.CloudflareWithdrawn || !r.Fleet {
				return id.notOurs()
			}
			next := r
			next.Content = in.NextValue
			next.ID = Receipt(next).Key()
			if next.ID == r.ID {
				return nil
			}
			if _, exists := b.known[next.ID]; exists {
				return Receipt(next).notOurs()
			}
			next.State = ""
			next.ForeignValue = false
			next.CreateNonce = nonce
			goal := dnswork.Publish
			if r.State == store.CloudflareWithdrawn {
				goal = dnswork.Hold
			}
			if err := b.plan(ctx, dnswork.Intent{Row: next, Goal: goal}); err != nil {
				return err
			}
			in.Goal = dnswork.Remove
		}
		if r.State == store.CloudflareWithdrawing && in.Goal != dnswork.Remove {
			in.Goal = dnswork.Withdraw
		}
	}
	if in.Goal == dnswork.Inspect || in.Goal == dnswork.Recheck || exists && in.Goal == dnswork.Hold {
		return nil
	}
	if in.Goal == dnswork.Remove && r.State == store.CloudflareWithdrawn {
		r.State = ""
		return b.save(ctx, r)
	}
	for idx := range b.known {
		other := b.known[idx]
		if other.Name != r.Name || other.Type != r.Type || other.ID == r.ID {
			continue
		}
		// Domain removal may still retire proven siblings beside an
		// uncertain value. No other write is allowed there.
		if in.Goal == dnswork.Remove && other.State != store.DNSWriting {
			continue
		}
		switch other.State {
		case store.DNSUnsure, store.DNSWriting:
			return ErrUnsure
		case store.CloudflareChanged:
			return id.notOurs()
		}
	}
	switch in.Goal {
	case dnswork.Publish, dnswork.Hold:
		if exists && r.State == store.CloudflarePublished {
			return nil
		}
		// Never add alongside a possible synthesized set. If the name really
		// exists, the primary rejects RRsetNotUsed without changing anything.
		if live.PossibleWildcard && !b.hasPublishedSibling(id) {
			live.Values = nil
			live.TTL = 0
		}
		if slices.Contains(live.Values, r.Content) {
			if exists {
				r.ForeignValue = true
				if err := b.save(ctx, r); err != nil {
					return err
				}
			}
			return fmt.Errorf("%s already has a %s record for %s that Dockwell didn't make. Dockwell left it alone. Remove it at the DNS provider: %w", r.Name, r.Type, r.Content, ErrNotOurs)
		}
		if r.Type != "TXT" {
			for _, v := range live.Values {
				sibling := id
				sibling.Value = v
				receipt, ok := b.known[sibling.Key()]
				if !ok || receipt.State != store.CloudflarePublished || !live.Holds(Receipt(receipt)) {
					return fmt.Errorf("%s %s for %s: %w", r.Name, r.Type, v, ErrNotOurs)
				}
			}
		} else if len(live.Values) > 0 {
			r.TTL = live.TTL
			id.TTL = live.TTL
		}
		if in.Goal == dnswork.Hold {
			r.State = store.CloudflareWithdrawn
			return b.save(ctx, r)
		}
		until, _ := ctx.Deadline()
		r.CreateNonce = nonce
		r.AttemptUntil = &until
		r.State = store.DNSWriting
		r.ForeignValue = false
		m := marker(r)
		b.changes = append(b.changes, Change{Operation: AddValue, Identity: id, Expect: live}, Change{Operation: AddValue, Identity: m, Expect: setKey(m)})
		b.markers = append(b.markers, m)
		b.before = append(b.before, r)
		r.State = store.CloudflarePublished
		now := time.Now()
		r.CheckedAt = &now
		r.CreateNonce = ""
		r.AttemptUntil = nil
	case dnswork.Withdraw, dnswork.Remove:
		if r.State == store.CloudflareWithdrawn {
			return nil
		}
		if r.State != store.CloudflarePublished && r.State != store.CloudflareWithdrawing {
			return id.notOurs()
		}
		if in.KeepOne && len(live.Values) < 2 && !slices.ContainsFunc(b.changes, func(c Change) bool {
			return c.Operation == AddValue && c.Identity.Name == id.Name && c.Identity.Type == id.Type
		}) {
			return ErrLastLiveRecord
		}
		b.changes = append(b.changes, Change{Operation: RemoveValue, Identity: id, Expect: live, KeepOne: in.KeepOne})
		r.State = store.CloudflareWithdrawing
		now := time.Now()
		r.CheckedAt = &now
		b.before = append(b.before, r)
		r.State = store.CloudflareWithdrawn
		if in.Goal == dnswork.Remove {
			r.State = ""
		}
	default:
		return id.notOurs()
	}
	b.after = append(b.after, r)
	return nil
}

func (b *batch) send(ctx context.Context) error {
	if len(b.changes) > 0 {
		if err := b.ls.Commit(ctx, func(tx *store.Tx) error {
			for idx := range b.before {
				r := b.before[idx]
				if err := tx.PutCloudflareRecord(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
		err := b.API.Apply(ctx, b.Zone, b.changes)
		if err != nil {
			// A definite prerequisite refusal didn't land. A transport error leaves
			// the durable intent in place, even if reading the value would succeed.
			if errors.Is(err, ErrRefused) || errors.Is(err, ErrRRSetChanged) || errors.Is(err, ErrLastLiveRecord) || errors.Is(err, ErrNotOurs) {
				if e := b.ls.Commit(ctx, func(tx *store.Tx) error {
					for idx := range b.before {
						r := b.before[idx]
						previous, ok := b.known[r.ID]
						if ok {
							if err := tx.PutCloudflareRecord(ctx, previous); err != nil {
								return err
							}
						} else if err := tx.DeleteCloudflareRecord(ctx, r.ID); err != nil {
							return err
						}
					}
					return nil
				}); e != nil {
					return e
				}
			}
			return err
		}
		if err := b.ls.Commit(ctx, func(tx *store.Tx) error {
			for i := range b.after {
				r := b.after[i]
				if b.before[i].CreateNonce != "" {
					if err := tx.RememberDNSMarker(ctx, b.before[i]); err != nil {
						return err
					}
				}
				if r.State == "" {
					if err := tx.DeleteCloudflareRecord(ctx, r.ID); err != nil {
						return err
					}
				} else if err := tx.PutCloudflareRecord(ctx, r); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	for _, m := range b.markers {
		_ = b.cleanup(ctx, m)
	}
	return nil
}

func (b *batch) cleanup(ctx context.Context, m Identity) error {
	live, err := b.API.Read(ctx, b.Zone, m.Name, m.Type)
	if err != nil {
		return err
	}
	if !live.Holds(m) {
		return nil
	}
	if err := b.API.Delete(ctx, b.Zone, m, live, false); err != nil {
		return err
	}
	return b.ls.Commit(ctx, func(tx *store.Tx) error { return tx.ForgetDNSMarker(ctx, m.Value) })
}

// CheckMarker reconciles a late proof through the normal fenced commit before
// cleanup. A superseded attempt cannot authorize a newer receipt at the same ID.
func (j Journal) CheckMarker(ctx context.Context, r store.CloudflareRecord) error {
	var current store.CloudflareRecord
	err := j.DB.View(ctx, func(tx *store.Tx) error {
		var e error
		current, e = tx.CloudflareRecordByID(ctx, r.ID)
		return e
	})
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil && current.CreateNonce == r.CreateNonce && (current.State == store.DNSWriting || current.State == store.DNSUnsure) {
		return j.Run(ctx, []dnswork.Intent{{Row: current, Goal: dnswork.Inspect}})
	}
	m := marker(r)
	return WithLeases(ctx, j.DB, j.Provider, j.Zone.ID, []RRSet{setKey(m)}, func(ctx context.Context, ls *Leases) error {
		return (&batch{Journal: j, ls: ls}).cleanup(ctx, m)
	})
}
