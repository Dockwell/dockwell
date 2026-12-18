// SPDX-License-Identifier: AGPL-3.0-only

package drains

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func active(row revision.LogDrain) bool {
	return !row.Held && !row.Spec.GetPaused() && drain.ControlOnly(row.Spec.GetSources())
}

// The stream's status is part of its checkpoint. Reads on a standby and
// after a restart see the same counts. No synthetic server is placed.
func (s *Service) controlStatus(ctx context.Context, row revision.LogDrain) []*v.DrainStatus {
	if !active(row) {
		return nil
	}
	var out []*v.DrainStatus
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	err := s.db.View(ctx, func(tx *store.Tx) error {
		for _, src := range row.Spec.GetSources() {
			p, saved, err := tx.DrainPosition(ctx, row.ID, src, row.Revision)
			if err != nil {
				return err
			}
			if !saved {
				p.Status.Code = "waiting"
			}
			if p.Blocked {
				p.Status.Code = "key"
			}
			out = append(out, p.Status)
		}
		return nil
	})
	s.mu.Lock()
	var checkpoint bool
	for _, src := range row.Spec.GetSources() {
		checkpoint = checkpoint || s.status["/"+row.ID+"/"+src] != nil
	}
	s.mu.Unlock()
	if err != nil || checkpoint {
		return []*v.DrainStatus{{Drain: row.ID, Code: "checkpoint"}}
	}
	return out
}

// Only scheduling state lives between turns. An endpoint waiting for a
// retry holds no batch, and can't block other drains throughout its backoff.
type schedule struct {
	revision int64
	next     time.Time
	attempt  int
	legacy   bool
	first    time.Time
	backlog  int64
}

func (s *Service) runSender(ctx context.Context) {
	worker := senderLease{holder: id.New(id.Event)}
	turns := map[string]*schedule{}
	for ctx.Err() == nil {
		delay, err := s.round(ctx, &worker, turns)
		if err != nil && ctx.Err() == nil && !errors.Is(err, store.ErrDrainLease) {
			slog.ErrorContext(ctx, "Can't send control server events. Check the state store.", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}

// A standby only reports durable health. Local storage errors from a
// previous term must not follow a drain after a takeover.
func (s *Service) forgetTurns(turns map[string]*schedule) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for key := range turns {
		delete(s.status, "/"+key)
	}
	clear(turns)
}

type senderLease struct {
	holder  string
	lease   store.DrainLease
	renewed time.Time
}

// A quiet install needs one renewal per third of the lease. The exact
// epoch and run are still checked at each attempt and checkpoint.
func (w *senderLease) renew(ctx context.Context, db *store.DB) error {
	if !w.renewed.IsZero() && time.Since(w.renewed) < 15*time.Second {
		return nil
	}
	now := time.Now()
	var next store.DrainLease
	err := db.Update(ctx, func(tx *store.Tx) error {
		var err error
		next, err = tx.ClaimDrainSender(ctx, w.holder, now)
		if err != nil {
			return err
		}
		return tx.PruneDrainExports(ctx, next, now)
	})
	if err == nil {
		w.lease, w.renewed = next, now
	}
	return err
}

func (s *Service) round(ctx context.Context, worker *senderLease, turns map[string]*schedule) (time.Duration, error) {
	const idle = 2 * time.Second
	var work, pending bool
	err := s.db.View(ctx, func(tx *store.Tx) error {
		var err error
		work, err = tx.DrainWork(ctx)
		if work && err == nil {
			pending, err = tx.DrainProgressPending(ctx)
		}
		return err
	})
	if err != nil || !work {
		s.forgetTurns(turns)
		return idle, err
	}
	err = worker.renew(ctx, s.db)
	if err == nil && pending {
		err = s.db.Update(ctx, func(tx *store.Tx) error { return tx.ExportDrainProgress(ctx, worker.lease) })
	}
	if err != nil {
		if errors.Is(err, store.ErrDrainLease) {
			s.forgetTurns(turns)
		}
		return idle, err
	}
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return idle, err
	}
	live := map[string]bool{}
	delay := idle
	for _, row := range rows {
		if !active(row) {
			continue
		}
		for _, src := range row.Spec.GetSources() {
			key := row.ID + "/" + src
			live[key] = true
			turn := turns[key]
			if turn == nil || turn.revision != row.Revision {
				turn = &schedule{revision: row.Revision}
				turns[key] = turn
			}
			if !turn.next.After(time.Now()) {
				// One slow destination must not starve later drains of a lease.
				if err := worker.renew(ctx, s.db); err != nil {
					return idle, err
				}
				err := s.sendPage(ctx, worker.lease, row, src, turn)
				s.mu.Lock()
				if err == nil {
					delete(s.status, "/"+key)
				} else if !errors.Is(err, store.ErrDrainLease) {
					s.status["/"+key] = &v.DrainStatus{Code: "checkpoint"}
				}
				s.mu.Unlock()
				if err != nil {
					turn.next = time.Now().Add(idle)
				}
			}
			delay = min(delay, max(10*time.Millisecond, time.Until(turn.next)))
		}
	}
	for k := range turns {
		if !live[k] {
			delete(turns, k)
			s.mu.Lock()
			delete(s.status, "/"+k)
			s.mu.Unlock()
		}
	}
	return delay, nil
}

type sentRecord struct {
	store.DrainCursor
	at  time.Time
	cut bool
}

// Read one bounded page into a single admitted batch. The largest SQL
// field and its string copy, plus the fixed cursor index, are charged
// before opening the query. The driver never receives an oversized body.
func (s *Service) sendPage(ctx context.Context, l store.DrainLease, row revision.LogDrain, source string, turn *schedule) error {
	start := time.Now()
	turn.next = start.Add(2 * time.Second)
	var p store.DrainPosition
	var saved bool
	err := s.db.View(ctx, func(tx *store.Tx) error {
		var err error
		p, saved, err = tx.DrainPosition(ctx, row.ID, source, row.Revision)
		return err
	})
	if err != nil || p.Blocked {
		return err
	}
	if !saved {
		if err := s.db.Update(ctx, func(tx *store.Tx) error { return tx.SaveDrainPosition(ctx, l, p) }); err != nil {
			return err
		}
	}
	d := delivery{db: s.db, row: row, lease: l, turn: turn, start: start, pos: &p, previous: proto.CloneOf(p.Status), before: p.DrainCursor}
	charge := 2*drain.MaxPayload + drain.WorkerBytes + drain.KindBytes(row.Connection)
	if drain.GRPC(row.Connection) {
		charge += drain.H2Bytes + drain.ReceiptInflate
	}
	if !s.memory.Take(charge) {
		p.Status.Code = "limit"
		return d.save(ctx)
	}
	defer s.memory.Give(charge)
	batch := drain.NewBatch(&s.memory, false)
	if batch == nil {
		p.Status.Code = "limit"
		return d.save(ctx)
	}
	defer batch.Close()
	batch.ResetFor(row.Connection, turn.legacy)
	d.batch = batch
	if err := d.fill(ctx); err != nil {
		return err
	}
	if batch.Len() == 0 {
		// An empty poll is no evidence that the receiver recovered.
		if d.before == p.DrainCursor && (p.Status.Code == "rejected" || p.Status.Code == "too_old") {
			return nil
		}
		if p.Seq < d.head.Seq {
			turn.next = start
		}
		d.status("sending")
		return d.save(ctx)
	}
	dial := s.policy.Dialer(row.Spec.GetPrivateDestination())
	var zip drain.Compressor
	defer zip.Reset()
	sender := drain.Sender{Spec: row.Connection, Client: s.clientFor(row.Connection, dial), Memory: &s.memory, Zip: &zip, Dial: dial}
	defer sender.Close()
	defer sender.Client.CloseIdleConnections()
	return d.deliver(ctx, &sender, 0, batch.Len(), true)
}

// One delivery owns the batch and its index only for this turn. Previous
// and before track the last durable receipt, including after a split.
type delivery struct {
	db       *store.DB
	row      revision.LogDrain
	lease    store.DrainLease
	turn     *schedule
	start    time.Time
	pos      *store.DrainPosition
	previous *v.DrainStatus
	before   store.DrainCursor
	head     store.DrainCursor
	oldest   time.Time
	batch    *drain.Batch
	records  []sentRecord
	used     int
}

func (d *delivery) save(ctx context.Context) error {
	p := d.pos
	counts := p.Status.Sources[0]
	if !p.Blocked && proto.Equal(d.previous, p.Status) && d.before == p.DrainCursor {
		return nil
	}
	lost := d.previous.Sources[0].GetGaps() != counts.GetGaps()
	newLoss := lost && !p.Losing
	p.Losing = (lost || p.Losing) && p.Status.GetBehindBytes() > 0
	err := d.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.SaveDrainPosition(ctx, d.lease, *p); err != nil {
			return err
		}
		var action string
		switch {
		case newLoss:
			action = "drain.losing"
		case !failing(d.previous) && failing(p.Status):
			action = "drain.failing"
		case failing(d.previous) && !failing(p.Status):
			action = "drain.recovered"
		}
		if action == "" {
			return nil
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: time.Now(), Actor: "drain:" + d.row.ID, Action: action,
			Subject: d.row.ID, Detail: d.row.Name, Surface: store.SurfaceAutomatic,
			OwnerOnly: slices.Contains(d.row.Spec.GetSources(), drain.SourceAudit),
		})
	})
	if err == nil {
		d.previous = proto.CloneOf(p.Status)
		d.before = p.DrainCursor
	}
	return err
}

func (d *delivery) fill(ctx context.Context) error {
	p := d.pos
	counts := p.Status.Sources[0]
	d.records = make([]sentRecord, 0, store.DrainPageSize)
	level := d.row.Spec.GetMinLevel()
	filtered := level == "warn" || level == "error" || level == "fatal"
	err := d.db.View(ctx, func(tx *store.Tx) error {
		var err error
		d.head, err = tx.ReadDrainPage(ctx, *p, func(e store.DrainExport) bool {
			if d.oldest.IsZero() {
				d.oldest = e.CreatedAt
				if e.Ordinal > p.Ordinal+1 {
					// The preceding record in this source may not be seq-1. That
					// sequence is nonetheless a safe exclusive lower bound here.
					counts.Gaps += uint64(max(0, e.Ordinal-p.Ordinal-1))
					p.DrainCursor = store.DrainCursor{Seq: e.Seq - 1, Ordinal: e.Ordinal - 1, Bytes: e.Bytes - int64(e.Size)}
				}
			}
			// Pruning removes a bounded prefix each turn. Never send a
			// record past retention while waiting for the next prefix.
			if !e.CreatedAt.After(d.start.Add(-store.DrainRetention)) {
				if d.batch.Len() != 0 {
					return false
				}
				counts.Gaps++
				p.DrainCursor = e.DrainCursor
				return true
			}
			if filtered {
				counts.Filtered++
				p.DrainCursor = e.DrainCursor
				return true
			}
			if e.Payload == "" || !d.batch.Append(drain.Record{At: e.CreatedAt.UnixNano(), Level: "info", Text: e.Payload, Source: p.Source, Service: "dockwell", Host: "control", UID: e.UID}) {
				if d.batch.Len() != 0 {
					return false
				}
				counts.Cut++
				p.DrainCursor = e.DrainCursor
				return true
			}
			d.used += e.Size
			d.records = append(d.records, sentRecord{e.DrainCursor, e.CreatedAt, e.Cut || d.batch.Cut})
			return true
		})
		return err
	})
	if err != nil {
		return err
	}
	if d.oldest.IsZero() && d.head.Ordinal > p.Ordinal {
		counts.Gaps += uint64(max(0, d.head.Ordinal-p.Ordinal))
		p.DrainCursor = d.head
	}
	if d.previous.Sources[0].GetGaps() != counts.GetGaps() {
		counts.GapStart = d.previous.GetLastAccepted()
		counts.GapEnd = d.start.Unix()
	}

	return nil
}

func (d *delivery) status(code string) {
	p := d.pos
	counts := p.Status.Sources[0]
	st := p.Status
	st.BehindBytes = d.head.Bytes - p.Bytes
	st.BehindSeconds = 0
	if st.BehindBytes > 0 {
		st.BehindSeconds = max(0, time.Now().Unix()-d.oldest.Unix())
		if d.turn.first.IsZero() || time.Since(d.turn.first) >= 10*time.Minute {
			st.Growing = !d.turn.first.IsZero() && st.BehindBytes > d.turn.backlog
			d.turn.first, d.turn.backlog = time.Now(), st.BehindBytes
		}
	} else {
		st.Growing = false
		d.turn.first = time.Time{}
	}
	if code == "sending" && counts.GetGaps() > 0 && d.start.Unix()-counts.GetGapEnd() < 86400 {
		code = "pruned"
	}
	st.Code = code
}

// Split a permanent refusal once. Only a settled first half lets the
// second half advance a position, even if the lease moves during a send.
func (d *delivery) deliver(ctx context.Context, sender *drain.Sender, lo, hi int, split bool) error {
	p := d.pos
	counts := p.Status.Sources[0]
	if err := d.db.View(ctx, func(tx *store.Tx) error { return tx.CheckDrainSender(ctx, d.lease, *p) }); err != nil {
		return err
	}
	if d.row.Connection.GetDatadog() != nil {
		cutoff := time.Now().Add(-drain.DatadogLogAge)
		for lo < hi && d.records[lo].at.Before(cutoff) {
			counts.TooOld++
			p.DrainCursor = d.records[lo].DrainCursor
			lo++
		}
		if lo == hi {
			d.status("too_old")
			return d.save(ctx)
		}
		for i := lo + 1; i < hi; i++ {
			if d.records[i].at.Before(cutoff) {
				hi = i
				break
			}
		}
	}
	res := sender.Send(ctx, d.batch, lo, hi, d.turn.attempt)
	switch {
	case res.Auth:
		p.Blocked = true
		d.status("key")
	case res.Retry:
		d.turn.attempt++
		d.turn.next = time.Now().Add(res.Wait)
		d.status(res.Code)
	case res.Code == "metadata" && d.batch.Format == drain.FormatLoki && !d.batch.Legacy:
		d.turn.legacy = true
		d.turn.next = d.start
	case split && res.Rejected == hi-lo && hi-lo > 1 && res.Code != "":
		mid := (lo + hi) / 2
		if err := d.deliver(ctx, sender, lo, mid, false); err != nil || p.Seq != d.records[mid-1].Seq {
			return err
		}
		return d.deliver(ctx, sender, mid, hi, false)
	default:
		if res.Sent+res.Rejected != hi-lo {
			return errors.New("invalid drain receipt")
		}
		for _, r := range d.records[lo:hi] {
			if r.cut {
				counts.Cut++
			}
		}
		counts.Sent += uint64(max(0, res.Sent))
		counts.Rejected += uint64(max(0, res.Rejected))
		if res.Sent > 0 {
			p.Status.LastAccepted = time.Now().Unix()
		}
		p.DrainCursor = d.records[hi-1].DrainCursor
		d.turn.attempt = 0
		pace := int(d.row.Spec.GetPace()) / len(d.row.Spec.GetSources())
		d.turn.next = time.Now().Add(drain.PaceDelay(d.used, pace, time.Since(d.start)))
		if res.Rejected > 0 {
			d.status("rejected")
		} else {
			d.status("sending")
		}
	}
	return d.save(ctx)
}
