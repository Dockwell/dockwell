// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const cloudEntryCommentPrefix = "dockwell fleet entry "

func entryRecordComment(a store.CloudAsset) string {
	return cloudEntryCommentPrefix + a.Marker
}

// isCloudEntryRecord reports whether r is a managed DNS receipt for a Hetzner
// Cloud entry's own address (Fleet=true, ServerID=""), distinct from direct
// per-server fleet receipts (Fleet=true, ServerID!="").
func isCloudEntryRecord(r store.CloudflareRecord) bool {
	return r.Fleet && r.ServerID == ""
}

// cloudEntryReady reports whether a is a stable, active Hetzner Cloud entry
// whose DNS provider can be moved without removing the entry first (ADR 0138,
// section 8, part e). Entries that are creating, switching, draining, needing
// cleanup, or already pending removal (resource spec cleared) return false.
func cloudEntryReady(ctx context.Context, tx *store.Tx, a store.CloudAsset) bool {
	if a.State != "ready" || a.IPv4 == "" || a.Marker == "" {
		return false
	}
	if a.ResourceID != "" {
		if row, err := tx.GetResourceByID(ctx, a.ResourceID); err == nil && len(row.Spec) == 0 {
			return false
		}
	}
	return true
}

// BlockingCloudEntryDomains returns lowercase domains whose Hetzner Cloud
// entry is mid-transition (creating, switching, draining, cleanup, or pending
// removal) and therefore holds zone moves until the entry change finishes.
// Stable ready entries are movable (ADR 0138, section 8, part e).
func BlockingCloudEntryDomains(ctx context.Context, tx *store.Tx) (map[string]bool, error) {
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for i := range entries {
		a := entries[i]
		if a.State == "retired" || a.Name == "" {
			continue
		}
		if !cloudEntryReady(ctx, tx, a) {
			out[strings.ToLower(strings.TrimSpace(a.Name))] = true
		}
	}
	return out, nil
}

// readyCloudEntry returns domain's stable ready Hetzner Cloud entry, if any.
func (p *Publisher) readyCloudEntry(ctx context.Context, domain string) (store.CloudAsset, bool, error) {
	if p.DB == nil {
		return store.CloudAsset{}, false, nil
	}
	var got store.CloudAsset
	var ok bool
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
		if err != nil {
			return err
		}
		for i := range entries {
			a := entries[i]
			if strings.EqualFold(a.Name, domain) && cloudEntryReady(ctx, tx, a) {
				got, ok = a, true
				return nil
			}
		}
		return nil
	})
	return got, ok, err
}

func (p *Publisher) domainIsManualDNS(ctx context.Context, domain string) (bool, error) {
	if p.DB == nil || p.Routes == nil {
		return false, nil
	}
	var found, manual bool
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		routes, err := p.Routes(ctx, tx)
		if err != nil {
			return err
		}
		for _, rt := range routes {
			if rt == nil || rt.GetFleet() == nil || !strings.EqualFold(rt.GetDomain(), domain) {
				continue
			}
			found = true
			pub := rt.GetPublish()
			if pub == nil || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
				manual = true
			} else {
				manual = false
				return nil
			}
		}
		return nil
	})
	return found && manual, err
}

func (p *Publisher) entryDirectRows(ctx context.Context, domain string) ([]store.CloudflareRecord, error) {
	var direct []store.CloudflareRecord
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(ctx)
		for i := range rows {
			r := &rows[i]
			if strings.EqualFold(r.Name, domain) && (r.Type == "A" || r.Type == "AAAA") && !isCloudEntryRecord(*r) {
				direct = append(direct, *r)
			}
		}
		return err
	})
	return direct, err
}

type entryScope struct {
	target *target
	direct []store.CloudflareRecord
}

func (p *Publisher) entryRows(ctx context.Context, domain string) (*target, []store.CloudflareRecord, error) {
	var moving bool
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		m, err := tx.DNSProviderMoveOf(ctx, strings.ToLower(strings.TrimSpace(domain)))
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		moving = store.IsActiveDNSMovePhase(m.Phase)
		return nil
	}); err != nil {
		return nil, nil, err
	}
	if moving {
		return nil, nil, fmt.Errorf("%s has a DNS provider move in progress. Finish or cancel the move before adding a Hetzner entry", domain)
	}
	direct, err := p.entryDirectRows(ctx, domain)
	if err != nil {
		return nil, nil, err
	}
	if len(direct) == 0 {
		return nil, nil, errors.New("publish the fleet domain's direct addresses through a DNS provider first")
	}
	for i := range direct {
		r := &direct[i]
		if !r.Fleet || r.Proxied || r.TakenOnAt != nil || r.Replaced != "" ||
			r.Provider != direct[0].Provider || r.ZoneID != direct[0].ZoneID {
			return nil, nil, errors.New("the entry needs unproxied records managed by Dockwell in one DNS zone")
		}
	}
	t, err := p.target(ctx, direct[0].Provider, domain)
	if err != nil {
		return nil, nil, err
	}
	if direct[0].ZoneID != t.zone.ID {
		return nil, nil, fmt.Errorf("the %s zone changed. Publish the fleet domain again", t.displayName)
	}
	return t, direct, nil
}

// entryRestoreScopes groups direct fallback receipts by (provider, zoneID) so
// entry removal and emergency server-evacuation fallback work across both
// providers during an active DNS move as well as on a single provider after
// Finish (ADR 0138, section 8, part e).
func (p *Publisher) entryRestoreScopes(ctx context.Context, domain string) ([]entryScope, bool, error) {
	direct, err := p.entryDirectRows(ctx, domain)
	if err != nil {
		return nil, false, err
	}
	if len(direct) == 0 {
		manual, merr := p.domainIsManualDNS(ctx, domain)
		if merr != nil {
			return nil, false, merr
		}
		if manual {
			return nil, true, nil
		}
		return nil, false, errors.New("publish the fleet domain's direct addresses through a DNS provider first")
	}
	type key struct{ provider, zoneID string }
	var order []key
	grouped := map[key][]store.CloudflareRecord{}
	for i := range direct {
		r := &direct[i]
		if !r.Fleet || r.Proxied {
			return nil, false, errors.New("the entry needs unproxied records managed by Dockwell")
		}
		k := key{provider: r.Provider, zoneID: r.ZoneID}
		if _, ok := grouped[k]; !ok {
			order = append(order, k)
		}
		grouped[k] = append(grouped[k], *r)
	}
	slices.SortFunc(order, func(a, b key) int {
		if c := strings.Compare(a.provider, b.provider); c != 0 {
			return c
		}
		return strings.Compare(a.zoneID, b.zoneID)
	})
	scopes := make([]entryScope, 0, len(order))
	for _, k := range order {
		t, err := p.target(ctx, k.provider, domain)
		if err != nil {
			return nil, false, err
		}
		if k.zoneID != "" && k.zoneID != t.zone.ID {
			return nil, false, fmt.Errorf("the %s zone changed. Publish the fleet domain again", t.displayName)
		}
		scopes = append(scopes, entryScope{target: t, direct: grouped[k]})
	}
	return scopes, false, nil
}

// EntryDNSCheck verifies that a fleet domain's direct records allow cutover.
func (p *Publisher) EntryDNSCheck(ctx context.Context, domain string) error {
	t, direct, err := p.entryRows(ctx, domain)
	if err != nil {
		return err
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, domain)
	return verifyEntryRecords(t.displayName, there, direct, "", err)
}

func verifyEntryRecords(provider string, live []dnsproviders.Record, direct []store.CloudflareRecord, comment string, err error) error {
	if err != nil {
		return err
	}
	for _, r := range live {
		switch r.Type {
		case "A", "AAAA", "CNAME":
			if r.Comment == comment && comment != "" && !r.Proxied {
				continue
			}
			if !slices.ContainsFunc(direct, func(d store.CloudflareRecord) bool {
				return d.ID == r.ID && d.Type == r.Type && d.Content == r.Content && d.Comment == r.Comment && !r.Proxied
			}) {
				return fmt.Errorf("an address in the %s zone is outside this fleet entry plan. Review the domain's DNS records", provider)
			}
		}
	}
	return nil
}

// EntryDNS changes only the provider entry's records and the direct records
// Dockwell originally wrote. It leaves unrelated records alone.
func (p *Publisher) EntryDNS(ctx context.Context, a store.CloudAsset, enable bool, healthy func(string) bool) error {
	comment := entryRecordComment(a)
	if enable {
		t, direct, err := p.entryRows(ctx, a.Name)
		if err != nil {
			return err
		}
		there, err := t.dns.RecordsAt(ctx, t.zone, a.Name)
		if err != nil {
			return err
		}
		if err := verifyEntryRecords(t.displayName, there, direct, comment, nil); err != nil {
			return err
		}
		var saved []dnsproviders.Record
		for _, raw := range []string{a.IPv4, a.IPv6} {
			ip, err := netip.ParseAddr(raw)
			if err != nil {
				continue
			}
			typ := "A"
			if ip.Is6() {
				typ = "AAAA"
			}
			idx := slices.IndexFunc(there, func(r dnsproviders.Record) bool {
				return r.Type == typ && sameCanonicalValue(typ, r.Content, raw) && r.Comment == comment && !r.Proxied
			})
			var got dnsproviders.Record
			if idx >= 0 {
				got = there[idx]
			} else {
				got, err = t.dns.CreateRecord(ctx, t.zone, dnsproviders.Record{
					Name: a.Name, Content: raw, Type: typ, TTL: FleetTTL, Comment: comment,
				})
				if err != nil {
					return err
				}
			}
			saved = append(saved, got)
		}
		if len(saved) > 0 && len(direct) > 0 {
			routeID, changeID := direct[0].RouteID, direct[0].ChangeID
			now := p.now()
			if err := p.DB.Update(ctx, func(tx *store.Tx) error {
				for _, got := range saved {
					if err := tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
						ID: got.ID, Provider: t.provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name,
						Name: got.Name, Type: got.Type, Content: got.Content, Proxied: got.Proxied, TTL: got.TTL,
						Comment: got.Comment, RouteID: routeID, ChangeID: changeID, State: store.CloudflarePublished,
						CreatedAt: now, Fleet: true, ServerID: "",
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
		for i := range direct {
			r := &direct[i]
			if r.Type == "AAAA" && a.IPv6 == "" {
				continue
			}
			if err := p.Withdraw(ctx, r.ID); err != nil {
				return err
			}
		}
		return nil
	}
	scopes, manual, err := p.entryRestoreScopes(ctx, a.Name)
	if err != nil {
		return err
	}
	if manual {
		// DNS management was released to the operator (ROUTE_WAY_FRONT), so
		// Dockwell touches no DNS records and lets the entry drain and delete.
		return nil
	}
	for i := range scopes {
		sc := &scopes[i]
		there, err := sc.target.dns.RecordsAt(ctx, sc.target.zone, a.Name)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(there, func(r dnsproviders.Record) bool { return r.Comment == comment }) &&
			!slices.ContainsFunc(sc.direct, func(r store.CloudflareRecord) bool { return r.State == store.CloudflareWithdrawn }) {
			if err := p.deleteEntryReceipts(ctx, sc.target, a.Name); err != nil {
				return err
			}
			continue
		}
		if err := p.restoreEntryDNS(ctx, sc.target, sc.direct, there, a, EntryFallback{}, func(r store.CloudflareRecord) bool { return healthy(r.ServerID) }); err != nil {
			return err
		}
	}
	return nil
}

// EntryFallback sets how DNS moves off an entry when one of its servers leaves.
type EntryFallback struct {
	Exclude                             string
	CheckOnly, PublishedOnly, Emergency bool
}

// FallbackEntryDNS restores live direct records first, excluding the leaving
// server. An emergency withdraws the provider addresses even without a fallback.
func (p *Publisher) FallbackEntryDNS(ctx context.Context, a store.CloudAsset, options EntryFallback, healthy func(store.CloudflareRecord) bool) (bool, error) {
	eligible := func(r store.CloudflareRecord) bool {
		return r.ServerID != options.Exclude && r.ServerID != "" && healthy(r) && (!options.PublishedOnly || r.State == store.CloudflarePublished)
	}
	if options.CheckOnly {
		direct, err := p.entryDirectRows(ctx, a.Name)
		return slices.ContainsFunc(direct, eligible), err
	}
	scopes, manual, err := p.entryRestoreScopes(ctx, a.Name)
	if err != nil {
		return false, err
	}
	if manual {
		return false, nil
	}
	working := false
	for i := range scopes {
		if slices.ContainsFunc(scopes[i].direct, eligible) {
			working = true
			break
		}
	}
	if !working && !options.Emergency {
		return false, nil
	}
	var errs []error
	for i := range scopes {
		sc := &scopes[i]
		there, err := sc.target.dns.RecordsAt(ctx, sc.target.zone, a.Name)
		if err != nil {
			if options.Emergency {
				errs = append(errs, err)
				continue
			}
			return false, err
		}
		if err := p.restoreEntryDNS(ctx, sc.target, sc.direct, there, a, options, eligible); err != nil {
			if options.Emergency {
				errs = append(errs, err)
				continue
			}
			return false, err
		}
	}
	return working, errors.Join(errs...)
}

func (p *Publisher) deleteEntryReceipts(ctx context.Context, t *target, domain string) error {
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(ctx)
		if err != nil {
			return err
		}
		for i := range rows {
			r := rows[i]
			if isCloudEntryRecord(r) && sameRecordScope(r, t) && strings.EqualFold(r.Name, domain) {
				if err := tx.DeleteCloudflareRecord(ctx, r.ID); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (p *Publisher) restoreEntryDNS(ctx context.Context, t *target, direct []store.CloudflareRecord, there []dnsproviders.Record, a store.CloudAsset, options EntryFallback, eligible func(store.CloudflareRecord) bool) error {
	restored := false
	for i := range direct {
		r := &direct[i]
		if !eligible(*r) {
			continue
		}
		if err := p.PutBack(ctx, r.ID); err != nil {
			return err
		}
		restored = true
	}
	if !restored && !options.Emergency {
		return errors.New("direct DNS needs at least one healthy ingress server before removing the Hetzner entry")
	}
	if options.Exclude != "" {
		for i := range direct {
			r := &direct[i]
			if r.ServerID == options.Exclude || !restored {
				var err error
				if options.Emergency {
					err = p.WithdrawCompromised(ctx, r.ID)
				} else {
					err = p.Withdraw(ctx, r.ID)
				}
				if err != nil {
					return err
				}
			}
		}
	}
	comment := entryRecordComment(a)
	for _, r := range there {
		if (r.Type == "A" || r.Type == "AAAA") && strings.EqualFold(r.Name, a.Name) && r.Comment == comment {
			if err := t.dns.Delete(ctx, t.zone, r.ID); err != nil && !notFound(err) {
				return err
			}
		}
	}
	return p.deleteEntryReceipts(ctx, t, a.Name)
}

// checkEntryRoute protects the direct DNS needed by an entry's removal plan,
// including when deleting a route as part of its project or environment.
// Finishing a reviewed DNS provider move to direct DNS (OWN_HTTPS) is allowed
// so a fleet domain behind a Hetzner entry can move between DNS providers
// without removing the entry first (ADR 0138, section 8, part e).
func checkEntryRoute(ctx context.Context, tx *store.Tx, r revision.PublishRoute) error {
	domain := r.Before.GetDomain()
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	finishingMove := before.GetMove() != nil && after != nil && after.GetMove() == nil &&
		after.GetProvider() == before.GetMove().GetProvider() &&
		after.GetWay() == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
	if r.RemovesEntry || r.Before.GetFleet() == nil || before == nil ||
		(strings.EqualFold(domain, r.After.GetDomain()) && r.After.GetFleet() != nil &&
			((before.GetProvider() == after.GetProvider() && before.GetWay() == after.GetWay()) || finishingMove)) {
		return nil
	}
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	if slices.ContainsFunc(entries, func(a store.CloudAsset) bool { return strings.EqualFold(a.Name, domain) && a.State != "retired" }) {
		return fmt.Errorf("remove the Hetzner entry for %s before changing the fleet domain's direct DNS", domain)
	}
	return nil
}
