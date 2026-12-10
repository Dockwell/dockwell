// SPDX-License-Identifier: AGPL-3.0-only

// Package catalogapi serves dockwell.v1.CatalogService: the apps Dockwell can
// install, and planning one as a project of its own. See
// docs/adr/0029-a-catalog-format-fed-from-other-catalogs.md.
package catalogapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	catalogv1 "github.com/dockwell/dockwell/gen/dockwell/catalog/v1alpha1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/catalog/folder"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/compose"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/changes"
	"github.com/dockwell/dockwell/internal/control/composeapi"
	"github.com/dockwell/dockwell/internal/control/holds"
	newid "github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/store"
)

// Handler implements CatalogService.
type Handler struct {
	// Open is the panel's Open address of a service, by its ID, such as
	// "http://abcdefghij.localhost:7600", or "" where this control plane opens no
	// apps (ADR 0061): where an app is reached until it has a domain (ADR 0103).
	Open func(serviceID string) string

	imports *composeapi.Handler
	changes *changes.Handler
	db      *store.DB
	keeper  *secrets.Keeper
	sources *Sources
	commit  string
	logger  *slog.Logger
	// beforeHeld, where a test sets it, runs as heldSince starts, after the catalog
	// it's asked about was read, to move a source in between.
	beforeHeld atomic.Pointer[func()]
	// digests pins the images of an entry converted on the control plane when a
	// plan installs it. Nil can't plan installing one.
	digests Digests
	// follower moves the sources that follow a branch, once the control plane has
	// one (Follow).
	follower *Follower
	// shareable lists the database servers an app may share (ADR 0084). Nil offers
	// none.
	shareable Shareable
	// pages is the catalog's index, which every page is cut from (ADR 0092).
	pages pageIndex
	// backups backs up and restores an app's database alone. Nil can't.
	backups Backups
	// entriesDir is a folder whose entries take over Dockwell's own of the same ID,
	// as catalog.DirEnv names one (EntriesFrom). Empty adds none.
	entriesDir string
	// checks checks a connection's bucket before an install links an app to it
	// (CheckWith). Nil checks nothing, and the plan says so.
	checks ConnectionChecks
	// holds works out whether an install is held, and owners makes their owners
	// (ADR 0105). Nil where the control plane runs neither, as some tests.
	holds  *holds.Holds
	owners OwnerRetrier
	// stepUps confirms a person's passkey, for a setup link (ADR 0105).
	stepUps StepUps
	// firstOf ranks the servers an app is placed on for a database the install
	// makes beside it (FirstOfWith). Nil takes the first.
	firstOf FirstOf
}

// EntriesFrom has the catalog take the entries in dir, read each time, over
// Dockwell's own of the same ID, as catalog.DirEnv names one. Empty takes none.
func (h *Handler) EntriesFrom(dir string) { h.entriesDir = dir }

var _ dockwellv1connect.CatalogServiceHandler = (*Handler)(nil)

// New returns a handler that plans installs through imports and other changes
// through ch, and reads specs from db, opening the sealed ones with keeper. It reads
// catalog sources through sources, and nil reads them with nothing kept between
// runs. commit is the build's.
func New(imports *composeapi.Handler, ch *changes.Handler, db *store.DB, keeper *secrets.Keeper, sources *Sources, commit string, logger *slog.Logger) *Handler {
	if sources == nil {
		sources = &Sources{}
	}
	sources.logger = logger
	return &Handler{imports: imports, changes: ch, db: db, keeper: keeper, sources: sources, commit: commit, logger: logger}
}

// ListCatalogEntries returns the catalog.
func (h *Handler) ListCatalogEntries(ctx context.Context, req *connect.Request[dockwellv1.ListCatalogEntriesRequest]) (*connect.Response[dockwellv1.ListCatalogEntriesResponse], error) {
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	var installed map[string]int
	if req.Msg.GetInstalled() || req.Msg.GetOrder() == dockwellv1.CatalogOrder_CATALOG_ORDER_FEATURED {
		if installed, err = h.installedHere(ctx, s); err != nil {
			return nil, h.internal(ctx, err)
		}
	}
	idx := h.pages.of(s)
	page, err := idx.page(req.Msg, installed)
	if err != nil {
		return nil, invalid(err)
	}
	if req.Msg.GetWithEngines() {
		page.Engines = map[string]catalogv1.Engine{}
		for _, e := range page.GetEntries() {
			if engine := idx.engineOf(ctx, e); engine != catalogv1.Engine_ENGINE_UNSPECIFIED {
				page.Engines[e.GetId()] = engine
			}
		}
	}
	return connect.NewResponse(page), nil
}

// engineOf is the engine an entry makes a database of: where everything it runs
// beside its companions is that one engine's database, as its parts read it. A tool,
// an app that brings a database of its own, or an entry whose file can't be read
// makes none.
func engineOf(ctx context.Context, e *catalogv1.Entry) catalogv1.Engine {
	parts, err := partsOf(ctx, catalog.Standing(e), catalog.Suggest(e, nil, nil))
	if err != nil {
		return catalogv1.Engine_ENGINE_UNSPECIFIED
	}
	companions := map[string]bool{}
	for _, c := range e.GetCompanions() {
		companions[c.GetService()] = true
	}
	engine := catalogv1.Engine_ENGINE_UNSPECIFIED
	own := 0
	for _, p := range parts {
		if companions[p.GetService()] {
			continue
		}
		own++
		switch {
		case p.GetEngine() == catalogv1.Engine_ENGINE_UNSPECIFIED:
			return catalogv1.Engine_ENGINE_UNSPECIFIED
		case engine == catalogv1.Engine_ENGINE_UNSPECIFIED:
			engine = p.GetEngine()
		case engine != p.GetEngine():
			return catalogv1.Engine_ENGINE_UNSPECIFIED
		}
	}
	if own == 0 {
		return catalogv1.Engine_ENGINE_UNSPECIFIED
	}
	return engine
}

// listed is an entry as the catalog lists it: without its README, and with only the
// summary of what it says in other languages, which GetCatalogEntry has, as a
// store's READMEs alone come to a megabyte or more (ADR 0083). The catalog's own
// entry is left as it is.
func listed(e *catalogv1.Entry) *catalogv1.Entry {
	if e.GetReadme() == "" && len(e.GetTranslations()) == 0 {
		return e
	}
	out := proto.CloneOf(e)
	out.Readme = ""
	for tag, words := range out.GetTranslations() {
		if words.GetSummary() == "" {
			delete(out.Translations, tag)
			continue
		}
		words.Description, words.Readme = "", ""
	}
	return out
}

// GetCatalogEntry returns one entry, with what installing it would use.
func (h *Handler) GetCatalogEntry(ctx context.Context, req *connect.Request[dockwellv1.GetCatalogEntryRequest]) (*connect.Response[dockwellv1.GetCatalogEntryResponse], error) {
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	entry, _, err := s.entryIn(req.Msg.GetId(), req.Msg.GetCatalog())
	if err != nil {
		return nil, err
	}
	free, err := h.whatsFree(ctx, entry, req.Msg.GetProject())
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// What it installs is something to read before the plan, which says it again, so
	// an entry this can't read still opens, and says nothing of its parts.
	parts, err := partsOf(ctx, catalog.Standing(entry), free.values)
	if err != nil {
		h.logger.WarnContext(ctx, "couldn't say what a catalog entry installs", slog.String("entry", entry.GetId()), slog.String("error", err.Error()))
		parts = nil
	}
	// An install always makes a new project, so only a connection that reaches every
	// project is one it may take. The request's project is a name to start from, never
	// one whose connections the caller may read (ADR 0099).
	conns, _, err := h.connectionWays(ctx, entry, "", nil)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	needs := needOptions(entry, catalog.WithConnections(entry, catalog.WaysWith(entry, s.lookup(), h.candidates(ctx), ""), conns))
	if err := h.upgradesThatRun(ctx, s, needs); err != nil {
		return nil, h.internal(ctx, err)
	}
	seen, err := h.seenProjects(ctx)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if seen != nil {
		// Who else shares a server is named only where the person holds that project.
		for _, o := range needs {
			o.SharedWith = slices.DeleteFunc(o.SharedWith, func(p string) bool { return !seen[p] })
			ends := len(o.GetEndsApart())
			o.EndsApart = slices.DeleteFunc(o.EndsApart, func(p string) bool { return !seen[p] })
			if ends > len(o.GetEndsApart()) && o.GetWhy() == "" {
				o.Why = "Its apps keep to their own keys, and this one keeps no prefix: sharing it takes a role in each of their projects"
				o.DatabaseBlock = dockwellv1.CatalogDatabaseBlock_CATALOG_DATABASE_BLOCK_OTHER_PROJECT_ROLES_REQUIRED
			}
		}
	}
	return connect.NewResponse(&dockwellv1.GetCatalogEntryResponse{
		Entry: entry, Project: free.project, Values: free.values, Parts: parts, Catalogs: s.catalogsOf(entry.GetId()),
		Needs: needs,
	}), nil
}

// partsOf reads what an entry's Compose file runs, from the values an install starts
// with and a stand-in for what a person types or Dockwell generates, as nothing it
// says depends on those but a server path, which names the input it comes from. The
// service a person opens comes first, then the other apps, then the databases they
// keep their data in.
func partsOf(ctx context.Context, e *catalogv1.Entry, values map[string]string) ([]*dockwellv1.CatalogPart, error) {
	variables := maps.Clone(values)
	if variables == nil {
		variables = map[string]string{}
	}
	for _, in := range e.GetInputs() {
		if variables[in.GetName()] == "" {
			variables[in.GetName()] = folder.StandIn(in)
		}
	}
	stack, err := compose.Read(ctx, compose.Input{File: []byte(e.GetCompose()), Variables: variables})
	if err != nil {
		return nil, fmt.Errorf("reading the Compose file of the catalog entry %s: %w", e.GetId(), err)
	}
	out := make([]*dockwellv1.CatalogPart, 0, len(stack.Services))
	for _, s := range stack.Services {
		app := s.Spec.GetApp()
		part := &dockwellv1.CatalogPart{
			Service:    s.Name,
			Image:      tagged(app.GetImage()),
			Database:   slices.Contains(e.GetDatabases(), s.Name) || len(e.GetDatabases()) == 0 && isDatabase(app.GetImage()),
			Opens:      s.Name == e.GetWeb().GetService(),
			HostAccess: resourcepb.HostAccess(container.ServiceAccess(app)),
			Memory:     app.GetResources().GetMemory(),
			Cpus:       app.GetResources().GetCpus(),
			Restart:    app.GetRestart(),
		}
		if part.GetDatabase() {
			part.Engine = catalog.EngineOfImage(app.GetImage())
		}
		for _, m := range app.GetMounts() {
			if v := m.GetVolume(); v != "" && !m.GetExternal() {
				part.Volumes = append(part.Volumes, v)
			}
		}
		for _, a := range part.GetHostAccess() {
			for _, in := range e.GetInputs() {
				if a.GetPath() != "" && !catalog.Secret(in) && variables[in.GetName()] == a.GetPath() {
					if part.PathInputs == nil {
						part.PathInputs = map[string]string{}
					}
					part.PathInputs[a.GetPath()] = in.GetName()
				}
			}
		}
		out = append(out, part)
	}
	rank := func(p *dockwellv1.CatalogPart) int {
		switch {
		case p.GetOpens():
			return 0
		case !p.GetDatabase():
			return 1
		}
		return 2
	}
	slices.SortStableFunc(out, func(a, b *dockwellv1.CatalogPart) int { return cmp.Compare(rank(a), rank(b)) })
	return out, nil
}

// tagged is an image by repository and tag, without the digest that pins it.
func tagged(image string) string {
	repo, _, _ := strings.Cut(image, "@")
	return repo
}

// databases are the images of databases an app keeps its data in, by repository, for
// an entry that marks none of its services as one.
var databases = []string{"postgres", "mysql", "mariadb", "redis", "clickhouse/clickhouse-server"}

// isDatabase reports an image of a database, by its repository: one of these, or
// any engine Dockwell knows, such as MongoDB or Valkey.
func isDatabase(image string) bool {
	if catalog.EngineOfImage(image) != catalogv1.Engine_ENGINE_UNSPECIFIED {
		return true
	}
	repo := tagged(image)
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	repo = strings.TrimPrefix(strings.TrimPrefix(repo, "docker.io/"), "library/")
	return slices.Contains(databases, repo)
}

// InstallCatalogEntry plans an entry as a project of its own.
func (h *Handler) InstallCatalogEntry(ctx context.Context, req *connect.Request[dockwellv1.InstallCatalogEntryRequest]) (*connect.Response[dockwellv1.InstallCatalogEntryResponse], error) {
	m := req.Msg
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	entry, from, err := s.entryIn(m.GetId(), m.GetCatalog())
	if err != nil {
		return nil, err
	}
	// An entry another store's commit was converted into names its images by tag,
	// which the plan pins, through the agent of the server it goes on.
	var onServer string
	if len(m.GetServers()) > 0 {
		onServer = m.GetServers()[0]
	}
	entry, pinNotes, err := h.pinImages(ctx, entry, onServer, nil)
	if err != nil {
		return nil, err
	}
	// What meets each need, as asked, or each need's first way (ADR 0084).
	var candidates []catalog.Candidate
	if asksToShare(m.GetNeeds()) {
		candidates = h.candidates(ctx)
	}
	named, err := h.whatsFree(ctx, entry, "")
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	needed, needNotes, err := h.meetNeeds(ctx, s, entry, m.GetValues(), m.GetNeeds(), nil, candidates, cmp.Or(m.GetProject(), named.project), onServer, nil)
	if err != nil {
		return nil, err
	}
	pinNotes = append(pinNotes, needNotes...)
	free, err := h.whatsFree(ctx, needed.Entry, "")
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// What it installs is the entry without the companions left out.
	choice, err := catalog.Chosen(needed.Entry, m.GetCompanions())
	if err == nil {
		err = catalog.LeftOut(needed.Entry, choice, m.GetValues())
	}
	if err != nil {
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, err, "invalid")
	}
	chosen, err := catalog.Choose(needed.Entry, choice)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// Its owner, where Dockwell makes it, starts from the email of the person
	// installing it (ADR 0105).
	ask := askOwner(ctx, chosen, m)
	filled, err := catalog.Fill(ask.entry, ask.values, free.values)
	if err == nil {
		err = filled.Link(needed.Plain)
	}
	if err != nil {
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, err, "invalid")
	}
	if err := serverAlone(ctx, chosen, filled.Variables); err != nil {
		return nil, err
	}
	pinNotes = append(pinNotes, lentNotes(chosen, filled.Plain, free.lent)...)
	written, _, err := h.neededEdits(ctx, needed, filled, nil)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	pin := pinTo(entry, from, filled, choice)
	pin.Needs, pin.Written, pin.Given = needed.Pinned, needed.Written, givenNames(nil, m.GetValues())
	// What follows the app's address is written from where it's reached as it's
	// planned: the panel's Open address of web, by the ID web takes now, or its port.
	// The pin records it, by which a value a person sets later reads as theirs (ADR
	// 0103).
	var webIDs map[string]string
	var address map[string]map[string]string
	// A route asked with the install, to its web service, planned in the same change
	// (#792): where the app is reached is its domain.
	routeEdit, routeAt, err := installRoute(chosen, m.GetRoute(), filled.Variables)
	if err != nil {
		return nil, err
	}
	if web := chosen.GetWeb().GetService(); web != "" && len(chosen.GetAddressVariables()) > 0 {
		webID := newid.New(newid.Service)
		at := routeAt
		if at.Host == "" {
			at = h.installAddress(chosen, filled.Variables, webID)
		}
		if at.Host != "" {
			webIDs, address, pin.Address = map[string]string{web: webID}, catalog.AddressValues(chosen, at), at.Origin()
		}
	}
	pin.Held, pin.SignupsOpen = heldAtInstall(entry, from.converted), m.GetSignupsOpen()
	shared, sharedOn, err := h.sharedEdits(ctx, needed, filled)
	if err != nil {
		return nil, err
	}
	pinNotes = append(pinNotes, shareNotes(needed)...)
	users, err := h.userEdits(ctx, "", needed)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if owner := ownerEdit(chosen, ask, filled); owner != nil {
		users = append(users, owner)
	}
	if routeEdit != nil {
		users = append(users, routeEdit)
	}
	servers := m.GetServers()
	if len(servers) == 0 {
		// An app that shares a server goes where it is.
		servers = sharedOn
	}
	// A database the install makes beside an app placed on several servers runs on
	// one of them (ADR 0134).
	placed, placedNotes, err := h.newNeedsOn(ctx, entry, needed, m.GetNeedServers(), servers)
	if err != nil {
		return nil, err
	}
	pinNotes = append(pinNotes, placedNotes...)
	project := cmp.Or(m.GetProject(), free.project)
	if err := (scope.ProjectType{}).CheckName(project); err != nil {
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, err, "invalid")
	}
	// Each database it runs is backed up daily from the start, to storage off the
	// server where there's some (#793).
	offsite, err := h.firstDestination(ctx)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	words := changesummary.New(changesummary.InstallApp, map[string]string{
		"app": entry.GetName(), "version": entry.GetVersion(), "project": project,
	})
	change, err := h.imports.PlanInstall(ctx, composeapi.Install{
		Project:        project,
		Summary:        changesummary.English(words),
		SummaryMessage: words,
		Name:           entry.GetName(),
		File:           []byte(chosen.GetCompose()),
		Variables:      filled.Variables,
		Secrets:        filled.Secrets,
		Stands:         filled.Stands(),
		Servers:        servers,
		Placed:         placed,
		FirstSteps:     catalog.FirstWords(entry, choice),
		Pin:            pin,
		Limits:         limitsOf(m),
		Notes:          slices.Concat(pinNotes, reachNotes(needed.Reaches, project)),
		Needs:          composeapi.Needs{Variables: filled.Linked, Stands: filled.LinkStands, Links: needed.Links, Extra: slices.Concat(shared.Extra, users, written), Joins: shared.Joins},
		Reaches:        needed.Reaches,
		// What the entry declares public, which a person approves (ADR 0101).
		Public: catalog.PublicPorts(chosen, filled.Variables),
		// Where it runs, which each of its services takes (ADR 0102).
		Architectures: entry.GetArchitectures(),
		IDs:           webIDs,
		Address:       address,
		// Its sign-ups closed, where its owner is made (ADR 0105).
		Env: closedSignups(chosen, ask, m.GetSignupsOpen()),
		// The DNS provider that publishes the route it asked for serves its project too (#792).
		Serves: routeServes(m.GetRoute()),
		// Each database it runs is backed up daily from the start (#793).
		BackUpDaily:       true,
		BackupDestination: offsite,
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.InstallCatalogEntryResponse{Change: change}), nil
}

// firstDestination is the storage a new database's daily backups go to as well: the
// first backup destination by name, or none, which keeps them on the server (#793).
func (h *Handler) firstDestination(ctx context.Context) (string, error) {
	var names []string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		stored, err := tx.ListKind(ctx, string(backuppolicy.DestinationKind))
		for i := range stored {
			if stored[i].Spec != nil {
				names = append(names, stored[i].Name)
			}
		}
		return err
	})
	if err != nil || len(names) == 0 {
		return "", err
	}
	return slices.Min(names), nil
}

// limitsOf is what an install sets for each service, by its name.
func limitsOf(m *dockwellv1.InstallCatalogEntryRequest) map[string]composeapi.Limits {
	out := map[string]composeapi.Limits{}
	for name, memory := range m.GetMemory() {
		l := out[name]
		l.Memory = memory
		out[name] = l
	}
	for name, cpus := range m.GetCpus() {
		l := out[name]
		l.CPUs = cpus
		out[name] = l
	}
	for name, restart := range m.GetRestart() {
		l := out[name]
		l.Restart = restart
		out[name] = l
	}
	return out
}

// ListCatalogInstalls says what's installed, and what each can move to.
func (h *Handler) ListCatalogInstalls(ctx context.Context, _ *connect.Request[dockwellv1.ListCatalogInstallsRequest]) (*connect.Response[dockwellv1.ListCatalogInstallsResponse], error) {
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	var installs []*dockwellv1.CatalogInstall
	err = h.db.View(ctx, func(tx *store.Tx) (err error) {
		if installs, err = h.installs(ctx, tx, s); err != nil {
			return err
		}
		for _, install := range installs {
			if hasRepairablePin(install.GetPin()) {
				if err := setPinRepairNotice(ctx, tx, install); err != nil {
					return err
				}
			}
			if entry, _, ok := s.entryFor(install.GetPin()); ok {
				if err := h.addressState(ctx, tx, install, entry); err != nil {
					return err
				}
			}
		}
		return nil
	})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	return connect.NewResponse(&dockwellv1.ListCatalogInstallsResponse{Installs: installs}), nil
}

// InstallUpgrade is what one catalog install can move to.
type InstallUpgrade struct {
	// FromVersion is the app's version it runs, and Release its entry's release.
	FromVersion string
	Release     uint32
	// ToVersion and ToRelease are its entry's newer release, empty and 0 when
	// it's up to date or its catalog no longer has its entry.
	ToVersion string
	ToRelease uint32
	// Since is when the install's source moved to that release, from which an
	// automatic update waits 3 days to take it (ADR 0080). Zero with none.
	Since time.Time
	// WithdrawnTo is the lower version its catalog moved to, below the one it runs,
	// empty unless (ADR 0080).
	WithdrawnTo string
	// AppSource is the app's source repository, as its entry says, for its
	// release notes.
	AppSource string
	// Unavailable says why the newer release can't be planned where the install
	// runs, as one that drops the architecture of a server it's on; empty when it
	// can (#771).
	Unavailable string
}

// InstallUpgrades says, of each catalog install, by project ID, what it can
// move to, as ListCatalogInstalls does, for knowing an app's updates (ADR 0079).
func (h *Handler) InstallUpgrades(ctx context.Context) (map[string]InstallUpgrade, error) {
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]InstallUpgrade{}
	// Each source's release of each entry an install can move to, by "<source>/<entry>".
	wanted, keys := map[string]asked{}, map[string]string{}
	err = h.db.View(ctx, func(tx *store.Tx) error {
		installs, err := h.installs(ctx, tx, s)
		if err != nil {
			return err
		}
		for _, in := range installs {
			u := InstallUpgrade{
				FromVersion: in.GetPin().GetVersion(), Release: in.GetPin().GetRelease(), ToVersion: in.GetUpgrade().GetVersion(), ToRelease: in.GetUpgrade().GetRelease(),
				WithdrawnTo: in.GetWithdrawn().GetVersion(),
			}
			if entry, _, known := s.entryFor(in.GetPin()); known {
				u.AppSource = entry.GetAppSource()
				if u.ToRelease > 0 {
					if u.Unavailable, err = runsWhereItIs(ctx, tx, in.GetEnvironmentId(), entry, in.GetPin()); err != nil {
						return err
					}
				}
			}
			if u.ToRelease > 0 {
				key := in.GetPin().GetCatalog() + "/" + in.GetPin().GetEntry()
				wanted[key] = asked{source: in.GetPin().GetCatalog(), entry: in.GetPin().GetEntry(), release: u.ToRelease}
				keys[in.GetProjectId()] = key
			}
			out[in.GetProjectId()] = u
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	since := h.heldSince(ctx, wanted, h.sources.now())
	for project, key := range keys {
		u := out[project]
		u.Since = since[key]
		out[project] = u
	}
	return out, nil
}

// installs reads each project's pin, by project, and leaves out a project whose
// services have all gone, which isn't installed any more, though it stays. An
// install's entry is the catalog's only where it comes from the catalog the install
// came from: an entry of its ID from elsewhere is another catalog's app, with no
// upgrade for it.
func (h *Handler) installs(ctx context.Context, tx *store.Tx, s sourced) ([]*dockwellv1.CatalogInstall, error) {
	tree, err := scope.Load(ctx, tx)
	if err != nil {
		return nil, err
	}
	var out []*dockwellv1.CatalogInstall
	for _, p := range tree.Projects {
		pin, err := h.pinOf(ctx, tx, tree, p)
		if err != nil {
			return nil, err
		}
		if pin == nil {
			continue
		}
		install := &dockwellv1.CatalogInstall{ProjectId: p.ID, Project: p.Name, Pin: pin}
		entry, _, known := s.entryFor(pin)
		if known {
			install.Companions = catalog.Resolve(entry, pin)
			install.Name, install.FirstSteps = entry.GetName(), catalog.FirstWords(entry, install.GetCompanions())
			if catalog.Upgrades(entry, pin) && len(pin.GetFile()) > 0 {
				install.Upgrade = &dockwellv1.CatalogUpgrade{Version: entry.GetVersion(), Release: entry.GetRelease()}
			}
			// Its catalog withdrew the version it runs: it stays, saying so (ADR 0080).
			if catalog.MovesDown(entry, pin) {
				install.Withdrawn = &dockwellv1.CatalogWithdrawal{Version: entry.GetVersion(), Release: entry.GetRelease()}
			}
		}
		for _, env := range p.Environments {
			list, err := tx.ListResources(ctx, env.ID, string(service.Kind))
			if err != nil {
				return nil, err
			}
			for i := range list {
				install.EnvironmentId = cmp.Or(install.EnvironmentId, env.ID)
				install.WebServiceId = cmp.Or(install.WebServiceId, list[i].ID)
				if known && list[i].Name == entry.GetWeb().GetService() {
					install.WebServiceId = list[i].ID
				}
			}
		}
		if install.GetEnvironmentId() != "" {
			// Its owner, where Dockwell makes it, and whether it's held (ADR 0105).
			owner, err := h.ownerIn(ctx, tx, install.GetEnvironmentId())
			if err != nil {
				return nil, err
			}
			install.Owner = ownerProto(owner)
			if o := install.GetOwner(); o.GetState() == dockwellv1.CatalogOwnerState_CATALOG_OWNER_STATE_FAILED && h.owners != nil {
				o.SetUp = h.owners.SetUp(install.GetEnvironmentId())
			}
			if h.holds != nil {
				if install.Held, err = h.holds.Held(ctx, tx, install.GetEnvironmentId()); err != nil {
					return nil, err
				}
			} else {
				install.Held = pin.GetHeld() || owner != nil && !store.OwnerFinal(owner.state.State)
			}
			out = append(out, install)
		}
	}
	slices.SortFunc(out, func(a, b *dockwellv1.CatalogInstall) int { return cmp.Compare(a.GetProject(), b.GetProject()) })
	return out, nil
}

// UpgradeCatalogInstall plans an install's newest release.
func (h *Handler) UpgradeCatalogInstall(ctx context.Context, req *connect.Request[dockwellv1.UpgradeCatalogInstallRequest]) (*connect.Response[dockwellv1.UpgradeCatalogInstallResponse], error) {
	change, err := h.upgrade(ctx, req.Msg, "", false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.UpgradeCatalogInstallResponse{Change: change}), nil
}

// IsInstall says a project, by its ID, is an install from the catalog, for an update
// of one of its services, which upgrades the install (ADR 0080).
func (h *Handler) IsInstall(ctx context.Context, project string) (bool, error) {
	s, err := h.catalog(ctx)
	if err != nil {
		return false, err
	}
	var is bool
	err = h.db.View(ctx, func(tx *store.Tx) error {
		all, err := h.installs(ctx, tx, s)
		is = slices.ContainsFunc(all, func(in *dockwellv1.CatalogInstall) bool { return in.GetProjectId() == project })
		return err
	})
	if err != nil {
		return false, h.internal(ctx, err)
	}
	return is, nil
}

// UpgradeInstall plans upgrading the install a project is, by its ID, as
// UpgradeCatalogInstall does, for an update of one of its services (ADR 0080).
// Empty summary says what it upgrades. rebuild takes only the new build of each
// image it runs by a tag that moves, at the release it runs (ADR 0085).
func (h *Handler) UpgradeInstall(ctx context.Context, project string, skipBackup bool, summary string, rebuild bool) (*dockwellv1.Change, error) {
	return h.upgrade(ctx, &dockwellv1.UpgradeCatalogInstallRequest{Id: project, SkipBackup: skipBackup}, summary, rebuild)
}

// upgrade plans an install's upgrade, with summary for the timeline, or what it
// upgrades, from and to, where that's empty. rebuildOnly takes a new build alone.
func (h *Handler) upgrade(ctx context.Context, m *dockwellv1.UpgradeCatalogInstallRequest, summary string, rebuildOnly bool) (*dockwellv1.Change, error) {
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	found, err := h.find(ctx, s, m.GetId())
	if err != nil {
		return nil, err
	}
	install := found.install
	pin := install.GetPin()
	entry, from, ok := s.entryFor(pin)
	// A tag that moves, such as latest, names no version, so a new build of it is the
	// only way such an app moves on: with no newer release, it's what an upgrade takes
	// (ADR 0085).
	newer := ok && catalog.Upgrades(entry, pin)
	moving := catalog.MovingImages(entry.GetCompose())
	rebuild := ok && !newer && len(moving) > 0 && catalog.Unpin(string(pin.GetFile())) == catalog.Unpin(entry.GetCompose())
	switch {
	case !ok && s.origins[pin.GetEntry()] != (origin{}):
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s came from %s, which has no %s now, so it stays on %s. The %s in the catalog is %s's, another app: install it under another name to move to it", install.GetProject(), originOf(pin).words(), pin.GetEntry(), pin.GetVersion(), pin.GetEntry(), s.origins[pin.GetEntry()].words()), "not_in_catalog")
	case !ok:
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s came from %s, which has no %s now, so it stays on %s", install.GetProject(), originOf(pin).words(), pin.GetEntry(), pin.GetVersion()), "not_in_catalog")
	case catalog.MovesDown(entry, pin) && rebuildOnly:
		// Its new builds would build the lower version's entry (the release-wait review, L1).
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s runs %s %s, which its catalog withdrew, so it takes no new build alone until the catalog has a release of %s or later", install.GetProject(), entry.GetName(), pin.GetVersion(), pin.GetVersion()), "moves_down")
	case catalog.MovesDown(entry, pin):
		// A catalog withdraws a bad version by pinning the one before. An install on the
		// bad version keeps it: its data may be in a format the version before can't
		// read. A new install takes the release (ADR 0080).
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s runs %s %s, and its catalog now has %s, a lower version its data may not work with. It stays on %s until the catalog has a release of %s or later. To run %s, install it again under another name", install.GetProject(), entry.GetName(), pin.GetVersion(), entry.GetVersion(), pin.GetVersion(), pin.GetVersion(), entry.GetVersion()), "moves_down")
	case !newer && !rebuild:
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s is up to date, on %s %s", install.GetProject(), entry.GetName(), pin.GetVersion()), "up_to_date")
	case len(pin.GetFile()) == 0:
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s was installed before Dockwell kept what its entry's file gave, so an upgrade can't tell that from what you changed, and it stays on %s. To move on, install the new version under another name and bring its data across", install.GetProject(), pin.GetVersion()), "no_record")
	case rebuildOnly && newer:
		// A new build was offered at the release it runs, and its catalog has moved
		// on since: taking the build mustn't take the release, which a person may
		// have skipped, so the release stays an update of its own.
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s's catalog has moved on to %s %s, release %d, so a new build alone would leave that out. Take the release as its own update, which brings the newest builds too", install.GetProject(), entry.GetName(), entry.GetVersion(), entry.GetRelease()), "newer_release")
	case rebuildOnly && !rebuild:
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s runs no image by a tag that moves at release %d, so it has no new build to take alone", install.GetProject(), pin.GetRelease()), "no_rebuild")
	}
	// A release that can't be planned where the install runs is refused in the words
	// the list of updates gives it, from the same function, so the two can't disagree
	// (#771's review, H1).
	if newer {
		var why string
		if err := h.db.View(ctx, func(tx *store.Tx) (err error) {
			why, err = runsWhereItIs(ctx, tx, install.GetEnvironmentId(), entry, pin)
			return err
		}); err != nil {
			return nil, h.internal(ctx, err)
		}
		if why != "" {
			if !installAdmin(ctx) {
				why = catalog.UnfitBrief(why)
			}
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s, so %s stays on %s", why, install.GetProject(), pin.GetVersion()), "release_unavailable")
		}
	}
	// An automatic update takes a release only once its source has held it for
	// ReleaseWait: checked here, on the release this plans, as the source may have
	// moved since the update was found (ADR 0080; the release-wait review, H1). A
	// later look in the window may take it, so it's Unavailable, not refused.
	// Nor a move to another numbering, which can't say whether it's newer or lower,
	// and a person takes (the release-wait re-check, N2).
	if newer && changes.IsDockwell(ctx) && registry.Renumbered(pin.GetVersion(), entry.GetVersion()) {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s moves from %s to %s, another numbering, which can't say whether it's newer, so an automatic update leaves it for you. Read its notes, then upgrade it on its page", install.GetProject(), pin.GetVersion(), entry.GetVersion()), "renumbered")
	}
	if newer && !rebuildOnly && changes.IsDockwell(ctx) {
		now := h.sources.now()
		if at, ok := changes.DockwellAt(ctx); ok {
			now = at
		}
		key := pin.GetCatalog() + "/" + pin.GetEntry()
		since := h.heldSince(ctx, map[string]asked{key: {source: pin.GetCatalog(), entry: pin.GetEntry(), release: entry.GetRelease()}}, now)[key]
		if until := since.Add(ReleaseWait); now.Before(until) {
			return nil, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf("%s's catalog moved to release %d of %s on %s, so an automatic update waits until %s to take it", install.GetProject(), entry.GetRelease(), entry.GetName(), since.UTC().Format(time.RFC3339), until.UTC().Format(time.RFC3339)), ReasonReleaseWaits)
		}
	}
	// An image whose tag the release keeps stays at the build the install runs, and
	// one it moves is pinned to the build its new tag points at now. A tag that moves
	// by itself is read again, for the build it points at now.
	had := catalog.PinnedDigests(string(pin.GetFile()))
	for _, image := range moving {
		delete(had, image)
	}
	entry, pinNotes, err := h.pinImages(ctx, entry, h.serverOf(ctx, install.GetEnvironmentId()), had)
	if err != nil {
		return nil, err
	}
	if rebuild {
		if maps.Equal(catalog.PinnedDigests(entry.GetCompose()), catalog.PinnedDigests(string(pin.GetFile()))) {
			return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s is up to date, on the newest build of %s", install.GetProject(), strings.Join(moving, " and ")), "up_to_date")
		}
		summary = cmp.Or(summary, fmt.Sprintf("Update %s to the newest build of %s", install.GetProject(), strings.Join(moving, " and ")))
	}
	// Its needs stay met as they are, and one the release adds takes its first way.
	server := h.serverOf(ctx, install.GetEnvironmentId())
	// A link from before keeps the prefix its app's own setting says (#772's last
	// check, C1).
	pinned, keptNotes, err := h.prefixesKept(ctx, install.GetEnvironmentId(), install.GetProject(), entry, pin.GetNeeds())
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// What a person typed for what the release now takes as a need stays theirs.
	pinned, typedKinds, typedNotes, err := h.typedOwn(ctx, install.GetEnvironmentId(), install.GetProject(), entry, pinned, pin)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	keptNotes = append(keptNotes, typedNotes...)
	needed, needNotes, err := h.meetNeeds(ctx, s, entry, m.GetValues(), nil, pinned, nil, install.GetProject(), server, found.running())
	if err != nil {
		return nil, err
	}
	keepKinds(needed, typedKinds)
	if err := h.keepSenders(ctx, install.GetEnvironmentId(), needed); err != nil {
		return nil, h.internal(ctx, err)
	}
	pinNotes = append(pinNotes, keptNotes...)
	pinNotes = append(pinNotes, needNotes...)
	pinNotes = append(pinNotes, restartsForNeeds(entry, pin, needed)...)
	free, err := h.whatsFree(ctx, needed.Entry, "")
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// The companions it runs stay as they are, and one the release adds is as its entry says.
	choice := catalog.Resolve(needed.Entry, pin)
	chosen, err := catalog.Choose(needed.Entry, choice)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// A made owner's password that a person forgot stays forgotten: an upgrade never
	// generates one the app never had (the review's L1).
	held := found.held
	if pw := chosen.GetOwner().GetPasswordInput(); pw != "" && !held[pw] {
		made, err := h.ownerMade(ctx, install.GetEnvironmentId())
		if err != nil {
			return nil, h.internal(ctx, err)
		}
		if made {
			held = maps.Clone(held)
			held[pw] = true
		}
	}
	filled, err := catalog.Carry(chosen, pin, m.GetValues(), free.values, held)
	if err == nil {
		err = filled.Link(needed.Plain)
	}
	if err != nil {
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, err, "invalid")
	}
	if err := serverAlone(ctx, chosen, filled.Variables); err != nil {
		return nil, err
	}
	if err := h.keepEdited(ctx, install.GetEnvironmentId(), pin, filled); err != nil {
		return nil, h.internal(ctx, err)
	}
	old, had, err := ranFile(pin, found, needed.InsideKeys)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if err := takenOwn(needed, found, pin); err != nil {
		return nil, err
	}
	oldVariables, oldStands, err := catalog.Given(old)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	oldLinked, err := catalog.StandFor(oldVariables, needed.Plain)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// A written secret a person set to what they chose stays theirs (M1, N2): one
	// whose template isn't the one the install's pin says Dockwell wrote.
	written, kept, err := h.neededEdits(ctx, needed, filled, func(name string) bool { return found.theirs(name, pin) })
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	pinNotes = append(pinNotes, kept...)
	// A password the release names anew keeps its value (#570's check 4, F1).
	renames, err := h.renamedPasswords(ctx, install.GetEnvironmentId(), needed, found, pin)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	same, sameNotes := keptPasswords(renames, found, filled)
	written = append(written, same...)
	pinNotes = append(pinNotes, sameNotes...)
	// What the release no longer writes from a template goes (L5).
	written = append(written, goneInside(had, pin, needed, found)...)
	users, err := h.userEdits(ctx, install.GetEnvironmentId(), needed)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	newPin := pinTo(entry, from, filled, choice)
	newPin.Needs, newPin.Written, newPin.Given = needed.Pinned, needed.Written, givenNames(pin, m.GetValues())
	// What follows the app's address takes the release's values at the address it
	// has now, and keeps a value a person set (ADR 0103).
	address, at, err := h.upgradeAddress(ctx, install.GetEnvironmentId(), chosen, pin)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	newPin.Address = cmp.Or(at.Origin(), pin.GetAddress())
	// A release whose entry no longer makes its owner holds an install whose owner
	// isn't made, as nothing will make it now; the changes hook keeps every other
	// write's hold (ADR 0105).
	if len(entry.GetOwner().GetSteps()) == 0 {
		if newPin.Held, err = h.ownerUnmade(ctx, install.GetEnvironmentId()); err != nil {
			return nil, h.internal(ctx, err)
		}
	}
	// A port the release declares public that isn't yet is a person's to approve,
	// and one that answered on every address and doesn't now says so (ADR 0101).
	asked := newlyPublic(catalog.PublicPorts(chosen, filled.Variables), ranOnEveryAddress(chosen, old, oldVariables))
	pinNotes = append(pinNotes, found.movedAlone(chosen, filled.Variables, old, oldVariables)...)
	// Where the release runs, which each of its services takes, so a release that
	// drops the architecture of a server the install is on can't be planned there
	// (ADR 0102).
	runs := slices.Clone(entry.GetArchitectures())
	if runs == nil {
		runs = []string{}
	}
	// What the release's owner takes out once made, as Vaultwarden's ADMIN_TOKEN,
	// stays out of an install whose owner Dockwell won't make: one from before its
	// entry made owners, which a person made on their own, or one made already. Else
	// an upgrade would turn on what's only there to make the owner (ADR 0105).
	file := chosen.GetCompose()
	if o := chosen.GetOwner(); len(o.GetUnsetWhenMade()) > 0 {
		none, err := h.ownerNoneOrMade(ctx, install.GetEnvironmentId())
		if err != nil {
			return nil, h.internal(ctx, err)
		}
		if none {
			if file, err = catalog.WithoutEnv(file, o.GetService(), o.GetUnsetWhenMade()); err != nil {
				return nil, h.internal(ctx, err)
			}
		}
	}
	var words *dockwellv1.ChangeSummary
	if summary == "" {
		summary, words = upgradeSummary(install.GetProject(), pin, entry)
	}
	return h.imports.PlanUpgrade(ctx, composeapi.Upgrade{
		SummaryMessage: words,
		Architectures:  &runs,
		Project:        install.GetProjectId(),
		Environment:    install.GetEnvironmentId(),
		Summary:        summary,
		FromRelease:    pin.GetVersion(),
		Release:        entry.GetVersion(),

		FromCatalogRelease: pin.GetRelease(),
		CatalogRelease:     entry.GetRelease(),
		Name:               found.display,
		File:               []byte(file),
		Variables:          filled.Variables,
		Secrets:            filled.Secrets,
		Stands:             filled.Stands(),
		Pin:                newPin,
		SkipBackup:         m.GetSkipBackup(),

		Old:          old.GetFile(),
		OldVariables: oldVariables,
		OldStands:    oldStands,
		Notes:        pinNotes,
		Needs:        composeapi.Needs{Variables: filled.Linked, Stands: filled.LinkStands, OldStands: oldLinked, Links: needed.Links, Extra: slices.Concat(users, written), Joins: linkJoins(needed)},
		Public:       asked,
		Address:      address,
	})
}

// upgradeSummary says what upgrading an install does: from one version of its app to
// another, or, for a release that keeps the version, to the entry's next release of
// the same version, never a step from a version to itself.
func upgradeSummary(project string, pin *resourcev1.CatalogPin, entry *catalogv1.Entry) (string, *dockwellv1.ChangeSummary) {
	version, from := entry.GetVersion(), pin.GetVersion()
	words := changesummary.New(changesummary.UpgradeCatalogVersion, map[string]string{"project": project, "from": from, "version": version})
	if from == version {
		words = changesummary.New(changesummary.UpgradeCatalogRelease, map[string]string{
			"project": project, "release": strconv.FormatUint(uint64(entry.GetRelease()), 10), "app": entry.GetName(), "version": version,
		})
	}
	return changesummary.English(words), words
}

// SetCatalogCompanion plans adding one of an install's companions, or taking it away,
// at the release it's on: a merge of its file as it runs now and as it would, as an
// upgrade is, with the pin's choice in the same change.
func (h *Handler) SetCatalogCompanion(ctx context.Context, req *connect.Request[dockwellv1.SetCatalogCompanionRequest]) (*connect.Response[dockwellv1.SetCatalogCompanionResponse], error) {
	m := req.Msg
	s, err := h.catalog(ctx)
	if err != nil {
		return nil, err
	}
	found, err := h.find(ctx, s, m.GetId())
	if err != nil {
		return nil, err
	}
	install := found.install
	pin := install.GetPin()
	entry, _, ok := s.entryFor(pin)
	if !ok {
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s came from %s, which has no %s now, so its companions stay as they are", install.GetProject(), originOf(pin).words(), pin.GetEntry()), "not_in_catalog")
	}
	companion, ok := catalog.Companion(entry, m.GetService())
	switch {
	case !ok:
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, fmt.Errorf("%s has no companion %s. %s", entry.GetName(), m.GetService(), catalog.CompanionList(entry)), "invalid")
	case len(pin.GetFile()) == 0:
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s was installed before Dockwell kept what its entry's file gave, so its companions stay as they are", install.GetProject()), "no_record")
	case !catalog.Runs(string(pin.GetFile()), m.GetService()):
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s runs %s %s, which has no %s. Upgrade it first", install.GetProject(), entry.GetName(), pin.GetVersion(), companion.GetLabel()), "upgrade_first")
	}
	choice := catalog.Resolve(entry, pin)
	if choice[m.GetService()] == m.GetOn() {
		state := "off"
		if m.GetOn() {
			state = "on"
		}
		return nil, authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s is %s already in %s", companion.GetLabel(), state, install.GetProject()), "unchanged")
	}
	values := maps.Clone(pin.GetValues())
	if values == nil {
		values = map[string]string{}
	}
	for _, in := range companion.GetInputs() {
		delete(values, in)
	}
	if m.GetOn() {
		free, err := h.whatsFree(ctx, entry, "")
		if err != nil {
			return nil, h.internal(ctx, err)
		}
		given, err := catalog.CompanionValues(entry, companion, m.GetValues(), free.values)
		if err != nil {
			return nil, authapi.ReasonError(connect.CodeInvalidArgument, err, "invalid")
		}
		maps.Copy(values, given)
	} else if len(m.GetValues()) > 0 {
		return nil, authapi.ReasonError(connect.CodeInvalidArgument, fmt.Errorf("removing %s takes no values. Leave them out", companion.GetLabel()), "invalid")
	}
	next := maps.Clone(choice)
	next[m.GetService()] = m.GetOn()
	old, _, err := ranFile(pin, found, nil)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	met, err := catalog.MetFile(string(pin.GetFile()), pin.GetNeeds())
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	file, err := catalog.Without(met, catalog.Off(next))
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	// The release it runs, with each value that holds a secret inside named as the
	// install has it, on both sides (#570's review, H2).
	if file, _, err = found.inside(file, pin, nil); err != nil {
		return nil, h.internal(ctx, err)
	}
	// Each port on the server alone, but those the entry declares public, as an
	// install's are (ADR 0101).
	ran := proto.CloneOf(entry)
	ran.Compose = file
	if ran, err = catalog.Loopback(ran); err != nil {
		return nil, h.internal(ctx, err)
	}
	file = ran.GetCompose()
	newPin := proto.CloneOf(pin)
	newPin.Values, newPin.Companions, newPin.Given = values, next, givenNames(pin, m.GetValues())
	oldVariables, oldStands, err := catalog.Given(old)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	variables, stands, err := catalog.Given(&resourcev1.CatalogPin{File: []byte(file), Values: values})
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	if err := serverAlone(ctx, ran, variables); err != nil {
		return nil, err
	}
	// A port an install from before answered on every address moves to the server
	// alone with it, as at an upgrade, which says so (#752's review, M1).
	moved := found.movedAlone(ran, variables, old, oldVariables)
	// What its needs set is used by reference on both sides, and stays as it is, by the
	// names the install ran, whatever the release in the catalog now names.
	plain := catalog.PinnedPlain(pin.GetNeeds(), entry)
	oldLinked, err := catalog.StandFor(oldVariables, plain)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	linked, err := catalog.StandFor(variables, plain)
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	kind := changesummary.AddCatalogCompanion
	if !m.GetOn() {
		kind = changesummary.RemoveCatalogCompanion
	}
	words := changesummary.New(kind, map[string]string{"app": companion.GetLabel(), "project": install.GetProject()})
	change, err := h.imports.PlanUpgrade(ctx, composeapi.Upgrade{
		Project:        install.GetProjectId(),
		Environment:    install.GetEnvironmentId(),
		Summary:        changesummary.English(words),
		SummaryMessage: words,
		Name:           found.display,
		File:           []byte(file),
		Variables:      variables,
		Stands:         stands,
		Pin:            newPin,
		Companion:      true,

		Old:          old.GetFile(),
		OldVariables: oldVariables,
		OldStands:    oldStands,
		Needs:        composeapi.Needs{Stands: linked, OldStands: oldLinked, Joins: pinJoins(entry, pin)},
		Notes:        moved,
		Public:       newlyPublic(catalog.PublicPorts(ran, variables), ranOnEveryAddress(ran, old, oldVariables)),
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.SetCatalogCompanionResponse{Change: change}), nil
}

// serverOf is the server an environment's services run on, by ID: the first service's
// first, or "" for the only server when it can't tell.
func (h *Handler) serverOf(ctx context.Context, env string) string {
	var out string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		list, err := tx.ListResources(ctx, env, string(service.Kind))
		if err != nil {
			return err
		}
		for i := range list {
			servers, err := tx.Placement(ctx, list[i].ID, list[i].Revision)
			if err == nil && len(servers) > 0 {
				out = servers[0]
				return nil
			}
		}
		return nil
	})
	return out
}

// ranFile is the pin as what runs now read it: its file without the companions it
// left out, with the values it kept.
//
// A value with a secret inside it names its own secret whole, as the install wrote
// it, so a person's edit of it reads as theirs (#570's review, H2): by the secret what
// runs uses for it, or else as the release now names it (named, by InsideKey), or as
// an install would.
//
// It returns, too, the name each such value had, by catalog.InsideKey.
func ranFile(pin *resourcev1.CatalogPin, f found, named map[string]string) (*resourcev1.CatalogPin, map[string]string, error) {
	met, err := catalog.MetFile(string(pin.GetFile()), pin.GetNeeds())
	if err != nil {
		return nil, nil, err
	}
	file, err := catalog.Without(met, catalog.Off(pin.GetCompanions()))
	if err != nil {
		return nil, nil, err
	}
	file, had, err := f.inside(file, pin, named)
	if err != nil {
		return nil, nil, err
	}
	return &resourcev1.CatalogPin{File: []byte(file), Values: pin.GetValues()}, had, nil
}

// goneInside are the secrets an install's release wrote from a template for a value
// with a secret inside, by had, that the new release no longer
// makes, as deletions (#570's review, L5). It keeps one that holds what a person gave
// it, one a service uses elsewhere or another secret reads, as a person may have made
// that, and one of a name the new release has again, as an input or a need's URL: a
// deletion of any of them would hold the upgrade up, or take what the release now
// writes (#570's recheck, N5).
func goneInside(had map[string]string, pin *resourcev1.CatalogPin, needed *catalog.Needed, f found) []*dockwellv1.Edit {
	at := map[string]bool{}
	for key, name := range had {
		at[name+"\x00"+key] = true
	}
	again := map[string]bool{}
	for _, in := range needed.Entry.GetInputs() {
		again[in.GetName()] = true
	}
	for name := range needed.Written {
		again[name] = true
	}
	var out []*dockwellv1.Edit
	for _, name := range slices.Compact(slices.Sorted(maps.Values(had))) {
		if needed.Inside[name] || again[name] || f.read[name] || !f.held[name] || f.theirs(name, pin) {
			continue
		}
		used := false
		for service, refs := range f.refs {
			for key, ref := range refs {
				if ref == name && !at[name+"\x00"+catalog.InsideKey(service, key)] {
					used = true
				}
			}
		}
		if !used {
			out = append(out, &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(variable.SecretKind), Name: name}, Delete: true})
		}
	}
	return out
}

// takenOwn refuses an upgrade whose release takes the secret a value with a secret
// inside runs by, for an input or a need's URL of another service, where the secret
// holds what a person gave it: the value would move to a new secret, written as the
// release writes it, and the other service would read the person's value as its own
// (#570's check 2, M1). One Dockwell wrote takes the new name, as it is.
func takenOwn(needed *catalog.Needed, f found, pin *resourcev1.CatalogPin) error {
	for _, key := range slices.Sorted(maps.Keys(needed.Taken)) {
		name := needed.Taken[key]
		if !f.theirs(name, pin) {
			continue
		}
		on, value, _ := strings.Cut(key, "/")
		as := "an input of its own"
		if _, ok := needed.Written[name]; ok {
			as = "a need's URL of its own"
		}
		users := catalog.UsedBy(needed.Entry.GetCompose(), name)
		by := slices.DeleteFunc(slices.Clone(users), func(s string) bool { return s == on })
		// The release may give the name to the same service, for another variable
		// (#570's check 3, N2).
		to, reads := "another service", "another service would read your value"
		switch {
		case len(by) > 0:
			to = strings.Join(by, " and ")
			reads = to + " would read your value"
		case slices.Contains(users, on):
			to, as = on, as+" too"
			reads = on + " would read your value in another variable"
		}
		return authapi.ReasonError(connect.CodeFailedPrecondition, fmt.Errorf("%s's %s holds a value you set in %s, which this release gives %s as %s, so %s. Have %s's %s use a secret of another name that holds your value, and delete %s, then upgrade", on, value, name, to, as, reads, on, value, name), "taken_own")
	}
	return nil
}

// found is an install, as an upgrade or a change to its companions needs it.
type found struct {
	install *dockwellv1.CatalogInstall
	// display is how its project shows.
	display string
	// held are the secrets it has, by name.
	held map[string]bool
	// refs are the secret each of its services uses for a variable, by the service's
	// name and then the variable's.
	refs map[string]map[string]string
	// from are the templates its secrets are written from, by name. One that holds a
	// value of its own, or reads another's, has none.
	from map[string]*resourcev1.ValueTemplate
	// read are the secrets its secrets' templates and references read, by name.
	read map[string]bool
	// spec are its secrets as they're held, by name, values and all, for a password
	// a release names anew to keep (keptPasswords). Nothing else reads them.
	spec map[string]*resourcev1.Secret
	// ports are what each of its services publishes now, by the service's name.
	ports map[string][]*resourcev1.PortMapping
}

// theirs says a secret of the install holds what a person gave it, not what
// Dockwell writes: a value of its own, a reference, or a template other than the one
// the install's pin says Dockwell wrote it from, as Connect a database or the API
// writes one to point the app elsewhere (#570's recheck, N2). It's judged by that
// record, not by a template made again, as a release may change a need's URL, as
// when it renames its password, and Dockwell how it makes one (#570's check 2, H1
// and L1). A secret the pin has no template for, as one from an install made before
// pins kept them, is Dockwell's while it has a template, as before.
func (f found) theirs(name string, pin *resourcev1.CatalogPin) bool {
	if !f.held[name] {
		return false
	}
	t := f.from[name]
	if t == nil {
		return true
	}
	wrote := pin.GetWritten()[name]
	return wrote != nil && !proto.Equal(t, wrote)
}

// running are the secrets its services use, by catalog.InsideKey, as catalog.NeedAs
// keeps them.
func (f found) running() map[string]string {
	out := map[string]string{}
	for service, refs := range f.refs {
		for key, name := range refs {
			if f.held[name] {
				out[catalog.InsideKey(service, key)] = name
			}
		}
	}
	return out
}

// inside is a file of the install's release, with each value that holds a secret
// inside named as the install has it, as ranFile says.
func (f found) inside(file string, pin *resourcev1.CatalogPin, named map[string]string) (string, map[string]string, error) {
	taken := maps.Clone(f.held)
	for name := range pin.GetValues() {
		taken[name] = true
	}
	return catalog.InsideFile(file, f.held, func(service, key string) string {
		if s := f.refs[service][key]; s != "" && f.held[s] {
			return s
		}
		if s := named[catalog.InsideKey(service, key)]; s != "" {
			return s
		}
		return catalog.InsideName(service, key, taken)
	})
}

// find reads an install by its project's name or ID, with the secrets it has.
func (h *Handler) find(ctx context.Context, s sourced, id string) (found, error) {
	out := found{held: map[string]bool{}, refs: map[string]map[string]string{}, from: map[string]*resourcev1.ValueTemplate{}, read: map[string]bool{}, spec: map[string]*resourcev1.Secret{}, ports: map[string][]*resourcev1.PortMapping{}}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		all, err := h.installs(ctx, tx, s)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(all, func(in *dockwellv1.CatalogInstall) bool {
			return in.GetProject() == id || in.GetProjectId() == id
		})
		if i < 0 {
			return nil
		}
		out.install = all[i]
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		for _, p := range tree.Projects {
			if p.ID == out.install.GetProjectId() {
				out.display = p.DisplayName
			}
		}
		list, err := tx.ListResources(ctx, out.install.GetEnvironmentId(), string(variable.SecretKind))
		if err != nil {
			return err
		}
		for i := range list {
			r := list[i]
			out.held[r.Name] = true
			decoded, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			s, _ := decoded.(*resourcev1.Secret)
			if s != nil {
				out.spec[r.Name] = s
			}
			if t := s.GetFrom().GetTemplate(); t != nil {
				out.from[r.Name] = t
				for _, n := range t.GetNames() {
					out.read[n.GetName()] = true
				}
			}
			if v := s.GetFrom().GetValue(); v != nil && v.GetEnvironment() == "" {
				out.read[v.GetName()] = true
			}
		}
		services, err := tx.ListResources(ctx, out.install.GetEnvironmentId(), string(service.Kind))
		if err != nil {
			return err
		}
		for i := range services {
			r := services[i]
			decoded, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			if svc, ok := decoded.(*resourcev1.Service); ok {
				out.ports[r.Name] = svc.GetApp().GetPorts()
				if len(svc.GetSecrets()) > 0 {
					out.refs[r.Name] = maps.Clone(svc.GetSecrets())
				}
			}
		}
		return nil
	})
	if err != nil {
		return found{}, h.internal(ctx, err)
	}
	if out.install == nil {
		return found{}, authapi.ReasonError(connect.CodeNotFound, fmt.Errorf("nothing installed from the catalog is called %s. Run dockwell catalog installs to see what is", id), "not_found")
	}
	return out, nil
}

// pinTo is what an install of an entry is pinned to: the entry, and where it came
// from, as the control plane knows it. Its file publishes each port as the install
// runs it, on the server alone but those the entry declares public, so an upgrade
// reads what Dockwell ran, not a person's edit, where the file said no address (ADR
// 0101).
func pinTo(e *catalogv1.Entry, from origin, filled *catalog.Filled, companions map[string]bool) *resourcev1.CatalogPin {
	if ran, err := catalog.Loopback(e); err == nil {
		e = ran
	}
	return &resourcev1.CatalogPin{
		Companions: companions,
		Entry:      e.GetId(),
		Version:    e.GetVersion(),
		Release:    e.GetRelease(),
		Catalog:    from.catalog,
		Repository: from.repository,
		Path:       from.path,
		Commit:     from.commit,
		Values:     filled.Plain,
		File:       []byte(e.GetCompose()),
	}
}

// pinOf reads what a project is pinned to. Nil for one that isn't an install. A
// project's spec is never sealed, as it has nothing sensitive.
func (h *Handler) pinOf(ctx context.Context, tx *store.Tx, tree scope.Tree, project scope.Project) (*resourcev1.CatalogPin, error) {
	r, err := tx.GetResource(ctx, string(scope.ProjectKind), tree.Organization.ID, project.Name)
	if err != nil {
		return nil, err
	}
	spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
	if err != nil {
		return nil, err
	}
	p, _ := spec.(*resourcev1.Project)
	pin := p.GetCatalog()
	if pin == nil {
		return nil, nil
	}
	return pin, followLinks(ctx, tx, tree, project, pin)
}

// followLinks has a need the install shares a server for name where that server is
// now, as the install's link does, where its pin names an environment there's no
// more of: a release before #722 moved the server out of a project being deleted
// and rewrote the link, but not the pin. The link is what the app reaches, so it's
// what the pin should say.
func followLinks(ctx context.Context, tx *store.Tx, tree scope.Tree, project scope.Project, pin *resourcev1.CatalogPin) error {
	for name, n := range pin.GetNeeds() {
		if n.GetEnvironment() == "" || environmentIn(tree, n.GetEnvironment()) {
			continue
		}
		for _, env := range project.Environments {
			r, err := tx.GetResource(ctx, "link", env.ID, name)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			l := &resourcev1.Link{}
			if r.Spec == nil || proto.Unmarshal(r.Spec, l) != nil || l.GetService() == "" {
				continue
			}
			// A link to a server of its own environment names none.
			n.Environment, n.Meets = cmp.Or(l.GetMeetsEnvironment(), env.ID), l.GetService()
			break
		}
	}
	return nil
}

// environmentIn reports an environment, by ID, the tree has.
func environmentIn(tree scope.Tree, id string) bool {
	for _, p := range tree.Projects {
		for _, e := range p.Environments {
			if e.ID == id {
				return true
			}
		}
	}
	return false
}

// free is what an install can take without getting in anything's way.
type free struct {
	project string
	values  map[string]string
	// lent are the ports the servers lend to outgoing connections, which a default
	// port isn't taken from (#688).
	lent lentPorts
}

// lentPorts are the ranges of ports servers lend to outgoing connections as their
// source ports (ServerInventory.ephemeral_ports_low and _high): each server's own,
// or Linux's default where no server has said, as an agent from before says nothing.
type lentPorts []lentRange

type lentRange struct{ low, high uint32 }

// linuxLent is the range Linux lends unless a server is set otherwise.
var linuxLent = lentRange{32768, 60999}

// has says a port is in any of the ranges.
func (l lentPorts) has(port uint32) bool {
	return slices.ContainsFunc(l, func(r lentRange) bool { return port >= r.low && port <= r.high })
}

// of is the range port is in, for saying so.
func (l lentPorts) of(port uint32) lentRange {
	i := slices.IndexFunc(l, func(r lentRange) bool { return port >= r.low && port <= r.high })
	if i < 0 {
		return lentRange{}
	}
	return l[i]
}

// Lent says whether a port is in a range the servers lend to outgoing connections,
// as they last reported, which a port an install takes keeps out of (#688), as a
// restore into a new database's ports do (ADR 0106).
func Lent(ctx context.Context, tx *store.Tx) (func(port uint32) bool, error) {
	l, err := lentOn(ctx, tx)
	if err != nil {
		return nil, err
	}
	return l.has, nil
}

// lentOn reads the ranges the servers said they lend, as they last reported.
func lentOn(ctx context.Context, tx *store.Tx) (lentPorts, error) {
	reports, err := tx.ServerReports(ctx)
	if err != nil {
		return nil, err
	}
	var out lentPorts
	for _, id := range slices.Sorted(maps.Keys(reports)) {
		var inv dockwellv1.ServerInventory
		if proto.Unmarshal(reports[id].Inventory, &inv) != nil || inv.GetEphemeralPortsLow() == 0 {
			continue
		}
		if r := (lentRange{inv.GetEphemeralPortsLow(), inv.GetEphemeralPortsHigh()}); !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	if len(out) == 0 {
		out = lentPorts{linuxLent}
	}
	return out, nil
}

// lentNotes say which port an install takes in place of each default port in a range
// the servers lend to outgoing connections, and why (#688).
func lentNotes(e *catalogv1.Entry, plain map[string]string, lent lentPorts) []revision.Note {
	var out []revision.Note
	for _, in := range e.GetInputs() {
		if in.GetType() != catalogv1.InputType_INPUT_TYPE_PORT {
			continue
		}
		def, err := strconv.ParseUint(in.GetDefaultValue(), 10, 16)
		if err != nil || !lent.has(uint32(def)) || plain[in.GetName()] == "" || plain[in.GetName()] == in.GetDefaultValue() {
			continue
		}
		r := lent.of(uint32(def))
		out = append(out, revision.Note{
			Reason: "ephemeral_port", Names: []string{in.GetDefaultValue(), plain[in.GetName()]}, Named: true,
			Message: fmt.Sprintf("It publishes on %s in place of its default %s, which is in the range the server lends to outgoing connections (%d to %d), where one may hold it as the app starts.",
				plain[in.GetName()], in.GetDefaultValue(), r.low, r.high),
		})
	}
	return out
}

// whatsFree finds a name for an entry's project, from the one asked for or else the
// entry's ID, and ports nothing Dockwell runs has taken, on any server, so a default
// needn't depend on where it lands. What else is on a server only its agent knows, so
// the plan refuses that by name.
func (h *Handler) whatsFree(ctx context.Context, e *catalogv1.Entry, asked string) (free, error) {
	taken := map[uint32]bool{}
	var out free
	err := h.db.View(ctx, func(tx *store.Tx) error {
		tree, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		if out.lent, err = lentOn(ctx, tx); err != nil {
			return err
		}
		for _, p := range tree.Projects {
			for _, env := range p.Environments {
				if err := h.addPorts(ctx, tx, env.ID, taken); err != nil {
					return err
				}
			}
		}
		// A name used before isn't free, as PlanInstall says of it.
		if (scope.ProjectType{}).CheckName(asked) != nil {
			asked = e.GetId()
		}
		stem, n := numbered(asked)
		for out.project = asked; ; n++ {
			_, err := tx.GetResource(ctx, string(scope.ProjectKind), tree.Organization.ID, out.project)
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			out.project = stem + "-" + strconv.Itoa(n)
		}
	})
	out.values = catalog.Suggest(e, taken, out.lent.has)
	return out, err
}

// numbered splits a name that ends in a number, such as mysql-2, into what comes
// before it and the number after, so the next to try is mysql-3. Any other name is a
// stem of its own, whose next is the name with -2.
func numbered(name string) (string, int) {
	if i := strings.LastIndex(name, "-"); i > 0 {
		if n, err := strconv.Atoi(name[i+1:]); err == nil && n >= 1 && name[i+1:] == strconv.Itoa(n) {
			return name[:i], n + 1
		}
	}
	return name, 2
}

func (h *Handler) addPorts(ctx context.Context, tx *store.Tx, env string, taken map[uint32]bool) error {
	list, err := tx.ListResources(ctx, env, string(service.Kind))
	if err != nil {
		return err
	}
	for _, r := range list {
		spec, err := h.keeper.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		s, _ := spec.(*resourcev1.Service)
		for _, p := range s.GetApp().GetPorts() {
			taken[p.GetHostPort()] = true
		}
	}
	return nil
}

// catalog is Dockwell's own catalog, then each source's entries, as ADR 0055 has it.
func (h *Handler) catalog(ctx context.Context) (sourced, error) {
	s, err := h.withSources(ctx, nil)
	if err != nil {
		return sourced{}, h.internal(ctx, err)
	}
	return s, nil
}

func (h *Handler) internal(ctx context.Context, err error) error {
	if errors.Is(err, context.Canceled) {
		return connect.NewError(connect.CodeCanceled, err)
	}
	h.logger.ErrorContext(ctx, "catalog call failed", slog.String("error", err.Error()))
	return connect.NewError(connect.CodeInternal, errors.New("the control plane couldn't complete the request; try again, and check its logs if it keeps failing"))
}

// installRoute is the route an install asks for to its app's web service (#792): its
// domain, how it's reached and what it publishes, as asked, with its service, port
// and name the install's own. A redirect, a port on the server, or a route to an app
// with no web service is refused; everything else is checked as any route edit is,
// in the install's change. It says where the app is reached through it.
func installRoute(entry *catalogv1.Entry, asked *resourcev1.Route, variables map[string]string) (*dockwellv1.Edit, catalog.Address, error) {
	if asked == nil {
		return nil, catalog.Address{}, nil
	}
	web := entry.GetWeb().GetService()
	port := catalog.WebTarget(entry, variables)
	domain := strings.ToLower(strings.TrimSpace(asked.GetDomain()))
	switch {
	case web == "" || port == 0:
		return nil, catalog.Address{}, authapi.Invalid(fmt.Errorf("%s has no web page to send a domain to. Install it without one", entry.GetName()))
	case asked.GetRedirect() != nil:
		return nil, catalog.Address{}, authapi.Invalid(errors.New("an install's route sends its domain to the app, never a redirect. Add a redirect on Domains once it's installed"))
	case asked.GetHostPort() != 0 || asked.GetService() != "" || asked.GetPort() != 0:
		return nil, catalog.Address{}, authapi.Invalid(errors.New("an install's route goes to the app's web page, which the install says. Leave its service, port and port on the server out"))
	case domain == "":
		return nil, catalog.Address{}, authapi.Invalid(errors.New("an install's route needs its domain, such as wiki.example.com"))
	case strings.Trim(asked.GetPath(), "/") != "":
		// The app's address is its domain's, which a path route isn't (ADR 0103, the review's L2).
		return nil, catalog.Address{}, authapi.Invalid(errors.New("an install's route covers its whole domain. Leave its path out, and add a path route on Domains once it's installed"))
	}
	r := proto.CloneOf(asked)
	r.Domain, r.Service, r.Port = domain, web, port
	edit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(route.Kind), Name: routeNameFor(domain)},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Route{Route: r}},
	}
	at := catalog.DomainAddress(domain)
	if r.GetTls() == "off" && r.GetPlainForAnyone() {
		at.Scheme = "http"
	}
	return edit, at, nil
}

// routeNameFor is a route's name for a domain, as the panel names one: its labels
// joined by dashes, starting with a letter, 63 characters at most.
func routeNameFor(domain string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(domain) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	name := strings.TrimLeft(b.String(), "0123456789-")
	if name == "" {
		name = "route-" + strings.Trim(b.String(), "-")
	}
	if len(name) > 63 {
		name = name[:63]
	}
	return strings.TrimRight(name, "-")
}

// routeServes is the DNS provider a route an install asks for publishes through, by
// name, which then serves the project the install makes (#792).
func routeServes(r *resourcev1.Route) []string {
	if p := r.GetPublish().GetProvider(); p != "" {
		return []string{p}
	}
	return nil
}
