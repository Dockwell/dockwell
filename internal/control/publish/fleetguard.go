// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/fleetguard"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// FleetDNS is the fleet guard's live view of DNS (ADR 0147): where a domain is
// published, what each provider holds at its name now, and the leases a change
// commits under.
type FleetDNS struct{ P *Publisher }

var _ fleetguard.LiveDNS = FleetDNS{}

// ScopeOf is the provider and zone provider publishes name at.
func (f FleetDNS) ScopeOf(ctx context.Context, provider, name string) (fleetguard.DNSScope, error) {
	t, err := f.P.target(ctx, provider, name)
	if err != nil {
		return fleetguard.DNSScope{}, err
	}
	return fleetguard.DNSScope{Provider: t.provider, Kind: t.providerKind, ZoneID: t.zone.ID, Display: t.displayName}, nil
}

// Read reads every A and AAAA record at name in sc from its provider, live.
func (f FleetDNS) Read(ctx context.Context, sc fleetguard.DNSScope, name string) ([]fleetguard.LiveRecord, error) {
	t, err := f.P.target(ctx, sc.Provider, name)
	if err != nil {
		return nil, err
	}
	if t.zone.ID != sc.ZoneID || t.providerKind != sc.Kind {
		return nil, fmt.Errorf("%s's zone for %s changed at %s", sc.Provider, name, t.displayName)
	}
	var out []fleetguard.LiveRecord
	if t.guarded != nil {
		for _, typ := range []string{"A", "AAAA"} {
			set, err := t.guarded.Read(ctx, t.zone, strings.ToLower(name), typ)
			if err != nil {
				return nil, fmt.Errorf("can't read %s's %s records at %s: %w", name, typ, t.displayName, err)
			}
			for _, v := range set.Values {
				out = append(out, fleetguard.LiveRecord{ID: set.IDs[v], Type: typ, Content: v, TTL: set.TTL})
			}
		}
		return out, nil
	}
	recs, err := t.dns.RecordsAt(ctx, t.zone, name)
	if err != nil {
		return nil, fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, name, err)
	}
	for _, r := range recs {
		if (r.Type == "A" || r.Type == "AAAA") && strings.EqualFold(strings.TrimSuffix(r.Name, "."), strings.TrimSuffix(name, ".")) {
			out = append(out, fleetguard.LiveRecord{ID: r.ID, Type: r.Type, Content: r.Content, TTL: r.TTL, Proxied: r.Proxied})
		}
	}
	return out, nil
}

// Hold takes the leases of A and AAAA at name in each scope, as the writers of
// each take them, and runs fn with their fence.
func (f FleetDNS) Hold(ctx context.Context, name string, scopes []fleetguard.DNSScope, fn func(ctx context.Context, fence func(context.Context, *store.Tx) error) error) error {
	// Each lease once, by what its writers key it by: two Cloudflare connections
	// to one zone take one lease, which taken twice would conflict with itself.
	scopes = slices.Clone(scopes)
	leaseOf := func(sc fleetguard.DNSScope) string { return leaseKey(sc) + "\x00" + sc.ZoneID }
	slices.SortFunc(scopes, func(a, b fleetguard.DNSScope) int { return strings.Compare(leaseOf(a), leaseOf(b)) })
	scopes = slices.CompactFunc(scopes, func(a, b fleetguard.DNSScope) bool { return leaseOf(a) == leaseOf(b) })
	sets := []dnsproviders.RRSet{{Name: strings.ToLower(name), Type: "A"}, {Name: strings.ToLower(name), Type: "AAAA"}}
	var held []*dnsproviders.Leases
	var take func(ctx context.Context, i int) error
	take = func(ctx context.Context, i int) error {
		if i == len(scopes) {
			return fn(ctx, func(ctx context.Context, tx *store.Tx) error {
				for _, ls := range held {
					if err := ls.Fence(ctx, tx); err != nil {
						return err
					}
				}
				return nil
			})
		}
		return dnsproviders.WithLeases(ctx, f.P.DB, leaseKey(scopes[i]), scopes[i].ZoneID, sets, func(ctx context.Context, ls *dnsproviders.Leases) error {
			held = append(held, ls)
			return take(ctx, i+1)
		})
	}
	return take(ctx, 0)
}

// leaseKey is what the writers of sc's records key their leases by: a guarded
// provider's connection, or Cloudflare's or Hetzner's kind.
func leaseKey(sc fleetguard.DNSScope) string {
	if dnsprovider.IsGuarded(sc.Kind) {
		return sc.Provider
	}
	return sc.Kind
}
