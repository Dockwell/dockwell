// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"bytes"
	"context"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestCLIConfirmUsesTheRunningControlPlaneOrLocksTheStoppedStore(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		dir := datadir.Dir{Root: t.TempDir()}
		if err := datadir.Ensure(dir.Control()); err != nil {
			t.Fatal(err)
		}
		env := map[string]string{"DOCKWELL_DATA_DIR": dir.Root}
		location := dir.StateDB()
		if backend == store.Postgres {
			location = storetest.New(t, backend)
			env[envDatabase] = location
		}
		logger := slog.New(slog.DiscardHandler)
		db, _, _, err := openState(ctx, logger, dir, location)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		move := seedReceivedMove(t, db)

		selection, err := controlmove.LocalStoreSelection(location)
		if err != nil {
			t.Fatal(err)
		}
		t.Run("running after a temporary accept error", func(t *testing.T) {
			lock, err := controlmove.LockLocal(dir.Root)
			if err != nil || lock == nil {
				t.Fatalf("lock = %v, %v", lock, err)
			}
			defer lock.Close()
			confirm := func() result { return run(t, env, "control", "move", "confirm") }
			if r := confirm(); r.code == exitOK || !strings.Contains(r.err, "socket didn't answer") {
				t.Fatalf("confirm while the control plane is starting = %d %q", r.code, r.err)
			}
			ln, err := controlmove.ListenLocal(t.Context(), lock)
			if err != nil {
				t.Fatal(err)
			}
			serving, stop := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() {
				done <- serve.Serve(serving, &firstAcceptEMFILE{Listener: ln}, controlmove.LocalHandler(db, selection), serve.Options{
					Name: "local commands", Logger: logger,
				})
			}()
			defer func() {
				stop()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			for _, override := range []struct{ location, want string }{
				{"postgres://%", "PostgreSQL URL is invalid"},
				{"postgres://postgres@127.0.0.1/elsewhere", "differs from the running control plane"},
				{filepath.Join(dir.Root, "other.db"), "differs from the running control plane"},
			} {
				if r := run(t, env, "control", "move", "confirm", "--database", override.location); r.code == exitOK || !strings.Contains(r.err, override.want) {
					t.Fatalf("a mismatched online override = %d %q", r.code, r.err)
				}
			}
			db.Fence("the old control server is taking the control plane back")
			defer db.Lift()
			if r := confirm(); r.code == exitOK || !strings.Contains(r.err, "taking the control plane back") {
				t.Fatalf("confirm while the running store is fenced = %d %q", r.code, r.err)
			}
			if backend == store.SQLite {
				if r := run(t, env, "control", "move", "confirm", "--database", location); r.code == exitOK || !strings.Contains(r.err, "taking the control plane back") {
					t.Fatalf("confirm naming the running SQLite store = %d %q", r.code, r.err)
				}
			}
		})

		if r := run(t, env, "control", "move", "confirm"); r.code != exitOK || !strings.Contains(r.out, "Confirmed the move.") {
			t.Fatalf("confirm with the control plane stopped = %d %q %q", r.code, r.out, r.err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			m, err := tx.ControlMove(ctx, move)
			if err != nil {
				return err
			}
			if m.State != store.ControlMoveConfirmed {
				t.Errorf("the move is %s after confirmation", m.State)
			}
			events, err := tx.ListEvents(ctx, 20)
			for _, event := range events {
				if event.Action == controlmove.ActionConfirmed && event.Actor == actor() && event.Surface == store.SurfaceCLI {
					return err
				}
			}
			t.Error("the CLI confirmation is missing from Activity")
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// firstAcceptEMFILE injects descriptor exhaustion before the confirm socket
// handles a request. The client still reaches the running store after retry.
type firstAcceptEMFILE struct {
	net.Listener
	failed bool
}

func (l *firstAcceptEMFILE) Accept() (net.Conn, error) {
	if !l.failed {
		l.failed = true
		return nil, &net.OpError{Op: "accept", Net: "unix", Err: syscall.EMFILE}
	}
	return l.Listener.Accept()
}

func TestUndoReviewEscapesReceiver(t *testing.T) {
	t.Parallel()
	handler := undoReviewPage(nil, "", `<&"'`, nil)
	resp := httptest.NewRecorder()
	handler.ServeHTTP(resp, httptest.NewRequest(http.MethodGet, undoReviewPath, http.NoBody))
	if resp.Code != http.StatusOK || strings.Count(resp.Body.String(), "&lt;&amp;&#34;&#39;") != 2 {
		t.Fatalf("the review didn't escape both mentions of the receiver: %d %s", resp.Code, resp.Body.String())
	}
}

func seedReceivedMove(t *testing.T, db *store.DB) string {
	t.Helper()
	ctx := t.Context()
	const move = "mov_1"
	now := time.Now()
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateControlMove(ctx, store.ControlMove{
			ID: move, Address: "https://203.0.113.9:7443", PlanDigest: "d", SecretHash: []byte("h"),
			ExpiresAt: now.Add(time.Hour), Actor: "tests", CreatedAt: now, FromServer: "srv_old",
		}); err != nil {
			return err
		}
		if _, err := tx.PrepareControlMove(ctx, move, "new", []byte("k"), 5, "gen_5", now); err != nil {
			return err
		}
		_, err := tx.ReceiveControlMove(ctx, move, []byte("d"), now, now.Add(time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return move
}

// The move's ticket never goes on a command line, where every user of the
// machine can read it: receive takes it from DOCKWELL_RECEIVE, as the install
// script hands it over, or from standard input, and refuses one given as an
// argument without echoing it (L5).
func TestReceiveTakesTheTicketOffTheCommandLine(t *testing.T) {
	t.Parallel()
	r := run(t, map[string]string{"DOCKWELL_DATA_DIR": t.TempDir()}, "control", "receive", "dwm1.secretpart")
	if r.code == exitOK || !strings.Contains(r.err, "doesn't take the ticket on the command line") || strings.Contains(r.err, "secretpart") {
		t.Fatalf("receive with the ticket as an argument = %d, %q", r.code, r.err)
	}
	piped := IO{Getenv: func(string) string { return "" }, In: strings.NewReader("  dwm1.piped\n"), Interactive: func() bool { return false }, Err: &bytes.Buffer{}}
	if got, err := receiveTicket(piped); err != nil || got != "dwm1.piped" {
		t.Fatalf("a piped ticket = %q, %v", got, err)
	}
	asked := &bytes.Buffer{}
	typed := IO{Getenv: func(string) string { return "" }, In: strings.NewReader("dwm1.typed\n"), Interactive: func() bool { return true }, Err: asked}
	if got, err := receiveTicket(typed); err != nil || got != "dwm1.typed" || !strings.Contains(asked.String(), "Paste the ticket") {
		t.Fatalf("a typed ticket = %q, %v, asked %q", got, err, asked.String())
	}
	fromEnv := IO{Getenv: func(k string) string { return map[string]string{envReceive: "dwm1.env"}[k] }, In: strings.NewReader("dwm1.stdin\n"), Interactive: func() bool { return false }}
	if got, err := receiveTicket(fromEnv); err != nil || got != "dwm1.env" {
		t.Fatalf("a ticket in %s = %q, %v", envReceive, got, err)
	}
	none := IO{Getenv: func(string) string { return "" }, In: strings.NewReader(""), Interactive: func() bool { return false }}
	if _, err := receiveTicket(none); err == nil {
		t.Fatal("no ticket at all was taken")
	}
}

// newControlPlane is a control plane's data directory, with its key and store,
// as a first start leaves it.
func newControlPlane(t *testing.T) (datadir.Dir, *store.DB) {
	t.Helper()
	dir := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(dir.Control()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir.SealKey(), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	return dir, db
}

// A machine is set aside for a move only when the control plane it made at its
// install is empty: a store kept elsewhere, as in Postgres, or one holding a
// change, is refused with why (L10, L11).
func TestOnlyAnEmptyControlPlaneIsSetAsideForAMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	quiet := IO{Getenv: func(string) string { return "" }}
	elsewhere := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(elsewhere.Control()); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(elsewhere.SealKey(), []byte("key"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := setAsideNewInstall(ctx, quiet, elsewhere, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("a control plane kept in Postgres = %v, want refused, naming PostgreSQL", err)
	}

	dir, db := newControlPlane(t)
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		return tx.CreateChange(ctx, store.Change{ID: "chg_1", Summary: "s", Actor: "tests", State: store.ChangeApplied, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: time.Now()})
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if _, err := setAsideNewInstall(ctx, quiet, dir, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "services or changes") {
		t.Fatalf("a control plane with a change = %v, want refused", err)
	}
	if _, err := os.Stat(dir.Control()); err != nil {
		t.Fatalf("a refused control plane was set aside: %v", err)
	}

	empty, db := newControlPlane(t)
	_ = db.Close()
	out := &bytes.Buffer{}
	if _, err := setAsideNewInstall(ctx, quiet, empty, out); err != nil || !strings.Contains(out.String(), "Set aside") {
		t.Fatalf("an empty control plane = %v, %q; want it set aside", err, out.String())
	}
}

// A store whose control plane moved away doesn't lead again, as one restored
// from a backup of its files or a snapshot would; a handover a stop left behind
// is given back as it starts (L4, L1).
func TestAStoreThatMovedAwayDoesntLeadAgain(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	now := time.Now().UTC().Truncate(time.Millisecond)
	_, db := newControlPlane(t)
	defer db.Close()
	if err := checkMovedAway(ctx, logger, db); err != nil {
		t.Fatalf("a store that never moved: %v", err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateControlMove(ctx, store.ControlMove{
			ID: "mov_1", Address: "https://203.0.113.9:7443", PlanDigest: "d", SecretHash: []byte("h"),
			ExpiresAt: now.Add(time.Hour), Actor: "tests", CreatedAt: now, FromServer: "srv_old",
		}); err != nil {
			return err
		}
		_, err := tx.PrepareControlMove(ctx, "mov_1", "new", []byte("k"), 5, "gen_5", now)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkMovedAway(ctx, logger, db); err != nil {
		t.Fatalf("a handover left behind: %v", err)
	}
	var m store.ControlMove
	if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, "mov_1"); return err }); err != nil || m.State != store.ControlMoveReady {
		t.Fatalf("the handover left behind = %+v, %v; want given back", m, err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if _, err := tx.PrepareControlMove(ctx, "mov_1", "new", []byte("k"), 5, "gen_5", now); err != nil {
			return err
		}
		_, err := tx.CommitControlMove(ctx, "mov_1", []byte("d"), now, now.Add(time.Hour))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := checkMovedAway(ctx, logger, db); err == nil || !strings.Contains(err.Error(), "moved to https://203.0.113.9:7443") {
		t.Fatalf("a store that moved away = %v, want refused, naming where it went", err)
	}
}

// A machine left with a control plane that doesn't lead, as one an undo took
// back or one that waits for a proof that never came, takes a control plane
// over again: it's set aside with its own server's identity, though it holds the
// moved store's owner and servers, when nothing was placed on that server
// (#1003's re-check, N6).
func TestAControlPlaneThatDoesntLeadIsSetAsideForAMove(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	quiet := IO{Getenv: func(string) string { return "" }}
	ca, err := pki.NewCA("ins_test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	stopped := func(t *testing.T, mark, controlURL string) datadir.Dir {
		t.Helper()
		return stoppedControlPlane(t, ca, mark, controlURL)
	}
	for _, mark := range []string{controlmove.SupersededFile, controlmove.AwaitingFile} {
		t.Run(mark, func(t *testing.T) {
			t.Parallel()
			dir := stopped(t, mark, "https://127.0.0.1:7443")
			out := &bytes.Buffer{}
			if _, err := setAsideNewInstall(ctx, quiet, dir, out); err != nil || !strings.Contains(out.String(), "Set aside") {
				t.Fatalf("a control plane with %s = %v, %q; want it set aside", mark, err, out.String())
			}
			for _, path := range []string{dir.Control(), dir.Agent()} {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Fatalf("%s is still in place: %v", path, err)
				}
				if aside, _ := filepath.Glob(path + ".unused-*"); len(aside) != 1 {
					t.Fatalf("%s wasn't set aside, only %v", path, aside)
				}
			}
		})
	}
	t.Run("its server holds something", func(t *testing.T) {
		t.Parallel()
		dir := stopped(t, controlmove.SupersededFile, "https://127.0.0.1:7443")
		if err := os.MkdirAll(filepath.Join(dir.Agent(), desired.Folder), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir.Agent(), desired.Folder, "abc.rec"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := setAsideNewInstall(ctx, quiet, dir, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "holds what was placed on it") {
			t.Fatalf("a control plane whose own server holds something = %v, want refused", err)
		}
		if _, err := os.Stat(dir.Agent()); err != nil {
			t.Fatalf("a refused server's identity was set aside: %v", err)
		}
	})
	t.Run("a server of another control plane", func(t *testing.T) {
		t.Parallel()
		dir := stopped(t, controlmove.SupersededFile, "https://198.51.100.4:7443")
		if _, err := setAsideNewInstall(ctx, quiet, dir, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "is a server of the control plane at") {
			t.Fatalf("a machine that's a server of another control plane = %v, want refused", err)
		}
	})
}

// stoppedControlPlane is a data directory whose control plane doesn't lead, as
// mark says, with the moved store's two servers and its own server's identity,
// which reaches the control plane at controlURL.
func stoppedControlPlane(t *testing.T, ca *pki.CA, mark, controlURL string) datadir.Dir {
	t.Helper()
	ctx := t.Context()
	dir, db := newControlPlane(t)
	now := time.Now()
	if err := db.Update(ctx, func(tx *store.Tx) error {
		for _, id := range []string{"srv_old", "srv_new"} {
			if err := tx.CreateServer(ctx, store.Server{ID: id, Name: id, CreatedAt: now, CertSerial: id, CertNotAfter: now.Add(time.Hour), CertKeyHash: []byte(id)}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	if err := os.WriteFile(filepath.Join(dir.Control(), mark), []byte(`{"move":"mov_1","generation":5,"generation_id":"gen_5"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key, csr, _ := pki.NewServerKey()
	cert, err := ca.SignServer(csr, "srv_new", now)
	if err != nil {
		t.Fatal(err)
	}
	if err := enroll.New("srv_new", "new", controlURL, key, cert, ca.Certificate()).Save(dir.Agent()); err != nil {
		t.Fatal(err)
	}
	return dir
}

// A receive run again on a machine whose control plane waits for proof sets
// that control plane aside, and when the receive then fails, as with a ticket
// that ran out, puts it back, with its own server's identity, and says so:
// the machine is never left with nothing to lead (#1003's re-check 2, R2).
func TestAFailedReceivePutsBackWhatItSetAside(t *testing.T) {
	t.Parallel()
	ca, err := pki.NewCA("ins_test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	dir := stoppedControlPlane(t, ca, controlmove.AwaitingFile, "https://127.0.0.1:7443")
	ranOut := controlmove.EncodeTicket(&agentv1.ControlMoveTicket{
		ControlUrls: []string{"https://127.0.0.1:1"}, CaPin: ca.Pin(), MoveId: "mov_2", Secret: make([]byte, controlmove.SecretSize),
		Expires: time.Now().Add(-time.Minute).Unix(), Address: "https://new.test:7443", InstallId: "ins_test",
	})
	r := run(t, map[string]string{"DOCKWELL_DATA_DIR": dir.Root, envReceive: ranOut}, "control", "receive")
	if r.code == exitOK || !strings.Contains(r.err, "ticket ran out") {
		t.Fatalf("receive with a ticket that ran out = %d, %q", r.code, r.err)
	}
	if !strings.Contains(r.out, "Set aside the control plane that waits") || !strings.Contains(r.out, "Put back the control plane that waits") {
		t.Fatalf("the receive says %q, want it to say what it set aside and put back", r.out)
	}
	for _, path := range []string{dir.Control(), dir.Agent()} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s isn't back in place: %v", path, err)
		}
		if aside, _ := filepath.Glob(path + ".unused-*"); len(aside) != 0 {
			t.Fatalf("%s is still set aside too: %v", path, aside)
		}
	}
	if controlmove.StoppedLeading(dir.Control()) == "" {
		t.Fatal("the control plane put back lost the mark that it waits for proof")
	}
	if _, err := enroll.Load(dir.Agent()); err != nil {
		t.Fatalf("its own server's identity isn't back: %v", err)
	}

	// A control plane put in place meanwhile keeps its place, and neither
	// folder set aside goes back, so the two are never mixed.
	quiet := IO{Getenv: func(string) string { return "" }}
	aside, err := setAsideNewInstall(t.Context(), quiet, dir, &bytes.Buffer{})
	if err != nil || aside == nil {
		t.Fatalf("setting aside again = %v, %v", aside, err)
	}
	if err := os.Mkdir(dir.Control(), 0o700); err != nil {
		t.Fatal(err)
	}
	said := &bytes.Buffer{}
	aside.putBack(quiet, dir, said, said)
	if !strings.Contains(said.String(), "Left the control plane that waits") {
		t.Fatalf("putting back over a control plane in place says %q", said.String())
	}
	if _, err := os.Stat(dir.Agent()); !os.IsNotExist(err) {
		t.Fatalf("its own server's identity went back beside another control plane: %v", err)
	}
}
