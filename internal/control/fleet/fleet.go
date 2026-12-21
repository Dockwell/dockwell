// SPDX-License-Identifier: AGPL-3.0-only

// Package fleet holds the live state of every server: whether its agent is
// connected, what the server is, and its recent stats. Agents' streams
// write to it, and the API reads and watches it.
//
// Stats live only in memory, in a short ring per server for sparklines, and
// come often only while someone watches: agents sample every StatsInterval
// while a watch is open, and every IdleInterval, which is only what their
// streams need to stay open, while none is (ADR 0040).
// What a server is (its inventory and agent build) is also written to the
// store, so an offline server still shows its OS and hardware after a
// restart.
package fleet

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/store"
)

// Tuning.
const (
	// StatsInterval is how often agents send stats while anyone watches the
	// fleet.
	StatsInterval = 5 * time.Second
	// IdleInterval is how often agents send stats while nobody watches: what
	// their streams need to stay open, as the control plane closes one that says
	// nothing for 30 s, with room for two samples to be late, and no more.
	IdleInterval = 10 * time.Second
	// IdleAfter is how long agents go on at StatsInterval once the last watch
	// has closed, so a page that reloads, or a phone that locks for a moment,
	// doesn't slow them down and speed them up again.
	IdleAfter = 30 * time.Second
	// HistoryLength is how many samples are kept per server: 5 min of them at
	// StatsInterval.
	HistoryLength = 60
	// HistoryWindow is how far back the samples kept go: 5 min. A server
	// that stops reporting keeps its last samples, but once it reports
	// again, samples from before a gap this long are dropped, so the
	// history never draws an outage as part of a trend.
	HistoryWindow = HistoryLength * StatsInterval
	// refreshEvery is how often what's known of a server's network is worked out
	// again with nothing new heard, as what's known of it can run out.
	refreshEvery = time.Minute
)

// ErrNotFound reports an unknown server.
var ErrNotFound = errors.New("no such server")

// Update is one change to the fleet.
type Update struct {
	Server  *dockwellv1.Server
	Removed bool
}

type live struct {
	srv       store.Server
	inventory *dockwellv1.ServerInventory
	build     *dockwellv1.BuildInfo
	history   []*dockwellv1.ServerStats // oldest first, at most HistoryLength, within HistoryWindow of the newest
	streams   int
	lastSeen  time.Time
	// connectedAt is when the first of the open streams opened; zero
	// while there are none. A stream that opens alongside, as when the
	// agent moves to a renewed certificate, leaves it alone.
	connectedAt time.Time
	// ingress is what the server last said of its ingress. It is lost with the
	// control plane, as the agent says it again when its stream opens.
	ingress *dockwellv1.IngressStatus
	// held counts a stream that ended as its agent moved to a new one, until the
	// next opens or it runs out.
	held *time.Timer
	// real counts the agent's open streams, without one held for it, and realSince
	// is when the first of them opened: what an outage's end waits on, as a held
	// stream that's never replaced isn't the agent back (ADR 0130).
	real      int
	realSince time.Time
	// dockerUnreadableSince is since when its agent hasn't been able to read
	// Docker, as it last said, on the server's clock. Each stream says it anew.
	dockerUnreadableSince *timestamppb.Timestamp
	// strainedSince is since when its memory or CPU has been above StrainAbove
	// for StrainFor, on the server's clock, and strain which; nil while it isn't.
	strainedSince *timestamppb.Timestamp
	strain        dockwellv1.ServerStrain
	// person is what a person set of its public addresses, with who and when: only
	// that, of what's known of its network, is kept in the store.
	person *dockwellv1.ServerNetwork
	// seen is the public address its agent last connected from, and seenAt when. It
	// goes with its stream, as do outside and domains, which its next stream says anew.
	seen   string
	seenAt time.Time
	// outside is what it last found out for itself beyond its interfaces. Nil
	// until it has said, which an agent from before this never does.
	outside *agentv1.Network
	// outsideReported is cleared when the last real stream closes, even when
	// its network summary is retained for a stream move.
	outsideReported bool
	// domains is what it last said of its routes' domains.
	domains []*dockwellv1.DomainStatus
	// proofs are what each domain's certificate showed. Unlike what's above, they stay
	// when its stream goes, and through a restart.
	proofs map[string]*proof
	// network is what all of that comes to, and refreshed when that was worked out.
	network   *dockwellv1.ServerNetwork
	refreshed time.Time
	// labels are its host's (ADR 0091), as its latest revision has them. The map is
	// replaced whole, never changed in place.
	labels map[string]string
	// cordoned is its host's cordon, and drain the change draining it while that
	// applies (ADR 0118).
	cordoned bool
	drain    string
	// told are who watches for its agent's public addresses changing, one for
	// each stream.
	told map[chan struct{}]struct{}
}

func newLive(s store.Server) *live {
	return &live{srv: s, proofs: map[string]*proof{}, told: map[chan struct{}]struct{}{}}
}

// Hub is the fleet's live state.
type Hub struct {
	db     *store.DB
	logger *slog.Logger
	now    func() time.Time
	// drainsRead is what each applying change drains, read once (ADR 0118).
	drainsRead drainsRead
	// Draining reads which servers drain, beyond a change that applies: a
	// drain whose copies still come off its server (ADR 0147). Set it before
	// the hub runs.
	Draining func(context.Context, *store.Tx) (map[string]string, error)

	// saving keeps a server's proofs landing in the order they were weighed. It's
	// taken before mu, and held across a write to the store, which mu never is.
	saving sync.Mutex

	mu        sync.Mutex
	servers   map[string]*live
	cloud     map[string]*dockwellv1.CloudServer
	control   string
	watchers  map[*watcher]struct{}
	admitting map[string]bool
	// controlMoved signals that the control server's public address may have changed.
	controlMoved chan struct{}

	// watched is whether agents should sample at StatsInterval: while a watch is
	// open, and for idleAfter after the last closes. idleGen tells the timer that
	// slows them down whether a watch has opened since it was set.
	watched   bool
	idleAfter time.Duration
	idleGen   uint64
	// pacing keeps what hears the pace hearing each change in order, each with
	// the pace as it then stands, so the last word is always the latest.
	pacing sync.Mutex
	onPace []func(time.Duration)
}

// HoldAdmission keeps a returning server out of ingress until its stale copies
// are removed. The hold survives a dropped stream during cleanup.
func (h *Hub) HoldAdmission(server string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.admitting == nil {
		h.admitting = make(map[string]bool)
	}
	h.admitting[server] = true
}

// FinishAdmission releases the ingress hold after the engine clears the server.
func (h *Hub) FinishAdmission(server string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.admitting, server)
}

// Admissions is a snapshot of the fleet servers still removing stale copies.
func (h *Hub) Admissions() map[string]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]bool, len(h.admitting))
	for server := range h.admitting {
		out[server] = true
	}
	return out
}

// New loads the servers the store knows.
func New(ctx context.Context, db *store.DB, logger *slog.Logger) (*Hub, error) {
	h := &Hub{db: db, logger: logger, now: time.Now, servers: map[string]*live{}, watchers: map[*watcher]struct{}{}, controlMoved: make(chan struct{}, 1), idleAfter: IdleAfter}
	h.drainsRead.drains = map[string][]string{}
	err := db.View(ctx, func(tx *store.Tx) error {
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		reports, err := tx.ServerReports(ctx)
		if err != nil {
			return err
		}
		labels, err := loadLabels(ctx, tx, logger)
		if err != nil {
			return err
		}
		sched, err := loadScheduling(ctx, tx, logger, &h.drainsRead, h.Draining)
		if err != nil {
			return err
		}
		assets, err := tx.CloudAssets(ctx, "cloud.server")
		if err != nil {
			return err
		}
		h.cloud = map[string]*dockwellv1.CloudServer{}
		for i := range assets {
			a := &assets[i]
			if a.ServerID != "" && a.State == "ready" {
				// Each server says its own provider and ID, which every server receipt
				// with a known ID keeps as text (ADR 0146).
				provider, key := cmp.Or(a.Provider, "hetzner"), a.ProviderKey
				if key == "" && a.ProviderID > 0 {
					key = strconv.FormatInt(a.ProviderID, 10)
				}
				h.cloud[a.ServerID] = &dockwellv1.CloudServer{Provider: provider, Name: a.Name, Location: a.Location, ServerId: a.ServerID, ProviderId: key}
			}
		}
		for i := range servers {
			s := &servers[i]
			l := newLive(*s)
			l.labels = labels[s.ID]
			l.cordoned, l.drain = sched.cordoned[s.ID], sched.drains[s.ID]
			if s.LastSeenAt != nil {
				l.lastSeen = *s.LastSeenAt
			}
			if r, ok := reports[s.ID]; ok {
				l.inventory, l.build = decodeReport(r, logger, s.ID)
			}
			if l.person, err = loadPublicAddress(ctx, tx, logger, s.ID); err != nil {
				return err
			}
			if l.proofs, err = loadProofs(ctx, tx, logger, s.ID); err != nil {
				return err
			}
			h.refreshNetworkLocked(s.ID, l)
			h.servers[s.ID] = l
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("can't load the fleet: %w", err)
	}
	return h, nil
}

// SetControlServer marks the server that runs the control plane.
func (h *Hub) SetControlServer(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.control = id
	h.controlMovedLocked()
}

// ControlServer returns the server that runs the control plane, without
// history, or nil before it is known.
func (h *Hub) ControlServer() *dockwellv1.Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[h.control]
	if !ok {
		return nil
	}
	return h.toProtoLocked(h.control, l, false)
}

// Joined adds a server that has just joined.
func (h *Hub) Joined(s store.Server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.servers[s.ID]; !ok {
		h.servers[s.ID] = newLive(s)
	}
	h.notifyLocked(s.ID, false)
}

// Removed drops a server.
func (h *Hub) Removed(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.admitting, id)
	l, ok := h.servers[id]
	if !ok {
		return
	}
	delete(h.servers, id)
	delete(h.cloud, id)
	if l.held != nil {
		l.held.Stop()
	}
	h.changedLocked(id, false, h.toProtoLocked(id, l, false))
}

// Attach records a connection without any advertised capabilities.
func (h *Hub) Attach(ctx context.Context, srv store.Server, inventory *dockwellv1.ServerInventory, build *dockwellv1.BuildInfo) (func(), error) {
	return h.AttachHello(ctx, srv, &agentv1.Hello{Inventory: inventory, Build: build})
}

// AttachHello records the stream of srv's agent opening with a hello. srv is
// the server as the caller just read it, so a server that joined after the
// hub loaded needs no second read. The returned function records the
// stream closing.
func (h *Hub) AttachHello(ctx context.Context, srv store.Server, hello *agentv1.Hello) (detach func(), err error) {
	inventory, build := hello.GetInventory(), hello.GetBuild()
	id := srv.ID
	now := h.now()
	report := store.ServerReport{AnswersChallenges: hello.GetAnswersChallenges()}
	if report.Inventory, err = proto.Marshal(inventory); err != nil {
		return nil, err
	}
	if report.AgentBuild, err = proto.Marshal(build); err != nil {
		return nil, err
	}
	if err := h.db.Update(ctx, func(tx *store.Tx) error { return tx.SaveServerReport(ctx, id, report, now) }); err != nil {
		return nil, err
	}

	h.mu.Lock()
	l, ok := h.servers[id]
	if !ok {
		l = newLive(srv)
		h.servers[id] = l
	}
	l.inventory, l.build, l.lastSeen = inventory, build, now
	h.refreshNetworkLocked(id, l)
	if l.streams == 0 {
		l.connectedAt = now
		l.dockerUnreadableSince = nil
		l.strainedSince, l.strain = nil, dockwellv1.ServerStrain_SERVER_STRAIN_UNSPECIFIED
	}
	l.streams++
	l.real++
	if l.real == 1 {
		l.realSince = now
	}
	if l.held != nil {
		// The stream it held for has come, so it holds no more.
		l.held.Stop()
		l.held = nil
		l.streams--
	}
	h.notifyLocked(id, true)
	h.mu.Unlock()

	var once sync.Once
	return func() { once.Do(func() { h.detach(id) }) }, nil
}

// Hold has a server go on reading as connected after its stream ends, as its agent
// moves to a new one, as it does each time its certificate is renewed: until the
// next opens, which it does within a second, or for grace, when it reads as gone.
// Call it before the stream's detach.
func (h *Hub) Hold(id string, grace time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[id]
	if !ok || l.held != nil {
		return
	}
	l.streams++
	var held *time.Timer
	held = time.AfterFunc(grace, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if l.held != held || h.servers[id] != l {
			return
		}
		l.held = nil
		h.detachLocked(id, l)
	})
	l.held = held
}

func (h *Hub) detach(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[id]
	if !ok {
		return
	}
	l.real--
	if l.real <= 0 {
		l.real, l.realSince = 0, time.Time{}
		l.outsideReported = false
	}
	h.detachLocked(id, l)
}

func (h *Hub) detachLocked(id string, l *live) {
	l.streams--
	if l.streams == 0 {
		l.connectedAt = time.Time{}
		h.logger.Info("server disconnected", slog.String("server", id), slog.String("name", l.srv.Name))
		// What it said of itself was so while it was connected, and nothing says it
		// still is. Its next stream says it anew.
		l.seen, l.seenAt, l.outside, l.domains = "", time.Time{}, nil, nil
		h.refreshNetworkLocked(id, l)
	}
	h.notifyLocked(id, false)
	// Best effort: the stream is gone, and last_seen only refines the UI.
	go func(at time.Time) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = h.db.Update(ctx, func(tx *store.Tx) error { return tx.TouchServer(ctx, id, at) })
	}(l.lastSeen)
}

// RecordIngress keeps what a server says of its ingress, and tells whoever is
// watching when it changes.
func (h *Hub) RecordIngress(id string, ingress *dockwellv1.IngressStatus) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[id]
	if !ok || proto.Equal(l.ingress, ingress) {
		return
	}
	l.ingress = ingress
	h.notifyLocked(id, false)
}

// RecordDocker keeps since when a server's agent hasn't been able to read Docker,
// as it says with each report of its services' health, and tells whoever is watching
// when that changes. Nil is that it can.
func (h *Hub) RecordDocker(id string, since *timestamppb.Timestamp) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[id]
	if !ok || proto.Equal(l.dockerUnreadableSince, since) {
		return
	}
	l.dockerUnreadableSince = since
	h.notifyLocked(id, false)
}

// Record adds a stats sample from a connected server.
func (h *Hub) Record(id string, stats *dockwellv1.ServerStats) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[id]
	if !ok {
		return
	}
	l.lastSeen = h.now()
	// Samples carry the agent's clock, so the window is measured on it
	// too, and a control plane whose clock differs drops nothing it
	// shouldn't.
	if t := stats.GetTime(); t != nil {
		cutoff := t.AsTime().Add(-HistoryWindow)
		l.history = slices.DeleteFunc(l.history, func(s *dockwellv1.ServerStats) bool {
			return s.GetTime() != nil && !s.GetTime().AsTime().After(cutoff)
		})
	}
	// Nothing else may arrive while a domain's proof runs out.
	if l.lastSeen.Sub(l.refreshed) >= refreshEvery {
		h.refreshNetworkLocked(id, l)
	}
	l.history = append(l.history, stats)
	if over := len(l.history) - HistoryLength; over > 0 {
		l.history = slices.Delete(l.history, 0, over)
	}
	l.strainedSince, l.strain = strainOf(l.history, l.strainedSince, l.strain)
	h.notifyLocked(id, false)
}

// Streaming says, for each server whose agent has a stream open now, when the first
// of its open streams opened. A stream held for an agent moving to a new one isn't
// open, though Servers reads it as connected until the hold ends (ADR 0130).
func (h *Hub) Streaming() map[string]time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]time.Time{}
	for id, l := range h.servers {
		if l.real > 0 {
			out[id] = l.realSince
		}
	}
	return out
}

// List returns every server, oldest first, without history.
func (h *Hub) List() []*dockwellv1.Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.snapshotLocked(false)
}

// Get returns one server with its history.
func (h *Hub) Get(id string) (*dockwellv1.Server, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[id]
	if !ok {
		return nil, fmt.Errorf("server %s: %w", id, ErrNotFound)
	}
	return h.toProtoLocked(id, l, true), nil
}

// watcher is one watch of the fleet. It keeps only which servers changed since it
// last sent, and sends each as it stands when it does, so one that reads slowly,
// as a page over a slow link does, or one that opens as hundreds of agents answer
// a faster pace at once, gets each server's latest state rather than falling
// behind, and what waits for it grows to one entry a server at most.
type watcher struct {
	out  chan Update
	wake chan struct{}
	// pending is each server that changed since the watcher last sent, and order
	// the order they first did. Hub.mu guards both.
	pending map[string]*pending
	order   []string
}

// pending is what a watcher has yet to send of one server.
type pending struct {
	// history sends the server's history too, for a server that has just
	// connected. A watcher that reads slowly misses the samples in between,
	// rather than being sent more as it falls behind.
	history bool
	// removed is the server's last state, once it has gone.
	removed *dockwellv1.Server
}

// Watch returns every server with history, and a channel of changes from
// then on, which closes when ctx is done. While any watch is open, agents
// sample at StatsInterval.
func (h *Hub) Watch(ctx context.Context) ([]*dockwellv1.Server, <-chan Update) {
	w := &watcher{out: make(chan Update), wake: make(chan struct{}, 1), pending: map[string]*pending{}}
	h.mu.Lock()
	snapshot := h.snapshotLocked(true)
	h.watchers[w] = struct{}{}
	h.idleGen++ // a timer set to slow agents down no longer should
	quicken := !h.watched
	h.watched = true
	h.mu.Unlock()
	if quicken {
		h.tellPace()
	}
	go h.send(ctx, w)
	return snapshot, w.out
}

// send sends w what changed, as each server stands when it does, until ctx is done.
func (h *Hub) send(ctx context.Context, w *watcher) {
	defer func() {
		h.mu.Lock()
		delete(h.watchers, w)
		h.unwatchedLocked()
		h.mu.Unlock()
		close(w.out)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.wake:
		}
		h.mu.Lock()
		batch := make([]Update, 0, len(w.order))
		for _, id := range w.order {
			p := w.pending[id]
			if p.removed != nil {
				batch = append(batch, Update{Server: p.removed, Removed: true})
			} else if l, ok := h.servers[id]; ok {
				batch = append(batch, Update{Server: h.toProtoLocked(id, l, p.history)})
			}
		}
		clear(w.pending)
		w.order = w.order[:0]
		h.mu.Unlock()
		for _, u := range batch {
			select {
			case w.out <- u:
			case <-ctx.Done():
				return
			}
		}
	}
}

// SlowDownAfter sets how long agents go on at StatsInterval once the last watch
// has closed, IdleAfter unless set, as a test that watches them slow down needs.
func (h *Hub) SlowDownAfter(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.idleAfter = d
}

// Pace is how often agents should send stats now: StatsInterval while anyone
// watches, IdleInterval while nobody does.
func (h *Hub) Pace() time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.paceLocked()
}

func (h *Hub) paceLocked() time.Duration {
	if h.watched {
		return StatsInterval
	}
	return IdleInterval
}

// OnPace has fn hear the pace each time it changes, with the pace as it stands
// when fn runs, so what fn hears last is always the latest. fn mustn't block.
func (h *Hub) OnPace(fn func(time.Duration)) {
	h.pacing.Lock()
	defer h.pacing.Unlock()
	h.onPace = append(h.onPace, fn)
}

// tellPace tells what hears the pace how it stands now.
func (h *Hub) tellPace() {
	h.pacing.Lock()
	defer h.pacing.Unlock()
	pace := h.Pace()
	for _, fn := range h.onPace {
		fn(pace)
	}
}

// unwatchedLocked notes a watch has gone. Once the last has, agents slow down
// after idleAfter, unless one opens in the meantime.
func (h *Hub) unwatchedLocked() {
	if len(h.watchers) > 0 || !h.watched {
		return
	}
	h.idleGen++
	gen := h.idleGen
	time.AfterFunc(h.idleAfter, func() {
		h.mu.Lock()
		slow := h.idleGen == gen && len(h.watchers) == 0 && h.watched
		if slow {
			h.watched = false
		}
		h.mu.Unlock()
		if slow {
			h.tellPace()
		}
	})
}

func (h *Hub) snapshotLocked(history bool) []*dockwellv1.Server {
	ids := make([]string, 0, len(h.servers))
	for id := range h.servers {
		ids = append(ids, id)
	}
	slices.Sort(ids) // IDs sort by creation time
	out := make([]*dockwellv1.Server, 0, len(ids))
	for _, id := range ids {
		out = append(out, h.toProtoLocked(id, h.servers[id], history))
	}
	return out
}

// notifyLocked tells watchers a server changed. withHistory sends its whole
// history, for a server that has just connected.
func (h *Hub) notifyLocked(id string, withHistory bool) {
	if _, ok := h.servers[id]; !ok {
		return
	}
	h.changedLocked(id, withHistory, nil)
}

// changedLocked notes for each watcher that a server changed, or went, with
// removed its last state, and wakes it. It never waits for a watcher.
func (h *Hub) changedLocked(id string, withHistory bool, removed *dockwellv1.Server) {
	for w := range h.watchers {
		p, ok := w.pending[id]
		if !ok {
			p = &pending{}
			w.pending[id] = p
			w.order = append(w.order, id)
		}
		p.history = p.history || withHistory
		p.removed = removed
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

func (h *Hub) toProtoLocked(id string, l *live, withHistory bool) *dockwellv1.Server {
	s := &dockwellv1.Server{
		Id:            id,
		Name:          l.srv.Name,
		CreateTime:    timestamppb.New(l.srv.CreatedAt),
		Inventory:     l.inventory,
		AgentBuild:    l.build,
		ControlServer: id == h.control,
		Ingress:       l.ingress,
		Network:       l.network,
		Labels:        maps.Clone(l.labels),
		Cordoned:      l.cordoned,
		DrainChangeId: l.drain,
		Cloud:         proto.CloneOf(h.cloud[id]),
	}
	switch {
	case l.streams > 0:
		s.Connection = dockwellv1.Connection_CONNECTION_CONNECTED
		s.ConnectTime = timestamppb.New(l.connectedAt)
		s.DockerUnreadableSince = l.dockerUnreadableSince
		s.StrainedSince, s.Strain = l.strainedSince, l.strain
	case l.inventory != nil:
		s.Connection = dockwellv1.Connection_CONNECTION_UNREACHABLE
	default:
		s.Connection = dockwellv1.Connection_CONNECTION_PENDING
	}
	if !l.lastSeen.IsZero() {
		s.LastSeenTime = timestamppb.New(l.lastSeen)
	}
	if n := len(l.history); n > 0 {
		s.Stats = l.history[n-1]
		if withHistory {
			s.History = slices.Clone(l.history)
		}
	}
	return s
}

func decodeReport(r store.ServerReport, logger *slog.Logger, id string) (*dockwellv1.ServerInventory, *dockwellv1.BuildInfo) {
	inv, build := &dockwellv1.ServerInventory{}, &dockwellv1.BuildInfo{}
	if err := proto.Unmarshal(r.Inventory, inv); err != nil {
		logger.Warn("can't read a server's stored inventory", slog.String("server", id), slog.String("error", err.Error()))
		inv = nil
	}
	if err := proto.Unmarshal(r.AgentBuild, build); err != nil {
		build = nil
	}
	return inv, build
}

// How strain is decided (ADR 0040): above StrainAbove for StrainFor to start,
// and until both are below StrainBelow to end, so a server near the line doesn't
// flip back and forth.
const (
	StrainAbove = 90.0
	StrainBelow = 85.0
	StrainFor   = time.Minute
)

// strainOf decides from a server's samples, oldest first, whether it's strained
// now, and since when: it starts once memory or CPU has been above StrainAbove
// in every sample for StrainFor, from the first of them, and ends once both are
// below StrainBelow. since and strain are what it was.
func strainOf(history []*dockwellv1.ServerStats, since *timestamppb.Timestamp, strain dockwellv1.ServerStrain) (*timestamppb.Timestamp, dockwellv1.ServerStrain) {
	if len(history) == 0 {
		return since, strain
	}
	newest := history[len(history)-1]
	memory, cpu := shares(newest)
	if since != nil {
		if memory < StrainBelow && cpu < StrainBelow {
			return nil, dockwellv1.ServerStrain_SERVER_STRAIN_UNSPECIFIED
		}
		switch {
		case memory > StrainAbove:
			strain = dockwellv1.ServerStrain_SERVER_STRAIN_MEMORY
		case cpu > StrainAbove:
			strain = dockwellv1.ServerStrain_SERVER_STRAIN_CPU
		}
		return since, strain
	}
	for _, kind := range []dockwellv1.ServerStrain{dockwellv1.ServerStrain_SERVER_STRAIN_MEMORY, dockwellv1.ServerStrain_SERVER_STRAIN_CPU} {
		first := -1
		for i := len(history) - 1; i >= 0; i-- {
			m, c := shares(history[i])
			share := m
			if kind == dockwellv1.ServerStrain_SERVER_STRAIN_CPU {
				share = c
			}
			if share <= StrainAbove || history[i].GetTime() == nil {
				break
			}
			first = i
		}
		if first < 0 || newest.GetTime() == nil {
			continue
		}
		start := history[first].GetTime()
		if newest.GetTime().AsTime().Sub(start.AsTime()) >= StrainFor {
			return start, kind
		}
	}
	return nil, dockwellv1.ServerStrain_SERVER_STRAIN_UNSPECIFIED
}

// shares is a sample's memory in use and its CPU, as percentages.
func shares(s *dockwellv1.ServerStats) (memory, cpu float64) {
	if total := s.GetMemoryTotalBytes(); total > 0 {
		memory = float64(s.GetMemoryUsedBytes()) / float64(total) * 100
	}
	return memory, s.GetCpuPercent()
}

// SetCloud tells watchers that the server's cloud enrollment has finished.
func (h *Hub) SetCloud(server *dockwellv1.CloudServer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.cloud[server.GetServerId()] = proto.CloneOf(server)
	h.notifyLocked(server.GetServerId(), false)
}
