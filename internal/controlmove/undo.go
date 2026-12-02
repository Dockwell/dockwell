// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/gen/dockwell/agent/v1/agentv1connect"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// UndoConfig is the old control server taking the control plane back.
type UndoConfig struct {
	Dir      datadir.Dir
	Hostname string
	Now      func() time.Time
	// NewServerStopped queues retries while the receiving control server is
	// unreachable. It grants no permission to publish the staged store.
	NewServerStopped bool
	// ReviewAbandonment asks the owner to attest the permanent destruction
	// of the receiver's control state. It returns the authenticated actor.
	ReviewAbandonment func(context.Context, *store.DB, *seal.Key, Notice) (string, error)
	// Dial reaches the new control server, in a test; nil dials it.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	// Say prints a line of progress for the person who runs it.
	Say func(format string, args ...any)
}

// Undone is what taking the control plane back did.
type Undone struct {
	Notice     Notice
	Generation int64
	// AgentURL is where servers reach this control server again.
	AgentURL string
	// Servers are the servers the move took along, by name.
	Servers []string
	// Told is how many servers the new control server sent back here, or -1
	// when the undo was staged and still awaits proof.
	Told int
	// Abandoned says a passkey review authorized recovery from the snapshot.
	Abandoned bool
}

// ErrNoWayBack is a move whose way back ended.
var ErrNoWayBack = errors.New("there's no move to undo on this server")

// ErrConfirmed is a move the owner confirmed on the new control server, which
// can't be undone from here.
var ErrConfirmed = errors.New("the move was confirmed on the new control server, so it can't be undone from here any more. " +
	"Its sealed copy opens with the recovery passphrase alone, with dockwell open-backup")

// Undo takes the control plane back from the move this server keeps the key
// of, as it was when it moved, under a generation above the move's, so every
// server that reaches this one again follows it, and none follows the new one
// after. What the new control server changed since isn't in it.
//
// Before this server leads again, the new control server is told the newer
// generation, with the install's MAC, so it stops leading for good and sends
// its servers back here (ADR 0126). When it can't be reached, the undo stops,
// or remains staged for automated retries when the caller requested them.
func Undo(ctx context.Context, cfg UndoConfig) (Undone, error) {
	return undo(ctx, cfg, "")
}

func undo(ctx context.Context, cfg UndoConfig, pendingID string) (Undone, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Say == nil {
		cfg.Say = func(string, ...any) {}
	}
	lock, err := LockLocal(cfg.Dir.Root)
	if err != nil {
		return Undone{}, err
	}
	if lock == nil {
		return Undone{}, errors.New("Dockwell is using the data directory, so the undo can't start here yet. Try again once the other command finishes") //nolint:staticcheck // Dockwell is a proper noun.
	}
	defer lock.Close()
	if _, err := os.Stat(cfg.Dir.SealKey()); err == nil {
		return Undone{}, fmt.Errorf("this server runs a control plane again, in %s, so there's nothing to undo", cfg.Dir.Control())
	}
	if p, ok, err := currentPendingUndo(cfg.Dir); err != nil {
		return Undone{}, err
	} else if ok && (pendingID == "" || p.ID == pendingID) {
		if cfg.NewServerStopped && !p.Retry && p.Problem == "" {
			p.Retry = true
			if err := writePendingUndo(cfg.Dir.Root, p); err != nil {
				return Undone{}, err
			}
		}
		return finishPendingUndo(ctx, cfg, p)
	}
	if pendingID != "" {
		return Undone{}, ErrNoWayBack
	}
	n, ok := LatestNotice(cfg.Dir.Agent())
	if !ok {
		return Undone{}, ErrNoWayBack
	}
	if n.Postgres {
		return Undone{}, errors.New("this control plane kept its state in PostgreSQL, which an undo can't put back. Restore it from a control plane bundle instead")
	}
	moved := filepath.Join(cfg.Dir.Agent(), agent.MovedFolder)
	key, err := os.ReadFile(filepath.Join(moved, n.Move+".key")) //nolint:gosec // the agent's own folder
	if errors.Is(err, fs.ErrNotExist) {
		return Undone{}, ErrConfirmed
	}
	if err != nil {
		return Undone{}, err
	}
	defer clear(key)
	now := cfg.Now()
	if !n.WayBackUntil.IsZero() && now.After(n.WayBackUntil) {
		return Undone{}, fmt.Errorf("the way back from this move ended on %s", n.WayBackUntil.Format(time.DateOnly))
	}
	self, err := enroll.Load(cfg.Dir.Agent())
	if err != nil {
		return Undone{}, fmt.Errorf("this server's own agent identity can't be read, which the undo needs to reach the new control server: %w", err)
	}
	stage := filepath.Join(cfg.Dir.Root, "control.undo")
	if err := os.RemoveAll(stage); err != nil {
		return Undone{}, err
	}
	if _, err := controlbackup.ExtractWithKeyFile(ctx, filepath.Join(moved, n.Move+".bundle"), key, stage, n.Install); err != nil {
		return Undone{}, fmt.Errorf("the sealed copy doesn't open: %w", err)
	}
	fail := func(err error) (Undone, error) {
		_ = os.RemoveAll(stage)
		return Undone{}, err
	}
	installKey, err := seal.Load(filepath.Join(stage, "key"))
	if err != nil {
		return fail(err)
	}
	db, err := store.Open(ctx, filepath.Join(stage, "state.db"))
	if err != nil {
		return fail(err)
	}
	var out Undone
	var gen *agentv1.Generation
	var m store.ControlMove
	err = db.Update(ctx, func(tx *store.Tx) error {
		cur, err := tx.ControlBackup(ctx)
		if err != nil {
			return err
		}
		if m, err = tx.ControlMove(ctx, n.Move); err != nil {
			return fmt.Errorf("the sealed copy has no record of the move: %w", err)
		}
		number := Next(now, max(cur.Generation, n.Generation))
		gen = Signed(installKey, n.Install, number, NewGenerationID())
		if err := tx.SetControlGeneration(ctx, gen.GetNumber(), gen.GetId(), now); err != nil {
			return err
		}
		// The off-site copy's marker names the generation before the move, or
		// the move's, if the new control server sent a bundle; either gives way
		// to this one (ADR 0073).
		if err := controlbackup.Succeeds(ctx, tx, []controlbackup.Generation{
			{Number: cur.Generation, ID: cur.GenerationID}, {Number: n.Generation, ID: n.GenerationID},
		}); err != nil {
			return err
		}
		out.Generation = number
		if _, err := tx.CancelControlMove(ctx, n.Move, "Undone from the old control server"); err != nil {
			return err
		}
		if raw, err := tx.GetSetting(ctx, "agent.url"); err == nil {
			out.AgentURL = string(raw)
		}
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		for i := range servers {
			out.Servers = append(out.Servers, servers[i].Name)
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: "root on " + cfg.Hostname, Surface: store.SurfaceCLI,
			Action: ActionUndone, Subject: n.Move,
			Detail: fmt.Sprintf("Took the control plane back from %s, as it was when it moved", n.Address),
		})
	})
	if err == nil {
		if m.FromServer != self.ServerID {
			err = errors.New("this server's identity differs from the old control server's, so the undo can't start. Restore the old server's agent identity and try again")
		} else {
			err = db.Checkpoint(ctx)
		}
	}
	if err := errors.Join(err, db.Close()); err != nil {
		return fail(err)
	}
	if out.AgentURL == "" {
		return fail(errors.New("the sealed copy doesn't say where servers reached this control server, so they couldn't be sent back here"))
	}
	if err := syncDir(stage); err != nil {
		return fail(err)
	}

	// Keep this generation and stage across a lost answer, a failed local
	// install, or a restart. B returns proof only for this decision.
	p := pendingUndo{
		Move: n.Move, Address: n.Address, Generation: gen.GetNumber(), ID: gen.GetId(),
		ControlURL: out.AgentURL, Notice: n, Servers: out.Servers, Retry: cfg.NewServerStopped,
	}
	if err := writePendingUndo(cfg.Dir.Root, p); err != nil {
		// The file may have been renamed before the directory sync failed.
		return Undone{}, err
	}
	return finishPendingUndo(ctx, cfg, p)
}

func finishPendingUndo(ctx context.Context, cfg UndoConfig, p pendingUndo) (Undone, error) {
	if p.Problem != "" {
		return Undone{}, errors.New(p.Problem)
	}
	stage := filepath.Join(cfg.Dir.Root, "control.undo")
	installKey, err := seal.Load(filepath.Join(stage, "key"))
	if err != nil {
		return Undone{}, err
	}
	self, err := enroll.Load(cfg.Dir.Agent())
	if err != nil {
		return Undone{}, err
	}
	gen := Signed(installKey, p.Notice.Install, p.Generation, p.ID)
	out := Undone{Notice: p.Notice, Generation: p.Generation, AgentURL: p.ControlURL, Servers: p.Servers, Told: -1}
	var proof returnProof
	var told int
	if p.AbandonedBy == "" {
		var d store.ControlUndo
		told, d, err = fenceNewServer(ctx, cfg.Dial, self, p.Address, p.Move, gen, p.ControlURL)
		if err == nil {
			proof, err = verifyReturnDecision(installKey, p.Notice.Install, d)
			if err != nil {
				return Undone{}, err
			}
			if !proof.matches(p.Move, gen, p.ControlURL) {
				return Undone{}, errors.New("the receiving control server returned proof for another undo. Keep the restored server stopped and check the receiving server's move status")
			}
		}
	}
	moved := filepath.Join(cfg.Dir.Agent(), agent.MovedFolder)
	switch {
	case errors.Is(err, ErrConfirmed):
		p.Problem = err.Error()
		if writeErr := writePendingUndo(cfg.Dir.Root, p); writeErr != nil {
			return Undone{}, errors.Join(err, writeErr)
		}
		_ = os.Remove(filepath.Join(moved, p.Move+".key"))
		_ = os.RemoveAll(stage)
		return Undone{}, err
	case neverArrived(err) && cfg.ReviewAbandonment != nil:
		if err := reviewAbandonment(ctx, cfg, stage, installKey, &p); err != nil {
			return Undone{}, err
		}
	case err != nil && p.Retry && (neverArrived(err) || connect.CodeOf(err) == connect.CodeUnavailable || connect.CodeOf(err) == connect.CodeUnimplemented):
		cfg.Say("%s", pendingUndoMessage(p))
		return out, nil
	case err != nil:
		return Undone{}, fmt.Errorf("%w. %s Pass --new-server-stopped to queue retries", describeAt("the new control server", p.Address, err), pendingUndoMessage(p))
	}
	// The agent can renew between our first read and the receiver's fence.
	// Once the receiver answers, it can no longer commit another renewal.
	own, err := enroll.Load(cfg.Dir.Agent())
	if err != nil {
		return Undone{}, fmt.Errorf("can't read this server's agent identity again: %w. Check its files and retry the undo", err)
	}
	if own.ServerID != self.ServerID {
		return Undone{}, errors.New("this server's agent identity changed during the undo. Restore the original server's identity and retry")
	}

	db, err := store.Open(ctx, filepath.Join(stage, "state.db"))
	if err != nil {
		return Undone{}, err
	}
	authority, err := identity.Open(ctx, db, installKey, slog.New(slog.DiscardHandler))
	if err == nil {
		now := cfg.Now()
		if p.AbandonedBy != "" {
			err = recoverAfterAbandonment(ctx, db, authority, own, cfg.Dir, p, now)
		} else {
			err = db.Update(ctx, func(tx *store.Tx) error {
				if err := authority.InstallReturnWindow(ctx, tx, p.ID, now.Add(WayBack), proof.Servers, own.ServerID, own.Cert()); err != nil {
					return err
				}
				return tx.RecordEvent(ctx, store.Event{
					ID: id.New(id.Event), At: now, Actor: "system", Surface: store.SurfaceAutomatic,
					Action: ActionNewServerStopped, Subject: p.Move,
					Detail: fmt.Sprintf("The new control server at %s confirmed its durable fence", p.Address),
				})
			})
		}
	}
	if err == nil {
		err = db.Checkpoint(ctx)
	}
	if err := errors.Join(err, db.Close()); err != nil {
		return Undone{}, fmt.Errorf("can't install the verified certificate return window: %w. Run the undo again after fixing the store", err)
	}
	if err := syncDir(stage); err != nil {
		return Undone{}, err
	}
	if err := agent.KeepGeneration(cfg.Dir.Agent(), gen); err != nil {
		return Undone{}, err
	}
	if err := os.Rename(stage, cfg.Dir.Control()); err != nil {
		return Undone{}, fmt.Errorf("can't put the control plane back in %s: %w. Run the undo again after fixing the data directory", cfg.Dir.Control(), err)
	}
	if err := syncDir(cfg.Dir.Root); err != nil {
		return Undone{}, err
	}
	if _, err := os.Stat(filepath.Join(moved, "acme")); err == nil {
		_ = os.Rename(filepath.Join(moved, "acme"), cfg.Dir.ACME())
	}
	for _, name := range []string{p.Move + ".bundle", p.Move + ".key", p.Move + ".json"} {
		_ = os.Remove(filepath.Join(moved, name))
	}
	_ = os.Remove(filepath.Join(cfg.Dir.Root, PendingUndoFile))
	_ = syncDir(cfg.Dir.Root)
	out.Told = told
	out.Abandoned = p.AbandonedBy != ""
	if out.Abandoned {
		cfg.Say("Recovered the control plane after you confirmed the receiving server's data was destroyed.")
	} else {
		cfg.Say("The new control server at %s stopped leading for good, and sent %d of its servers back here.", p.Address, told)
	}
	return out, nil
}

func reviewAbandonment(ctx context.Context, cfg UndoConfig, stage string, key *seal.Key, p *pendingUndo) error {
	db, err := store.OpenExisting(ctx, filepath.Join(stage, "state.db"))
	if err != nil {
		return err
	}
	actor, err := cfg.ReviewAbandonment(ctx, db, key, p.Notice)
	if err := errors.Join(err, db.Close()); err != nil {
		return err
	}
	if actor == "" {
		return errors.New("the owner hasn't confirmed recovery. Review the recovery in the original panel")
	}
	p.AbandonedBy = actor
	p.RecoveryEvent = id.New(id.Event)
	return writePendingUndo(cfg.Dir.Root, *p)
}

func recoverAfterAbandonment(ctx context.Context, db *store.DB, authority *identity.Authority, own *enroll.Identity, dir datadir.Dir, p pendingUndo, now time.Time) error {
	next, err := own.NextKey()
	if err != nil {
		return err
	}
	csr, err := pki.CSR(next)
	if err != nil {
		return err
	}
	err = db.Update(ctx, func(tx *store.Tx) error {
		m, err := tx.ControlMove(ctx, p.Move)
		if err != nil {
			return err
		}
		if m.FromServer != own.ServerID {
			return errors.New("this server's identity differs from the original control server's. Restore the original agent identity and retry")
		}
		cert, err := authority.RecoverLocalCertificate(ctx, tx, own.ServerID, csr)
		if err != nil {
			return err
		}
		own.Replace(next, cert)
		if _, err := tx.GetEvent(ctx, p.RecoveryEvent); !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: p.RecoveryEvent, At: now, Actor: p.AbandonedBy, Surface: store.SurfacePanel,
			Action: ActionReceiverDestroyed, Subject: p.Move,
			Detail: fmt.Sprintf("Confirmed that the control data at %s and all copies that could start it again were destroyed", p.Address),
		})
	})
	if err != nil {
		return err
	}
	if err := own.Save(dir.Agent()); err != nil {
		return err
	}
	return syncDir(dir.Agent())
}

// fenceNewServer tells the new control server at address the generation this
// server takes the control plane back under, with its own server's
// certificate, and returns how many servers it sent back here.
func fenceNewServer(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), self *enroll.Identity, address, move string, gen *agentv1.Generation, back string) (int, store.ControlUndo, error) {
	tlsCfg, err := self.ClientTLSFor(address)
	if err != nil {
		return 0, store.ControlUndo{}, err
	}
	transport := enroll.ControlTransport(tlsCfg)
	if dial == nil {
		dial = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	}
	transport.DialContext = dial
	hc := &http.Client{Transport: transport}
	defer hc.CloseIdleConnections()
	c := agentv1connect.NewAgentServiceClient(hc, address, connect.WithGRPC())
	attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	res, err := c.CommitControlUndo(attempt, connect.NewRequest(&agentv1.CommitControlUndoRequest{MoveId: move, Generation: gen, ControlUrl: back}))
	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && connect.CodeOf(err) == connect.CodeUnknown {
			return 0, store.ControlUndo{}, connect.NewError(connect.CodeUnavailable, err)
		}
		return 0, store.ControlUndo{}, err
	}
	if res.Msg.GetConfirmed() {
		return 0, store.ControlUndo{}, ErrConfirmed
	}
	return int(res.Msg.GetTold()), store.ControlUndo{Move: move, Proof: res.Msg.GetReturnProof(), MAC: res.Msg.GetReturnProofMac()}, nil
}
