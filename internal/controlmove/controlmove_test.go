// SPDX-License-Identifier: AGPL-3.0-only

package controlmove

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/controlbackup"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// fixture is a control plane's store, key and install, as a running control
// server has them, with its own server enrolled.
type fixture struct {
	db       *store.DB
	key      *seal.Key
	keyFile  string
	dir      string
	auth     *identity.Authority
	own      string
	ownAgent *enroll.Identity
	agents   *agentapi.Agents
	logger   *slog.Logger
}

func newFixture(t *testing.T, backend store.Backend) *fixture {
	t.Helper()
	dir := t.TempDir()
	keyFile := filepath.Join(dir, "key")
	key, err := seal.LoadOrCreate(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	db, _ := storetest.Open(t, backend)
	return setUp(t, db, key, keyFile, dir)
}

func setUp(t *testing.T, db *store.DB, key *seal.Key, keyFile, dir string) *fixture {
	t.Helper()
	ctx := t.Context()
	logger := slog.New(slog.DiscardHandler)
	auth, err := identity.Bootstrap(ctx, db, key, logger)
	if err != nil {
		t.Fatal(err)
	}
	if err := controlbackup.New(controlbackup.Config{DB: db, Key: key, Install: auth.InstallID(), Logger: logger}).Init(ctx); err != nil {
		t.Fatal(err)
	}
	agentKey, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	joined, err := auth.EnrollLocal(ctx, csr, "old-control")
	if err != nil {
		t.Fatal(err)
	}
	if err := auth.SetAgentURL(ctx, "https://203.0.113.1:7443"); err != nil {
		t.Fatal(err)
	}
	return &fixture{
		db: db, key: key, keyFile: keyFile, dir: dir, auth: auth, own: joined.Server.ID,
		ownAgent: enroll.New(joined.Server.ID, joined.Server.Name, "https://127.0.0.1:7443", agentKey, joined.Cert, auth.CA().Certificate()),
		agents:   agentapi.NewAgents(resource.NewRegistry(), logger), logger: logger,
	}
}

func (f *fixture) env() PlanEnv {
	return PlanEnv{DB: f.db, Install: f.auth.InstallID(), ControlServer: f.own, AgentURL: "https://203.0.113.1:7443", Now: time.Now}
}

func (f *fixture) start(t *testing.T, address string) (Started, *agentv1.ControlMoveTicket) {
	t.Helper()
	started, err := Start(t.Context(), f.env(), StartInput{
		PlanInput: PlanInput{Address: address}, Actor: "tests", Surface: store.SurfaceCLI,
		JoinURLs: []string{"https://203.0.113.1:7443"}, CAPin: f.auth.CA().Pin(),
	})
	if err != nil {
		t.Fatal(err)
	}
	tk, err := DecodeTicket(started.Ticket)
	if err != nil {
		t.Fatal(err)
	}
	return started, tk
}

func (f *fixture) handover(controlDir string, moved func(string)) *Handover {
	return NewHandover(HandoverConfig{
		DB: f.db, Key: f.key, KeyFile: f.keyFile, Install: f.auth.InstallID(), Build: buildinfo.Info{Version: "devel"},
		ControlDir: controlDir, ControlServer: func() string { return f.own }, Agents: f.agents, Logger: f.logger, Moved: moved,
	})
}

// received is what the new machine took in from a handover.
type received struct {
	header *agentv1.ControlMoveHeader
	bundle []byte
	digest []byte
}

func receive(t *testing.T, h *Handover, tk *agentv1.ControlMoveTicket, key *ReceiverKey, during func()) (received, error) {
	t.Helper()
	var got received
	err := h.Receive(t.Context(), &agentv1.ReceiveControlRequest{
		MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), ReceiverKey: key.Public(), Schema: int32(store.SchemaVersion()), Hostname: "new-control",
	}, "192.0.2.9:4242", func(msg *agentv1.ReceiveControlResponse) error {
		switch {
		case msg.GetHeader() != nil:
			got.header = msg.GetHeader()
		case msg.GetPart() != nil:
			if during != nil && len(got.bundle) == 0 {
				during()
			}
			got.bundle = append(got.bundle, msg.GetPart()...)
		case msg.GetDigest() != nil:
			got.digest = msg.GetDigest()
		}
		return nil
	})
	return got, err
}

// A move hands the control plane over once: the store takes no writes from the
// moment it does, the bundle opens only with the ticket and the receiver's key,
// and finishing commits it for good, answering the same again for a lost answer.
func TestAMoveHandsOverOnceAndFencesTheStore(t *testing.T) {
	t.Parallel()
	onSQLite(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		f := newFixture(t, b)
		ctx := t.Context()
		_, tk := f.start(t, "cp.example.com")
		var moved atomic.Value
		h := f.handover(filepath.Join(f.dir, "control"), func(id string) { moved.Store(id) })
		key, err := NewReceiverKey()
		if err != nil {
			t.Fatal(err)
		}
		var duringErr error
		got, err := receive(t, h, tk, key, func() {
			duringErr = f.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "tests.during", []byte("x")) })
		})
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(duringErr, store.ErrFenced) {
			t.Fatalf("a write while handing over = %v, want ErrFenced", duringErr)
		}
		sum := sha256.Sum256(got.bundle)
		if !bytes.Equal(sum[:], got.digest) || int64(len(got.bundle)) != got.header.GetSize() {
			t.Fatalf("the bundle arrived as %d bytes with digest %x, want %d bytes with %x", len(got.bundle), sum, got.header.GetSize(), got.digest)
		}
		if got.header.GetFromServer() != f.own || !Valid(f.key, f.auth.InstallID(), got.header.GetGeneration()) {
			t.Fatalf("header = %+v, want from %s with a valid generation", got.header, f.own)
		}
		other, _ := NewReceiverKey()
		if _, err := other.UnwrapKey(got.header.GetSealedKey(), tk.GetSecret(), tk.GetMoveId(), tk.GetInstallId()); err == nil {
			t.Fatal("another machine's key opened the bundle's key")
		}
		if _, err := key.UnwrapKey(got.header.GetSealedKey(), bytes.Repeat([]byte{1}, SecretSize), tk.GetMoveId(), tk.GetInstallId()); err == nil {
			t.Fatal("another ticket's secret opened the bundle's key")
		}
		bundleKey, err := key.UnwrapKey(got.header.GetSealedKey(), tk.GetSecret(), tk.GetMoveId(), tk.GetInstallId())
		if err != nil {
			t.Fatal(err)
		}
		opened := filepath.Join(t.TempDir(), "opened")
		path := filepath.Join(t.TempDir(), "bundle")
		if err := os.WriteFile(path, got.bundle, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := controlbackup.ExtractWithKeyFile(ctx, path, bundleKey, opened, tk.GetInstallId()); err != nil {
			t.Fatalf("the bundle doesn't open with its key: %v", err)
		}
		if raw, err := os.ReadFile(filepath.Join(opened, "key")); err != nil || !bytes.Equal(raw, mustRead(t, f.keyFile)) {
			t.Fatalf("the bundle's install key = %v, want the install's", err)
		}

		// The handover is under way until it finishes: a second one waits.
		if err := h.Receive(ctx, &agentv1.ReceiveControlRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), ReceiverKey: key.Public(), Schema: int32(store.SchemaVersion())}, "", func(*agentv1.ReceiveControlResponse) error { return nil }); connect.CodeOf(err) != connect.CodeAborted {
			t.Fatalf("a second handover while one is under way = %v, want aborted", err)
		}
		bad := &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: bytes.Repeat([]byte{2}, SecretSize), Digest: got.digest}
		if _, err := h.Finish(ctx, bad); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("finishing with another secret = %v, want permission denied", err)
		}
		if _, err := h.Finish(ctx, &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: []byte("nope")}); connect.CodeOf(err) != connect.CodeDataLoss {
			t.Fatalf("finishing with another digest = %v, want data loss", err)
		}
		finish := &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: got.digest}
		res, err := h.Finish(ctx, finish)
		if err != nil {
			t.Fatal(err)
		}
		if res.GetGeneration().GetNumber() != got.header.GetGeneration().GetNumber() || moved.Load() != tk.GetMoveId() {
			t.Fatalf("finished under %v, moved %v; want %v and the move", res.GetGeneration(), moved.Load(), got.header.GetGeneration())
		}
		again, err := h.Finish(ctx, finish)
		if err != nil || again.GetGeneration().GetId() != res.GetGeneration().GetId() {
			t.Fatalf("finishing again = %v, %v; want the same answer", again, err)
		}
		if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "tests.after", []byte("x")) }); !errors.Is(err, store.ErrFenced) {
			t.Fatalf("a write after the move = %v, want ErrFenced", err)
		}
		var m store.ControlMove
		if err := f.db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.FencingControlMove(ctx); return err }); err != nil || m.State != store.ControlMoveMoved {
			t.Fatalf("the move = %+v, %v; want moved, fencing the store", m, err)
		}
		if _, err := os.Stat(filepath.Join(f.dir, "control", MovingFolder, tk.GetMoveId()+".key")); err != nil {
			t.Fatalf("the old control server didn't keep the key that undoes the move: %v", err)
		}
		_, err = receive(t, h, tk, key, nil)
		if connect.CodeOf(err) != connect.CodeFailedPrecondition {
			t.Fatalf("receiving again with a spent ticket = %v, want failed precondition", err)
		}
	})
}

// onSQLite runs fn on SQLite alone: a control plane in Postgres doesn't move
// yet (ADR 0126, Not yet), which TestAPostgresControlPlaneDoesntMove proves.
func onSQLite(t *testing.T, fn func(t *testing.T, b store.Backend)) {
	t.Helper()
	t.Run(string(store.SQLite), func(t *testing.T) { fn(t, store.SQLite) })
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A handover the new machine doesn't finish is given back: the control plane
// leads again, and the ticket works again while it lasts.
func TestAHandoverThatDoesntFinishIsGivenBack(t *testing.T) { //nolint:paralleltest // it shortens PrepareTimeout
	was := PrepareTimeout
	PrepareTimeout = 300 * time.Millisecond
	t.Cleanup(func() { PrepareTimeout = was })
	onSQLite(t, func(t *testing.T, b store.Backend) {
		f := newFixture(t, b)
		ctx := t.Context()
		_, tk := f.start(t, "203.0.113.20")
		h := f.handover(filepath.Join(f.dir, "control"), nil)
		key, _ := NewReceiverKey()
		if _, err := receive(t, h, tk, key, nil); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(5 * time.Second)
		for f.db.Fenced() != nil && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if err := f.db.Fenced(); err != nil {
			t.Fatalf("the store is still fenced after the handover timed out: %v", err)
		}
		var m store.ControlMove
		if err := f.db.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, tk.GetMoveId()); return err }); err != nil || m.State != store.ControlMoveReady {
			t.Fatalf("the move = %+v, %v; want ready again", m, err)
		}
		if err := f.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, "tests.back", []byte("x")) }); err != nil {
			t.Fatalf("the control plane doesn't lead again: %v", err)
		}
		if _, err := receive(t, h, tk, key, nil); err != nil {
			t.Fatalf("the ticket doesn't work again: %v", err)
		}
	})
}

// A ticket that isn't this move's, one that ran out, and a new machine whose
// build can't open the store are refused before anything is fenced.
func TestReceiveRefusesBeforeFencing(t *testing.T) {
	t.Parallel()
	onSQLite(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		f := newFixture(t, b)
		_, tk := f.start(t, "203.0.113.21")
		h := f.handover(filepath.Join(f.dir, "control"), nil)
		key, _ := NewReceiverKey()
		send := func(*agentv1.ReceiveControlResponse) error { return nil }
		cases := map[string]struct {
			req  *agentv1.ReceiveControlRequest
			want connect.Code
		}{
			"another secret": {&agentv1.ReceiveControlRequest{MoveId: tk.GetMoveId(), Secret: bytes.Repeat([]byte{3}, SecretSize), ReceiverKey: key.Public(), Schema: int32(store.SchemaVersion())}, connect.CodePermissionDenied},
			"no such move":   {&agentv1.ReceiveControlRequest{MoveId: "mov_nope", Secret: tk.GetSecret(), ReceiverKey: key.Public(), Schema: int32(store.SchemaVersion())}, connect.CodePermissionDenied},
			"an older build": {&agentv1.ReceiveControlRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), ReceiverKey: key.Public(), Schema: 3}, connect.CodeFailedPrecondition},
			"no key":         {&agentv1.ReceiveControlRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Schema: int32(store.SchemaVersion())}, connect.CodeInvalidArgument},
		}
		for name, c := range cases {
			if err := h.Receive(t.Context(), c.req, "", send); connect.CodeOf(err) != c.want {
				t.Errorf("%s: %v, want %v", name, err, c.want)
			}
			if f.db.Fenced() != nil {
				t.Fatalf("%s fenced the store", name)
			}
		}
		h.cfg.Now = func() time.Time { return time.Now().Add(time.Hour) }
		if err := h.Receive(t.Context(), &agentv1.ReceiveControlRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), ReceiverKey: key.Public(), Schema: int32(store.SchemaVersion())}, "", send); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "ran out") {
			t.Fatalf("a ticket that ran out = %v, want refused as run out", err)
		}
	})
}

// A control plane stops leading once an agent shows a valid generation above its
// own, and takes no word for one without the install's MAC.
func TestTheLeaderStopsForAValidNewerGeneration(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		f := newFixture(t, b)
		ctx := t.Context()
		controlDir := t.TempDir()
		l := NewLeader(f.db, f.key, f.auth.InstallID(), controlDir, f.logger)
		cur := l.Current()
		if cur == nil || !Valid(f.key, f.auth.InstallID(), cur) {
			t.Fatalf("current generation = %v, want a valid one", cur)
		}
		forged := &agentv1.Generation{Number: cur.GetNumber() + 10, Id: "gen_forged", Mac: bytes.Repeat([]byte{9}, 32)}
		otherInstall := Signed(f.key, "ins_other", cur.GetNumber()+10, "gen_x")
		lower := Signed(f.key, f.auth.InstallID(), cur.GetNumber(), cur.GetId())
		for name, gen := range map[string]*agentv1.Generation{"none": nil, "forged": forged, "another install's": otherInstall, "the same": lower} {
			if l.Seen(ctx, "srv_x", gen) || f.db.Fenced() != nil {
				t.Fatalf("%s generation stopped the control plane leading", name)
			}
		}
		if err := CheckSuperseded(controlDir); err != nil {
			t.Fatal(err)
		}
		newer := Signed(f.key, f.auth.InstallID(), Next(time.Now(), cur.GetNumber()), NewGenerationID())
		if !l.Seen(ctx, "srv_x", newer) {
			t.Fatal("a valid newer generation didn't stop the control plane leading")
		}
		if !errors.Is(f.db.Fenced(), store.ErrFenced) {
			t.Fatal("the store takes writes after a newer generation showed")
		}
		if err := CheckSuperseded(controlDir); err == nil || !strings.Contains(err.Error(), "doesn't lead again") {
			t.Fatalf("CheckSuperseded = %v, want a refusal to lead", err)
		}
	})
}

// A look under the fence (Hold) lifts only its own fence when it ends: a
// handover's, raised before or during the look, stays up until the handover
// lifts it, and a control plane taken back stays fenced (#1003's re-check 2,
// R1).
func TestAHoldLiftsOnlyItsOwnFence(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t, store.SQLite)
	l := NewLeader(f.db, f.key, f.auth.InstallID(), t.TempDir(), f.logger)
	fenced := func(want string) {
		t.Helper()
		why := f.db.Fenced()
		switch {
		case want == "" && why != nil:
			t.Fatalf("the store is fenced: %v", why)
		case want != "" && (why == nil || !strings.Contains(why.Error(), want)):
			t.Fatalf("the store's fence = %v, want %q", why, want)
		}
	}

	release := l.Hold("a look")
	fenced("a look")
	l.Fence("a handover")
	release()
	fenced("a handover")
	release()
	fenced("a handover")
	if !l.Lift() {
		t.Fatal("the handover's fence didn't come down once it was lifted")
	}
	fenced("")

	l.Fence("a handover")
	release = l.Hold("a look")
	fenced("a handover")
	if l.Lift() {
		t.Fatal("a handover's lift took the fence down while a look was under way")
	}
	fenced("a handover")
	release()
	fenced("")

	release = l.Hold("a look")
	l.TakenBack(ctx, "srv_old", Signed(f.key, f.auth.InstallID(), l.Current().GetNumber()+1, "gen_back"), "https://203.0.113.1:7443", f.own)
	release()
	fenced("newer control plane leads")
	if l.Lift() {
		t.Fatal("the fence of a control plane taken back came down")
	}
}

func TestAgentAddressNamesTheAgentListener(t *testing.T) {
	t.Parallel()
	for given, want := range map[string]string{
		"cp.example.com":             "https://cp.example.com:7443",
		"203.0.113.9":                "https://203.0.113.9:7443",
		"203.0.113.9:8443":           "https://203.0.113.9:8443",
		"https://cp.example.com":     "https://cp.example.com:7443",
		"[2001:db8::1]":              "https://[2001:db8::1]:7443",
		"https://cp.example.com:443": "https://cp.example.com:443",
	} {
		got, err := AgentAddress(given)
		if err != nil || got != want {
			t.Errorf("AgentAddress(%q) = %q, %v; want %q", given, got, err, want)
		}
	}
	for _, given := range []string{"", "127.0.0.1", "localhost", "http://cp.example.com", "cp.example.com/path", "nodots", "0.0.0.0", "cp.example.com:99999"} {
		if got, err := AgentAddress(given); err == nil {
			t.Errorf("AgentAddress(%q) = %q, want refused", given, got)
		}
	}
}

// A plan says how each server finds the new control server: by DNS when the
// control plane keeps its domain, told when its agent is connected and follows,
// and by a command otherwise.
func TestAPlanSaysHowEachServerFollows(t *testing.T) {
	t.Parallel()
	onSQLite(t, func(t *testing.T, b store.Backend) {
		t.Parallel()
		f := newFixture(t, b)
		ctx := t.Context()
		for _, name := range []string{"follows", "offline"} {
			_, csr, _ := pki.NewServerKey()
			if _, err := f.auth.EnrollLocal(ctx, csr, name); err != nil {
				t.Fatal(err)
			}
		}
		var servers []store.Server
		_ = f.db.View(ctx, func(tx *store.Tx) (err error) { servers, err = tx.ListServers(ctx); return err })
		follows := map[string]bool{}
		for _, s := range servers {
			follows[s.ID] = s.Name == "follows"
		}
		env := f.env()
		env.Follows = func(id string) bool { return follows[id] }
		p, err := MakePlan(ctx, env, PlanInput{Address: "203.0.113.30"})
		if err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		for _, s := range p.Servers {
			got[s.Name] = s.Follow
			if s.Follow == FollowCommand && s.RepointCommand != "sudo dockwell agent repoint https://203.0.113.30:7443" {
				t.Errorf("%s's command = %q", s.Name, s.RepointCommand)
			}
		}
		if got["old-control"] != FollowOld || got["follows"] != FollowTold || got["offline"] != FollowCommand || len(p.Blockers) > 0 || p.Digest == "" {
			t.Fatalf("plan = %+v", p)
		}
		env.AgentURL = "https://cp.example.com:7443"
		p, err = MakePlan(ctx, env, PlanInput{Address: "cp.example.com"})
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range p.Servers {
			if s.Name != "old-control" && s.Follow != FollowDNS {
				t.Errorf("%s follows %s, want by DNS", s.Name, s.Follow)
			}
		}
		env.AgentURL = "https://203.0.113.30:7443"
		if p, _ := MakePlan(ctx, env, PlanInput{Address: "203.0.113.30"}); len(p.Blockers) == 0 {
			t.Fatal("a move to the control server's own address has no blocker")
		}
		env.PanelDomain, env.PanelBehindProxy = "panel.example.com", true
		if p, _ := MakePlan(ctx, env, PlanInput{Address: "203.0.113.31"}); p.Panel != PanelProxy || p.PanelDomain != "panel.example.com" {
			t.Fatalf("a panel behind a proxy plans %q for %q, want proxy", p.Panel, p.PanelDomain)
		}
		if _, err := Start(ctx, env, StartInput{PlanInput: PlanInput{Address: "203.0.113.31"}, Digest: "stale", JoinURLs: []string{"https://203.0.113.1:7443"}}); !errors.Is(err, ErrPlanChanged) {
			t.Fatalf("starting a plan that changed = %v, want ErrPlanChanged", err)
		}
	})
}

func TestTicketsRoundTripAndRefuseWhatIsntOne(t *testing.T) {
	t.Parallel()
	tk := &agentv1.ControlMoveTicket{
		ControlUrls: []string{"https://203.0.113.1:7443"}, CaPin: pki.PinPrefix + "ab", MoveId: "mov_1",
		Secret: bytes.Repeat([]byte{1}, SecretSize), Expires: time.Now().Add(time.Hour).Unix(), Address: "https://203.0.113.2:7443", InstallId: "ins_1",
	}
	got, err := DecodeTicket(" " + EncodeTicket(tk) + "\n")
	if err != nil || got.GetMoveId() != "mov_1" {
		t.Fatalf("round trip = %v, %v", got, err)
	}
	for _, s := range []string{"", "dwj1.abc", "dwm1.!!", EncodeTicket(&agentv1.ControlMoveTicket{ControlUrls: []string{"http://x"}})} {
		if _, err := DecodeTicket(s); err == nil {
			t.Errorf("DecodeTicket(%q) took it", s)
		}
	}
}

// The old control server starts as an agent of the new control plane once the
// move finished, and an undo puts the control plane back, under a newer
// generation.
func TestConvertThenUndo(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	dir := datadir.Dir{Root: t.TempDir()}
	if err := datadir.Ensure(dir.Control()); err != nil {
		t.Fatal(err)
	}
	key, err := seal.LoadOrCreate(dir.SealKey())
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(ctx, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	f := setUp(t, db, key, dir.SealKey(), dir.Root)
	sk, csr, _ := pki.NewServerKey()
	joined, err := f.auth.EnrollLocal(ctx, csr, "own")
	if err != nil {
		t.Fatal(err)
	}
	f.own = joined.Server.ID
	if err := enroll.New(joined.Server.ID, joined.Server.Name, "https://127.0.0.1:7443", sk, joined.Cert, f.auth.CA().Certificate()).Save(dir.Agent()); err != nil {
		t.Fatal(err)
	}
	_, tk := f.start(t, "203.0.113.40")
	h := f.handover(dir.Control(), nil)
	rk, _ := NewReceiverKey()
	got, err := receive(t, h, tk, rk, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Finish(ctx, &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: got.digest}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	converted, err := Convert(ctx, ConvertConfig{Dir: dir, Database: dir.StateDB(), Logger: f.logger})
	if err != nil || !converted {
		t.Fatalf("Convert = %v, %v; want converted", converted, err)
	}
	if _, err := os.Stat(dir.Control()); !os.IsNotExist(err) {
		t.Fatalf("the control plane's folder is still there: %v", err)
	}
	id, err := enroll.Load(dir.Agent())
	if err != nil || id.URL() != "https://203.0.113.40:7443" || id.ServerID != f.own {
		t.Fatalf("the own agent = %+v, %v; want the same server pointed at the new control server", id, err)
	}
	if raw := string(mustRead(t, filepath.Join(dir.Agent(), agent.GenerationFile))); !strings.Contains(raw, got.header.GetGeneration().GetId()) {
		t.Fatalf("the own agent keeps %s, want the move's generation", raw)
	}
	n, ok := LatestNotice(dir.Agent())
	if !ok || n.Move != tk.GetMoveId() || !WayBackOpen(dir.Agent(), n.Move) {
		t.Fatalf("notice = %+v, %v; want the move with its way back open", n, ok)
	}

	undone, err := Undo(ctx, UndoConfig{Dir: dir, Hostname: "old", Dial: away, NewServerStopped: true})
	if err != nil {
		t.Fatal(err)
	}
	if undone.Generation <= got.header.GetGeneration().GetNumber() {
		t.Fatalf("the undo leads under %d, want above the move's %d", undone.Generation, got.header.GetGeneration().GetNumber())
	}
	back, err := store.Open(ctx, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer back.Close()
	var m store.ControlMove
	if err := back.View(ctx, func(tx *store.Tx) (err error) { m, err = tx.ControlMove(ctx, tk.GetMoveId()); return err }); err != nil || m.State != store.ControlMoveCancelled {
		t.Fatalf("the move after the undo = %+v, %v; want cancelled", m, err)
	}
	if again, err := Convert(ctx, ConvertConfig{Dir: dir, Database: dir.StateDB(), Logger: f.logger}); err != nil || again {
		t.Fatalf("Convert after the undo = %v, %v; want nothing to do", again, err)
	}
	if _, err := Undo(ctx, UndoConfig{Dir: dir, Dial: away, NewServerStopped: true}); err == nil {
		t.Fatal("a second undo found something to undo")
	}
}

// A receive whose finish answer was lost goes on from the control plane it took
// in, once a person says the old control server moved, and puts it in place under
// the move's generation, with the move recorded as received.
func TestAReceiveFinishesFromWhatItTookIn(t *testing.T) {
	t.Parallel()
	f := newFixture(t, store.SQLite)
	ctx := t.Context()
	started, tk := f.start(t, "203.0.113.60")
	h := f.handover(filepath.Join(f.dir, "control"), nil)
	rk, _ := NewReceiverKey()
	got, err := receive(t, h, tk, rk, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.Finish(ctx, &agentv1.FinishControlMoveRequest{MoveId: tk.GetMoveId(), Secret: tk.GetSecret(), Digest: got.digest}); err != nil {
		t.Fatal(err)
	}
	// The new machine had the bundle open, and lost the answer.
	dir := datadir.Dir{Root: t.TempDir()}
	stage := filepath.Join(dir.Root, receivingFolder)
	if err := os.MkdirAll(stage, 0o700); err != nil {
		t.Fatal(err)
	}
	bundleKey, err := rk.UnwrapKey(got.header.GetSealedKey(), tk.GetSecret(), tk.GetMoveId(), tk.GetInstallId())
	if err != nil {
		t.Fatal(err)
	}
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
	cfg := ReceiveConfig{Ticket: started.Ticket, Dir: dir, Hostname: "new-control", FinishTries: time.Millisecond}
	if _, err := Receive(ctx, cfg); err == nil || !strings.Contains(err.Error(), "--old-server-moved") {
		t.Fatalf("a receive that can't reach the old control server = %v, want it to say --old-server-moved", err)
	}
	cfg.OldServerMoved = true
	res, err := Receive(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if res.Generation != gen.GetNumber() || res.FromServer != f.own || !res.Move.Here() {
		t.Fatalf("received = %+v, want the move's generation from %s, here", res, f.own)
	}
	if _, err := os.Stat(stage); !os.IsNotExist(err) {
		t.Fatalf("the receive's folder is still there: %v", err)
	}
	db, err := store.Open(ctx, dir.StateDB())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cb store.ControlBackup
	var advertise []byte
	if err := db.View(ctx, func(tx *store.Tx) (err error) {
		if cb, err = tx.ControlBackup(ctx); err != nil {
			return err
		}
		advertise, err = tx.GetSetting(ctx, SettingAdvertise)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if cb.Generation != gen.GetNumber() || cb.GenerationID != gen.GetId() || string(advertise) != "https://203.0.113.60:7443" {
		t.Fatalf("the new control plane leads under %d %s, advertising %s", cb.Generation, cb.GenerationID, advertise)
	}
	if !bytes.Equal(mustRead(t, dir.SealKey()), mustRead(t, f.keyFile)) {
		t.Fatal("the new control plane's key isn't the install's")
	}
}
