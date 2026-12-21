// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (p *Publisher) guardedTarget(ctx context.Context, s dnsproviders.Saved, name string) (*target, error) {
	// Plans and their steps spend the general share, unless their caller (the
	// keeper, drift) named its own first.
	ctx = dnsproviders.EnsureShare(ctx, dnsproviders.ShareOther)
	api, err := p.Providers.OpenGuarded(ctx, s)
	if err != nil {
		return nil, err
	}
	zones, err := dnsproviders.ZonesFor(ctx, api, []string{name})
	if err != nil {
		return nil, err
	}
	apex := LongestCoveringZone(s.Spec.GetZones(), name)
	for _, z := range zones {
		if z.Name == apex {
			return &target{provider: s.Name, providerKind: s.Spec.GetProvider(), displayName: dnsprovider.DisplayName(s.Spec.GetProvider()), zone: z, guarded: api, connection: s.ID, fingerprint: dnsprovider.CredentialFingerprint(s.Spec), quotaScope: p.quotaScopeFrom(ctx, s)}, nil
		}
	}
	return nil, fmt.Errorf("%s doesn't cover %s. Dockwell can't publish it there. Connect its zone first", s.Name, name)
}

func (t *target) guardedRecords(ctx context.Context, name string, rows []store.CloudflareRecord) ([]dnsproviders.Record, error) {
	sets, err := t.guarded.ReadNames(ctx, t.zone, []string{name})
	if err != nil {
		return nil, err
	}
	var records []dnsproviders.Record
	for _, s := range sets {
		if s.PossibleWildcard && !slices.ContainsFunc(rows, func(w store.CloudflareRecord) bool {
			return sameRecordScope(w, t) && w.Name == s.Name && w.Type == s.Type && w.State == store.CloudflarePublished
		}) {
			continue
		}
		for _, v := range s.Values {
			id := dnsproviders.Identity{Kind: t.providerKind, ZoneID: t.zone.ID, Name: s.Name, Type: s.Type, Value: v, TTL: s.TTL, ProviderID: s.IDs[v]}
			records = append(records, dnsproviders.Record{ID: id.Key(), Name: s.Name, Type: s.Type, TTL: s.TTL, Content: v})
		}
	}
	return records, nil
}

func (p *Publisher) planGuarded(ctx context.Context, r revision.PublishRoute, t *target, rows []store.CloudflareRecord, want []dnsproviders.Record, servers map[string]string) ([]resource.Step, map[string]bool, error) {
	name := strings.ToLower(r.After.GetDomain())
	if len(r.After.GetPublish().GetTakesOver()) > 0 {
		return nil, nil, fmt.Errorf("%s has records Dockwell didn't make. Dockwell can't take them over. Remove them at %s and plan again", name, t.displayName)
	}
	// Preserve a held set on DNS-neutral edits. Only changes to its membership
	// or server assignments need to wait for the outcome of the create.
	held := map[string]bool{}
	keep := map[string]bool{}
	for i := range rows {
		w := &rows[i]
		if sameRecordScope(*w, t) && w.Name == name && (w.State == store.DNSWriting || w.State == store.DNSUnsure) {
			held[w.Type] = true
		}
	}
	for i := range rows {
		w := &rows[i]
		if !sameRecordScope(*w, t) || w.Name != name || !held[w.Type] {
			continue
		}
		if !slices.ContainsFunc(want, func(d dnsproviders.Record) bool {
			return d.Type == w.Type && d.Content == w.Content && servers[d.Content] == w.ServerID && w.Fleet == (servers != nil)
		}) {
			return nil, nil, fmt.Errorf("%s %s: %w", name, w.Type, dnsproviders.ErrUnsure)
		}
		keep[w.ID] = true
	}
	live, err := t.guardedRecords(ctx, name, rows)
	if err != nil {
		return nil, nil, err
	}
	for _, x := range live {
		if held[x.Type] {
			continue
		}
		if !slices.ContainsFunc(rows, func(w store.CloudflareRecord) bool {
			return sameRecordScope(w, t) && w.ID == x.ID && w.State == store.CloudflarePublished && w.TTL == x.TTL
		}) {
			return nil, nil, fmt.Errorf("%s already has a %s record at %s that Dockwell didn't make. Dockwell can't publish %s there without replacing it. Remove it at %s, then plan again", name, x.Type, t.displayName, name, t.displayName)
		}
	}
	var steps []resource.Step
	for _, d := range want {
		ttl := max(FleetTTL, t.zone.MinTTL)
		id := dnsproviders.Identity{Kind: t.providerKind, ZoneID: t.zone.ID, Name: name, Type: d.Type, Value: d.Content, TTL: ttl}
		if held[d.Type] {
			if !keep[id.Key()] {
				return nil, nil, fmt.Errorf("%s %s: %w", name, d.Type, dnsproviders.ErrUnsure)
			}
			continue
		}
		rec := &resource.ProviderRecord{Type: d.Type, Name: name, Content: d.Content, TTL: ttl, Server: servers[d.Content]}
		ps := resource.ProviderStep{Provider: t.provider, ProviderKind: t.providerKind, Action: resource.ProviderCreateRecord, Target: t.zone.Name, Name: name, ZoneID: t.zone.ID, Record: rec, To: recordWords(d)}
		if i := slices.IndexFunc(rows, func(w store.CloudflareRecord) bool { return w.ID == id.Key() }); i >= 0 {
			w := rows[i]
			if w.State != store.CloudflareWithdrawn && !slices.ContainsFunc(live, func(x dnsproviders.Record) bool { return x.ID == w.ID }) {
				return nil, nil, fmt.Errorf("%s no longer has the expected %s record for %s. Dockwell can't reuse its receipt. Check the record at %s and plan again", name, d.Type, d.Content, t.displayName)
			}
			keep[w.ID] = true
			if w.ServerID == rec.Server && w.Fleet == (servers != nil) {
				continue
			}
			ps.Action = resource.ProviderReplaceRecord
			rec.ID = w.ID
			steps = append(steps, step(r, resource.ActionUpdate, ps))
			continue
		}
		var state int
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			state, err = tx.DNSScope(ctx, store.DNSScope{Connection: t.connection, Fingerprint: t.fingerprint, Zone: t.zone.Name, Type: d.Type, Operation: "add", NameScope: dnsproviders.HostScope})
			return err
		}); err != nil {
			return nil, nil, err
		}
		var notes []string
		if dnsproviders.Have(state) != dnsproviders.Has {
			credential, refuser := "key", "server"
			if t.providerKind == dnsprovider.Route53 {
				refuser = t.displayName
			} else if t.providerKind != dnsprovider.RFC2136 {
				credential, refuser = "token", t.displayName
			}
			notes = append(notes, fmt.Sprintf("Dockwell hasn't confirmed the %s can update %s records at %s. If %s refuses, the change stops there and the records stay as they were.", credential, d.Type, name, refuserWords(refuser)))
		}
		if ttl > FleetTTL && servers != nil {
			notes = append(notes, TTLFloorNote(t.displayName, t.zone.Name, ttl))
		}
		ps.Routing = strings.Join(notes, " ")
		if servers != nil {
			ps.To += ", once the server serves " + name
		}
		steps = append(steps, step(r, resource.ActionCreate, ps))
	}
	return steps, keep, nil
}

func (p *Publisher) journal(t *target) dnsproviders.Journal {
	return dnsproviders.Journal{DB: p.DB, API: t.guarded, Provider: t.provider, Zone: t.zone, Changed: func(ctx context.Context, r store.CloudflareRecord) {
		p.note(ctx, ActionLetGo, r.RouteID, told{Provider: r.Provider, ProviderKind: r.ProviderKind, Target: r.Zone, Name: r.Name, Drift: true})
	}}
}

func refuserWords(r string) string {
	if r == "server" {
		return "the server"
	}
	return r
}

// TTLFloorNote says what a provider's TTL floor above 60 s means for a fleet
// domain, and how to lower it (ADR 0143, section 3).
func TTLFloorNote(provider, zone string, ttl int) string {
	how := fmt.Sprintf("up to %d minutes", (ttl+59)/60)
	switch {
	case ttl%3600 == 0 && ttl == 3600:
		how = "up to an hour"
	case ttl%3600 == 0:
		how = fmt.Sprintf("up to %d hours", ttl/3600)
	}
	return fmt.Sprintf("%s keeps %s's records for at least %d s, so a server that fails can stay in some visitors' DNS for %s. Ask %s to lower the domain's minimum TTL.", provider, zone, ttl, how, provider)
}

func changedProvider(s resource.ProviderStep) error {
	return fmt.Errorf("%s's DNS provider changed. Dockwell can't apply the saved step. Plan the change again", s.Name)
}

func (p *Publisher) applyGuarded(ctx context.Context, change string, route revision.PublishRoute, s resource.ProviderStep) error {
	if s.Action == resource.ProviderReleaseDNS || s.HandOverTo != "" {
		return GuardedMoveRefusal(s.Name, s.ProviderKind, "", true)
	}
	if s.Record == nil {
		return fmt.Errorf("the plan for %s has no DNS record. Dockwell can't apply this step. Plan the change again", s.Name)
	}
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return err
	}
	if t.guarded == nil || s.ProviderKind != t.providerKind {
		return changedProvider(s)
	}
	rec := s.Record
	r := store.CloudflareRecord{Provider: t.provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: rec.Name, Type: rec.Type, Content: rec.Content, TTL: rec.TTL, RouteID: route.ID, ChangeID: change, CreatedAt: p.now(), Fleet: rec.Server != "", ServerID: rec.Server}
	r.ID = dnsproviders.Receipt(r).Key()
	goal := dnswork.Publish
	switch s.Action {
	case resource.ProviderCreateRecord:
		if r.Fleet {
			goal = dnswork.Hold
		}
	case resource.ProviderDeleteRecord, resource.ProviderReplaceRecord:
		if rec.ID != r.ID {
			return fmt.Errorf("the planned ID for %s's %s record no longer matches its value. Dockwell left the record alone. Plan the change again", r.Name, r.Type)
		}
		var old store.CloudflareRecord
		if err := p.DB.View(ctx, func(tx *store.Tx) error { var e error; old, e = tx.CloudflareRecordByID(ctx, r.ID); return e }); err != nil {
			if s.Action == resource.ProviderDeleteRecord && errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}
		if old.RouteID != route.ID {
			return fmt.Errorf("%s's %s record belongs to another route. Dockwell left it alone. Review the routes and plan again", r.Name, r.Type)
		}
		if s.Action == resource.ProviderReplaceRecord {
			return dnsproviders.WithLeases(ctx, p.DB, t.provider, t.zone.ID, []dnsproviders.RRSet{{Name: r.Name, Type: r.Type}}, func(ctx context.Context, l *dnsproviders.Leases) error {
				return l.Commit(ctx, func(tx *store.Tx) error {
					cur, e := tx.CloudflareRecordByID(ctx, r.ID)
					if e != nil {
						return e
					}
					if cur.RouteID != route.ID || cur.State != store.CloudflarePublished && cur.State != store.CloudflareWithdrawn {
						return fmt.Errorf("the receipt for %s's %s record changed. Dockwell left it alone. Check the record and plan again", r.Name, r.Type)
					}
					cur.Fleet, cur.ServerID = r.Fleet, r.ServerID
					return tx.PutCloudflareRecord(ctx, cur)
				})
			})
		}
		goal = dnswork.Remove
		r = old
	default:
		return fmt.Errorf("%s doesn't support this DNS step for %s. Dockwell left its records alone. Plan the change again", t.displayName, r.Name)
	}
	return p.journal(t).Run(ctx, []dnswork.Intent{{Row: r, Goal: goal}})
}

// GuardedBatch is the keeper's sole write for one provider and zone.
func (p *Publisher) GuardedBatch(ctx context.Context, intents []dnswork.Intent) error {
	if len(intents) == 0 {
		return nil
	}
	// The keeper pays from its reserve, from the zone's discovery on: the share
	// is named before anything is read. Putting servers back stops before a
	// domain's last writes of the day; taking them out doesn't (ADR 0143, section 7).
	restores := slices.ContainsFunc(intents, func(in dnswork.Intent) bool { return in.Goal == dnswork.Publish || in.Goal == dnswork.Readdress })
	share := dnsproviders.ShareKeeper
	if restores {
		share = dnsproviders.ShareRestore
	}
	first := intents[0].Row
	t, err := p.target(dnsproviders.WithShare(ctx, share), first.Provider, first.Name)
	if err != nil {
		return err
	}
	if t.guarded == nil || !sameRecordScope(first, t) {
		return fmt.Errorf("%s moved to another DNS zone. Dockwell left its records alone. Check the connected zones", first.Name)
	}
	j := p.journal(t)
	run := func(batch []dnswork.Intent) error {
		ctx := dnsproviders.WithShare(ctx, share)
		if err := j.Run(ctx, batch); err != nil {
			return err
		}
		for i := range batch {
			if done := batch[i].Committed; done != nil {
				done()
			}
		}
		return nil
	}
	err = run(intents)
	if restores && errors.Is(err, dnsproviders.ErrBudget) {
		withdrawals := slices.DeleteFunc(slices.Clone(intents), func(in dnswork.Intent) bool { return in.Goal == dnswork.Publish || in.Goal == dnswork.Readdress })
		if len(withdrawals) > 0 {
			share = dnsproviders.ShareKeeper
			return errors.Join(err, run(withdrawals))
		}
		return err
	}
	if len(intents) > 1 && (errors.Is(err, dnsproviders.ErrRefused) || errors.Is(err, dnsproviders.ErrRRSetChanged) || errors.Is(err, dnsproviders.ErrNotOurs) || errors.Is(err, dnsproviders.ErrLastLiveRecord) || errors.Is(err, dnsproviders.ErrUnsure)) {
		var failures []error
		for idx := range intents {
			in := intents[idx]
			failures = append(failures, run([]dnswork.Intent{in}))
		}
		return errors.Join(failures...)
	}
	return err
}

func (p *Publisher) guardedDrift(ctx context.Context, rows []store.CloudflareRecord) error {
	held, err := p.Providers.Held(ctx)
	if err != nil {
		return err
	}
	if held && len(rows) > 0 {
		saved, err := p.Providers.Named(ctx, rows[0].Provider)
		if err != nil {
			return err
		}
		return p.Providers.VerifyReceipts(ctx, saved, rows, false)
	}
	if len(rows) == 0 {
		return nil
	}
	t, err := p.target(ctx, rows[0].Provider, rows[0].Name)
	if err != nil {
		return err
	}
	if t.guarded == nil || !sameRecordScope(rows[0], t) {
		return fmt.Errorf("%s moved to another DNS zone. Dockwell left its records alone. Check the connected zones", rows[0].Name)
	}
	journal := p.journal(t)
	intents := make([]dnswork.Intent, 0, len(rows))
	for idx := range rows {
		r := rows[idx]
		goal := dnswork.Inspect
		if r.Type == "TXT" && p.now().Sub(r.CreatedAt).Minutes() > 10 && r.State != store.DNSUnsure {
			goal = dnswork.Remove
		}
		intents = append(intents, dnswork.Intent{Row: r, Goal: goal})
	}
	var failures []error
	for _, err := range journal.Drift(ctx, intents) {
		if err != nil && !errors.Is(err, dnsproviders.ErrUnsure) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

func (p *Publisher) checkGuardedProvider(ctx context.Context, pp revision.PublishProvider, rows []store.CloudflareRecord, serving map[string]*resourcev1.DnsProvider) error {
	all, err := p.Providers.All(ctx)
	if err != nil {
		return err
	}
	byName := map[string]*resourcev1.DnsProvider{}
	for _, s := range all {
		byName[s.Name] = s.Spec
	}
	for name, s := range serving {
		byName[name] = s
	}
	for name, other := range byName {
		if name == pp.Ref.Name || !dnsprovider.IsGuarded(other.GetProvider()) {
			continue
		}
		for _, zone := range pp.After.GetZones() {
			if slices.Contains(other.GetZones(), zone) {
				return fmt.Errorf("%s is already connected through %s. Only one RFC 2136, deSEC, DigitalOcean or Route 53 connection can hold it. Remove it from %s first", zone, name, name)
			}
		}
	}
	if pp.Before != nil && dnsprovider.CredentialFingerprint(pp.Before) == dnsprovider.CredentialFingerprint(pp.After) {
		return nil
	}
	s := dnsproviders.Saved{ID: pp.ID, Name: pp.Ref.Name, Spec: pp.After}
	if err := p.Providers.VerifyReceipts(ctx, s, rows, true); err != nil {
		return err
	}
	return nil
}

func guardedCloudRefusal(kind, domain string) error {
	if kind == dnsprovider.DigitalOcean {
		return fmt.Errorf("DigitalOcean DNS can't hold a cloud entry's records for %s. Its reserved IP can't be published there. Publish %s through Hetzner DNS or Cloudflare to use one", domain, domain)
	}
	return fmt.Errorf("%s can't hold a cloud entry's records for %s. Dockwell can't publish a load balancer or floating IP there. Publish %s through Hetzner DNS or Cloudflare to use one", dnsprovider.DisplayName(kind), domain, domain)
}

// GuardedMoveRefusal also covers a direct edit or joining a zone batch.
func GuardedMoveRefusal(domain, fromKind, toKind string, release bool) error {
	if !dnsprovider.IsGuarded(fromKind) && !dnsprovider.IsGuarded(toKind) {
		return nil
	}
	from, to := dnsprovider.DisplayName(fromKind), dnsprovider.DisplayName(toKind)
	if release {
		return fmt.Errorf("%s's records for %s can't be handed over yet. Dockwell still manages them. Remove the domain to stop Dockwell managing them", from, domain)
	}
	return fmt.Errorf("moving %s from %s to %s isn't supported yet. Its records stay at %s. Keep it there, or remove the domain and add it again at %s. It will have no records between the two changes", domain, from, to, from, to)
}

func (p *Publisher) checkGuardedMoves(ctx context.Context, r revision.PublishRoute) error {
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if r.After == nil {
		return nil
	}
	from := cmp.Or(before.GetProvider(), after.GetProvider())
	to := cmp.Or(after.GetMove().GetProvider(), before.GetMove().GetProvider(), after.GetProvider())
	release := after.GetReleaseDnsMove() || before.GetProvider() != "" && (after == nil || after.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT)
	if from == "" || from == to && !release {
		return nil
	}
	return GuardedMoveRefusal(r.After.GetDomain(), p.providerKindOf(ctx, from), p.providerKindOf(ctx, to), release)
}

func (p *Publisher) checkLateMarkers(ctx context.Context, provider string) {
	var markers []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error { var err error; markers, err = tx.DNSMarkers(ctx); return err }); err != nil {
		return
	}
	if len(markers) == 0 {
		return
	}
	for idx := range markers {
		m := markers[idx]
		if provider != "" && provider != m.Provider {
			continue
		}
		t, err := p.target(ctx, m.Provider, m.Zone)
		if err != nil || t.guarded == nil || t.zone.ID != m.ZoneID {
			continue
		}
		m.ProviderKind = t.providerKind
		_ = p.journal(t).CheckMarker(ctx, m)
	}
	_ = p.DB.Update(ctx, func(tx *store.Tx) error { return tx.ForgetDNSMarker(ctx, "") })
}
