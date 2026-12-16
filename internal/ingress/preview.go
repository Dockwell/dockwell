// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dockwell/dockwell/internal/docker"
)

// PreviewTraffic pairs per-host counters with the Caddy configuration that
// owns them. Reloads replace every counter, even for an unchanged route.
type PreviewTraffic struct {
	Counts       map[string]uint64
	Generation   string
	BeforeReload map[string]bool
}

// Active reports whether a host received requests since the preceding scrape.
func (t PreviewTraffic) Active(host, generation string, previous uint64) bool {
	n := t.Counts[host]
	return t.BeforeReload[host] || n != 0 && (t.Generation != generation || n != previous)
}

// PreviewRequests reads cumulative request counts. A failed scrape must not
// be taken as evidence that every preview has been idle.
func (m *Manager) PreviewRequests(ctx context.Context) (PreviewTraffic, error) {
	if err := m.mu.lock(ctx); err != nil {
		return PreviewTraffic{}, err
	}
	defer m.mu.unlock()
	p, ok := m.Proxy.(interface {
		PreviewRequests(context.Context) (PreviewTraffic, error)
	})
	if !ok {
		return PreviewTraffic{}, errors.New("the ingress doesn't report request counts")
	}
	return p.PreviewRequests(ctx)
}

// PreviewWaker switches all the preview's routes in one reload. Keep the
// upstreams in place so Observe, rollouts and teardown still see them.
func (m *Manager) PreviewWaker(ctx context.Context, env, dial string) error {
	_, err := m.SyncPreviewWakers(ctx, map[string]string{env: dial})
	return err
}

// SyncPreviewWakers reads the routes once for the entire server. It returns
// the previous wakers by Docker project, including those left out of want
// while the agent is reconstructing damaged sleep state.
func (m *Manager) SyncPreviewWakers(ctx context.Context, want map[string]string) (map[string]string, error) {
	if err := m.mu.lock(ctx); err != nil {
		return nil, err
	}
	defer m.mu.unlock()
	routes, err := m.Proxy.Routes(ctx)
	if err != nil {
		return nil, err
	}
	targets := make(map[string]string, len(want))
	for env, dial := range want {
		targets[docker.Project(env)] = dial
	}
	found := map[string]string{}
	byProject := map[string][]Route{}
	var edited error
	for i := range routes {
		r := &routes[i]
		id, managed := strings.CutPrefix(r.ID, "dockwell.")
		project, _, ok := strings.Cut(id, ".")
		if !managed || !ok || !r.Preview {
			continue
		}
		if r.Waker != "" {
			found[project] = r.Waker
		}
		dial, update := targets[project]
		if !update || r.Waker == dial {
			continue
		}
		if r.Edited {
			// Never switch only part of one preview. Other previews
			// can still be repaired by this same reload.
			delete(targets, project)
			delete(byProject, project)
			edited = fmt.Errorf("the preview route for %s was edited by hand", r.Domain)
			continue
		}
		r.Waker = dial
		byProject[project] = append(byProject[project], *r)
	}
	var changes []Route
	for _, group := range byProject {
		changes = append(changes, group...)
	}
	if len(changes) > 0 {
		err = m.Proxy.PutRoutes(ctx, changes)
	}
	return found, errors.Join(edited, err)
}
