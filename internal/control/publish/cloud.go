// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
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

// CloudEntryBlockReason explains why an in-transition Hetzner Cloud entry
// blocks starting a DNS provider move or switching zone nameservers.
type CloudEntryBlockReason int

const (
	// CloudEntryNotBlocked means the domain has no blocking in-transition entry.
	CloudEntryNotBlocked CloudEntryBlockReason = iota
	// CloudEntryChanging means the entry is creating, switching, draining, or
	// awaiting its committed removal step.
	CloudEntryChanging
	// CloudEntryNeedsCleanup means a failed create or removal left the entry in
	// cleanup state and needs a reviewed entry removal rather than waiting (E4).
	CloudEntryNeedsCleanup
)

// CloudEntryOwnsDNS reports whether domain currently has a non-retired Hetzner
// Cloud entry that owns DNS for IPv4 and/or IPv6 (State == "ready" or
// "switching", including when a removal revision has already cleared the
// resource spec before its DNS restore step runs). Both fleetingress.Records
// (cloudOwnsDNS) and Publisher use this exact predicate so a route plan never
// deletes an entry-owned record while the record keeper won't restore direct
// records (ADR 0138, section 8, part e, E1).
func CloudEntryOwnsDNS(ctx context.Context, tx *store.Tx, domain string) (asset store.CloudAsset, ipv4, ipv6 bool, err error) {
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return store.CloudAsset{}, false, false, err
	}
	for i := range entries {
		a := entries[i]
		if a.EntryPublishes() && strings.EqualFold(a.Name, domain) {
			return a, a.IPv4 != "", a.IPv6 != "", nil
		}
	}
	return store.CloudAsset{}, false, false, nil
}

// BlockingCloudEntryStates returns lowercase domains whose Hetzner Cloud entry
// is mid-transition (creating, switching, draining, cleanup, or pending
// removal) mapped to whether it is changing or needs reviewed cleanup.
// Stable ready entries are movable (ADR 0138, section 8, part e).
func BlockingCloudEntryStates(ctx context.Context, tx *store.Tx) (map[string]CloudEntryBlockReason, error) {
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return nil, err
	}
	out := map[string]CloudEntryBlockReason{}
	for i := range entries {
		a := entries[i]
		if store.HistoricalEntry(a.State) || a.Name == "" {
			continue
		}
		if !cloudEntryReady(ctx, tx, a) {
			dom := strings.ToLower(strings.TrimSpace(a.Name))
			if a.State == "cleanup" {
				out[dom] = CloudEntryNeedsCleanup
			} else if out[dom] != CloudEntryNeedsCleanup {
				out[dom] = CloudEntryChanging
			}
		}
	}
	return out, nil
}

// BlockingCloudEntryDomains returns lowercase domains whose Hetzner Cloud
// entry is mid-transition and holds zone moves until the entry change or
// cleanup finishes. Stable ready entries are movable (ADR 0138, section 8, part e).
func BlockingCloudEntryDomains(ctx context.Context, tx *store.Tx) (map[string]bool, error) {
	states, err := BlockingCloudEntryStates(ctx, tx)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(states))
	for dom := range states {
		out[dom] = true
	}
	return out, nil
}

func (p *Publisher) cloudEntryOwnsDNS(ctx context.Context, domain string) (asset store.CloudAsset, ipv4, ipv6 bool, err error) {
	if p.DB == nil {
		return store.CloudAsset{}, false, false, nil
	}
	err = p.DB.View(ctx, func(tx *store.Tx) error {
		asset, ipv4, ipv6, err = CloudEntryOwnsDNS(ctx, tx, domain)
		return err
	})
	return asset, ipv4, ipv6, err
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
				if dnsprovider.IsGuarded(r.ProviderKind) {
					return guardedCloudRefusal(r.ProviderKind, domain)
				}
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
		return nil, nil, fmt.Errorf("%s has a DNS provider move in progress. Finish or cancel the move before adding a Hetzner Cloud entry", domain)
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
				return d.State != store.CloudflareWithdrawn && ownsLive(receiptRecord(d), r)
			}) {
				return fmt.Errorf("an address in the %s zone is outside this fleet entry plan. Review the domain's DNS records", provider)
			}
		}
	}
	return nil
}

// Save each family before creating the next. If IPv6 fails, a retry can
// prove who created the IPv4 record.
func (p *Publisher) saveEntryRecord(ctx context.Context, t *target, intent store.DNSWriteIntent, want, got dnsproviders.Record) error {
	want.ID = got.ID
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteDNSWriteIntent(ctx, intent); err != nil {
			return err
		}
		return saveLive(ctx, tx, want, store.CloudflareRecord{
			ID: got.ID, Provider: t.provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name,
			Name: got.Name, Type: got.Type, Content: got.Content, Proxied: got.Proxied, TTL: got.TTL,
			Comment: got.Comment, RouteID: intent.RouteID, ChangeID: intent.ChangeID, State: store.CloudflarePublished,
			CreatedAt: p.now(), Fleet: true,
		})
	})
}

// EntryDNS changes only the provider entry's records and the direct records
// Dockwell originally wrote. It leaves unrelated records alone.
func (p *Publisher) EntryDNS(ctx context.Context, a store.CloudAsset, enable bool, healthy func(string) bool) error {
	if err := dnsproviders.CheckWrites(ctx, p.DB); err != nil {
		return err
	}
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
		changeID := cmp.Or(a.ChangeID, direct[0].ChangeID)
		routeID := direct[0].RouteID
		var desired []dnsproviders.Record
		for _, raw := range []string{a.IPv4, a.IPv6} {
			ip, err := netip.ParseAddr(raw)
			if err != nil {
				continue
			}
			typ := "A"
			if ip.Is6() {
				typ = "AAAA"
			}
			desired = append(desired, dnsproviders.Record{Name: a.Name, Content: raw, Type: typ, TTL: FleetTTL, Comment: comment})
		}
		// A marker alone cannot identify a previous attempt. Validate all
		// marked addresses before creating either family or withdrawing any.
		for _, x := range there {
			if x.Comment != comment || !addressLike(x.Type) {
				continue
			}
			row, err := p.recordedLive(ctx, t, routeID, x)
			if errors.Is(err, dnsproviders.ErrOwnershipChanged) && row.ID == "" {
				i := slices.IndexFunc(desired, func(w dnsproviders.Record) bool {
					return x.Type == w.Type && sameCanonicalValue(x.Type, x.Content, w.Content)
				})
				if i < 0 {
					return dnsproviders.ErrOwnershipChanged
				}
				want := desired[i]
				intent, err := t.writeIntent(routeID, changeID, "entry", "", want)
				if err != nil {
					return err
				}
				if err := p.recoverCreate(ctx, t, intent, want, x, there); err != nil {
					return err
				}
				if err := p.saveEntryRecord(ctx, t, intent, want, x); err != nil {
					return err
				}
				continue
			}
			if err != nil {
				return err
			}
			if !isCloudEntryRecord(row) {
				return dnsproviders.ErrOwnershipChanged
			}
		}
		for _, want := range desired {
			if slices.ContainsFunc(there, func(r dnsproviders.Record) bool {
				return r.Type == want.Type && sameCanonicalValue(want.Type, r.Content, want.Content) && r.Comment == comment && !r.Proxied
			}) {
				continue
			}
			intent, err := t.writeIntent(routeID, changeID, "entry", "", want)
			if err != nil {
				return err
			}
			got, err := p.createWithIntent(ctx, t, intent, want)
			if err != nil {
				return err
			}
			if err := p.saveEntryRecord(ctx, t, intent, want, got); err != nil {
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
			if err := p.deleteEntryReceipts(ctx, sc.target, a.Name, sc.direct[0].RouteID); err != nil {
				return err
			}
			continue
		}
		if err := p.restoreEntryDNS(ctx, sc.target, sc.direct, a, EntryFallback{}, func(r store.CloudflareRecord) bool { return healthy(r.ServerID) }); err != nil {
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
	if err := dnsproviders.CheckWrites(ctx, p.DB); err != nil {
		if !options.Emergency || !errors.Is(err, store.ErrDNSHeld) {
			return false, err
		}
		// No failover writes during a restore. Only evacuate the compromised server.
		var failures []error
		for i := range scopes {
			for j := range scopes[i].direct {
				row := &scopes[i].direct[j]
				if row.ServerID != "" && row.ServerID == options.Exclude {
					failures = append(failures, p.WithdrawCompromised(ctx, row.ID))
				}
			}
		}
		return false, errors.Join(failures...)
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
		if err := p.restoreEntryDNS(ctx, sc.target, sc.direct, a, options, eligible); err != nil {
			if options.Emergency {
				errs = append(errs, err)
				continue
			}
			return false, err
		}
	}
	return working, errors.Join(errs...)
}

// A move may leave another live provider scope on the same route. Only
// retire its intent if the connection or pinned zone has actually gone.
func (p *Publisher) entryScopeExists(ctx context.Context, identity writeIdentity) (bool, error) {
	saved, err := p.Providers.Named(ctx, identity.Provider)
	if errors.Is(err, dnsproviders.ErrNoProvider) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if saved.Spec.GetProvider() != identity.Kind {
		return false, nil
	}
	token, err := p.Providers.TokenFor(ctx, saved)
	if err != nil {
		return false, err
	}
	api, err := p.Providers.APIFor(identity.Kind, token)
	if err != nil {
		return false, err
	}
	zones, err := api.Zones(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(zones, func(z dnsproviders.Zone) bool {
		return z.ID == identity.ZoneID && slices.Contains(saved.Spec.GetZones(), z.Name)
	}), nil
}

// A lost create can leave a live load-balancer address with no receipt.
// Retire its intent only after verifying that the address is gone.
func (p *Publisher) removeInterruptedEntries(ctx context.Context, t *target, domain, routeID string) error {
	var intents []store.DNSWriteIntent
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		intents, err = tx.EntryDNSIntents(ctx, routeID)
		return err
	}); err != nil {
		return err
	}
	for _, w := range intents {
		var identity writeIdentity
		if err := json.Unmarshal([]byte(w.IdentityJSON), &identity); err != nil {
			return err
		}
		want := identity.Record
		if !strings.EqualFold(want.Name, domain) {
			continue
		}
		if identity.Provider != t.provider || identity.Kind != t.providerKind || identity.ZoneID != t.zone.ID {
			exists, err := p.entryScopeExists(ctx, identity)
			if err != nil {
				return err
			}
			if exists {
				continue
			}
		} else if err := p.removeInterruptedEntry(ctx, t, w, want); err != nil {
			return fmt.Errorf("can't turn off the cloud entry for %s while %s is unresolved: %w", domain, want.Content, err)
		}
		if err := p.DB.Update(ctx, func(tx *store.Tx) error { return tx.DeleteDNSWriteIntent(ctx, w) }); err != nil {
			return err
		}
	}
	return nil
}

func (p *Publisher) removeInterruptedEntry(ctx context.Context, t *target, w store.DNSWriteIntent, want dnsproviders.Record) error {
	live, err := t.dns.RecordsAt(ctx, t.zone, want.Name)
	if err != nil {
		return err
	}
	matches := func(r dnsproviders.Record) bool {
		return r.Type == want.Type && sameCanonicalValue(want.Type, want.Content, r.Content)
	}
	if i := slices.IndexFunc(live, matches); i >= 0 {
		if err := p.recoverCreate(ctx, t, w, want, live[i], live); err != nil {
			return err
		}
		want.ID = live[i].ID
		if err := t.deleteOwned(ctx, want, removeOwned, nil); err != nil && !notFound(err) {
			return err
		}
		after, err := t.dns.RecordsAt(ctx, t.zone, want.Name)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(after, matches) {
			return dnsproviders.ErrOwnershipChanged
		}
	}
	return nil
}

func (p *Publisher) deleteEntryReceipts(ctx context.Context, t *target, domain, routeID string) error {
	if err := p.removeInterruptedEntries(ctx, t, domain, routeID); err != nil {
		return err
	}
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

func (p *Publisher) restoreEntryDNS(ctx context.Context, t *target, direct []store.CloudflareRecord, a store.CloudAsset, options EntryFallback, eligible func(store.CloudflareRecord) bool) error {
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
		return errors.New("direct DNS needs at least one healthy ingress server before removing the Hetzner Cloud entry")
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
	var rows []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		rows, err = tx.CloudflareRecordsOf(ctx, direct[0].RouteID)
		return err
	}); err != nil {
		return err
	}
	for i := range rows {
		r := &rows[i]
		if !isCloudEntryRecord(*r) || !sameRecordScope(*r, t) || !strings.EqualFold(r.Name, a.Name) || r.Comment != entryRecordComment(a) || r.State == store.CloudflareWithdrawn {
			continue
		}
		if err := t.deleteOwned(ctx, receiptRecord(*r), removeOwned, nil); err != nil && !notFound(err) && !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return err
		}
	}
	return p.deleteEntryReceipts(ctx, t, a.Name, direct[0].RouteID)
}

func sameServerSet(a, b []string) bool {
	if len(a) == 0 && len(b) == 0 {
		return true
	}
	na := slices.Clone(a)
	nb := slices.Clone(b)
	slices.Sort(na)
	slices.Sort(nb)
	na = slices.Compact(na)
	nb = slices.Compact(nb)
	return slices.Equal(na, nb)
}

func isEntryMoveTransition(r revision.PublishRoute) bool {
	if r.Before == nil || r.After == nil {
		return false
	}
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if before == nil || after == nil {
		return false
	}
	if before.GetMove() == nil && after.GetMove() == nil && !r.ResumingDNSMove {
		return false
	}
	if !strings.EqualFold(r.Before.GetDomain(), r.After.GetDomain()) ||
		r.Before.GetFleet() == nil || r.After.GetFleet() == nil ||
		r.Before.GetTls() != r.After.GetTls() ||
		!sameServerSet(r.PreviousServers, r.Servers) {
		return false
	}
	finishingMove := before.GetMove() != nil && after.GetMove() == nil &&
		after.GetProvider() == before.GetMove().GetProvider() &&
		after.GetWay() == resourcev1.RouteWay_ROUTE_WAY_OWN_HTTPS
	return (before.GetProvider() == after.GetProvider() && before.GetWay() == after.GetWay()) || finishingMove
}

func isEntryNeutralEdit(r revision.PublishRoute) bool {
	if r.Before == nil || r.After == nil {
		return false
	}
	if !strings.EqualFold(r.Before.GetDomain(), r.After.GetDomain()) ||
		r.Before.GetFleet() == nil || r.After.GetFleet() == nil ||
		r.Before.GetTls() != r.After.GetTls() ||
		!sameServerSet(r.PreviousServers, r.Servers) {
		return false
	}
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if proto.Equal(before, after) {
		return true
	}
	// Changing only the manual certificate DNS-01 pin on an already-released
	// (ROUTE_WAY_FRONT) route touches no DNS records and cannot affect the entry.
	if before.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT && after.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT {
		bCopy := proto.CloneOf(before)
		aCopy := proto.CloneOf(after)
		bCopy.CertificateDnsProvider, bCopy.CertificateDnsZoneId = "", ""
		aCopy.CertificateDnsProvider, aCopy.CertificateDnsZoneId = "", ""
		return proto.Equal(bCopy, aCopy)
	}
	return false
}

// checkEntryRoute protects a Hetzner Cloud entry's DNS and target invariants
// across route edits (ADR 0125; ADR 0138, section 8, part e, E2).
//
// While a non-retired Hetzner Cloud entry exists for the domain, Dockwell allows:
//   - reviewed DNS provider move transitions (Start, Join/Adopt, Finish to
//     OWN_HTTPS, Cancel), which keep placement and TLS unchanged;
//   - DNS- and placement-neutral route edits (same domain, fleet, servers, TLS,
//     and publish spec, such as port or service changes) that cannot affect the
//     entry's targets or DNS; and
//   - reviewed server removals whose entry target detach/removal checks already
//     ran in PlanServerEntryRemoval (r.RemovesEntry or r.ServerRemoval).
//
// All other route edits (including moving the route to different servers,
// deleting the route, turning TLS off, or changing DNS publish settings outside
// a move) are refused with fact, consequence, and fix naming the Hetzner Cloud
// entry.
func checkEntryRoute(ctx context.Context, tx *store.Tx, r revision.PublishRoute) error {
	if r.RemovesEntry {
		return nil
	}
	domain := cmp.Or(r.Before.GetDomain(), r.After.GetDomain())
	if domain == "" {
		return nil
	}
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	entry := slices.IndexFunc(entries, func(a store.CloudAsset) bool {
		return strings.EqualFold(a.Name, domain) && !store.HistoricalEntry(a.State)
	})
	if entry < 0 {
		return nil
	}
	if r.ServerRemoval && r.Before != nil && r.After != nil &&
		strings.EqualFold(r.Before.GetDomain(), r.After.GetDomain()) &&
		r.Before.GetFleet() != nil && r.After.GetFleet() != nil &&
		r.Before.GetTls() == r.After.GetTls() &&
		proto.Equal(r.Before.GetPublish(), r.After.GetPublish()) {
		return nil
	}
	if isEntryNeutralEdit(r) || isEntryMoveTransition(r) {
		return nil
	}
	if entries[entry].Provider == cloud.DigitalOcean {
		if entries[entry].State != "ready" {
			return fmt.Errorf("%s has a reserved IP at DigitalOcean that needs review. Review it on the Servers page before changing the route or its servers", domain)
		}
		return fmt.Errorf("%s uses a reserved IP at DigitalOcean. Remove it in Traffic path before changing the route or its servers", domain)
	}
	if r.Before == nil {
		return fmt.Errorf("%s uses a Hetzner Cloud entry, so publishing a new route directly for it could conflict with the entry's DNS. Remove the Hetzner Cloud entry in Traffic path first", domain)
	}
	if r.After == nil || !strings.EqualFold(r.Before.GetDomain(), r.After.GetDomain()) || r.After.GetFleet() == nil || r.Before.GetTls() != r.After.GetTls() {
		return fmt.Errorf("%s uses a Hetzner Cloud entry, so removing this route or changing its domain, fleet setting, or TLS would break the entry's routing. Remove the Hetzner Cloud entry in Traffic path first", domain)
	}
	if !sameServerSet(r.PreviousServers, r.Servers) {
		return fmt.Errorf("%s uses a Hetzner Cloud entry, so changing which servers serve the domain could leave the entry pointing at servers that no longer serve it. Remove the Hetzner Cloud entry in Traffic path before changing the route's servers", domain)
	}
	beforeWay := r.Before.GetPublish().GetWay()
	if beforeWay == resourcev1.RouteWay_ROUTE_WAY_FRONT || beforeWay == resourcev1.RouteWay_ROUTE_WAY_UNSPECIFIED {
		return fmt.Errorf("%s uses a Hetzner Cloud entry, so changing its DNS publish settings directly would break the entry's DNS. Remove the Hetzner Cloud entry first", domain)
	}
	return fmt.Errorf("%s uses a Hetzner Cloud entry, so changing its DNS provider or publish mode directly would break the entry's DNS. Move its DNS provider in Traffic path or remove the Hetzner Cloud entry first", domain)
}
