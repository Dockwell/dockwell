// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// States of a control plane move (ADR 0126).
const (
	ControlMoveReady       = "ready"
	ControlMoveHandingOver = "handing_over"
	ControlMoveMoved       = "moved"
	ControlMoveConfirmed   = "confirmed"
	ControlMoveCancelled   = "cancelled"
)

// ControlMove is a move of the control plane to another machine.
type ControlMove struct {
	ID, State, Address, Panel, PanelDomain, PlanDigest string
	SecretHash                                         []byte
	ExpiresAt, CreatedAt                               time.Time
	Actor, FromServer, Receiver                        string
	ReceiverKey                                        []byte
	PreparedAt, MovedAt, ReceivedAt, ConfirmedAt       time.Time
	Generation                                         int64
	GenerationID                                       string
	BundleDigest                                       []byte
	WayBackUntil                                       time.Time
	WayBackEnded                                       bool
	Problem                                            string
}

// Here reports a move that brought the control plane to this store's server.
func (m ControlMove) Here() bool { return !m.ReceivedAt.IsZero() }

// Fences reports a move that stops this store from leading: one handing over,
// or one that moved the control plane away from it.
func (m ControlMove) Fences() bool {
	return !m.Here() && (m.State == ControlMoveHandingOver || m.State == ControlMoveMoved || m.State == ControlMoveConfirmed)
}

const controlMoveColumns = `id, state, address, panel, panel_domain, plan_digest, secret_hash, expires_at, actor, created_at,
	from_server, receiver, receiver_key, prepared_at, moved_at, received_at, confirmed_at, generation, generation_id,
	bundle_digest, way_back_until, way_back_ended, problem`

func scanControlMove(row interface{ Scan(...any) error }) (ControlMove, error) {
	var m ControlMove
	var expires, created, prepared, moved, received, confirmed, wayBack int64
	var ended int
	err := row.Scan(&m.ID, &m.State, &m.Address, &m.Panel, &m.PanelDomain, &m.PlanDigest, &m.SecretHash, &expires, &m.Actor, &created,
		&m.FromServer, &m.Receiver, &m.ReceiverKey, &prepared, &moved, &received, &confirmed, &m.Generation, &m.GenerationID,
		&m.BundleDigest, &wayBack, &ended, &m.Problem)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	if err != nil {
		return m, fmt.Errorf("can't read a control plane move: %w", err)
	}
	m.ExpiresAt, m.CreatedAt = fromMillis(expires), fromMillis(created)
	m.PreparedAt, m.MovedAt, m.ReceivedAt, m.ConfirmedAt = zeroMillis(prepared), zeroMillis(moved), zeroMillis(received), zeroMillis(confirmed)
	m.WayBackUntil, m.WayBackEnded = zeroMillis(wayBack), ended != 0
	return m, nil
}

// zeroMillis is fromMillis, with 0 as the zero time.
func zeroMillis(ms int64) time.Time {
	if ms == 0 {
		return time.Time{}
	}
	return fromMillis(ms)
}

// CreateControlMove records a move whose ticket waits for the new machine. A
// move still waiting is cancelled: only the newest ticket works.
func (t *Tx) CreateControlMove(ctx context.Context, m ControlMove) error {
	if _, err := t.exec(ctx, `UPDATE control_moves SET state = ?, problem = ? WHERE state = ?`,
		ControlMoveCancelled, "A newer move replaced it", ControlMoveReady); err != nil {
		return err
	}
	return t.insert(ctx, `INSERT INTO control_moves (id, state, address, panel, panel_domain, plan_digest, secret_hash, expires_at,
		actor, created_at, from_server) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		m.ID, ControlMoveReady, m.Address, m.Panel, m.PanelDomain, m.PlanDigest, m.SecretHash, millis(m.ExpiresAt),
		m.Actor, millis(m.CreatedAt), m.FromServer)
}

// ControlMove reads one move.
func (t *Tx) ControlMove(ctx context.Context, id string) (ControlMove, error) {
	return scanControlMove(t.queryRow(ctx, "SELECT "+controlMoveColumns+" FROM control_moves WHERE id = ?", id))
}

// LatestControlMove reads the newest move, or ErrNotFound.
func (t *Tx) LatestControlMove(ctx context.Context) (ControlMove, error) {
	return scanControlMove(t.queryRow(ctx, "SELECT "+controlMoveColumns+" FROM control_moves ORDER BY created_at DESC, id DESC LIMIT 1"))
}

// FencingControlMove reads the move that stops this store from leading, or
// ErrNotFound when none does.
func (t *Tx) FencingControlMove(ctx context.Context) (ControlMove, error) {
	return scanControlMove(t.queryRow(ctx, "SELECT "+controlMoveColumns+` FROM control_moves
		WHERE received_at = 0 AND state IN (?, ?, ?) ORDER BY created_at DESC LIMIT 1`,
		ControlMoveHandingOver, ControlMoveMoved, ControlMoveConfirmed))
}

// PrepareControlMove starts handing a ready move over: it spends the ticket and
// records the receiver and the generation it is to lead under. It reports
// false when the move isn't ready, or its ticket ran out.
func (t *Tx) PrepareControlMove(ctx context.Context, id, receiver string, receiverKey []byte, generation int64, generationID string, now time.Time) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET state = ?, receiver = ?, receiver_key = ?, generation = ?, generation_id = ?, prepared_at = ?
		WHERE id = ? AND state = ? AND expires_at > ?`,
		ControlMoveHandingOver, receiver, receiverKey, generation, generationID, millis(now), id, ControlMoveReady, millis(now))
	return affected(r, err)
}

// CommitControlMove ends a handover: the control plane moved, for good.
func (t *Tx) CommitControlMove(ctx context.Context, id string, digest []byte, now, wayBackUntil time.Time) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET state = ?, bundle_digest = ?, moved_at = ?, way_back_until = ?
		WHERE id = ? AND state = ? AND received_at = 0`,
		ControlMoveMoved, digest, millis(now), millis(wayBackUntil), id, ControlMoveHandingOver)
	return affected(r, err)
}

// ResetControlMove gives back a handover that didn't finish: the ticket works
// again while it lasts, or the move is cancelled once it ran out.
func (t *Tx) ResetControlMove(ctx context.Context, id string, now time.Time) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET
		state = CASE WHEN expires_at > ? THEN ? ELSE ? END,
		problem = CASE WHEN expires_at > ? THEN '' ELSE ? END,
		receiver = '', receiver_key = NULL, generation = 0, generation_id = '', prepared_at = 0
		WHERE id = ? AND state = ? AND received_at = 0`,
		millis(now), ControlMoveReady, ControlMoveCancelled, millis(now), "The handover didn't finish, and the ticket ran out",
		id, ControlMoveHandingOver)
	return affected(r, err)
}

// CancelControlMove voids a move that waits or is handing over, with why.
func (t *Tx) CancelControlMove(ctx context.Context, id, problem string) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET state = ?, problem = ? WHERE id = ? AND state IN (?, ?) AND received_at = 0`,
		ControlMoveCancelled, problem, id, ControlMoveReady, ControlMoveHandingOver)
	return affected(r, err)
}

// ReceiveControlMove records, in the store a new control server took over,
// that the move brought the control plane here.
func (t *Tx) ReceiveControlMove(ctx context.Context, id string, digest []byte, now, wayBackUntil time.Time) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET state = ?, bundle_digest = ?, moved_at = ?, received_at = ?, way_back_until = ?
		WHERE id = ? AND state IN (?, ?)`,
		ControlMoveMoved, digest, millis(now), millis(now), millis(wayBackUntil), id, ControlMoveHandingOver, ControlMoveMoved)
	return affected(r, err)
}

// ConfirmControlMove records that the owner confirmed a move that brought the
// control plane here.
func (t *Tx) ConfirmControlMove(ctx context.Context, id string, now time.Time) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET state = ?, confirmed_at = ? WHERE id = ? AND state = ? AND received_at > 0`,
		ControlMoveConfirmed, millis(now), id, ControlMoveMoved)
	return affected(r, err)
}

// UncommitControlMove puts a move whose commit couldn't be made durable back to
// handing over, so it can be given back: nothing outside the old control server
// heard of it yet (ADR 0126).
func (t *Tx) UncommitControlMove(ctx context.Context, id string) (bool, error) {
	r, err := t.exec(ctx, `UPDATE control_moves SET state = ?, bundle_digest = NULL, moved_at = 0, way_back_until = 0
		WHERE id = ? AND state = ? AND received_at = 0`, ControlMoveHandingOver, id, ControlMoveMoved)
	return affected(r, err)
}

// PendingWayBack reads the newest move that brought the control plane here, was
// confirmed, and whose way back the old control server hasn't ended yet, or
// ErrNotFound. A newer move doesn't hide it.
func (t *Tx) PendingWayBack(ctx context.Context) (ControlMove, error) {
	return scanControlMove(t.queryRow(ctx, "SELECT "+controlMoveColumns+` FROM control_moves
		WHERE received_at > 0 AND state = ? AND way_back_ended = 0 ORDER BY created_at DESC, id DESC LIMIT 1`, ControlMoveConfirmed))
}

// HoldsManagedState reports whether the store holds anything a person made: a
// resource, or a change (ADR 0126 sets aside only a control plane that holds
// neither).
func (t *Tx) HoldsManagedState(ctx context.Context) (bool, error) {
	for _, table := range []string{"resources", "changes"} {
		rows, err := t.query(ctx, "SELECT 1 FROM "+table+" LIMIT 1")
		if err != nil {
			return false, fmt.Errorf("can't read whether the store holds %s: %w", table, err)
		}
		found := rows.Next()
		err = errors.Join(rows.Err(), rows.Close())
		if err != nil || found {
			return found, err
		}
	}
	return false, nil
}

// EndControlWayBack records that the old control server dropped the key that
// undid a move.
func (t *Tx) EndControlWayBack(ctx context.Context, id string) error {
	_, err := t.exec(ctx, `UPDATE control_moves SET way_back_ended = 1 WHERE id = ?`, id)
	return err
}

// SetControlGeneration moves the store on to a generation it leads under, as a
// move does on the new control server.
func (t *Tx) SetControlGeneration(ctx context.Context, generation int64, generationID string, now time.Time) error {
	_, err := t.exec(ctx, `UPDATE control_backup SET generation = ?, generation_id = ?, position = position + 1, last_position = -1,
		changed_at = ?, first_changed_at = CASE WHEN first_changed_at = 0 THEN ? ELSE first_changed_at END
		WHERE singleton = 1`, generation, generationID, millis(now), millis(now))
	return err
}

func affected(r sql.Result, err error) (bool, error) {
	if err != nil {
		return false, err
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

// ControlUndo is the receiving store's durable decision to stop leading.
type ControlUndo struct {
	Move  string
	Proof []byte
	MAC   []byte
}

// ControlUndo reads the receiving server's durable undo decision.
func (t *Tx) ControlUndo(ctx context.Context) (ControlUndo, error) {
	var u ControlUndo
	err := t.queryRow(ctx, "SELECT move_id, proof, mac FROM control_undo WHERE singleton = 1").Scan(&u.Move, &u.Proof, &u.MAC)
	if errors.Is(err, sql.ErrNoRows) {
		return u, ErrNotFound
	}
	return u, err
}

// CommitControlUndo and ConfirmControlMove compete for the same move state
// under the store's cross-process write transaction.
func (t *Tx) CommitControlUndo(ctx context.Context, u ControlUndo) (bool, error) {
	ok, err := affected(t.exec(ctx, `UPDATE control_moves SET state = ?, problem = ?
		WHERE id = ? AND state = ? AND received_at > 0`, ControlMoveCancelled, "The old control server took the control plane back", u.Move, ControlMoveMoved))
	if err != nil || !ok {
		return ok, err
	}
	return true, t.insert(ctx, "INSERT INTO control_undo (singleton, move_id, proof, mac) VALUES (1, ?, ?, ?)", u.Move, u.Proof, u.MAC)
}
