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
// wrote over (#1101). The startup pass only proposes changes. Activity shows each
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

func samePinnedRelease(a, b *resourcev1.CatalogPin) bool {
	return a.GetRelease() == b.GetRelease() && a.GetVersion() == b.GetVersion() && bytes.Equal(a.GetFile(), b.GetFile())
}

type pinHistory struct {
	project *resourcev1.Project
	foreign *resourcev1.CatalogPin // last pin from the install's source
	change  string                 // first revision with Dockwell's origin
	first   origin
	own     []origin // distinct Dockwell commits, newest first
	changed bool     // a release changed after the origin first changed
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
		if err != nil || !ownPin(pin) || len(pin.GetFile()) == 0 || pin.GetCommit() == "" {
			return err
		}
		at := originOf(pin)
		hist = pinHistory{project: project, change: p.ChangeID, first: at, own: []origin{at}}
		newer, newerPin := p, pin
		for before := p.Revision; before > 1; {
			page, err := tx.PageRevisions(ctx, p.ID, before, 32)
			if err != nil || len(page) == 0 {
				hist.foreign = nil
				return err
			}
			for i := range page {
				r := &page[i]
				if r.Revision != before-1 {
					hist.foreign = nil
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
				case old.GetEntry() != pin.GetEntry() || old.GetCatalog() == "" || old.GetRepository() == "" || old.GetCommit() == "":
					hist.foreign = nil
					return nil
				case hist.foreign != nil:
					if !originOf(hist.foreign).same(old) {
						hist.foreign = nil
						return nil
					}
				case ownPin(old):
					hist.change = r.ChangeID
					hist.first = originOf(old)
					if !hist.changed && !samePinnedRelease(pin, old) {
						undone, err := h.undidPinnedRelease(ctx, tx, newer.ChangeID, *r, newerPin)
						if err != nil {
							return err
						}
						hist.changed = !undone
					}
					if !slices.Contains(hist.own, hist.first) {
						hist.own = append(hist.own, hist.first)
					}
				default:
					hist.foreign = old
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
		var commit string
		if samePinnedRelease(hist.project.GetCatalog(), hist.foreign) {
			commit = hist.foreign.GetCommit()
		} else {
			plan, err := revision.DecodePlan(change.Plan)
			if err != nil {
				return err
			}
			if plan.Intent == nil || plan.Intent.Kind != revision.IntentUpgrade || plan.Intent.Resource != p.ID {
				return nil
			}
		}
		from := originOf(hist.foreign)
		source, err := tx.GetResource(ctx, string(catalogsource.Kind), p.Scope, from.catalog)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		live := &resourcev1.CatalogSource{}
		if source.Spec == nil {
			return nil
		}
		if err := proto.Unmarshal(source.Spec, live); err != nil {
			return err
		}
		if live.GetRepository() != from.repository || live.GetPath() != from.path {
			return nil
		}
		for before := 0; ; {
			page, err := tx.PageRevisions(ctx, source.ID, before, 32)
			if err != nil || len(page) == 0 {
				return err
			}
			for i := range page {
				r := &page[i]
				before = r.Revision
				if r.CreatedAt.After(change.CreatedAt) {
					continue
				}
				if r.Spec == nil {
					return nil
				}
				value, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				found, _ := value.(*resourcev1.CatalogSource)
				if found.GetRepository() != from.repository || found.GetPath() != from.path {
					return nil
				}
				if commit == "" || found.GetCommit() == commit {
					spec = found
					return nil
				}
			}
		}
	})
	return spec, err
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
	if hist.foreign != nil {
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
	origin := revision.CatalogOrigin{
		Source:       resource.Ref{Kind: catalogsource.Kind, Scope: p.Scope, Name: hist.foreign.GetCatalog()},
		Repository:   hist.foreign.GetRepository(),
		Path:         hist.foreign.GetPath(),
		RelabelledBy: hist.change,
	}
	dismissed := checked.Dismissed != nil && *checked.Dismissed == origin
	if !dismissed {
		checked.Dismissed = nil
	}
	if hist.changed {
		checked.KeptRelease = pinRepairRelease(pin)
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
	var firstOwn *catalogv1.Entry
	for _, own := range hist.own {
		at := &resourcev1.CatalogSource{Repository: own.repository, Path: own.path, Commit: own.commit}
		dockwells, err := h.repairEntry(ctx, own.catalog, at, pin.GetEntry(), false)
		if err != nil {
			return false, unread(at, err)
		}
		if dockwells == nil {
			return false, nil
		}
		if matchesPinnedRelease(pin, dockwells, false) {
			checked.KeptRelease = pinRepairRelease(pin)
			return false, nil
		}
		if own == hist.first {
			firstOwn = dockwells
		}
	}
	from, err := h.repairSource(ctx, p, hist)
	if err != nil || from == nil {
		return false, err
	}
	name := hist.foreign.GetCatalog()
	entry, err := h.repairStoreRelease(ctx, name, from, pin)
	if err != nil {
		return false, unread(from, err)
	}
	if !folder.SameApp(entry, firstOwn) {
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
	what := "so its upgrades came from Dockwell"
	if catalog.StandaloneDatabase(pin.GetEntry()) {
		what += " and other apps could choose its database"
	}
	sharing, err := h.pinRepairSharing(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	path := cmp.Or(from.GetPath(), "repository root")
	commit := from.GetCommit()
	message := fmt.Sprintf("An earlier change recorded %s as installed from Dockwell's catalog, %s. Applying restores %s (%s, %s, %s) for future upgrades. The running release stays the same.",
		p.Name, what, name, from.GetRepository(), path, commit[:min(12, len(commit))])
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
