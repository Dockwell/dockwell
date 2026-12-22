// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/id"
)

// DrainRenderer projects a mutation through the same code as ListEvents and
// ListAuditEvents. A nil record means the timeline leaves that mutation out.
type DrainRenderer func(context.Context, *Tx, string, *Event, *Change) (proto.Message, error)

var renderDrain DrainRenderer

// RegisterDrainRenderer is called once at init by control/audit, linked into
// the full binary (including local commands which open an existing store).
func RegisterDrainRenderer(render DrainRenderer) {
	if renderDrain != nil || render == nil {
		panic("invalid drain renderer registration")
	}
	renderDrain = render
}

// Change subscription boundaries under the same writer as the revision.
// A connection revision fences the old destination immediately. Keep
// recording until reapproval. Choosing another connection starts over.
func (t *Tx) drainRevision(ctx context.Context, row Resource) error {
	if row.Kind == "connection" {
		_, err := t.exec(ctx, "UPDATE drain_runs SET held=1,blocked=0 WHERE connection_name = ?", row.Name)
		return err
	}
	if row.Kind != "drain" {
		return nil
	}
	var spec r.DrainSpec
	if row.Spec != nil {
		plain, err := t.Open(ctx, InRevision(row.ID, row.Kind, row.Revision), row.Spec)
		if err != nil {
			return err
		}
		if err := proto.Unmarshal(plain, &spec); err != nil {
			return err
		}
	}
	// Freeze any outstanding samples before a new subscriber captures the
	// tail, while the old subscribers (including a replaced run) still exist.
	if !spec.GetPaused() && slices.Contains(spec.GetSources(), drain.SourceActivity) {
		if err := t.beforeActivityRun(ctx, row.ID, spec.GetConnection()); err != nil {
			return err
		}
	}
	if _, err := t.exec(ctx, "DELETE FROM drain_runs WHERE drain=? AND connection_name<>?", row.ID, spec.GetConnection()); err != nil {
		return err
	}
	if !spec.GetPaused() && drain.ControlOnly(spec.GetSources()) {
		for _, src := range spec.GetSources() {
			res, err := t.exec(ctx, `INSERT INTO drain_runs (drain,source,connection_name,revision,run,seq,ordinal,bytes)
   SELECT ?,source,?,?,?,(SELECT tail FROM drain_sender WHERE singleton=1),ordinal,bytes FROM drain_streams WHERE source=?
   ON CONFLICT (drain,source) DO UPDATE SET revision=excluded.revision,held=0`, row.ID, spec.GetConnection(), row.Revision, row.Revision, src)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil || n != 1 {
				return errors.New("can't start a drain without its source")
			}
		}
	}
	if _, err := t.exec(ctx, "DELETE FROM drain_runs WHERE drain=? AND revision<>?", row.ID, row.Revision); err != nil {
		return err
	}
	_, err := t.exec(ctx, "DELETE FROM drain_progress WHERE NOT EXISTS (SELECT 1 FROM drain_runs WHERE source='activity')")
	return err
}

func (t *Tx) beforeActivityRun(ctx context.Context, drainID, connection string) error {
	var existing bool
	if err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM drain_runs WHERE drain=? AND source='activity' AND connection_name=?)`, drainID, connection).Scan(&existing); err != nil || existing {
		return err
	}
	for {
		pending, err := t.DrainProgressPending(ctx)
		if err != nil || !pending {
			return err
		}
		if err := t.sampleDrainProgress(ctx); err != nil {
			return err
		}
	}
}

// exportMutation is the only path into the outbox. Read the stored row,
// including fields UpdateEvent didn't supply, before any further mutation.
// Poison the transaction on failure even if a caller ignores a write error.
func (t *Tx) exportMutation(ctx context.Context, subject string, change, rewrite bool) (err error) {
	defer func() {
		if err != nil {
			t.exportErr = err
		}
	}()
	var activity, audit bool
	if err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM drain_runs WHERE source='activity'), EXISTS(SELECT 1 FROM drain_runs WHERE source='audit-log')`).Scan(&activity, &audit); err != nil {
		return err
	}
	if !activity && (!audit || change) {
		return nil
	}
	if renderDrain == nil {
		return errors.New("can't record a drain export without the event renderer")
	}
	if change {
		c, err := t.scanChange(t.queryRow(ctx, "SELECT "+t.changeColumns()+" FROM changes WHERE id=?", subject))
		if err != nil {
			return err
		}
		if err := t.exportChange(ctx, &c, rewrite); err != nil {
			return err
		}
		// The original's UndoneBy or rollback progress changes with its revert.
		if c.Reverts != "" && (c.State == ChangeApplied || c.Actor == systemActor) {
			original, err := t.scanChange(t.queryRow(ctx, "SELECT "+t.changeColumns()+" FROM changes WHERE id=?", c.Reverts))
			if err != nil {
				return err
			}
			return t.exportChange(ctx, &original, true)
		}
		return nil
	}
	e, err := t.GetEvent(ctx, subject)
	if err != nil {
		return err
	}
	if audit {
		if err := t.appendExport(ctx, drain.SourceAudit, subject, rewrite, &e, nil); err != nil {
			return err
		}
	}
	if activity {
		var private bool
		if err := t.queryRow(ctx, "SELECT EXISTS(SELECT 1 FROM drain_owner_events WHERE event_id=?)", subject).Scan(&private); err != nil || private {
			return err
		}
		return t.appendExport(ctx, drain.SourceActivity, subject, rewrite, &e, nil)
	}
	return nil
}

func (t *Tx) exportChange(ctx context.Context, c *Change, rewrite bool) error {
	// This snapshot already carries the latest progress.
	if _, err := t.exec(ctx, "DELETE FROM drain_progress WHERE change_id=?", c.ID); err != nil {
		return err
	}
	var visible bool
	if err := t.queryRow(ctx, "SELECT "+timelineChange+" FROM changes c WHERE c.id=?", systemActor, FleetPrivateNetwork, catalogSourceKind, c.ID).Scan(&visible); err != nil {
		return err
	}
	if !visible {
		return nil
	}
	return t.appendExport(ctx, drain.SourceActivity, c.ID, rewrite, nil, c)
}

func (t *Tx) appendExport(ctx context.Context, source, subject string, rewrite bool, e *Event, c *Change) error {
	record, err := renderDrain(ctx, t, source, e, c)
	if err == nil && record == nil && source == drain.SourceActivity && e != nil {
		return nil // audit-only action
	}
	var payload []byte
	if err == nil && record != nil {
		payload, err = protojson.Marshal(record)
	}
	cut := err != nil || record == nil
	if cut {
		// Never include a renderer error or the failed input. Both can contain
		// credentials. The sender charges this cut once, with the receipt.
		kind := "event"
		if c != nil {
			kind = "change"
		}
		payload, err = json.Marshal(map[string]string{"id": subject, "kind": kind, "message": "couldn't be rendered"})
		if err != nil {
			return err
		}
	}
	// Unlike a sequence generator, these increments roll back with the write.
	if _, err = t.exec(ctx, "UPDATE drain_sender SET tail=tail+1 WHERE singleton=1"); err != nil {
		return err
	}
	if _, err = t.exec(ctx, `UPDATE drain_streams SET seq=(SELECT tail FROM drain_sender WHERE singleton=1),
 ordinal=ordinal+1,bytes=bytes+? WHERE source=?`, len(payload), source); err != nil {
		return err
	}
	res, err := t.exec(ctx, `INSERT INTO drain_exports (source,seq,ordinal,bytes,created_at,subject,rewrite,payload,size,uid,cut)
 SELECT source,seq,ordinal,bytes,?,?,?,?,?,?,? FROM drain_streams WHERE source=?`, millis(time.Now()), subject, boolInt(rewrite), string(payload), len(payload), newDrainUID(), boolInt(cut), source)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.New("can't append a drain export")
	}
	return nil
}

// A restored snapshot can allocate the same sequence again. Persist an
// independent ID so replays deduplicate but new records never alias them.
func newDrainUID() string { return id.New("exp") }

// markDrainProgress is the step writer's entire export cost. Capture only
// the first outstanding mark. State transitions consume it in exportChange.
func (t *Tx) markDrainProgress(ctx context.Context, change string) error {
	_, err := t.exec(ctx, `INSERT INTO drain_progress(change_id,marked_at)
 SELECT ?,? WHERE EXISTS (SELECT 1 FROM drain_runs WHERE source='activity')
 ON CONFLICT (change_id) DO NOTHING`, change, millis(time.Now()))
	if err != nil {
		t.exportErr = err
	}
	return err
}

// DrainProgressPending lets an idle sender avoid the write lock.
func (t *Tx) DrainProgressPending(ctx context.Context) (bool, error) {
	var pending bool
	err := t.queryRow(ctx, "SELECT EXISTS(SELECT 1 FROM drain_progress)").Scan(&pending)
	return pending, err
}

// ExportDrainProgress samples each pending change at most once this turn.
// Read a bounded set before projecting, so no cursor spans a write.
func (t *Tx) ExportDrainProgress(ctx context.Context, l DrainLease) error {
	if err := t.drainFence(ctx, l); err != nil {
		return err
	}
	return t.sampleDrainProgress(ctx)
}

func (t *Tx) sampleDrainProgress(ctx context.Context) error {
	rows, err := t.query(ctx, "SELECT change_id FROM drain_progress ORDER BY marked_at,change_id LIMIT 16")
	if err != nil {
		return err
	}
	defer rows.Close()
	var changes []string
	for rows.Next() {
		var change string
		if err := rows.Scan(&change); err != nil {
			return err
		}
		changes = append(changes, change)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, change := range changes {
		if err := t.exportMutation(ctx, change, true, true); err != nil {
			return err
		}
	}
	return nil
}
