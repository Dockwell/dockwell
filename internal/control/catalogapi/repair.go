// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/catalog/folder"
	"github.com/dockwell/dockwell/internal/catalog/snapshot"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/catalogsource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

const settingPinRepair = "catalog.pin-repair-1101"

// PlanPinRepairs offers repairs for the origin older upgrades and need changes
// wrote over (#1101). The startup pass only proposes changes. Activity shows each
// plan for a person to review and apply.
func (f *Follower) PlanPinRepairs(ctx context.Context) error {
	h := f.h
	var projects []store.Resource
	var done bool
	if err := h.db.View(ctx, func(tx *store.Tx) (err error) {
		_, err = tx.GetSetting(ctx, settingPinRepair)
		if !errors.Is(err, store.ErrNotFound) {
			done = err == nil
			return err
		}
		projects, err = tx.ListKind(ctx, string(scope.ProjectKind))
		return err
	}); err != nil || done {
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
	if failed != nil {
		return failed
	}
	return h.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, settingPinRepair, []byte("made")) })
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
func (h *Handler) pinHistory(ctx context.Context, p store.Resource, offered string) (hist pinHistory, err error) {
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
		if _, err := tx.GetSetting(ctx, offered); !errors.Is(err, store.ErrNotFound) {
			return err
		}
		at := originOf(pin)
		hist = pinHistory{project: project, change: p.ChangeID, first: at, own: []origin{at}}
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
					hist.changed = hist.changed || !samePinnedRelease(pin, old)
					if !slices.Contains(hist.own, hist.first) {
						hist.own = append(hist.own, hist.first)
					}
				default:
					hist.foreign = old
				}
			}
		}
		return nil
	})
	return hist, err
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

func (h *Handler) repairEntry(ctx context.Context, name string, spec *resourcev1.CatalogSource, id string) (*catalogv1.Entry, error) {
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
	got := checkSource(ctx, name, spec, files, claims{})
	if err := settled(got, ctx.Err()); err != nil {
		return nil, err
	}
	for _, e := range got.entries {
		if e.GetId() == id {
			return e, nil
		}
	}
	return nil, nil
}

// matchesPinnedRelease repeats pinTo's file normalization. For a converted store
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

func (f *Follower) planPinRepair(ctx context.Context, p store.Resource) error {
	h := f.h
	offered := settingPinRepair + "/" + p.ID
	hist, err := h.pinHistory(ctx, p, offered)
	if err != nil || hist.foreign == nil {
		return err
	}
	pin := hist.project.GetCatalog()
	if hist.changed {
		h.logger.InfoContext(ctx, "Kept the catalog pin because its release changed while it followed Dockwell's catalog", slog.String("project", p.Name))
		return nil
	}
	// A directory overlay can supply an entry with the same recorded source and
	// commit. Its file has no historical commit record to use as evidence.
	local, err := catalog.FromDir(h.entriesDir)
	if err != nil {
		return err
	}
	if _, overrides := local.Entry(pin.GetEntry()); overrides {
		return nil
	}
	var firstOwn *catalogv1.Entry
	for _, own := range hist.own {
		at := &resourcev1.CatalogSource{Repository: own.repository, Path: own.path, Commit: own.commit}
		dockwells, err := h.repairEntry(ctx, own.catalog, at, pin.GetEntry())
		if err != nil || dockwells == nil {
			return err
		}
		if matchesPinnedRelease(pin, dockwells, false) {
			h.logger.InfoContext(ctx, "Kept the catalog pin because it matches a release from Dockwell's catalog", slog.String("project", p.Name))
			return nil
		}
		if own == hist.first {
			firstOwn = dockwells
		}
	}
	from, err := h.repairSource(ctx, p, hist)
	if err != nil || from == nil {
		return err
	}
	entry, err := h.repairEntry(ctx, hist.foreign.GetCatalog(), from, pin.GetEntry())
	if err != nil || !matchesPinnedRelease(pin, entry, converted(from)) || !folder.SameApp(entry, firstOwn) {
		return err
	}
	next := proto.CloneOf(hist.project)
	next.Catalog.Catalog, next.Catalog.Repository, next.Catalog.Path, next.Catalog.Commit = hist.foreign.GetCatalog(), from.GetRepository(), from.GetPath(), from.GetCommit()
	ref := resource.Ref{Kind: scope.ProjectKind, Scope: p.Scope, Name: p.Name}
	summary := "Restore the catalog source for " + p.Name
	_, err = f.engine.Propose(ctx, revision.Proposal{
		Summary: summary, Actor: revision.SystemActor, Via: revision.ViaAutomatic,
		Edits: []revision.Edit{{Ref: ref, Spec: next, Base: p.Revision, Pin: true}},
		Notes: []revision.Note{{Ref: ref, Reason: "catalog_pin_repair", Message: fmt.Sprintf(
			"An earlier change recorded this install as coming from Dockwell's catalog. Its release still matches %s at commit %s, in %s. Applying restores that catalog name, repository (%s), folder and commit. Future upgrades come from that source. The running release stays the same.",
			next.Catalog.GetCatalog(), from.GetCommit(), folderWords(from.GetPath()), from.GetRepository())}},
		OnceSetting: offered,
	})
	return err
}

func folderWords(path string) string {
	if path == "" {
		return "the repository root"
	}
	return "folder " + path
}
