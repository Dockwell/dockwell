// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/store"
)

// checkMatch is the app an uptime check's address leads to, and its server
// when there is one. Unread says the routes couldn't all be read, so the match
// isn't known; route and env name a route whose spec can't be read at all,
// which another read won't change.
type checkMatch struct {
	apps       []string
	server     string
	unread     bool
	route, env string
}

// routeKey is a route at one of its revisions: what a cached reading of its
// spec stays true for.
type routeKey struct {
	id       string
	revision int
}

// routeTarget is the part of a route's spec an uptime check is matched by.
// Broken says its spec can't be read: a revision never changes, so it stays so
// until the route is saved again, and isn't opened, or logged, again.
type routeTarget struct {
	domain, path, service string
	broken                bool
}

// routeTargets keeps each route's target at the revision it was read at, so a
// firing alert's page, read again every 15 seconds, opens only the routes that
// changed since, not every sealed spec each time.
type routeTargets struct {
	mu   sync.Mutex
	read map[routeKey]routeTarget
}

func (c *routeTargets) get(k routeKey) (routeTarget, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	t, ok := c.read[k]
	return t, ok
}

// keep stores what this listing read, and forgets the routes and revisions it
// no longer holds, so the cache stays the size of the install's routes.
func (c *routeTargets) keep(read map[routeKey]routeTarget, listed map[routeKey]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.read == nil {
		c.read = map[routeKey]routeTarget{}
	}
	for k, t := range read {
		c.read[k] = t
	}
	for k := range c.read {
		if !listed[k] {
			delete(c.read, k)
		}
	}
}

// matchCheck finds the managed app behind an uptime check's address, as the
// alert page resolves an address to its app: a route for the host's root. It
// reads in its own transaction, so a route that can't be read leaves the
// incident's other evidence as it is, and the match unread.
func (h *Handler) matchCheck(ctx context.Context, address string) checkMatch {
	u, _ := url.Parse("//" + address)
	if u == nil || u.Host == "" {
		return checkMatch{}
	}
	var m checkMatch
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		m, err = h.checkTargets(ctx, tx, u.Host)
		return err
	})
	if err != nil {
		// What failed here, such as the store, may pass on the next read.
		if ctx.Err() == nil {
			h.logger.WarnContext(ctx, "couldn't match an uptime check to its app", slog.String("address", address), slog.String("error", err.Error()))
		}
		return checkMatch{unread: true}
	}
	return m
}

func (h *Handler) checkTargets(ctx context.Context, tx *store.Tx, host string) (checkMatch, error) {
	routes, err := tx.ListKind(ctx, string(route.Kind))
	if err != nil {
		return checkMatch{}, err
	}
	listed := make(map[routeKey]bool, len(routes))
	read := map[routeKey]routeTarget{}
	var broken *store.Resource
	var m checkMatch
	var servers []string
	for i := range routes {
		r := &routes[i]
		k := routeKey{r.ID, r.Revision}
		listed[k] = true
		target, ok := h.checkRoutes.get(k)
		if !ok {
			target, err = openRoute(ctx, tx, r)
			if err != nil {
				// Said once, as it's kept: every open alert's page reads this again.
				h.logger.WarnContext(ctx, "a route's spec can't be read, so uptime checks can't be matched to apps. Save the route again, or remove it",
					slog.String("route", r.Name), slog.String("id", r.ID), slog.Int("revision", r.Revision), slog.String("error", err.Error()))
				target = routeTarget{broken: true}
			}
			read[k] = target
		}
		if target.broken {
			broken = cmp.Or(broken, r)
			continue
		}
		if !strings.EqualFold(target.domain, host) || (target.path != "" && target.path != "/") || target.service == "" {
			continue
		}
		app, err := tx.GetResource(ctx, string(service.Kind), r.Scope, target.service)
		if errors.Is(err, store.ErrNotFound) || err == nil && app.Spec == nil {
			continue
		}
		if err != nil {
			return checkMatch{}, err
		}
		if !slices.Contains(m.apps, app.ID) {
			m.apps = append(m.apps, app.ID)
		}
		placed, err := tx.Placement(ctx, app.ID, app.Revision)
		if err != nil {
			return checkMatch{}, err
		}
		for _, server := range placed {
			if !slices.Contains(servers, server) {
				servers = append(servers, server)
			}
		}
	}
	h.checkRoutes.keep(read, listed)
	// A route that can't be read may be the one for this host, so what the
	// others say isn't the whole answer.
	if broken != nil {
		return checkMatch{unread: true, route: broken.Name, env: broken.Scope}, nil
	}
	if len(m.apps) == 1 && len(servers) == 1 {
		m.server = servers[0]
	}
	return m, nil
}

// openRoute reads a route's target from its sealed spec. A test counts the calls.
var openRoute = openRouteTarget

func openRouteTarget(ctx context.Context, tx *store.Tx, r *store.Resource) (routeTarget, error) {
	plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
	if err != nil {
		return routeTarget{}, err
	}
	spec := &resourcev1.Route{}
	if err := proto.Unmarshal(plain, spec); err != nil {
		return routeTarget{}, err
	}
	return routeTarget{domain: spec.GetDomain(), path: spec.GetPath(), service: spec.GetService()}, nil
}
