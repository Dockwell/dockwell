// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/gen/dockwell/agent/v1/agentv1connect"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/settings"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/store"
)

// SettingAdvertise is the setting that holds the agent listener's address as
// the servers reach it, which a move names, for a control server started with
// no --advertise-url (ADR 0126).
const SettingAdvertise = "control.advertise_url"

// receivingFolder is where the new machine takes the control plane in, beside
// the data directory's control folder, until it's whole.
const receivingFolder = "control.receiving"

// finishedFile marks a bundle the old control server said moved, so a receive
// that stopped after that goes on from there.
const finishedFile = "finished.json"

// FinishTries is how long the new machine asks again for the old control
// server's answer to finishing a move.
var FinishTries = 2 * time.Minute

// maxBundle bounds what the new machine takes in.
const maxBundle = 8 << 30

// ReceiveConfig is how the new machine takes the control plane over.
type ReceiveConfig struct {
	Ticket   string
	Dir      datadir.Dir
	Hostname string
	Build    buildinfo.Info
	// Say prints a line of progress for the person who runs it.
	Say func(format string, args ...any)
	Now func() time.Time
	// OldServerMoved finishes a move whose answer was lost, once a person saw
	// that the old control server runs as an agent of this one.
	OldServerMoved bool
	// FinishTries bounds how long a lost answer is asked for again.
	FinishTries time.Duration
	// StopBeforeFinish stops once the bundle opened, before the move finishes,
	// for a test of a handover that doesn't finish (DOCKWELL_TEST).
	StopBeforeFinish bool
}

// Received is the move that brought the control plane here.
type Received struct {
	Move       store.ControlMove
	Generation int64
	FromServer string
	// Unproven says the control plane leads only once an agent shows the old
	// control server finished the move.
	Unproven bool
}

type finished struct {
	Move       string `json:"move"`
	Digest     []byte `json:"digest"`
	Generation int64  `json:"generation"`
	ID         string `json:"generation_id"`
	FromServer string `json:"from_server"`
	// At is the old control server's address that handed it over.
	At string `json:"at,omitempty"`
	// Unproven is a move the old control server's answer was lost for: the new
	// control plane leads only once an agent shows the move's generation.
	Unproven bool `json:"unproven,omitempty"`
}

// Receive takes the control plane over with a move's ticket.
func Receive(ctx context.Context, cfg ReceiveConfig) (Received, error) {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Say == nil {
		cfg.Say = func(string, ...any) {}
	}
	if cfg.FinishTries == 0 {
		cfg.FinishTries = FinishTries
	}
	t, err := DecodeTicket(cfg.Ticket)
	if err != nil {
		return Received{}, err
	}
	stage := filepath.Join(cfg.Dir.Root, receivingFolder)
	if done, ok := readFinished(stage, t.GetMoveId()); ok {
		cfg.Say("Taking in the control plane the old control server already handed over.")
		return install(ctx, cfg, t, stage, done)
	}
	if taken, ok := readTaken(stage, t.GetMoveId()); ok {
		// The bundle arrived whole before; what's missing is the old control
		// server's word that the move finished.
		if cfg.OldServerMoved {
			cfg.Say("Finishing the move from the control plane taken in. This machine leads once the old control server's own agent shows it finished the move.")
			taken.Unproven = true
			return finishAndInstall(ctx, cfg, t, stage, taken)
		}
		res, err := finish(ctx, cfg, t, taken.At, taken.Digest)
		switch {
		case err == nil:
			if res.GetGeneration().GetId() != taken.ID {
				return Received{}, errors.New("the old control server finished the move under another generation than it sent, so this machine doesn't lead. Make a new ticket and run the command again")
			}
			return finishAndInstall(ctx, cfg, t, stage, taken)
		case connect.CodeOf(err) != connect.CodeFailedPrecondition:
			return Received{}, unfinished(taken.At, err)
		}
		// The old control server gave the handover back: start again.
		cfg.Say("The old control server gave the last handover back, so it starts again.")
	}
	if !time.Unix(t.GetExpires(), 0).After(cfg.Now()) {
		return Received{}, errors.New("this move ticket ran out. Make a new one with Move control server on the control server")
	}
	if err := checkTarget(cfg.Dir); err != nil {
		return Received{}, err
	}
	if cfg.OldServerMoved {
		return Received{}, errors.New("nothing was handed over to this machine yet, so there's no move to finish. Run the command again without --old-server-moved")
	}
	if err := os.RemoveAll(stage); err != nil {
		return Received{}, err
	}
	if err := datadir.Ensure(cfg.Dir.Root); err != nil {
		return Received{}, err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return Received{}, err
	}
	key, err := NewReceiverKey()
	if err != nil {
		return Received{}, err
	}
	req := &agentv1.ReceiveControlRequest{
		MoveId: t.GetMoveId(), Secret: t.GetSecret(), ReceiverKey: key.Public(),
		Schema: int32(store.SchemaVersion()), Hostname: cfg.Hostname, Build: cfg.Build.Proto(), //nolint:gosec // a schema version is small
	}
	var got takenIn
	var reached string
	var unreached []error
	for _, at := range t.GetControlUrls() {
		got, err = takeIn(ctx, cfg, t, at, req, key, stage)
		if err == nil {
			reached = at
			break
		}
		if !neverArrived(err) {
			return Received{}, describe(at, err)
		}
		unreached = append(unreached, describe(at, err))
	}
	if reached == "" {
		return Received{}, errors.Join(unreached...)
	}
	cfg.Say("Received the control plane, %s, sealed. Checking it.", sizeWords(got.size))
	if _, err := controlbackup.ExtractWithKeyFile(ctx, filepath.Join(stage, "bundle"), got.key, filepath.Join(stage, "control"), t.GetInstallId()); err != nil {
		return Received{}, fmt.Errorf("the control plane that arrived doesn't open: %w. Run the command again with the same ticket while it works", err)
	}
	clear(got.key)
	taken := finished{Move: t.GetMoveId(), Digest: got.digest, Generation: got.gen.GetNumber(), ID: got.gen.GetId(), FromServer: got.from, At: reached}
	if err := writeState(stage, takenFile, taken); err != nil {
		return Received{}, err
	}
	if cfg.StopBeforeFinish {
		return Received{}, errors.New("stopped before the move finished, as DOCKWELL_TEST_MOVE_STOP says")
	}
	res, err := finish(ctx, cfg, t, reached, got.digest)
	if err != nil {
		return Received{}, unfinished(reached, err)
	}
	if res.GetGeneration().GetNumber() != got.gen.GetNumber() || res.GetGeneration().GetId() != got.gen.GetId() {
		return Received{}, errors.New("the old control server finished the move under another generation than it sent, so this machine doesn't lead. Make a new ticket and run the command again")
	}
	cfg.Say("The old control server stopped leading, and told %d of its servers where the control plane went.", res.GetTold())
	return finishAndInstall(ctx, cfg, t, stage, taken)
}

// takenFile marks a bundle that arrived whole and opened, whose move the old
// control server hasn't said finished yet.
const takenFile = "taken.json"

func writeState(stage, name string, f finished) error {
	raw, err := json.Marshal(f)
	if err != nil {
		return err
	}
	return writePrivate(filepath.Join(stage, name), raw)
}

// finishAndInstall records that the move finished, then puts the control plane
// in place.
func finishAndInstall(ctx context.Context, cfg ReceiveConfig, t *agentv1.ControlMoveTicket, stage string, done finished) (Received, error) {
	if err := writeState(stage, finishedFile, done); err != nil {
		return Received{}, err
	}
	return install(ctx, cfg, t, stage, done)
}

// unfinished says a move whose finish didn't arrive, and what to do.
func unfinished(at string, err error) error {
	if neverArrived(err) {
		return fmt.Errorf("%w. If the old control server says it moved, as sudo dockwell role there prints agent and this machine's address, "+
			"run this again with --old-server-moved, and this machine leads once the old control server's own agent reaches it; otherwise run it again with the same ticket while it works", describe(at, err))
	}
	return describe(at, err)
}

// checkTarget refuses a machine that runs a control plane, or that is already
// a server of one.
func checkTarget(dir datadir.Dir) error {
	for _, path := range []string{dir.SealKey(), dir.StateDB()} {
		if _, err := os.Stat(path); err == nil {
			return fmt.Errorf("this machine already runs a control plane, in %s, so it can't take another one over. Use a new machine, or remove %s once nothing in it is needed", dir.Control(), dir.Control())
		}
	}
	if existing, err := enroll.Load(dir.Agent()); err == nil {
		return fmt.Errorf("this machine is a server of the control plane at %s, as %s. Take the control plane over on a new machine, as moving it to one of its servers isn't supported yet",
			existing.URL(), existing.ServerName)
	} else if !errors.Is(err, enroll.ErrNotJoined) {
		return err
	}
	return nil
}

type takenIn struct {
	key    []byte
	digest []byte
	gen    *agentv1.Generation
	from   string
	size   int64
}

// client reaches the old control server's agent listener, which proves it holds
// the install's CA with the ticket's pin.
func client(controlURL, pin string) (agentv1connect.AgentServiceClient, func(), error) {
	u, err := url.Parse(controlURL)
	if err != nil {
		return nil, nil, err
	}
	transport := enroll.ControlTransport(&tls.Config{
		MinVersion:         tls.VersionTLS13,
		ServerName:         u.Hostname(),
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection checks the chain against the ticket's CA pin
		VerifyConnection:   pki.VerifyPinned(pin),
	})
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.DialContext = (&net.Dialer{Timeout: 10 * time.Second}).DialContext
	hc := &http.Client{Transport: transport}
	return agentv1connect.NewAgentServiceClient(hc, controlURL, connect.WithGRPC()), hc.CloseIdleConnections, nil
}

func takeIn(ctx context.Context, cfg ReceiveConfig, t *agentv1.ControlMoveTicket, at string, req *agentv1.ReceiveControlRequest, key *ReceiverKey, stage string) (takenIn, error) {
	c, release, err := client(at, t.GetCaPin())
	if err != nil {
		return takenIn{}, err
	}
	defer release()
	stream, err := c.ReceiveControl(ctx, connect.NewRequest(req))
	if err != nil {
		return takenIn{}, err
	}
	defer stream.Close()
	out, err := os.OpenFile(filepath.Join(stage, "bundle"), os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600) //nolint:gosec // the receive's private folder
	if err != nil {
		return takenIn{}, err
	}
	defer out.Close()
	sum := sha256.New()
	var got takenIn
	var header *agentv1.ControlMoveHeader
	var written int64
	for stream.Receive() {
		msg := stream.Msg()
		switch {
		case msg.GetWaiting() != "":
			cfg.Say("Waiting: %s.", msg.GetWaiting())
		case msg.GetHeader() != nil:
			header = msg.GetHeader()
			if header.GetSize() <= 0 || header.GetSize() > maxBundle {
				return got, errors.New("the old control server named a bundle size this machine doesn't take")
			}
			if int(header.GetSchema()) > store.SchemaVersion() {
				return got, errors.New("the control plane's store is newer than this build of Dockwell. Install the old control server's version of Dockwell or newer here, then run the command again; the ticket still works")
			}
			if got.key, err = key.UnwrapKey(header.GetSealedKey(), t.GetSecret(), t.GetMoveId(), t.GetInstallId()); err != nil {
				return got, err
			}
			got.gen, got.from, got.size = header.GetGeneration(), header.GetFromServer(), header.GetSize()
			cfg.Say("The old control server stopped taking changes and is sending the control plane, %s.", sizeWords(header.GetSize()))
		case len(msg.GetPart()) > 0:
			if header == nil {
				return got, errors.New("the old control server sent the bundle before saying what it is")
			}
			written += int64(len(msg.GetPart()))
			if written > header.GetSize() {
				return got, errors.New("the old control server sent more than the bundle's size")
			}
			if _, err := io.MultiWriter(out, sum).Write(msg.GetPart()); err != nil {
				return got, err
			}
		case msg.GetDigest() != nil:
			got.digest = sum.Sum(nil)
			if header == nil || written != header.GetSize() || !bytes.Equal(got.digest, msg.GetDigest()) {
				return got, errors.New("the bundle arrived cut short or changed on the way. Run the command again with the same ticket while it works")
			}
		}
	}
	if err := stream.Err(); err != nil {
		return got, err
	}
	if got.digest == nil {
		return got, errors.New("the old control server stopped before sending the whole bundle. Run the command again with the same ticket while it works")
	}
	if err := out.Sync(); err != nil {
		return got, err
	}
	return got, out.Close()
}

// finish asks the old control server to end the move, and asks again while
// its answer doesn't arrive.
func finish(ctx context.Context, cfg ReceiveConfig, t *agentv1.ControlMoveTicket, at string, digest []byte) (*agentv1.FinishControlMoveResponse, error) {
	deadline := cfg.Now().Add(cfg.FinishTries)
	for {
		c, release, err := client(at, t.GetCaPin())
		if err != nil {
			return nil, err
		}
		attempt, cancel := context.WithTimeout(ctx, 30*time.Second)
		res, err := c.FinishControlMove(attempt, connect.NewRequest(&agentv1.FinishControlMoveRequest{MoveId: t.GetMoveId(), Secret: t.GetSecret(), Digest: digest}))
		cancel()
		release()
		if err == nil {
			return res.Msg, nil
		}
		if !neverArrived(err) || !cfg.Now().Before(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func readFinished(stage, move string) (finished, bool) { return readState(stage, finishedFile, move) }

func readTaken(stage, move string) (finished, bool) { return readState(stage, takenFile, move) }

func readState(stage, name, move string) (finished, bool) {
	raw, err := os.ReadFile(filepath.Join(stage, name)) //nolint:gosec // the receive's own folder
	if err != nil {
		return finished{}, false
	}
	var f finished
	if json.Unmarshal(raw, &f) != nil || f.Move != move {
		return finished{}, false
	}
	return f, true
}

// install puts the control plane it took in in place, leading under the move's
// generation.
func install(ctx context.Context, cfg ReceiveConfig, t *agentv1.ControlMoveTicket, stage string, done finished) (Received, error) {
	staged := filepath.Join(stage, "control")
	if _, err := os.Stat(staged); err != nil {
		if _, placed := os.Stat(cfg.Dir.StateDB()); placed == nil {
			// It was put in place before a stop: what's left is the receive's folder.
			_ = os.RemoveAll(stage)
			return placedMove(ctx, cfg, done)
		}
		return Received{}, fmt.Errorf("the control plane taken in isn't in %s any more: %w", staged, err)
	}
	db, err := store.Open(ctx, filepath.Join(staged, "state.db"))
	if err != nil {
		return Received{}, err
	}
	now := cfg.Now()
	var m store.ControlMove
	err = db.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.ReceiveControlMove(ctx, done.Move, done.Digest, now, now.Add(WayBack)); err != nil {
			return err
		}
		var err error
		if m, err = tx.ControlMove(ctx, done.Move); err != nil {
			return err
		}
		before, err := tx.ControlBackup(ctx)
		if err != nil {
			return err
		}
		if err := tx.SetControlGeneration(ctx, done.Generation, done.ID, now); err != nil {
			return err
		}
		// The off-site copy's marker names the generation before the move, which
		// gives way to the move's (ADR 0073).
		if before.Generation != done.Generation || before.GenerationID != done.ID {
			if err := controlbackup.Succeeds(ctx, tx, []controlbackup.Generation{{Number: before.Generation, ID: before.GenerationID}}); err != nil {
				return err
			}
		}
		if err := tx.PutSetting(ctx, SettingAdvertise, []byte(t.GetAddress())); err != nil {
			return err
		}
		if m.PanelDomain != "" {
			if err := settings.PutPanelSet(ctx, tx, settings.PanelSet{Domain: m.PanelDomain, BehindProxy: m.Panel == PanelProxy}); err != nil {
				return err
			}
		}
		// The old control server's record of the move stays behind with its
		// store, so the move is on this one's Activity.
		if err := tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: m.PreparedAt.Add(time.Millisecond), Actor: "system", Surface: store.SurfaceAutomatic,
			Action: ActionMoved, Subject: done.Move, Target: done.FromServer,
			Detail: "The control plane moved to " + m.Address + "; the old control server stays as one of its servers",
		}); err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: "root on " + cfg.Hostname, Surface: store.SurfaceCLI,
			Action: ActionReceived, Subject: done.Move, Target: done.FromServer,
			Detail: "The control plane moved here, to " + cfg.Hostname,
		})
	})
	if err := errors.Join(err, db.Close()); err != nil {
		return Received{}, fmt.Errorf("can't record the move in the control plane taken in: %w", err)
	}
	if done.Unproven {
		if err := writeAwaiting(staged, awaitingProof{Move: done.Move, Generation: done.Generation, ID: done.ID}); err != nil {
			return Received{}, err
		}
	}
	if err := datadir.Ensure(cfg.Dir.Root); err != nil {
		return Received{}, err
	}
	// A control folder with no control plane in it, as a first start that failed
	// leaves, goes aside.
	if _, err := os.Stat(cfg.Dir.Control()); err == nil {
		if err := os.Rename(cfg.Dir.Control(), cfg.Dir.Control()+".unused-"+now.UTC().Format("20060102-150405")); err != nil {
			return Received{}, fmt.Errorf("can't set aside %s, which holds no control plane: %w", cfg.Dir.Control(), err)
		}
	}
	if err := os.Rename(staged, cfg.Dir.Control()); err != nil {
		return Received{}, fmt.Errorf("can't put the control plane in place at %s: %w", cfg.Dir.Control(), err)
	}
	// The control plane is in place for good, with awaiting.json in it when it
	// leads only once proven.
	if err := syncDir(cfg.Dir.Root); err != nil {
		return Received{}, err
	}
	if err := os.RemoveAll(stage); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Received{}, err
	}
	return Received{Move: m, Generation: done.Generation, FromServer: done.FromServer, Unproven: done.Unproven}, nil
}

// placedMove reads the move a control plane put in place before a stop holds.
func placedMove(ctx context.Context, cfg ReceiveConfig, done finished) (Received, error) {
	db, err := store.Open(ctx, cfg.Dir.StateDB())
	if err != nil {
		return Received{}, err
	}
	defer db.Close()
	var m store.ControlMove
	if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, done.Move); return err }); err != nil {
		return Received{}, err
	}
	return Received{Move: m, Generation: done.Generation, FromServer: done.FromServer, Unproven: done.Unproven}, nil
}

// neverArrived reports a call that didn't reach the old control server.
func neverArrived(err error) bool {
	code := connect.CodeOf(err)
	return err != nil && (code == connect.CodeUnavailable || code == connect.CodeDeadlineExceeded)
}

func describe(at string, err error) error { return describeAt("the old control server", at, err) }

// describeAt says what went wrong reaching who, at at.
func describeAt(who, at string, err error) error {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		switch cerr.Code() {
		case connect.CodeUnavailable:
			return fmt.Errorf("can't reach %s at %s: %s. Check that its port is open from this machine", who, at, cerr.Message())
		case connect.CodeDeadlineExceeded:
			return fmt.Errorf("%s at %s didn't answer in time", who, at)
		default:
			return errors.New(cerr.Message())
		}
	}
	return fmt.Errorf("taking the control plane over from %s failed: %w", at, err)
}

func sizeWords(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/1e6)
	default:
		return fmt.Sprintf("%d KB", max(1, n/1000))
	}
}
