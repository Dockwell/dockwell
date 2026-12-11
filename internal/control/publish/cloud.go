// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func (p *Publisher) entryDirectRows(ctx context.Context, domain string) ([]store.CloudflareRecord, error) {
	var direct []store.CloudflareRecord
	err := p.DB.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.CloudflareRecordsAll(ctx)
		for i := range rows {
			r := &rows[i]
			if r.Name == domain && (r.Type == "A" || r.Type == "AAAA") {
				direct = append(direct, *r)
			}
		}
		return err
	})
	return direct, err
}

func (p *Publisher) entryRows(ctx context.Context, domain string) (*target, []store.CloudflareRecord, error) {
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
	t, direct, err := p.entryRows(ctx, a.Name)
	if err != nil {
		return err
	}
	comment := "dockwell fleet entry " + a.Marker
	there, err := t.dns.RecordsAt(ctx, t.zone, a.Name)
	if err != nil {
		return err
	}
	if enable {
		if err := verifyEntryRecords(t.displayName, there, direct, comment, nil); err != nil {
			return err
		}
		for _, raw := range []string{a.IPv4, a.IPv6} {
			ip, err := netip.ParseAddr(raw)
			if err != nil {
				continue
			}
			typ := "A"
			if ip.Is6() {
				typ = "AAAA"
			}
			if !slices.ContainsFunc(there, func(r dnsproviders.Record) bool {
				return r.Type == typ && r.Content == raw && r.Comment == comment && !r.Proxied
			}) {
				if _, err := t.dns.CreateRecord(ctx, t.zone, dnsproviders.Record{
					Name: a.Name, Content: raw, Type: typ, TTL: 60, Comment: comment,
				}); err != nil {
					return err
				}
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
	if !slices.ContainsFunc(there, func(r dnsproviders.Record) bool { return r.Comment == comment }) &&
		!slices.ContainsFunc(direct, func(r store.CloudflareRecord) bool { return r.State == store.CloudflareWithdrawn }) {
		return nil
	}
	return p.restoreEntryDNS(ctx, t, direct, there, a, EntryFallback{}, func(r store.CloudflareRecord) bool { return healthy(r.ServerID) })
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
	t, direct, err := p.entryRows(ctx, a.Name)
	if err != nil {
		return false, err
	}
	working := slices.ContainsFunc(direct, eligible)
	if !working && !options.Emergency {
		return false, nil
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, a.Name)
	if err != nil {
		return false, err
	}
	return working, p.restoreEntryDNS(ctx, t, direct, there, a, options, eligible)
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
	comment := "dockwell fleet entry " + a.Marker
	for _, r := range there {
		if (r.Type == "A" || r.Type == "AAAA") && strings.EqualFold(r.Name, a.Name) && r.Comment == comment {
			if err := t.dns.Delete(ctx, t.zone, r.ID); err != nil && !notFound(err) {
				return err
			}
		}
	}
	return nil
}

// checkEntryRoute protects the direct DNS needed by an entry's removal plan,
// including when deleting a route as part of its project or environment.
func checkEntryRoute(ctx context.Context, tx *store.Tx, r revision.PublishRoute) error {
	domain := r.Before.GetDomain()
	before, after := r.Before.GetPublish(), r.After.GetPublish()
	if r.RemovesEntry || r.Before.GetFleet() == nil || before == nil ||
		domain == r.After.GetDomain() && r.After.GetFleet() != nil &&
			before.GetProvider() == after.GetProvider() && before.GetWay() == after.GetWay() {
		return nil
	}
	entries, err := tx.CloudAssets(ctx, string(cloud.EntryKind))
	if err != nil {
		return err
	}
	if slices.ContainsFunc(entries, func(a store.CloudAsset) bool { return a.Name == domain && a.State != "retired" }) {
		return fmt.Errorf("remove the Hetzner entry for %s before changing the fleet domain's direct DNS", domain)
	}
	return nil
}
