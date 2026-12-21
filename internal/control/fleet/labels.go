// SPDX-License-Identifier: AGPL-3.0-only

package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/store"
)

// A server's labels are on its host, kind server.host, as its latest revision has
// them (ADR 0091). The hub keeps them beside what its agent says, so every read and
// the fleet's stream give them.

// loadLabels reads each server's labels from its host, by server ID. A host the hub
// can't read is logged and left out, so one bad record doesn't keep the fleet
// from loading.
func loadLabels(ctx context.Context, tx *store.Tx, logger *slog.Logger) (map[string]map[string]string, error) {
	hosts, err := tx.ListKind(ctx, string(host.Kind))
	if err != nil {
		return nil, fmt.Errorf("can't read servers' labels: %w", err)
	}
	out := make(map[string]map[string]string, len(hosts))
	for i := range hosts {
		r := &hosts[i]
		if r.Spec == nil {
			continue
		}
		h := &resourcev1.ServerHost{}
		if err := proto.Unmarshal(r.Spec, h); err != nil {
			logger.WarnContext(ctx, "can't read a server's labels, so it shows none", slog.String("server", r.Scope), slog.String("error", err.Error()))
			continue
		}
		if len(h.GetLabels()) > 0 {
			out[r.Scope] = h.GetLabels()
		}
	}
	return out, nil
}

// ReadLabels reads every server's labels, cordon and drain again, and tells
// whoever watches the fleet of each server where one changed.
func (h *Hub) ReadLabels(ctx context.Context) error {
	var labels map[string]map[string]string
	var sched scheduling
	if err := h.db.View(ctx, func(tx *store.Tx) (err error) {
		if labels, err = loadLabels(ctx, tx, h.logger); err != nil {
			return err
		}
		sched, err = loadScheduling(ctx, tx, h.logger, &h.drainsRead, h.Draining)
		return err
	}); err != nil {
		return err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, l := range h.servers {
		if maps.Equal(l.labels, labels[id]) && l.cordoned == sched.cordoned[id] && l.drain == sched.drains[id] {
			continue
		}
		l.labels = labels[id]
		l.cordoned, l.drain = sched.cordoned[id], sched.drains[id]
		h.notifyLocked(id, false)
	}
	return nil
}

// drainsRead is what each applying change drains, by its ID, as its plan was read.
type drainsRead struct {
	mu     sync.Mutex
	drains map[string][]string
}

// scheduling is which servers are cordoned, by their hosts, and which a change
// that applies drains, by server ID (ADR 0118).
type scheduling struct {
	cordoned map[string]bool
	drains   map[string]string
}

// loadScheduling reads each server's cordon from its host, and the servers each
// applying change drains from its plan. A record the hub can't read is logged and
// left out.
func loadScheduling(ctx context.Context, tx *store.Tx, logger *slog.Logger, seen *drainsRead, drainingNow func(context.Context, *store.Tx) (map[string]string, error)) (scheduling, error) {
	out := scheduling{cordoned: map[string]bool{}, drains: map[string]string{}}
	hosts, err := tx.ListKind(ctx, string(host.Kind))
	if err != nil {
		return out, fmt.Errorf("can't read servers' cordons: %w", err)
	}
	for i := range hosts {
		r := &hosts[i]
		h := &resourcev1.ServerHost{}
		if r.Spec == nil || proto.Unmarshal(r.Spec, h) != nil {
			continue
		}
		if h.GetCordoned() {
			out.cordoned[r.Scope] = true
		}
	}
	ids, err := tx.ChangesIn(ctx, store.ChangeApplying)
	if err != nil {
		return out, fmt.Errorf("can't read the changes applying: %w", err)
	}
	// A plan doesn't change once a change applies, so each is read once, and what it
	// drains kept by its ID for as long as it applies (#L7 of the review).
	seen.mu.Lock()
	defer seen.mu.Unlock()
	var unread []string
	for _, id := range ids {
		if _, ok := seen.drains[id]; !ok {
			unread = append(unread, id)
		}
	}
	if len(unread) > 0 {
		changes, err := tx.GetChanges(ctx, unread)
		if err != nil {
			return out, fmt.Errorf("can't read the changes applying: %w", err)
		}
		for id := range changes {
			c := changes[id]
			var p struct{ Drains []string }
			if len(c.Plan) > 0 {
				if err := json.Unmarshal(c.Plan, &p); err != nil {
					logger.WarnContext(ctx, "can't read a change's plan, so the servers it drains don't read as draining", slog.String("change", id), slog.String("error", err.Error()))
				}
			}
			seen.drains[id] = p.Drains
		}
	}
	for id := range seen.drains {
		if !slices.Contains(ids, id) {
			delete(seen.drains, id)
		}
	}
	for _, id := range ids {
		for _, s := range seen.drains[id] {
			out.drains[s] = id
		}
	}
	// A drain leaves its server draining after its own change has applied,
	// while copies come off it (ADR 0147).
	var draining map[string]string
	if drainingNow != nil {
		var err error
		if draining, err = drainingNow(ctx, tx); err != nil {
			logger.WarnContext(ctx, "can't read which servers drain, so they don't read as draining", slog.String("error", err.Error()))
		}
	}
	for s, id := range draining {
		if _, ok := out.drains[s]; !ok {
			out.drains[s] = id
		}
	}
	return out, nil
}
