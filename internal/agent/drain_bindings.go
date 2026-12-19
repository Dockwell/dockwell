// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/agent/collect"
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
	// CPU starts this binding's first rate. It is used only in this run.
	CPU     *collect.CPUReading `json:",omitempty"`
	Created bool                `json:",omitempty"`
}
type secretRevision struct {
	Revision int
	At       time.Time
	Values   []string
	Previous int
}

func safeDrainID(s string) bool { return s != "" && filepath.Base(s) == s && s != "." && s != ".." }
func (d *drainManager) bindContainer(ctx context.Context, t container.Target, id, image string, env map[string]string, created bool) error {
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
		if d.collector != nil {
			b.CPU = d.collector.BindingCPU(ctx, id, created)
			b.Created = created
		}
		if err := d.store.SealLocal(filepath.Join(d.dir, "bindings", id), "binding", id, b); err != nil {
			// The rename may have succeeded before the directory sync failed.
			d.bindingIndex = nil
			return err
		}
		if d.bindingIndex != nil && !strings.HasPrefix(id, ".") {
			d.indexBinding(id, b.Service)
		}
		return nil
	})
}

// readBinding opens a container's binding, as long as it's no bigger than
// any real one: a bigger file is damaged, and isn't read.
func (d *drainManager) readBinding(id string, b *drainBinding) error {
	return d.store.OpenLocalAtMost(filepath.Join(d.dir, "bindings", id), "binding", id, drain.MaxBindingFile, b)
}

func (d *drainManager) unbind(id string) {
	if safeDrainID(id) {
		_ = d.changeBinding(func() error {
			err := os.Remove(filepath.Join(d.dir, "bindings", id))
			if err == nil || errors.Is(err, fs.ErrNotExist) {
				delete(d.bindingIndex, id)
				d.bindingIndexFull = false
			}
			return err
		})
	}
}

// The index has a fixed bound independent of any plan. An inventory that
// exceeds it uses a streaming file scan until an unbind can make it fit.
// Callers hold bindMu, so the index cannot disagree with a completed write.
const (
	maxIndexedBindings = 2048
	maxBindingIDBytes  = 128
)

func (d *drainManager) indexBinding(id, service string) {
	_, exists := d.bindingIndex[id]
	if len(id) > maxBindingIDBytes || len(service) > maxBindingIDBytes ||
		(len(d.bindingIndex) == maxIndexedBindings && !exists) {
		d.bindingIndex, d.bindingIndexFull = nil, true
		return
	}
	d.bindingIndex[strings.Clone(id)] = strings.Clone(service)
}

// loadBindingIndex reads old bindings once, when metrics first need the
// index. An empty service means an unreadable binding whose owner is unknown.
func (d *drainManager) loadBindingIndex() {
	d.bindingIndex = map[string]string{}
	if !d.walkBindingFiles(func(id string) bool {
		var b drainBinding
		err := d.readBinding(id, &b)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			d.indexBinding(id, "")
		case b.Container == id && b.Server == d.server:
			d.indexBinding(id, b.Service)
		}
		return !d.bindingIndexFull
	}) {
		d.bindingIndex = nil
	}
}

// walkBindingFiles visits each binding without retaining the directory listing.
// It returns false if the read failed or the visitor stopped it early.
func (d *drainManager) walkBindingFiles(visit func(id string) bool) bool {
	f, err := os.Open(filepath.Join(d.dir, "bindings"))
	if err != nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	defer f.Close()
	for {
		entries, err := f.ReadDir(32)
		for _, e := range entries {
			id := e.Name()
			// A crash can leave the store's hidden temporary files.
			if !strings.HasPrefix(id, ".") && safeDrainID(id) && e.Type().IsRegular() && !visit(id) {
				return false
			}
		}
		if err != nil {
			return errors.Is(err, io.EOF)
		}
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
	// service's containers for app logs alone.
	if !drain.Logs(spec.GetSources()) || len(spec.GetAllow()) == 0 {
		return out, "", nil
	}
	all, err := d.docker.ListContainers(ctx, nil)
	if err != nil {
		return nil, "docker", err
	}
	code := ""
	allowed := map[string]*r.DrainAllow{}
	labels := map[string]string{}
	for _, a := range spec.GetAllow() {
		if slices.Contains(a.GetServers(), d.server) && a.GetService() != "" {
			allowed[a.GetService()] = a
			labels[docker.Project(a.GetEnvironment())+"/"+a.GetServiceName()] = a.GetService()
		}
	}
	claims := map[string]int{}
	var candidates []drainSource
	seen.live = make(map[string]bool, len(all))
	seen.archived = map[string]bool{}
	ambiguous := false
	slot := func(id string, n int) string { return id + "/" + replica(max(1, n)) }
	for i := range all {
		c := &all[i]
		if !safeDrainID(c.ID) {
			continue
		}
		seen.live[c.ID] = true
		var b drainBinding
		err := d.readBinding(c.ID, &b)
		// A foreign container normally has no binding. A missing binding
		// for a previously read source is an ambiguous inventory.
		if err != nil && (seen.tracked[c.ID] != nil || !errors.Is(err, fs.ErrNotExist)) {
			ambiguous = true
		}
		if err == nil && b.Container == c.ID && b.matches(allowed[b.Service], d.server) {
			candidates = append(candidates, drainSource{drainBinding: b, allow: allowed[b.Service]})
			claims[slot(b.Service, b.Replica)]++
			continue
		}
		if id := labels[c.Labels[docker.LabelProject]+"/"+c.Labels[docker.LabelService]]; id != "" {
			code = "unbound"
			n, _ := strconv.Atoi(c.Labels[docker.LabelNumber])
			claims[slot(id, n)]++
		}
	}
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
	return out, code, nil
}
