// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	cryptorand "crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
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
// It leaves out the provider's record ID: a receipt is written, in writing,
// before the provider answers with one, and the ID it then gets is kept beside
// it (store.CloudflareRecord.ProviderRecordID) and compared by every write.
func (id Identity) Key() string {
	return strings.Join([]string{id.Kind, id.ZoneID, id.Name, id.Type, base64.RawURLEncoding.EncodeToString([]byte(id.Value))}, ":")
}

func (id Identity) notOurs() error {
	return fmt.Errorf("%s %s: %w", id.Name, id.Type, ErrNotOurs)
}

// Receipt reconstructs the identity a write must match.
func Receipt(r store.CloudflareRecord) Identity {
	return Identity{Kind: r.ProviderKind, ZoneID: r.ZoneID, Name: r.Name, Type: r.Type, Value: r.Content, TTL: r.TTL, ProviderID: r.ProviderRecordID}
}

// RRSet is one authoritative read, including all sibling values.
type RRSet struct {
	Name, Type string
	TTL        int
	Values     []string
	IDs        map[string]string
	// Route 53 compares the DELETE against the original set. Keep any
	// noncanonical address spellings separate from receipt identities.
	rawAddresses map[string]string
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

// Creator is a provider whose creates answer with its own record ID
// (DigitalOcean). ApplyCreated is Apply, and also says which ID each created
// identity got, by its Key, so its receipt keeps the ID later writes compare.
type Creator interface {
	ApplyCreated(context.Context, Zone, []Change) (map[string]string, error)
}

// zoneLister reads every RRset of a zone in one listing, which drift uses
// where a provider counts requests (deSEC, DigitalOcean).
type zoneLister interface {
	ReadZone(context.Context, Zone) ([]RRSet, error)
}

// probingClient writes its check's probes at a fresh name of each type it
// lists, which the check leases first.
type probingClient interface {
	Guarded
	withProbe(label string) Guarded
	probeTypes() []string
	nextProbe() string
}

// zoneFinder lists every zone a token reaches, before any are picked.
type zoneFinder interface {
	FindZones(context.Context) ([]string, error)
}

// ErrZonesUnlisted is a token its provider won't list zones for, such as a
// deSEC token restricted by policies: the sheet takes the zones' names instead.
var ErrZonesUnlisted = errors.New("the provider doesn't list domains for this token. Enter the domains it writes in")

// ErrBadToken is a token the provider doesn't take.
var ErrBadToken = errors.New("the provider doesn't take this token")

// FindGuardedZones lists the zones a REST guarded provider's token reaches,
// for the sheet to offer before any are picked. It writes nothing.
func (p *Providers) FindGuardedZones(ctx context.Context, s Saved) ([]string, error) {
	ctx = EnsureShare(ctx, ShareOther)
	api, err := p.OpenGuarded(ctx, s)
	if err != nil {
		return nil, err
	}
	f, ok := api.(zoneFinder)
	if !ok {
		return nil, ErrZonesUnlisted
	}
	return f.FindZones(ctx)
}

// markerless is a provider whose writes aren't one request, so a create
// marker proves nothing: a lost answer is held as unsure (DigitalOcean).
type markerless interface{ noCreateMarker() }

// What a check says of a token's own rights, kept as a scope result with no
// zone: whether it can make or manage tokens (DnsProviderInfo.makes_tokens_reason).
const (
	TokenScopeType    = "token"
	TokenScopeManage  = "manage"
	TokenScopeAccount = "account"
)

// Credentials binds the opened provider spec to its stable connection ID.
type Credentials struct {
	ID   string
	Spec *resourcev1.DnsProvider
}

// OpenGuarded opens a client with no access to legacy writes. A counted
// client (deSEC, DigitalOcean or Route 53) spends the share named on ctx at its entry
// point, for every request it makes that doesn't name another.
func (p *Providers) OpenGuarded(ctx context.Context, s Saved) (Guarded, error) {
	return p.openGuarded(ctx, s, false)
}

func (p *Providers) openGuarded(ctx context.Context, s Saved, check bool) (Guarded, error) {
	c := Credentials{ID: s.ID, Spec: s.Spec}
	if f := p.GuardedFactories[s.Spec.GetProvider()]; f != nil {
		return f(c)
	}
	switch s.Spec.GetProvider() {
	case dnsprovider.RFC2136:
		return NewRFC2136(c)
	case dnsprovider.Route53:
		if _, err := openShare(ctx); err != nil {
			return nil, err
		}
		return p.route53.open(ctx, c, p.Endpoints[dnsprovider.Route53], p.Budget(), check)
	case dnsprovider.DeSEC, dnsprovider.DigitalOcean:
		share, err := openShare(ctx)
		if err != nil {
			return nil, err
		}
		if s.Spec.GetProvider() == dnsprovider.DeSEC {
			d, err := NewDeSEC(c, p.Endpoints[dnsprovider.DeSEC], p.Budget())
			if err == nil {
				d.g.share = share
			}
			return d, err
		}
		d, err := NewDigitalOcean(c, p.Endpoints[dnsprovider.DigitalOcean], p.Budget())
		if err == nil {
			d.g.share = share
		}
		return d, err
	}
	return nil, fmt.Errorf("%s doesn't support guarded DNS changes", s.Name)
}

// Budget counts the guarded REST providers' requests in this database.
func (p *Providers) Budget() *Budget { return &Budget{DB: p.db} }

// CheckWrites applies the same restore barrier to writers outside Guarded.
func CheckWrites(ctx context.Context, db *store.DB) error {
	return db.View(ctx, func(tx *store.Tx) error {
		held, err := tx.DNSWorkHeld(ctx)
		if held {
			return store.ErrDNSHeld
		}
		return err
	})
}

// Held reports the restore barrier for DNS writers.
func (p *Providers) Held(ctx context.Context) (bool, error) {
	var held bool
	err := p.db.View(ctx, func(tx *store.Tx) error { var err error; held, err = tx.DNSWorkHeld(ctx); return err })
	return held, err
}

// CheckGuarded runs only on an explicit administrator check. No write probe
// is needed by a plan. Only the same connection and credential can reuse it.
func (p *Providers) CheckGuarded(ctx context.Context, s Saved) ([]Zone, ScopeResult) {
	ctx = EnsureShare(ctx, ShareOther)
	api, err := p.openGuarded(ctx, s, true)
	if err != nil {
		if root, ok := errors.AsType[*RootKeyError](err); ok {
			return nil, p.saveChecks(ctx, s, ScopeResult{Checks: principalChecks(root.Principal, Has), Err: err})
		}
		return nil, ScopeResult{Err: err}
	}
	zones, err := api.Zones(ctx)
	if err != nil {
		return nil, ScopeResult{Err: err}
	}
	var result ScopeResult
	if r, ok := api.(*Route53); ok {
		if len(r.ids) == 0 {
			return zones, result
		}
		if len(s.Spec.Zones) == 0 {
			// The admin entered IDs alone. Bind them to their public names in
			// the same order a saved spec will have for the scope fingerprint.
			s.Spec.Route53.HostedZoneIds = nil
			for _, z := range zones {
				s.Spec.Zones = append(s.Spec.Zones, z.Name)
				s.Spec.Route53.HostedZoneIds = append(s.Spec.Route53.HostedZoneIds, z.ID)
			}
		}
		result.Checks = principalChecks(r.principal, Lacks)
	}
	for _, z := range zones {
		var part ScopeResult
		sets := []RRSet{{}} // Only serial comparisons share a zone key.
		checker := api
		if probing, ok := api.(probingClient); ok {
			// One random owner name for every probe in the zone, leased first.
			label := probing.nextProbe()
			for _, typ := range probing.probeTypes() {
				sets = append(sets, RRSet{Name: label + "." + z.Name, Type: typ})
			}
			checker = probing.withProbe(label)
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
	return zones, p.saveChecks(ctx, s, result)
}

func principalChecks(arn string, manage Have) []Scope {
	return []Scope{{Type: TokenScopeType, Operation: "principal", NameScope: arn, State: Has}, {Type: TokenScopeType, Operation: TokenScopeManage, NameScope: TokenScopeAccount, State: manage}}
}

func (p *Providers) saveChecks(ctx context.Context, s Saved, result ScopeResult) ScopeResult {
	fp := dnsprovider.CredentialFingerprint(s.Spec)
	err := p.db.Update(ctx, func(tx *store.Tx) error {
		for _, c := range result.Checks {
			if err := tx.PutDNSScope(ctx, store.DNSScope{Connection: s.ID, Fingerprint: fp, Zone: c.Zone, Type: c.Type, Operation: c.Operation, NameScope: c.NameScope, State: int(c.State)}); err != nil {
				return err
			}
		}
		return nil
	})
	result.Err = errors.Join(result.Err, err)
	return result
}

// Leases fences receipt commits for a single zone batch.
type Leases struct {
	db   *store.DB
	rows []store.DNSLease
}

// WithLeases takes all sets in a stable order, retrying contention outside
// the transaction. A waiter never holds a partial batch.
func WithLeases(ctx context.Context, db *store.DB, provider, zoneID string, sets []RRSet, fn func(context.Context, *Leases) error) error {
	return withLeases(ctx, db, provider, zoneID, sets, (*store.Tx).TakeDNSLease, fn)
}

// WithEmergencyWithdrawalLease allows only one address set during a restore.
func WithEmergencyWithdrawalLease(ctx context.Context, db *store.DB, provider, zoneID string, set RRSet, fn func(context.Context, *Leases) error) error {
	return withLeases(ctx, db, provider, zoneID, []RRSet{set}, (*store.Tx).TakeEmergencyDNSLease, fn)
}

func withLeases(ctx context.Context, db *store.DB, provider, zoneID string, sets []RRSet, take func(*store.Tx, context.Context, *store.DNSLease) error, fn func(context.Context, *Leases) error) error {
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
	if err := store.WaitForDNSLease(ctx, func(wait context.Context) error {
		return db.Update(wait, func(tx *store.Tx) error {
			ls.rows = ls.rows[:0]
			for _, k := range keys {
				l := store.DNSLease{Provider: provider, ZoneID: zoneID, Name: k.Name, Type: k.Type, Holder: holder}
				if err := take(tx, wait, &l); err != nil {
					return err
				}
				ls.rows = append(ls.rows, l)
			}
			return tx.ClearExpiredDNSLeases(wait)
		})
	}); err != nil {
		return err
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

// Fence checks, in a transaction of the caller's, that every lease is still
// this holder's and unexpired, and releases them as that transaction commits:
// the rows stay locked until then, so the next holder reads what it wrote. It
// lets a change outside the DNS writers, such as a revision the fleet guard
// checked, commit under the leases it read DNS with (ADR 0147).
func (ls *Leases) Fence(ctx context.Context, tx *store.Tx) error {
	for _, l := range ls.rows {
		if err := tx.FenceDNSLease(ctx, l, false); err != nil {
			return err
		}
	}
	for _, l := range ls.rows {
		if err := tx.FenceDNSLease(ctx, l, true); err != nil {
			return err
		}
	}
	return nil
}

// ActionResume records who released the restore hold.
const ActionResume = "dns_provider.resume"

// VerifyReceipts reads through a replacement credential, or through every
// restored connection while writers are still fenced out.
func (p *Providers) VerifyReceipts(ctx context.Context, s Saved, rows []store.CloudflareRecord, rotation bool) error {
	ctx = EnsureShare(ctx, ShareOther)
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
	ctx = EnsureShare(ctx, ShareOther)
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
