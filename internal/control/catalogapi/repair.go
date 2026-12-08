// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/catalog/folder"
	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/catalogsource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// PlanPinRepairs offers repairs for the origin older upgrades and need changes
// wrote over (#1101 and #1113). The startup pass only proposes changes. Activity shows each
// plan for a person to review and apply.
func (f *Follower) PlanPinRepairs(ctx context.Context) error {
	h := f.h
	var projects []store.Resource
	if err := h.db.View(ctx, func(tx *store.Tx) (err error) {
		projects, err = tx.ListKind(ctx, string(scope.ProjectKind))
		return err
	}); err != nil {
		return err
	}
	var failed error
	for _, p := range projects {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := f.planPinRepair(ctx, p); err != nil {
			failed = errors.Join(failed, fmt.Errorf("checking the catalog pin of %s: %w", p.Name, err))
		}
	}
	return failed
}

// ownPin identifies Dockwell's catalog by its repository and folder. A pin from
// the catalog built into an earlier Dockwell has no source commit to compare.
func ownPin(pin *resourcev1.CatalogPin) bool {
	return pin.GetCatalog() != "" && snapshot.IsSource(pin.GetRepository(), pin.GetPath())
}

func hasPinnedSource(pin *resourcev1.CatalogPin) bool {
	return pin.GetCatalog() != "" && pin.GetRepository() != "" && pin.GetCommit() != ""
}

func hasRepairablePin(pin *resourcev1.CatalogPin) bool {
	return hasPinnedSource(pin) && len(pin.GetFile()) != 0
}

func samePinnedRelease(a, b *resourcev1.CatalogPin) bool {
	return a.GetRelease() == b.GetRelease() && a.GetVersion() == b.GetVersion() && bytes.Equal(a.GetFile(), b.GetFile())
}

type pinHistory struct {
	project  *resourcev1.Project
	original *resourcev1.CatalogPin // last pin from the install's source
	change   string                 // first change that recorded the new origin
	first    origin
	recorded []origin // distinct origins with their commits since the switch, newest first
	changed  bool     // a release changed after the origin first changed
}

// pinHistory walks the current installation, stopping at the last deletion or
// revision without a pin. A pin with a different entry or a second change of
// source has a different history from the bug and is left alone.
func (h *Handler) pinHistory(ctx context.Context, p store.Resource) (hist pinHistory, err error) {
	err = h.db.View(ctx, func(tx *store.Tx) error {
		decode := func(r store.Resource) (*resourcev1.Project, error) {
			spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			project, _ := spec.(*resourcev1.Project)
			return project, err
		}
		project, err := decode(p)
		pin := project.GetCatalog()
		if err != nil || !hasRepairablePin(pin) {
			return err
		}
		at := originOf(pin)
		own := ownPin(pin)
		hist = pinHistory{project: project, change: p.ChangeID, first: at, recorded: []origin{at}}
		newer, newerPin := p, pin
		for before := p.Revision; before > 1; {
			page, err := tx.PageRevisions(ctx, p.ID, before, 32)
			if err != nil || len(page) == 0 {
				hist.original = nil
				return err
			}
			for i := range page {
				r := &page[i]
				if r.Revision != before-1 {
					hist.original = nil
					return nil // a gap can't prove where the install began
				}
				before = r.Revision
				if r.Spec == nil {
					return nil
				}
				prev, err := decode(r.Resource)
				if err != nil || prev.GetCatalog() == nil {
					return err
				}
				old := prev.GetCatalog()
				switch {
				case old.GetEntry() != pin.GetEntry() || !hasPinnedSource(old) || (!own && len(old.GetFile()) == 0):
					hist.original = nil
					return nil
				case hist.original != nil:
					if !originOf(hist.original).same(old) {
						hist.original = nil
						return nil
					}
				case at.same(old) || own && ownPin(old):
					hist.change = r.ChangeID
					hist.first = originOf(old)
					if !hist.changed && !samePinnedRelease(pin, old) {
						undone, err := h.undidPinnedRelease(ctx, tx, newer.ChangeID, *r, newerPin)
						if err != nil {
							return err
						}
						hist.changed = !undone
					}
					if !slices.Contains(hist.recorded, hist.first) {
						hist.recorded = append(hist.recorded, hist.first)
					}
				case ownPin(old):
					return nil
				default:
					hist.original = old
				}
				newer, newerPin = r.Resource, old
			}
		}
		return nil
	})
	return hist, err
}

// undidPinnedRelease recognizes an undo of the preceding project revision only
// when it put back the catalog release and origin from before that revision.
// Returning to the same version by another upgrade is insufficient evidence.
func (h *Handler) undidPinnedRelease(ctx context.Context, tx *store.Tx, newer string, previous store.Revision, pin *resourcev1.CatalogPin) (bool, error) {
	change, err := tx.GetChange(ctx, newer)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || change.Reverts != previous.ChangeID || previous.Revision <= 1 {
		return false, err
	}
	before, err := tx.GetRevision(ctx, previous.ID, previous.Revision-1)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || before.Spec == nil {
		return false, err
	}
	spec, err := h.keeper.Decode(ctx, tx, store.InRevision(before.ID, before.Kind, before.Revision), before.Spec)
	if err != nil {
		return false, err
	}
	project, _ := spec.(*resourcev1.Project)
	prior := project.GetCatalog()
	return prior.GetEntry() == pin.GetEntry() && originOf(prior) == originOf(pin) && samePinnedRelease(prior, pin), nil
}

// repairSource reads the store's source at the time the relabelling change was
// planned. A need change keeps the old release's file, so its commit comes from
// the last good pin even if the source held a newer release by then.
func (h *Handler) repairSource(ctx context.Context, p store.Resource, hist pinHistory) (spec *resourcev1.CatalogSource, err error) {
	err = h.db.View(ctx, func(tx *store.Tx) error {
		change, err := tx.GetChange(ctx, hist.change)
		if err != nil || change.Reverts != "" {
			return err
		}
		from := originOf(hist.original)
		if !samePinnedRelease(hist.project.GetCatalog(), hist.original) {
			plan, err := revision.DecodePlan(change.Plan)
			if err != nil {
				return err
			}
			if plan.Intent == nil || plan.Intent.Kind != revision.IntentUpgrade || plan.Intent.Resource != p.ID {
				return nil
			}
			from.commit = ""
		}
		spec, err = repairSourceAt(ctx, tx, p.Scope, from, change.CreatedAt, !ownPin(hist.project.GetCatalog()))
		return err
	})
	return spec, err
}

// repairSourceAt reads a commit with the source's recorded format. An empty
// commit means the one the source read at the given time. For store-to-store
// repairs the source's repository, folder and format must also be continuous
// from then to now. Dockwell repairs compare the source as it was read then.
func repairSourceAt(ctx context.Context, tx *store.Tx, scopeID string, at origin, when time.Time, unbroken bool) (*resourcev1.CatalogSource, error) {
	source, err := tx.GetResource(ctx, string(catalogsource.Kind), scopeID, at.catalog)
	if errors.Is(err, store.ErrNotFound) || (err == nil && source.Spec == nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	live := &resourcev1.CatalogSource{}
	if err := proto.Unmarshal(source.Spec, live); err != nil {
		return nil, err
	}
	if live.GetRepository() != at.repository || live.GetPath() != at.path {
		return nil, nil
	}
	for before := source.Revision + 1; before > 1; {
		page, err := tx.PageRevisions(ctx, source.ID, before, 32)
		if err != nil || len(page) == 0 {
			return nil, err
		}
		for i := range page {
			r := &page[i]
			if unbroken && r.Revision != before-1 {
				return nil, nil
			}
			before = r.Revision
			newer := !when.IsZero() && r.CreatedAt.After(when)
			if newer && !unbroken {
				continue
			}
			if r.Spec == nil {
				return nil, nil
			}
			found := &resourcev1.CatalogSource{}
			if err := proto.Unmarshal(r.Spec, found); err != nil {
				return nil, err
			}
			if found.GetRepository() != at.repository || found.GetPath() != at.path || (unbroken && formatOf(found) != formatOf(live)) {
				return nil, nil
			}
			if newer || (at.commit != "" && found.GetCommit() != at.commit) {
				continue
			}
			if found.GetCommit() == "" {
				return nil, nil
			}
			return found, nil
		}
	}
	return nil, nil
}

func (h *Handler) recordedRepairSources(ctx context.Context, scopeID string, hist pinHistory) ([]*resourcev1.CatalogSource, error) {
	sources := make([]*resourcev1.CatalogSource, 0, len(hist.recorded))
	if ownPin(hist.project.GetCatalog()) {
		for _, at := range hist.recorded {
			sources = append(sources, &resourcev1.CatalogSource{Repository: at.repository, Path: at.path, Commit: at.commit})
		}
		return sources, nil
	}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		change, err := tx.GetChange(ctx, hist.change)
		if err != nil {
			return err
		}
		for _, at := range hist.recorded {
			var when time.Time
			if at == hist.first {
				when = change.CreatedAt
			}
			spec, err := repairSourceAt(ctx, tx, scopeID, at, when, true)
			if err != nil || spec == nil {
				sources = nil
				return err
			}
			sources = append(sources, spec)
		}
		return nil
	})
	return sources, err
}

func (h *Handler) repairEntry(ctx context.Context, name string, spec *resourcev1.CatalogSource, id string, tags bool) (*catalogv1.Entry, error) {
	files, ok := h.sources.kept(spec)
	if !ok {
		var err error
		files, err = h.sources.fetchOne(ctx, spec, false)
		if err != nil {
			return nil, err
		}
	}
	// Check just the entry and leave old catalogs out of the regular read cache.
	file := id + ".yaml"
	files.entries = map[string][]byte{file: files.entries[file]}
	// Older stores could leave their plain image tags for the install to pin.
	entries := folder.Check(ctx, name, files.entries, files.images(), claims{}, folder.Options{Tagged: tags, Proved: atSnapshot(spec)})
	if err := settled(sourceRead{unsettled: entries.Unsettled}, ctx.Err()); err != nil {
		return nil, err
	}
	for _, e := range entries.Entries {
		if e.GetId() == id {
			return e, nil
		}
	}
	return nil, nil
}

// matchesPinnedRelease repeats pinTo's file normalization. For a store that uses tags
// it supplies the digests the install recorded for the entry's tags. Digests the
// entry declared itself, including Dockwell's, must match exactly.
func matchesPinnedRelease(pin *resourcev1.CatalogPin, entry *catalogv1.Entry, byTag bool) bool {
	if entry == nil || entry.GetVersion() != pin.GetVersion() || entry.GetRelease() != pin.GetRelease() {
		return false
	}
	if byTag {
		entry = proto.CloneOf(entry)
		entry.Compose = catalog.Pin(entry.GetCompose(), catalog.PinnedDigests(string(pin.GetFile())))
	}
	normalized, err := catalog.Loopback(entry)
	return err == nil && string(pin.GetFile()) == normalized.GetCompose()
}

func (h *Handler) repairStoreRelease(ctx context.Context, name string, from *resourcev1.CatalogSource, pin *resourcev1.CatalogPin) (*catalogv1.Entry, error) {
	entry, err := h.repairEntry(ctx, name, from, pin.GetEntry(), true)
	if err != nil || !matchesPinnedRelease(pin, entry, true) {
		return nil, err
	}
	return entry, nil
}

const retryPinRepairAfter = 24 * time.Hour

// planPinRepair checks the latest project revision once. A failed historical read
// gets a longer retry interval than an ordinary restart.
func (f *Follower) planPinRepair(ctx context.Context, p store.Resource) error {
	h := f.h
	if p.Revision < 2 {
		return nil
	}
	previous, done, err := f.checkPinRepair(ctx, p)
	if err != nil || done {
		return err
	}
	hist, err := h.pinHistory(ctx, p)
	if err != nil || hist.project == nil {
		return err
	}
	checked := pinRepairCheck{Revision: p.Revision, Dismissed: previous.Dismissed}
	if hist.original != nil {
		offered, err := f.assessPinRepair(ctx, p, hist, &checked)
		if err != nil || offered {
			return err
		}
	}
	return h.db.Update(ctx, func(tx *store.Tx) error {
		return savePinRepairCheck(ctx, tx, p, checked)
	})
}

func (f *Follower) assessPinRepair(ctx context.Context, p store.Resource, hist pinHistory, checked *pinRepairCheck) (bool, error) {
	h := f.h
	pin := hist.project.GetCatalog()
	own := ownPin(pin)
	origin := revision.CatalogOrigin{
		Source:       resource.Ref{Kind: catalogsource.Kind, Scope: p.Scope, Name: hist.original.GetCatalog()},
		Repository:   hist.original.GetRepository(),
		Path:         hist.original.GetPath(),
		RelabelledBy: hist.change,
	}
	if !own {
		origin.RecordedAs = revision.CatalogSourceLocation{
			Source:     resource.Ref{Kind: catalogsource.Kind, Scope: p.Scope, Name: pin.GetCatalog()},
			Repository: pin.GetRepository(), Path: pin.GetPath(),
		}
	}
	dismissed := checked.Dismissed != nil && *checked.Dismissed == origin
	if !dismissed {
		checked.Dismissed = nil
	}
	if hist.changed {
		if own {
			checked.KeptRelease = pinRepairRelease(pin)
		}
		return false, nil
	}
	if dismissed {
		return false, nil
	}
	// A directory overlay can supply an entry with the same recorded source and
	// commit. Its file has no historical commit record to use as evidence.
	local, err := catalog.FromDir(h.entriesDir)
	if err != nil {
		return false, err
	}
	if _, overrides := local.Entry(pin.GetEntry()); overrides {
		return false, nil
	}
	unread := func(spec *resourcev1.CatalogSource, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		checked.RetryAt = h.sources.now().Add(retryPinRepairAfter)
		h.logger.WarnContext(ctx, "Could not check the catalog release for a pin repair. Check that the repository and commit can be reached, then restart Dockwell after the retry time",
			slog.String("project", p.Name), slog.String("repository", spec.GetRepository()), slog.String("commit", spec.GetCommit()),
			slog.Time("retry_after", checked.RetryAt), slog.String("error", err.Error()))
		return nil
	}
	sources, err := h.recordedRepairSources(ctx, p.Scope, hist)
	if err != nil || sources == nil {
		return false, err
	}
	var firstRecorded *catalogv1.Entry
	for i, spec := range sources {
		at := hist.recorded[i]
		entry, err := h.repairEntry(ctx, at.catalog, spec, pin.GetEntry(), !own)
		if err != nil {
			return false, unread(spec, err)
		}
		if entry == nil {
			return false, nil
		}
		if matchesPinnedRelease(pin, entry, !own) {
			if own {
				checked.KeptRelease = pinRepairRelease(pin)
			}
			return false, nil
		}
		if at == hist.first {
			firstRecorded = entry
		}
	}
	from, err := h.repairSource(ctx, p, hist)
	if err != nil || from == nil {
		return false, err
	}
	name := hist.original.GetCatalog()
	entry, err := h.repairStoreRelease(ctx, name, from, pin)
	if err != nil {
		return false, unread(from, err)
	}
	if !folder.SameApp(entry, firstRecorded) {
		return false, nil
	}
	next := proto.CloneOf(hist.project)
	next.Catalog.Catalog, next.Catalog.Repository, next.Catalog.Path, next.Catalog.Commit = name, from.GetRepository(), from.GetPath(), from.GetCommit()
	ref := resource.Ref{Kind: scope.ProjectKind, Scope: p.Scope, Name: p.Name}
	notes, err := h.pinRepairNotes(ctx, p, pin, from, name, ref)
	if err != nil {
		return false, err
	}
	_, err = f.engine.Propose(ctx, revision.Proposal{
		Summary: "Restore the catalog source for " + p.Name,
		Actor:   revision.SystemActor, Via: revision.ViaAutomatic,
		Edits:         []revision.Edit{{Ref: ref, Spec: next, Base: p.Revision, Pin: true}},
		Notes:         notes,
		OnceSetting:   pinRepairKey(p.ID),
		CatalogOrigin: &origin,
	})
	return err == nil, err
}

func (h *Handler) pinRepairNotes(ctx context.Context, p store.Resource, pin *resourcev1.CatalogPin, from *resourcev1.CatalogSource, name string, ref resource.Ref) ([]revision.Note, error) {
	recorded := "the catalog " + pin.GetCatalog()
	what := "so its upgrades came from " + pin.GetCatalog()
	if ownPin(pin) {
		recorded, what = "Dockwell's catalog", "so its upgrades came from Dockwell"
		if catalog.StandaloneDatabase(pin.GetEntry()) {
			what += " and other apps could choose its database"
		}
	}
	sharing, err := h.pinRepairSharing(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	path := cmp.Or(from.GetPath(), "repository root")
	commit := from.GetCommit()
	message := fmt.Sprintf("An earlier change recorded %s as installed from %s, %s. Applying restores the catalog %s (%s, %s, %s) for future upgrades. The running release stays the same.",
		p.Name, recorded, what, name, from.GetRepository(), path, commit[:min(12, len(commit))])
	if len(sharing) > 0 {
		message += fmt.Sprintf(" Connections from %s stay in place. Future upgrades from %s can change the database they share.", human.List(sharing), name)
	}
	return []revision.Note{{Ref: ref, Reason: "catalog_pin_repair", Message: message}}, nil
}

func (h *Handler) pinRepairSharing(ctx context.Context, project string) (names []string, err error) {
	err = h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		owners := map[string]scope.Project{}
		for _, p := range tree.Projects {
			for _, env := range p.Environments {
				owners[env.ID] = p
			}
		}
		links, err := tx.ListKind(ctx, "link")
		if err != nil {
			return err
		}
		for i := range links {
			r := &links[i]
			value, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			link, _ := value.(*resourcev1.Link)
			owner := owners[r.Scope]
			if link.GetKind() == resourcev1.LinkKind_LINK_KIND_UNSPECIFIED && owners[link.GetMeetsEnvironment()].ID == project && owner.ID != project && owner.Name != "" {
				names = append(names, owner.Name)
			}
		}
		slices.Sort(names)
		names = slices.Compact(names)
		return nil
	})
	return names, err
}
