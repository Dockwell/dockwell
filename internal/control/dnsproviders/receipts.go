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
	// held are leases a caller already took for every set Run touches, as
	// drift does for one listing of a zone.
	held *Leases
}

const markerPrefix = "_dockwell-create-"

func marker(r store.CloudflareRecord) Identity { return markerAt(r, 0) }

// markerAt is the create marker at a zone whose provider keeps records for at
// least floor seconds (deSEC's minimum_ttl), as a lower TTL is refused there.
func markerAt(r store.CloudflareRecord, floor int) Identity {
	return Identity{Kind: r.ProviderKind, ZoneID: r.ZoneID, Name: markerPrefix + r.CreateNonce + "." + r.Zone, Type: "TXT", TTL: max(60, floor), Value: r.CreateNonce}
}

// found is a marker as the provider holds it: the nonce alone proves it, and
// its TTL and record ID are what a guarded delete of it compares.
func found(m Identity, s RRSet) (Identity, bool) {
	if !slices.Contains(s.Values, m.Value) {
		return m, false
	}
	m.TTL, m.ProviderID = s.TTL, s.IDs[m.Value]
	return m, true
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
	run := func(ctx context.Context, ls *Leases) error {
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
	}
	if j.held != nil {
		for _, k := range keys {
			if !slices.ContainsFunc(j.held.rows, func(l store.DNSLease) bool { return l.Name == k.Name && l.Type == k.Type }) {
				return store.ErrDNSLease
			}
		}
		return run(ctx, j.held)
	}
	return WithLeases(ctx, j.DB, j.Provider, j.Zone.ID, keys, run)
}

// Drift reconciles each receipt of one zone on its own, against one listing
// of the zone taken under all their leases, where the provider lists a zone in
// one request (deSEC, DigitalOcean): one read a zone a pass, not one a set. It
// returns one error per intent, in order.
func (j Journal) Drift(ctx context.Context, intents []dnswork.Intent) []error {
	errs := make([]error, len(intents))
	lister, ok := j.API.(zoneLister)
	if !ok || len(intents) == 0 {
		for i := range intents {
			errs[i] = j.Run(ctx, intents[i:i+1])
		}
		return errs
	}
	var keys []RRSet
	for i := range intents {
		r := intents[i].Row
		keys = append(keys, setKey(Receipt(r)))
		if r.CreateNonce != "" {
			keys = append(keys, setKey(markerAt(r, j.Zone.MinTTL)))
		}
	}
	err := WithLeases(ctx, j.DB, j.Provider, j.Zone.ID, keys, func(ctx context.Context, ls *Leases) error {
		sets, err := lister.ReadZone(ctx, j.Zone)
		if err != nil {
			return err
		}
		listed := &listed{Guarded: j.API, sets: map[recordKey]RRSet{}}
		for _, s := range sets {
			listed.sets[recordKey{s.Name, s.Type}] = s
		}
		one := j
		one.API, one.held = listed, ls
		for i := range intents {
			errs[i] = one.Run(ctx, intents[i:i+1])
		}
		return nil
	})
	if err != nil {
		for i := range errs {
			errs[i] = err
		}
	}
	return errs
}

// wrapper is a Guarded that adds to another, as drift's listed does: the
// capabilities of what it wraps still count.
type wrapper interface{ unwrap() Guarded }

// isMarkerless says whether a client, or what a wrapper wraps, writes no
// create markers.
func isMarkerless(g Guarded) bool {
	for g != nil {
		if _, ok := g.(markerless); ok {
			return true
		}
		w, ok := g.(wrapper)
		if !ok {
			return false
		}
		g = w.unwrap()
	}
	return false
}

// asCreator finds a client's, or a wrapped client's, ApplyCreated.
func asCreator(g Guarded) (Creator, bool) {
	if c, ok := g.(Creator); ok {
		return c, true
	}
	if w, ok := g.(wrapper); ok {
		inner, ok := asCreator(w.unwrap())
		if !ok {
			return nil, false
		}
		return creatorThrough{w: g, c: inner}, true
	}
	return nil, false
}

// creatorThrough calls a wrapped client's ApplyCreated through its wrapper's
// bookkeeping: drift's listing marks the sets it writes as read afresh.
type creatorThrough struct {
	w Guarded
	c Creator
}

func (c creatorThrough) ApplyCreated(ctx context.Context, z Zone, changes []Change) (map[string]string, error) {
	if l, ok := c.w.(*listed); ok {
		l.wrote(changes)
	}
	return c.c.ApplyCreated(ctx, z, changes)
}

// listed answers reads from one listing of a whole zone taken under the
// leases, until a write through it changes a set, which it then reads afresh.
type listed struct {
	Guarded
	sets  map[recordKey]RRSet
	fresh map[recordKey]bool
}

func (l *listed) unwrap() Guarded { return l.Guarded }

func (l *listed) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	k := recordKey{name, typ}
	if l.fresh[k] {
		return l.Guarded.Read(ctx, z, name, typ)
	}
	if s, ok := l.sets[k]; ok {
		return s, nil
	}
	return RRSet{Name: name, Type: typ}, nil
}

func (l *listed) wrote(changes []Change) {
	if l.fresh == nil {
		l.fresh = map[recordKey]bool{}
	}
	for idx := range changes {
		l.fresh[recordKey{changes[idx].Identity.Name, changes[idx].Identity.Type}] = true
	}
}

func (l *listed) Apply(ctx context.Context, z Zone, changes []Change) error {
	l.wrote(changes)
	return l.Guarded.Apply(ctx, z, changes)
}

func (l *listed) Delete(ctx context.Context, z Zone, id Identity, s RRSet, keepOne bool) error {
	l.wrote([]Change{{Identity: id}})
	return l.Guarded.Delete(ctx, z, id, s, keepOne)
}

func (l *listed) Create(ctx context.Context, z Zone, id Identity, s RRSet) (Identity, error) {
	l.wrote([]Change{{Identity: id}})
	return l.Guarded.Create(ctx, z, id, s)
}

func (l *listed) SetTTL(ctx context.Context, z Zone, id Identity, ttl int, s RRSet) (Identity, error) {
	l.wrote([]Change{{Identity: id}})
	return l.Guarded.SetTTL(ctx, z, id, ttl, s)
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
	m := markerAt(*r, b.Zone.MinTTL)
	if !slices.ContainsFunc(b.ls.rows, func(l store.DNSLease) bool { return l.Name == m.Name && l.Type == m.Type }) {
		return store.ErrDNSLease
	}
	var proof RRSet
	if !isMarkerless(b.API) {
		var err error
		if proof, err = b.read(ctx, m); err != nil {
			return err
		}
	}
	held, landed := found(m, proof)
	switch {
	case landed:
		r.State = store.CloudflarePublished
		r.ForeignValue = false
		// The marker went in the same request, or after the create was
		// answered: the value's record ID is the one Dockwell made.
		r.ProviderRecordID = live.IDs[r.Content]
		b.markers = append(b.markers, held)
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
			r.ProviderRecordID = ""
		}
	}
	markerlessAPI := isMarkerless(b.API)
	if err := b.ls.Commit(ctx, func(tx *store.Tx) error {
		if !markerlessAPI {
			if err := tx.RememberDNSMarker(ctx, *r); err != nil {
				return err
			}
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
			next.ProviderRecordID = ""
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
		r.ProviderRecordID = ""
		m := markerAt(r, b.Zone.MinTTL)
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
		r.ProviderRecordID = ""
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
	// A client that writes no markers has none to check again later.
	markerlessAPI := isMarkerless(b.API)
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
		var created map[string]string
		var err error
		if c, ok := asCreator(b.API); ok {
			created, err = c.ApplyCreated(ctx, b.Zone, b.changes)
		} else {
			err = b.API.Apply(ctx, b.Zone, b.changes)
		}
		// What the provider answered is committed even when the caller has
		// gone: in a context of its own, still fenced by the leases.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err != nil {
			// Where the writes aren't one request, what the provider confirmed
			// before the failure is kept as it landed (DigitalOcean).
			if len(created) > 0 {
				if e := b.ls.Commit(ctx, func(tx *store.Tx) error {
					for i := range b.after {
						r := b.after[i]
						id, ok := created[r.ID]
						if !ok {
							continue
						}
						if r.State == store.CloudflarePublished {
							r.ProviderRecordID = id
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
				}); e != nil {
					return errors.Join(err, e)
				}
			}
			// A definite prerequisite refusal didn't land, nor did a request the
			// budget held back. A transport error leaves the durable intent in
			// place, even if reading the value would succeed.
			if errors.Is(err, ErrRefused) || errors.Is(err, ErrRRSetChanged) || errors.Is(err, ErrLastLiveRecord) || errors.Is(err, ErrNotOurs) || errors.Is(err, ErrBudget) {
				if e := b.ls.Commit(ctx, func(tx *store.Tx) error {
					for idx := range b.before {
						r := b.before[idx]
						if _, landed := created[r.ID]; landed {
							continue
						}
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
				if id := created[r.ID]; id != "" && r.State == store.CloudflarePublished {
					r.ProviderRecordID = id
				}
				if b.before[i].CreateNonce != "" && !markerlessAPI {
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
	if !isMarkerless(b.API) {
		for _, m := range b.markers {
			_ = b.cleanup(ctx, m)
		}
	}
	return nil
}

func (b *batch) cleanup(ctx context.Context, m Identity) error {
	live, err := b.API.Read(ctx, b.Zone, m.Name, m.Type)
	if err != nil {
		return err
	}
	m, ok := found(m, live)
	if !ok {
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
	if isMarkerless(j.API) {
		// No marker was written, so there's none to find or clean up.
		return nil
	}
	m := markerAt(r, j.Zone.MinTTL)
	return WithLeases(ctx, j.DB, j.Provider, j.Zone.ID, []RRSet{setKey(m)}, func(ctx context.Context, ls *Leases) error {
		return (&batch{Journal: j, ls: ls}).cleanup(ctx, m)
	})
}
