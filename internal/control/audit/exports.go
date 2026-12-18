// SPDX-License-Identifier: AGPL-3.0-only

package audit

import (
	"context"

	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/control/actors"
	"github.com/dockwell/dockwell/internal/control/events"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func init() { store.RegisterDrainRenderer(exportRecord) }

func exportRecord(ctx context.Context, tx *store.Tx, source string, e *store.Event, c *store.Change) (proto.Message, error) {
	look := actors.New().In(ctx, tx)
	// A fresh engine reads only the transaction's progress, never live steps
	// which may have moved past the mutation or not yet been committed.
	engine := new(revision.Engine)
	if source == drain.SourceActivity {
		rec, err := events.Export(ctx, tx, engine, look, e, c)
		if rec == nil {
			return nil, err
		}
		return rec, err
	}
	h := Handler{engine: engine}
	about, err := h.changes(ctx, tx, []store.Event{*e}, look, false)
	if err != nil {
		return nil, err
	}
	return event(look, e, about, false), nil
}
