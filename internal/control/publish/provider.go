// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// A DNS provider's own steps at Cloudflare, which belong to no route: setting a zone
// to Full (strict) for an admin, and back, and putting back records made by hand
// that Dockwell keeps a copy of. They're steps of the provider's change, run by the
// control plane under its own server's plan (ADR 0104, sections 2 and 8).

// strict is Cloudflare's name for Full (strict).
const strict = "strict"

// modeWords is a zone's SSL/TLS mode as the dashboard says it.
func modeWords(mode string) string {
	switch mode {
	case "off":
		return "Off"
	case "flexible":
		return "Flexible"
	case "full":
		return "Full"
	case strict:
		return "Full (strict)"
	}
	return mode
}

// planProvider plans a DNS provider's steps: each zone it adds to its strict zones
// set to Full (strict), each it takes off put back to the mode it had, and each kept
// record it names put back where its name is free. It also enforces provider-kind
// immutability (E8), refuses removing a connection while records still name it
// unless the same change removes or reassigns those routes (F2), and refuses a
// token or zone edit that moves a zone with existing records to another zone ID (F3).
func (p *Publisher) planProvider(ctx context.Context, pp revision.PublishProvider, allReceipts []store.CloudflareRecord, inChange map[string]*resourcev1.Route) ([]resource.Step, error) {
	if pp.Before != nil && pp.After != nil && pp.Before.GetProvider() != pp.After.GetProvider() {
		return nil, fmt.Errorf("a DNS provider's kind can't change from %s to %s once it exists. Connect a new DNS provider instead", dnsprovider.DisplayName(pp.Before.GetProvider()), dnsprovider.DisplayName(pp.After.GetProvider()))
	}
	before, after := pp.Before.GetStrictZones(), pp.After.GetStrictZones()
	name := pp.Ref.Name
	var steps []resource.Step
	add := func(action resource.Action, ps resource.ProviderStep, access ...resource.Access) {
		steps = append(steps, resource.Step{Ref: pp.Ref, Decision: resource.Decision{Action: action, Provider: &ps, HostAccess: access}})
	}
	releasedByChange := func(routeID string) bool {
		afterRoute, inThisChange := inChange[routeID]
		if !inThisChange {
			return false
		}
		pub := afterRoute.GetPublish()
		return pub == nil || pub.GetWay() == resourcev1.RouteWay_ROUTE_WAY_FRONT || (pub.GetProvider() != name && pub.GetMove().GetProvider() != name)
	}
	if pp.After == nil {
		// A provider that goes can't put back what it set: its token goes with it.
		for _, zone := range before {
			if set, err := p.modeSet(ctx, name, zone); err != nil || set {
				return nil, errors.Join(err, fmt.Errorf("%s set %s to Full (strict) for Dockwell. Take it off the provider's strict zones first, so its mode goes back, then remove the provider", name, zone))
			}
		}
		// Refuse removing a DNS connection while any active DNS provider move
		// names it as source or destination (ADR 0138).
		var activeMoves []store.DNSProviderMove
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			activeMoves, err = tx.DNSProviderMovesActive(ctx)
			return err
		}); err != nil {
			return nil, err
		}
		var moveDomains []string
		for i := range activeMoves {
			mv := &activeMoves[i]
			if mv.FromProvider != name && mv.ToProvider != name {
				continue
			}
			if releasedByChange(mv.RouteID) {
				continue
			}
			if !slices.Contains(moveDomains, mv.Domain) {
				moveDomains = append(moveDomains, mv.Domain)
			}
		}
		if len(moveDomains) > 0 {
			if len(moveDomains) == 1 {
				return nil, fmt.Errorf("%s is part of an active DNS provider move for %s. Finish or cancel the move in Traffic path, or ask an install admin to choose Release DNS management", name, moveDomains[0])
			}
			return nil, fmt.Errorf("%s is part of active DNS provider moves for %s and %d other domains. Finish or cancel the moves in Traffic path, or ask an install admin to choose Release DNS management", name, moveDomains[0], len(moveDomains)-1)
		}
		// F2: Refuse removing a DNS connection while any managed DNS record
		// still names it, unless the same change removes or reassigns those routes.
		if err := p.checkCertificateConnectionRemoval(ctx, name, inChange); err != nil {
			return nil, err
		}
		var heldDomains []string
		for i := range allReceipts {
			w := &allReceipts[i]
			if w.Provider != name || releasedByChange(w.RouteID) {
				continue
			}
			if !slices.Contains(heldDomains, w.Name) {
				heldDomains = append(heldDomains, w.Name)
			}
		}
		if len(heldDomains) > 0 {
			if len(heldDomains) == 1 {
				return nil, fmt.Errorf("%s still holds DNS records for %s. Remove that domain first, then remove the provider", name, heldDomains[0])
			}
			return nil, fmt.Errorf("%s still holds DNS records for %s and %d other domains. Remove those domains first, then remove the provider", name, heldDomains[0], len(heldDomains)-1)
		}
		return nil, nil
	}
	if pp.Before == nil {
		// F2: Refuse reconnecting a provider name as a different kind while
		// orphaned records still name it under another kind.
		for i := range allReceipts {
			w := &allReceipts[i]
			if w.Provider != name || releasedByChange(w.RouteID) {
				continue
			}
			if wKind := recordKindOf(*w); wKind != pp.After.GetProvider() {
				return nil, fmt.Errorf("%s still has DNS records from %s, so it can't be connected as %s. Pick another connection name", name, dnsprovider.DisplayName(wKind), dnsprovider.DisplayName(pp.After.GetProvider()))
			}
		}
	}
	// R1: an edit that stops this connection proving a fleet route's certificate
	// is refused, as removing it is (ADR 0138).
	if pp.Before != nil {
		if err := p.checkProviderCertificates(ctx, pp, inChange); err != nil {
			return nil, err
		}
	}
	// F3: A token or zone change on a connection must keep every zone that has
	// managed DNS records at the same zone ID.
	if pp.Before != nil && (pp.Before.GetApiToken() != pp.After.GetApiToken() ||
		pp.Before.GetUseCloudProject() != pp.After.GetUseCloudProject() ||
		!slices.Equal(pp.Before.GetZones(), pp.After.GetZones())) {
		type pinnedZone struct {
			zone   string
			zoneID string
			domain string
			kind   string
		}
		var pinned []pinnedZone
		seenZone := map[string]bool{}
		for i := range allReceipts {
			w := &allReceipts[i]
			if w.Provider != name || w.ZoneID == "" || releasedByChange(w.RouteID) {
				continue
			}
			zName := w.Zone
			if zName == "" {
				zName = w.Name
			}
			key := strings.ToLower(zName) + "\x00" + w.ZoneID
			if seenZone[key] {
				continue
			}
			seenZone[key] = true
			pinned = append(pinned, pinnedZone{zone: zName, zoneID: w.ZoneID, domain: w.Name, kind: recordKindOf(*w)})
		}
		if len(pinned) > 0 {
			proposed := dnsproviders.Saved{ID: pp.ID, Name: name, Spec: pp.After}
			for _, pz := range pinned {
				t, err := p.targetFrom(ctx, proposed, pz.domain)
				if err != nil {
					return nil, err
				}
				if t.zone.ID != pz.zoneID {
					return nil, &revision.LiveProviderMoveError{
						Domain:       pz.domain,
						FromProvider: name,
						FromKind:     pz.kind,
						ToProvider:   name,
						ToKind:       pp.After.GetProvider(),
						SubReason:    "same_connection_different_zone",
						Message: fmt.Sprintf(
							"the updated token for %s resolves %s to a different zone (%s instead of %s) while it still holds DNS records. Keep the same zone or connect a new DNS provider instead",
							name, pz.zone, t.zone.ID, pz.zoneID,
						),
					}
				}
			}
		}
	}
	for _, zone := range after {
		if slices.Contains(before, zone) {
			continue
		}
		if pp.Before == nil {
			return nil, fmt.Errorf("%s isn't saved yet, so it can't set %s to Full (strict). Save it, then set its strict zones", name, zone)
		}
		t, err := p.target(ctx, name, zone)
		if err != nil {
			return nil, err
		}
		if t.proxy == nil {
			return nil, fmt.Errorf("%s doesn't manage zone SSL modes", t.displayName)
		}
		mode, _, err := t.proxy.SSLMode(ctx, t.zone)
		if err != nil {
			return nil, fmt.Errorf("can't read %s's SSL mode at Cloudflare: %w", zone, err)
		}
		if mode == strict {
			continue
		}
		proxied, err := t.proxy.RecordsProxied(ctx, t.zone)
		if err != nil {
			return nil, fmt.Errorf("can't read %s's proxied names at Cloudflare: %w", zone, err)
		}
		// Each name the mode changes, and those it can break, which an admin approves:
		// the panel's first, then the names Dockwell doesn't publish (the review's M3).
		all, atRisk := p.zoneModeNames(ctx, proxied)
		add(resource.ActionUpdate, resource.ProviderStep{
			Provider: name, ProviderKind: t.providerKind, Action: resource.ProviderSetZoneMode, Target: zone, Name: zone, Was: modeWords(mode), To: modeWords(strict),
			Routing: strictWords(zone, all, atRisk), ZoneID: t.zone.ID, Mode: strict,
		}, resource.Access{Kind: resource.AccessZoneMode, Path: zone, Detail: listed(atRisk, len(atRisk))})
	}
	for _, zone := range before {
		if slices.Contains(after, zone) {
			continue
		}
		t, err := p.target(ctx, name, zone)
		if err != nil {
			return nil, err
		}
		var held store.CloudflareZoneMode
		found := true
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			held, err = tx.CloudflareZoneModeOf(ctx, t.zone.ID)
			if errors.Is(err, store.ErrNotFound) {
				found = false
				return nil
			}
			return err
		}); err != nil {
			return nil, err
		}
		if !found || held.Provider != name {
			// Dockwell didn't change it through this provider, so there's nothing of its
			// to put back (the review's L2).
			continue
		}
		if t.proxy == nil {
			return nil, fmt.Errorf("%s doesn't manage zone SSL modes", t.displayName)
		}
		proxied, err := t.proxy.RecordsProxied(ctx, t.zone)
		if err != nil {
			return nil, fmt.Errorf("can't read %s's proxied names at Cloudflare: %w", zone, err)
		}
		all, _ := p.zoneModeNames(ctx, proxied)
		add(resource.ActionUpdate, resource.ProviderStep{
			Provider: name, ProviderKind: t.providerKind, Action: resource.ProviderSetZoneMode, Target: zone, Name: zone, Was: modeWords(strict), To: modeWords(held.Was),
			Routing: putBackWords(zone, held.Was, all), ZoneID: t.zone.ID, Mode: held.Was,
		})
	}
	// The second token taken off while Dockwell holds rules it wrote with it: the API
	// token does tunnels from then on, which the plan says (the review's L4).
	if pp.Before.GetTunnelApiToken() != "" && pp.After.GetTunnelApiToken() == "" {
		var rules []store.CloudflareRule
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			var err error
			rules, err = tx.CloudflareRulesAll(ctx)
			return err
		}); err != nil {
			return nil, err
		}
		held := slices.DeleteFunc(rules, func(r store.CloudflareRule) bool { return r.Provider != name })
		if len(held) > 0 {
			add(resource.ActionNone, resource.ProviderStep{
				Provider: name, ProviderKind: pp.After.GetProvider(), Action: resource.ProviderKeepRule, Name: name, Skip: true,
				Routing: fmt.Sprintf("Dockwell holds %d rules in tunnels written with the tunnels' token, which the API token writes from now on. Check it under Integrations, or removing those routes fails", len(held)),
			})
		}
	}
	for _, id := range pp.After.GetPutBack() {
		ps, access, err := p.planPutBack(ctx, name, id)
		if err != nil {
			return nil, err
		}
		action := resource.ActionCreate
		if ps.Skip {
			action = resource.ActionNone
		}
		add(action, ps, access...)
	}
	return steps, nil
}

// planPutBack plans putting back a kept record where its name is free at
// Cloudflare. Where the name holds a record, the step says so and writes nothing:
// putting it back never replaces anything. It writes someone's record, so it takes
// an admin with a fresh passkey (cloudflare_takeover).
func (p *Publisher) planPutBack(ctx context.Context, provider, id string) (resource.ProviderStep, []resource.Access, error) {
	var k store.CloudflareRecord
	var moves store.DNSProviderMove
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		k, err = tx.CloudflareRecordByID(ctx, id)
		if err != nil {
			return err
		}
		moves, err = tx.DNSProviderMoveOf(ctx, k.Name)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}); err != nil || k.Type != store.CloudflarePendingType || k.Provider != provider {
		return resource.ProviderStep{}, nil, fmt.Errorf("%s keeps no record %s. The provider's info lists the ones it keeps", provider, id)
	}
	var old dnsproviders.Record
	if err := json.Unmarshal([]byte(k.Replaced), &old); err != nil {
		return resource.ProviderStep{}, nil, fmt.Errorf("the record kept as %s can't be read: %w", id, err)
	}
	t, err := p.target(ctx, provider, k.Name)
	if err != nil {
		return resource.ProviderStep{}, nil, err
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, k.Name)
	if err != nil {
		return resource.ProviderStep{}, nil, fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, k.Name, err)
	}
	ps := resource.ProviderStep{
		Provider: provider, ProviderKind: t.providerKind, Action: resource.ProviderRestoreRecord, Target: k.Zone, Name: k.Name, To: recordWords(old), ZoneID: k.ZoneID, Pending: k.ID,
		Record: &resource.ProviderRecord{Type: old.Type, Name: old.Name, Content: old.Content, Proxied: old.Proxied, TTL: old.TTL, Comment: old.Comment},
	}
	if old.ID != "" && moves.RestorePeers != "" {
		var saved []resource.ProviderStep
		if err := json.Unmarshal([]byte(moves.RestorePeers), &saved); err != nil {
			return resource.ProviderStep{}, nil, err
		}
		for i := range saved {
			peer := &saved[i]
			if peer.Provider == provider && peer.ZoneID == k.ZoneID && strings.EqualFold(peer.Name, k.Name) &&
				slices.ContainsFunc(peer.RestorePeers, func(r resource.ProviderRecord) bool {
					return r.ID == old.ID && sameRestoreValue(r, old)
				}) {
				ps.RestorePeers = peer.RestorePeers
				break
			}
		}
	}
	if i := slices.IndexFunc(there, func(x dnsproviders.Record) bool {
		return addressLike(x.Type) && !slices.ContainsFunc(ps.RestorePeers, func(peer resource.ProviderRecord) bool {
			return sameRestoreValue(peer, x)
		})
	}); i >= 0 {
		ps.Skip, ps.Was = true, recordWords(there[i])
		ps.Routing = k.Name + " holds " + recordWords(there[i]) + " now, so the record kept isn't put back. Free the name, then put it back"
		return ps, nil, nil
	}
	return ps, []resource.Access{{Kind: resource.AccessCloudflareTakeover, Path: k.Name, Detail: recordWords(old), Type: t.providerKind}}, nil
}

// modeSet says Dockwell set zone's mode through provider, and keeps what it was.
func (p *Publisher) modeSet(ctx context.Context, provider, zone string) (bool, error) {
	t, err := p.target(ctx, provider, zone)
	if err != nil {
		return false, err
	}
	set := false
	err = p.DB.View(ctx, func(tx *store.Tx) error {
		m, err := tx.CloudflareZoneModeOf(ctx, t.zone.ID)
		set = err == nil && m.Provider == provider
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	})
	return set, err
}

// zoneModeNames are the proxied names a zone's mode changes how Cloudflare reaches,
// leaving out names on a tunnel, which the mode doesn't touch, with the panel's
// first, then the names Dockwell doesn't publish, then its own. atRisk are those
// that can stop answering under Full (strict): the panel's and the ones Dockwell
// doesn't publish, whose server's certificate it can't vouch for.
func (p *Publisher) zoneModeNames(ctx context.Context, proxied []dnsproviders.Record) (all, atRisk []string) {
	var panel []string
	if p.Panel != nil {
		panel = p.Panel(ctx).Names()
	}
	ours := "dockwell " + p.Install + " "
	var first, theirs, own []string
	for _, r := range proxied {
		if strings.HasSuffix(r.Content, ".cfargotunnel.com") || slices.Contains(all, r.Name) {
			continue
		}
		all = append(all, r.Name)
		switch {
		case slices.ContainsFunc(panel, func(n string) bool { return strings.EqualFold(n, r.Name) }):
			first = append(first, r.Name)
		case !strings.HasPrefix(r.Comment, ours):
			theirs = append(theirs, r.Name)
		default:
			own = append(own, r.Name)
		}
	}
	slices.Sort(theirs)
	slices.Sort(own)
	atRisk = slices.Concat(first, theirs)
	return slices.Concat(first, theirs, own), atRisk
}

// strictWords says what Full (strict) does to names, every one named.
func strictWords(zone string, names, atRisk []string) string {
	if len(names) == 0 {
		return "No name in " + zone + " is proxied outside a tunnel now"
	}
	// The names at risk come first, each by name; Dockwell's own, which it vouches
	// for, as a count past them (the re-check's A-L1).
	said := "Cloudflare reaches each over HTTPS with a certificate it checks, so a name whose server has none valid stops answering: "
	if len(atRisk) == 0 {
		return said + listed(names, len(names))
	}
	out := said + listed(atRisk, len(atRisk))
	if ours := len(names) - len(atRisk); ours == 1 {
		out += ", and 1 name Dockwell publishes"
	} else if ours > 1 {
		out += ", and " + strconv.Itoa(ours) + " names Dockwell publishes"
	}
	return out
}

// maxNamed is how many names a plan's line names before it counts the rest.
const maxNamed = 20

// listed names up to maxNamed of names, then counts the rest of total.
func listed(names []string, total int) string {
	if len(names) > maxNamed {
		names = names[:maxNamed]
	}
	out := strings.Join(names, ", ")
	if rest := total - len(names); rest == 1 {
		out += ", and 1 more"
	} else if rest > 1 {
		out += ", and " + strconv.Itoa(rest) + " more"
	}
	return out
}

// putBackWords says what putting a zone's mode back does to names.
func putBackWords(zone, mode string, names []string) string {
	if len(names) == 0 {
		return "No name in " + zone + " is proxied outside a tunnel now"
	}
	return "Cloudflare reaches each as " + modeWords(mode) + " says again: " + listed(names, len(names))
}

// setZoneMode sets a zone's mode as its step says. Setting Full (strict) keeps what
// the mode was first, so a crash between the two loses nothing, and taking it off
// puts that back, only while the zone still reads Full (strict): one changed in
// Cloudflare since stays, and is let go.
func (p *Publisher) setZoneMode(ctx context.Context, changeID string, s resource.ProviderStep) (string, error) {
	t, err := p.target(ctx, s.Provider, s.Name)
	if err != nil {
		return "", err
	}
	if t.proxy == nil {
		return "", fmt.Errorf("%s doesn't manage zone SSL modes", t.displayName)
	}
	if s.ZoneID != "" && t.zone.ID != s.ZoneID {
		return "", fmt.Errorf("%s is another zone at Cloudflare than when the change was planned. Plan it again", s.Name)
	}
	defer p.cache.forget("ssl:" + t.provider + ":" + t.zone.ID)
	mode, _, err := t.proxy.SSLMode(ctx, t.zone)
	if err != nil {
		return "", fmt.Errorf("can't read %s's SSL mode at Cloudflare: %w", s.Name, err)
	}
	var held store.CloudflareZoneMode
	found := true
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		held, err = tx.CloudflareZoneModeOf(ctx, t.zone.ID)
		if errors.Is(err, store.ErrNotFound) {
			found = false
			return nil
		}
		return err
	}); err != nil {
		return "", err
	}
	write := func(to string) error {
		if err := t.proxy.SetSSLMode(ctx, t.zone, to); err != nil {
			if denied(err) {
				return fmt.Errorf("can't set %s's SSL mode: the token lacks Zone Settings edit. Add it to this token at %s, then apply again", s.Name, dnsproviders.TokenPage(t.zone.Account))
			}
			return fmt.Errorf("can't set %s's SSL mode: %w", s.Name, err)
		}
		return nil
	}
	if s.Mode == strict {
		switch {
		case mode == strict && !found:
			return "", letGo{s.Name + " is on Full (strict) already"}
		case mode == strict:
			return "", nil
		}
		if !found {
			if err := p.DB.Update(ctx, func(tx *store.Tx) error {
				return tx.PutCloudflareZoneMode(ctx, store.CloudflareZoneMode{ZoneID: t.zone.ID, Provider: s.Provider, Zone: t.zone.Name, Was: mode, ChangeID: changeID, SetAt: p.now()})
			}); err != nil {
				return "", err
			}
		}
		return "", write(strict)
	}
	forget := func() error {
		return p.DB.Update(ctx, func(tx *store.Tx) error { return tx.DeleteCloudflareZoneMode(ctx, t.zone.ID) })
	}
	switch {
	case !found:
		return "", letGo{"Dockwell didn't set " + s.Name + "'s mode, so it stays " + modeWords(mode)}
	case held.Provider != s.Provider:
		return "", letGo{held.Provider + " set " + s.Name + "'s mode, so it's that provider's to put back"}
	case mode == held.Was:
		// Put back already, by a step a crash cut short.
		return "", forget()
	case mode != strict:
		if err := forget(); err != nil {
			return "", err
		}
		return "", letGo{s.Name + "'s mode was changed in Cloudflare since, so it stays " + modeWords(mode)}
	}
	if err := write(held.Was); err != nil {
		return "", err
	}
	// What was read, as a dashboard edit between the read and the write would be
	// replaced (the review's L3).
	return s.Name + " read " + modeWords(mode) + ", and is " + modeWords(held.Was) + " again", forget()
}

// Kept lists the records made by hand that provider keeps a copy of, with whether
// each name is free at Cloudflare now: a record replaced by a route that was
// removed while its name held something else. Below an admin, a record's content
// isn't said, as a proxied record's is the origin address (ADR 0104, M12).
func (p *Publisher) Kept(ctx context.Context, provider string, admin bool) ([]*dockwellv1.KeptRecord, error) {
	var kept []store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		all, err := tx.CloudflarePendingAll(ctx)
		for i := range all {
			if all[i].Provider == provider {
				kept = append(kept, all[i])
			}
		}
		return err
	}); err != nil {
		return nil, err
	}
	// Whether each name is free is read through the check's 30 s cache, and the list
	// waits on Cloudflare for a few seconds at most.
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out := make([]*dockwellv1.KeptRecord, 0, len(kept))
	for i := range kept {
		k := &kept[i]
		var old dnsproviders.Record
		_ = json.Unmarshal([]byte(k.Replaced), &old)
		rec := &dockwellv1.KeptRecord{Id: k.ID, Name: k.Name, KeptAt: timestamppb.New(k.CreatedAt)}
		if admin {
			rec.Record = recordWords(old)
		}
		if t, err := p.target(ctx, provider, k.Name); err == nil {
			t.cached = true
			if there, err := readFor(p, t, "at:"+provider+":"+t.zone.ID+":"+k.Name, func() ([]dnsproviders.Record, error) { return t.dns.RecordsAt(ctx, t.zone, k.Name) }); err == nil {
				rec.NameFree = !slices.ContainsFunc(there, func(x dnsproviders.Record) bool { return addressLike(x.Type) })
			}
		}
		out = append(out, rec)
	}
	return out, nil
}
