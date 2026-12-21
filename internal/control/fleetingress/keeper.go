// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// The keeper's timings (ADR 0120).
const (
	// Every is how often the keeper reads the fleet again, beside what wakes it.
	Every = 2 * time.Second
	// DrainFor is the most a replica that leaves is waited on, on every ingress, for
	// what's on its way there to finish.
	DrainFor = 30 * time.Second
	// goneFor is how long a container that left is kept out, for a report that
	// still says it.
	goneFor = 2 * time.Minute
)

// ActionAddressOnlyRetired is the timeline's word for every ingress reaching an
// app's replicas by their fleet addresses alone, once each verified them (ADR 0129).
// Its target is the service.
const ActionAddressOnlyRetired = "fleet.address_only_retired"

// RecordAddressOnlyRetired records that every ingress reaches a service, by its
// name in environment, by its fleet addresses alone. The event is about the app by
// its ID, so the timeline names it, lists it on the app's own Activity, and shows it
// to the app's project; an app gone since keeps its name, which names none.
func RecordAddressOnlyRetired(ctx context.Context, tx *store.Tx, at time.Time, environment, service string) error {
	app := service
	if r, err := tx.GetResource(ctx, "service", environment, service); err == nil {
		app = r.ID
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: at, Actor: "system", Action: ActionAddressOnlyRetired,
		Subject: app, Target: app, Surface: store.SurfaceAutomatic,
		Detail: "Every ingress verified its fleet addresses, so address-only upstreams were withdrawn",
	})
}

// Balancer is a server's agent, as fleet routes go to it.
type Balancer interface {
	BalancesFleet() bool
	PutFleet(ctx context.Context, call *agentv1.PutFleetCall) (uint64, error)
	FleetStatus(ctx context.Context) (*agentv1.FleetStatusResult, error)
}

// Agents are the servers whose agents are connected now.
type Agents interface {
	Connected() []string
	Balancer(server string) (Balancer, bool)
}

// Health says how a service's replicas are, as their agents last said.
type Health interface {
	Addresses(ref resource.Ref, server string) []Address
	Replica(ref resource.Ref, server string) dockwellv1.HealthState
}

// Mesh is the private network, as fleet ingress reads it and opens paths through it.
type Mesh interface {
	Members() map[string]Member
	SetIngress(fn func(server string) []*agentv1.MeshIngress)
	Wake()
}

// Decoder opens a stored spec.
type Decoder interface {
	Decode(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) (proto.Message, error)
}

// Keeper keeps every ingress server's fleet routes current (ADR 0120).
type Keeper struct {
	DB      *store.DB
	Decoder Decoder
	Agents  Agents
	Health  Health
	// Mesh is the private network; nil is none, so each server reaches its own
	// replicas alone.
	Mesh Mesh
	// Servers are the fleet's servers as the hub has them.
	Servers func() []*dockwellv1.Server
	// Excluded snapshots servers that the hub is holding for stale-copy cleanup.
	Excluded func() map[string]bool
	// Routes reads the fleet routes; nil reads them from DB with Decoder.
	Routes func(ctx context.Context) ([]Route, error)
	// Links reads which replicas' links to a database on another server fail
	// their checks (ADR 0134); nil is none.
	Links Links
	// Reaches says whether one server's agent last found another answering
	// through the private network, by its own echo of it. A drain counts a
	// replica held for its link as an ingress's alternate only where that
	// ingress's server reaches it (ADR 0134). nil, or no echo yet, is no.
	Reaches func(from, to string) bool
	Logger  *slog.Logger
	Now     func() time.Time
	// LingerFile keeps the paths that linger across a control-plane restart, so
	// what was on its way to a replica that left just before still ends. Empty
	// keeps them in memory alone.
	LingerFile string
	// PlanFile keeps the last plan across a control-plane restart, which the
	// keeper holds to as it starts, until every server of it has been heard from
	// (N13). Empty keeps it in memory alone, and a start holds nothing.
	PlanFile string
	// FirstRead bounds how long a drain just after the control plane starts tries
	// to read the fleet. Zero is the drain's own bound.
	FirstRead time.Duration
	// DrainBound and RollbackBound stand in for DrainFor and RollbackDrainFor in
	// tests. Zero is those.
	DrainBound, RollbackBound time.Duration

	// mu guards what follows. Nothing outside the keeper is called while it's
	// held, the mesh, agents, health and the disk included: they may ask the
	// keeper under their own locks (N25).
	mu     sync.Mutex
	plan   Plan
	routes []Route
	sent   map[string]*agentv1.PutFleetCall
	// holds are the replicas held for their links as last read (ADR 0134).
	holds map[Replica]LinkHold
	// answered is each ingress's last status read while a replica is held, which
	// stands in for one that comes late or not at all, for answerKeep.
	answered map[string]answered
	draining map[Replica]int
	fencing  map[Replica]bool
	gone     map[string]time.Time // container ID → when it left
	// read says the keeper has read the fleet since it started.
	read bool
	// lingering are paths no list needs now, kept open until when, so what was on
	// its way to a replica that left the lists ends rather than being dropped.
	lingering map[string]lingered
	// held is the plan as the control plane last ran, held to from startedAt while
	// a server of it hasn't been heard from, and heard when each first was.
	held      Plan
	startedAt time.Time
	heard     map[string]time.Time
	holding   bool
	saved     Plan
	wake      chan struct{}
	once      sync.Once
	// working holds a place while a refresh runs, so refreshes never overlap.
	working sync.Mutex
}

func (k *Keeper) now() time.Time {
	if k.Now != nil {
		return k.Now()
	}
	return time.Now()
}

func (k *Keeper) logger() *slog.Logger {
	if k.Logger != nil {
		return k.Logger
	}
	return slog.Default()
}

func (k *Keeper) init() {
	k.once.Do(func() {
		k.wake = make(chan struct{}, 1)
		k.sent, k.draining, k.gone = map[string]*agentv1.PutFleetCall{}, map[Replica]int{}, map[string]time.Time{}
		k.fencing = map[Replica]bool{}
		k.lingering = k.loadLingering()
		k.held, k.startedAt, k.heard = k.loadPlan(), k.now(), map[string]time.Time{}
		k.holding = len(k.held.Calls)+len(k.held.Paths) > 0
		// Until it reads the fleet, the private network gives each server the paths
		// it had, so nothing closes as the control plane starts.
		k.plan, k.saved = k.held, k.held
		if k.Mesh != nil {
			k.Mesh.SetIngress(k.paths)
		}
	})
}

// AgentsCanConnect starts the start hold's clock again, as agents can come back
// only from now: what came before, recoveries and all, isn't theirs to wait.
func (k *Keeper) AgentsCanConnect() {
	k.init()
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.holding {
		k.startedAt = k.now()
	}
}

// Init readies the keeper before anything asks it for paths: as the control plane
// starts, the private network asks before the keeper first reads the fleet.
func (k *Keeper) Init() { k.init() }

// Wake has the keeper read the fleet now, as a change applied.
func (k *Keeper) Wake() {
	k.init()
	select {
	case k.wake <- struct{}{}:
	default:
	}
}

// Run keeps the fleet's ingress current until ctx is done.
func (k *Keeper) Run(ctx context.Context) {
	k.init()
	for {
		if err := k.Refresh(ctx); err != nil && ctx.Err() == nil {
			k.logger().WarnContext(ctx, "can't bring the fleet's ingress up to date; it tries again in 2 s", slog.String("error", err.Error()))
		}
		wait := Every
		if k.idle() {
			wait = IdleEvery
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-k.wake:
			timer.Stop()
		}
	}
}

// IdleEvery is how often the keeper reads the fleet while it has no fleet route,
// nothing to give any server and nothing lingering: a change that makes a fleet
// route wakes it at once.
const IdleEvery = 30 * time.Second

// idle says the keeper has nothing to keep: no fleet route as last read, and
// nothing given, lingering, draining or held to.
func (k *Keeper) idle() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	draining := false
	for _, n := range k.draining {
		draining = draining || n > 0
	}
	return k.read && len(k.routes) == 0 && len(k.plan.Calls) == 0 && len(k.plan.Paths) == 0 && len(k.lingering) == 0 && !draining && !k.holding
}

// paths are the private network's paths a server is an end of, for the mesh.
func (k *Keeper) paths(server string) []*agentv1.MeshIngress {
	var excluded map[string]bool
	if k.Excluded != nil {
		excluded = k.Excluded()
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	list := k.plan.Paths[server]
	if len(excluded) == 0 {
		return list
	}
	held := admissionPaths(k.plan, excluded)
	return slices.DeleteFunc(slices.Clone(list), func(p *agentv1.MeshIngress) bool { return held[pathKey(p)] })
}

func admissionPaths(plan Plan, excluded map[string]bool) map[string]bool {
	paths := make(map[string]bool)
	for server := range excluded {
		for _, path := range plan.Paths[server] {
			paths[pathKey(path)] = true
		}
	}
	return paths
}

func excludeAdmissions(plan Plan, excluded map[string]bool) {
	if len(excluded) == 0 {
		return
	}
	held := admissionPaths(plan, excluded)
	for server, paths := range plan.Paths {
		plan.Paths[server] = slices.DeleteFunc(paths, func(p *agentv1.MeshIngress) bool { return held[pathKey(p)] })
		if len(plan.Paths[server]) == 0 {
			delete(plan.Paths, server)
		}
	}
	for server, call := range plan.Calls {
		if excluded[server] {
			delete(plan.Calls, server)
			continue
		}
		for _, route := range call.GetRoutes() {
			route.Upstreams = slices.DeleteFunc(route.Upstreams, func(u *agentv1.FleetUpstream) bool { return excluded[u.GetServerId()] })
		}
	}
}

// lingered is a path kept open after its replica left the lists, on the servers
// that are its ends.
type lingered struct {
	path    *agentv1.MeshIngress
	servers []string
	until   time.Time
}

// LingerFor is how long a path stays open once its replica leaves every list: as
// long as a drain waits (ADR 0120).
const LingerFor = DrainFor

func pathKey(p *agentv1.MeshIngress) string {
	return p.GetFrom() + ">" + p.GetTo() + ":" + strconv.FormatUint(uint64(p.GetPort()), 10)
}

// linger keeps each path the last plan had and this one doesn't open for
// LingerFor, and drops one again once it's past that or this plan has it.
//
// It returns what LingerFile is to hold where what lingers changed, nil where it
// didn't, for its caller to write once k.mu is let go (N30).
func (k *Keeper) linger(plan Plan, excluded map[string]bool) (save []byte) {
	now := k.now()
	// k.mu: nothing outside the keeper is called while it's held, and nothing is
	// written to disk.
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.lingering == nil {
		k.lingering = map[string]lingered{}
	}
	before := maps.Clone(k.lingering)
	defer func() {
		if !maps.EqualFunc(before, k.lingering, func(a, b lingered) bool { return a.until.Equal(b.until) && slices.Equal(a.servers, b.servers) }) {
			save = k.lingeringFile()
		}
	}()
	has := map[string]bool{}
	held := admissionPaths(k.plan, excluded)
	for _, list := range plan.Paths {
		for _, p := range list {
			has[pathKey(p)] = true
		}
	}
	for server, list := range k.plan.Paths {
		for _, p := range list {
			key := pathKey(p)
			if has[key] || held[key] || p.GetDockerAddress() != "" {
				continue
			}
			l, ok := k.lingering[key]
			if !ok {
				l = lingered{path: p, until: now.Add(LingerFor)}
			}
			if !slices.Contains(l.servers, server) {
				l.servers = append(l.servers, server)
			}
			k.lingering[key] = l
		}
	}
	for key, l := range k.lingering {
		if has[key] || held[key] || l.path.GetDockerAddress() != "" || slices.ContainsFunc(l.servers, func(s string) bool { return excluded[s] }) || now.After(l.until) {
			delete(k.lingering, key)
			continue
		}
		for _, server := range l.servers {
			plan.Paths[server] = append(plan.Paths[server], l.path)
		}
	}
	for s := range plan.Paths {
		slices.SortFunc(plan.Paths[s], func(a, b *agentv1.MeshIngress) int { return strings.Compare(pathKey(a), pathKey(b)) })
	}
	return nil // the deferred look at what changed sets it
}

// The bounds of the hold at a start (N13).
const (
	// StartHold is the most the keeper holds to the plan it had before a start.
	StartHold = 90 * time.Second
	// startSettle is how long a server is heard from before what it says counts:
	// its health and its mesh report come in their own time once it connects.
	startSettle = 10 * time.Second
)

// hearer is a private network that says whether a server has reported to it since
// the control plane started.
type hearer interface {
	Heard(server string) bool
}

// holdAtStart keeps, from a control-plane start until every server of the plan it
// had has been heard from for startSettle, or StartHold, what the old plan gave
// beside what this one does: a list drops no replica, and no path closes, as a
// server not heard from yet would make it; what this plan adds goes out (N13).
func (k *Keeper) holdAtStart(plan Plan) Plan {
	k.mu.Lock()
	holding, servers := k.holding, planServers(k.held)
	k.mu.Unlock()
	if !holding {
		return plan
	}
	// Who's been heard from is asked before k.mu is taken: the mesh answers under
	// its own lock, and asks the keeper for paths under it (N25).
	h, _ := k.Mesh.(hearer)
	r, _ := k.Health.(reporter)
	connected := k.connected()
	heardNow := map[string]bool{}
	for _, server := range servers {
		// Heard from: its agent connected, its health arrived, and it reported to
		// the private network (N26).
		heardNow[server] = slices.Contains(connected, server) && (h == nil || h.Heard(server)) && (r == nil || r.Reported(server))
	}
	// k.mu: nothing outside the keeper is called while it's held.
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	all, settled := true, map[string]bool{}
	for _, server := range servers {
		if _, ok := k.heard[server]; heardNow[server] && !ok {
			k.heard[server] = now
		}
		at, ok := k.heard[server]
		settled[server] = ok && now.Sub(at) >= startSettle
		all = all && settled[server]
	}
	if all || now.Sub(k.startedAt) >= StartHold {
		k.holding = false
		k.logger().Info("every server of the fleet's ingress was heard from since the control plane started, or the hold ran out; the lists follow the fleet as it is now",
			slog.Duration("after", now.Sub(k.startedAt)))
		return plan
	}
	return mergePlans(plan, k.held, settled)
}

// reporter is health that says whether a server's agent has sent its health since
// the control plane started.
type reporter interface {
	Reported(server string) bool
}

// planServers are the servers a plan gives anything, sorted.
func planServers(p Plan) []string {
	var out []string
	for s := range p.Calls {
		out = append(out, s)
	}
	for s := range p.Paths {
		if !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// mergePlans is now's plan with what was's adds kept, of the servers not settled
// yet: each route's replicas on them that was listed and now doesn't, as they
// were, each route was had and now hasn't, and each path to a replica on them.
// Where both say a replica, now's word goes. Of a settled server, now's word is
// all: what it says of its replicas is fresh, and an address it no longer has may
// be another container's by now (N19); a path to it that goes lingers.
func mergePlans(now, was Plan, settled map[string]bool) Plan {
	// Each replica's server, by its address, as either plan lists it: a path's
	// replica end. One neither knows is held.
	replicaAt := map[string]string{}
	for _, p := range []Plan{was, now} {
		for _, c := range p.Calls {
			for _, r := range c.GetRoutes() {
				for _, u := range r.GetUpstreams() {
					if a := u.GetAddress(); a != "" {
						replicaAt[hostOf(a)] = u.GetServerId()
					}
					if a := u.GetFleetAddress(); a != "" {
						replicaAt[hostOf(a)] = u.GetServerId()
					}
				}
			}
		}
	}
	keep := func(u *agentv1.FleetUpstream) bool { return !settled[u.GetServerId()] }
	out := Plan{Calls: map[string]*agentv1.PutFleetCall{}, Paths: map[string][]*agentv1.MeshIngress{}, Members: now.Members, Kept: now.Kept}
	for s, c := range now.Calls {
		out.Calls[s] = proto.CloneOf(c)
	}
	for s, old := range was.Calls {
		call := out.Calls[s]
		if call == nil {
			call = &agentv1.PutFleetCall{Region: old.GetRegion()}
			out.Calls[s] = call
		}
		if !settled[s] {
			for _, t := range old.GetTargets() {
				addTarget(call, proto.CloneOf(t))
			}
		}
		for _, oldRoute := range old.GetRoutes() {
			i := slices.IndexFunc(call.GetRoutes(), func(r *agentv1.FleetRoute) bool {
				return r.GetEnvironment() == oldRoute.GetEnvironment() && r.GetName() == oldRoute.GetName()
			})
			if i < 0 {
				kept := proto.CloneOf(oldRoute)
				kept.Upstreams = slices.DeleteFunc(kept.Upstreams, func(u *agentv1.FleetUpstream) bool { return !keep(u) })
				call.Routes = append(call.Routes, kept)
				continue
			}
			r := call.GetRoutes()[i]
			for _, u := range oldRoute.GetUpstreams() {
				if keep(u) && !slices.ContainsFunc(r.GetUpstreams(), func(v *agentv1.FleetUpstream) bool {
					return sameUpstream(v, u)
				}) {
					r.Upstreams = append(r.Upstreams, proto.CloneOf(u))
				}
			}
			slices.SortFunc(r.Upstreams, func(a, b *agentv1.FleetUpstream) int { return strings.Compare(upstreamDial(a), upstreamDial(b)) })
		}
		slices.SortFunc(call.Routes, func(a, b *agentv1.FleetRoute) int {
			return cmp.Or(strings.Compare(a.GetEnvironment(), b.GetEnvironment()), strings.Compare(a.GetName(), b.GetName()))
		})
	}
	for s, list := range now.Paths {
		out.Paths[s] = slices.Clone(list)
	}
	for s, list := range was.Paths {
		for _, p := range list {
			if to, known := replicaAt[p.GetTo()]; known && settled[to] {
				continue
			}
			if !slices.ContainsFunc(out.Paths[s], func(q *agentv1.MeshIngress) bool { return pathKey(q) == pathKey(p) }) {
				out.Paths[s] = append(out.Paths[s], p)
			}
		}
		slices.SortFunc(out.Paths[s], func(a, b *agentv1.MeshIngress) int { return strings.Compare(pathKey(a), pathKey(b)) })
	}
	return out
}

func sameUpstream(a, b *agentv1.FleetUpstream) bool {
	if a.GetServerId() != b.GetServerId() {
		return false
	}
	if a.GetFleetAddress() != "" && b.GetFleetAddress() != "" {
		return a.GetFleetAddress() == b.GetFleetAddress()
	}
	return a.GetAddress() != "" && a.GetAddress() == b.GetAddress()
}

func upstreamDial(u *agentv1.FleetUpstream) string {
	return cmp.Or(u.GetFleetAddress(), u.GetAddress())
}

// planFile is what PlanFile holds: each server's list, as protojson, and paths.
type planFile struct {
	Members map[string]Member          `json:"members,omitempty"`
	Calls   map[string]json.RawMessage `json:"calls"`
	Paths   map[string][]pathEntry     `json:"paths"`
}

type pathEntry struct {
	From          string `json:"from"`
	To            string `json:"to"`
	Port          uint32 `json:"port"`
	DockerAddress string `json:"docker_address,omitempty"`
}

// loadPlan reads the plan the control plane last ran with.
func (k *Keeper) loadPlan() Plan {
	out := Plan{Calls: map[string]*agentv1.PutFleetCall{}, Paths: map[string][]*agentv1.MeshIngress{}}
	if k.PlanFile == "" {
		return out
	}
	raw, err := os.ReadFile(k.PlanFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			k.logger().Warn("can't read the fleet ingress plan from before the control plane started; servers not heard from yet may lose replicas for a moment", slog.String("error", err.Error()))
		}
		return out
	}
	var f planFile
	if err := json.Unmarshal(raw, &f); err != nil {
		k.logger().Warn("can't read the fleet ingress plan from before the control plane started; servers not heard from yet may lose replicas for a moment", slog.String("error", err.Error()))
		return out
	}
	out.Members = f.Members
	for s, c := range f.Calls {
		call := &agentv1.PutFleetCall{}
		if protojson.Unmarshal(c, call) == nil {
			out.Calls[s] = call
		}
	}
	for s, list := range f.Paths {
		for _, e := range list {
			out.Paths[s] = append(out.Paths[s], &agentv1.MeshIngress{From: e.From, To: e.To, Port: e.Port, DockerAddress: e.DockerAddress})
		}
	}
	return out
}

// savePlan writes the plan where it changed since it was last written.
func (k *Keeper) savePlan(plan Plan) {
	if k.PlanFile == "" {
		return
	}
	k.mu.Lock()
	same := maps.Equal(k.saved.Members, plan.Members) && samePaths(k.saved.Paths, plan.Paths) && maps.EqualFunc(k.saved.Calls, plan.Calls, sameCall)
	k.mu.Unlock()
	if same {
		return
	}
	f := planFile{Members: plan.Members, Calls: map[string]json.RawMessage{}, Paths: map[string][]pathEntry{}}
	var err error
	for s, c := range plan.Calls {
		if f.Calls[s], err = protojson.Marshal(c); err != nil {
			break
		}
	}
	for s, list := range plan.Paths {
		for _, p := range list {
			f.Paths[s] = append(f.Paths[s], pathEntry{From: p.GetFrom(), To: p.GetTo(), Port: p.GetPort(), DockerAddress: p.GetDockerAddress()})
		}
	}
	var raw []byte
	if err == nil {
		raw, err = json.Marshal(f)
	}
	if err == nil {
		err = writeSynced(k.PlanFile, raw)
	}
	if err != nil {
		k.logger().Warn("can't keep the fleet ingress plan on disk; a control-plane restart may drop replicas for a moment", slog.String("error", err.Error()))
		return
	}
	k.mu.Lock()
	k.saved = plan
	k.mu.Unlock()
}

// writeSynced writes a file in place of the one there in one go: a file beside
// it, synced, renamed over it, and its folder synced, so a power cut leaves the
// old one or the new one whole.
func writeSynced(path string, raw []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec // the control plane's own data folder
	if err != nil {
		return err
	}
	_, err = f.Write(raw)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// lingerFile is what LingerFile holds.
type lingerFile struct {
	Paths []lingerEntry `json:"paths"`
}

type lingerEntry struct {
	From          string    `json:"from"`
	To            string    `json:"to"`
	Port          uint32    `json:"port"`
	DockerAddress string    `json:"docker_address,omitempty"`
	Servers       []string  `json:"servers"`
	Until         time.Time `json:"until"`
}

// loadLingering reads the paths that lingered when the control plane last ran,
// those not past their time.
func (k *Keeper) loadLingering() map[string]lingered {
	out := map[string]lingered{}
	if k.LingerFile == "" {
		return out
	}
	raw, err := os.ReadFile(k.LingerFile)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			k.logger().Warn("can't read the fleet paths that lingered before the control plane started; they close now", slog.String("error", err.Error()))
		}
		return out
	}
	var f lingerFile
	if err := json.Unmarshal(raw, &f); err != nil {
		k.logger().Warn("can't read the fleet paths that lingered before the control plane started; they close now", slog.String("error", err.Error()))
		return out
	}
	now := k.now()
	for _, e := range f.Paths {
		if !e.Until.After(now) || len(e.Servers) == 0 {
			continue
		}
		p := &agentv1.MeshIngress{From: e.From, To: e.To, Port: e.Port, DockerAddress: e.DockerAddress}
		out[pathKey(p)] = lingered{path: p, servers: slices.Clone(e.Servers), until: e.Until}
	}
	return out
}

// saveLingering writes the paths that linger now, beside the file it replaces.
// The caller holds k.mu.
// lingeringFile is what LingerFile is to hold now, nil with no file. The caller
// holds k.mu.
func (k *Keeper) lingeringFile() []byte {
	if k.LingerFile == "" {
		return nil
	}
	var f lingerFile
	for _, l := range k.lingering {
		f.Paths = append(f.Paths, lingerEntry{From: l.path.GetFrom(), To: l.path.GetTo(), Port: l.path.GetPort(), DockerAddress: l.path.GetDockerAddress(), Servers: l.servers, Until: l.until})
	}
	slices.SortFunc(f.Paths, func(a, b lingerEntry) int {
		return strings.Compare(a.From+">"+a.To+":"+strconv.Itoa(int(a.Port)), b.From+">"+b.To+":"+strconv.Itoa(int(b.Port)))
	})
	raw, err := json.Marshal(f)
	if err != nil {
		k.logger().Warn("can't keep the fleet paths that linger on disk; a control-plane restart closes them early", slog.String("error", err.Error()))
		return nil
	}
	return raw
}

// writeLingering writes what lingeringFile made, with k.mu let go: syncing a file
// and its folder can take a while on a busy disk.
func (k *Keeper) writeLingering(raw []byte) {
	if raw == nil {
		return
	}
	if err := writeSynced(k.LingerFile, raw); err != nil {
		k.logger().Warn("can't keep the fleet paths that linger on disk; a control-plane restart closes them early", slog.String("error", err.Error()))
	}
}

// opener is a private network that says which paths each server holds now.
type opener interface {
	Applied(server string) (paths []*agentv1.MeshIngress, known bool)
}

// Plan is what the keeper last made.
func (k *Keeper) Plan() (Plan, []Route) {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.plan, slices.Clone(k.routes)
}

// Refresh reads the fleet, makes each server's fleet routes, opens the paths they
// need through the private network, and gives each connected server what changed.
func (k *Keeper) Refresh(ctx context.Context) error {
	k.init()
	k.working.Lock()
	defer k.working.Unlock()
	in, err := k.inputs(ctx)
	if err != nil {
		return err
	}
	plan := Compute(in)
	plan = k.holdAtStart(plan)
	for i := range in.Routes {
		route := &in.Routes[i]
		if route.Protected {
			removeAddressOnly(plan, route)
		}
	}
	var excluded map[string]bool
	if k.Excluded != nil {
		excluded = k.Excluded()
	}
	excludeAdmissions(plan, excluded)
	// The lists as they stand now, after the start's hold and the admission cut,
	// still give no ingress held replicas alone (ADR 0134).
	settleHolds(&plan, in)
	k.writeLingering(k.linger(plan, excluded))
	k.mu.Lock()
	pathsChanged := !samePaths(k.plan.Paths, plan.Paths)
	k.plan, k.routes, k.read = plan, in.Routes, true
	k.holds = keptHolds(in.holds, plan.Kept)
	k.mu.Unlock()
	k.savePlan(plan)
	if pathsChanged && k.Mesh != nil {
		k.Mesh.Wake()
	}
	k.push(ctx, plan)
	return nil
}

func samePaths(a, b map[string][]*agentv1.MeshIngress) bool {
	return maps.EqualFunc(a, b, func(x, y []*agentv1.MeshIngress) bool {
		return slices.EqualFunc(x, y, func(p, q *agentv1.MeshIngress) bool { return proto.Equal(p, q) })
	})
}

// push gives each connected server its fleet routes where they changed since it
// was last given them, and an empty list to one that had some and has none now. A
// server that left is given them again when it's back.
func (k *Keeper) push(ctx context.Context, plan Plan) {
	if k.Agents == nil {
		return
	}
	connected := k.connected()
	k.mu.Lock()
	for server := range k.sent {
		if !slices.Contains(connected, server) {
			delete(k.sent, server)
		}
	}
	k.mu.Unlock()
	for _, server := range connected {
		b, ok := k.Agents.Balancer(server)
		if !ok || !b.BalancesFleet() {
			continue
		}
		call := plan.Calls[server]
		k.mu.Lock()
		was, had := k.sent[server]
		k.mu.Unlock()
		if call == nil {
			if !had && !hasFleetAddress(b) || had && len(was.GetRoutes())+len(was.GetTargets()) == 0 {
				continue
			}
			call = &agentv1.PutFleetCall{}
		}
		if had && sameCall(was, call) {
			continue
		}
		next := proto.CloneOf(call)
		next.Generation = uint64(k.now().UnixNano())
		if _, err := b.PutFleet(ctx, next); err != nil {
			k.logger().WarnContext(ctx, "can't give a server its fleet routes; it tries again in 2 s", slog.String("server", server), slog.String("error", err.Error()))
			continue
		}
		k.mu.Lock()
		k.sent[server] = next
		k.mu.Unlock()
	}
}

func (k *Keeper) connected() []string {
	if k.Agents == nil {
		return nil
	}
	connected := k.Agents.Connected()
	if k.Excluded != nil {
		excluded := k.Excluded()
		connected = slices.DeleteFunc(slices.Clone(connected), func(s string) bool { return excluded[s] })
	}
	return connected
}

func sameCall(a, b *agentv1.PutFleetCall) bool {
	x, y := proto.CloneOf(a), proto.CloneOf(b)
	x.Generation, y.Generation = 0, 0
	return proto.Equal(x, y)
}

// inputs reads what the plan is made from.
func (k *Keeper) inputs(ctx context.Context) (Inputs, error) {
	in := Inputs{
		Servers: map[string]Server{}, Mesh: map[string]Member{}, Draining: map[Replica]bool{},
		Gone: map[string]bool{}, Capable: k.capable(),
	}
	var all []string
	var inventory []*dockwellv1.Server
	if k.Servers != nil {
		inventory = k.Servers()
		for _, s := range inventory {
			in.Servers[s.GetId()] = Server{ID: s.GetId(), Name: s.GetName(), Region: s.GetLabels()[RegionLabel]}
			all = append(all, s.GetId())
		}
	}
	if k.Mesh != nil {
		in.Mesh = k.Mesh.Members()
		if o, ok := k.Mesh.(opener); ok {
			held, unknown := map[string]map[string]bool{}, map[string]bool{}
			for server := range in.Mesh {
				paths, known := o.Applied(server)
				held[server], unknown[server] = map[string]bool{}, !known
				for _, p := range paths {
					held[server][pathKey(p)] = true
				}
			}
			// A path is open once the ingress's end and the replica's end both hold it.
			// An end with nothing to go by yet, as just after a start, keeps what its
			// firewall held, which the lists it was given name.
			in.Opened = func(p *agentv1.MeshIngress, from, to string) bool {
				key := pathKey(p)
				return (unknown[from] || held[from][key]) && (unknown[to] || held[to][key])
			}
		}
	}
	k.mu.Lock()
	given := map[string]map[string]bool{}
	previous := k.plan
	for server, call := range previous.Calls {
		given[server] = map[string]bool{}
		for _, r := range call.GetRoutes() {
			for _, u := range r.GetUpstreams() {
				base := r.GetEnvironment() + "/" + r.GetName() + "/"
				given[server][base+u.GetAddress()] = true
				given[server][base+u.GetFleetAddress()] = true
			}
		}
	}
	k.mu.Unlock()
	in.Given = func(server, environment, name, address string) bool {
		return given[server][environment+"/"+name+"/"+address]
	}
	read := k.Routes
	if read == nil {
		read = func(ctx context.Context) ([]Route, error) { return ReadRoutes(ctx, k.DB, k.Decoder) }
	}
	routes, err := read(ctx)
	if err != nil {
		return in, err
	}
	now := k.now()
	k.mu.Lock()
	in.Fencing = maps.Clone(k.fencing)
	for r, n := range k.draining {
		if n > 0 {
			in.Draining[r] = true
		}
	}
	for c, at := range k.gone {
		if now.Sub(at) > goneFor {
			delete(k.gone, c)
			continue
		}
		in.Gone[c] = true
	}
	k.mu.Unlock()
	in.Addresses = func(r Replica) []Address {
		if k.Health == nil {
			return nil
		}
		return k.Health.Addresses(resource.Ref{Kind: "service", Scope: r.Environment, Name: r.Service}, r.Server)
	}
	// A replica is where its service is placed, and also where its agent says it
	// serves still, as a replica a change moves serves until it's drained.
	for i := range routes {
		r := &routes[i]
		if r.Scheduled {
			if selector, err := labels.ParseSelector(r.Selector); err == nil {
				for _, s := range inventory {
					if selector.Matches(s.GetLabels()) {
						r.Candidates = append(r.Candidates, s.GetId())
					}
				}
			}
		}
		r.Declared = append([]string{}, r.Replicas...)
		for _, s := range all {
			if !slices.Contains(r.Replicas, s) && len(in.Addresses(Replica{Server: s, Environment: r.Environment, Service: r.Service})) > 0 {
				r.Replicas = append(r.Replicas, s)
			}
		}
		slices.Sort(r.Replicas)
	}
	if len(in.Capable) > 0 && len(routes) > 0 && k.DB != nil {
		if err := k.addressLeases(ctx, routes, in.Capable, in.Mesh); err != nil {
			return in, err
		}
	}
	k.keepUnreportedDirect(&in, previous, routes)
	if k.DB != nil {
		in.Legacy = k.legacyHandoff(ctx, previous)
	}
	if k.Links != nil {
		in.holds = HoldsFor(routes, k.Links(), now)
		in.LinkHeld = passOver(in.holds)
		if len(in.LinkHeld) > 0 {
			in.Answers = k.answers(ctx, routes, in.LinkHeld)
		}
	}
	in.Routes = routes
	return in, nil
}

// answerFor bounds how long the keeper waits for the ingresses' statuses while a
// replica is held for its link. It asks them all at once.
const answerFor = time.Second

// answerKeep is how long an ingress's last status stands in for one that comes
// late or not at all, so a slow read on a busy server doesn't flip its list and
// reload its proxy. Past it, the ingress has none answering.
const answerKeep = 10 * time.Second

// answerKey is one of a route's replicas on another server, by its route's
// environment and name.
type answerKey struct{ environment, name, server string }

// answered is what an ingress's proxy found answering, and when the keeper read
// it.
type answered struct {
	at time.Time
	ok map[answerKey]bool
}

// answers is what each ingress of a service with a replica held for its link last
// found answering, of that service's replicas on other servers, from its own
// proxy's status (ADR 0134). The keeper asks every such ingress at once, each
// within answerFor; one that doesn't say in time keeps what it last said, for
// answerKeep. An ingress that can't say has none answering, so it keeps its held
// replicas: a link's failing path may cut it off from the others too.
func (k *Keeper) answers(ctx context.Context, routes []Route, held map[Replica]bool) func(string, *Route, string) bool {
	var asking []string
	for i := range routes {
		r := &routes[i]
		if !slices.ContainsFunc(r.Replicas, func(s string) bool {
			return held[Replica{Server: s, Environment: r.Environment, Service: r.Service}]
		}) {
			continue
		}
		for _, ingress := range r.Ingress {
			if !slices.Contains(asking, ingress) {
				asking = append(asking, ingress)
			}
		}
	}
	type read struct {
		ingress string
		ok      map[answerKey]bool
	}
	reads := make(chan read, len(asking))
	started := 0
	if k.Agents != nil {
		for _, ingress := range asking {
			b, found := k.Agents.Balancer(ingress)
			if !found {
				continue
			}
			started++
			go func() {
				sctx, cancel := context.WithTimeout(ctx, answerFor)
				defer cancel()
				st, err := b.FleetStatus(sctx)
				if err != nil {
					reads <- read{ingress: ingress}
					return
				}
				ok := map[answerKey]bool{}
				for _, u := range st.GetUpstreams() {
					if u.GetServerId() != "" && u.GetHealthy() {
						ok[answerKey{u.GetEnvironment(), u.GetName(), u.GetServerId()}] = true
					}
				}
				reads <- read{ingress: ingress, ok: ok}
			}()
		}
	}
	got := map[string]map[answerKey]bool{}
	// Each read ends within answerFor; a status that ignores its context is
	// left behind, its channel buffered for it.
	late := time.NewTimer(answerFor + 100*time.Millisecond)
	defer late.Stop()
wait:
	for ; started > 0; started-- {
		select {
		case r := <-reads:
			if r.ok != nil {
				got[r.ingress] = r.ok
			}
		case <-late.C:
			break wait
		}
	}
	now := k.now()
	out := map[string]map[answerKey]bool{}
	k.mu.Lock()
	if k.answered == nil {
		k.answered = map[string]answered{}
	}
	for _, ingress := range asking {
		if ok, said := got[ingress]; said {
			k.answered[ingress] = answered{at: now, ok: ok}
			out[ingress] = ok
		} else if last, had := k.answered[ingress]; had && now.Sub(last.at) <= answerKeep {
			out[ingress] = last.ok
		}
	}
	for ingress, last := range k.answered {
		if now.Sub(last.at) > answerKeep {
			delete(k.answered, ingress)
		}
	}
	k.mu.Unlock()
	return func(ingress string, r *Route, server string) bool {
		return out[ingress][answerKey{r.Environment, r.Name, server}]
	}
}

// LinkHolds are the replicas held for their links as the keeper last read the
// fleet, and whether ingress passes over each (ADR 0134).
func (k *Keeper) LinkHolds() map[Replica]LinkHold {
	k.mu.Lock()
	defer k.mu.Unlock()
	return maps.Clone(k.holds)
}

// Routed says whether a service has a fleet route, as the keeper last read
// them, so its replicas are what fleet ingress holds for their links (ADR 0134).
func (k *Keeper) Routed(environment, service string) bool {
	return len(k.routesOf(environment, service)) > 0
}

// keptHolds are holds, with each replica an ingress keeps sending to, as it has
// nothing else, said kept.
func keptHolds(holds map[Replica]LinkHold, kept map[Replica]bool) map[Replica]LinkHold {
	for r := range kept {
		if h, ok := holds[r]; ok {
			h.KeptAlone, h.PassedOver = h.PassedOver, false
			holds[r] = h
		}
	}
	return holds
}

// Keep the last direct attachment through missing reports. An explicit
// unplacement, a fresh unhealthy report, and ingress probes can withdraw it.
func (k *Keeper) keepUnreportedDirect(in *Inputs, previous Plan, routes []Route) {
	reported, checksReports := k.Health.(reporter)
	connected := k.connected()
	if !checksReports {
		return
	}
	stillPlaced := map[Replica]bool{}
	for i := range routes {
		r := &routes[i]
		for _, server := range r.Declared {
			stillPlaced[Replica{Server: server, Environment: r.Environment, Service: r.Service}] = true
		}
	}
	last := map[Replica][]Address{}
	for server, call := range previous.Calls {
		if slices.Contains(connected, server) && reported.Reported(server) {
			continue
		}
		for _, t := range call.GetTargets() {
			replica := Replica{Server: server, Environment: t.GetEnvironment(), Service: t.GetService()}
			if stillPlaced[replica] && len(t.GetPorts()) > 0 && t.GetDockerAddress() != "" && !in.Gone[t.GetContainerId()] {
				last[replica] = []Address{{Address: t.GetDockerAddress(), Container: t.GetContainerId()}}
				member := in.Mesh[server]
				if !member.Address.IsValid() {
					member = previous.Members[server]
				}
				if member.Address.IsValid() && member.Block.IsValid() {
					member.Running = true
					in.Mesh[server] = member
				}
			}
		}
	}
	addresses := in.Addresses
	in.Addresses = func(replica Replica) []Address {
		if observed := addresses(replica); len(observed) > 0 {
			return observed
		}
		return last[replica]
	}
}

func (k *Keeper) legacyHandoff(ctx context.Context, previous Plan) func(string, *Route, string, string, string) bool {
	status := map[string]*agentv1.FleetStatusResult{}
	connected := k.connected()
	return func(ingress string, route *Route, replica, address, container string) bool {
		call := previous.Calls[ingress]
		i := slices.IndexFunc(call.GetRoutes(), func(r *agentv1.FleetRoute) bool {
			return r.GetEnvironment() == route.Environment && r.GetName() == route.Name && r.GetService() == route.Service && r.GetPort() == route.Port
		})
		if i < 0 {
			return false
		}
		old := call.GetRoutes()[i]
		if old.GetAddressOnlyRetired() || !slices.ContainsFunc(old.GetUpstreams(), func(u *agentv1.FleetUpstream) bool {
			return u.GetServerId() == replica && u.GetAddress() == address && (u.GetContainerId() == "" || u.GetContainerId() == container)
		}) {
			return false
		}
		st, checked := status[ingress]
		if !checked {
			if slices.Contains(connected, ingress) {
				if agent, ok := k.Agents.Balancer(ingress); ok && hasFleetAddress(agent) {
					st, _ = agent.FleetStatus(ctx)
				}
			}
			status[ingress] = st
		}
		return !slices.ContainsFunc(st.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
			return u.GetEnvironment() == route.Environment && u.GetName() == route.Name && u.GetServerId() == replica && u.GetFleetAddressSelected()
		})
	}
}

func hasFleetAddress(b Balancer) bool {
	a, ok := b.(interface{ FleetAddress() bool })
	return ok && a.FleetAddress()
}

func (k *Keeper) capable() map[string]bool {
	var out map[string]bool
	k.mu.Lock()
	for server, call := range k.plan.Calls {
		if len(call.GetTargets()) != 0 || slices.ContainsFunc(call.GetRoutes(), func(r *agentv1.FleetRoute) bool { return len(r.GetCandidates()) > 0 }) {
			if out == nil {
				out = make(map[string]bool)
			}
			out[server] = true
		}
	}
	k.mu.Unlock()
	for _, server := range k.connected() {
		b, ok := k.Agents.Balancer(server)
		if ok && hasFleetAddress(b) {
			if out == nil {
				out = make(map[string]bool)
			}
			out[server] = true
		} else {
			delete(out, server)
		}
	}
	return out
}

func removeAddressOnly(plan Plan, route *Route) {
	for _, call := range plan.Calls {
		for _, r := range call.GetRoutes() {
			if r.GetEnvironment() != route.Environment || r.GetName() != route.Name {
				continue
			}
			r.AddressOnlyRetired = true
			for _, u := range r.GetUpstreams() {
				u.Address = ""
			}
			r.Upstreams = slices.DeleteFunc(r.Upstreams, func(u *agentv1.FleetUpstream) bool { return u.GetFleetAddress() == "" })
		}
	}
}

func (k *Keeper) addressLeases(ctx context.Context, routes []Route, capable map[string]bool, members map[string]Member) error {
	type scope struct{ environment, service string }
	leases := make(map[scope]store.FleetAddressLease)
	var needed []scope
	for i := range routes {
		r := &routes[i]
		s := scope{r.Environment, r.Service}
		if _, known := leases[s]; !known {
			leases[s] = store.FleetAddressLease{}
			needed = append(needed, s)
		}
	}
	if err := k.DB.View(ctx, func(tx *store.Tx) error {
		for _, s := range needed {
			l, err := tx.FleetAddress(ctx, s.environment, s.service)
			if err != nil {
				return err
			}
			leases[s] = l
		}
		return nil
	}); err != nil {
		return err
	}
	for _, s := range needed {
		l := leases[s]
		if l.Slot != 0 {
			continue
		}
		if err := k.DB.Update(ctx, func(tx *store.Tx) error {
			var err error
			l, err = tx.LeaseFleetAddress(ctx, s.environment, s.service)
			return err
		}); err != nil {
			k.logger().WarnContext(ctx, "could not reserve a fleet address for a legacy route", slog.String("service", s.service), slog.String("error", err.Error()))
			continue
		}
		leases[s] = l
	}
	status := map[string]*agentv1.FleetStatusResult{}
	for _, s := range needed {
		l := leases[s]
		if l.Slot == 0 || l.Protected || !k.protectionReady(ctx, routes, s.environment, s.service, capable, members, status) {
			continue
		}
		if err := k.DB.Update(ctx, func(tx *store.Tx) error {
			if err := tx.ProtectFleetAddress(ctx, s.environment, s.service); err != nil {
				return err
			}
			return RecordAddressOnlyRetired(ctx, tx, k.now(), s.environment, s.service)
		}); err != nil {
			return err
		}
		l.Protected = true
		leases[s] = l
	}
	for i := range routes {
		r := &routes[i]
		l := leases[scope{r.Environment, r.Service}]
		r.Protected = r.Slot != 0 || l.Protected
		r.Slot = l.Slot
	}
	return nil
}

func (k *Keeper) protectionReady(ctx context.Context, routes []Route, env, svc string, capable map[string]bool, members map[string]Member, status map[string]*agentv1.FleetStatusResult) bool {
	connected := k.connected()
	for i := range routes {
		r := &routes[i]
		if r.Environment != env || r.Service != svc {
			continue
		}
		if len(r.Replicas) == 0 {
			return false
		}
		for _, server := range slices.Concat(r.Ingress, r.Replicas) {
			if !capable[server] || !slices.Contains(connected, server) {
				return false
			}
		}
		for _, server := range r.Ingress {
			st, known := status[server]
			if !known {
				if b, ok := k.Agents.Balancer(server); ok {
					st, _ = b.FleetStatus(ctx)
				}
				status[server] = st
			}
			serving := slices.ContainsFunc(st.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
				return u.GetEnvironment() == env && u.GetName() == r.Name && u.GetFleetAddressSelected()
			})
			if !serving {
				return false
			}
			for _, replica := range r.Replicas {
				// Off-mesh addresses are only dialed by their own ingress.
				if replica != server && (!members[server].Block.IsValid() || !members[replica].Block.IsValid()) {
					continue
				}
				replicaID := replica
				if replicaID == server {
					replicaID = ""
				}
				if !slices.ContainsFunc(st.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
					return u.GetEnvironment() == env && u.GetName() == r.Name && u.GetServerId() == replicaID && u.GetFleetAddressSelected()
				}) {
					return false
				}
			}
		}
	}
	return true
}

func (k *Keeper) protectedReplica(replica Replica) bool {
	routes := k.routesOf(replica.Environment, replica.Service)
	return len(routes) > 0 && !slices.ContainsFunc(routes, func(r Route) bool { return !r.Protected })
}

func (k *Keeper) withdrawn(replica Replica, told map[string]bool) bool {
	connected := k.connected()
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, server := range connected {
		call, sent := k.plan.Calls[server], k.sent[server]
		planned, serving := replicaSelection(call, replica, server)
		previous, _ := replicaSelection(sent, replica, server)
		told[server] = told[server] || planned || previous
		if !told[server] {
			continue
		}
		if serving || sent == nil || (call != nil && !sameCall(sent, call)) || (call == nil && len(sent.GetRoutes()) != 0) {
			return false
		}
	}
	return true
}

func (k *Keeper) targetDrainStatus(ctx context.Context, replica Replica) *agentv1.FleetTargetStatus {
	k.mu.Lock()
	sent := k.sent[replica.Server]
	k.mu.Unlock()
	if !slices.ContainsFunc(sent.GetTargets(), func(t *agentv1.FleetTarget) bool {
		return t.GetEnvironment() == replica.Environment && t.GetService() == replica.Service && t.GetDraining()
	}) {
		return nil
	}
	b, ok := k.Agents.Balancer(replica.Server)
	if !ok {
		return nil
	}
	status, err := b.FleetStatus(ctx)
	if err != nil || sent.GetGeneration() != status.GetGeneration() {
		return nil
	}
	for _, t := range status.GetTargets() {
		if t.GetEnvironment() == replica.Environment && t.GetService() == replica.Service && t.GetDraining() {
			return t
		}
	}
	return nil
}

func (k *Keeper) drainIngressNames(addresses []string) []string {
	if k.Mesh == nil || len(addresses) == 0 {
		return nil
	}
	names := map[string]string{}
	if k.Servers != nil {
		for _, s := range k.Servers() {
			names[s.GetId()] = s.GetName()
		}
	}
	var ingresses []string
	for server, member := range k.Mesh.Members() {
		if member.Address.IsValid() && slices.Contains(addresses, member.Address.String()) {
			ingresses = append(ingresses, cmp.Or(names[server], server))
		}
	}
	slices.Sort(ingresses)
	return ingresses
}

// ReadRoutes reads every fleet route, with the servers it runs on and those its
// service is placed on.
func ReadRoutes(ctx context.Context, db *store.DB, dec Decoder) ([]Route, error) {
	var out []Route
	err := db.View(ctx, func(tx *store.Tx) error {
		stored, err := tx.ListKind(ctx, "route")
		if err != nil {
			return err
		}
		for i := range stored {
			r := &stored[i]
			if r.Spec == nil {
				continue
			}
			spec, err := dec.Decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return err
			}
			rt, ok := spec.(*resourcev1.Route)
			if !ok || rt.GetFleet() == nil || rt.GetService() == "" || rt.GetPort() == 0 || rt.GetHostPort() != 0 || rt.GetRedirect() != nil {
				continue
			}
			placed, err := tx.Placement(ctx, r.ID, r.Revision)
			if err != nil {
				return err
			}
			route := Route{
				ID: r.ID, Environment: r.Scope, Name: r.Name, Domain: rt.GetDomain(), Path: rt.GetPath(),
				Service: rt.GetService(), Port: rt.GetPort(), Sticky: rt.GetFleet().GetSticky(), Slot: rt.GetFleet().GetAddressSlot(), Ingress: placed,
				Protected: rt.GetFleet().GetAddressSlot() != 0,
			}
			route.OwnerDNS = rt.GetFleet().GetOwnerDns()
			for _, l := range rt.GetFleet().GetLeaving() {
				route.Leaving = append(route.Leaving, l.GetServerId())
			}
			if svc, err := tx.GetResource(ctx, "service", r.Scope, rt.GetService()); err == nil && svc.Spec != nil {
				if route.Replicas, err = tx.Placement(ctx, svc.ID, svc.Revision); err != nil {
					return err
				}
				decoded, err := dec.Decode(ctx, tx, store.InRevision(svc.ID, svc.Kind, svc.Revision), svc.Spec)
				if err != nil {
					return err
				}
				if s, ok := decoded.(*resourcev1.Service); ok && s.GetPlacement() != nil {
					route.Scheduled, route.Selector = true, s.GetPlacement().GetSelector()
				}
			}
			out = append(out, route)
		}
		return nil
	})
	return out, err
}

// Routes says whether a service has any fleet route, as last read.
func (k *Keeper) routesOf(environment, service string) []Route {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []Route
	for iR := range k.routes {
		r := &k.routes[iR]
		if r.Environment == environment && r.Service == service {
			out = append(out, *r)
		}
	}
	return out
}

// Drain withdraws the replica at connected ingresses, fences the receiving
// namespace, and returns a release function only after it proves the replica is
// idle. Release records whether the step actually stopped the replica.
func (k *Keeper) Drain(ctx context.Context, ref resource.Ref, server string, rollback, preserve bool) (func(bool), error) {
	k.init()
	bound := cmp.Or(k.DrainBound, DrainFor)
	if rollback {
		bound = cmp.Or(k.RollbackBound, RollbackDrainFor)
	}
	// What the keeper read last, at most Every ago, as a step of every service asks;
	// before its first read, as just after the control plane starts, it reads now,
	// and again until the drain's bound if it can't.
	if !k.hasRead() && !k.firstRead(ctx, ref, server, bound) {
		return nil, errors.New("fleet routes could not be read, so the replica stays running. Check the control store and retry the change")
	}
	if len(k.routesOf(ref.Scope, ref.Name)) == 0 {
		return func(bool) {}, nil
	}
	replica := Replica{Server: server, Environment: ref.Scope, Service: ref.Name}
	if !k.protectedReplica(replica) {
		return nil, errors.New("legacy fleet traffic cannot be fenced, so the replica stays running. Complete the fleet address cutover and retry the change")
	}
	var leaving []Address
	if k.Health != nil {
		leaving = k.Health.Addresses(ref, server)
		// A copy already gone, placed nowhere a route reads and with no address
		// left, has nothing left to fence: as a Docker upgrade finds a replica the
		// reconciler took off since its review (ADR 0147).
		if len(leaving) == 0 && !slices.ContainsFunc(k.routesOf(replica.Environment, replica.Service), func(r Route) bool { return slices.Contains(r.Replicas, server) }) {
			return func(bool) {}, nil
		}
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	if preserve {
		if err := k.checkDrainCoverage(ctx, replica); err != nil {
			return nil, err
		}
	}
	k.mu.Lock()
	k.draining[replica]++
	k.mu.Unlock()
	finish := func(stopped bool) {
		k.mu.Lock()
		k.draining[replica]--
		if k.draining[replica] <= 0 {
			delete(k.draining, replica)
			delete(k.fencing, replica)
		}
		now := k.now()
		for _, a := range leaving {
			if stopped && a.Container != "" {
				k.gone[a.Container] = now
			}
		}
		k.mu.Unlock()
		k.Wake()
	}
	var pushed, withdrawn time.Time
	var holding []string
	told := map[string]bool{}
	var emptyFence string
	var emptySince time.Time
	var streams uint32
	var confirmed bool
	for {
		// The list that drains it goes out now, and again every Every to one that
		// hasn't taken it.
		if time.Since(pushed) >= Every {
			pushed = time.Now()
			if err := k.Refresh(ctx); err != nil && ctx.Err() == nil {
				k.logger().WarnContext(ctx, "can't give every ingress the list that drains a replica; it tries again until the drain's bound", slog.String("server", server), slog.String("service", ref.Name), slog.String("error", err.Error()))
			}
		}
		if k.withdrawn(replica, told) {
			if withdrawn.IsZero() {
				withdrawn = time.Now()
			}
			if time.Since(withdrawn) >= 900*time.Millisecond {
				k.mu.Lock()
				fenced := k.fencing[replica]
				k.fencing[replica] = true
				k.mu.Unlock()
				if !fenced {
					pushed = time.Time{}
					continue
				}
				sample := k.targetDrainStatus(ctx, replica)
				confirmed = sample.GetFence() != ""
				if confirmed {
					holding, streams = sample.GetPeerAddresses(), sample.GetOpenSockets()
				}
				if confirmed && streams == 0 {
					if emptyFence != sample.GetFence() {
						emptyFence, emptySince = sample.GetFence(), time.Now()
					} else if ctx.Err() == nil && time.Since(emptySince) >= 100*time.Millisecond {
						return finish, nil
					}
				} else {
					emptyFence = ""
				}
			}
		} else {
			emptyFence, confirmed = "", false
			withdrawn = time.Time{}
		}
		select {
		case <-ctx.Done():
			k.logger().Info("the replica stays running because its drain could not be proved",
				slog.String("server", server), slog.String("service", ref.Name), slog.Duration("waited", bound),
				slog.Any("ingresses", k.drainIngressNames(holding)), slog.Any("peer_addresses", holding))
			finish(false)
			if confirmed && streams > 0 {
				return nil, fmt.Errorf("%d upstream connections are still open, so the replica stays running. Let them finish and retry the change", streams)
			}
			return nil, errors.New("the fleet drain could not verify a live fence and two empty socket readings, so the replica stays running. Check the replica agent and firewall, then retry the change")
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (k *Keeper) checkDrainCoverage(ctx context.Context, replica Replica) error {
	routes := k.routesOf(replica.Environment, replica.Service)
	held := k.heldServing(replica)
	for i := range routes {
		route := &routes[i]
		for _, ingress := range route.Ingress {
			var status *agentv1.FleetStatusResult
			if k.Agents != nil {
				if agent, ok := k.Agents.Balancer(ingress); ok {
					status, _ = agent.FleetStatus(ctx)
				}
			}
			if slices.ContainsFunc(status.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
				server := cmp.Or(u.GetServerId(), ingress)
				return server != replica.Server && u.GetEnvironment() == route.Environment && u.GetName() == route.Name &&
					u.GetHealthy() && u.GetFleetAddressReady() && !u.GetDraining()
			}) {
				continue
			}
			// A replica held for its link that serves is an alternate for an
			// ingress beside it, or one whose server reaches it: while this one
			// drains, the hold's rule gives it back, so a person can still change,
			// redeploy or repoint the app while its link fails (ADR 0134). A held
			// upstream reads draining, so no ingress probes it; the private
			// network's own echo says whether the ingress's server reaches it.
			if slices.ContainsFunc(held, func(server string) bool {
				return server == ingress || k.Reaches != nil && k.Reaches(ingress, server)
			}) {
				continue
			}
			if len(held) > 0 {
				names := k.serverNames()
				name := func(id string) string { return cmp.Or(names[id], id) }
				return fmt.Errorf("%[1]s's ingress reaches no other replica of %[2]s: %[3]s's is held out for its link, and %[1]s has no working path to %[3]s. "+
					"Draining %[2]s's replica on %[4]s would leave %[1]s's ingress nothing it can reach. Fix the private network between %[1]s and %[3]s, and retry the change",
					name(ingress), replica.Service, name(held[0]), name(replica.Server))
			}
			return fmt.Errorf("the fleet route %s has no verified alternate replica on ingress %s. Bring up a healthy replica that this ingress can reach and retry the change", route.Name, ingress)
		}
	}
	return nil
}

// heldServing are the servers of the service's other replicas that are held for
// their links and that their servers report serving (ADR 0134), in order.
func (k *Keeper) heldServing(replica Replica) []string {
	var out []string
	for r := range k.LinkHolds() {
		if r.Server == replica.Server || r.Environment != replica.Environment || r.Service != replica.Service {
			continue
		}
		if k.Health != nil && len(k.Health.Addresses(resource.Ref{Kind: "service", Scope: r.Environment, Name: r.Service}, r.Server)) > 0 {
			out = append(out, r.Server)
		}
	}
	slices.Sort(out)
	return out
}

// serverNames are the fleet's servers' names by their IDs, as the hub has them.
func (k *Keeper) serverNames() map[string]string {
	out := map[string]string{}
	if k.Servers != nil {
		for _, s := range k.Servers() {
			out[s.GetId()] = s.GetName()
		}
	}
	return out
}

// RollbackDrainFor is a rollback's bound on a drain: it puts back what ran, so it
// waits less for what's on its way (ADR 0120).
const RollbackDrainFor = 10 * time.Second

// firstRead reads the fleet for a drain before the keeper's first read, trying
// again every 250 ms until bound (FirstRead, where it's set). It says whether it
// read it; a drain that couldn't goes on with nothing drained, as nothing says
// what sends to the replica, once it's waited its bound.
func (k *Keeper) firstRead(ctx context.Context, ref resource.Ref, server string, bound time.Duration) bool {
	if k.FirstRead > 0 {
		bound = k.FirstRead
	}
	ctx, cancel := context.WithTimeout(ctx, bound)
	defer cancel()
	for said := false; ; {
		err := k.Refresh(ctx)
		if err == nil {
			return true
		}
		if !said {
			said = true
			k.logger().WarnContext(ctx, "can't read the fleet to drain a replica just after the control plane started; it tries again until the drain's bound",
				slog.String("server", server), slog.String("service", ref.Name), slog.Duration("bound", bound), slog.String("error", err.Error()))
		}
		select {
		case <-ctx.Done():
			k.logger().Warn("couldn't read the fleet within a drain's bound, so the replica stays running",
				slog.String("server", server), slog.String("service", ref.Name))
			return false
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// hasRead says whether the keeper has read the fleet since it started.
func (k *Keeper) hasRead() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.read
}

// replicaSelection reports whether a call names the replica and whether any
// route still lets Caddy pick it.
func replicaSelection(call *agentv1.PutFleetCall, replica Replica, server string) (listed, serving bool) {
	for _, r := range call.GetRoutes() {
		if r.GetEnvironment() != replica.Environment || r.GetService() != replica.Service {
			continue
		}
		if server == replica.Server {
			listed = true
			serving = serving || !r.GetLocalDraining()
		}
		for _, u := range r.GetUpstreams() {
			if u.GetServerId() == replica.Server {
				listed = true
				serving = serving || !u.GetDraining()
			}
		}
	}
	return listed, serving
}

func hostOf(address string) string {
	for i := len(address) - 1; i >= 0; i-- {
		if address[i] == ':' {
			return address[:i]
		}
	}
	return address
}

// ReplicaRestored verifies that every affected ingress lists this replica
// again after its drain. A missing or stale reply cannot prove restoration.
func (k *Keeper) ReplicaRestored(ctx context.Context, ref resource.Ref, server string) bool {
	if err := k.Refresh(ctx); err != nil {
		return false
	}
	routes := k.routesOf(ref.Scope, ref.Name)
	for i := range routes {
		route := &routes[i]
		for _, ingress := range route.Ingress {
			a, ok := k.Agents.Balancer(ingress)
			if !ok {
				return false
			}
			s, err := a.FleetStatus(ctx)
			if err != nil {
				return false
			}
			if !slices.ContainsFunc(s.GetUpstreams(), func(u *agentv1.FleetUpstreamStatus) bool {
				return u.GetEnvironment() == ref.Scope && u.GetName() == route.Name && cmp.Or(u.GetServerId(), ingress) == server && !u.GetDraining() && u.GetHealthy()
			}) {
				return false
			}
		}
	}
	return true
}
