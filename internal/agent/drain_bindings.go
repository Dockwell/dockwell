// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/agent/logs"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// A Docker label can veto a match (a duplicate claimant) but cannot create one.
type drainBinding struct {
	Container, Server, Service, Environment, Name, Image, Change string
	Revision, Replica                                            int
	// Run and Written say when it was written: the agent run, and the
	// bindings' count as it was (drainManager.stamp). A sample taken before
	// it was written, or a rate across it, isn't this binding's.
	Run     string `json:",omitempty"`
	Written uint64 `json:",omitempty"`
}
type secretRevision struct {
	Revision int
	At       time.Time
	Values   []string
	Previous int
}

func safeDrainID(s string) bool { return s != "" && filepath.Base(s) == s && s != "." && s != ".." }
func (d *drainManager) bind(ctx context.Context, t container.Target, id, image string, env map[string]string) error {
	dep := resource.DeployOf(ctx)
	if dep.ResourceID == "" || !safeDrainID(id) || !safeDrainID(dep.ResourceID) {
		return nil
	}
	b := drainBinding{Container: id, Server: d.server, Service: dep.ResourceID, Environment: t.Scope, Name: t.Service, Image: image, Revision: dep.Revision, Change: dep.Change, Replica: max(t.Number, 1)}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.allowed[b.Service] && dep.Revision > 0 {
		if err := d.rememberSecrets(b, slices.Concat(slices.Collect(maps.Values(resource.ValuesFrom(ctx))), slices.Collect(maps.Values(env))), time.Now()); err != nil {
			return err
		}
	}
	return d.changeBinding(func() error {
		b.Run, b.Written = d.run, d.bindings.Load()
		return d.store.SealLocal(filepath.Join(d.dir, "bindings", id), "binding", id, b)
	})
}

// readBinding opens a container's binding, as long as it's no bigger than
// any real one: a bigger file is damaged, and isn't read.
func (d *drainManager) readBinding(id string, b *drainBinding) error {
	return d.store.OpenLocalAtMost(filepath.Join(d.dir, "bindings", id), "binding", id, drain.MaxBindingFile, b)
}

func (d *drainManager) unbind(id string) {
	if safeDrainID(id) {
		_ = d.changeBinding(func() error { return os.Remove(filepath.Join(d.dir, "bindings", id)) })
		d.release(id)
	}
}

func (d *drainManager) archiveBinding(id, dir string) error {
	if !safeDrainID(id) {
		return nil
	}
	var b drainBinding
	if err := d.readBinding(id, &b); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return d.store.SealLocal(filepath.Join(dir, "binding"), "archive", id[:min(12, len(id))], b)
}

func (d *drainManager) history(service string) ([]secretRevision, error) {
	var h []secretRevision
	path := filepath.Join(d.dir, "masking", service)
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > 256<<10 {
		return nil, errors.New("invalid sealed masking history")
	}
	err = d.store.OpenLocal(path, "masking", service, &h)
	return h, err
}

func (d *drainManager) writeHistory(service string, h []secretRevision) error {
	path := filepath.Join(d.dir, "masking", service)
	for len(h) > 0 {
		data, err := json.Marshal(h)
		if err != nil {
			return err
		}
		if len(data)+28 <= 256<<10 {
			return d.store.SealLocal(path, "masking", service, h)
		}
		h = h[1:]
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (d *drainManager) rememberSecrets(b drainBinding, values []string, now time.Time) error {
	h, err := d.history(b.Service)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if slices.ContainsFunc(h, func(v secretRevision) bool { return v.Revision == b.Revision }) {
		return nil
	}
	v := secretRevision{Revision: b.Revision, Values: values, At: now}
	if len(h) > 0 {
		v.Previous = h[len(h)-1].Revision
	}
	h = append(h, v)
	h = h[max(0, len(h)-8):]
	if err := d.writeHistory(b.Service, h); err != nil {
		return err
	}
	return d.pruneHistory(now)
}

func (d *drainManager) pruneHistory(now time.Time) error {
	dir := filepath.Join(d.dir, "masking")
	for {
		files, err := os.ReadDir(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		var size int64
		var oldest string
		var first time.Time
		for _, f := range files {
			name := f.Name()
			if !d.allowed[name] {
				if err := os.Remove(filepath.Join(dir, name)); err != nil {
					return err
				}
				continue
			}
			h, err := d.history(name)
			if err != nil {
				return err
			}
			n := len(h)
			h = slices.DeleteFunc(h, func(v secretRevision) bool { return now.Sub(v.At) > 30*24*time.Hour })
			if len(h) != n {
				if err := d.writeHistory(name, h); err != nil {
					return err
				}
			}
			if len(h) == 0 {
				continue
			}
			info, err := f.Info()
			if err != nil {
				return err
			}
			size += info.Size()
			if oldest == "" || h[0].At.Before(first) {
				oldest, first = name, h[0].At
			}
		}
		if size <= 4<<20 {
			return nil
		}
		h, err := d.history(oldest)
		if err != nil {
			return err
		}
		if err := d.writeHistory(oldest, h[1:]); err != nil {
			return err
		}
	}
}

func (d *drainManager) matcher(b drainBinding) (*drain.Masker, error) {
	h, err := d.history(b.Service)
	if err != nil {
		return nil, err
	}
	for i, v := range h {
		if v.Revision != b.Revision || v.Revision < 1 || time.Since(v.At) > 30*24*time.Hour {
			continue
		}
		values := v.Values
		if v.Previous != 0 {
			if i == 0 || h[i-1].Revision != v.Previous || time.Since(h[i-1].At) > 30*24*time.Hour {
				break
			}
			values = slices.Concat(values, h[i-1].Values)
		}
		return drain.NewMasker(values)
	}
	return nil, errors.New("the producing revision cannot be masked")
}

func (b drainBinding) matches(a *r.DrainAllow, server string) bool {
	return b.Server == server && b.Service != "" && b.Service == a.GetService() && b.Environment == a.GetEnvironment() && b.Name == a.GetServiceName() && slices.Contains(a.GetServers(), server)
}

type drainSource struct {
	drainBinding
	allow *r.DrainAllow
	kept  *logs.Kept
	// kind is a server's own source (ADR 0141 slice 4a), or empty for a
	// service's container.
	kind string
}

// Presence is independent of eligibility. Even a stopped container or a
// temporarily unreadable sealed binding must retain its saved position.
type drainInventory struct {
	tracked        map[string]*drainCursor
	live, archived map[string]bool
	incomplete     bool
}

func (seen *drainInventory) trackedArchive(short string) bool {
	for id := range seen.tracked {
		if id[:min(12, len(id))] == short {
			return true
		}
	}
	return false
}

func (d *drainManager) sources(ctx context.Context, spec *r.DrainSpec, seen *drainInventory) ([]drainSource, string, error) {
	out := d.serverSources(spec)
	// Each source reads what its own allowlist names (ADR 0141 slice 4a): a
	// service's containers for app logs alone, strangers where granted (B).
	appLogs := drain.Logs(spec.GetSources())
	strangers := granted(spec, d.server, drain.SourceUnmanagedLogs)
	if (!appLogs || len(spec.GetAllow()) == 0) && !strangers {
		return out, "", nil
	}
	// Docker's list comes one container at a time, each within its share of
	// the charge, as a digest that keeps no label (D).
	// Under the reading lock, as masking's charge is: never both at once.
	if d.drainRuntime != nil {
		d.reading.Lock()
		defer d.reading.Unlock()
	}
	if !d.memory.Take(drain.ListBytes) {
		return nil, "limit", errors.New("no room in the drain budget for Docker's list")
	}
	defer d.memory.Give(drain.ListBytes)
	code := ""
	allowed := map[string]*r.DrainAllow{}
	labels := map[string]string{}
	if appLogs {
		for _, a := range spec.GetAllow() {
			if slices.Contains(a.GetServers(), d.server) && a.GetService() != "" {
				allowed[a.GetService()] = a
				labels[docker.Project(a.GetEnvironment())+"/"+a.GetServiceName()] = a.GetService()
			}
		}
	}
	claims := map[string]int{}
	var candidates []drainSource
	var unmanaged strangerSet
	unmanagedKey := drain.ServerKey(drain.SourceUnmanagedLogs)
	released := d.releasedIDs()
	seen.live = map[string]bool{}
	seen.archived = map[string]bool{}
	ambiguous := false
	slot := func(id string, n int) string { return id + "/" + replica(max(1, n)) }
	err := d.docker.EachContainerDigest(ctx, drain.ListObjectBytes, func(c docker.ContainerDigest) error {
		if !safeDrainID(c.ID) {
			return nil
		}
		if _, ok := released[c.ID]; ok {
			released[c.ID] = true
		}
		tracked := seen.tracked[c.ID]
		if tracked != nil {
			seen.live[c.ID] = true
		}
		if strangers && stranger(&c) && !d.managedNow(c.ID) {
			unmanaged.add(d.unmanagedSource(&c))
			return nil
		}
		if len(allowed) == 0 {
			return nil
		}
		var b drainBinding
		err := d.readBinding(c.ID, &b)
		// A foreign container normally has no binding. A missing binding
		// for a previously read source is an ambiguous inventory, but for
		// a container Dockwell didn't make, which has none.
		if err != nil && (tracked != nil && tracked.Service != unmanagedKey || !errors.Is(err, fs.ErrNotExist)) {
			ambiguous = true
		}
		if err == nil && b.Container == c.ID && b.matches(allowed[b.Service], d.server) {
			seen.live[c.ID] = true
			candidates = append(candidates, drainSource{drainBinding: b, allow: allowed[b.Service]})
			claims[slot(b.Service, b.Replica)]++
			return nil
		}
		if id := labels[c.Project+"/"+c.Service]; id != "" {
			code = "unbound"
			n, _ := strconv.Atoi(c.Number)
			claims[slot(id, n)]++
		}
		return nil
	})
	if errors.Is(err, docker.ErrObjectTooBig) {
		return nil, "limit", err
	}
	if err != nil {
		return nil, "docker", err
	}
	// A whole list: the record of releases keeps the containers still here.
	d.pruneReleased(released)
	for i := range candidates {
		src := &candidates[i]
		if claims[slot(src.Service, src.Replica)] != 1 {
			code = "ambiguous"
			continue
		}
		out = append(out, *src)
	}
	if d.archive != nil {
		for _, a := range allowed {
			kept, complete := d.archive.Inventory(docker.Project(a.GetEnvironment()), a.GetServiceName())
			if !complete {
				seen.incomplete = true
			}
			for _, k := range kept {
				if k.ContainerID == "" {
					seen.incomplete = true
					continue
				}
				seen.archived[k.ContainerID] = true
				var b drainBinding
				if err := d.store.OpenLocalAtMost(k.BindingPath(), "archive", k.ContainerID, drain.MaxBindingFile, &b); err != nil {
					if !errors.Is(err, fs.ErrNotExist) || seen.trackedArchive(k.ContainerID) {
						ambiguous = true
					}
					continue
				}
				if !safeDrainID(b.Container) || !b.matches(a, d.server) || !strings.HasPrefix(b.Container, k.ContainerID) || seen.live[b.Container] {
					continue
				}
				out = append(out, drainSource{drainBinding: b, allow: a, kept: k})
			}
		}
	}
	if ambiguous || seen.incomplete {
		code = "ambiguous"
	}
	out = append(out, unmanaged.list...)
	if unmanaged.over && code == "" {
		code = "unmanaged_limit"
	}
	return out, code, nil
}
