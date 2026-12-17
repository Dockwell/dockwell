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
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/delivery"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
)

type drainManager struct {
	ctx               context.Context
	dir, server, host string
	control           func() string
	docker            *docker.Client
	store             *desired.Store
	archive           *logs.Archive
	zip               drain.Compressor
	reader            logs.ExportReader
	watch             drainWatch
	panel             *logs.Reader
	api               map[string]bool
	reading           sync.Mutex
	replace           sync.Mutex
	stop              context.CancelFunc
	active            context.Context
	workers           sync.WaitGroup
	mu                sync.Mutex
	allowed           map[string]bool
	statuses          map[string]*v.DrainStatus
	bounds            []string
	mesh              []string
	meshReady         bool
	generation        uint64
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
	d.meshReady = cfg.Mesh == nil || cache.OpenLocal(d.path("mesh"), "mesh", d.server, &d.mesh) == nil
	cfg.RunControl.Bind = d.bind
	cfg.RunControl.Unbind = d.unbind
	if rd, ok := cfg.Logs.(*logs.Reader); ok && rd.Archive != nil {
		d.panel = rd
		d.archive = rd.Archive
		rd.Archive.Bind = d.archiveBinding
	}
	var snap drainSnapshot
	if cache.OpenLocal(d.path("grant"), "grant", d.server, &snap) == nil {
		if snap.Expires > time.Now().Unix() {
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
	if d.stop != nil {
		d.stop()
		d.workers.Wait()
	}
}

func (d *drainManager) grant(key *delivery.Key, g *a.DrainGrant) error {
	snap := drainSnapshot{Expires: g.GetExpires(), Control: g.GetControlAddresses()}
	if !drain.Admits(len(g.GetDesired())) || snap.Expires > time.Now().Add(drain.GrantLife+time.Minute).Unix() {
		return errors.New("invalid log export grant")
	}
	for _, want := range g.GetDesired() {
		ref := want.GetResource()
		id := ref.GetName()
		if !safeDrainID(id) || ref.GetKind() != "drain" || ref.GetScope() != d.server {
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

func (d *drainManager) install(snap drainSnapshot) error {
	d.replace.Lock()
	defer d.replace.Unlock()
	if d.stop != nil {
		d.stop()
		d.workers.Wait()
	}
	if d.panel != nil {
		d.panel.Exporting(len(snap.Grants) > 0)
	}
	d.api = map[string]bool{}
	d.generation++
	gen := d.generation
	if err := os.Remove(d.path("grant")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	d.mu.Lock()
	d.allowed = map[string]bool{}
	d.statuses = map[string]*v.DrainStatus{}
	d.bounds = slices.Clone(snap.Control)
	for _, g := range snap.Grants {
		for _, allow := range g.Spec.GetAllow() {
			if slices.Contains(allow.GetServers(), d.server) {
				d.allowed[allow.GetService()] = true
			}
		}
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
					if err = d.rememberSecrets(drainBinding{Service: rec.ResourceID, Revision: int(rec.Revision)}, values, time.Now()); err != nil {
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
		return nil
	}
	until := time.Unix(snap.Expires, 0)
	if !until.After(time.Now()) || until.After(time.Now().Add(drain.GrantLife+time.Minute)) {
		return errors.New("the drain grant expired")
	}
	if err := d.store.SealLocal(d.path("grant"), "grant", d.server, snap); err != nil {
		return err
	}
	ctx, cancel := context.WithDeadline(d.ctx, until)
	d.stop = cancel
	d.active = ctx
	context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return
		}
		d.replace.Lock()
		defer d.replace.Unlock()
		if gen != d.generation {
			return
		}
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
		d.workers.Go(func() { d.runDrain(ctx, g) })
	}
	return nil
}

func (d *drainManager) report(ctx context.Context, send func(*a.ConnectRequest) error) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	for {
		d.mu.Lock()
		var list []*v.DrainStatus
		for _, st := range d.statuses {
			list = append(list, proto.CloneOf(st))
		}
		d.mu.Unlock()
		for _, st := range list {
			if send(&a.ConnectRequest{Message: &a.ConnectRequest_DrainStatus{DrainStatus: st}}) != nil {
				return
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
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
	d.mesh = values
	d.meshReady = d.store.SealLocal(d.path("mesh"), "mesh", d.server, values) == nil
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
	if result.GetPassed() && !result.GetPrivate() {
		d.unblock(spec)
	}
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
	if private {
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
	sender := drain.Sender{Spec: spec, Client: drain.Client(policy.Dialer(false)), Zip: &d.zip}
	defer sender.Client.CloseIdleConnections()
	result := sender.Check(ctx)
	return &a.DrainCheckResult{Passed: result.Sent == 1, Code: result.Code, Reads: result.Reads, Legacy: result.Legacy}
}

// unblock releases an authentication stop only for the exact connection
// that passed. A probe typed with a different key cannot resume an export.
func (d *drainManager) unblock(spec *r.ConnectionSpec) {
	d.replace.Lock()
	defer d.replace.Unlock()
	var snap drainSnapshot
	if d.store.OpenLocal(d.path("grant"), "grant", d.server, &snap) != nil || snap.Expires <= time.Now().Unix() {
		return
	}
	for _, g := range snap.Grants {
		if !proto.Equal(spec, g.Connection) {
			continue
		}
		d.mu.Lock()
		blocked := d.statuses[g.ID].GetCode() == "key"
		d.mu.Unlock()
		if !blocked {
			continue
		}
		var p drainCheckpoint
		path := d.path(g.ID + ".pos")
		if p.load(path, g) != nil {
			continue
		}
		p.Blocked = 0
		if p.save(path) != nil {
			continue
		}
		d.mu.Lock()
		delete(d.statuses, g.ID)
		d.mu.Unlock()
		d.workers.Go(func() { d.runDrain(d.active, g) })
	}
}
