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
	// NewServerStopped undoes the move though the new control server can't be
	// reached to stop it leading, as the person says it's stopped for good.
	NewServerStopped bool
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
	// when it couldn't be reached.
	Told int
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
// unless the person says it's stopped for good.
func Undo(ctx context.Context, cfg UndoConfig) (Undone, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Say == nil {
		cfg.Say = func(string, ...any) {}
	}
	if _, err := os.Stat(cfg.Dir.SealKey()); err == nil {
		return Undone{}, fmt.Errorf("this server runs a control plane again, in %s, so there's nothing to undo", cfg.Dir.Control())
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
		err = takeOwnCertificate(ctx, db, installKey, self, m.FromServer, m.PreparedAt)
	}
	if err := errors.Join(err, db.Close()); err != nil {
		return fail(err)
	}
	if out.AgentURL == "" {
		return fail(errors.New("the sealed copy doesn't say where servers reached this control server, so they couldn't be sent back here"))
	}

	// The new control server stops leading before this one leads again.
	out.Told = -1
	told, err := fenceNewServer(ctx, cfg.Dial, self, n.Address, n.Move, gen, out.AgentURL)
	switch {
	case errors.Is(err, ErrConfirmed):
		// The way back ended there: this server drops its key, as it would have
		// been asked to.
		_ = os.Remove(filepath.Join(moved, n.Move+".key"))
		return fail(err)
	case err != nil && neverArrived(err) && cfg.NewServerStopped:
		// It may only be out of reach: the control plane goes on asking it to stop
		// leading until it answers (ADR 0126).
		if err := writePendingUndo(stage, pendingUndo{
			Move: n.Move, Address: n.Address, Generation: gen.GetNumber(), ID: gen.GetId(), ControlURL: out.AgentURL, Until: n.WayBackUntil,
		}); err != nil {
			return fail(err)
		}
		cfg.Say("Can't reach the new control server at %s, so this server takes the control plane back without it. "+
			"Once Dockwell starts here, it asks the new control server every minute to stop leading for good, until it answers or the way back ends.", n.Address)
	case err != nil && neverArrived(err):
		return fail(fmt.Errorf("%w. This server takes the control plane back only once the new control server stops leading, so the two never lead at once. "+
			"Run this again once it's reachable. If it's stopped, or can't be reached for long, run sudo dockwell control move undo --new-server-stopped, and this server goes on asking it to stop",
			describeAt("the new control server", n.Address, err)))
	case err != nil:
		return fail(fmt.Errorf("the new control server at %s didn't stop leading, so the control plane stays there: %w", n.Address, describeAt("the new control server", n.Address, err)))
	default:
		out.Told = told
		cfg.Say("The new control server at %s stopped leading for good, and sent %d of its servers back here.", n.Address, told)
	}

	// Servers renewed their certificates with the new control server while it
	// led. Each is taken once as it connects, if it was signed before the new
	// control server stopped leading, or the undo went on without it: what this
	// store signs once it's back is its own (ADR 0073). Certificates keep their
	// time to the second, so the window ends at the next whole second, which this
	// server waits for before it puts the store back.
	after := m.PreparedAt
	if after.IsZero() {
		after = n.MovedAt
	}
	before := cfg.Now().Truncate(time.Second).Add(time.Second)
	if err := openTakeWindow(ctx, filepath.Join(stage, "state.db"), after, before, now.Add(WayBack)); err != nil {
		return fail(fmt.Errorf("can't record which certificates the control plane taken back takes: %w. The new control server already stopped leading, so run sudo dockwell control move undo again", err))
	}
	if wait := before.Sub(cfg.Now()); wait > 0 {
		time.Sleep(wait)
	}

	// This server's own agent follows no control plane below the undo's.
	if err := agent.KeepGeneration(cfg.Dir.Agent(), gen); err != nil {
		return fail(err)
	}
	if err := os.Rename(stage, cfg.Dir.Control()); err != nil {
		return Undone{}, fmt.Errorf("can't put the control plane back in %s: %w. The new control server already stopped leading, so run sudo dockwell control move undo again once that's fixed", cfg.Dir.Control(), err)
	}
	_ = syncDir(cfg.Dir.Root)
	// The panel's certificate goes back where the control plane keeps it.
	if _, err := os.Stat(filepath.Join(moved, "acme")); err == nil {
		_ = os.Rename(filepath.Join(moved, "acme"), cfg.Dir.ACME())
	}
	for _, name := range []string{n.Move + ".bundle", n.Move + ".key", n.Move + ".json"} {
		_ = os.Remove(filepath.Join(moved, name))
	}
	out.Notice = n
	return out, nil
}

// takeOwnCertificate makes this server's own agent's certificate, which it may
// have renewed with the new control server, its current one in the store taken
// back, so it leads its own server as it starts (ADR 0126).
func takeOwnCertificate(ctx context.Context, db *store.DB, key *seal.Key, self *enroll.Identity, server string, after time.Time) error {
	if self.ServerID != server {
		return fmt.Errorf("this server's own agent is %s, but the move took the control plane from %s, so this isn't the server to undo it on", self.ServerID, server)
	}
	authority, err := identity.Open(ctx, db, key, slog.New(slog.DiscardHandler))
	if err != nil {
		return err
	}
	cert := self.Cert()
	var took bool
	if err := db.Update(ctx, func(tx *store.Tx) (err error) {
		took, err = authority.TakeOwn(ctx, tx, server, cert, after)
		return err
	}); err != nil || took {
		return err
	}
	// A certificate from before the move is the store's already; otherwise this
	// agent's isn't one the install signed for it.
	if _, err := authority.CheckConnection(ctx, server, pki.SerialString(cert)); err != nil {
		return fmt.Errorf("this server's own agent's certificate isn't one the control plane taken back trusts: %w", err)
	}
	return nil
}

// openTakeWindow has the store taken back take, once for each server, the
// certificates the new control server signed between after and before.
func openTakeWindow(ctx context.Context, path string, after, before, until time.Time) error {
	db, err := store.Open(ctx, path)
	if err != nil {
		return err
	}
	err = db.Update(ctx, func(tx *store.Tx) error { return identity.TakeCertificatesAfter(ctx, tx, after, before, until) })
	return errors.Join(err, db.Close())
}

// fenceNewServer tells the new control server at address the generation this
// server takes the control plane back under, with its own server's
// certificate, and returns how many servers it sent back here.
func fenceNewServer(ctx context.Context, dial func(ctx context.Context, network, addr string) (net.Conn, error), self *enroll.Identity, address, move string, gen *agentv1.Generation, back string) (int, error) {
	tlsCfg, err := self.ClientTLSFor(address)
	if err != nil {
		return 0, err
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
	res, err := c.UndoControlMove(attempt, connect.NewRequest(&agentv1.UndoControlMoveRequest{MoveId: move, Generation: gen, ControlUrl: back}))
	if err != nil {
		var netErr net.Error
		if errors.As(err, &netErr) && connect.CodeOf(err) == connect.CodeUnknown {
			return 0, connect.NewError(connect.CodeUnavailable, err)
		}
		return 0, err
	}
	if res.Msg.GetConfirmed() {
		return 0, ErrConfirmed
	}
	return int(res.Msg.GetTold()), nil
}
