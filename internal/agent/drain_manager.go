// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/agent/pageout"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/agent/system"
	"github.com/dockwell/dockwell/internal/delivery"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
)

// The binding hooks must exist before the first deploy. They record identity,
// never log contents. Network exclusions also serve pre-approval probes.
type drainManager struct {
	ctx               context.Context
	dir, server, host string
	control           func() string
	docker            *docker.Client
	store             *desired.Store
	archive           *logs.Archive
	panel             *logs.Reader
	health            HealthReporter
	samples           *sampling.Loop
	// system reads the journal and /var/log/messages, and access turns the
	// ingress's access log on and off, for a server's own sources.
	system *system.Reader
	access AccessLogs
	// accessFile is the access log, while a drain here has it on, and
	// accessAt when the ingress last said so. accessMarked says a drain
	// turned it on, as the mark on disk says across a restart.
	accessMu     sync.Mutex
	accessFile   string
	accessAt     time.Time
	accessMarked bool
	// accessWanted says a grant here sends the access log; accessRetry turns
	// it off again later, after a cleanup that failed.
	accessWanted bool
	accessRetry  *time.Timer
	// released is the record of releases while a grant reads strangers
	// (readStrangers), and started when this agent started, its floor when
	// it can't be read.
	touchMu        sync.Mutex
	released       *releasedRecord
	readsStrangers bool
	started        int64

	mu          sync.Mutex
	allowed     map[string]bool
	statuses    map[string]*v.DrainStatus
	metrics     map[string]*v.DrainMetrics
	metricsOnly map[string]bool
	// share is each metrics drain's room, from the drains granted now
	// (drain.Share), and granted says whether any is.
	share        int
	granted      bool
	bounds, mesh []string
	meshReady    bool

	// Probes and workers share the same byte limit and compressor.
	memory     drain.Memory
	zip        drain.Compressor
	replace    sync.Mutex
	generation uint64
	empty      bool
	// bindings counts each binding's write and removal twice, before and
	// after, under bindMu: odd while one is under way. A sample stamped
	// with it is checked against it when it's folded (stamp).
	bindMu   sync.Mutex
	bindings atomic.Uint64
	// run names this agent run, in each binding it writes.
	run string
	// kept removes, at their expiry, grants a failed install left on disk.
	kept *time.Timer
	*drainRuntime
}

// Allocated under replace only for a grant. A worker may access these fields
// until it is joined. The last removal drops the runtime as a unit.
type drainRuntime struct {
	reader  logs.ExportReader
	watch   drainWatch
	api     map[string]bool // drain/container slot -> TTY framing
	reading sync.Mutex
	stop    context.CancelFunc
	active  context.Context
	workers sync.WaitGroup
	running map[string]*drainWorker
	expiry  *time.Timer
}

// Each authorization owns its cancellation, including any private probe.
type drainWorker struct {
	grant  drain.Grant
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
}

func (d *drainManager) start(g drain.Grant) {
	ctx, cancel := context.WithCancel(d.active)
	w := &drainWorker{grant: g, ctx: ctx, cancel: cancel, done: make(chan struct{})}
	d.running[g.ID] = w
	d.workers.Go(func() {
		defer close(w.done)
		d.runDrain(ctx, g)
	})
}

type drainSnapshot struct {
	Expires int64
	Control []string
	Grants  []drain.Grant
	// More holds the grants an agent from before slice 2 can't send as they
	// mean. It reads Grants alone, and a snapshot it writes has no More, so
	// what it revoked stays revoked.
	More []drain.Grant `json:",omitempty"`
	// Third holds the grants an agent from before slice 3 can't send as they
	// mean, as Datadog's, syslog's and JSON lines' are, which it would read
	// in More. It reads Grants and More alone.
	Third []drain.Grant `json:",omitempty"`
	// Fourth holds the grants of a server's own sources, which an agent from
	// before slice 4a can't send: it reads Grants, More and Third alone.
	Fourth []drain.Grant `json:",omitempty"`
}

func newDrains(ctx context.Context, cfg Config) *drainManager {
	cache, ok := cfg.Desired.(*desired.Store)
	if !ok || cfg.Docker == nil || cfg.RunControl == nil || cfg.Dir == "" {
		return nil
	}
	d := &drainManager{ctx: ctx, dir: cfg.Dir, server: cfg.Identity.ServerID, host: cfg.Identity.ServerName, control: cfg.Identity.URL, docker: cfg.Docker, store: cache, health: cfg.Health, samples: cfg.samples, system: cfg.System, access: cfg.AccessLogs}
	d.meshReady = cfg.Mesh == nil
	d.run = rand.Text()
	if cfg.samples != nil {
		cfg.samples.StampWith(d.stamp)
	}
	cfg.RunControl.Bind = d.bind
	cfg.RunControl.Unbind = d.unbind
	if rd, ok := cfg.Logs.(*logs.Reader); ok && rd.Archive != nil {
		d.panel = rd
		d.archive = rd.Archive
		rd.Archive.Bind = d.archiveBinding
	}
	d.started = time.Now().UnixNano()
	d.boot(cfg.Mesh != nil)
	return d
}

// boot takes up what the agent's disk holds as it starts: the grants, while
// they last, and the access log as they want it, which a grant that expired
// while the agent was down leaves to turn off (ADR 0141 slice 4a).
func (d *drainManager) boot(mesh bool) {
	if _, err := os.Stat(d.path("access")); err == nil {
		d.accessMarked = true
	}
	defer d.reconcileAccess()
	if _, err := os.Stat(d.path("")); errors.Is(err, os.ErrNotExist) {
		d.empty = true
		return
	}
	var snap drainSnapshot
	if d.loadSnapshot(&snap) == nil {
		if snap.Expires > time.Now().Unix() {
			if mesh {
				d.meshReady = d.store.OpenLocal(d.path("mesh"), "mesh", d.server, &d.mesh) == nil
			}
			_ = d.install(snap)
		} else {
			d.removeSnapshot()
		}
	}
}
func (d *drainManager) path(name string) string { return filepath.Join(d.dir, "drains", name) }

// stamp is the bindings' count, plus 2 so it's never zero. A container's
// figures in a sample stamped with it are its binding's only when that
// binding was written in an earlier run, or finished before the count
// reached the stamp's.
func (d *drainManager) stamp() uint64 { return d.bindings.Load() + 2 }

// before says a binding was written before a sample stamped stamp was taken.
// A write raises the count once before it (to Written) and once after, so a
// sample stamped mid-write has Written+2 and isn't before it: what it read
// may be the old binding's.
func (d *drainManager) before(b *drainBinding, stamp uint64) bool {
	return b.Run != d.run || b.Written+2 < stamp
}

// changeBinding writes or removes a binding between two counts, so a
// sample taken around it is never read against it.
func (d *drainManager) changeBinding(change func() error) error {
	d.bindMu.Lock()
	defer d.bindMu.Unlock()
	d.bindings.Add(1)
	defer d.bindings.Add(1)
	return change()
}

// slice is the first slice whose agent sends a grant as it means: 1 for
// container logs alone to OTLP over HTTP or Loki, 2 for metrics or gRPC, 3
// for Datadog, syslog and JSON lines, 4 for a server's own sources (slice 4a),
// whatever it sends them to. A grant goes in the part of the grant
// file the agents of its slice read, so a downgraded agent sends nothing it
// shouldn't.
func slice(g drain.Grant) int {
	if drain.OnServers(g.Spec.GetSources()) {
		return 4
	}
	c := g.Connection
	if c.GetDatadog() != nil || c.GetSyslog() != nil || c.GetHttpsJson() != nil {
		return 3
	}
	src := g.Spec.GetSources()
	if (len(src) == 0 || slices.Equal(src, []string{drain.SourceLogs})) && !drain.GRPC(c) {
		return 1
	}
	return 2
}

// stopSnapshotWrite, set by a test, stops a snapshot's write.
var stopSnapshotWrite func() bool

// saveSnapshot seals every grant in the one file, grant, written whole or
// not at all: the compatible ones in Grants, which an agent from before
// slice 2 reads, and the rest in More, which it passes over.
func (d *drainManager) saveSnapshot(snap drainSnapshot) error {
	all := slices.Concat(snap.Grants, snap.More, snap.Third, snap.Fourth)
	snap.Grants, snap.More, snap.Third, snap.Fourth = nil, nil, nil, nil
	for _, g := range all {
		switch slice(g) {
		case 1:
			snap.Grants = append(snap.Grants, g)
		case 2:
			snap.More = append(snap.More, g)
		case 3:
			snap.Third = append(snap.Third, g)
		default:
			snap.Fourth = append(snap.Fourth, g)
		}
	}
	if stopSnapshotWrite != nil && stopSnapshotWrite() {
		return errors.New("stopped")
	}
	return d.store.SealLocal(d.path("grant"), "grant", d.server, snap)
}

// loadSnapshot reads every grant from grant.
func (d *drainManager) loadSnapshot(snap *drainSnapshot) error {
	var got drainSnapshot
	if err := d.store.OpenLocal(d.path("grant"), "grant", d.server, &got); err != nil {
		return err
	}
	got.Grants, got.More, got.Third, got.Fourth = slices.Concat(got.Grants, got.More, got.Third, got.Fourth), nil, nil, nil
	*snap = got
	return nil
}

// keepOnly leaves on disk the grants that are both there and in grants, as
// they were: an install that failed never brings back a grant it took away,
// nor loses one it kept, for a restart while the control plane is away.
func (d *drainManager) keepOnly(grants []drain.Grant) {
	var old drainSnapshot
	if err := d.loadSnapshot(&old); err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			d.removeSnapshot()
		}
		return
	}
	kept := slices.DeleteFunc(slices.Clone(old.Grants), func(g drain.Grant) bool {
		return !slices.ContainsFunc(grants, func(n drain.Grant) bool {
			return n.ID == g.ID && n.Legacy == g.Legacy && proto.Equal(n.Spec, g.Spec) && proto.Equal(n.Connection, g.Connection)
		})
	})
	switch {
	case len(kept) == len(old.Grants):
	case len(kept) == 0:
		d.removeSnapshot()
	default:
		old.Grants = kept
		if d.saveSnapshot(old) != nil {
			d.removeSnapshot()
		}
	}
}

// expireKept removes, at their expiry, the grants a failed install kept on
// disk, unless another install came since.
func (d *drainManager) expireKept(gen uint64) {
	var kept drainSnapshot
	if d.loadSnapshot(&kept) != nil {
		return
	}
	d.kept = time.AfterFunc(time.Until(time.Unix(kept.Expires, 0)), func() {
		d.replace.Lock()
		defer d.replace.Unlock()
		if gen == d.generation {
			d.removeSnapshot()
		}
	})
}

func (d *drainManager) removeSnapshot() {
	_ = os.Remove(d.path("grant"))
}

// A refused key stops the whole drain on this server, its logs and its
// metrics alike, until the connection changes or a check that sends what the
// drain sends passes with it (ADR 0141 section 5).
type drainStop struct{ Revision int64 }

func (d *drainManager) stopped(g drain.Grant) bool {
	var s drainStop
	data, err := os.ReadFile(d.path(g.ID + ".stop"))
	return err == nil && json.Unmarshal(data, &s) == nil && s.Revision == g.Spec.GetConnectionRevision()
}

func (d *drainManager) stopDrain(g drain.Grant) error {
	data, err := json.Marshal(drainStop{Revision: g.Spec.GetConnectionRevision()})
	if err != nil {
		return err
	}
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(d.path(""), ".stop-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), d.path(g.ID+".stop"))
}

func (d *drainManager) close() {
	d.replace.Lock()
	defer d.replace.Unlock()
	if d.kept != nil {
		d.kept.Stop()
		d.kept = nil
	}
	d.stopWorkers()
	d.accessMu.Lock()
	if d.accessRetry != nil {
		d.accessRetry.Stop()
		d.accessRetry = nil
	}
	d.accessMu.Unlock()
}

// Workers release their own batches. The shared reader and compressor
// outlive a single worker, including one stopped on authentication.
func (d *drainManager) stopWorkers() {
	if d.drainRuntime == nil {
		return
	}
	if d.expiry != nil {
		d.expiry.Stop()
		d.expiry = nil
	}
	d.running = nil
	if d.stop != nil {
		d.stop()
		d.workers.Wait()
		d.watch.join()
		d.stop = nil
	}
	d.active = nil
	d.reader.Close()
	d.zip.Reset()
}

func (d *drainManager) grant(key *delivery.Key, g *a.DrainGrant) error {
	snap := drainSnapshot{Expires: g.GetExpires(), Control: g.GetControlAddresses()}
	if !drain.Admits(len(g.GetDesired())) {
		return errors.New("invalid log export grant")
	}
	for _, want := range g.GetDesired() {
		ref := want.GetResource()
		id := ref.GetName()
		if slices.ContainsFunc(snap.Grants, func(g drain.Grant) bool { return g.ID == id }) || !safeDrainID(id) || ref.GetKind() != "drain" || ref.GetScope() != d.server {
			return errors.New("invalid log export identity")
		}
		values, err := key.Open(d.server, resource.Ref{Kind: "drain", Scope: d.server, Name: id}, want.GetSpec())
		if err != nil {
			return err
		}
		entry := drain.Grant{ID: id, Spec: &r.DrainSpec{}, Connection: &r.ConnectionSpec{}, Legacy: values["legacy"] == "true"}
		// spec2 holds a grant an agent before slice 2 can't send as meant,
		// such as metrics, spec3 one an agent before slice 3 can't, such as
		// Datadog, and spec4 one of a server's own sources: such an agent
		// finds no spec it reads and refuses the grant.
		spec := values["spec4"]
		if spec == "" {
			spec = values["spec3"]
		}
		if spec == "" {
			spec = values["spec2"]
		}
		if spec == "" {
			spec = values["spec"]
		}
		if err := drain.Unpack(spec, entry.Spec); err != nil {
			return err
		}
		if err := drain.Unpack(values["connection"], entry.Connection); err != nil {
			return err
		}
		clear(values)
		snap.Grants = append(snap.Grants, entry)
	}
	return d.install(snap)
}

func (d *drainManager) install(snap drainSnapshot) (installErr error) {
	d.replace.Lock()
	defer d.replace.Unlock()
	if d.kept != nil {
		d.kept.Stop()
		d.kept = nil
	}
	// Provisioning a server and unsealing the initial histories touches
	// code the steady-state reader never uses. Reclaim those executable
	// pages once the grant burst settles, as for other agent transfers.
	if len(snap.Grants) > 0 {
		defer pageout.Hold()()
	}
	// The access log is on only while a drain here sends it, and the record
	// of releases kept only while one reads strangers.
	d.wantAccess(wantsAccess(snap.Grants, d.server))
	d.readStrangers(slices.ContainsFunc(snap.Grants, func(g drain.Grant) bool {
		return granted(g.Spec, d.server, drain.SourceUnmanagedLogs)
	}))
	// An empty replacement is also sent to servers that have never had a
	// drain. A probe still needs the control exclusions. After a restart,
	// leftover cursors or history must be forgotten even without a grant.
	if len(snap.Grants) == 0 && d.drainRuntime == nil && d.empty {
		d.mu.Lock()
		d.bounds = snap.Control
		d.mu.Unlock()
		return nil
	}
	d.empty = false
	if d.drainRuntime == nil {
		d.drainRuntime = &drainRuntime{}
	}
	// A slow agent clock must never keep an older, broader grant alive.
	// Forget is unconditional. A later expiry only shortens to our local cap.
	snap.Expires = min(snap.Expires, time.Now().Add(drain.GrantLife).Unix())
	d.generation++
	gen := d.generation
	defer func() {
		if installErr != nil {
			d.wantAccess(false)
			d.stopWorkers()
			d.drainRuntime = nil
			d.keepOnly(snap.Grants)
			d.expireKept(gen)
			d.mu.Lock()
			d.allowed, d.statuses = nil, nil
			d.mu.Unlock()
			if d.panel != nil {
				d.panel.Exporting(false)
			}
		}
	}()
	if d.expiry != nil {
		d.expiry.Stop()
	}
	same := len(d.running) > 0 && len(d.running) == len(snap.Grants)
	for id, w := range d.running {
		if slices.ContainsFunc(snap.Grants, func(g drain.Grant) bool {
			return g.ID == id && g.Legacy == w.grant.Legacy && proto.Equal(g.Spec, w.grant.Spec) && proto.Equal(g.Connection, w.grant.Connection)
		}) {
			continue
		}
		same = false
		w.cancel()
		<-w.done
		delete(d.running, id)
		d.reading.Lock()
		maps.DeleteFunc(d.api, func(slot string, _ bool) bool { return strings.HasPrefix(slot, id+"/") })
		d.reading.Unlock()
	}
	if same {
		d.mu.Lock()
		d.bounds = slices.Clone(snap.Control)
		d.mu.Unlock()
		return d.renew(snap, gen)
	}
	if len(d.running) == 0 {
		d.stopWorkers()
		d.api = nil
	}
	if d.panel != nil {
		d.panel.Exporting(len(snap.Grants) > 0)
	}
	if len(snap.Grants) == 0 {
		d.removeSnapshot()
	}
	d.mu.Lock()
	d.allowed = nil
	maps.DeleteFunc(d.statuses, func(id string, _ *v.DrainStatus) bool { return d.running[id] == nil })
	if len(snap.Grants) != 0 {
		d.allowed = map[string]bool{}
		if d.statuses == nil {
			d.statuses = map[string]*v.DrainStatus{}
		}
		if d.api == nil {
			d.api = map[string]bool{}
		}
	} else {
		d.statuses, d.metrics = nil, nil
	}
	d.bounds = slices.Clone(snap.Control)
	maps.DeleteFunc(d.metrics, func(id string, _ *v.DrainMetrics) bool { return d.running[id] == nil })
	d.metricsOnly = map[string]bool{}
	shapes := make([]drain.Shape, 0, len(snap.Grants))
	for _, g := range snap.Grants {
		shapes = append(shapes, drain.ShapeOf(g.Spec, g.Connection))
	}
	d.share, d.granted = drain.Share(shapes), len(snap.Grants) > 0
	for _, g := range snap.Grants {
		// Masking history and log reading are for drains of logs alone, and
		// masking for container logs alone.
		if !drain.Reads(g.Spec.GetSources()) {
			d.metricsOnly[g.ID] = true
			continue
		}
		if !drain.Logs(g.Spec.GetSources()) {
			continue
		}
		for _, allow := range g.Spec.GetAllow() {
			if slices.Contains(allow.GetServers(), d.server) {
				d.allowed[allow.GetService()] = true
			}
		}
	}
	// Every drain dials through the exclusions, metrics alone included, so
	// a restart while the control plane is away reads the current ones.
	if d.granted && d.mesh != nil {
		d.meshReady = d.store.SealLocal(d.path("mesh"), "mesh", d.server, d.mesh) == nil
	}
	// Seed a newly approved service only from its authenticated desired
	// record. Older containers cannot borrow the current revision's values.
	if len(d.allowed) > 0 {
		for _, ref := range d.store.Refs() {
			if ref.Kind != "service" {
				continue
			}
			rec, ok, readErr := d.store.Read(ref)
			if readErr == nil && ok && rec.Revision > 0 && rec.Spec != nil && d.allowed[rec.ResourceID] {
				if _, err := d.history(rec.ResourceID); errors.Is(err, os.ErrNotExist) {
					svc := &r.Service{}
					if proto.Unmarshal(rec.Spec, svc) != nil {
						continue
					}
					values := slices.Collect(maps.Values(rec.Values))
					for k, v := range svc.GetApp().GetEnv() {
						if !slices.Contains(svc.GetShownEnv(), k) {
							values = append(values, v)
						}
					}
					// A first grant cannot reconstruct the predecessor of an
					// already rotated secret. Keep this revision as the seed
					// for the next deploy but refuse its own logs.
					seed := secretRevision{Revision: int(rec.Revision), At: time.Now(), Values: values}
					if seed.Revision > 1 {
						seed.Previous = seed.Revision - 1
					}
					if err = d.writeHistory(rec.ResourceID, []secretRevision{seed}); err != nil {
						d.mu.Unlock()
						return err
					}
				}
			}
		}
	}
	err := d.pruneHistory(time.Now())
	d.mu.Unlock()
	if err != nil {
		return err
	}
	files, _ := filepath.Glob(d.path("*.pos"))
	for _, f := range files {
		// A drain's metric position goes once it stops sending metrics.
		if !slices.ContainsFunc(snap.Grants, func(g drain.Grant) bool {
			return f == d.path(g.ID+".pos") || f == metricsPath(d, g.ID) && drain.Metrics(g.Spec.GetSources())
		}) {
			if err := os.Remove(f); err != nil {
				return err
			}
		}
	}
	if len(snap.Grants) == 0 {
		d.drainRuntime = nil
		d.empty = true
		return nil
	}
	return d.renew(snap, gen)
}

func (d *drainManager) renew(snap drainSnapshot, gen uint64) error {
	until := time.Unix(snap.Expires, 0)
	if !until.After(time.Now()) {
		return errors.New("the drain grant expired")
	}
	if err := d.saveSnapshot(snap); err != nil {
		return err
	}
	if d.active == nil {
		d.active, d.stop = context.WithCancel(d.ctx)
		d.running = make(map[string]*drainWorker)
	}
	d.expiry = time.AfterFunc(time.Until(until), func() {
		d.replace.Lock()
		defer d.replace.Unlock()
		if gen != d.generation {
			return
		}
		d.stopWorkers()
		d.removeSnapshot()
		// Nothing reads the access log once the grant is gone.
		d.wantAccess(false)
		d.mu.Lock()
		defer d.mu.Unlock()
		d.allowed = nil
		if d.panel != nil {
			d.panel.Exporting(false)
		}
		for _, st := range d.statuses {
			st.Code = "expired"
		}
	})
	for _, g := range snap.Grants {
		if d.running[g.ID] == nil {
			d.start(g)
		}
	}
	return nil
}

// Report on the existing stats heartbeat. An unplaced server owns no
// drain reporting goroutine, timer or status buffers.
func (d *drainManager) report(send func(*a.ConnectRequest) error) error {
	d.mu.Lock()
	var list []*v.DrainStatus
	for id, st := range d.statuses {
		st = proto.CloneOf(st)
		if m := d.metrics[id]; m != nil {
			st.Metrics = proto.CloneOf(m)
			if d.metricsOnly[id] && st.GetCode() == "sending" {
				st.Code = m.GetCode()
			}
		}
		list = append(list, st)
	}
	for id, m := range d.metrics {
		if d.statuses[id] == nil {
			list = append(list, &v.DrainStatus{Drain: id, Server: d.server, Code: m.GetCode(), LastAccepted: m.GetLastMinute(), Metrics: proto.CloneOf(m)})
		}
	}
	d.mu.Unlock()
	for _, st := range list {
		if err := send(&a.ConnectRequest{Message: &a.ConnectRequest_DrainStatus{DrainStatus: st}}); err != nil {
			return err
		}
	}
	return nil
}

func hostPrefix(ip netip.Addr) netip.Prefix {
	ip = ip.Unmap()
	return netip.PrefixFrom(ip, ip.BitLen())
}

func prefixes(values []string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, value := range values {
		if value == "" {
			continue
		}
		if ip, err := netip.ParseAddr(value); err == nil {
			out = append(out, hostPrefix(ip))
			continue
		}
		p, err := netip.ParsePrefix(value)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, nil
}

// Persist only exclusions, never the mesh's keys. A restart during a
// control outage must not treat the last known peers as external receivers.
func (d *drainManager) updateMesh(m *a.MeshDesired) {
	values := []string{m.GetAddress(), m.GetContainerBlock(), m.GetOverlayRange(), m.GetContainerPool()}
	for _, peer := range m.GetPeers() {
		values = append(values, peer.GetAddress(), peer.GetContainerBlock(), peer.GetOuterAddress())
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	// Checks need the current exclusions even on an unplaced server.
	// Only an offline runner needs to recover them from disk.
	d.mesh = values
	d.meshReady = !d.granted || d.store.SealLocal(d.path("mesh"), "mesh", d.server, values) == nil
}

func (d *drainManager) policy() netguard.DrainPolicy {
	return netguard.DrainPolicy{
		Local: netguard.InterfaceHosts,
		Docker: func(ctx context.Context) ([]netip.Prefix, error) {
			ns, err := d.docker.ListNetworks(ctx)
			if err != nil {
				return nil, err
			}
			var values []string
			for i := range ns {
				for _, cfg := range ns[i].IPAM.Config {
					values = append(values, cfg.Subnet, cfg.Gateway)
				}
			}
			return prefixes(values)
		},
		Mesh: func(context.Context) ([]netip.Prefix, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			if !d.meshReady {
				return nil, netguard.ErrForbidden
			}
			return prefixes(d.mesh)
		},
		Control: func(ctx context.Context) ([]netip.Prefix, error) {
			u, err := url.Parse(d.control())
			if err != nil {
				return nil, err
			}
			ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
			if err != nil || len(ips) == 0 {
				return nil, netguard.ErrForbidden
			}
			d.mu.Lock()
			list, err := prefixes(d.bounds)
			d.mu.Unlock()
			if len(list) == 0 {
				return nil, netguard.ErrForbidden
			}
			for _, ip := range ips {
				list = append(list, hostPrefix(ip))
			}
			return list, err
		},
	}
}

func (c *calls) checkDrain(ctx context.Context, call *a.DrainCheckCall) (*a.DrainCheckResult, error) {
	d := c.cfg.drains
	if d == nil || c.delivery == nil {
		return nil, errors.New("this agent cannot check a log destination")
	}
	values, err := c.delivery.Open(c.server, resource.ProbeRef("drain"), call.GetSealed())
	if err != nil {
		return nil, err
	}
	defer clear(values)
	spec := &r.ConnectionSpec{}
	if err := drain.Unpack(values["connection"], spec); err != nil {
		return nil, err
	}
	result := d.safeProbe(ctx, spec, call.GetMetrics(), call.GetNoLogs())
	d.checked(spec, result, !call.GetNoLogs(), call.GetMetrics())
	return result, nil
}

// drainProbe is the check itself, which a test replaces.
var drainProbe = (*drainManager).probe

// safeProbe runs a connection's check, and turns a panic in it into a failed
// check, so the agent keeps running. It logs the stack here, with no record
// content or secret: the panic's value is left out, as it could hold either.
// This is the one recover around drains: accounting fails loudly in tests.
func (d *drainManager) safeProbe(ctx context.Context, spec *r.ConnectionSpec, metrics, noLogs bool) (result *a.DrainCheckResult) {
	defer func() {
		if p := recover(); p != nil {
			slog.Error("a log destination check failed inside the agent, which keeps running", "panic", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
			result = &a.DrainCheckResult{Code: "internal"}
		}
	}()
	return drainProbe(d, ctx, spec, metrics, noLogs)
}

func (d *drainManager) probe(ctx context.Context, spec *r.ConnectionSpec, metrics, noLogs bool) *a.DrainCheckResult {
	fail := &a.DrainCheckResult{Code: "policy"}
	u, err := url.Parse(drain.Endpoint(spec))
	if err != nil || u.User != nil || u.Scheme != "https" && (u.Scheme != "tls" || spec.GetSyslog() == nil) {
		return fail
	}
	policy := d.policy()
	opts, err := policy.Options(ctx, true)
	if err != nil {
		return fail
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", u.Hostname())
	if err != nil || len(ips) == 0 {
		return fail
	}
	private := false
	for _, ip := range ips {
		if netguard.ForbiddenAtDial(ip, opts) != "" {
			return fail
		}
		private = private || netguard.ForbiddenAtDial(ip, netguard.Options{}) != ""
	}
	// What a worker holds for its connection, the gRPC framing and receipt
	// included.
	conn := drain.TLSBytes + drain.KindBytes(spec)
	if drain.GRPC(spec) {
		conn += drain.H2Bytes + drain.ReceiptInflate
	}
	if !d.memory.Take(conn) {
		return &a.DrainCheckResult{Code: "limit"}
	}
	defer d.memory.Give(conn)
	// A private check may authenticate only against a current, approved
	// grant with exactly these credentials. Keep Private set even after
	// success so another plan still has to request approval.
	var approved context.Context
	if private {
		approved = d.privateGrant(spec)
	}
	if private && approved == nil {
		port := u.Port()
		if port == "" {
			port = "443"
		}
		conn, err := policy.Dialer(true)(ctx, "tcp", net.JoinHostPort(u.Hostname(), port))
		if err != nil {
			return fail
		}
		defer conn.Close()
		cfg := &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}
		if ca := spec.GetSyslog().GetCa(); ca != "" && len(ca) <= drain.MaxSyslogCA {
			cfg.RootCAs = x509.NewCertPool()
			cfg.RootCAs.AppendCertsFromPEM([]byte(ca))
		}
		hs, cancel := context.WithTimeout(ctx, drain.HandshakeTimeout)
		defer cancel()
		if tls.Client(conn, cfg).HandshakeContext(hs) != nil {
			return fail
		}
		return &a.DrainCheckResult{Passed: true, Private: true, Code: "private"}
	}
	if approved != nil {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		stop := context.AfterFunc(approved, cancel)
		defer stop()
		if approved.Err() != nil {
			return fail
		}
	}
	sender := drain.Sender{Spec: spec, Client: drain.ClientFor(spec, policy.Dialer(private)), Zip: &d.zip, Memory: &d.memory, Dial: policy.Dialer(private)}
	defer sender.Client.CloseIdleConnections()
	defer sender.Close()
	result := sender.CheckSources(ctx, !noLogs, metrics)
	if private && result.Sent == 1 {
		result.Code = "accepted"
	}
	return &a.DrainCheckResult{Passed: result.Sent == 1, Private: private, Code: result.Code, Reads: result.Reads, Legacy: result.Legacy}
}

func (d *drainManager) privateGrant(spec *r.ConnectionSpec) context.Context {
	d.replace.Lock()
	defer d.replace.Unlock()
	if d.drainRuntime == nil || d.active == nil || d.active.Err() != nil {
		return nil
	}
	var snap drainSnapshot
	if d.loadSnapshot(&snap) != nil || snap.Expires <= time.Now().Unix() {
		return nil
	}
	for _, g := range snap.Grants {
		if g.Spec.GetPrivateDestination() && proto.Equal(g.Connection, spec) {
			if w := d.running[g.ID]; w != nil {
				return w.ctx
			}
		}
	}
	return nil
}

// A successful check must have received a real acknowledgement with the
// saved key. A private TLS-only probe proves nothing about authentication. It
// clears a drain's stop only when it sent what the drain sends: a check of
// logs alone says nothing of a metrics endpoint's key.
func (d *drainManager) checked(spec *r.ConnectionSpec, result *a.DrainCheckResult, withLogs, withMetrics bool) {
	if !result.GetPassed() || result.GetPrivate() && result.GetCode() != "accepted" {
		return
	}
	d.replace.Lock()
	defer d.replace.Unlock()
	if d.drainRuntime == nil || d.active == nil || d.active.Err() != nil {
		return
	}
	var snap drainSnapshot
	if d.loadSnapshot(&snap) != nil || snap.Expires <= time.Now().Unix() {
		return
	}
	for _, g := range snap.Grants {
		if !proto.Equal(spec, g.Connection) || result.GetPrivate() && !g.Spec.GetPrivateDestination() {
			continue
		}
		if drain.Reads(g.Spec.GetSources()) && !withLogs || drain.Metrics(g.Spec.GetSources()) && !withMetrics {
			continue
		}
		if !d.stopped(g) && !d.legacyStop(g) {
			continue
		}
		if !d.clearAuthStop(g) {
			continue
		}
		d.mu.Lock()
		delete(d.statuses, g.ID)
		delete(d.metrics, g.ID)
		d.mu.Unlock()
		if w := d.running[g.ID]; w != nil {
			w.cancel()
			<-w.done
		}
		d.start(g)
	}
}

// legacyStop reads a stop slice 1 kept in a drain's log position.
func (d *drainManager) legacyStop(g drain.Grant) bool {
	path := d.path(g.ID + ".pos")
	if _, err := os.Stat(path); err != nil || !d.memory.Take(checkpointBytes) {
		return false
	}
	defer d.memory.Give(checkpointBytes)
	var p drainCheckpoint
	return p.load(path, g) == nil && p.Blocked != 0 && p.Blocked == g.Spec.GetConnectionRevision()
}

// clearAuthStop removes a drain's stop, and slice 1's in its log position.
// The temporary checkpoint reservation is released before the worker starts.
func (d *drainManager) clearAuthStop(g drain.Grant) bool {
	if err := os.Remove(d.path(g.ID + ".stop")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return false
	}
	path := d.path(g.ID + ".pos")
	if _, err := os.Stat(path); err != nil {
		return true
	}
	if !d.memory.Take(checkpointBytes) {
		return false
	}
	defer d.memory.Give(checkpointBytes)
	var p drainCheckpoint
	if p.load(path, g) != nil {
		return false
	}
	if p.Blocked == 0 {
		return true
	}
	p.Blocked = 0
	return p.save(path) == nil
}
