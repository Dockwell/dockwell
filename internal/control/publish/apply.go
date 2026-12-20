// SPDX-License-Identifier: AGPL-3.0-only

package publish

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// Apply takes one step at Cloudflare. Each step looks before it writes, so one run
// again after a control plane stopped midway finds what it wrote (ADR 0104, section
// 8).
func (p *Publisher) Apply(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	// A live check reads which names point at a tunnel again after any write here,
	// whatever came of it.
	defer p.cache.forgetUnder("pointing:" + s.Provider + ":" + s.ZoneID)
	defer p.cache.forgetUnder("at:" + s.Provider + ":" + s.ZoneID)
	defer p.cache.forget("zone:" + s.Provider + ":" + s.ZoneID)
	said, err := p.apply(ctx, changeID, route, s)
	var nothing letGo
	if errors.As(err, &nothing) {
		return nothing.said, nil
	}
	if err == nil {
		p.noteWrite(ctx, changeID, route.ID, s, 0)
	}
	return said, err
}

// letGo is a step done without writing at Cloudflare, with why: a record or rule
// changed there since, or something in the way of putting one back. The change goes
// on, and Activity notes no write (the re-check's L10).
type letGo struct{ said string }

func (l letGo) Error() string { return l.said }

// keepBackup keeps what the record id of Dockwell's stood for, a record made by hand
// it replaced, as a pending row of its route, before the record's own row goes: a
// restore puts it back from there, or a write at its name carries it on. No path
// drops it (the re-check's H1a and H1b).
func (p *Publisher) keepBackup(ctx context.Context, tx *store.Tx, id string) error {
	row, err := tx.CloudflareRecordByID(ctx, id)
	if errors.Is(err, store.ErrNotFound) || err == nil && row.Replaced == "" {
		return nil
	}
	if err != nil {
		return err
	}
	return saveInactive(ctx, tx, pendingRow(row, row.Replaced, p.now()))
}

// pendingRow is the store's row for a backup kept apart, as of row's route and name.
func pendingRow(row store.CloudflareRecord, replaced string, now time.Time) store.CloudflareRecord {
	var old dnsproviders.Record
	_ = json.Unmarshal([]byte(replaced), &old)
	return store.CloudflareRecord{
		ID: pending(row.ID), Provider: row.Provider, ProviderKind: recordKindOf(row), ZoneID: row.ZoneID, Zone: row.Zone, Name: row.Name, Type: store.CloudflarePendingType,
		Content: old.Content, RouteID: row.RouteID, ChangeID: row.ChangeID, Replaced: replaced, State: "pending", CreatedAt: now,
	}
}

func (p *Publisher) apply(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	if s.Skip {
		return "", letGo{s.Routing}
	}
	// Revising a route and taking its steps are separate. Read reach again at
	// the publishing step, before any Cloudflare call. Cleanup and restores can
	// still give back what Dockwell managed before the project lost access.
	switch s.Action {
	case resource.ProviderCreateRecord, resource.ProviderReplaceRecord, resource.ProviderTakeOnRecord,
		resource.ProviderAddRule, resource.ProviderTakeOnRule, resource.ProviderMoveRule:
		if s.HandOverTo == "" || s.HandOverTo == route.ID {
			if err := p.checkReach(ctx, route, s.Provider); err != nil {
				return "", err
			}
		}
	case resource.ProviderRestoreRule:
		// Putting a hand rule back while a route publishes again holds it for the
		// route, which is publishing, so it needs reach as any write does.
		if s.Mode == backHold {
			if err := p.checkReach(ctx, route, s.Provider); err != nil {
				return "", err
			}
		}
	default:
		// Cleanup and restores need no reach check. The dispatch below rejects unknown actions.
	}
	if dnsprovider.IsGuarded(s.ProviderKind) {
		return "", p.applyGuarded(ctx, changeID, route, s)
	}
	switch s.Action {
	case resource.ProviderCreateRecord, resource.ProviderRestoreRecord, resource.ProviderDeleteRecord, resource.ProviderReplaceRecord, resource.ProviderTakeOnRecord, resource.ProviderReleaseDNS, resource.ProviderDisableDNSSEC, resource.ProviderSetZoneMode:
		if err := dnsproviders.CheckWrites(ctx, p.DB); err != nil {
			return "", err
		}
	default:
		// Tunnel and non-DNS steps do not write DNS records.
	}
	switch s.Action {
	case resource.ProviderCreateRecord, resource.ProviderRestoreRecord:
		return p.createRecord(ctx, changeID, route, s, "")
	case resource.ProviderDeleteRecord:
		switch s.Mode {
		case letGoRule:
			return p.letGoOfRecord(ctx, s)
		case moveFinishRelease:
			if route.After.GetPublish().GetReleasePrevious() {
				return p.releaseMoveRecord(ctx, s)
			}
			return p.letGoOfRecord(ctx, s)
		case moveCancelRelease:
			if route.After.GetPublish().GetReleaseMove() {
				return p.releaseMoveRecord(ctx, s)
			}
			if err := p.restoreImportTTL(ctx, s); err != nil {
				return "", err
			}
			return p.letGoOfRecord(ctx, s)
		case moveDetachBackup, moveReleaseRecord:
			return p.releaseMoveRecord(ctx, s)
		case moveRemoveConflict:
			return p.removeConflictRecord(ctx, changeID, route, s)
		default:
			return p.deleteRecord(ctx, changeID, route.ID, s)
		}
	case resource.ProviderReplaceRecord:
		return p.replaceRecord(ctx, changeID, route, s)
	case resource.ProviderTakeOnRecord:
		if s.Mode == moveRetain {
			return p.markRetainedRecord(ctx, route.ID, s)
		}
		if s.HandOverTo != "" {
			return p.handOverRecord(ctx, changeID, route, s)
		}
		return p.takeOnRecord(ctx, changeID, route, s)
	case resource.ProviderAddRule:
		return p.addRule(ctx, changeID, route.ID, route.Server, s)
	case resource.ProviderRemoveRule:
		return p.removeRule(ctx, changeID, route.ID, s, route.Before.GetDomain())
	case resource.ProviderReleaseDNS:
		return p.releaseDNSManagement(ctx, changeID, route, s)
	case resource.ProviderDNSAddressStays:
		return "", letGo{s.Routing}
	case resource.ProviderMoveCertificateProof:
		// The reviewed revision carries the pin. Nothing changes at a provider.
		return "", nil
	case resource.ProviderDisableDNSSEC:
		t, err := p.dnssecChangeTarget(ctx, route.After.GetDomain(), s.Provider)
		if err != nil {
			return "", err
		}
		if t.zone.ID != s.ZoneID {
			return "", errors.New("the DNS zone changed. Plan turning off DNSSEC again")
		}
		return "", t.dns.(*dnsproviders.Cloudflare).DisableDNSSEC(ctx, t.zone)
	case resource.ProviderSetZoneMode:
		return p.setZoneMode(ctx, changeID, s)
	case resource.ProviderKeepRule:
		if s.Mode == letGoRule {
			return p.letGoOfRule(ctx, s)
		}
		return "Kept " + s.Name + " in " + s.Target + ": " + s.Routing, nil
	case resource.ProviderTakeOnRule:
		return p.takeOnRule(ctx, changeID, route.Server, s)
	case resource.ProviderMoveRule:
		return p.moveRule(ctx, changeID, route, s)
	case resource.ProviderRestoreRule:
		return p.restoreRule(ctx, changeID, route, s)
	default:
		return "", fmt.Errorf("a step of kind %d at Cloudflare isn't one this control plane takes yet. Upgrade it, then try again", s.Action)
	}
}

func (p *Publisher) checkReach(ctx context.Context, route revision.PublishRoute, provider string) error {
	project := route.Project
	if project == "" {
		var err error
		if project, err = p.ProjectOf(ctx, route.Environment); err != nil {
			return err
		}
	}
	name := route.After.GetDomain()
	saved, err := p.Providers.Named(ctx, provider)
	if err != nil {
		return Unreadable{fmt.Errorf("%s names the DNS provider %s, which isn't connected. Ask an admin to connect it again", name, provider)}
	}
	if !dnsprovider.Serves(saved.Spec, project) {
		return outsideProject(provider, name)
	}
	return nil
}

// zoneOf reaches the zone a step names, with its provider's token.
func (p *Publisher) zoneOf(ctx context.Context, s resource.ProviderStep) (*target, error) {
	t, err := p.target(ctx, s.Provider, s.Name)
	if err != nil {
		return nil, err
	}
	if t.guarded != nil && t.providerKind != s.ProviderKind {
		return nil, changedProvider(s)
	}
	if s.ZoneID != "" && t.zone.ID != s.ZoneID {
		return nil, fmt.Errorf("%s is in another zone at %s than when the change was planned. Plan it again", s.Name, t.displayName)
	}
	return t, nil
}

func asRecord(r *resource.ProviderRecord) dnsproviders.Record {
	return dnsproviders.Record{Type: r.Type, Name: r.Name, Content: r.Content, Proxied: r.Proxied, TTL: cmp.Or(r.TTL, 1), Comment: r.Comment}
}

// createRecord writes a step's record, or finds it written by a step a crash cut
// short, and keeps it as Dockwell's, with what it replaced, if anything.
func (p *Publisher) createRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep, replaced string) (string, error) {
	moveRestore := s.Pending != "" && (s.Mode == moveCancelDelete || s.Mode == moveFinishDelete)
	if moveRestore && len(s.RestorePeers) > 0 {
		if err := p.rememberMoveRestorePeers(ctx, route.ID, s); err != nil {
			return "", err
		}
	}
	_, err := p.createRecordWithID(ctx, changeID, route, s, replaced)
	if moveRestore && errors.As(err, new(letGo)) {
		if releaseErr := p.detachMoveBackup(ctx, s.Pending); releaseErr != nil {
			return "", releaseErr
		}
	}
	return "", err
}

// Keep the reviewed set before restoring any member. A retry can recognize
// the already restored members even though their individual backups are gone.
func (p *Publisher) rememberMoveRestorePeers(ctx context.Context, routeID string, s resource.ProviderStep) error {
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		move, err := tx.DNSProviderMoveOf(ctx, s.Name)
		if err != nil {
			return err
		}
		if move.RouteID != routeID || !store.IsActiveDNSMovePhase(move.Phase) {
			return errors.New("the DNS move changed. Open Traffic path to review the cleanup again")
		}
		var saved []resource.ProviderStep
		if move.RestorePeers != "" {
			if err := json.Unmarshal([]byte(move.RestorePeers), &saved); err != nil {
				return err
			}
		}
		scoped := resource.ProviderStep{Provider: s.Provider, ZoneID: s.ZoneID, Name: s.Name, RestorePeers: s.RestorePeers}
		i := slices.IndexFunc(saved, func(previous resource.ProviderStep) bool {
			return previous.Provider == s.Provider && previous.ZoneID == s.ZoneID && strings.EqualFold(previous.Name, s.Name)
		})
		if i >= 0 {
			if slices.Equal(saved[i].RestorePeers, s.RestorePeers) {
				return nil
			}
			saved[i] = scoped
		} else {
			saved = append(saved, scoped)
		}
		b, err := json.Marshal(saved)
		if err != nil {
			return err
		}
		move.RestorePeers = string(b)
		return tx.PutDNSProviderMove(ctx, move)
	})
}

func sameRestoreValue(peer resource.ProviderRecord, record dnsproviders.Record) bool {
	return peer.Type == record.Type && sameCanonicalValue(peer.Type, peer.Content, record.Content) &&
		peer.Proxied == record.Proxied && peer.Comment == record.Comment
}

func (p *Publisher) createRecordWithID(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep, replaced string) (string, error) {
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return "", err
	}
	want := asRecord(s.Record)
	isFleetRoute := route.After.GetFleet() != nil
	fleetServer := isFleetRoute && s.Record.Server != ""
	if fleetServer && s.Action == resource.ProviderCreateRecord && s.Mode != moveWriteLive {
		if err := p.holdRecord(ctx, changeID, route, s, t); err != nil {
			return "", err
		}
		if s.Mode == moveWriteHeld {
			_ = p.upsertMoveStart(ctx, changeID, route, t)
		}
		return "", nil
	}
	there, err := t.dns.RecordsAt(ctx, t.zone, want.Name)
	if err != nil {
		return "", fmt.Errorf("can't read what %s holds at %s: %w", t.displayName, want.Name, err)
	}
	intent, err := t.writeIntent(route.ID, changeID, "create", s.Record.ID, want)
	if err != nil {
		return "", err
	}
	var got dnsproviders.Record
	expected := want
	atNow := map[string]bool{}
	for _, x := range there {
		atNow[x.ID] = true
		if x.Type != want.Type || !sameCanonicalValue(want.Type, x.Content, want.Content) {
			continue
		}
		if s.Action == resource.ProviderRestoreRecord {
			// An already-restored backup belongs to its owner. No adoption.
			if x.Proxied == want.Proxied && x.Comment == want.Comment {
				got = x
			}
			continue
		}
		row, err := p.recordedLive(ctx, t, route.ID, x)
		if errors.Is(err, dnsproviders.ErrOwnershipChanged) && row.ID == "" {
			err = p.recoverCreate(ctx, t, intent, want, x, there)
			if err == nil {
				expected.ID, got = x.ID, x
				continue
			}
		}
		if errors.Is(err, dnsproviders.ErrOwnershipChanged) || x.Proxied != want.Proxied || x.Comment != want.Comment {
			return "", t.changedSinceReview(want.Name)
		}
		if err != nil {
			return "", err
		}
		expected, got = receiptRecord(row), x
	}
	restore := s.Action == resource.ProviderRestoreRecord
	if restore && s.Pending != "" && got.ID == "" {
		// What it would put back was carried on to a write at the name, or put back
		// already: nothing's left to write.
		var held bool
		if err := p.DB.View(ctx, func(tx *store.Tx) error {
			_, err := tx.CloudflareRecordByID(ctx, s.Pending)
			held = err == nil
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			return "", err
		}
		if !held {
			return "", letGo{"Nothing of " + want.Name + " was left to put back"}
		}
	}
	// Something at the name now, as a record Dockwell let go as changed in Cloudflare,
	// or one made since: the record kept isn't put back over it, nor beside it, and
	// its copy stays kept (the re-check's H1b).
	theirs := letGo{want.Name + " was changed in " + t.displayName + ", so the record it had before Dockwell wasn't put back. Dockwell keeps a copy of it"}
	if restore && got.ID == "" && slices.ContainsFunc(there, func(x dnsproviders.Record) bool {
		return addressLike(x.Type) && !slices.ContainsFunc(s.RestorePeers, func(peer resource.ProviderRecord) bool {
			return sameRestoreValue(peer, x)
		})
	}) {
		// The copy stays kept, and Activity says so: the provider's info lists it, with
		// Put back for when its name is free (ADR 0104).
		p.note(ctx, ActionKept, route.ID, told{Provider: s.Provider, ProviderKind: t.providerKind, Target: s.Target, Name: want.Name, Action: int(s.Action), ChangeID: changeID})
		return "", theirs
	}
	if got.ID == "" {
		if restore {
			got, err = t.dns.CreateRecord(ctx, t.zone, want)
		} else {
			got, err = p.createWithIntent(ctx, t, intent, want)
		}
		expected.ID = got.ID
		if err != nil {
			if conflict(err) {
				if restore {
					p.note(ctx, ActionKept, route.ID, told{Provider: s.Provider, ProviderKind: t.providerKind, Target: s.Target, Name: want.Name, Action: int(s.Action), ChangeID: changeID})
					return "", theirs
				}
				return "", fmt.Errorf("%s was taken at %s after the change was planned. Plan it again", want.Name, t.displayName)
			}
			return "", fmt.Errorf("can't write the DNS record for %s: %w", want.Name, err)
		}
	}
	if restore {
		// Put back as it was, it's someone else's again, and what kept it goes.
		if s.Pending == "" {
			return got.ID, nil
		}
		return got.ID, p.DB.Update(ctx, func(tx *store.Tx) error { return tx.DeleteCloudflareRecord(ctx, s.Pending) })
	}
	err = p.DB.Update(ctx, func(tx *store.Tx) error {
		// What this one takes on of an older row: its backup, where this one holds none
		// yet. A second, different backup stays kept apart, never dropped (the
		// re-check's H1a).
		carry := func(row store.CloudflareRecord, isPending bool) error {
			switch {
			case row.Replaced == "" || row.Replaced == replaced:
			case replaced == "":
				replaced = row.Replaced
			case isPending:
				return nil
			default:
				if err := saveInactive(ctx, tx, pendingRow(row, row.Replaced, p.now())); err != nil {
					return err
				}
			}
			return tx.DeleteCloudflareRecord(ctx, row.ID)
		}
		// A step run again after its write was kept, as a resume runs one, finds its
		// own row: what it holds stays.
		if row, err := tx.CloudflareRecordByID(ctx, got.ID); err == nil {
			replaced = cmp.Or(replaced, row.Replaced)
		}
		// What a replace kept of a record made by hand at this name, before a delete
		// that landed without its write, stays with the record that's written now, so
		// removing it, or undo, puts that one back (the review's H1).
		kept, err := tx.CloudflarePendingOf(ctx, route.ID)
		if err != nil {
			return err
		}
		for i := range kept {
			if strings.EqualFold(kept[i].Name, got.Name) && sameRecordScope(kept[i], t) {
				if err := carry(kept[i], true); err != nil {
					return err
				}
			}
		}
		// A row of this route's at the name in the same provider/zone that this one
		// stands for now goes, with what it replaced carried on: one of this type, or
		// one of any type whose record is gone from the provider, as a replace across
		// types cut short leaves it.
		was, err := tx.CloudflareRecordsOf(ctx, route.ID)
		if err != nil {
			return err
		}
		// A fleet route has a record of each server at the name (and may also
		// keep Hetzner Cloud entry receipts with ServerID == ""), so only a row
		// with the same type, address and server stands for this one (ADR 0120,
		// ADR 0138 part e).
		for i := range was {
			if !sameRecordScope(was[i], t) {
				continue
			}
			same := was[i].Type == got.Type || !atNow[was[i].ID]
			if isFleetRoute {
				same = was[i].Type == got.Type && sameCanonicalValue(got.Type, was[i].Content, got.Content) && was[i].ServerID == s.Record.Server
			}
			if was[i].ID != got.ID && strings.EqualFold(was[i].Name, got.Name) && same {
				if err := carry(was[i], false); err != nil {
					return err
				}
			}
		}
		if err := tx.DeleteDNSWriteIntent(ctx, intent); err != nil {
			return err
		}
		if s.Action == resource.ProviderReplaceRecord {
			intent.Operation = "replace"
			if err := tx.DeleteDNSWriteIntent(ctx, intent); err != nil {
				return err
			}
		}
		return saveLive(ctx, tx, expected, store.CloudflareRecord{
			ID: got.ID, Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: got.Name, Type: got.Type, Content: got.Content,
			Proxied: got.Proxied, TTL: got.TTL, Comment: got.Comment, RouteID: route.ID, ChangeID: changeID, Replaced: replaced, CreatedAt: p.now(),
			Fleet: isFleetRoute, ServerID: s.Record.Server,
		})
	})
	if err != nil {
		return got.ID, err
	}
	if mv := route.After.GetPublish().GetMove(); mv != nil && s.Provider == mv.GetProvider() {
		_ = p.upsertMoveStart(ctx, changeID, route, t)
	}
	return got.ID, nil
}

// removeConflictRecord removes an extra admin-consented pre-existing record at
// a live move's destination after saving a pending backup so Cancel or undo can
// restore it (D4).
func (p *Publisher) removeConflictRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return "", err
	}
	old, err := t.dns.RecordByID(ctx, t.zone, s.Record.ID)
	if notFound(err) {
		// Only our own previously backed-up removal can be replayed.
		return "", p.checkPendingDeletion(ctx, t, route.ID, changeID, s.Record.ID, s.Name)
	}
	if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return "", t.changedSinceReview(s.Name)
	}
	if err != nil {
		return "", fmt.Errorf("can't read the DNS record at %s: %w", s.Name, err)
	}
	expected := plannedRecord(s.Record)
	if !ownsLive(expected, old) || !strings.EqualFold(old.Name, s.Name) || (t.providerKind == dnsprovider.Cloudflare && old.TTL != expected.TTL) {
		return "", t.changedSinceReview(s.Name)
	}
	b, err := json.Marshal(dnsproviders.Record{ID: old.ID, Type: old.Type, Name: old.Name, Content: old.Content, Proxied: old.Proxied, TTL: cmp.Or(s.ImportTTL, old.TTL), Comment: old.Comment, Priority: old.Priority})
	if err != nil {
		return "", err
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		return saveInactive(ctx, tx, store.CloudflareRecord{
			ID: pending(old.ID), Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: old.Name, Type: store.CloudflarePendingType,
			Content: old.Content, RouteID: route.ID, ChangeID: changeID, Replaced: string(b), State: "pending", CreatedAt: p.now(),
		})
	}); err != nil {
		return "", err
	}
	if err := t.deleteOwned(ctx, expected, removeOwned, nil); errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return "", t.changedSinceReview(s.Name)
	} else if err != nil && !notFound(err) {
		return "", fmt.Errorf("can't remove the conflicting DNS record at %s: %w", s.Name, err)
	}
	return "", nil
}

// deleteRecord lets go of externally edited records without removing them.
func (p *Publisher) deleteRecord(ctx context.Context, changeID, routeID string, s resource.ProviderStep) (string, error) {
	// A fleet route's record held back or taken out isn't at the DNS provider (ADR 0120).
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, s.Record.ID)
		return err
	}); errors.Is(err, store.ErrNotFound) {
		return "", letGo{}
	} else if err != nil {
		return "", err
	}
	var said string
	err := p.withFleetRecord(ctx, &row, false, func(ctx context.Context, commit receiptCommit) error {
		var err error
		said, err = p.deleteRecordLeased(ctx, changeID, routeID, s, row, commit)
		return err
	})
	return said, err
}

func (p *Publisher) deleteRecordLeased(ctx context.Context, changeID, routeID string, s resource.ProviderStep, row store.CloudflareRecord, commit receiptCommit) (string, error) {
	forget := func() error {
		return commit(ctx, func(tx *store.Tx) error {
			if err := p.keepBackup(ctx, tx, s.Record.ID); err != nil {
				return err
			}
			return tx.DeleteCloudflareRecord(ctx, s.Record.ID)
		})
	}
	if row.State == store.CloudflareWithdrawn {
		return "", forget()
	}
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return "", err
	}
	hetzner := t.providerKind == dnsprovider.Hetzner
	letGoEdited := func() (string, error) {
		if err := forget(); err != nil {
			return "", err
		}
		// Cloudflare keeps main's quiet let-go behavior with no cloudflare.let_go
		// Activity event when an externally edited record is left in place (C5).
		if hetzner {
			p.note(ctx, ActionLetGo, routeID, told{
				Provider: s.Provider, ProviderKind: t.providerKind, Target: s.Target, Name: s.Name,
				Action: int(s.Action), ChangeID: changeID,
			})
			return "", letGo{s.Name + "'s record was changed in " + t.displayName + ", so Dockwell let go and it stays"}
		}
		return "", letGo{s.Name + "'s record was changed in " + t.displayName + ", so it stays"}
	}
	expected := receiptRecord(row)
	if row.RouteID != routeID || !sameRecordScope(row, t) || !ownsLive(plannedRecord(s.Record), expected) {
		return "", t.changedSinceReview(s.Name)
	}
	if row.State == store.CloudflareChanged {
		return letGoEdited()
	}
	policy := removeOwned
	if s.Mode == moveDropServer {
		policy = keepSibling
	}
	if err := p.removeWithReceipt(ctx, t, row, policy, commit); err != nil {
		if errors.Is(err, dnsproviders.ErrLastLiveRecord) {
			return "", lastMoveRecord(s.Name, row.Type, t.displayName)
		}
		if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return letGoEdited()
		}
		if !notFound(err) {
			return "", fmt.Errorf("can't remove the DNS record for %s: %w", s.Name, err)
		}
	}
	return "", forget()
}

// replaceRecord replaces the record at a name with the step's. Someone else's is kept
// whole first, so undo writes it back; Dockwell's own, written another way, isn't.
// When the live DNS record already matches (type, content, proxied, and TTL),
// receipt metadata is updated in place without deleting and recreating the record
// on any provider (C5). When only TTL changes on a provider implementing
// TTLUpdater (Hetzner), the TTL is updated in place via change_ttl (H3).
func (p *Publisher) replaceRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return "", err
	}
	hetzner := t.providerKind == dnsprovider.Hetzner
	intent, err := t.writeIntent(route.ID, changeID, "replace", s.Record.ID, asRecord(s.Record))
	if err != nil {
		return "", err
	}
	old, err := t.dns.RecordByID(ctx, t.zone, s.Record.ID)
	if errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return "", t.changedSinceReview(s.Name)
	}
	if notFound(err) {
		// A previous attempt may already have saved the new record.
		// Otherwise require proof we started removing the reviewed one.
		live, readErr := t.dns.RecordsAt(ctx, t.zone, s.Name)
		if readErr != nil {
			return "", readErr
		}
		want := asRecord(s.Record)
		for _, x := range live {
			want.ID = x.ID
			if ownsLive(want, x) {
				if _, err := p.recordedLive(ctx, t, route.ID, x); err == nil {
					return "", nil
				} else if !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
					return "", err
				}
				// createRecord verifies the separate create intent.
				continue
			}
			if s.Reviewed != nil && x.Type == s.Reviewed.Type && sameCanonicalValue(x.Type, x.Content, s.Reviewed.Content) {
				return "", t.changedSinceReview(s.Name)
			}
		}
		started, err := p.startedWrite(ctx, intent)
		if err != nil {
			return "", err
		}
		if !started {
			if err := p.checkPendingDeletion(ctx, t, route.ID, changeID, s.Record.ID, s.Name); err != nil {
				return "", err
			}
		}
		return p.createRecord(ctx, changeID, route, s, "")
	}
	if err != nil {
		return "", fmt.Errorf("can't read the DNS record at %s: %w", s.Name, err)
	}
	// A replacement step carries the old identity separately from its
	// intended write. An older plan without that evidence needs review.
	if s.Reviewed == nil {
		return "", t.changedSinceReview(s.Name)
	}
	expected := plannedRecord(s.Reviewed)
	if !ownsLive(expected, old) || !strings.EqualFold(old.Name, s.Name) || (!hetzner && old.TTL != expected.TTL) {
		return "", t.changedSinceReview(s.Name)
	}
	existingRow, err := p.recordedLive(ctx, t, route.ID, old)
	if err != nil && !errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return "", err
	}
	mine := err == nil
	if !mine && !s.Takeover {
		return "", t.changedSinceReview(s.Name)
	}
	replaced := ""
	if mine {
		replaced = existingRow.Replaced
	}
	want := asRecord(s.Record)
	fleet := route.After.GetFleet() != nil
	// C5 & H3: If the live record already matches our desired DNS value and
	// proxy setting, update receipt metadata in place without deleting/recreating
	// the live record; if only TTL differs, use TTLUpdater.ChangeTTL in place.
	if mine && old.Type == want.Type && sameCanonicalValue(want.Type, old.Content, want.Content) && old.Proxied == want.Proxied && (!hetzner || old.Comment == want.Comment) {
		ttlNeedsChange := !want.Proxied && want.TTL > 0 && old.TTL != want.TTL
		if !ttlNeedsChange {
			if err := p.DB.Update(ctx, func(tx *store.Tx) error {
				return saveLive(ctx, tx, expected, store.CloudflareRecord{
					ID: old.ID, Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: old.Name, Type: old.Type, Content: old.Content,
					Proxied: old.Proxied, TTL: old.TTL, Comment: old.Comment, RouteID: route.ID, ChangeID: changeID, Replaced: replaced,
					TakenOnAt: existingRow.TakenOnAt, CreatedAt: p.now(), Fleet: fleet, ServerID: s.Record.Server,
				})
			}); err != nil {
				return "", err
			}
			// Metadata-only receipt update makes zero provider DNS writes, so
			// emit no provider-write Activity event (D4).
			return "", letGo{}
		}
		if ttlUp, ok := t.dns.(dnsproviders.TTLUpdater); ok {
			got, err := ttlUp.ChangeTTL(ctx, t.zone, old, want.TTL)
			if err != nil {
				return "", fmt.Errorf("can't update the TTL for %s at %s: %w", s.Name, t.displayName, err)
			}
			return "", p.DB.Update(ctx, func(tx *store.Tx) error {
				return saveLive(ctx, tx, expected, store.CloudflareRecord{
					ID: got.ID, Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: got.Name, Type: got.Type, Content: got.Content,
					Proxied: got.Proxied, TTL: got.TTL, Comment: got.Comment, RouteID: route.ID, ChangeID: changeID, Replaced: replaced,
					TakenOnAt: existingRow.TakenOnAt, CreatedAt: p.now(), Fleet: fleet, ServerID: s.Record.Server,
				})
			})
		}
	}
	if !mine {
		// Its ID is kept too, as what the route's consent names (the review's H1).
		b, err := json.Marshal(dnsproviders.Record{ID: old.ID, Type: old.Type, Name: old.Name, Content: old.Content, Proxied: old.Proxied, TTL: cmp.Or(s.ImportTTL, old.TTL), Comment: old.Comment, Priority: old.Priority})
		if err != nil {
			return "", err
		}
		replaced = string(b)
		// Kept before it's deleted, so a crash between the two loses nothing.
		if err := p.DB.Update(ctx, func(tx *store.Tx) error {
			return saveInactive(ctx, tx, store.CloudflareRecord{
				ID: pending(old.ID), Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name, Name: old.Name, Type: store.CloudflarePendingType,
				Content: old.Content, RouteID: route.ID, ChangeID: changeID, Replaced: replaced, State: "pending", CreatedAt: p.now(),
			})
		}); err != nil {
			return "", err
		}
	} else if err := p.rememberWrite(ctx, intent); err != nil {
		return "", err
	}
	if err := t.deleteOwned(ctx, expected, removeOwned, nil); errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return "", t.changedSinceReview(s.Name)
	} else if err != nil && !notFound(err) {
		return "", fmt.Errorf("can't remove the record at %s to replace it: %w", s.Name, err)
	}
	if s.Mode == moveWriteHeld {
		if err := p.holdRecord(ctx, changeID, route, s, t); err != nil {
			return "", err
		}
		if mv := route.After.GetPublish().GetMove(); mv != nil && s.Provider == mv.GetProvider() {
			_ = p.upsertMoveStart(ctx, changeID, route, t)
		}
		return "", nil
	}
	createdID, err := p.createRecordWithID(ctx, changeID, route, s, replaced)
	if err != nil {
		return "", err
	}
	return "", p.DB.Update(ctx, func(tx *store.Tx) error {
		if err := tx.DeleteCloudflareRecord(ctx, pending(old.ID)); err != nil {
			return err
		}
		if mine && old.ID != createdID {
			return tx.DeleteCloudflareRecord(ctx, old.ID)
		}
		return nil
	})
}

// letGoOfRecord stops holding a record, leaving it at Cloudflare as it is: what it
// replaced, if anything, stays kept (keepBackup).
func (p *Publisher) letGoOfRecord(ctx context.Context, s resource.ProviderStep) (string, error) {
	if _, err := p.handoverReceipt(ctx, s.Record.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err := p.updateHandover(ctx, func(ctx context.Context, tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, s.Record.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := p.fenceHandover(ctx, tx, row); err != nil {
			return err
		}
		if err := p.keepBackup(ctx, tx, s.Record.ID); err != nil {
			return err
		}
		if s.Mode == moveCancelRelease {
			if err := p.keepWithdrawnImport(ctx, tx, row); err != nil {
				return err
			}
		}
		return tx.DeleteCloudflareRecord(ctx, s.Record.ID)
	}); err != nil {
		return "", err
	}
	return "", letGo{"Dockwell let go of " + s.Name + "'s record, which stays as it is"}
}

// The keeper may have removed the operator's imported record. Keep a
// detached copy under Integrations using its original TTL, comment and value.
func (p *Publisher) keepWithdrawnImport(ctx context.Context, tx *store.Tx, row store.CloudflareRecord) error {
	if row.TakenOnAt == nil || row.State != store.CloudflareWithdrawn {
		return nil
	}
	old, err := json.Marshal(dnsproviders.Record{
		ID: row.ID, Name: row.Name, Type: row.Type, Content: row.Content,
		Proxied: row.Proxied, TTL: cmp.Or(row.MoveImportTTL, row.TTL), Comment: row.Comment,
	})
	if err != nil {
		return err
	}
	backup := pendingRow(row, string(old), p.now())
	backup.ID, backup.RouteID = pending(row.ID+":import"), ""
	return saveInactive(ctx, tx, backup)
}

func (p *Publisher) detachMoveBackup(ctx context.Context, id string) error {
	return p.DB.Update(ctx, func(tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		row.RouteID = ""
		return saveInactive(ctx, tx, row)
	})
}

// releaseMoveRecord leaves live records and saved copies intact. A saved copy
// stays available for manual recovery at the connection, independent of the
// route that released it.
func (p *Publisher) releaseMoveRecord(ctx context.Context, s resource.ProviderStep) (string, error) {
	if _, err := p.handoverReceipt(ctx, s.Record.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if err := p.updateHandover(ctx, func(ctx context.Context, tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, s.Record.ID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := p.fenceHandover(ctx, tx, row); err != nil {
			return err
		}
		if row.Type == store.CloudflarePendingType {
			row.RouteID = ""
			return saveInactive(ctx, tx, row)
		}
		if s.Mode == moveRetain {
			if err := rememberReleasedAddress(ctx, tx, row); err != nil {
				return err
			}
		}
		if s.Mode == moveCancelRelease {
			if err := p.keepWithdrawnImport(ctx, tx, row); err != nil {
				return err
			}
		}
		if row.Replaced != "" {
			backup := pendingRow(row, row.Replaced, p.now())
			backup.RouteID = ""
			if err := saveInactive(ctx, tx, backup); err != nil {
				return err
			}
		}
		return tx.DeleteCloudflareRecord(ctx, row.ID)
	}); err != nil {
		return "", err
	}
	return "", letGo{s.Routing}
}

// Releasing management leaves the route and both providers' records in place.
func (p *Publisher) releaseDNSManagement(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	routeID := route.ID
	singleServer := route.Server
	if singleServer == "" && len(route.PreviousServers) == 1 {
		singleServer = route.PreviousServers[0]
	}
	if err := p.settleWithdrawals(ctx, routeID); err != nil {
		return "", err
	}
	if err := p.updateHandover(ctx, func(ctx context.Context, tx *store.Tx) error {
		move, err := tx.DNSProviderMoveOf(ctx, s.Name)
		if err != nil {
			return err
		}
		if move.RouteID == routeID && move.EndChangeID == changeID && !store.IsActiveDNSMovePhase(move.Phase) {
			return nil
		}
		if move.RouteID != routeID || move.StartChangeID != s.Pending || !store.IsActiveDNSMovePhase(move.Phase) {
			return errors.New("the DNS move changed. Open Traffic path and review the release again")
		}
		rows, err := tx.CloudflareRecordsOf(ctx, routeID)
		if err != nil {
			return err
		}
		for i := range rows {
			row := &rows[i]
			if err := p.fenceHandover(ctx, tx, *row); err != nil {
				return err
			}
			rec := *row
			if rec.ServerID == "" && route.Before.GetFleet() == nil {
				rec.ServerID = singleServer
			}
			if err := rememberReleasedAddress(ctx, tx, rec); err != nil {
				return err
			}
			if err := p.keepWithdrawnImport(ctx, tx, *row); err != nil {
				return err
			}
			if err := p.keepBackup(ctx, tx, row.ID); err != nil {
				return err
			}
			if err := tx.DeleteCloudflareRecord(ctx, row.ID); err != nil {
				return err
			}
		}
		saved, err := tx.CloudflarePendingOf(ctx, routeID)
		if err != nil {
			return err
		}
		for i := range saved {
			saved[i].RouteID = ""
			if err := saveInactive(ctx, tx, saved[i]); err != nil {
				return err
			}
		}
		now := p.now()
		move.Phase, move.EndChangeID, move.UpdatedAt = store.DNSMoveCancelled, changeID, now
		if err := tx.PutDNSProviderMove(ctx, move); err != nil {
			return err
		}
		return reconcileBatchPhase(ctx, tx, move.BatchID, changeID, store.DNSMoveBatchReleased, now)
	}); err != nil {
		return "", err
	}
	return "", letGo{s.Routing}
}

// handOverRecord has a record go on with another route of the change, or
// reassigns it in place to an equivalent connection in the same scope (E7):
// store-only, writing nothing at the DNS provider.
func (p *Publisher) handOverRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	expected := plannedRecord(s.Record)
	before, err := p.handoverReceipt(ctx, s.Record.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	} else if err != nil {
		return "", err
	}
	if before.State != store.CloudflareWithdrawn {
		t, err := p.zoneOf(ctx, s)
		if err != nil {
			return "", err
		}
		live, err := t.dns.RecordByID(ctx, t.zone, s.Record.ID)
		if notFound(err) || errors.Is(err, dnsproviders.ErrOwnershipChanged) {
			return "", t.changedSinceReview(s.Name)
		}
		if err != nil {
			return "", err
		}
		if !sameRecordScope(before, t) || !ownsLive(expected, live) {
			return "", t.changedSinceReview(s.Name)
		}
	}
	if err := p.updateHandover(ctx, func(ctx context.Context, tx *store.Tx) error {
		row, err := tx.CloudflareRecordByID(ctx, s.Record.ID)
		if err != nil {
			return err
		}
		if row.State != before.State || (row.RouteID != route.ID && row.RouteID != s.HandOverTo) || !ownsLive(expected, receiptRecord(row)) {
			return dnsproviders.ErrOwnershipChanged
		}
		if err := p.fenceHandover(ctx, tx, row); err != nil {
			return err
		}
		row.RouteID, row.ChangeID = s.HandOverTo, changeID
		if s.Provider != "" {
			row.Provider = s.Provider
		}
		if s.ProviderKind != "" {
			row.ProviderKind = s.ProviderKind
		} else if row.ProviderKind == "" {
			row.ProviderKind = recordKindOf(row)
		}
		if s.ZoneID != "" {
			row.ZoneID = s.ZoneID
		}
		if s.Target != "" {
			row.Zone = s.Target
		}
		if s.HandOverTo == route.ID && s.Record != nil {
			row.Fleet = route.After.GetFleet() != nil
			if s.Record.Server != "" {
				row.ServerID = s.Record.Server
			}
		}
		if row.State == store.CloudflareWithdrawn {
			return saveInactive(ctx, tx, row)
		}
		return saveLive(ctx, tx, expected, row)
	}); err != nil {
		return "", err
	}
	if s.HandOverTo == route.ID {
		return "", letGo{s.Name + "'s record stays in the same zone under " + s.Provider}
	}
	return "", letGo{s.Name + "'s record goes on with the route that publishes it now"}
}

// pending is the store's ID for what a replace kept of a record before deleting it:
// never a record's ID at Cloudflare, nor sent there.
func pending(id string) string { return "pending:" + id }

// takeOnRecord keeps a record made by hand as Dockwell's, writing nothing.
func (p *Publisher) takeOnRecord(ctx context.Context, changeID string, route revision.PublishRoute, s resource.ProviderStep) (string, error) {
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return "", err
	}
	there, err := t.dns.RecordByID(ctx, t.zone, s.Record.ID)
	if notFound(err) || errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return "", t.changedSinceReview(s.Name)
	}
	if err != nil {
		return "", fmt.Errorf("can't read the record at %s to take it on: %w", s.Name, err)
	}
	expected := plannedRecord(cmp.Or(s.Reviewed, s.Record))
	if !ownsLive(expected, there) || !strings.EqualFold(there.Name, s.Name) || there.Type != s.Record.Type || !sameCanonicalValue(there.Type, there.Content, s.Record.Content) || there.Proxied != s.Record.Proxied {
		return "", t.changedSinceReview(s.Name)
	}
	now := p.now()
	row := store.CloudflareRecord{
		ID: there.ID, Provider: s.Provider, ProviderKind: t.providerKind, ZoneID: t.zone.ID, Zone: t.zone.Name,
		Name: there.Name, Type: there.Type, Content: there.Content, Proxied: there.Proxied, TTL: there.TTL,
		Comment: there.Comment, RouteID: route.ID, ChangeID: changeID, TakenOnAt: &now, CreatedAt: now,
		Fleet: route.After.GetFleet() != nil, ServerID: s.Record.Server,
	}
	if s.Mode == moveTakeOn {
		row.MoveImportedAt, row.MoveImportTTL = &now, cmp.Or(s.ImportTTL, there.TTL)
	}
	// Keep the original before changing the TTL so an interrupted take-on can
	// still give the record back with its original settings.
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		if s.Mode == moveReconnect {
			released, err := tx.ReleasedDNSRecordsOf(ctx, route.ID)
			if err != nil {
				return err
			}
			found := false
			for i := range released {
				m := &released[i]
				if m.Provider == s.Provider && m.ZoneID == t.zone.ID && strings.EqualFold(m.Name, there.Name) &&
					m.Type == there.Type && m.Proxied == there.Proxied && sameCanonicalValue(m.Type, m.Address, there.Content) {
					found = true
					// Only a full match can resume as our own. Edits and
					// pre-upgrade rows use the reviewed take-on semantics.
					if !m.TakenOn && ownsLive(releasedIdentity(*m), there) {
						row.TakenOnAt = nil
					}
					if err := tx.DeleteReleasedDNSRecord(ctx, route.ID, *m); err != nil {
						return err
					}
				}
			}
			if !found {
				// The receipt transaction may already have committed before
				// a TTL update failed. Retry only this same reviewed step.
				prior, err := tx.CloudflareRecordByID(ctx, there.ID)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				if err != nil || prior.RouteID != route.ID || prior.ChangeID != changeID || !sameRecordScope(prior, t) || !ownsLive(receiptRecord(prior), there) {
					return t.changedSinceReview(s.Name)
				}
				row = prior
			}
		}
		return saveLive(ctx, tx, expected, row)
	}); err != nil {
		return "", err
	}
	if (s.Mode == moveTakeOn || s.Mode == moveReconnect) && !there.Proxied && s.Record.TTL > 1 && there.TTL != s.Record.TTL {
		there, err = changeRecordTTL(ctx, t, there, s.Record.TTL)
		if err != nil {
			return "", fmt.Errorf("can't set the fleet TTL for %s at %s: %w", s.Name, t.displayName, err)
		}
		row.TTL = there.TTL
		if err := p.DB.Update(ctx, func(tx *store.Tx) error { return saveLive(ctx, tx, expected, row) }); err != nil {
			return "", err
		}
	}
	if mv := route.After.GetPublish().GetMove(); mv != nil && s.Provider == mv.GetProvider() {
		_ = p.upsertMoveStart(ctx, changeID, route, t)
	}
	return "", nil
}

func changeRecordTTL(ctx context.Context, t *target, record dnsproviders.Record, ttl int) (dnsproviders.Record, error) {
	switch dns := t.dns.(type) {
	case dnsproviders.TTLUpdater:
		return dns.ChangeTTL(ctx, t.zone, record, ttl)
	case *dnsproviders.Cloudflare:
		return dns.SetRecordTTL(ctx, t.zone, record, ttl)
	}
	return dnsproviders.Record{}, errors.New("this provider can't change the TTL of a live record")
}

func (p *Publisher) restoreImportTTL(ctx context.Context, s resource.ProviderStep) error {
	var row store.CloudflareRecord
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		row, err = tx.CloudflareRecordByID(ctx, s.Record.ID)
		return err
	}); errors.Is(err, store.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	if row.TakenOnAt == nil || row.MoveImportTTL <= 0 || row.Proxied || row.State == store.CloudflareWithdrawn {
		return nil
	}
	t, err := p.zoneOf(ctx, s)
	if err != nil {
		return err
	}
	got, err := t.dns.RecordByID(ctx, t.zone, row.ID)
	if notFound(err) || errors.Is(err, dnsproviders.ErrOwnershipChanged) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ownsLive(receiptRecord(row), got) || got.TTL != row.TTL || got.TTL == row.MoveImportTTL {
		return nil
	}
	_, err = changeRecordTTL(ctx, t, got, row.MoveImportTTL)
	return err
}

func lastMoveRecord(domain, typ, provider string) *revision.DNSMoveRefusal {
	return &revision.DNSMoveRefusal{
		Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_LAST_RECORD, Domain: domain, To: provider, RecordType: typ},
		Message: fmt.Sprintf("%s is the last live %s record at %s. Bring another server online, or choose Release DNS management in Traffic path", domain, typ, provider),
	}
}

func matchesImportValue(row store.CloudflareRecord, record dnsproviders.Record) bool {
	return row.Type == record.Type && row.Proxied == record.Proxied &&
		sameCanonicalValue(row.Type, row.Content, record.Content)
}

func changedMoveRecord(domain, provider string) *revision.DNSMoveRefusal {
	return &revision.DNSMoveRefusal{
		Problem: revision.DNSMoveProblem{Code: dockwellv1.DnsMoveDetailCode_DNS_MOVE_DETAIL_CODE_RECORD_CHANGED, Domain: domain, To: provider},
		Message: fmt.Sprintf("%s's address changed at %s. Restore the serving address and retry Finish move, or ask an install admin to choose Release DNS management in Traffic path", domain, provider),
	}
}

func (p *Publisher) markRetainedRecord(ctx context.Context, routeID string, s resource.ProviderStep) (string, error) {
	row, err := p.handoverReceipt(ctx, s.Record.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "", letGo{}
	} else if err != nil {
		return "", err
	}
	if row.RouteID != routeID || row.TakenOnAt == nil {
		return "", letGo{}
	}
	comment := p.Comment(routeID)
	if s.Record != nil && strings.HasPrefix(s.Record.Comment, cloudEntryCommentPrefix) {
		comment = s.Record.Comment
	}
	oldID := row.ID
	expected := receiptRecord(row)
	if row.State != store.CloudflareWithdrawn {
		t, err := p.zoneOf(ctx, s)
		if err != nil {
			return "", err
		}
		records, err := t.dns.RecordsAt(ctx, t.zone, row.Name)
		if err != nil {
			return "", err
		}
		i := slices.IndexFunc(records, func(got dnsproviders.Record) bool { return matchesImportValue(row, got) })
		if i < 0 {
			return "", changedMoveRecord(row.Name, t.displayName)
		}
		got := records[i]
		if !ownsLive(expected, got) || got.TTL != row.TTL {
			s.Routing = "The operator's edited record stays at " + t.displayName
			return p.releaseMoveRecord(ctx, s)
		}
		if got.Comment != comment {
			type commentWriter interface {
				ChangeRecordComment(context.Context, dnsproviders.Zone, dnsproviders.Record, string) (dnsproviders.Record, error)
			}
			writer, ok := t.dns.(commentWriter)
			if !ok {
				return "", errors.New("this provider can't mark the imported record as managed")
			}

			got, err = writer.ChangeRecordComment(ctx, t.zone, got, comment)
			if err != nil {
				return "", fmt.Errorf("can't mark the imported record for %s at %s: %w", row.Name, t.displayName, err)
			}
		}
		row.ID = got.ID
		expected.ID, expected.Comment = got.ID, comment
		if !ownsLive(expected, got) {
			return "", t.changedSinceReview(row.Name)
		}
	}
	row.Comment = comment
	row.MoveImportedAt = cmp.Or(row.MoveImportedAt, row.TakenOnAt)
	row.TakenOnAt = nil
	return "", p.DB.Update(ctx, func(tx *store.Tx) error {
		if oldID != row.ID {
			if err := tx.DeleteCloudflareRecord(ctx, oldID); err != nil {
				return err
			}
		}
		if row.State == store.CloudflareWithdrawn {
			return saveInactive(ctx, tx, row)
		}
		return saveLive(ctx, tx, expected, row)
	})
}

// lock makes this change the one writer of a tunnel in Dockwell, waiting for another
// that holds it, and returns how to let it go.
func (p *Publisher) lock(ctx context.Context, tunnel, holder string) (func(), error) {
	wait := cmp.Or(p.LockWait, time.Minute)
	deadline := p.now().Add(wait)
	for {
		var held bool
		now := p.now()
		if err := p.DB.Update(ctx, func(tx *store.Tx) error {
			var err error
			held, err = tx.LockTunnel(ctx, tunnel, holder, now, now.Add(2*time.Minute))
			return err
		}); err != nil {
			return nil, err
		}
		if held {
			return func() {
				_ = p.DB.Update(context.WithoutCancel(ctx), func(tx *store.Tx) error { return tx.UnlockTunnel(ctx, tunnel, holder) })
			}, nil
		}
		if p.now().After(deadline) {
			return nil, errors.New("another change is writing the same tunnel's routes. Try again once it's done")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// addRule adds the zone's rule, or its apex's, to a tunnel, as the document reads
// now: spliced into what was read, checked before it's written, and read back.
func (p *Publisher) addRule(ctx context.Context, changeID, routeID, server string, s resource.ProviderStep) (string, error) {
	t, err := p.target(ctx, s.Provider, s.Name)
	if err != nil {
		// A rule's name is a wildcard; its zone is what follows the "*.".
		if t, err = p.target(ctx, s.Provider, strings.TrimPrefix(s.Name, "*.")); err != nil {
			return "", err
		}
	}
	unlock, err := p.lock(ctx, s.Tunnel, changeID)
	if err != nil {
		return "", err
	}
	defer unlock()
	read, err := t.tunnels.ReadTunnelConfig(ctx, s.Account, s.Tunnel)
	if err != nil {
		return "", fmt.Errorf("can't read %s's routes: %w", s.Target, err)
	}
	doc, err := Parse(read.Config)
	if err != nil {
		return "", err
	}
	name := strings.TrimPrefix(s.Name, "*.")
	if strings.HasPrefix(s.Name, "*.") {
		name = "dockwell-routing-check." + name
	}
	rt, err := p.routing(ctx, t, s.Tunnel, doc, s.Rule.Service, name)
	if err != nil {
		return "", err
	}
	// A rule made by hand kept at this name, to put back by undo, is never written
	// over (the review's L7).
	if held, found, err := p.heldRule(ctx, s.Tunnel, s.Rule.Hostname); err != nil {
		return "", err
	} else if found && (held.State == store.CloudflareRuleKept || held.State == store.CloudflareRuleMoving) {
		return "", fmt.Errorf("Dockwell keeps the rule made in Cloudflare for %s in %s, to put back by undo, so it adds no rule there. Undo the change that took it out, or publish %s with its takeover", s.Rule.Hostname, s.Target, s.Rule.Hostname) //nolint:staticcheck // the product's name
	}
	need := NeedFor(doc, rt, t.zone.Name, name)
	record := func(written *Document, version int) error {
		return p.DB.Update(ctx, func(tx *store.Tx) error {
			if err := tx.PutCloudflareRule(ctx, store.CloudflareRule{
				TunnelID: s.Tunnel, Hostname: s.Rule.Hostname, Account: s.Account, Provider: s.Provider, Zone: t.zone.Name, Service: s.Rule.Service,
				ReadDoc: string(read.Config), WrittenDoc: string(written.Raw()), Version: version, ChangeID: changeID, CreatedAt: p.now(), ServerID: server,
			}); err != nil {
				return err
			}
			return tx.SawTunnel(ctx, s.Tunnel, s.Account, version, p.now())
		})
	}
	switch {
	case need.Refused != nil:
		return "", fmt.Errorf("can't add %s to %s: %w", s.Name, s.Target, need.Refused)
	case need.Nothing:
		// There already, as a step run again finds its rule, or someone added one.
		if doc.Index(s.Rule.Hostname, "") >= 0 {
			return "", record(doc, read.Version)
		}
		return "", nil
	}
	if !strings.EqualFold(need.Rule.Hostname, s.Rule.Hostname) || !SameService(need.Rule.Service, s.Rule.Service) {
		return "", fmt.Errorf("%s's routes changed since the change was planned. Plan it again", s.Target)
	}
	if err := CheckSplice(read.Config, need.After.Raw(), need.Edit.At, true); err != nil {
		return "", err
	}
	defer p.cache.forget("doc:" + s.Tunnel)
	wrote, err := t.tunnels.WriteTunnelConfig(ctx, s.Account, s.Tunnel, need.After.Raw())
	if err != nil {
		return "", fmt.Errorf("can't write %s's routes: %w", s.Target, err)
	}
	back, err := t.tunnels.ReadTunnelConfig(ctx, s.Account, s.Tunnel)
	if err != nil {
		return "", fmt.Errorf("wrote %s's routes and can't read them back: %w", s.Target, err)
	}
	backDoc, err := Parse(back.Config)
	if err != nil {
		return "", err
	}
	if backDoc.Index(s.Rule.Hostname, "") < 0 {
		return "", fmt.Errorf("%s's routes were written again in Cloudflare just as Dockwell wrote them, and %s isn't in them. Try again", s.Target, s.Rule.Hostname)
	}
	if err := record(need.After, wrote.Version); err != nil {
		return "", err
	}
	// Each write that changes the document adds one to its version (Verified, 1): more
	// says another write landed between Dockwell's read and its own.
	if wrote.Version > read.Version+1 {
		p.note(ctx, ActionReplaced, routeID, told{Provider: s.Provider, ProviderKind: t.providerKind, Target: s.Target, Name: s.Name, Action: int(s.Action), Version: wrote.Version, ReadVersion: read.Version, ChangeID: changeID})
		return replacedWords(), nil
	}
	return "", nil
}

// removeRule takes a rule Dockwell added out of a tunnel, only while it reads as
// written: one changed in Cloudflare since stays, and is let go.
func (p *Publisher) removeRule(ctx context.Context, changeID, routeID string, s resource.ProviderStep, leaving string) (string, error) {
	t, err := p.target(ctx, s.Provider, strings.TrimPrefix(s.Name, "*."))
	if err != nil {
		return "", err
	}
	forget := func() error {
		return p.DB.Update(ctx, func(tx *store.Tx) error { return tx.DeleteCloudflareRule(ctx, s.Tunnel, s.Rule.Hostname, s.Rule.Path) })
	}
	unlock, err := p.lock(ctx, s.Tunnel, "removal:"+s.Tunnel+":"+s.Rule.Hostname)
	if err != nil {
		return "", err
	}
	defer unlock()
	read, err := t.tunnels.ReadTunnelConfig(ctx, s.Account, s.Tunnel)
	if err != nil {
		return "", fmt.Errorf("can't read %s's routes: %w", s.Target, err)
	}
	doc, err := Parse(read.Config)
	if err != nil {
		return "", err
	}
	// A rule made by hand that the route took on is kept whole before the write, as
	// a move is (the re-check's A-M1), so a write that lands with no answer can't
	// lose it: the run again, or the rollback, finds it kept.
	var held store.CloudflareRule
	takenOn := false
	if err := p.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		held, err = tx.CloudflareRuleAt(ctx, s.Tunnel, s.Rule.Hostname, s.Rule.Path)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		takenOn = err == nil && held.TakenOnAt != nil
		return err
	}); err != nil {
		return "", err
	}
	i := doc.Index(s.Rule.Hostname, s.Rule.Path)
	if i < 0 {
		if takenOn && (held.State == store.CloudflareRuleKept || readKept(held.Replaced).Elem != nil) {
			if held.State != store.CloudflareRuleKept {
				held.State = store.CloudflareRuleKept
				if err := p.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRule(ctx, held) }); err != nil {
					return "", err
				}
			}
			return "", letGo{s.Rule.Hostname + " was gone from " + s.Target + " already"}
		}
		if err := forget(); err != nil {
			return "", err
		}
		return "", letGo{s.Rule.Hostname + " was gone from " + s.Target + " already"}
	}
	if !SameService(doc.Rules[i].Service, s.Rule.Service) {
		if err := forget(); err != nil {
			return "", err
		}
		return "", letGo{s.Rule.Hostname + " was changed in Cloudflare since Dockwell added it, so it stays"}
	}
	rt, err := p.removalRouting(ctx, t, s.Tunnel, doc, s.Rule.Service, leaving)
	if err != nil {
		return "", err
	}
	if rt.Serves(doc.Rules[i]) {
		return "", ErrServesPanel
	}
	after, err := doc.Remove(i)
	if err != nil {
		return "", err
	}
	// A name made in Cloudflare since the plan that goes through the rule keeps it
	// there, held, rather than failing the change (the review's M4).
	if moved := rt.Check(doc.Rules, after.Rules, Edit{At: i}); len(moved) > 0 {
		return "", letGo{"Kept " + s.Rule.Hostname + " in " + s.Target + ": " + keptWords(moved)}
	}
	if err := CheckSplice(read.Config, after.Raw(), i, false); err != nil {
		return "", err
	}
	was := held
	if takenOn {
		kept := held
		kept.State, kept.Replaced = store.CloudflareRuleKept, keptRule{Elem: doc.Elem(i), At: i}.String()
		if err := p.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRule(ctx, kept) }); err != nil {
			return "", err
		}
	}
	defer p.cache.forget("doc:" + s.Tunnel)
	wrote, err := t.tunnels.WriteTunnelConfig(ctx, s.Account, s.Tunnel, after.Raw())
	if err != nil {
		// Refused, it wrote nothing, so the rule is still there and held as it was.
		// With no answer it may have landed, so what's kept stays kept, for the run
		// again or the rollback to read.
		var api *dnsproviders.APIError
		if takenOn && errors.As(err, &api) && api.Status >= 400 && api.Status < 500 {
			_ = p.DB.Update(ctx, func(tx *store.Tx) error { return tx.PutCloudflareRule(ctx, was) })
		}
		return "", fmt.Errorf("can't write %s's routes: %w", s.Target, err)
	}
	if err := p.DB.Update(ctx, func(tx *store.Tx) error {
		// A rule made by hand that the route took on is kept whole, where it was, so
		// undo puts it back (ADR 0104, section 8); Dockwell's own goes.
		held, err := tx.CloudflareRuleAt(ctx, s.Tunnel, s.Rule.Hostname, s.Rule.Path)
		switch {
		case err == nil && held.TakenOnAt != nil:
			held.State, held.Replaced = store.CloudflareRuleKept, keptRule{Elem: doc.Elem(i), At: i}.String()
			if err := tx.PutCloudflareRule(ctx, held); err != nil {
				return err
			}
		case err != nil && !errors.Is(err, store.ErrNotFound):
			return err
		default:
			if err := tx.DeleteCloudflareRule(ctx, s.Tunnel, s.Rule.Hostname, s.Rule.Path); err != nil {
				return err
			}
		}
		return tx.SawTunnel(ctx, s.Tunnel, s.Account, wrote.Version, p.now())
	}); err != nil {
		return "", err
	}
	// As adding a rule does: a version moved by more than one says an edit made in
	// Cloudflare landed between the read and this write, which replaced it. Whoever
	// made it isn't watching this change, so it's an alert too (the re-check's M5a).
	if wrote.Version > read.Version+1 {
		p.note(ctx, ActionReplaced, routeID, told{Provider: s.Provider, ProviderKind: t.providerKind, Target: s.Target, Name: s.Name, Action: int(s.Action), Version: wrote.Version, ReadVersion: read.Version, ChangeID: changeID})
		return replacedWords(), nil
	}
	return "", nil
}

// replacedWords says an edit made in Cloudflare while Dockwell wrote was replaced. It
// names no clock time, which would be the control plane's zone and not the reader's.
func replacedWords() string {
	return "An edit made in Cloudflare between Dockwell's read and its write was replaced. Dockwell kept what it read, and that's what's there now"
}
