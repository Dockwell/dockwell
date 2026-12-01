// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"crypto/sha256"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// oldControlServer is a control server with its own agent, in a data directory
// of its own, as dockwell run keeps one.
func oldControlServer(t *testing.T) (*fixture, datadir.Dir) {
	t.Helper()
	dir := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(dir.Control()); err != nil {
		t.Fatal(err)
	}
	key, err := seal.LoadOrCreate(dir.SealKey())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	f := setUp(t, db, key, dir.SealKey(), dir.Root)
	sk, csr, _ := pki.NewServerKey()
	own, err := f.auth.EnrollLocal(t.Context(), csr, "own")
	if err != nil {
		t.Fatal(err)
	}
	f.own = own.Server.ID
	if err := enroll.New(own.Server.ID, own.Server.Name, "https://127.0.0.1:7443", sk, own.Cert, f.auth.CA().Certificate()).Save(dir.Agent()); err != nil {
		t.Fatal(err)
	}
	return f, dir
}

// The commit is durable before anyone hears of it: the store is checkpointed
// and a mark is kept beside the bundle. A start after a crash that lost the
// commit from the store, or even the handover, still converts the old control
// server, as the new machine and the agents may already follow the move (H3).
func TestACommitIsDurableBeforeAnyoneHearsOfIt(t *testing.T) {
	t.Parallel()
	for _, lost := range []string{"nothing", "the commit", "the handover"} {
		t.Run(lost, func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			f, dir := oldControlServer(t)
			_, tk := f.start(t, "203.0.113.70")
			leader := NewLeader(f.db, f.key, f.auth.InstallID(), dir.Control(), f.logger)
			h := f.handover(dir.Control(), nil)
			h.cfg.Leader = leader
			var heard atomic.Bool
			h.cfg.testCrash = func() {
				// As the process would stop here: the mark is on disk, and no agent
				// was sent anywhere yet.
				if _, ok := readCommitted(dir.Control(), tk.GetMoveId()); !ok {
					t.Error("the commit's mark isn't on disk before anyone hears of the move")
				}
				if moved, _ := leader.Admit(ctx, "srv_other", nil, true); moved != nil {
					heard.Store(true)
				}
			}
			rk, _ := NewReceiverKey()
			got, err := receive(t, h, tk, rk, nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := h.Finish(ctx, &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: got.digest}); err != nil {
				t.Fatal(err)
			}
			if heard.Load() {
				t.Fatal("an agent heard of the move before its commit was durable")
			}
			switch lost {
			case "the commit":
				if err := f.db.Update(store.ThroughFence(ctx), func(tx *store.Tx) error { _, err := tx.UncommitControlMove(ctx, tk.GetMoveId()); return err }); err != nil {
					t.Fatal(err)
				}
			case "the handover":
				if err := f.db.Update(store.ThroughFence(ctx), func(tx *store.Tx) error {
					if _, err := tx.UncommitControlMove(ctx, tk.GetMoveId()); err != nil {
						return err
					}
					_, err := tx.ResetControlMove(ctx, tk.GetMoveId(), time.Now())
					return err
				}); err != nil {
					t.Fatal(err)
				}
			}
			if err := f.db.Close(); err != nil {
				t.Fatal(err)
			}
			converted, err := Convert(ctx, ConvertConfig{Dir: dir, Database: dir.StateDB(), Logger: f.logger})
			if err != nil || !converted {
				t.Fatalf("Convert after losing %s = %v, %v; want the old control server converted", lost, converted, err)
			}
			self, err := enroll.Load(dir.Agent())
			if err != nil || self.URL() != "https://203.0.113.70:7443" {
				t.Fatalf("the old control server's agent follows %v, %v", self, err)
			}
			n, ok := LatestNotice(dir.Agent())
			if !ok || n.Generation != got.header.GetGeneration().GetNumber() || n.GenerationID != got.header.GetGeneration().GetId() || n.WayBackUntil.IsZero() {
				t.Fatalf("notice = %+v, want the move's generation and way back", n)
			}
			if leftovers, _ := filepath.Glob(dir.Control() + "*"); len(leftovers) != 0 {
				t.Fatalf("the control plane's folder is still there, in %v", leftovers)
			}
		})
	}
}

// Without the mark, a handover the store says was under way is given back as
// the old control server starts, as before.
func TestAHandoverWithoutItsCommitIsGivenBackAtStart(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, dir := oldControlServer(t)
	_, tk := f.start(t, "203.0.113.71")
	h := f.handover(dir.Control(), nil)
	rk, _ := NewReceiverKey()
	if _, err := receive(t, h, tk, rk, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Close(); err != nil {
		t.Fatal(err)
	}
	if converted, err := Convert(ctx, ConvertConfig{Dir: dir, Database: dir.StateDB(), Logger: f.logger}); err != nil || converted {
		t.Fatalf("Convert mid-handover = %v, %v; want it given back", converted, err)
	}
	db, err := store.Open(ctx, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var m store.ControlMove
	if err := db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, tk.GetMoveId()); return err }); err != nil || m.State != store.ControlMoveReady {
		t.Fatalf("the move = %+v, %v; want ready again", m, err)
	}
}

// The handing-over record never outlives the handover's folder: a give-back
// that can't be recorded keeps the folder, and the fence, so the start gives
// the handover back before the control plane leads again (L1).
func TestAHandoverKeepsItsFolderWhileItsRecordSaysSo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f, dir := oldControlServer(t)
	_, tk := f.start(t, "203.0.113.72")
	h := f.handover(dir.Control(), nil)
	rk, _ := NewReceiverKey()
	var folderAtPrepare bool
	// The first write through the fence is the prepare: the folder is there.
	got, err := receive(t, h, tk, rk, func() {
		_, err := os.Stat(filepath.Join(dir.Control(), MovingFolder))
		folderAtPrepare = err == nil
	})
	if err != nil || !folderAtPrepare {
		t.Fatalf("receive = %v; folder there while handing over = %v", err, folderAtPrepare)
	}
	_ = got
	// A give-back whose record fails leaves the folder and the fence.
	f.db.Fence("tests")
	h.mu.Lock()
	u := h.under
	h.mu.Unlock()
	closed, err := store.Open(ctx, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	_ = closed.Close()
	h.cfg.DB = closed
	h.giveBack(ctx, u, "tests")
	if _, err := os.Stat(filepath.Join(dir.Control(), MovingFolder)); err != nil {
		t.Fatalf("a give-back that couldn't be recorded removed the handover's folder: %v", err)
	}
}

// The fence goes up before the store is read for a change that's applying, so
// none can start between the two; with one applying, the handover waits with
// the fence down until it ends (M4).
func TestAHandoverFencesBeforeItLooksForAChangeApplying(t *testing.T) { //nolint:paralleltest // it shortens applyingPoll
	was := applyingPoll
	applyingPoll = 20 * time.Millisecond
	t.Cleanup(func() { applyingPoll = was })
	onSQLite(t, func(t *testing.T, b store.Backend) {
		f := newFixture(t, b)
		ctx := t.Context()
		startChange := func(summary string) (string, error) {
			chg := store.Change{ID: id.New(id.Change), Summary: summary, Actor: "tests", State: store.ChangeApplying, Fingerprint: summary, Plan: []byte("{}"), CreatedAt: time.Now()}
			return chg.ID, f.db.Revise(ctx, func(tx *store.RevisionTx) error { return tx.CreateChange(ctx, chg) })
		}

		// A change that would start as the handover looks finds the fence up.
		_, tk := f.start(t, "203.0.113.73")
		h := f.handover(filepath.Join(f.dir, "control"), nil)
		var slipped error
		h.cfg.beforeApplyingCheck = func() {
			if slipped == nil {
				_, slipped = startChange("slips in")
			}
		}
		rk, _ := NewReceiverKey()
		if _, err := receive(t, h, tk, rk, nil); err != nil {
			t.Fatal(err)
		}
		if !errors.Is(slipped, store.ErrFenced) {
			t.Fatalf("a change starting as the handover looked = %v, want ErrFenced", slipped)
		}

		// A change applying as the handover starts is waited for, with the fence
		// down, so it can finish.
		g := newFixture(t, b)
		f = g
		_, tk = g.start(t, "203.0.113.77")
		chg, err := startChange("applying")
		if err != nil {
			t.Fatal(err)
		}
		h = g.handover(filepath.Join(g.dir, "control"), nil)
		var waited, fencedWhileWaiting atomic.Bool
		done := make(chan error, 1)
		go func() {
			done <- h.Receive(ctx, &agentv1.ReceiveControlRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), ReceiverKey: rk.Public(), Schema: int32(store.SchemaVersion()), Hostname: "new"}, "",
				func(msg *agentv1.ReceiveControlResponse) error {
					if msg.GetWaiting() != "" {
						waited.Store(true)
						fencedWhileWaiting.Store(g.db.Fenced() != nil)
					}
					return nil
				})
		}()
		deadline := time.Now().Add(5 * time.Second)
		for !waited.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if !waited.Load() || fencedWhileWaiting.Load() {
			t.Fatalf("the handover waited = %v, fenced while waiting = %v; want it waiting with the fence down", waited.Load(), fencedWhileWaiting.Load())
		}
		if err := g.db.Revise(ctx, func(tx *store.RevisionTx) error {
			return tx.SetChangeState(ctx, chg, store.ChangeApplied, "", time.Now())
		}); err != nil {
			t.Fatal(err)
		}
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if _, err := startChange("late"); !errors.Is(err, store.ErrFenced) {
			t.Fatalf("starting a change once handing over = %v, want ErrFenced", err)
		}
	})
}

// Servers that connect once the move committed, before the old control server
// starts again as an agent, are told where the control plane went; an older
// agent is told to repoint, and the old control server's own agent stays (M5).
func TestServersThatConnectAfterTheCommitAreTold(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, store.SQLite)
	_, tk := f.start(t, "203.0.113.74")
	leader := NewLeader(f.db, f.key, f.auth.InstallID(), t.TempDir(), f.logger)
	h := f.handover(filepath.Join(f.dir, "control"), nil)
	h.cfg.Leader = leader
	if moved, err := leader.Admit(ctx, "srv_late", nil, true); moved != nil || err != nil {
		t.Fatalf("before the move, a server is %v, %v; want welcomed", moved, err)
	}
	rk, _ := NewReceiverKey()
	got, err := receive(t, h, tk, rk, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Finish(ctx, &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: got.digest}); err != nil {
		t.Fatal(err)
	}
	moved, err := leader.Admit(ctx, "srv_late", nil, true)
	if err != nil || moved.GetControlUrl() != "https://203.0.113.74:7443" || moved.GetGeneration().GetId() != got.header.GetGeneration().GetId() {
		t.Fatalf("a server connecting after the commit = %v, %v; want told where the control plane went", moved, err)
	}
	if _, err := leader.Admit(ctx, "srv_old", nil, false); err == nil || !strings.Contains(err.Error(), "agent repoint https://203.0.113.74:7443") {
		t.Fatalf("an older agent after the commit = %v, want told to repoint", err)
	}
	if moved, err := leader.Admit(ctx, f.own, nil, true); moved != nil || err != nil {
		t.Fatalf("the old control server's own agent after the commit = %v, %v; want it to stay until the restart", moved, err)
	}
}

// A control plane a move brought here, whose old control server's answer was
// lost, takes no writes and welcomes no agent until one shows the move's
// generation, which only the old control server hands out once the move
// committed: a person's word that it moved isn't enough (M3).
func TestAReceiveWithoutTheAnswerLeadsOnlyOnProof(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, store.SQLite)
	started, tk := f.start(t, "203.0.113.75")
	h := f.handover(filepath.Join(f.dir, "control"), nil)
	rk, _ := NewReceiverKey()
	got, err := receive(t, h, tk, rk, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The network drops before the finish: the new machine took it in whole.
	dir := datadir.Dir{Root: t.TempDir()}
	stage := filepath.Join(dir.Root, receivingFolder)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	bundleKey, _ := rk.UnwrapKey(got.header.GetSealedKey(), tk.GetSecret(), tk.GetMoveId(), tk.GetInstallId())
	if err := os.WriteFile(filepath.Join(stage, "bundle"), got.bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := controlbackup.ExtractWithKeyFile(ctx, filepath.Join(stage, "bundle"), bundleKey, filepath.Join(stage, "control"), tk.GetInstallId()); err != nil {
		t.Fatal(err)
	}
	gen := got.header.GetGeneration()
	if err := writeState(stage, takenFile, finished{Move: tk.GetMoveId(), Digest: got.digest, Generation: gen.GetNumber(), ID: gen.GetId(), FromServer: f.own, At: "https://127.0.0.1:1"}); err != nil {
		t.Fatal(err)
	}
	res, err := Receive(ctx, ReceiveConfig{Ticket: started.Ticket, Dir: dir, Hostname: "new", FinishTries: time.Millisecond, OldServerMoved: true})
	if err != nil || !res.Unproven {
		t.Fatalf("receive --old-server-moved = %+v, %v; want it placed, unproven", res, err)
	}
	key, _ := seal.Load(dir.SealKey())
	db, err := store.Open(ctx, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	l := NewLeader(db, key, tk.GetInstallId(), dir.Control(), f.logger)
	if waits, err := l.Await(ctx); err != nil || !waits {
		t.Fatalf("Await = %v, %v; want it waiting", waits, err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "tests.unproven", []byte("x")) }); !errors.Is(err, store.ErrFenced) {
		t.Fatalf("a write before the proof = %v, want ErrFenced", err)
	}
	for name, seen := range map[string]*agentv1.Generation{
		"none":            nil,
		"the old one":     Signed(f.key, tk.GetInstallId(), 1, "gen_old"),
		"a forged one":    {Number: gen.GetNumber(), Id: gen.GetId(), Mac: []byte("forged")},
		"another install": Signed(f.key, "ins_other", gen.GetNumber(), gen.GetId()),
	} {
		if _, err := l.Admit(ctx, "srv_x", seen, true); err == nil {
			t.Fatalf("an agent showing %s generation was welcomed before the proof", name)
		}
	}
	if db.Fenced() == nil {
		t.Fatal("the fence came down without the proof")
	}
	// The old control server's own agent shows the move's generation.
	if moved, err := l.Admit(ctx, f.own, gen, true); err != nil || moved != nil {
		t.Fatalf("the agent with the move's generation = %v, %v; want welcomed", moved, err)
	}
	if err := db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "tests.proven", []byte("x")) }); err != nil {
		t.Fatalf("a write after the proof: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir.Control(), AwaitingFile)); !os.IsNotExist(err) {
		t.Fatalf("the mark of the wait is still there: %v", err)
	}
	if waits, _ := NewLeader(db, key, tk.GetInstallId(), dir.Control(), f.logger).Await(ctx); waits {
		t.Fatal("a restart after the proof waits again")
	}
}

// A move of a control plane that keeps its state in Postgres is refused, in the
// plan and on the agent listener, as an undo couldn't put it back (H4).
func TestAPostgresControlPlaneDoesntMove(t *testing.T) {
	t.Parallel()
	if os.Getenv(storetest.EnvPostgres) == "" {
		t.Skip(storetest.EnvPostgres + " names no Postgres server")
	}
	f := newFixture(t, store.Postgres)
	p, err := MakePlan(t.Context(), f.env(), PlanInput{Address: "203.0.113.76"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Blockers) == 0 || !strings.Contains(strings.Join(p.Blockers, " "), "PostgreSQL") {
		t.Fatalf("blockers = %v, want PostgreSQL named", p.Blockers)
	}
	if _, err := Start(t.Context(), f.env(), StartInput{PlanInput: PlanInput{Address: "203.0.113.76"}, JoinURLs: []string{"https://203.0.113.1:7443"}}); err == nil {
		t.Fatal("a move of a control plane on Postgres started")
	}
	// A ticket made before can't be used either.
	m := store.ControlMove{ID: id.New("mov"), Address: "https://203.0.113.76:7443", PlanDigest: "d", SecretHash: make([]byte, 32), ExpiresAt: time.Now().Add(time.Hour), Actor: "tests", CreatedAt: time.Now(), FromServer: f.own}
	secret := make([]byte, SecretSize)
	sum := sha256.Sum256(secret)
	m.SecretHash = sum[:]
	if err := f.db.Update(t.Context(), func(tx *store.Tx) error { return tx.CreateControlMove(t.Context(), m) }); err != nil {
		t.Fatal(err)
	}
	h := f.handover(filepath.Join(f.dir, "control"), nil)
	rk, _ := NewReceiverKey()
	err = h.Receive(t.Context(), &agentv1.ReceiveControlRequest{MoveId: m.ID, Secret: secret, ReceiverKey: rk.Public(), Schema: int32(store.SchemaVersion())}, "", func(*agentv1.ReceiveControlResponse) error { return nil })
	if connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "PostgreSQL") || f.db.Fenced() != nil {
		t.Fatalf("a handover on Postgres = %v, fenced %v; want refused before fencing", err, f.db.Fenced())
	}
}
