// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// The scheduler's part of a plan (ADR 0118): a service with a placement has its
// replicas placed by internal/scheduler as an edit of it is proposed, unless the
// edit names its servers itself; a drain moves each replica off the servers it
// drains the same way. What it decides is frozen in the plan, as any placement is,
// and each server it adds or takes off says why in a "placement" note.

// Live is what the control plane knows of a server now, beside what's stored: its
// agent's connection and its latest sample.
type Live struct {
	Admitting bool
	LastSeen  time.Time
	Connected bool
	// Known says FreeBytes, MemoryFree and CPUFree hold its latest sample: its
	// memory free in bytes, and shares from 0 to 1.
	Known               bool
	FreeBytes           uint64
	MemoryFree, CPUFree float64
}

// SetLive has the scheduler read each server's connection and load from fn, by
// server ID, as the fleet's hub knows them. Without it every server reads as
// connected, with its load unknown.
func (e *Engine) SetLive(fn func() map[string]Live) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.liveServers = fn
}

func (e *Engine) liveNow() map[string]Live {
	e.pmu.Lock()
	fn := e.liveServers
	e.pmu.Unlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// ImageVolumes says where a service keeps data in Docker volumes, for the servers
// it runs on or is about to: from what each of those servers' agents reports its
// containers mount, which an image's VOLUME makes too, with no registry read; else
// from its image's config, read signed in as its project pulls, through those
// servers alone, as a registry login goes nowhere else (ADR 0086). known is false
// where they couldn't say, as when a server's agent doesn't report volumes, or none
// of those servers is connected.
type ImageVolumes func(ctx context.Context, ref resource.Ref, servers []string, image string) (paths []string, known bool)

// SetImageVolumes has the engine read what a service keeps data at with fn, so one
// whose image declares a volume stays where its data is (ADR 0118). Without it, as
// in tests, an image declares none.
func (e *Engine) SetImageVolumes(fn ImageVolumes) {
	e.pmu.Lock()
	defer e.pmu.Unlock()
	e.imageVolumes = fn
	e.volumesRead = map[string]volumesRead{}
}

// volumesRead is a service's volumes as last read, until when it stands.
type volumesRead struct {
	paths []string
	known bool
	until time.Time
}

// How long what was read of a service's volumes stands: long enough to carry a read
// made just outside a transaction into it, as nothing reads the network inside one
// (the review's N14), and short, as a deploy may change what its image declares.
const (
	volumesKnownFor   = 2 * time.Minute
	volumesUnknownFor = 30 * time.Second
)

// volumesKey is what a read of a service's volumes is kept by.
func volumesKey(ref resource.Ref, servers []string, image string) string {
	sorted := slices.Clone(servers)
	slices.Sort(sorted)
	return ref.Scope + "/" + ref.Name + "@" + image + "|" + strings.Join(slices.Compact(sorted), ",")
}

// volumesOf is where ref's service, running image on servers, keeps data, as last
// read, or read now when mayRead, which is never inside a transaction. read says
// whether there was anything to go by.
func (e *Engine) volumesOf(ctx context.Context, ref resource.Ref, servers []string, image string, mayRead bool) (paths []string, known, read bool) {
	key := volumesKey(ref, servers, image)
	e.pmu.Lock()
	fn := e.imageVolumes
	had, ok := e.volumesRead[key]
	e.pmu.Unlock()
	if fn == nil {
		return nil, true, true
	}
	now := e.now()
	if ok && now.Before(had.until) {
		return had.paths, had.known, true
	}
	if !mayRead {
		return nil, false, false
	}
	paths, known = fn(ctx, ref, servers, image)
	had = volumesRead{paths: paths, known: known, until: now.Add(volumesUnknownFor)}
	if known {
		had.until = now.Add(volumesKnownFor)
	}
	e.pmu.Lock()
	e.volumesRead[key] = had
	e.pmu.Unlock()
	return paths, known, true
}

// volumesUnread is a read of a service's volumes that a transaction needed and
// couldn't make: items reads it outside, and plans again (the re-check's N19).
type volumesUnread struct {
	ref     resource.Ref
	servers []string
	image   string
}

func (v *volumesUnread) Error() string {
	return fmt.Sprintf("%s's volumes on %s haven't been read yet", v.ref.Name, strings.Join(v.servers, ", "))
}

// warm reads ahead what Stateful needs of these services, on the servers they run
// on, outside any transaction.
func (e *Engine) warm(ctx context.Context, refs []resource.Ref, specs []*resourcev1.Service, servers [][]string) {
	for i := range refs {
		_, _ = e.stateful(ctx, refs[i], specs[i], servers[i], true)
	}
}

// warmPlaced reads ahead what Stateful needs of the services placed on servers, as a
// drain plans them, in a short transaction of its own, then outside it.
func (e *Engine) warmPlaced(ctx context.Context, servers []string) {
	var refs []resource.Ref
	var specs []*resourcev1.Service
	var on [][]string
	_ = e.db.View(ctx, func(tx *store.Tx) error {
		for _, s := range servers {
			placed, err := tx.ListPlaced(ctx, s)
			if err != nil {
				return err
			}
			for i := range placed {
				if placed[i].Kind != string(serviceKind) {
					continue
				}
				ref := resource.Ref{Kind: serviceKind, Scope: placed[i].Scope, Name: placed[i].Name}
				it, err := e.load(ctx, tx, ref)
				if err != nil {
					return err
				}
				if svc, ok := it.current.(*resourcev1.Service); ok {
					refs, specs, on = append(refs, ref), append(specs, svc), append(on, it.placed)
				}
			}
		}
		return nil
	})
	e.warm(ctx, refs, specs, on)
}

// warmEdits reads ahead what Stateful needs of the services edits name, as stored,
// on the servers each runs on, outside any transaction.
func (e *Engine) warmEdits(ctx context.Context, edits []Edit) {
	e.pmu.Lock()
	reads := e.imageVolumes != nil
	e.pmu.Unlock()
	if len(edits) == 0 || !reads {
		return
	}
	var refs []resource.Ref
	var specs []*resourcev1.Service
	var servers [][]string
	_ = e.db.View(ctx, func(tx *store.Tx) error {
		for i := range edits {
			it, err := e.load(ctx, tx, edits[i].Ref)
			if err != nil {
				return err
			}
			if svc, ok := it.current.(*resourcev1.Service); ok {
				refs, specs, servers = append(refs, edits[i].Ref), append(specs, svc), append(servers, it.placed)
			}
		}
		return nil
	})
	e.warm(ctx, refs, specs, servers)
}

// WarmDrain reads ahead, outside any transaction, what a drain of servers needs to
// know of what runs there, as PlanReboot's drain plans in a transaction of its own.
func (e *Engine) WarmDrain(ctx context.Context, servers []string) { e.warmPlaced(ctx, servers) }

// holdPlacement keeps a service's placement where an edit leaves it out: a deploy,
// or an edit of the whole spec from a form that doesn't show it, scales nothing.
func holdPlacement(current, desired proto.Message) {
	c, ok := current.(*resourcev1.Service)
	d, isService := desired.(*resourcev1.Service)
	if ok && isService && d.GetPlacement() == nil && c.GetPlacement() != nil {
		d.Placement = proto.CloneOf(c.GetPlacement())
	}
}

// holdDatabaseFailover keeps a service's automatic failover settings across
// unrelated edits that do not set it (ADR 0137).
func holdDatabaseFailover(current, desired proto.Message) {
	c, ok := current.(*resourcev1.Service)
	d, isService := desired.(*resourcev1.Service)
	if ok && isService && d.GetDatabaseFailover() == nil && c.GetDatabaseFailover() != nil {
		d.DatabaseFailover = proto.CloneOf(c.GetDatabaseFailover())
	}
}

// Stateful says why a service keeps to the server its data is on, or "" (PRD
// principle 7). Its data is there when it mounts a volume or a server path, when its
// image is a database's, or when its containers mount a Docker volume, as an image's
// VOLUME makes one, which Docker fills on that server and Dockwell carries across
// each replace there. A service whose volumes can't be read, from the agents of the
// servers it runs on or is about to, or its image's registry through those servers,
// can't be told, so it's held as stateful too. Moving one is a plan of its own, with
// its data.
func (e *Engine) Stateful(ctx context.Context, ref resource.Ref, svc *resourcev1.Service, servers []string) string {
	why, _ := e.stateful(ctx, ref, svc, servers, true)
	return why
}

// stateful is Stateful, which reads what isn't known yet only when mayRead. In a
// transaction it takes what was read already, and says what it still needs read,
// with the "can't tell" words that stand if it isn't.
func (e *Engine) stateful(ctx context.Context, ref resource.Ref, svc *resourcev1.Service, servers []string, mayRead bool) (string, *volumesUnread) {
	why, unread := e.statefulCoded(ctx, ref, svc, servers, mayRead)
	return why.Text, unread
}

// StayWhy is why a service keeps to its server, in English and in parts: Code says
// which reason (Stay* below), and Args fill it in, for a panel's own words (#1049).
type StayWhy struct {
	Text, Code string
	Args       []string
}

// The reasons a service stays where it runs, each with the Args it takes.
const (
	StayVolume       = "volume"        // the service, its volume
	StayHostPath     = "host_path"     // the service, the path it mounts
	StayDatabase     = "database"      // the service, the database it runs
	StayImageVolumes = "image_volumes" // the service, then each path its image declares
	StayUnbuilt      = "unbuilt"       // the service
	StayUnread       = "unread"        // the service, its image
)

// statefulCoded is stateful, with its reason's code and args.
func (e *Engine) statefulCoded(ctx context.Context, ref resource.Ref, svc *resourcev1.Service, servers []string, mayRead bool) (StayWhy, *volumesUnread) {
	name := ref.Name
	for _, m := range svc.GetApp().GetMounts() {
		switch {
		case m.GetVolume() != "":
			return StayWhy{fmt.Sprintf("%s keeps its data in the volume %s on its server", name, m.GetVolume()), StayVolume, []string{name, m.GetVolume()}}, nil
		case m.GetHostPath() != "":
			return StayWhy{fmt.Sprintf("%s mounts %s from its server", name, m.GetHostPath()), StayHostPath, []string{name, m.GetHostPath()}}, nil
		}
	}
	image := svc.GetApp().GetImage()
	if db := database.Recognise(image); image != "" && db != nil {
		return StayWhy{fmt.Sprintf("%s runs %s, which keeps its data on its server", name, db.Name), StayDatabase, []string{name, db.Name}}, nil
	}
	if image == "" && svc.GetBuild() == nil {
		return StayWhy{}, nil
	}
	paths, known, read := e.volumesOf(ctx, ref, servers, image, mayRead)
	var unread *volumesUnread
	if !read {
		unread = &volumesUnread{ref: ref, servers: slices.Clone(servers), image: image}
	}
	switch {
	case known && len(paths) > 0:
		return StayWhy{fmt.Sprintf("%s keeps data at %s, in a volume its image declares, on its server", name, human.List(paths)), StayImageVolumes, append([]string{name}, paths...)}, nil
	case known:
		return StayWhy{}, nil
	case svc.GetBuild() != nil:
		return StayWhy{fmt.Sprintf("Dockwell can't tell whether %s keeps data, as it builds its image from Git and hasn't run it yet", name), StayUnbuilt, []string{name}}, unread
	}
	return StayWhy{fmt.Sprintf("Dockwell can't tell whether %s keeps data, as %s's config couldn't be read through the servers it runs on", name, image), StayUnread, []string{name, image}}, unread
}

// unschedulable says why the scheduler can't place a service, as a whole sentence,
// or "": what keeps its data on its server.
func (e *Engine) unschedulable(ctx context.Context, ref resource.Ref, svc *resourcev1.Service, servers []string) string {
	if why, _ := e.stateful(ctx, ref, svc, servers, false); why != "" {
		return why + ", so it stays where it runs"
	}
	return ""
}

// Stays is the refusal of a change that would move or add replicas of a stateful
// service, in the words a scale and a pin share.
func Stays(why string) error {
	return fault.New(ErrInvalid, "%s, so it stays where it runs: a replica elsewhere would start with none of that data. Keep it on its server, or move its data in a plan of its own", why)
}

// schedule is where an edit puts its service, by the scheduler when its placement
// or a drain leaves it to it: the edit's own servers otherwise. It records what it
// decided on the item, for the plan's notes. It never adds or moves a replica of a
// stateful service.
func (e *Engine) schedule(ctx context.Context, tx *store.Tx, it *item, ed *Edit) ([]string, error) {
	svc, ok := it.spec.(*resourcev1.Service)
	if !ok || ed.Servers != nil || (svc.GetPlacement() == nil && len(ed.Leaving) == 0) {
		return ed.Servers, nil
	}
	p := svc.GetPlacement()
	if p != nil {
		if p.GetReplicas() < 1 || p.GetReplicas() > scheduler.MaxReplicas {
			return nil, fault.New(ErrInvalid, "%s asks for %s, and a service runs 1 to %d, one on each server. Ask for a count in that range", it.ref.Name, scheduler.Replicas(int(p.GetReplicas())), scheduler.MaxReplicas)
		}
	}
	ask, fleet, err := e.askFor(ctx, tx, *it, ed.Leaving)
	if err != nil {
		return nil, err
	}
	res, err := scheduler.Place(ask, fleet)
	if r := (*scheduler.Refusal)(nil); errors.As(err, &r) {
		return nil, fault.New(ErrInvalid, "%s", r.Message)
	}
	if err != nil {
		return nil, err
	}
	if !res.Changes() && it.current != nil {
		return ask.Current, nil
	}
	// A new service has no data yet, so its one first place is free; what runs keeps
	// its data where it is, and two replicas would each keep their own. Only an edit
	// that asks to be placed, or a drain, is held to it: a deploy that leaves its
	// placement out reads nothing for it, so an image nobody can read never refuses
	// one (the re-check's N19).
	asks := len(ed.Leaving) > 0
	if edited, ok := ed.Spec.(*resourcev1.Service); ok && edited.GetPlacement() != nil {
		asks = true
	}
	newGitBuild := it.current == nil && svc.GetBuild() != nil && !hasBuildData(svc)
	if asks && !newGitBuild && (it.current != nil || len(res.Add) > 1) {
		on := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(ask.Current), res.Servers()...))))
		why, unread := e.stateful(ctx, it.ref, svc, on, false)
		if unread != nil {
			return nil, unread
		}
		if why != "" {
			return nil, Stays(why)
		}
	}
	it.scheduled = &res
	return res.Servers(), nil
}

// askFor is what the scheduler is asked for an item's service, and the fleet as it
// stands: where it runs now, on the servers still in the fleet, how many it asks
// for, which servers may take one, and which servers' replicas a route holds.
func (e *Engine) askFor(ctx context.Context, tx *store.Tx, it item, leaving []string) (scheduler.Ask, []scheduler.Server, error) {
	svc, _ := it.spec.(*resourcev1.Service)
	if svc == nil {
		svc, _ = it.current.(*resourcev1.Service)
	}
	current := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return slices.Contains(it.gone, s) })
	ask := scheduler.Ask{Service: it.ref.Name, Current: current, Architectures: svc.GetArchitectures(), Leaving: leaving}
	if p := svc.GetPlacement(); p != nil {
		ask.Replicas = int(p.GetReplicas())
		sel, err := labels.ParseSelector(p.GetSelector())
		if err != nil {
			return ask, nil, fault.New(ErrInvalid, "%s's placement: %w", it.ref.Name, err)
		}
		ask.Selector = sel
	} else {
		// Pinned, and moved off what it leaves: as many as it runs now.
		ask.Replicas = max(len(current), 1)
	}
	fleet, err := e.fleetOf(ctx, tx)
	if err != nil {
		return ask, nil, err
	}
	if ask.Held, err = e.heldBy(ctx, tx, it, current); err != nil {
		return ask, nil, err
	}
	if ask.NoPath, ask.Beside, err = e.noPathTo(ctx, tx, it, fleet); err != nil {
		return ask, nil, err
	}
	return ask, fleet, nil
}

// noPathTo are the servers of fleet with no working private path to the server of
// a database the service reads through a link, each with that server's name: a
// replica there couldn't reach its database (ADR 0134). The database's own server
// isn't one. beside are the servers a replica can't go to as it would be away from
// a database in another environment that only its own server reaches: one of an
// engine the private network doesn't carry yet, or a PostgreSQL not pinned yet
// whose address its server hasn't reported.
func (e *Engine) noPathTo(ctx context.Context, tx *store.Tx, it item, fleet []scheduler.Server) (noPath map[string]string, beside map[string]scheduler.Beside, err error) {
	if e.meshPeerPath == nil || it.ref.Kind != serviceKind {
		return nil, nil, nil
	}
	links, err := e.proposedLinks(ctx, tx, it.ref.Scope)
	if err != nil {
		return nil, nil, err
	}
	svc, _ := it.spec.(*resourcev1.Service)
	if svc == nil {
		svc, _ = it.current.(*resourcev1.Service)
	}
	names := map[string]string{}
	for i := range fleet {
		names[fleet[i].ID] = fleet[i].Name
	}
	for _, linkName := range slices.Sorted(maps.Keys(links)) {
		l := links[linkName]
		if l.GetService() == "" || l.GetKind() != resourcev1.LinkKind_LINK_KIND_UNSPECIFIED || l.GetReplicaServer() != "" || !readsLink(svc, l) {
			continue
		}
		dbEnv := cmp.Or(l.GetMeetsEnvironment(), it.ref.Scope)
		db, err := tx.GetResource(ctx, string(serviceKind), dbEnv, l.GetService())
		if err != nil {
			continue
		}
		deps, err := tx.LatestDeployments(ctx, []string{db.ID})
		if err != nil {
			return nil, nil, err
		}
		var on []string
		for j := range deps[db.ID] {
			if d := &deps[db.ID][j]; d.State != store.DeploymentSuperseded {
				on = append(on, d.Server)
			}
		}
		if len(on) == 0 {
			continue
		}
		sameEnv := dbEnv == it.ref.Scope
		legacy := legacyEnvironmentLink(l, sameEnv) && l.GetPrivateName() != "" &&
			slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(on, s) })
		var far *scheduler.Beside
		if !legacy && (!sameEnv || database.LinkChecksInEnvironment(l.GetEngine())) {
			if far, err = e.farFrom(ctx, tx, &db, l, on, names, sameEnv, it.ref.Name); err != nil {
				return nil, nil, err
			}
		} else if e.meshAddress != nil && len(on) == 1 && e.meshAddress(on[0], dbEnv, db.Name) == "" {
			// Within one environment the mesh answers the database's private name
			// only where its server reports it serving on the environment's bridge:
			// one on networks of its own, or deployed before the private network,
			// has no answer elsewhere (the review's L7).
			far = &scheduler.Beside{Database: db.Name, Server: cmp.Or(names[on[0]], on[0])}
		}
		for k := range fleet {
			s := fleet[k].ID
			if slices.Contains(on, s) {
				continue
			}
			why := far
			if why == nil && !legacy && sameEnv && database.LinkChecksInEnvironment(l.GetEngine()) && !e.checksPortsInEnvironment(s) {
				why = &scheduler.Beside{Database: db.Name, Server: cmp.Or(names[on[0]], on[0]), OldAgent: cmp.Or(names[s], s), ReaderCheck: true}
			}
			if why == nil && !sameEnv {
				// A port path needs both agents to keep it (ADR 0134).
				for _, server := range []string{on[0], s} {
					if !e.keepsPaths(server) {
						why = &scheduler.Beside{Database: db.Name, Server: cmp.Or(names[on[0]], on[0]), OldAgent: cmp.Or(names[server], server)}
						break
					}
				}
			}
			if why != nil {
				if beside == nil {
					beside = map[string]scheduler.Beside{}
				}
				beside[s] = *why
				continue
			}
			for _, d := range on {
				if e.meshPeerPath(s, d) {
					continue
				}
				if noPath == nil {
					noPath = map[string]string{}
				}
				noPath[s] = cmp.Or(names[d], d)
			}
		}
	}
	return noPath, beside, nil
}

// proposedLinksKey keys the links a change's edits make, change or delete.
type (
	proposedLinksKey      struct{}
	proposedCacheUsersKey struct{}
)

// withProposedLinks has ctx carry the links edits make, change or delete, so the
// scheduler, placing a service before the change's items are all read, sees them
// (the review's decision 29).
func withProposedLinks(ctx context.Context, edits []Edit) context.Context {
	var out map[resource.Ref]*resourcev1.Link
	var users map[resource.Ref]*resourcev1.DatabaseUser
	for i := range edits {
		ed := &edits[i]
		if u, ok := ed.Spec.(*resourcev1.DatabaseUser); ok {
			if users == nil {
				users = map[resource.Ref]*resourcev1.DatabaseUser{}
			}
			users[ed.Ref] = u
		}
		if ed.Ref.Kind != linkKind {
			continue
		}
		if out == nil {
			out = map[resource.Ref]*resourcev1.Link{}
		}
		l, _ := ed.Spec.(*resourcev1.Link)
		out[ed.Ref] = l
	}
	if len(users) > 0 {
		ctx = context.WithValue(ctx, proposedCacheUsersKey{}, users)
	}
	if out == nil {
		return ctx
	}
	return context.WithValue(ctx, proposedLinksKey{}, out)
}

// proposedLinks are an environment's links as the change proposes them: what's
// stored, with what its edits make, change or delete.
func (e *Engine) proposedLinks(ctx context.Context, tx *store.Tx, env string) (map[string]*resourcev1.Link, error) {
	rows, err := tx.ListResources(ctx, env, string(linkKind))
	if err != nil {
		return nil, err
	}
	out := map[string]*resourcev1.Link{}
	for i := range rows {
		l := &resourcev1.Link{}
		if rows[i].Spec != nil && proto.Unmarshal(rows[i].Spec, l) == nil {
			out[rows[i].Name] = l
		}
	}
	proposed, _ := ctx.Value(proposedLinksKey{}).(map[resource.Ref]*resourcev1.Link)
	for ref, l := range proposed {
		if ref.Scope != env {
			continue
		}
		if l == nil {
			delete(out, ref.Name)
		} else {
			out[ref.Name] = l
		}
	}
	return out, nil
}

// farFrom says why a database can't be reached from another server. The
// private network needs a supported connection and the address already pinned
// or reported by the database's server (ADR 0134).
func (e *Engine) farFrom(ctx context.Context, tx *store.Tx, db *store.Resource, l *resourcev1.Link, on []string, names map[string]string, sameEnv bool, app string) (*scheduler.Beside, error) {
	if !database.LinkCarriesAcross(l.GetEngine()) ||
		l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser() {
		b := &scheduler.Beside{Database: db.Name, Engine: engineName(l.GetEngine()), Server: cmp.Or(names[on[0]], on[0]), SameEnvironment: sameEnv}
		if l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE {
			b.Action = fmt.Sprintf("Connect %s to %s with a dedicated ClickHouse user", app, db.Name)
		}
		return b, nil
	}
	if len(on) != 1 || db.Spec == nil {
		return &scheduler.Beside{Database: db.Name, Server: cmp.Or(names[on[0]], on[0])}, nil
	}
	msg, err := e.decode(ctx, tx, store.InRevision(db.ID, db.Kind, db.Revision), db.Spec)
	if err != nil {
		return nil, err
	}
	svc, _ := msg.(*resourcev1.Service)
	ref := resource.Ref{Kind: serviceKind, Scope: db.Scope, Name: db.Name}
	if why, err := e.cacheLinkRefusal(ctx, tx, nil, l, ref, db.ID, svc.GetApp(), on[0], cmp.Or(names[on[0]], on[0]), !sameEnv); err != nil {
		return nil, err
	} else if why != "" {
		return &scheduler.Beside{Database: db.Name, Server: cmp.Or(names[on[0]], on[0]), Cache: true, Action: why}, nil
	}
	topology, err := mongoLinkTopology(ctx, tx, l.GetEngine(), db.ID, db.Revision, svc.GetApp())
	if err != nil {
		return nil, err
	}
	if topology != "" {
		engine := "MongoDB with unverified topology"
		if topology == mongoDiscovery {
			engine = "MongoDB with service discovery"
		}
		return &scheduler.Beside{Database: db.Name, Engine: engine, Server: cmp.Or(names[on[0]], on[0]), SameEnvironment: sameEnv, Action: database.MongoStandaloneLink}, nil
	}
	if svc.GetApp().GetPostgresPrimaryAddress() != "" {
		return nil, nil
	}
	if e.meshAddress != nil && e.meshAddress(on[0], db.Scope, db.Name) != "" {
		return nil, nil
	}
	return &scheduler.Beside{Database: db.Name, Server: cmp.Or(names[on[0]], on[0])}, nil
}

const mongoDiscovery = "uses MongoDB discovery"

// mongoLinkTopology uses the observed topology even after the control plane
// restarts. A wrapper whose flags aren't readable needs a successful reading
// of the current revision before a plan can place readers elsewhere.
func mongoLinkTopology(ctx context.Context, tx *store.Tx, engine resourcev1.LinkEngine, serviceID string, revision int, app *resourcev1.Container) (string, error) {
	if engine != resourcev1.LinkEngine_LINK_ENGINE_MONGODB {
		return "", nil
	}
	cmd := app.GetCommand()
	direct := database.MongoDirectCommand(app)
	if direct && database.MongoRouterCommand(cmd) {
		return "", nil
	}
	if !database.MongoStandaloneCommand(cmd) {
		return mongoDiscovery, nil
	}
	last, err := tx.MongoTopology(ctx, serviceID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	if last.ReplicaSet {
		return mongoDiscovery, nil
	}
	if direct || err == nil && last.Revision == revision {
		return "", nil
	}
	return "has no confirmed MongoDB topology", nil
}

// legacyEnvironmentLink identifies links that can keep using the environment
// network after an earlier placement established their private name.
func legacyEnvironmentLink(l *resourcev1.Link, sameEnv bool) bool {
	return sameEnv && (database.CacheLink(l.GetEngine()) ||
		l.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE && !l.GetDedicatedUser())
}

// engineName is a link's engine as a person names it.
func engineName(engine resourcev1.LinkEngine) string {
	switch engine {
	case resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL:
		return "PostgreSQL"
	case resourcev1.LinkEngine_LINK_ENGINE_MYSQL:
		return "MySQL"
	case resourcev1.LinkEngine_LINK_ENGINE_MARIADB:
		return "MariaDB"
	case resourcev1.LinkEngine_LINK_ENGINE_REDIS:
		return "Redis"
	case resourcev1.LinkEngine_LINK_ENGINE_VALKEY:
		return "Valkey"
	case resourcev1.LinkEngine_LINK_ENGINE_MONGODB:
		return "MongoDB"
	case resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE:
		return "ClickHouse"
	default:
		return "database"
	}
}

// readsLink says a service uses a name a link sets.
func readsLink(svc *resourcev1.Service, l *resourcev1.Link) bool {
	for _, set := range l.GetSets() {
		for _, uses := range []map[string]string{svc.GetVariables(), svc.GetSecrets()} {
			for as, name := range uses {
				if cmp.Or(name, as) == set.GetName() {
					return true
				}
			}
		}
	}
	return false
}

// fleetOf is every server in the fleet as the scheduler reads it: its labels and
// cordon from its host, its architecture from its inventory, its connection and
// load from what the control plane knows now, and how many services run there.
func (e *Engine) fleetOf(ctx context.Context, tx *store.Tx) ([]scheduler.Server, error) {
	servers, err := tx.ListServers(ctx)
	if err != nil {
		return nil, err
	}
	hosts, err := e.hostsOf(ctx, tx)
	if err != nil {
		return nil, err
	}
	reports, err := tx.ServerReports(ctx)
	if err != nil {
		return nil, err
	}
	live := e.liveNow()
	out := make([]scheduler.Server, 0, len(servers))
	for i := range servers {
		s := &servers[i]
		h := hosts[s.ID]
		srv := scheduler.Server{ID: s.ID, Name: s.Name, Labels: h.GetLabels(), Cordoned: h.GetCordoned(), Connected: true}
		if r, ok := reports[s.ID]; ok {
			var inv dockwellv1.ServerInventory
			if proto.Unmarshal(r.Inventory, &inv) == nil {
				srv.Architecture = inv.GetArchitecture()
			}
		}
		if live != nil {
			l := live[s.ID]
			srv.Connected, srv.Known, srv.MemoryFree, srv.CPUFree, srv.FreeBytes = l.Connected, l.Known, l.MemoryFree, l.CPUFree, l.FreeBytes
		}
		placed, err := tx.ListPlaced(ctx, s.ID)
		if err != nil {
			return nil, err
		}
		for i := range placed {
			if placed[i].Kind == string(serviceKind) {
				srv.Services++
			}
		}
		out = append(out, srv)
	}
	slices.SortFunc(out, func(a, b scheduler.Server) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), strings.Compare(a.ID, b.ID))
	})
	return out, nil
}

// hostsOf is each server's host as its latest revision has it, by server ID.
func (e *Engine) hostsOf(ctx context.Context, tx *store.Tx) (map[string]*resourcev1.ServerHost, error) {
	list, err := tx.ListKind(ctx, "server.host")
	if err != nil {
		return nil, err
	}
	out := make(map[string]*resourcev1.ServerHost, len(list))
	for i := range list {
		r := &list[i]
		m, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, err
		}
		if h, ok := m.(*resourcev1.ServerHost); ok {
			out[r.Scope] = h
		}
	}
	return out, nil
}

// routesTo are the routes in the service's environment that send to it, as stored,
// with where each runs.
func (e *Engine) routesTo(ctx context.Context, tx *store.Tx, it item) ([]item, error) {
	list, err := tx.ListKind(ctx, string(routeKind))
	if err != nil {
		return nil, err
	}
	var out []item
	for i := range list {
		r := &list[i]
		if r.Scope != it.ref.Scope {
			continue
		}
		m, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, err
		}
		if rt, ok := m.(*resourcev1.Route); !ok || rt.GetService() != it.ref.Name {
			continue
		}
		route, err := e.load(ctx, tx, resource.Ref{Kind: routeKind, Scope: r.Scope, Name: r.Name})
		if err != nil {
			return nil, err
		}
		out = append(out, route)
	}
	return out, nil
}

// heldBy are the servers whose replica a route holds, with why: until fleet
// ingress, a domain reaches a service through the server its route is on.
func (e *Engine) heldBy(ctx context.Context, tx *store.Tx, it item, current []string) (map[string]string, error) {
	if len(current) < 2 {
		return nil, nil
	}
	routes, err := e.routesTo(ctx, tx, it)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for i := range routes {
		r := &routes[i]
		where := r.ref.Name
		if rt, ok := r.current.(*resourcev1.Route); ok && rt.GetDomain() != "" {
			where = rt.GetDomain() + rt.GetPath()
		}
		for _, s := range r.placed {
			if slices.Contains(current, s) && out[s] == "" {
				out[s] = where + " reaches it there"
			}
		}
	}
	return out, nil
}

// withRoutesFollowing has a route follow the replica it sends to: where the
// scheduler takes a service off a server one of its routes is on, as a drain does,
// the route goes to a server it adds, so its domain still reaches it there. A route
// the change edits itself is left as it is.
func (e *Engine) withRoutesFollowing(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool) ([]item, error) {
	n := len(items)
	for i := range n {
		it := items[i]
		if it.scheduled == nil || len(it.scheduled.Remove) == 0 {
			continue
		}
		routes, err := e.routesTo(ctx, tx, it)
		if err != nil {
			return items, err
		}
		for k := range routes {
			r := routes[k]
			if named[r.ref] || r.current == nil {
				continue
			}
			want := slices.Clone(r.placed)
			moved := false
			for k, off := range it.scheduled.Remove {
				at := slices.Index(want, off.Server)
				if at < 0 {
					continue
				}
				moved = true
				want = slices.Delete(want, at, at+1)
				// To the server added in its place, or else to one it still runs on.
				to := ""
				if k < len(it.scheduled.Add) {
					to = it.scheduled.Add[k].Server
				} else if s := it.scheduled.Servers(); len(s) > 0 {
					to = s[0]
				}
				if to != "" && !slices.Contains(want, to) {
					want = append(want, to)
					r.movedTo = append(r.movedTo, to)
				}
			}
			if !moved {
				continue
			}
			r.spec = r.current
			if r.encoded, err = resource.Encode(r.spec); err != nil {
				return items, err
			}
			if r.servers, err = e.place(ctx, tx, r, want); err != nil {
				return items, err
			}
			named[r.ref] = true
			items = append(items, r)
		}
	}
	return items, nil
}

// withNetworksFollowing places each network a scheduled service joins on each
// server it adds, as the service can't join one its server doesn't have.
func (e *Engine) withNetworksFollowing(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool) ([]item, error) {
	n := len(items)
	for i := range n {
		it := items[i]
		if it.scheduled == nil || len(it.scheduled.Add) == 0 || it.spec == nil {
			continue
		}
		for _, use := range e.kinds.References(it.ref.Kind, it.spec) {
			if use.Kind != "network" {
				continue
			}
			ref := resource.Ref{Kind: use.Kind, Scope: it.ref.Scope, Name: use.Name}
			if named[ref] {
				continue
			}
			nw, err := e.load(ctx, tx, ref)
			if err != nil {
				return items, err
			}
			if nw.current == nil {
				continue // the check says it isn't there
			}
			// A link network stays where the database it takes in runs: a reader
			// elsewhere reaches it through a port path (ADR 0134).
			if linkNetwork(nw.current, ref.Scope) {
				continue
			}
			want := slices.Clone(nw.placed)
			for _, add := range it.scheduled.Add {
				if !slices.Contains(want, add.Server) {
					want = append(want, add.Server)
				}
			}
			if len(want) == len(nw.placed) {
				continue
			}
			nw.spec = nw.current
			if nw.encoded, err = resource.Encode(nw.spec); err != nil {
				return items, err
			}
			if nw.servers, err = e.place(ctx, tx, nw, want); err != nil {
				return items, err
			}
			named[ref] = true
			items = append(items, nw)
		}
	}
	return items, nil
}

// placementNotes say where the scheduler put each service's replicas, and why:
// each server that gains one, and each that loses one.
func (e *Engine) placementNotes(ctx context.Context, plan *Plan, items []item, notes []Note) ([]Note, error) {
	for i := range items {
		it := &items[i]
		if it.apart != nil {
			note, err := e.apartNote(ctx, it)
			if err != nil {
				return nil, err
			}
			notes = append(notes, note)
			notes = appendLinkPasswordNote(notes, it.apart.password)
		}
		notes = appendLinkPasswordNote(notes, it.cacheLinkEdit)
		for i := range it.partAgain {
			a := &it.partAgain[i]
			if a.link != "" {
				names, err := e.serverNames(ctx, a.servers)
				if err != nil {
					return nil, err
				}
				where := human.List(namesOf(names, a.servers))
				notes = append(notes, Note{
					Reason: "link_apart_again", Ref: it.ref, Names: []string{a.app, where, a.database, a.link},
					Message: fmt.Sprintf("%s runs on %s, where %s doesn't, so Dockwell prepares the private network for its link %s", a.app, where, a.database, a.link),
				})
			}
			notes = appendLinkPasswordNote(notes, a.password)
		}
		if it.together != nil {
			note, err := e.togetherNote(ctx, it)
			if err != nil {
				return nil, err
			}
			notes = append(notes, note)
		}
		if len(it.movedTo) > 0 {
			note, err := e.routeMoves(ctx, plan, it)
			if err != nil {
				return nil, err
			}
			notes = append(notes, note)
		}
		res := it.scheduled
		if res == nil || !res.Changes() {
			continue
		}
		// A pinned service the scheduler moved, as a drain does, is pinned where it
		// goes (ADR 0118, decision 7).
		if svc, ok := it.spec.(*resourcev1.Service); ok && svc.GetPlacement() == nil {
			names, err := e.serverNames(ctx, append(slices.Clone(it.placed), it.servers...))
			if err != nil {
				return nil, err
			}
			from, to := namesOf(names, it.placed), namesOf(names, it.servers)
			notes = append(notes, Note{
				Reason: "pin_changes", Ref: it.ref, Names: append([]string{it.ref.Name}, to...),
				Message: fmt.Sprintf("%s's pin changes from %s to %s: it runs there from now on", it.ref.Name, human.List(from), human.List(to)),
			})
		}
		var parts, names []string
		for _, c := range res.Add {
			parts = append(parts, fmt.Sprintf("runs on %s: %s", c.Name, c.Reason))
			names = append(names, c.Name)
		}
		for _, c := range res.Remove {
			parts = append(parts, fmt.Sprintf("leaves %s: %s", c.Name, c.Reason))
			names = append(names, c.Name)
		}
		notes = append(notes, Note{
			Reason: "placement", Ref: it.ref, Names: names,
			Message: fmt.Sprintf("%s %s", it.ref.Name, strings.Join(parts, "; ")),
		})
	}
	return notes, nil
}

// namesOf is servers by name, as names has them, sorted.
func namesOf(names map[string]string, ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, cmp.Or(names[id], id))
	}
	slices.Sort(out)
	return out
}

// routeMoves says a route followed its replica to another server. Where Dockwell
// publishes the domain, the plan updates its record as it goes; elsewhere the
// domain's record still points at the server it left, which a person changes at
// their DNS, or has Dockwell keep through Integrations (route_moves_dns).
func (e *Engine) routeMoves(ctx context.Context, plan *Plan, it *item) (Note, error) {
	where := it.ref.Name
	if rt, ok := it.spec.(*resourcev1.Route); ok && rt.GetDomain() != "" {
		where = rt.GetDomain()
	}
	names, err := e.serverNames(ctx, it.movedTo)
	if err != nil {
		return Note{}, err
	}
	to := namesOf(names, it.movedTo)
	published := false
	for i := range plan.Servers {
		for j := range plan.Servers[i].Steps {
			st := &plan.Servers[i].Steps[j]
			published = published || st.Provider != nil && st.Ref == it.ref
		}
	}
	if published {
		return Note{
			Reason: "route_moves", Ref: it.ref, Names: append([]string{where}, to...),
			Message: fmt.Sprintf("%s moves to %s with its replica, and Dockwell points its record there", where, human.List(to)),
		}, nil
	}
	return Note{
		Reason: "route_moves_dns", Ref: it.ref, Names: append([]string{where}, to...),
		Message: fmt.Sprintf("%s moves to %s with its replica, and its DNS record isn't Dockwell's, so it must point at %s", where, human.List(to), human.List(to)),
	}, nil
}

// Placement is where a service runs and would run, server by server, as the
// scheduler reads it (GetServicePlacement).
type Placement struct {
	Service, Name string
	// Placed is how it's placed now; nil pins it to the servers a change named.
	Placed *resourcev1.Placement
	// Servers are each server in the fleet, those with a replica first.
	Servers []PlacementServer
	// PinnedBecause says why the scheduler can't place it, if it can't.
	PinnedBecause string
	// Pools are the pools the fleet's servers are in.
	Pools []string
	// Refusal says why the count asked can't be placed, if it can't.
	Refusal string
	// Eligible counts the replicas the servers under the selector asked can hold:
	// those that may take one, and those that keep the one they run.
	Eligible int
}

// PlacementServer is one server, for a service.
type PlacementServer struct {
	ID, Name                          string
	Replica, Chosen, Eligible, Cordon bool
	Reason                            string
	// Code and Args are Reason in parts, as scheduler.Choice has them.
	Code string
	Args []string
}

// ExplainPlacement says where a service runs and why, and where replicas under
// selector would go, as ScaleService would place them, changing nothing. Zero
// replicas asks for what it has.
func (e *Engine) ExplainPlacement(ctx context.Context, ref resource.Ref, replicas int, selector string) (*Placement, error) {
	var out *Placement
	e.warmEdits(ctx, []Edit{{Ref: ref}})
	err := e.db.View(ctx, func(tx *store.Tx) error {
		it, err := e.load(ctx, tx, ref)
		if err != nil {
			return err
		}
		svc, ok := it.current.(*resourcev1.Service)
		if !ok {
			return fault.New(ErrInvalid, "there's no service %s to place", ref.Name)
		}
		out = &Placement{Service: it.id, Name: ref.Name, PinnedBecause: e.unschedulable(ctx, ref, svc, it.placed)}
		if p := svc.GetPlacement(); p != nil {
			out.Placed = proto.CloneOf(p)
		}
		asked := proto.CloneOf(svc)
		if replicas > 0 {
			asked.Placement = &resourcev1.Placement{Replicas: int32(min(replicas, scheduler.MaxReplicas)), Selector: selector}
		}
		it.spec = asked
		ask, fleet, err := e.askFor(ctx, tx, it, nil)
		if err != nil {
			return err
		}
		out.Pools = scheduler.Pools(fleet)
		res, err := scheduler.Place(ask, fleet)
		if r := (*scheduler.Refusal)(nil); errors.As(err, &r) {
			out.Refusal = r.Message
		} else if err != nil {
			return err
		}
		reasons := map[string]scheduler.Choice{}
		chosen := map[string]bool{}
		for _, c := range res.Keep {
			reasons[c.Server], chosen[c.Server] = c, true
		}
		for _, c := range res.Add {
			reasons[c.Server], chosen[c.Server] = c, true
		}
		for _, c := range res.Remove {
			reasons[c.Server] = c
		}
		verdicts := scheduler.Judge(ask, fleet)
		for i := range verdicts {
			v := &verdicts[i]
			why := reasons[v.ID]
			s := PlacementServer{ID: v.ID, Name: v.Name, Replica: v.Runs, Chosen: chosen[v.ID], Eligible: v.Eligible, Cordon: v.Cordoned, Reason: why.Reason, Code: why.Code, Args: why.Args}
			if v.Eligible || v.Keeps {
				out.Eligible++
			}
			if s.Reason == "" {
				switch {
				case v.Runs:
					s.Reason, s.Code = "runs a replica", scheduler.CodeRuns
				case !v.Eligible:
					s.Reason, s.Code, s.Args = v.Why, v.WhyCode, v.WhyArgs
				default:
					s.Reason, s.Code = "may take one", scheduler.CodeMayTake
				}
			}
			out.Servers = append(out.Servers, s)
		}
		slices.SortStableFunc(out.Servers, func(a, b PlacementServer) int {
			return cmp.Or(boolsFirst(a.Replica || a.Chosen, b.Replica || b.Chosen), strings.Compare(a.Name, b.Name))
		})
		return nil
	})
	return out, err
}

func boolsFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case a:
		return -1
	}
	return 1
}

// serverNamesList says servers by name, for a note.
func serverNamesList(fleet []scheduler.Server, ids []string) string {
	var names []string
	for _, id := range ids {
		name := id
		for _, s := range fleet {
			if s.ID == id {
				name = s.Name
			}
		}
		names = append(names, name)
	}
	return human.List(names)
}

// FirstChoice is where the scheduler gives a new replica first, and whether it
// took that server for running the fewest services, as no load told them apart.
type FirstChoice struct {
	scheduler.Choice
	FewestServices bool
}

// FirstOf is the server among those named that the scheduler gives a new replica
// of a service first, with why: the most free memory, then CPU, then the fewest
// services (ADR 0118). An install that meets a need new beside an app on several
// servers runs its database there (ADR 0134). A server that can't take one, as
// one offline or of another architecture, isn't chosen while another can.
func (e *Engine) FirstOf(ctx context.Context, service string, architectures, among []string) (FirstChoice, error) {
	var out FirstChoice
	err := e.db.View(ctx, func(tx *store.Tx) error {
		fleet, err := e.fleetOf(ctx, tx)
		if err != nil {
			return err
		}
		fleet = slices.DeleteFunc(fleet, func(s scheduler.Server) bool { return !slices.Contains(among, s.ID) })
		ask := scheduler.Ask{Service: service, Replicas: 1, Architectures: architectures}
		res, err := scheduler.Place(ask, fleet)
		if r := (*scheduler.Refusal)(nil); errors.As(err, &r) {
			return fault.New(ErrInvalid, "%s", r.Message)
		}
		if err != nil {
			return err
		}
		if len(res.Add) == 0 {
			return fault.New(ErrInvalid, "no server can take %s", service)
		}
		out.Choice = res.Add[0]
		// Where no load is known, what told the servers apart was how many services
		// each runs, unless they run as many, and then their names.
		var chosen scheduler.Server
		for _, s := range fleet {
			if s.ID == out.Server {
				chosen = s
			}
		}
		if !chosen.Known {
			judged := scheduler.Judge(ask, fleet)
			for i := range judged {
				if v := &judged[i]; v.Eligible && v.ID != chosen.ID && !v.Known && v.Services > chosen.Services {
					out.FewestServices = true
				}
			}
		}
		return nil
	})
	return out, err
}
