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
	Counts     map[string]uint64
	Generation string
}

// Active reports whether a host received requests since the preceding scrape.
func (t PreviewTraffic) Active(host, generation string, previous uint64) bool {
	n := t.Counts[host]
	return n != 0 && (t.Generation != generation || n != previous)
}

// PreviewRequests reads cumulative request counts. A failed scrape must not
// be taken as evidence that every preview has been idle.
func (m *Manager) PreviewRequests(ctx context.Context) (PreviewTraffic, error) {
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
	if err := m.mu.lock(ctx); err != nil {
		return err
	}
	defer m.mu.unlock()
	routes, err := m.Proxy.Routes(ctx)
	if err != nil {
		return err
	}
	prefix := "dockwell." + docker.Project(env) + "."
	var changes []Route
	for i := range routes {
		r := &routes[i]
		if !r.Preview || !strings.HasPrefix(r.ID, prefix) || r.Waker == dial {
			continue
		}
		if r.Edited {
			return fmt.Errorf("the preview route for %s was edited by hand", r.Domain)
		}
		r.Waker = dial
		changes = append(changes, *r)
	}
	if len(changes) == 0 {
		return nil
	}
	return m.Proxy.PutRoutes(ctx, changes)
}
