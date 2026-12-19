// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// A failed comparison is distinct from an update whose outcome is unknown.
var (
	ErrRefused      = errors.New("the primary refused the DNS change")
	ErrRRSetChanged = errors.New("the DNS record set changed. Check it again before retrying")
	ErrNotOurs      = errors.New("the DNS record no longer matches Dockwell's receipt. Dockwell left it alone. Check the record at the provider")
	ErrUnsure       = errors.New("the primary did not confirm whether Dockwell made this record. Dockwell won't change this record set. Choose Check again in Traffic path")
)

// Identity describes one canonical record and its provider's ownership evidence.
type Identity struct {
	Kind, ZoneID, Name, Type, Value string
	TTL                             int
	ProviderID                      string
}

// Key is the global receipt key, stable across TTL changes and key rotations.
func (id Identity) Key() string {
	key := strings.Join([]string{id.Kind, id.ZoneID, id.Name, id.Type, base64.RawURLEncoding.EncodeToString([]byte(id.Value))}, ":")
	if id.ProviderID != "" {
		key += ":" + id.ProviderID
	}
	return key
}

func (id Identity) notOurs() error {
	return fmt.Errorf("%s %s: %w", id.Name, id.Type, ErrNotOurs)
}

// Receipt reconstructs the identity a write must match.
func Receipt(r store.CloudflareRecord) Identity {
	return Identity{Kind: r.ProviderKind, ZoneID: r.ZoneID, Name: r.Name, Type: r.Type, Value: r.Content, TTL: r.TTL}
}

// RRSet is one authoritative read, including all sibling values.
type RRSet struct {
	Name, Type string
	TTL        int
	Values     []string
	IDs        map[string]string
	// A matching random sibling suggests synthesis. Only an atomic absence
	// prerequisite can distinguish it from an identical explicit record.
	PossibleWildcard bool
}

// Holds requires the original value, TTL and provider ID, when present.
func (s RRSet) Holds(id Identity) bool {
	return s.Name == id.Name && s.Type == id.Type && s.TTL == id.TTL && s.IDs[id.Value] == id.ProviderID && slices.Contains(s.Values, id.Value)
}

// Operation selects a guarded change.
type Operation int

// Operations accepted by Apply.
const (
	AddValue Operation = iota + 1
	RemoveValue
	SetLifetime
)

// Change pairs a single edit with the full set it was based on.
type Change struct {
	Operation Operation
	Identity  Identity
	Expect    RRSet
	KeepOne   bool
	TTL       int
}

// HostScope is the name scope for an unproven add at a host.
const HostScope = "host"

// Scope describes one right at one class of names in a zone.
type Scope struct {
	Zone, Type, Operation, NameScope string
	State                            Have
}

// ScopeResult keeps successful checks separate from an incomplete check.
type ScopeResult struct {
	Checks []Scope
	Err    error
}

// Guarded deliberately conflicts with API.Delete. A client cannot implement both.
type Guarded interface {
	Zones(context.Context) ([]Zone, error)
	Read(context.Context, Zone, string, string) (RRSet, error)
	ReadNames(context.Context, Zone, []string) ([]RRSet, error)
	Create(context.Context, Zone, Identity, RRSet) (Identity, error)
	SetTTL(context.Context, Zone, Identity, int, RRSet) (Identity, error)
	Delete(context.Context, Zone, Identity, RRSet, bool) error
	Apply(context.Context, Zone, []Change) error
	Check(context.Context, []Zone) ScopeResult
}

// Credentials binds the opened provider spec to its stable connection ID.
type Credentials struct {
	ID   string
	Spec *resourcev1.DnsProvider
}

// OpenGuarded opens a client with no access to legacy writes.
func (p *Providers) OpenGuarded(_ context.Context, s Saved) (Guarded, error) {
	c := Credentials{ID: s.ID, Spec: s.Spec}
	if f := p.GuardedFactories[s.Spec.GetProvider()]; f != nil {
		return f(c)
	}
	if s.Spec.GetProvider() != dnsprovider.RFC2136 {
		return nil, fmt.Errorf("%s doesn't support guarded DNS changes", s.Name)
	}
	return NewRFC2136(c)
}

// Held reports the restore barrier for guarded writers.
func (p *Providers) Held(ctx context.Context) (bool, error) {
	var held bool
	err := p.db.View(ctx, func(tx *store.Tx) error { var err error; held, err = tx.DNSWorkHeld(ctx); return err })
	return held, err
}

// CheckGuarded runs only on an explicit administrator check. No write probe
// is needed by a plan. Only the same connection and credential can reuse it.
func (p *Providers) CheckGuarded(ctx context.Context, s Saved) ([]Zone, ScopeResult) {
	api, err := p.OpenGuarded(ctx, s)
	if err != nil {
		return nil, ScopeResult{Err: err}
	}
	zones, err := api.Zones(ctx)
	if err != nil {
		return nil, ScopeResult{Err: err}
	}
	var result ScopeResult
	for _, z := range zones {
		var part ScopeResult
		sets := []RRSet{{}} // Only serial comparisons share a zone key.
		checker := api
		if primary, ok := api.(*RFC2136); ok {
			// Use one random owner name for the three independent no-op updates.
			label := primary.probeName()
			prepared := *primary
			prepared.probeName = func() string { return label }
			for _, typ := range []string{"A", "AAAA", "TXT"} {
				sets = append(sets, RRSet{Name: label + "." + z.Name, Type: typ})
			}
			checker = &prepared
		}
		err = WithLeases(ctx, p.db, s.Name, z.ID, sets, func(ctx context.Context, _ *Leases) error {
			part = checker.Check(ctx, []Zone{z})
			return part.Err
		})
		if err != nil {
			result.Err = err
			break
		}
		result.Checks = append(result.Checks, part.Checks...)
	}
	fp := dnsprovider.CredentialFingerprint(s.Spec)
	err = p.db.Update(ctx, func(tx *store.Tx) error {
		for _, c := range result.Checks {
			if err := tx.PutDNSScope(ctx, store.DNSScope{Connection: s.ID, Fingerprint: fp, Zone: c.Zone, Type: c.Type, Operation: c.Operation, NameScope: c.NameScope, State: int(c.State)}); err != nil {
				return err
			}
		}
		return nil
	})
	result.Err = errors.Join(result.Err, err)
	return zones, result
}

// Leases fences receipt commits for a single zone batch.
type Leases struct {
	db   *store.DB
	rows []store.DNSLease
}

// WithLeases takes all sets in a stable order, retrying contention outside
// the transaction. A waiter never holds a partial batch.
func WithLeases(ctx context.Context, db *store.DB, provider, zoneID string, sets []RRSet, fn func(context.Context, *Leases) error) error {
	if len(sets) == 0 {
		return errors.New("a DNS lease needs a record set")
	}
	keys := slices.Clone(sets)
	slices.SortFunc(keys, func(a, b RRSet) int {
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(a.Type, b.Type)
	})
	keys = slices.CompactFunc(keys, func(a, b RRSet) bool { return a.Name == b.Name && a.Type == b.Type })
	ls := &Leases{db: db}
	holder := cryptorand.Text()
	wait, stop := context.WithTimeoutCause(ctx, 10*time.Second, store.ErrDNSLease)
	defer stop()
	for {
		err := db.Update(wait, func(tx *store.Tx) error {
			ls.rows = ls.rows[:0]
			for _, k := range keys {
				l := store.DNSLease{Provider: provider, ZoneID: zoneID, Name: k.Name, Type: k.Type, Holder: holder}
				if err := tx.TakeDNSLease(wait, &l); err != nil {
					return err
				}
				ls.rows = append(ls.rows, l)
			}
			return tx.ClearExpiredDNSLeases(wait)
		})
		if err == nil {
			break
		}
		if wait.Err() != nil {
			return context.Cause(wait)
		}
		if !errors.Is(err, store.ErrDNSLease) {
			return err
		}
		select {
		case <-wait.Done():
			return context.Cause(wait)
		case <-time.After(50*time.Millisecond + rand.N(100*time.Millisecond)): //nolint:gosec // scheduling jitter only
		}
	}
	defer func() {
		release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		_ = db.Update(release, func(tx *store.Tx) error {
			for _, l := range ls.rows {
				if err := tx.FenceDNSLease(release, l, true); err != nil {
					return err
				}
			}
			return nil
		})
	}()
	ctx, cancel := context.WithDeadline(ctx, ls.rows[0].Until.Add(-10*time.Second))
	defer cancel()
	return fn(ctx, ls)
}

// Commit changes receipts only while every generation still belongs to this holder.
func (ls *Leases) Commit(ctx context.Context, fn func(*store.Tx) error) error {
	return ls.db.Update(ctx, func(tx *store.Tx) error {
		for _, l := range ls.rows {
			if err := tx.FenceDNSLease(ctx, l, false); err != nil {
				return err
			}
		}
		return fn(tx)
	})
}

// ActionResume records who released the restore hold.
const ActionResume = "dns_provider.resume"

// VerifyReceipts reads through a replacement credential, or through every
// restored connection while writers are still fenced out.
func (p *Providers) VerifyReceipts(ctx context.Context, s Saved, rows []store.CloudflareRecord, rotation bool) error {
	api, err := p.OpenGuarded(ctx, s)
	if err != nil {
		return err
	}
	zones, err := api.Zones(ctx)
	if err != nil {
		return err
	}
	for idx := range rows {
		r := rows[idx]
		if r.Provider != s.Name {
			continue
		}
		i := slices.IndexFunc(zones, func(z Zone) bool { return z.ID == r.ZoneID && z.Name == r.Zone })
		if i < 0 {
			return fmt.Errorf("%s still has a %s receipt in %s. Dockwell can't reach it with this key. Keep that zone connected", r.Name, r.Type, r.Zone)
		}
		set, err := api.Read(ctx, zones[i], r.Name, r.Type)
		if err != nil {
			return err
		}
		if rotation && (r.State != store.CloudflareWithdrawn && !set.Holds(Receipt(r)) || r.State == store.CloudflareWithdrawn && slices.Contains(set.Values, r.Content)) {
			return fmt.Errorf("%s's %s record doesn't match the saved receipt. Dockwell can't rotate the key. Check the primary and record first", r.Name, r.Type)
		}
	}
	return nil
}

// Recheck clears an unsure receipt only after its value disappears.
func (p *Providers) Recheck(ctx context.Context, name string) error {
	var rows []store.CloudflareRecord
	if err := p.db.View(ctx, func(tx *store.Tx) error { var err error; rows, err = tx.CloudflareRecordsAll(ctx); return err }); err != nil {
		return err
	}
	for idx := range rows {
		r := rows[idx]
		if (r.Name != name && r.Name != "_acme-challenge."+strings.TrimPrefix(name, "*.")) || !dnsprovider.IsGuarded(r.ProviderKind) || r.State != store.DNSUnsure && r.State != store.DNSWriting {
			continue
		}
		s, err := p.Named(ctx, r.Provider)
		if err != nil {
			return err
		}
		api, err := p.OpenGuarded(ctx, s)
		if err != nil {
			return err
		}
		j := Journal{DB: p.db, API: api, Zone: Zone{ID: r.ZoneID, Name: r.Zone}, Provider: r.Provider}
		if err = j.Run(ctx, []dnswork.Intent{{Row: r, Goal: dnswork.Recheck}}); err != nil && !errors.Is(err, ErrUnsure) {
			return err
		}
	}
	return nil
}
