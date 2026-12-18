// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/drain"
)

// DrainLease fences a sender across restarts and replicas. Holder is unique
// per process start, even on the same machine.
type DrainLease struct {
	Holder string
	Epoch  int64
}

// ErrDrainLease also stops an in-flight worker whose drain was edited.
var ErrDrainLease = errors.New("the drain sender or its authorization changed")

// DrainWork avoids even taking the write lock on an idle install.
func (t *Tx) DrainWork(ctx context.Context) (bool, error) {
	var work bool
	err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM drain_runs) OR EXISTS(SELECT 1 FROM drain_exports) OR EXISTS(SELECT 1 FROM drain_positions)`).Scan(&work)
	return work, err
}

// ClaimDrainSender renews a live lease or acquires a new epoch. Like a save,
// this is under the store's cross-process write lock.
func (t *Tx) ClaimDrainSender(ctx context.Context, holder string, now time.Time) (DrainLease, error) {
	l := DrainLease{Holder: holder}
	if holder == "" {
		return l, ErrDrainLease
	}
	err := t.queryRow(ctx, `UPDATE drain_sender SET holder=?,epoch=epoch+CASE WHEN holder=? AND expires>? THEN 0 ELSE 1 END,
 expires=? WHERE singleton=1 AND (holder=? OR expires<=?) RETURNING epoch`,
		holder, holder, millis(now), millis(now.Add(45*time.Second)), holder, millis(now)).Scan(&l.Epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return l, ErrDrainLease
	}
	return l, err
}

// DrainCursor is the last settled entry, its source ordinal and cumulative bytes.
type DrainCursor struct{ Seq, Ordinal, Bytes int64 }

// DrainPosition is one source's progress, including counts durable with it.
type DrainPosition struct {
	Drain, Source   string
	Revision, Run   int64
	Blocked, Losing bool
	DrainCursor
	Status *v.DrainStatus
}

// DrainPosition reads the saved cursor, or the end captured at activation.
// SaveDrainPosition must commit that first position before any send.
func (t *Tx) DrainPosition(ctx context.Context, id, source string, revision int64) (DrainPosition, bool, error) {
	p := DrainPosition{Drain: id, Source: source, Revision: revision, Status: &v.DrainStatus{Drain: id, Code: "sending", Sources: []*v.DrainCounts{{Service: source}}}}
	var raw []byte
	err := t.queryRow(ctx, `SELECT r.run,r.blocked,COALESCE(p.losing,0),COALESCE(p.seq,r.seq),COALESCE(p.ordinal,r.ordinal),COALESCE(p.bytes,r.bytes),p.status
 FROM drain_runs r LEFT JOIN drain_positions p ON p.drain=r.drain AND p.source=r.source AND p.run=r.run
 WHERE r.drain=? AND r.source=? AND r.revision=?`, id, source, revision).Scan(&p.Run, &p.Blocked, &p.Losing, &p.Seq, &p.Ordinal, &p.Bytes, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return p, false, ErrDrainLease
	}
	if err != nil {
		return p, false, err
	}
	if raw != nil {
		if err := proto.Unmarshal(raw, p.Status); err != nil {
			return p, false, err
		}
		if len(p.Status.GetSources()) != 1 {
			return p, false, errors.New("can't read a drain's source counts")
		}
	}
	return p, raw != nil, nil
}

func (t *Tx) drainFence(ctx context.Context, l DrainLease) error {
	var ok bool
	err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM drain_sender WHERE singleton=1 AND holder=? AND epoch=? AND expires>?)`, l.Holder, l.Epoch, millis(time.Now())).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDrainLease
	}
	return nil
}

// CheckDrainSender rechecks the lease and the exact run before each attempt.
func (t *Tx) CheckDrainSender(ctx context.Context, l DrainLease, p DrainPosition) error {
	if err := t.drainFence(ctx, l); err != nil {
		return err
	}
	var ok bool
	err := t.queryRow(ctx, `SELECT EXISTS(SELECT 1 FROM drain_runs WHERE drain=? AND source=? AND revision=? AND run=? AND held=0)`, p.Drain, p.Source, p.Revision, p.Run).Scan(&ok)
	if err != nil {
		return err
	}
	if !ok {
		return ErrDrainLease
	}
	return nil
}

// SaveDrainPosition is the sole checkpoint writer. Both the lease check and
// the upsert run inside one serialized write, so takeover cannot interleave.
func (t *Tx) SaveDrainPosition(ctx context.Context, l DrainLease, p DrainPosition) error {
	if t.recorded == nil {
		return ErrDrainLease
	}
	if err := t.CheckDrainSender(ctx, l, p); err != nil {
		return err
	}
	if p.Blocked {
		if _, err := t.exec(ctx, "UPDATE drain_runs SET blocked=1 WHERE drain=? AND revision=?", p.Drain, p.Revision); err != nil {
			return err
		}
	}
	raw, err := proto.Marshal(p.Status)
	if err != nil {
		return err
	}
	res, err := t.exec(ctx, `INSERT INTO drain_positions (drain,source,run,epoch,seq,ordinal,bytes,updated_at,status,losing)
 VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT (drain,source) DO UPDATE SET run=excluded.run,epoch=excluded.epoch,
 seq=excluded.seq,ordinal=excluded.ordinal,bytes=excluded.bytes,updated_at=excluded.updated_at,status=excluded.status,losing=excluded.losing
 WHERE drain_positions.run<>excluded.run OR drain_positions.seq<=excluded.seq`, p.Drain, p.Source, p.Run, l.Epoch, p.Seq, p.Ordinal, p.Bytes, millis(time.Now()), raw, boolInt(p.Losing))
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrDrainLease
	}
	// Clean up in proportion to throughput too. A busy stream can settle
	// many more than 512 records between idle lease renewals.
	if p.Seq > 0 {
		return t.pruneDrainSource(ctx, p.Source, time.Now())
	}
	return nil
}

// DrainExport is immutable. Payload is omitted at read time when even a
// batch of one cannot contain it. The worker counts that record as cut.
type DrainExport struct {
	DrainCursor
	CreatedAt             time.Time
	Subject, Payload, UID string
	Rewrite, Cut          bool
	Size                  int
}

// DrainRetention is a hard limit, including while the bounded pruner
// is still working through a large expired backlog.
const DrainRetention = 30 * 24 * time.Hour

// DrainPageSize bounds a read even with millions of small records. The
// callback owns only this row, never a materialized page.
const DrainPageSize = 128

// ReadDrainPage streams one indexed page. Head survives even complete pruning.
func (t *Tx) ReadDrainPage(ctx context.Context, p DrainPosition, visit func(DrainExport) bool) (DrainCursor, error) {
	var head DrainCursor
	if err := t.queryRow(ctx, `SELECT seq,ordinal,bytes FROM drain_streams WHERE source=?`, p.Source).Scan(&head.Seq, &head.Ordinal, &head.Bytes); err != nil {
		return head, err
	}
	rows, err := t.query(ctx, `SELECT seq,ordinal,bytes,created_at,subject,rewrite,uid,cut,size,CASE WHEN size<=? THEN payload ELSE '' END
 FROM drain_exports WHERE source=? AND seq>? ORDER BY seq LIMIT ?`, drain.MaxPayload, p.Source, p.Seq, DrainPageSize)
	if err != nil {
		return head, err
	}
	defer rows.Close()
	for rows.Next() {
		var e DrainExport
		var at int64
		if err := rows.Scan(&e.Seq, &e.Ordinal, &e.Bytes, &at, &e.Subject, &e.Rewrite, &e.UID, &e.Cut, &e.Size, &e.Payload); err != nil {
			return head, err
		}
		e.CreatedAt = fromMillis(at)
		if !visit(e) {
			break
		}
	}
	return head, rows.Err()
}

// PruneDrainExports removes a bounded prefix per stream. Never skip a
// younger entry if clocks moved backwards. The next surviving ordinal (or
// the stream head when empty) tells each lagging sender its exact loss.
func (t *Tx) PruneDrainExports(ctx context.Context, l DrainLease, now time.Time) error {
	if t.recorded == nil {
		return ErrDrainLease
	}
	if err := t.drainFence(ctx, l); err != nil {
		return err
	}
	if _, err := t.exec(ctx, `DELETE FROM drain_positions WHERE NOT EXISTS (SELECT 1 FROM drain_runs r WHERE
 r.drain=drain_positions.drain AND r.source=drain_positions.source AND r.run=drain_positions.run)`); err != nil {
		return err
	}
	for _, source := range []string{drain.SourceActivity, drain.SourceAudit} {
		if err := t.pruneDrainSource(ctx, source, now); err != nil {
			return err
		}
	}
	return nil
}

func (t *Tx) pruneDrainSource(ctx context.Context, source string, now time.Time) error {
	var passed int64
	if err := t.queryRow(ctx, `SELECT COALESCE(MIN(COALESCE(p.seq,r.seq)),(SELECT tail FROM drain_sender WHERE singleton=1))
 FROM drain_runs r LEFT JOIN drain_positions p ON p.drain=r.drain AND p.source=r.source AND p.run=r.run WHERE r.source=?`, source).Scan(&passed); err != nil {
		return err
	}
	_, err := t.exec(ctx, `DELETE FROM drain_exports WHERE source=? AND seq<=COALESCE((
 SELECT MIN(seq)-1 FROM (SELECT seq,created_at FROM drain_exports WHERE source=? AND seq>? ORDER BY seq LIMIT 512) page
 WHERE created_at>?), (SELECT tail FROM drain_sender WHERE singleton=1))
 AND seq IN (SELECT seq FROM drain_exports WHERE source=? ORDER BY seq LIMIT 512)`, source, source, passed, millis(now.Add(-DrainRetention)), source)
	return err
}

// DrainChecked releases an authentication stop for this revision only.
func (t *Tx) DrainChecked(ctx context.Context, id string, revision int64) error {
	_, err := t.exec(ctx, "UPDATE drain_runs SET blocked=0 WHERE drain=? AND revision=? AND blocked=1", id, revision)
	return err
}
