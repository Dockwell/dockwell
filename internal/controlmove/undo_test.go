// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
)

// newAddress is the new control server, as the move names it; the tests dial it
// on a listener of their own.
const newAddress = "https://new.test:7443"

// twoMachines is a control plane moved from an old control server, a, to a new
// one, b, both on this machine: a runs as b's agent now, with the same identity.
type twoMachines struct {
	a, b       datadir.Dir
	move       string
	movedGen   *agentv1.Generation
	own        string
	joined     string
	joinedCert *x509.Certificate
	joinedKey  *ecdsa.PrivateKey
	agentURL   string

	bDB       *store.DB
	bKey      *seal.Key
	bAuth     *identity.Authority
	bOwn      string
	bAgents   *agentapi.Agents
	bLeader   *Leader
	bHandover *Handover
	// listen starts b's agent listener, and dial reaches it once it's up.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// moveBetweenTwo moves a control plane with its own server and one joined
// server from a to b, as far as b leading: a has converted to b's agent.
func moveBetweenTwo(t *testing.T) *twoMachines {
	t.Helper()
	ctx := t.Context()
	m := &twoMachines{a: datadir.Dir{Root: t.TempDir()}, b: datadir.Dir{Root: t.TempDir()}}
	if err := datadir.Ensure(m.a.Control()); err != nil {
		t.Fatal(err)
	}
	key, err := seal.LoadOrCreate(m.a.SealKey())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, m.a.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	f := setUp(t, db, key, m.a.SealKey(), m.a.Root)
	m.agentURL = "https://203.0.113.1:7443"
	m.own = f.own
	if err := f.ownAgent.Save(m.a.Agent()); err != nil {
		t.Fatal(err)
	}
	jk, jcsr, _ := pki.NewServerKey()
	joined, err := f.auth.EnrollLocal(ctx, jcsr, "joined")
	if err != nil {
		t.Fatal(err)
	}
	m.joined, m.joinedCert, m.joinedKey = joined.Server.ID, joined.Cert, jk
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		now := time.Now()
		if err := tx.CreateChange(ctx, store.Change{
			ID: "chg_web", Summary: "Place web", Actor: "tests", State: store.ChangeApplied,
			Fingerprint: "f", Plan: []byte("{}"), CreatedAt: now, AppliedAt: now,
		}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{
			ID: "svc_web", Kind: "service", Scope: "env_test", Name: "web", Change: "chg_web", At: now,
			Spec: []byte("{}"),
		}); err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, "svc_web", 1, []string{m.joined}, now)
	}); err != nil {
		t.Fatal(err)
	}

	started, tk := f.start(t, "new.test")
	h := f.handover(m.a.Control(), nil)
	rk, _ := NewReceiverKey()
	got, err := receive(t, h, tk, rk, nil)
	if err != nil {
		t.Fatal(err)
	}
	m.move, m.movedGen = tk.GetMoveId(), got.header.GetGeneration()
	if _, err := h.Finish(ctx, &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: got.digest}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if converted, err := Convert(ctx, ConvertConfig{Dir: m.a, Database: m.a.StateDB(), Logger: f.logger}); err != nil || !converted {
		t.Fatalf("Convert = %v, %v", converted, err)
	}

	// b takes the control plane in, as dockwell control receive does.
	stage := filepath.Join(m.b.Root, receivingFolder)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stage, "bundle"), got.bundle, 0o600); err != nil {
		t.Fatal(err)
	}
	bundleKey, err := rk.UnwrapKey(got.header.GetSealedKey(), tk.GetSecret(), tk.GetMoveId(), tk.GetInstallId())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := controlbackup.ExtractWithKeyFile(ctx, filepath.Join(stage, "bundle"), bundleKey, filepath.Join(stage, "control"), tk.GetInstallId()); err != nil {
		t.Fatal(err)
	}
	if _, err := install(ctx, ReceiveConfig{Ticket: started.Ticket, Dir: m.b, Hostname: "new-control", Now: time.Now}, tk, stage,
		finished{Move: tk.GetMoveId(), Digest: got.digest, Generation: m.movedGen.GetNumber(), ID: m.movedGen.GetId(), FromServer: m.own}); err != nil {
		t.Fatal(err)
	}
	if m.bKey, err = seal.Load(m.b.SealKey()); err != nil {
		t.Fatal(err)
	}
	if m.bDB, err = store.Open(ctx, m.b.StateDB()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = m.bDB.Close() })
	if m.bAuth, err = identity.Open(ctx, m.bDB, m.bKey, f.logger); err != nil {
		t.Fatal(err)
	}
	_, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	bOwn, err := m.bAuth.EnrollLocal(ctx, csr, "new-control")
	if err != nil {
		t.Fatal(err)
	}
	m.bOwn = bOwn.Server.ID
	m.bLeader = NewLeader(m.bDB, m.bKey, m.bAuth.InstallID(), m.b.Control(), f.logger)
	return m
}

// listen serves b's agent listener for new.test, as dockwell run does.
func (m *twoMachines) listen(t *testing.T) string {
	t.Helper()
	logger := slog.New(slog.DiscardHandler)
	hub, err := fleet.New(t.Context(), m.bDB, logger)
	if err != nil {
		t.Fatal(err)
	}
	agents := agentapi.NewAgents(resource.NewRegistry(), logger)
	m.bAgents = agents
	h := NewHandover(HandoverConfig{
		DB: m.bDB, Key: m.bKey, Install: m.bAuth.InstallID(), ControlDir: m.b.Control(),
		ControlServer: func() string { return m.bOwn }, Agents: agents, Leader: m.bLeader, Logger: logger,
	})
	m.bHandover = h
	handler := agentapi.NewHandler(m.bAuth, hub, logger, agentapi.WithAgents(agents), agentapi.WithMover(h), agentapi.WithGenerations(m.bLeader))
	addr := listenForMoveAgents(t, m.bAuth, handler, "new.test")
	m.dial = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}
	return "https://" + addr
}

func listenForMoveAgents(t *testing.T, auth *identity.Authority, handler http.Handler, host string) string {
	t.Helper()
	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	cfg, _ := agentapi.TLSConfig(auth, []string{host, "127.0.0.1"})
	go func() {
		done <- serve.Serve(ctx, ln, handler, serve.Options{Name: host, Logger: slog.New(slog.DiscardHandler), TLS: cfg})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("agent listener on %s: %v", host, err)
		}
	})
	return ln.Addr().String()
}

// renewOnB renews a server's certificate with the new control server, as an
// agent does two thirds into its certificate's life.
func (m *twoMachines) renewOnB(t *testing.T, server string, current *x509.Certificate) (*ecdsa.PrivateKey, *x509.Certificate) {
	t.Helper()
	next, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	cert, err := m.bAuth.Renew(t.Context(), server, pki.SerialString(current), csr)
	if err != nil {
		t.Fatal(err)
	}
	return next, cert
}

// The owner's two machines: an undo on the old control server first stops the
// new one leading, with the newer generation, so the two never lead at once and
// the servers it leads are sent back; then the old control server leads again,
// taking the certificates its own agent and the other servers renewed with the
// new control server meanwhile (H1, H2).
func TestAnUndoStopsTheNewControlServerFirstAndTakesWhatItRenewed(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	m.listen(t)

	// Days after the move, both servers renewed with the new control server.
	self, err := enroll.Load(m.a.Agent())
	if err != nil {
		t.Fatal(err)
	}
	if self.URL() != newAddress {
		t.Fatalf("the old control server's agent follows %s, want %s", self.URL(), newAddress)
	}
	ownKey, ownCert := m.renewOnB(t, m.own, self.Cert())
	self.Replace(ownKey, ownCert)
	if err := self.Save(m.a.Agent()); err != nil {
		t.Fatal(err)
	}
	_, joinedBefore := m.renewOnB(t, m.joined, m.joinedCert)
	_, joinedCert := m.renewOnB(t, m.joined, joinedBefore)

	// The undo comes at once, in the same second as the renewals: the window
	// still takes what the new control server signed before it stopped leading.
	undone, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: m.dial})
	if err != nil {
		t.Fatal(err)
	}
	if undone.Told != 0 || undone.Generation <= m.movedGen.GetNumber() {
		t.Fatalf("undone = %+v, want the new control server reached and a generation above %d", undone, m.movedGen.GetNumber())
	}

	// The new control server stopped leading for good, and sends servers back.
	if !errors.Is(m.bDB.Fenced(), store.ErrFenced) {
		t.Fatal("the new control server still takes writes after the undo")
	}
	if err := CheckSuperseded(m.b.Control()); err == nil {
		t.Fatal("the new control server would lead again as it starts")
	}
	moved, err := m.bLeader.Admit(ctx, m.joined, m.movedGen, true)
	if err != nil || moved.GetControlUrl() != m.agentURL || moved.GetGeneration().GetNumber() != undone.Generation {
		t.Fatalf("a server connecting to the new control server after the undo = %v, %v; want sent to %s under %d", moved, err, m.agentURL, undone.Generation)
	}
	if _, err := m.bLeader.Admit(ctx, m.bOwn, nil, true); err == nil {
		t.Fatal("the new control server's own agent is welcomed after the undo")
	}
	if _, err := m.bLeader.Admit(ctx, m.joined, m.movedGen, false); err == nil || !strings.Contains(err.Error(), "repoint") {
		t.Fatalf("an older agent connecting after the undo = %v, want told to repoint", err)
	}
	raw := string(mustRead(t, filepath.Join(m.a.Agent(), agent.GenerationFile)))
	if !strings.Contains(raw, `"number":`) || !strings.Contains(raw, moved.GetGeneration().GetId()) {
		t.Fatalf("the old control server's own agent keeps %s, want the undo's generation", raw)
	}

	// The old control server leads its own server again with the certificate
	// it renewed on the new one, and takes the joined server's, once.
	back, err := store.Open(ctx, m.a.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	key, _ := seal.Load(m.a.SealKey())
	auth, err := identity.Open(ctx, back, key, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := auth.CheckConnection(ctx, m.own, pki.SerialString(ownCert)); err != nil {
		t.Fatalf("the old control server's own agent, renewed on the new one, is refused after the undo: %v", err)
	}
	if _, err := auth.CheckConnection(ctx, m.joined, pki.SerialString(joinedCert)); !errors.Is(err, identity.ErrStaleCertificate) {
		t.Fatalf("the joined server's renewed certificate before it's taken = %v, want stale", err)
	}
	if took, err := auth.TakeOnce(ctx, m.joined, joinedCert); err != nil || !took {
		t.Fatalf("taking the joined server's renewed certificate = %v, %v", took, err)
	}
	if _, err := auth.CheckConnection(ctx, m.joined, pki.SerialString(joinedCert)); err != nil {
		t.Fatalf("the joined server's renewed certificate after it was taken: %v", err)
	}
	if took, _ := auth.TakeOnce(ctx, m.joined, joinedBefore); took {
		t.Fatal("a second certificate signed after the undo's store was taken for the same server")
	}
	if took, _ := auth.TakeOnce(ctx, m.joined, m.joinedCert); took {
		t.Fatal("a certificate from before the move was taken")
	}

	// The move is on the new control server's Activity, as the old control
	// server's record of it stayed behind with its store (L6).
	var events []store.Event
	if err := m.bDB.View(ctx, func(tx *store.Tx) (err error) { events, err = tx.ListEvents(ctx, 100); return err }); err != nil {
		t.Fatal(err)
	}
	var movedThere, undoneThere bool
	for _, e := range events {
		movedThere = movedThere || e.Action == ActionMoved && e.Subject == m.move
		undoneThere = undoneThere || e.Action == ActionUndone && e.Subject == m.move
	}
	if !movedThere || !undoneThere {
		t.Fatalf("the new control server's Activity has moved %v and undone %v, want both", movedThere, undoneThere)
	}

	// Each store's first off-site copy publishes its own generation's marker in
	// place of the one it took over from (M1).
	succeeds := func(db *store.DB) string {
		t.Helper()
		var raw []byte
		if err := db.View(ctx, func(tx *store.Tx) (err error) { raw, err = tx.GetSetting(ctx, "control_backup.succeeds"); return err }); err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	if got := succeeds(m.bDB); strings.Contains(got, m.movedGen.GetId()) || !strings.Contains(got, `"number":`) {
		t.Fatalf("the new control server takes over from %s, want the generation before the move", got)
	}
	if got := succeeds(back); !strings.Contains(got, m.movedGen.GetId()) || strings.Count(got, `"number":`) != 2 {
		t.Fatalf("the undone control plane takes over from %s, want the generations before and of the move", got)
	}
}

// An undo stops when the new control server can't be reached, so the two never
// lead at once, unless the person says it's stopped for good; and a move the
// owner confirmed on the new control server isn't undone (H1).
func TestAnUndoNeedsTheNewControlServerOrItsStopForGood(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	_, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: away})
	if err == nil || !strings.Contains(err.Error(), "--new-server-stopped") {
		t.Fatalf("an undo with the new control server away = %v, want it refused, naming --new-server-stopped", err)
	}
	if _, err := os.Stat(m.a.SealKey()); !os.IsNotExist(err) {
		t.Fatal("a refused undo put the control plane back")
	}
	if !WayBackOpen(m.a.Agent(), m.move) {
		t.Fatal("a refused undo dropped the way back")
	}

	// Confirmed on the new control server: the undo is refused, and ends the way
	// back here.
	m.listen(t)
	if err := m.bDB.Update(ctx, func(tx *store.Tx) error { _, err := tx.ConfirmControlMove(ctx, m.move, time.Now()); return err }); err != nil {
		t.Fatal(err)
	}
	if _, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: m.dial}); !errors.Is(err, ErrConfirmed) {
		t.Fatalf("undoing a confirmed move = %v, want ErrConfirmed", err)
	}
	if WayBackOpen(m.a.Agent(), m.move) || m.bDB.Fenced() != nil {
		t.Fatal("a confirmed move's undo left the way back open or stopped the new control server")
	}
}

// away dials an address nothing answers on, at once.
func away(ctx context.Context, network, _ string) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, network, "127.0.0.1:1")
}

// With the new control server stopped for good, the person's word lets the undo
// go on.
func TestAnUndoGoesOnWhenTheNewControlServerIsStoppedForGood(t *testing.T) {
	t.Parallel()
	m := moveBetweenTwo(t)
	undone, err := Undo(t.Context(), UndoConfig{Dir: m.a, Hostname: "old", Dial: away, NewServerStopped: true})
	if err != nil || undone.Told != -1 {
		t.Fatalf("Undo with --new-server-stopped = %+v, %v", undone, err)
	}
	if _, err := os.Stat(m.a.SealKey()); err != nil {
		t.Fatalf("the control plane isn't back: %v", err)
	}
}

// openBack opens the control plane the undo put back on the old control
// server, as dockwell run does.
func (m *twoMachines) openBack(t *testing.T) (*store.DB, *seal.Key, *identity.Authority) {
	t.Helper()
	back, err := store.Open(t.Context(), m.a.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = back.Close() })
	key, err := seal.Load(m.a.SealKey())
	if err != nil {
		t.Fatal(err)
	}
	auth, err := identity.Open(t.Context(), back, key, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	return back, key, auth
}

// The re-checker's scenario: after an undo, a server renews three times with
// the control plane taken back. A copy of its earliest certificate since, as
// from a snapshot of the machine, is never taken, and the genuine agent's
// newest still renews: the undo's window takes only what the new control
// server signed while it led (#1003's re-check, N1).
func TestACopiedKeyStaysRefusedAfterAnUndo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	m.listen(t)
	if _, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: m.dial}); err != nil {
		t.Fatal(err)
	}
	_, _, auth := m.openBack(t)
	renew := func(current *x509.Certificate) *x509.Certificate {
		t.Helper()
		_, csr, err := pki.NewServerKey()
		if err != nil {
			t.Fatal(err)
		}
		cert, err := auth.Renew(ctx, m.joined, pki.SerialString(current), csr)
		if err != nil {
			t.Fatal(err)
		}
		return cert
	}
	s2 := renew(m.joinedCert)
	s3 := renew(s2)
	s4 := renew(s3)
	if took, err := auth.TakeOnce(ctx, m.joined, s2); err != nil || took {
		t.Fatalf("a copy of the first certificate the control plane signed after the undo = %v, %v; want it refused", took, err)
	}
	if _, err := auth.CheckConnection(ctx, m.joined, pki.SerialString(s2)); !errors.Is(err, identity.ErrStaleCertificate) {
		t.Fatalf("connecting with the copy = %v, want stale", err)
	}
	if renew(s4) == nil {
		t.Fatal("the genuine agent's newest certificate doesn't renew")
	}
}

// In a three-machine fleet, the joined server can renew with the new control
// server during a pending undo. Once sent back, it connects with that
// certificate and keeps its placements. The old control server's own agent can
// also renew with the restored store and still ask the new one to stop.
func TestAnUndoWithoutTheNewControlServerStopsItOnceItsBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	var said []string
	undone, err := Undo(ctx, UndoConfig{
		Dir: m.a, Hostname: "old", Dial: away, NewServerStopped: true,
		Say: func(format string, args ...any) { said = append(said, fmt.Sprintf(format, args...)) },
	})
	if err != nil || undone.Told != -1 {
		t.Fatalf("Undo with --new-server-stopped = %+v, %v", undone, err)
	}
	if !strings.Contains(strings.Join(said, " "), "asks the new control server every minute to stop leading") {
		t.Fatalf("the undo says %q, want it to say it keeps asking", said)
	}
	if _, err := os.Stat(filepath.Join(m.a.Control(), PendingUndoFile)); err != nil {
		t.Fatalf("the pending undo isn't kept with the control plane: %v", err)
	}
	back, key, auth := m.openBack(t)

	// The old control server's own agent renews with the control plane taken
	// back, so the new control server never saw its certificate.
	self, err := enroll.Load(m.a.Agent())
	if err != nil {
		t.Fatal(err)
	}
	var copiedKey *ecdsa.PrivateKey
	var copiedCert *x509.Certificate
	for i := range 3 {
		next, csr, err := pki.NewServerKey()
		if err != nil {
			t.Fatal(err)
		}
		renewed, err := auth.Renew(ctx, m.own, pki.SerialString(self.Cert()), csr)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			copiedKey, copiedCert = next, renewed
		}
		self.Replace(next, renewed)
	}
	if err := self.Save(m.a.Agent()); err != nil {
		t.Fatal(err)
	}

	// The new control server is out of reach, then back.
	var reachable atomic.Bool
	var tries atomic.Int32
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		tries.Add(1)
		if reachable.Load() {
			return m.dial(ctx, network, addr)
		}
		return away(ctx, network, addr)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		KeepUndoing(ctx, PendingUndoConfig{
			DB: back, Key: key, Install: auth.InstallID(), ControlDir: m.a.Control(), AgentDir: m.a.Agent(),
			Logger: slog.New(slog.DiscardHandler), Dial: dial, Every: 10 * time.Millisecond,
		})
	}()
	for deadline := time.Now().Add(10 * time.Second); tries.Load() < 3; {
		if time.Now().After(deadline) {
			t.Fatal("the control plane taken back doesn't ask the new control server again")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if m.bDB.Fenced() != nil {
		t.Fatal("the new control server stopped before it could be reached")
	}
	newURL := m.listen(t)
	olderKey, olderCert := m.renewOnB(t, m.joined, m.joinedCert)
	joinedKey, joinedCert := m.renewOnB(t, m.joined, olderCert)
	joined := enroll.New(m.joined, "joined", newURL, joinedKey, joinedCert, self.CA)
	stream := connectMoveAgent(t, joined, m.movedGen)
	if res, err := stream.Receive(); err != nil || res.GetWelcome().GetServerName() != "joined" {
		t.Fatalf("the server that renewed during the pending undo couldn't connect to the new control server: %v, %v", res, err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if _, err := m.bAgents.WaitSession(waitCtx, m.joined); err != nil {
		t.Fatal(err)
	}
	reachable.Store(true)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the control plane taken back didn't stop asking once the new control server answered")
	}

	if !errors.Is(m.bDB.Fenced(), store.ErrFenced) || CheckSuperseded(m.b.Control()) == nil {
		t.Fatal("the new control server still leads once it's back")
	}
	var moved *agentv1.ControlMoved
	for moved == nil {
		res, err := stream.Receive()
		if err != nil {
			t.Fatalf("the new control server didn't send the joined server back: %v", err)
		}
		moved = res.GetControlMoved()
	}
	if moved.GetControlUrl() != m.agentURL {
		t.Fatalf("the new control server sent the joined server to %s, want %s", moved.GetControlUrl(), m.agentURL)
	}
	logger := slog.New(slog.DiscardHandler)
	hub, err := fleet.New(ctx, back, logger)
	if err != nil {
		t.Fatal(err)
	}
	leader := NewLeader(back, key, auth.InstallID(), m.a.Control(), logger)
	handler := agentapi.NewHandler(auth, hub, logger, agentapi.WithGenerations(leader))
	backURL := "https://" + listenForMoveAgents(t, auth, handler, "old.test")
	joined.SetControlURL(backURL)
	if res, err := connectMoveAgent(t, joined, moved.GetGeneration()).Receive(); err != nil || res.GetWelcome().GetServerName() != "joined" {
		t.Fatalf("the restored control server refused the joined server's certificate: %v, %v", res, err)
	}
	if err := back.View(ctx, func(tx *store.Tx) error {
		placed, err := tx.Placement(ctx, "svc_web", 1)
		if err == nil && !slices.Equal(placed, []string{m.joined}) {
			t.Errorf("web is placed on %v after the undo, want [%s]", placed, m.joined)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, attempt := range []struct {
		name string
		id   *enroll.Identity
	}{
		{"a second take", enroll.New(m.joined, "joined", backURL, olderKey, olderCert, self.CA)},
		{"a copied key the restored store replaced", enroll.New(m.own, "own", backURL, copiedKey, copiedCert, self.CA)},
	} {
		if res, err := connectMoveAgent(t, attempt.id, moved.GetGeneration()).Receive(); connect.CodeOf(err) != connect.CodePermissionDenied ||
			!strings.Contains(err.Error(), "already replaced") {
			t.Errorf("%s = %v, %v; want the certificate refused as replaced", attempt.name, res, err)
		}
	}
	if _, err := os.Stat(filepath.Join(m.a.Control(), PendingUndoFile)); !os.IsNotExist(err) {
		t.Fatalf("the pending undo is still kept once the new control server answered: %v", err)
	}
	var events []store.Event
	if err := back.View(ctx, func(tx *store.Tx) (err error) { events, err = tx.ListEvents(ctx, 100); return err }); err != nil {
		t.Fatal(err)
	}
	var stopped bool
	for _, e := range events {
		stopped = stopped || e.Action == ActionNewServerStopped && e.Subject == m.move
	}
	if !stopped {
		t.Fatal("Activity on the control plane taken back doesn't say the new control server stopped")
	}
}

func connectMoveAgent(t *testing.T, id *enroll.Identity, seen *agentv1.Generation) *connect.BidiStreamForClient[agentv1.ConnectRequest, agentv1.ConnectResponse] {
	t.Helper()
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	stream := client.Connect(ctx)
	t.Cleanup(func() {
		cancel()
		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
	})
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{
		FollowsControlMoves: true, WritesReferences: true, SeenGeneration: seen,
	}}}); err != nil && !errors.Is(err, io.EOF) {
		t.Fatal(err)
	}
	return stream
}

// A pending undo ends with the way back, and says so.
func TestAPendingUndoEndsWithTheWayBack(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	if _, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: away, NewServerStopped: true}); err != nil {
		t.Fatal(err)
	}
	back, key, auth := m.openBack(t)
	KeepUndoing(ctx, PendingUndoConfig{
		DB: back, Key: key, Install: auth.InstallID(), ControlDir: m.a.Control(), AgentDir: m.a.Agent(),
		Logger: slog.New(slog.DiscardHandler), Dial: away, Now: func() time.Time { return time.Now().Add(WayBack + time.Hour) },
	})
	if _, err := os.Stat(filepath.Join(m.a.Control(), PendingUndoFile)); !os.IsNotExist(err) {
		t.Fatalf("the pending undo outlived the way back: %v", err)
	}
	var events []store.Event
	if err := back.View(ctx, func(tx *store.Tx) (err error) { events, err = tx.ListEvents(ctx, 100); return err }); err != nil {
		t.Fatal(err)
	}
	var leads bool
	for _, e := range events {
		leads = leads || e.Action == ActionNewServerLeads
	}
	if !leads {
		t.Fatal("Activity doesn't say the new control server wasn't stopped")
	}
}

// A CLI confirm sent while the undo holds its fence reaches the running
// control plane and is refused, before the undo reads the move and after.
func TestAnUndoRacingAConfirmLeavesOneAnswer(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	m.listen(t)
	m.listenLocal(t)
	confirmations := make(chan error, 2)
	m.bHandover.cfg.afterUndoHold = func() {
		confirmations <- ConfirmOverLocal(ctx, m.b.Root, "cli:root@new-control")
	}
	m.bHandover.cfg.afterUndoRead = func() {
		confirmations <- ConfirmOverLocal(ctx, m.b.Root, "cli:root@new-control")
	}
	undone, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: m.dial})
	if err != nil {
		t.Fatal(err)
	}
	if len(confirmations) != 2 {
		t.Fatal("the undo didn't run both confirmation checks")
	}
	for range 2 {
		err := <-confirmations
		if err == nil || !strings.Contains(err.Error(), store.ErrFenced.Error()) {
			t.Fatalf("a CLI confirm while the undo holds the fence = %v, want it refused", err)
		}
	}
	var row store.ControlMove
	if err := m.bDB.View(ctx, func(tx *store.Tx) (err error) { row, err = tx.ControlMove(ctx, m.move); return err }); err != nil {
		t.Fatal(err)
	}
	if row.State == store.ControlMoveConfirmed || undone.Told < 0 || CheckSuperseded(m.b.Control()) == nil {
		t.Fatalf("after the race the move is %s and the undo told %d; want it unconfirmed, and the new control server stopped", row.State, undone.Told)
	}
}

func (m *twoMachines) listenLocal(t *testing.T) {
	t.Helper()
	lock, err := LockLocal(m.b.Root)
	if err != nil || lock == nil {
		t.Fatalf("locking the new control server's data directory: %v, %v", lock, err)
	}
	t.Cleanup(func() { _ = lock.Close() })
	ln, err := ListenLocal(t.Context(), lock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serve.Serve(ctx, ln, LocalHandler(m.bDB), serve.Options{Name: "local commands", Logger: slog.New(slog.DiscardHandler)})
	}()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
}

// asker is a server's agent identity with key and cert, as it asks the new
// control server for an undo.
func (m *twoMachines) asker(server string, key *ecdsa.PrivateKey, cert *x509.Certificate) *enroll.Identity {
	return enroll.New(server, server, newAddress, key, cert, m.bAuth.CA().Certificate())
}

// No server can keep a control plane from taking writes by asking it to undo a
// move: every refusal, of a certificate the store replaced, a move it has no
// record of, another server, or a generation the install didn't make, comes
// before the fence (#1003's re-check 2, R1).
func TestARefusedUndoNeverFencesTheStore(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	var raised atomic.Int32
	m.bLeader.raised = func(string) { raised.Add(1) }
	m.listen(t)
	valid := Signed(m.bKey, m.bAuth.InstallID(), m.movedGen.GetNumber()+1, "gen_undo")
	forged := &agentv1.Generation{Number: valid.GetNumber(), Id: valid.GetId(), Mac: []byte("forged")}

	// The joined server's first certificate, replaced twice on the new control
	// server, as a snapshot or a backup of the server holds it.
	_, c2 := m.renewOnB(t, m.joined, m.joinedCert)
	k3, c3 := m.renewOnB(t, m.joined, c2)
	stale := m.asker(m.joined, m.joinedKey, m.joinedCert)
	self, err := enroll.Load(m.a.Agent())
	if err != nil {
		t.Fatal(err)
	}
	own := m.asker(m.own, self.Key(), self.Cert())

	for _, c := range []struct {
		name, move string
		who        *enroll.Identity
		gen        *agentv1.Generation
		code       connect.Code
		says       string
	}{
		{"a replaced certificate", m.move, stale, valid, connect.CodePermissionDenied, "already replaced"},
		{"a replaced certificate, naming no move", "mov_none", stale, valid, connect.CodePermissionDenied, "already replaced"},
		{"another server", m.move, m.asker(m.joined, k3, c3), valid, connect.CodePermissionDenied, "only the old control server"},
		{"a move it has no record of", "mov_none", own, valid, connect.CodeNotFound, "no record of that move"},
		{"a generation the install didn't make", m.move, own, forged, connect.CodePermissionDenied, "isn't one this install made"},
		{"a generation not above its own", m.move, own, m.movedGen, connect.CodeFailedPrecondition, "isn't above"},
	} {
		_, err := fenceNewServer(ctx, m.dial, c.who, newAddress, c.move, c.gen, m.agentURL)
		if connect.CodeOf(err) != c.code || !strings.Contains(err.Error(), c.says) {
			t.Errorf("an undo from %s = %v, want %v saying %q", c.name, err, c.code, c.says)
		}
	}

	// The old control server's own agent asking with a certificate the new
	// control server replaced still gets only the generation's refusal.
	_, c4 := m.renewOnB(t, m.own, self.Cert())
	m.renewOnB(t, m.own, c4)
	if _, err := fenceNewServer(ctx, m.dial, own, newAddress, m.move, forged, m.agentURL); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "isn't one this install made") {
		t.Errorf("an undo from the old control server with a replaced certificate and a forged generation = %v", err)
	}
	if n := raised.Load(); n != 0 || m.bDB.Fenced() != nil {
		t.Fatalf("refused undos fenced the store %d times, and it's fenced now: %v", n, m.bDB.Fenced())
	}
	if err := m.bDB.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "tests.after", []byte("x")) }); err != nil {
		t.Fatalf("a write after the refusals: %v", err)
	}
}

// An undo that passed its checks reads the move again under its fence: a
// confirm that landed just before is answered as confirmed, and ending the look
// leaves a handover's fence, raised meanwhile, up (#1003's re-check 2, R1).
func TestAnUndoReadsAgainUnderItsFenceAndLeavesOthersUp(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	m.listen(t)
	m.listenLocal(t)
	m.bHandover.cfg.beforeUndoHold = func() {
		if err := ConfirmOverLocal(ctx, m.b.Root, "cli:root@new-control"); err != nil {
			t.Errorf("confirming: %v", err)
		}
	}
	m.bHandover.cfg.afterUndoRead = func() { m.bLeader.Fence("the control plane is being handed over to tests") }
	if _, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: m.dial}); !errors.Is(err, ErrConfirmed) {
		t.Fatalf("an undo after a confirm landed = %v, want ErrConfirmed", err)
	}
	if CheckSuperseded(m.b.Control()) != nil {
		t.Fatal("a confirmed move's control plane stopped leading")
	}
	if why := m.bDB.Fenced(); why == nil || !strings.Contains(why.Error(), "handed over to tests") {
		t.Fatalf("the handover's fence after the undo's look = %v, want it up", why)
	}
	if !m.bLeader.Lift() || m.bDB.Fenced() != nil {
		t.Fatal("the handover's fence doesn't come down once the handover lifts it")
	}
}

// A move out of a control plane that took a move back without reaching the new
// control server, and still asks it to stop leading, waits for its answer: the
// move would end the asking with no word. Once the person says that machine is
// stopped for good, the move goes on, and Activity says so (#1003's re-check 2,
// R3).
func TestAPendingUndoBlocksAMoveUntilTheNewServerIsSaidStopped(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	m := moveBetweenTwo(t)
	if _, err := Undo(ctx, UndoConfig{Dir: m.a, Hostname: "old", Dial: away, NewServerStopped: true}); err != nil {
		t.Fatal(err)
	}
	back, _, auth := m.openBack(t)
	env := PlanEnv{DB: back, Install: auth.InstallID(), ControlServer: m.own, AgentURL: m.agentURL, Now: time.Now, ControlDir: m.a.Control()}
	const asking = "still asking the new control server at " + newAddress + " to stop leading"
	p, err := MakePlan(ctx, env, PlanInput{Address: "third.test"})
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Blockers) != 1 || !strings.Contains(p.Blockers[0], asking) || !strings.Contains(p.Blockers[0], "--new-server-stopped") {
		t.Fatalf("a plan while the undo is pending blocks with %q, want it to say the new control server is still asked, and the way past", p.Blockers)
	}
	start := StartInput{PlanInput: PlanInput{Address: "third.test"}, Actor: "tests", Surface: store.SurfaceCLI, JoinURLs: []string{m.agentURL}, CAPin: auth.CA().Pin()}
	if _, err := Start(ctx, env, start); err == nil || !strings.Contains(err.Error(), asking) {
		t.Fatalf("a move started while the undo is pending = %v, want it refused", err)
	}

	ended := env
	ended.Now = func() time.Time { return time.Now().Add(WayBack + time.Hour) }
	if p, err := MakePlan(ctx, ended, PlanInput{Address: "third.test"}); err != nil || len(p.Blockers) != 0 {
		t.Fatalf("a plan once the way back ended = %q, %v; want no blocker", p.Blockers, err)
	}

	start.NewServerStopped = true
	p, err = MakePlan(ctx, env, start.PlanInput)
	if err != nil || len(p.Blockers) != 0 || !strings.Contains(strings.Join(p.Warnings, " "), "Keep Dockwell stopped there for good") {
		t.Fatalf("a plan with --new-server-stopped = blockers %q, warnings %q, %v", p.Blockers, p.Warnings, err)
	}
	started, err := Start(ctx, env, start)
	if err != nil {
		t.Fatalf("a move with --new-server-stopped: %v", err)
	}
	var events []store.Event
	if err := back.View(ctx, func(tx *store.Tx) (err error) { events, err = tx.ListEvents(ctx, 100); return err }); err != nil {
		t.Fatal(err)
	}
	var said bool
	for _, e := range events {
		said = said || e.Action == ActionStarted && e.Subject == started.Move.ID && strings.Contains(e.Detail, "you said it's stopped for good")
	}
	if !said {
		t.Fatal("Activity doesn't say the move went on without the new control server's answer")
	}
}
