// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"maps"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/agent/pageout"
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

	mu           sync.Mutex
	allowed      map[string]bool
	statuses     map[string]*v.DrainStatus
	bounds, mesh []string
	meshReady    bool

	// Probes and workers share the same byte limit and compressor.
	memory     drain.Memory
	zip        drain.Compressor
	replace    sync.Mutex
	generation uint64
	empty      bool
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
}

func newDrains(ctx context.Context, cfg Config) *drainManager {
	cache, ok := cfg.Desired.(*desired.Store)
	if !ok || cfg.Docker == nil || cfg.RunControl == nil || cfg.Dir == "" {
		return nil
	}
	d := &drainManager{ctx: ctx, dir: cfg.Dir, server: cfg.Identity.ServerID, host: cfg.Identity.ServerName, control: cfg.Identity.URL, docker: cfg.Docker, store: cache}
	d.meshReady = cfg.Mesh == nil
	cfg.RunControl.Bind = d.bind
	cfg.RunControl.Unbind = d.unbind
	if rd, ok := cfg.Logs.(*logs.Reader); ok && rd.Archive != nil {
		d.panel = rd
		d.archive = rd.Archive
		rd.Archive.Bind = d.archiveBinding
	}
	if _, err := os.Stat(d.path("")); errors.Is(err, os.ErrNotExist) {
		d.empty = true
		return d
	}
	var snap drainSnapshot
	if cache.OpenLocal(d.path("grant"), "grant", d.server, &snap) == nil {
		if snap.Expires > time.Now().Unix() {
			if cfg.Mesh != nil {
				d.meshReady = cache.OpenLocal(d.path("mesh"), "mesh", d.server, &d.mesh) == nil
			}
			_ = d.install(snap)
		} else {
			_ = os.Remove(d.path("grant"))
		}
	}
	return d
}
func (d *drainManager) path(name string) string { return filepath.Join(d.dir, "drains", name) }
func (d *drainManager) close() {
	d.replace.Lock()
	defer d.replace.Unlock()
	d.stopWorkers()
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
		if err := drain.Unpack(values["spec"], entry.Spec); err != nil {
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
	// Provisioning a server and unsealing the initial histories touches
	// code the steady-state reader never uses. Reclaim those executable
	// pages once the grant burst settles, as for other agent transfers.
	if len(snap.Grants) > 0 {
		defer pageout.Hold()()
	}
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
			d.stopWorkers()
			d.drainRuntime = nil
			_ = os.Remove(d.path("grant"))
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
		if err := os.Remove(d.path("grant")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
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
		d.statuses = nil
	}
	d.bounds = slices.Clone(snap.Control)
	for _, g := range snap.Grants {
		for _, allow := range g.Spec.GetAllow() {
			if slices.Contains(allow.GetServers(), d.server) {
				d.allowed[allow.GetService()] = true
			}
		}
	}
	if len(d.allowed) > 0 && d.mesh != nil {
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
		if !slices.ContainsFunc(snap.Grants, func(g drain.Grant) bool { return f == d.path(g.ID+".pos") }) {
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
	if err := d.store.SealLocal(d.path("grant"), "grant", d.server, snap); err != nil {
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
		_ = os.Remove(d.path("grant"))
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
	for _, st := range d.statuses {
		list = append(list, proto.CloneOf(st))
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
	d.meshReady = len(d.allowed) == 0 || d.store.SealLocal(d.path("mesh"), "mesh", d.server, values) == nil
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
	result := d.probe(ctx, spec)
	d.checked(spec, result)
	return result, nil
}

func (d *drainManager) probe(ctx context.Context, spec *r.ConnectionSpec) *a.DrainCheckResult {
	fail := &a.DrainCheckResult{Code: "policy"}
	u, err := url.Parse(drain.Endpoint(spec))
	if err != nil || u.Scheme != "https" || u.User != nil {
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
	if !d.memory.Take(drain.TLSBytes) {
		return &a.DrainCheckResult{Code: "limit"}
	}
	defer d.memory.Give(drain.TLSBytes)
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
		tlsConn := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
		if tlsConn.HandshakeContext(ctx) != nil {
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
	sender := drain.Sender{Spec: spec, Client: drain.Client(policy.Dialer(private)), Zip: &d.zip, Memory: &d.memory}
	defer sender.Client.CloseIdleConnections()
	result := sender.Check(ctx)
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
	if d.store.OpenLocal(d.path("grant"), "grant", d.server, &snap) != nil || snap.Expires <= time.Now().Unix() {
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
// saved key. A private TLS-only probe proves nothing about authentication.
func (d *drainManager) checked(spec *r.ConnectionSpec, result *a.DrainCheckResult) {
	if !result.GetPassed() || result.GetPrivate() && result.GetCode() != "accepted" {
		return
	}
	d.replace.Lock()
	defer d.replace.Unlock()
	if d.drainRuntime == nil || d.active == nil || d.active.Err() != nil {
		return
	}
	var snap drainSnapshot
	if d.store.OpenLocal(d.path("grant"), "grant", d.server, &snap) != nil || snap.Expires <= time.Now().Unix() {
		return
	}
	for _, g := range snap.Grants {
		if !proto.Equal(spec, g.Connection) || result.GetPrivate() && !g.Spec.GetPrivateDestination() {
			continue
		}
		d.mu.Lock()
		blocked := d.statuses[g.ID].GetCode() == "key"
		d.mu.Unlock()
		if !blocked {
			continue
		}
		if !d.clearAuthStop(g) {
			continue
		}
		d.mu.Lock()
		delete(d.statuses, g.ID)
		d.mu.Unlock()
		if w := d.running[g.ID]; w != nil {
			w.cancel()
			<-w.done
		}
		d.start(g)
	}
}

// Release the temporary checkpoint reservation before restarting this worker
// or attempting to clear another worker's stop.
func (d *drainManager) clearAuthStop(g drain.Grant) bool {
	if !d.memory.Take(checkpointBytes) {
		return false
	}
	defer d.memory.Give(checkpointBytes)
	var p drainCheckpoint
	path := d.path(g.ID + ".pos")
	if p.load(path, g) != nil {
		return false
	}
	p.Blocked = 0
	return p.save(path) == nil
}
