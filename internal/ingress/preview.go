// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/dockwell/dockwell/internal/docker"
)

// PreviewRequests reads cumulative request counts. A failed scrape must not
// be taken as evidence that every preview has been idle.
func (m *Manager) PreviewRequests(ctx context.Context) (map[string]uint64, error) {
	p, ok := m.Proxy.(interface {
		PreviewRequests(context.Context) (map[string]uint64, error)
	})
	if !ok {
		return nil, errors.New("the ingress doesn't report request counts")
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
