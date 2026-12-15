// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	logapi "github.com/dockwell/dockwell/internal/control/logs"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// table is Dockwell's nftables table in memory: what was last loaded.
type table struct {
	mu     sync.Mutex
	loaded *nftables.Table
	loads  int
}

func (t *table) Load(_ context.Context, nt nftables.Table) (nftables.Loaded, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loaded, t.loads = &nt, t.loads+1
	return nftables.Loaded{Present: true, Fingerprint: "fp"}, nil
}

func (t *table) Delete(context.Context) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.loaded = nil
	return nil
}

func (*table) Probe(context.Context) error { return nil }

// pins are the table's pins now, with their ports and sources.
func (t *table) pins() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.loaded == nil {
		return ""
	}
	var out []string
	for i := range t.loaded.Pins {
		r := &t.loaded.Pins[i]
		out = append(out, fmt.Sprintf("%s %v from %v", r.Name, r.Ports, r.Sources))
	}
	return strings.Join(out, "; ")
}

// rules are the rule names the table holds now.
func (t *table) rules() []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.loaded == nil {
		return nil
	}
	var out []string
	for _, list := range [][]nftables.Rule{t.loaded.Allows, t.loaded.Denies} {
		for i := range list {
			out = append(out, list[i].Name)
		}
	}
	return out
}

// addFirewallServer adds a server whose agent keeps its firewall under the timer,
// with SSH on 22 from 203.0.113.7, in a table in memory.
func (f *fullServer) addFirewallServer(t *testing.T, name string, timer time.Duration, opts ...func(*testServer)) (*testServer, *table) {
	t.Helper()
	key, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	joined, err := f.ident.EnrollLocal(t.Context(), csr, name)
	if err != nil {
		t.Fatal(err)
	}
	tbl := &table{}
	m := &access.Manager{
		Dir: t.TempDir(), Table: tbl, Timer: timer,
		Pins: func(context.Context) (access.Pins, error) {
			return access.Pins{SSHPorts: []uint16{22}, SSHFrom: []netip.Prefix{netip.MustParsePrefix("203.0.113.7/32")}}, nil
		},
	}
	if err := m.Ready(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := &testServer{
		id:      enroll.New(joined.Server.ID, joined.Server.Name, "https://"+f.agentAddr, key, joined.Cert, f.ident.CA().Certificate()),
		drivers: resource.NewRegistry(&firewall.Driver{Backend: m}, &firewall.PolicyDriver{Backend: m}),
		access:  m,
		dataDir: t.TempDir(),
	}
	for _, o := range opts {
		o(s)
	}
	s.connect(t, f)
	return s, tbl
}

// waitingFor waits for a change to wait for its confirmation on a server other
// than those done, and returns what it waits for: a server just confirmed may
// show its step running for a moment yet. It polls, which suits a window of a
// minute; a test with a window of seconds follows the change with watchConfirm.
func waitingFor(t *testing.T, c dockwellv1connect.ChangeServiceClient, changeID string, done ...string) *dockwellv1.ChangeConfirmation {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		res, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: changeID}))
		if err != nil {
			t.Fatal(err)
		}
		if w := res.Msg.GetChange().GetConfirmation(); w != nil && !slices.Contains(done, w.GetServerId()) {
			return w
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never waited for its confirmation", changeID)
	return nil
}

// confirmWatch follows a change from before it applies, so each time it waits for a
// confirmation reaches the test as the change's watch sends it, however short the
// wait. A poll can miss a window that opens and closes between two reads, as a
// 400 ms one does on a busy runner (#760); the watch sends each step as it goes.
type confirmWatch struct {
	t     *testing.T
	waits chan *dockwellv1.ChangeConfirmation
	done  chan watched
}

// watchConfirm starts following a change's confirmations, before it's applied.
func watchConfirm(t *testing.T, c dockwellv1connect.ChangeServiceClient, changeID string) *confirmWatch {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	stream, err := c.WatchChange(ctx, connect.NewRequest(&dockwellv1.WatchChangeRequest{Id: changeID}))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	if !stream.Receive() {
		cancel()
		t.Fatalf("WatchChange %s sent nothing: %v", changeID, stream.Err())
	}
	cw := &confirmWatch{t: t, waits: make(chan *dockwellv1.ChangeConfirmation, 64), done: make(chan watched, 1)}
	go func() {
		defer cancel()
		defer close(cw.waits)
		seen := map[string]bool{}
		send := func(w *dockwellv1.ChangeConfirmation) {
			if key := w.GetServerId() + " " + w.GetDeadline().AsTime().String(); w != nil && !seen[key] {
				seen[key] = true
				cw.waits <- w
			}
		}
		read := func(m *dockwellv1.WatchChangeResponse) {
			send(m.GetChange().GetConfirmation())
			for _, step := range m.GetChange().GetSteps() {
				send(step.GetConfirmation())
			}
			send(m.GetStep().GetStep().GetConfirmation())
		}
		w := watched{msgs: []*dockwellv1.WatchChangeResponse{stream.Msg()}}
		read(stream.Msg())
		for stream.Receive() {
			w.msgs = append(w.msgs, stream.Msg())
			read(stream.Msg())
		}
		w.err = stream.Err()
		_ = stream.Close()
		cw.done <- w
	}()
	return cw
}

// next is the next confirmation the change waits for.
func (cw *confirmWatch) next() *dockwellv1.ChangeConfirmation {
	cw.t.Helper()
	select {
	case w, ok := <-cw.waits:
		if !ok {
			cw.t.Fatal("the change's watch ended, and it never waited for its confirmation")
		}
		return w
	case <-time.After(10 * time.Second):
		cw.t.Fatal("the change never waited for its confirmation")
	}
	return nil
}

// end is the change's watch, once it ends.
func (cw *confirmWatch) end() watched {
	cw.t.Helper()
	return waitWatch(cw.t, cw.done)
}

// confirmation is the request that confirms what a change waits for.
func confirmation(changeID string, w *dockwellv1.ChangeConfirmation) *connect.Request[dockwellv1.ConfirmChangeRequest] {
	return connect.NewRequest(&dockwellv1.ConfirmChangeRequest{Id: changeID, ServerId: w.GetServerId(), Deadline: w.GetDeadline()})
}

func ruleOn(server, name string, port uint32) *dockwellv1.Edit {
	e := ruleEdit(name, port)
	e.Resource.Scope = server
	return e
}

// A change to a server's firewall loads at once, waits for the person who
// applied it to confirm, saying until when and on which SSH port to test, and
// ends applied once they do, from the session they applied it in (ADR 0052).
func TestAFirewallChangeWaitsForItsConfirmation(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testAFirewallChangeWaitsForItsConfirmation)
}

func testAFirewallChangeWaitsForItsConfirmation(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	srv, tbl := f.addFirewallServer(t, "hz-1", time.Minute)
	c := changeClient(b, b.origin)

	// Two rules in one change: both load, and one confirmation keeps both.
	open := propose(t, c, "Open http and https", ruleOn(srv.id.ServerID, "http", 80), ruleOn(srv.id.ServerID, "https", 443))
	// It takes the person's passkey, as a change to who reaches a server does.
	if _, err := c.ApplyChange(t.Context(), connect.NewRequest(&dockwellv1.ApplyChangeRequest{Id: open.GetId()})); reasonOf(err) != "needs_step_up" {
		t.Errorf("applying a firewall change with no passkey = %v, want needs_step_up", err)
	}
	w := watch(t, c, open.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: open.GetId()}); err != nil {
		t.Fatal(err)
	}
	wait := waitingFor(t, c, open.GetId())
	if wait.GetServerId() != srv.id.ServerID || len(wait.GetSshPorts()) != 1 || wait.GetSshPorts()[0] != 22 ||
		time.Until(wait.GetDeadline().AsTime()) < 30*time.Second || time.Until(wait.GetDeadline().AsTime()) > time.Minute {
		t.Errorf("waits for %v", wait)
	}
	if got := strings.Join(tbl.rules(), " "); got != "rule http rule https" {
		t.Errorf("the table holds %q while it waits, want both rules", got)
	}
	if got := tbl.pins(); got != "pin ssh [22] from [203.0.113.7/32]" {
		t.Errorf("the table pins %q while it waits", got)
	}

	// Nobody else confirms it: an API token can't, nor anyone outside the session.
	token := createToken(t, b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_WRITE)
	script := changeClient(bearer{token: token, rt: b.client.Transport}, b.origin)
	if _, err := script.ConfirmChange(t.Context(), confirmation(open.GetId(), wait)); reasonOf(err) != "needs_session" {
		t.Errorf("a token confirming = %v, want needs_session", err)
	}

	// The same person, signed in elsewhere, isn't where they applied it from.
	elsewhere := newBrowser(t, b.origin, f.api, nil)
	elsewhere.auth = b.auth // the same synced passkey
	elsewhere.signIn(t)
	if _, err := changeClient(elsewhere, b.origin).ConfirmChange(t.Context(), confirmation(open.GetId(), wait)); reasonOf(err) != "not_yours" {
		t.Errorf("confirming from another session = %v, want not_yours", err)
	}

	// A confirmation names its server, and the deadline it answers.
	if _, err := c.ConfirmChange(t.Context(), connect.NewRequest(&dockwellv1.ConfirmChangeRequest{Id: open.GetId()})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Errorf("a confirmation naming no server = %v", err)
	}
	other := &dockwellv1.ChangeConfirmation{ServerId: "srv_other", Deadline: wait.GetDeadline()}
	if _, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), other)); reasonOf(err) != "not_waiting" {
		t.Errorf("a confirmation for another server = %v, want not_waiting", err)
	}
	stale := &dockwellv1.ChangeConfirmation{ServerId: srv.id.ServerID, Deadline: timestamppb.New(wait.GetDeadline().AsTime().Add(-time.Second))}
	if _, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), stale)); reasonOf(err) != "not_waiting" {
		t.Errorf("a confirmation of another deadline = %v, want not_waiting", err)
	}

	res, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.GetChange().GetId() != open.GetId() {
		t.Errorf("confirmed %v", res.Msg.GetChange())
	}
	if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED || got.GetConfirmation() != nil {
		t.Errorf("a confirmed change ends %v", got)
	}
	if got := strings.Join(tbl.rules(), " "); got != "rule http rule https" {
		t.Errorf("the table holds %q once confirmed", got)
	}
	// A confirmation that comes again finds nothing to confirm.
	if _, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait)); err == nil {
		t.Error("a change confirmed twice")
	}
}

// Nobody confirms in time: the server puts back its firewall as it was, the
// change fails and rolls back, and a confirmation that comes after is refused.
func TestAFirewallChangeNobodyConfirmsRollsBack(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testAFirewallChangeNobodyConfirmsRollsBack)
}

func testAFirewallChangeNobodyConfirmsRollsBack(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	srv, tbl := f.addFirewallServer(t, "hz-1", 400*time.Millisecond)
	c := changeClient(b, b.origin)
	open := propose(t, c, "Open http", ruleOn(srv.id.ServerID, "http", 80))
	w := watchConfirm(t, c, open.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: open.GetId()}); err != nil {
		t.Fatal(err)
	}
	// Read from the change's watch: a poll could miss a 400 ms wait (#760).
	wait := w.next()
	got := w.end().last()
	if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED || !strings.Contains(got.GetError(), "Nobody confirmed the change") {
		t.Errorf("an unconfirmed change ends %v: %s", got.GetState(), got.GetError())
	}
	if rules := tbl.rules(); len(rules) != 0 {
		t.Errorf("the table holds %v after nobody confirmed", rules)
	}
	if _, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait)); reasonOf(err) != "not_waiting" {
		t.Errorf("a late confirmation = %v, want not_waiting", err)
	}
}

// While one change waits on a server, another to its firewall is refused as
// busy; a change to two servers' firewalls waits on each in turn, for each
// server's confirmation, and a confirmation sent again for the first server
// never confirms the second.
func TestOneFirewallChangeWaitsAtATime(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testOneFirewallChangeWaitsAtATime)
}

func testOneFirewallChangeWaitsAtATime(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	hz1, _ := f.addFirewallServer(t, "hz-1", time.Minute)
	hz2, _ := f.addFirewallServer(t, "hz-2", time.Minute)
	c := changeClient(b, b.origin)

	both := propose(t, c, "Open http on both", ruleOn(hz1.id.ServerID, "http", 80), ruleOn(hz2.id.ServerID, "http", 80))
	w := watch(t, c, both.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: both.GetId()}); err != nil {
		t.Fatal(err)
	}
	first := waitingFor(t, c, both.GetId())
	if _, err := c.ConfirmChange(t.Context(), confirmation(both.GetId(), first)); err != nil {
		t.Fatal(err)
	}
	second := waitingFor(t, c, both.GetId(), first.GetServerId())
	if _, err := c.ConfirmChange(t.Context(), confirmation(both.GetId(), first)); reasonOf(err) != "not_waiting" {
		t.Errorf("the first server's confirmation sent again while the second waits = %v, want not_waiting", err)
	}
	if _, err := c.ConfirmChange(t.Context(), confirmation(both.GetId(), second)); err != nil {
		t.Fatal(err)
	}
	if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Errorf("a change to two servers, confirmed on each, ends %v", got.GetState())
	}

	https := propose(t, c, "Open https", ruleOn(hz1.id.ServerID, "https", 443))
	ssh := propose(t, c, "Open ssh", ruleOn(hz1.id.ServerID, "ssh", 22))
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: https.GetId()}); err != nil {
		t.Fatal(err)
	}
	wait := waitingFor(t, c, https.GetId())
	_, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: ssh.GetId()})
	if err == nil || !strings.Contains(err.Error(), "this server's firewall") {
		t.Errorf("a second change while one waits = %v, want it busy", err)
	}
	if _, err := c.ConfirmChange(t.Context(), confirmation(https.GetId(), wait)); err != nil {
		t.Fatal(err)
	}
}

// A change to two servers runs each server's firewall steps together, so a
// server's timer covers its own steps alone, and a person who takes a while to
// test one server loses nothing on another: the change ends with both holding
// all of it (ADR 0052).
func TestEachServersFirewallStepsRunTogether(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	x, tx := f.addFirewallServer(t, "hz-1", time.Minute)
	y, ty := f.addFirewallServer(t, "hz-2", time.Minute)
	tables := map[string]*table{x.id.ServerID: tx, y.id.ServerID: ty}
	c := changeClient(b, b.origin)

	open := propose(t, c, "Open 8080", ruleOn(x.id.ServerID, "old", 8080), ruleOn(y.id.ServerID, "old", 8080))
	w := watch(t, c, open.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: open.GetId()}); err != nil {
		t.Fatal(err)
	}
	var done []string
	for range 2 {
		wait := waitingFor(t, c, open.GetId(), done...)
		if _, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait)); err != nil {
			t.Fatal(err)
		}
		done = append(done, wait.GetServerId())
	}
	waitWatch(t, w)

	del := func(server, name string) *dockwellv1.Edit {
		return &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: string(firewall.Kind), Scope: server, Name: name}, Delete: true}
	}
	move := propose(t, c, "Move 8080 to 9090",
		del(x.id.ServerID, "old"), del(y.id.ServerID, "old"),
		ruleOn(x.id.ServerID, "new", 9090), ruleOn(y.id.ServerID, "new", 9090))
	w = watch(t, c, move.GetId())
	// Deleting an allow may lock you out, so the plan asks for its fingerprint.
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: move.GetId(), Fingerprint: move.GetPlan().GetFingerprint()}); err != nil {
		t.Fatal(err)
	}
	// Each server waits once it has run all its steps, and before the other
	// has run any: deletes don't wait for every server's builds.
	done = nil
	for range 2 {
		wait := waitingFor(t, c, move.GetId(), done...)
		for server, tbl := range tables {
			want := "rule old"
			if server == wait.GetServerId() || slices.Contains(done, server) {
				want = "rule new"
			}
			if got := strings.Join(tbl.rules(), " "); got != want {
				t.Errorf("as %s waits, %s holds %q, want %q", wait.GetServerId(), server, got, want)
			}
		}
		if _, err := c.ConfirmChange(t.Context(), confirmation(move.GetId(), wait)); err != nil {
			t.Fatal(err)
		}
		done = append(done, wait.GetServerId())
	}
	if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Errorf("the change ends %v: %s", got.GetState(), got.GetError())
	}
}

// The person confirms the first server and goes away: the second's timer runs
// out, the change fails, and its rollback takes the first server back too.
func TestASecondServerThatTimesOutTakesTheFirstBack(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	// The first server's confirmation comes at once; the second's never does.
	x, tx := f.addFirewallServer(t, "hz-1", 3*time.Second)
	y, ty := f.addFirewallServer(t, "hz-2", 3*time.Second)
	c := changeClient(b, b.origin)
	both := propose(t, c, "Open 8080 on both", ruleOn(x.id.ServerID, "web", 8080), ruleOn(y.id.ServerID, "web", 8080))
	w := watchConfirm(t, c, both.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: both.GetId()}); err != nil {
		t.Fatal(err)
	}
	first := w.next()
	if _, err := c.ConfirmChange(t.Context(), confirmation(both.GetId(), first)); err != nil {
		t.Fatal(err)
	}
	got := w.end().last()
	if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED || !strings.Contains(got.GetError(), "Nobody confirmed the change") {
		t.Errorf("the change ends %v: %s", got.GetState(), got.GetError())
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && len(tx.rules())+len(ty.rules()) > 0 {
		time.Sleep(20 * time.Millisecond)
	}
	if len(tx.rules())+len(ty.rules()) > 0 {
		t.Errorf("after the rollback the servers hold %v and %v", tx.rules(), ty.rules())
	}
}

// A rule that would close SSH while nobody's SSH session says whose address to
// keep is refused when it's planned, and so is one that would deny the control
// plane's own port.
func TestARuleThatWouldCutAccessIsRefused(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testARuleThatWouldCutAccessIsRefused)
}

func testARuleThatWouldCutAccessIsRefused(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	srv, _ := f.addFirewallServer(t, "hz-1", time.Minute)
	srv.access.(*access.Manager).Pins = func(context.Context) (access.Pins, error) {
		return access.Pins{SSHPorts: []uint16{22}, Own: []uint16{7600}}, nil
	}
	c := changeClient(b, b.origin)
	deny := func(name string, port uint32) *dockwellv1.Edit {
		return &dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(firewall.Kind), Scope: srv.id.ServerID, Name: name},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallRule{FirewallRule: &resourcev1.FirewallRule{
				Port: port, Action: resourcev1.FirewallAction_FIREWALL_ACTION_DENY,
			}}},
		}
	}
	for port, want := range map[uint32]string{22: "nobody is signed in to this server over SSH", 7600: "which the control plane on this server listens on"} {
		_, err := c.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Close it", Edits: []*dockwellv1.Edit{deny("close", port)}}))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("denying %d = %v, want it refused, saying %q", port, err, want)
		}
	}
	policy := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(firewall.PolicyKind), Scope: srv.id.ServerID, Name: firewall.PolicyName},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallPolicy{FirewallPolicy: &resourcev1.FirewallPolicy{DenyEverythingElse: true}}},
	}
	if _, err := c.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{Summary: "Close the rest", Edits: []*dockwellv1.Edit{policy}})); err == nil || !strings.Contains(err.Error(), "or add a rule that allows SSH's port") {
		t.Errorf("deny everything else with no SSH session = %v", err)
	}
}

// A change's firewall steps run after its other builds and before its deletes,
// so nothing is removed before the server waits for its confirmation: a change
// nobody confirms rolls back with what it would have removed still there
// (ADR 0052).
func TestFirewallStepsRunBeforeDeletes(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addServer(t, true)
	c := changeClient(b, b.origin)
	if got := apply(t, c, propose(t, c, "Run web", webEdit("nginx:1.27", nil))); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("running web: %v", got.GetState())
	}
	swap := propose(t, c, "Swap web for a rule", &dockwellv1.Edit{Resource: &dockwellv1.ResourceRef{Kind: "container", Name: "web"}, Delete: true}, ruleEdit("http", 80))
	w := watch(t, c, swap.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: swap.GetId(), Fingerprint: swap.GetPlan().GetFingerprint()}); err != nil {
		t.Fatal(err)
	}
	got := waitWatch(t, w).last()
	if got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("the swap ends %v: %s", got.GetState(), got.GetError())
	}
	var rule, web *dockwellv1.StepProgress
	for _, s := range got.GetSteps() {
		switch s.GetResource().GetName() {
		case "http":
			rule = s
		case "web":
			web = s
		}
	}
	if rule == nil || web == nil {
		t.Fatalf("steps %v", got.GetSteps())
	}
	if rule.GetFinishTime().AsTime().After(web.GetStartTime().AsTime()) {
		t.Errorf("web's delete started at %v, before the rule's step ended at %v", web.GetStartTime().AsTime(), rule.GetFinishTime().AsTime())
	}
}

// saysRolledBack is a server that answers every confirmation with "rolled
// back", as one does whose timer ran out as the confirmation was on its way.
type saysRolledBack struct{ agent.AccessConfirmer }

func (saysRolledBack) Confirm(context.Context, string) resource.AccessVerdict {
	return resource.AccessRolledBack
}

// A confirmation the server answers with "rolled back" isn't read as kept: the
// person hears that the server put its firewall back, and the change isn't
// confirmed.
func TestARolledBackVerdictIsntReadAsKept(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	srv, tbl := f.addFirewallServer(t, "hz-1", 2*time.Second, func(s *testServer) { s.access = saysRolledBack{s.access} })
	c := changeClient(b, b.origin)
	open := propose(t, c, "Open http", ruleOn(srv.id.ServerID, "http", 80))
	w := watchConfirm(t, c, open.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: open.GetId()}); err != nil {
		t.Fatal(err)
	}
	wait := w.next()
	res, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait))
	if reasonOf(err) != "rolled_back" || res != nil {
		t.Errorf("a confirmation the server answered rolled back = %v, %v, want rolled_back", res, err)
	}
	// Nothing kept it, so the server's own timer puts the firewall back.
	if got := w.end().last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_FAILED {
		t.Errorf("the change ends %v", got.GetState())
	}
	if rules := tbl.rules(); len(rules) != 0 {
		t.Errorf("the table holds %v", rules)
	}
}

// The session a change was applied in is kept in memory, so a control plane
// that restarts inside the timer knows nobody who may confirm it: a
// confirmation is refused, and the server puts its firewall back on its own.
func TestNobodyConfirmsAfterTheControlPlaneRestarts(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	srv, tbl := f.addFirewallServer(t, "hz-1", 3*time.Second)
	c := changeClient(b, b.origin)
	open := propose(t, c, "Open http", ruleOn(srv.id.ServerID, "http", 80))
	w := watchConfirm(t, c, open.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: open.GetId()}); err != nil {
		t.Fatal(err)
	}
	wait := w.next()
	if got := tbl.rules(); len(got) != 1 {
		t.Fatalf("while it waits the table holds %v", got)
	}
	_, letIn := f.restart(t, func(*Server) {})
	letIn()
	var err error
	for up := time.Now().Add(10 * time.Second); time.Now().Before(up); time.Sleep(50 * time.Millisecond) {
		// It listens again a moment after it starts.
		if _, err = c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait)); connect.CodeOf(err) != connect.CodeUnavailable {
			break
		}
	}
	if r := reasonOf(err); r != "not_yours" && r != "not_waiting" {
		t.Errorf("a confirmation after the control plane restarted = %v, want not_yours or not_waiting", err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for len(tbl.rules()) != 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if got := tbl.rules(); len(got) != 0 {
		t.Errorf("after the timer the table still holds %v", got)
	}
}

// A server's firewall is the whole server's: a developer can't plan a rule or
// the policy by name, whatever projects they hold, and neither can their API
// token (ADR 0049).
func TestADeveloperCantPlanAFirewallKind(t *testing.T) {
	t.Parallel()
	s := newReachStand(t, store.SQLite)
	token := createToken(t, s.b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_WRITE)
	script := changeClient(bearer{token: token, rt: s.b.client.Transport}, s.b.origin)
	s.hold(in(s.blogID, store.RoleDeveloper), in(s.defaultID, store.RoleDeveloper))
	policyEdit := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "firewall.policy", Scope: s.server, Name: "default"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallPolicy{FirewallPolicy: &resourcev1.FirewallPolicy{DenyEverythingElse: true}}},
	}
	for name, edit := range map[string]*dockwellv1.Edit{"a rule": ruleOn(s.server, "http", 80), "the policy": policyEdit} {
		req := &dockwellv1.ProposeChangeRequest{Summary: "Change the firewall", Edits: []*dockwellv1.Edit{edit}}
		_, err := s.c.ProposeChange(t.Context(), connect.NewRequest(req))
		needsRole(t, "a developer planning "+name, err)
		_, err = script.ProposeChange(t.Context(), connect.NewRequest(req))
		needsRole(t, "a developer's token planning "+name, err)
	}
}

// The Firewall tab reads Dockwell's own rules and policy for the server, as
// applied, beside what the agent reads.
func TestTheFirewallSaysDockwellsOwnRules(t *testing.T) {
	t.Parallel()
	storetest.Each(t, testTheFirewallSaysDockwellsOwnRules)
}

func testTheFirewallSaysDockwellsOwnRules(t *testing.T, backend store.Backend) {
	f := startFull(t, backend, nil)
	b := signedIn(t, f)
	srv, _ := f.addFirewallServer(t, "hz-1", time.Minute)
	c := changeClient(b, b.origin)
	policy := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: string(firewall.PolicyKind), Scope: srv.id.ServerID, Name: firewall.PolicyName},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallPolicy{FirewallPolicy: &resourcev1.FirewallPolicy{DenyEverythingElse: true}}},
	}
	for _, edit := range []*dockwellv1.Edit{ruleOn(srv.id.ServerID, "http", 80), policy} {
		ch := propose(t, c, "Change the firewall", edit)
		w := watch(t, c, ch.GetId())
		// Deny everything else may cut off access, so it applies with its plan's fingerprint.
		if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()}); err != nil {
			t.Fatal(err)
		}
		wait := waitingFor(t, c, ch.GetId())
		if _, err := c.ConfirmChange(t.Context(), confirmation(ch.GetId(), wait)); err != nil {
			t.Fatal(err)
		}
		waitWatch(t, w)
	}
	fc := dockwellv1connect.NewFirewallServiceClient(b, b.origin, connect.WithProtoJSON())
	got, err := fc.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: srv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	dw := got.Msg.GetFirewall().GetDockwell()
	if rules := dw.GetRules(); len(rules) != 1 || rules[0].GetName() != "http" || rules[0].GetRule().GetPort() != 80 {
		t.Errorf("Dockwell's rules %v", rules)
	}
	if !dw.GetPolicy().GetDenyEverythingElse() || dw.GetWaitingChange() != "" {
		t.Errorf("Dockwell's policy %v, waiting %q", dw.GetPolicy(), dw.GetWaitingChange())
	}

	// A rule whose change waits for its confirmation is said apart from what's
	// confirmed, as the server holds it.
	https := propose(t, c, "Open https", ruleOn(srv.id.ServerID, "https", 443))
	w := watch(t, c, https.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: https.GetId()}); err != nil {
		t.Fatal(err)
	}
	wait := waitingFor(t, c, https.GetId())
	got, err = fc.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: srv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	dw = got.Msg.GetFirewall().GetDockwell()
	if len(dw.GetRules()) != 1 || dw.GetWaitingChange() != https.GetId() || len(dw.GetWaitingRules()) != 2 {
		t.Errorf("while https waits: confirmed %v, waiting %q with %v", dw.GetRules(), dw.GetWaitingChange(), dw.GetWaitingRules())
	}
	if _, err := c.ConfirmChange(t.Context(), confirmation(https.GetId(), wait)); err != nil {
		t.Fatal(err)
	}
	waitWatch(t, w)
}

// saysNotKept is a server that can't keep a change just now, as when it can't
// write what its revert would load once kept.
type saysNotKept struct{ agent.AccessConfirmer }

func (saysNotKept) Confirm(context.Context, string) resource.AccessVerdict {
	return resource.AccessNotKept
}

// A confirmation the server couldn't keep isn't read as kept: the person hears
// the change still waits and why, and it goes on waiting until its time.
func TestAChangeTheServerCouldntKeepStillWaits(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	srv, tbl := f.addFirewallServer(t, "hz-1", 3*time.Second, func(s *testServer) { s.access = saysNotKept{s.access} })
	c := changeClient(b, b.origin)
	open := propose(t, c, "Open http", ruleOn(srv.id.ServerID, "http", 80))
	w := watchConfirm(t, c, open.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: open.GetId()}); err != nil {
		t.Fatal(err)
	}
	wait := w.next()
	res, err := c.ConfirmChange(t.Context(), confirmation(open.GetId(), wait))
	if reasonOf(err) != "not_kept" || res != nil || !strings.Contains(err.Error(), "so it still waits") {
		t.Errorf("a confirmation the server couldn't keep = %v, %v, want not_kept", res, err)
	}
	got, err := c.GetChange(t.Context(), connect.NewRequest(&dockwellv1.GetChangeRequest{Id: open.GetId()}))
	if err != nil || got.Msg.GetChange().GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLYING || len(tbl.rules()) != 1 {
		t.Errorf("after it the change is %v, table %v: %v", got.Msg.GetChange().GetState(), tbl.rules(), err)
	}
}

type ufwPlanFixture struct {
	base *nftables.UFW
	rule *dockwellv1.DockwellFirewallRule
}

func (f ufwPlanFixture) Inspect(context.Context) (*nftables.UFW, []*dockwellv1.DockwellFirewallRule, error) {
	return f.base, []*dockwellv1.DockwellFirewallRule{f.rule}, nil
}

func (ufwPlanFixture) SetUFW(context.Context, *nftables.UFW, bool) error { return nil }

func (ufwPlanFixture) SetUFWBoot(context.Context, string, bool) error { return nil }

func (ufwPlanFixture) CheckUFWRestore(context.Context, *nftables.UFW, map[string]*resourcev1.FirewallRule) error {
	return nil
}

type ufwPlanTimer struct{}

func (ufwPlanTimer) Arm(context.Context, string, time.Duration) error { return nil }
func (ufwPlanTimer) Disarm(context.Context) error                     { return nil }

func TestProposeChangePlansTheImportedUFWRulesTogether(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	evidence := strings.Repeat("a", 64)
	rule := &resourcev1.FirewallRule{
		Port: 22, Protocol: resourcev1.Protocol_PROTOCOL_TCP, Action: resourcev1.FirewallAction_FIREWALL_ACTION_ALLOW,
		Sources: []string{"0.0.0.0/0"},
	}
	s, _ := f.addFirewallServer(t, "ufw-host", time.Minute, func(s *testServer) {
		m := s.access.(*access.Manager)
		m.Pins = func(context.Context) (access.Pins, error) { return access.Pins{SSHPorts: []uint16{22}}, nil }
		m.DeadMan = ufwPlanTimer{}
		m.UFW = ufwPlanFixture{
			base: &nftables.UFW{Evidence: evidence, Imported: []string{"ufw-001"}},
			rule: &dockwellv1.DockwellFirewallRule{Name: "ufw-001", Rule: rule},
		}
	})
	c := changeClient(b, b.origin)
	scope := s.id.ServerID
	change := propose(t, c, "Take over ufw on ufw-host",
		&dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "firewall.rule", Scope: scope, Name: "ufw-001"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallRule{FirewallRule: rule}}, MustCreate: true,
		},
		&dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "firewall.policy", Scope: scope, Name: "default"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallPolicy{FirewallPolicy: &resourcev1.FirewallPolicy{
				DenyEverythingElse: true, UfwEvidence: evidence,
			}}},
		},
	)
	servers := change.GetPlan().GetServers()
	if len(servers) != 1 || len(servers[0].GetSteps()) != 2 ||
		servers[0].GetSteps()[0].GetResource().GetName() != "ufw-001" ||
		servers[0].GetSteps()[1].GetResource().GetKind() != "firewall.policy" {
		t.Fatalf("takeover did not plan its rules before the switch: %v", change.GetPlan())
	}
	if !slices.ContainsFunc(change.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "ufw_takeover" && note.GetNamed() &&
			note.GetResource().GetKind() == "firewall.policy" && strings.Contains(note.GetMessage(), "Podman, LXD or libvirt")
	}) {
		t.Fatalf("takeover did not disclose the forwarding limit: %v", change.GetPlan().GetNotes())
	}
	keep := func(ch *dockwellv1.Change) {
		t.Helper()
		w := watchConfirm(t, c, ch.GetId())
		if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()}); err != nil {
			t.Fatal(err)
		}
		if _, err := c.ConfirmChange(t.Context(), confirmation(ch.GetId(), w.next())); err != nil {
			t.Fatal(err)
		}
		if applied := w.end().last(); applied.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("change did not apply: %v", applied)
		}
	}
	keep(change)
	keep(propose(t, c, "Add later rules", ruleOn(scope, "home", 2443), ruleOn(scope, "agents", 7600), &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "firewall.rule", Scope: scope, Name: "covered-ssh"},
		Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallRule{FirewallRule: rule}}, MustCreate: true,
	}))
	undo, err := c.UndoChange(t.Context(), connect.NewRequest(&dockwellv1.UndoChangeRequest{Id: change.GetId()}))
	if err != nil {
		t.Fatal(err)
	}
	notes := undo.Msg.GetChange().GetPlan().GetNotes()
	if !slices.ContainsFunc(notes, func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "ufw_restore" && note.GetNamed() &&
			note.GetResource().GetKind() == "firewall.policy"
	}) {
		t.Fatalf("Undo did not describe the ufw restore as a structured note: %v", notes)
	}
	if !slices.ContainsFunc(notes, func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "ufw_restore_traffic" && note.GetNamed() && slices.Equal(note.GetNames(), []string{"agents", "home"})
	}) {
		t.Fatalf("Undo did not name the later rules ufw does not cover: %v", notes)
	}
}

func keepFirewallChange(t *testing.T, c dockwellv1connect.ChangeServiceClient, change *dockwellv1.Change) {
	t.Helper()
	w := watchConfirm(t, c, change.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{
		Id: change.GetId(), Fingerprint: change.GetPlan().GetFingerprint(),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ConfirmChange(t.Context(), confirmation(change.GetId(), w.next())); err != nil {
		t.Fatal(err)
	}
	if applied := w.end().last(); applied.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("change did not apply: %v", applied)
	}
}

func (f *fullServer) useConfiguredProxyPorts(s *testServer) {
	m := s.access.(*access.Manager)
	m.Proxied = func() []uint16 {
		control, ports := f.engine.FirewallProxyPorts()
		if control != s.id.ServerID {
			return nil
		}
		out := make([]uint16, len(ports))
		for i, port := range ports {
			out[i] = uint16(port)
		}
		return out
	}
}

func TestPlanAndApplyDenyWithControlProxyExceptions(t *testing.T) {
	f := startFullConfig(t, store.SQLite, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(cfg *Config) {
		cfg.PanelDomain.BehindProxy = tunnelDomain
	})
	b := signedIn(t, f)
	s, _ := f.addFirewallServer(t, "control", time.Minute, f.useConfiguredProxyPorts)
	f.engine.SetControlServer(s.id.ServerID)
	f.engine.SetFirewallProxyPorts([]uint16{8443, 443})
	c := changeClient(b, b.origin)
	edit := ruleOn(s.id.ServerID, "deny-address", 8080)
	rule := edit.Spec.GetFirewallRule()
	rule.Protocol = resourcev1.Protocol_PROTOCOL_UNSPECIFIED
	rule.Action = resourcev1.FirewallAction_FIREWALL_ACTION_DENY
	rule.Sources = []string{"198.51.100.23/32"}
	keepFirewallChange(t, c, propose(t, c, "Block an address on port 8080", edit))
	rule.Port = 0
	rule.ExceptedProxyPorts = []uint32{8123} // The planner must replace caller-supplied exceptions.
	change := propose(t, c, "Block the address across ports", edit)
	want := []uint32{443, 8443}
	if got := change.GetPlan().GetServers()[0].GetSteps()[0].GetStays().GetExceptedProxyPorts(); !slices.Equal(got, want) {
		t.Fatalf("the plan reports proxy exceptions %v, want %v", got, want)
	}
	if !slices.ContainsFunc(change.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_all_ports_except_proxy" &&
			slices.Equal(note.GetNames(), []string{"443/tcp", "8443/tcp"})
	}) {
		t.Fatalf("the widened deny should warn about every port it now covers: %v", change.GetPlan().GetNotes())
	}

	f.engine.SetFirewallProxyPorts([]uint16{443, 9443})
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{
		Id: change.GetId(), Fingerprint: change.GetPlan().GetFingerprint(),
	}); err == nil || !strings.Contains(err.Error(), "TCP port 9443") {
		t.Fatalf("applying the reviewed rule should refuse to block the new proxy port: %v", err)
	}

	// Removing a configured port does not narrow the exceptions in an existing plan.
	f.engine.SetFirewallProxyPorts([]uint16{443})
	keepFirewallChange(t, c, change)
	fw := dockwellv1connect.NewFirewallServiceClient(b, b.origin)
	read, err := fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: s.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	rules := read.Msg.GetFirewall().GetDockwell().GetRules()
	if len(rules) != 1 || !slices.Equal(rules[0].GetExceptedProxyPorts(), want) ||
		!slices.Equal(rules[0].GetRule().GetExceptedProxyPorts(), want) {
		t.Fatalf("the applied rule reports %v, want frozen proxy exceptions %v", rules, want)
	}
	// A request authority is independent of the control server's configured
	// listeners. An unauthenticated request must leave both records alone.
	prior, err := c.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodGet, "/", http.NoBody)
	request.Host = net.JoinHostPort(tunnelDomain, "8123")
	request.RemoteAddr = "127.0.0.1:40000"
	request.Header.Set("X-Forwarded-Proto", "https")
	f.server.api.ServeHTTP(httptest.NewRecorder(), request)
	after, err := c.ListChanges(t.Context(), connect.NewRequest(&dockwellv1.ListChangesRequest{}))
	if err != nil || !proto.Equal(prior.Msg, after.Msg) {
		t.Fatalf("an unauthenticated request changed the plan list: %v", err)
	}
	afterFirewall, err := fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: s.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	afterRules := afterFirewall.Msg.GetFirewall().GetDockwell().GetRules()
	if len(afterRules) != 1 || !proto.Equal(rules[0], afterRules[0]) {
		t.Fatalf("an unauthenticated request changed the installed firewall rule: %v", afterRules)
	}
	f.engine.SetFirewallProxyPorts([]uint16{443, 9443})
	reviewed := propose(t, c, "Update the rule for the newly configured proxy", edit)
	if got := reviewed.GetPlan().GetServers()[0].GetSteps()[0].GetStays().GetExceptedProxyPorts(); !slices.Equal(got, []uint32{443, 9443}) {
		t.Fatalf("a new plan lists %v after the configuration changes", got)
	}
	if !slices.ContainsFunc(reviewed.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_proxy_ports_closed" &&
			slices.Equal(note.GetNames(), []string{"8443/tcp"}) &&
			strings.Contains(note.GetMessage(), "no longer keeps 8443/tcp open") &&
			strings.Contains(note.GetMessage(), "The blocked addresses can't reach 8443/tcp") &&
			strings.Contains(note.GetMessage(), "Add an allow rule for any port you want to keep open")
	}) {
		t.Fatalf("the update plan did not warn that 8443/tcp stops being kept open: %v", reviewed.GetPlan().GetNotes())
	}
	if !slices.ContainsFunc(reviewed.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_proxy_ports_opened" &&
			slices.Equal(note.GetNames(), []string{"9443/tcp"}) &&
			strings.Contains(note.GetMessage(), "now keeps 9443/tcp open")
	}) {
		t.Fatalf("the update plan did not state that 9443/tcp starts being kept open: %v", reviewed.GetPlan().GetNotes())
	}
}

func TestFirewallReportsOutOfDateProxyPorts(t *testing.T) {
	f := startFullConfig(t, store.SQLite, nil, slog.New(slog.DiscardHandler), nil, logapi.Options{}, func(cfg *Config) {
		cfg.PanelDomain.BehindProxy = tunnelDomain
	})
	b := signedIn(t, f)
	controlSrv, _ := f.addFirewallServer(t, "control", time.Minute, f.useConfiguredProxyPorts)
	memberSrv, _ := f.addFirewallServer(t, "worker", time.Minute)
	f.engine.SetControlServer(controlSrv.id.ServerID)
	f.engine.SetFirewallProxyPorts([]uint16{443, 8443})

	c := changeClient(b, b.origin)
	fw := dockwellv1connect.NewFirewallServiceClient(b, b.origin)
	denyOn := func(serverID string) *dockwellv1.Edit {
		edit := ruleOn(serverID, "deny-address", 0)
		rule := edit.Spec.GetFirewallRule()
		rule.Protocol = resourcev1.Protocol_PROTOCOL_UNSPECIFIED
		rule.Action = resourcev1.FirewallAction_FIREWALL_ACTION_DENY
		rule.Sources = []string{"198.51.100.23/32"}
		return edit
	}
	controlEdit := denyOn(controlSrv.id.ServerID)
	udpDeny := ruleOn(controlSrv.id.ServerID, "deny-udp", 0)
	udpDeny.Spec.GetFirewallRule().Protocol = resourcev1.Protocol_PROTOCOL_UDP
	udpDeny.Spec.GetFirewallRule().Action = resourcev1.FirewallAction_FIREWALL_ACTION_DENY
	udpDeny.Spec.GetFirewallRule().Sources = []string{"192.0.2.9/32"}
	allowPort := ruleOn(controlSrv.id.ServerID, "allow-https", 443)
	denyPort := ruleOn(controlSrv.id.ServerID, "deny-8080", 8080)
	denyPort.Spec.GetFirewallRule().Action = resourcev1.FirewallAction_FIREWALL_ACTION_DENY
	denyPort.Spec.GetFirewallRule().Sources = []string{"192.0.2.10/32"}

	keepFirewallChange(t, c, propose(t, c, "Add control firewall rules", controlEdit, udpDeny, allowPort, denyPort))
	keepFirewallChange(t, c, propose(t, c, "Block an address on a member server", denyOn(memberSrv.id.ServerID)))

	ruleByName := func(rules []*dockwellv1.DockwellFirewallRule) map[string]*dockwellv1.DockwellFirewallRule {
		out := make(map[string]*dockwellv1.DockwellFirewallRule, len(rules))
		for _, r := range rules {
			out[r.GetName()] = r
		}
		return out
	}

	// Matching ports are not reported as out of date, and ineligible rules on the control server are never flagged.
	read, err := fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: controlSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	byName := ruleByName(read.Msg.GetFirewall().GetDockwell().GetRules())
	if r := byName["deny-address"]; r == nil || r.GetExceptedProxyPortsOutOfDate() || !slices.Equal(r.GetCurrentProxyPorts(), []uint32{443, 8443}) {
		t.Fatalf("matching rule = %+v, want not out of date with current [443 8443]", r)
	}
	for _, name := range []string{"deny-udp", "allow-https", "deny-8080"} {
		if r := byName[name]; r == nil || r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
			t.Fatalf("ineligible rule %s = %+v, want not out of date and empty current", name, r)
		}
	}

	// Changing the control server's public ports marks only the eligible address deny out of date.
	f.engine.SetFirewallProxyPorts([]uint16{443})
	read, err = fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: controlSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	byName = ruleByName(read.Msg.GetFirewall().GetDockwell().GetRules())
	if r := byName["deny-address"]; r == nil || !r.GetExceptedProxyPortsOutOfDate() ||
		!slices.Equal(r.GetExceptedProxyPorts(), []uint32{443, 8443}) ||
		!slices.Equal(r.GetCurrentProxyPorts(), []uint32{443}) {
		t.Fatalf("stale rule = %+v, want out of date with recorded [443 8443] and current [443]", r)
	}
	for _, name := range []string{"deny-udp", "allow-https", "deny-8080"} {
		if r := byName[name]; r == nil || r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
			t.Fatalf("ineligible rule %s became stale: %+v", name, r)
		}
	}

	// Clearing all public ports still marks the rule out of date with an empty current list.
	f.engine.SetFirewallProxyPorts(nil)
	read, err = fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: controlSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if r := ruleByName(read.Msg.GetFirewall().GetDockwell().GetRules())["deny-address"]; r == nil || !r.GetExceptedProxyPortsOutOfDate() || len(r.GetCurrentProxyPorts()) != 0 {
		t.Fatalf("rule with empty current ports = %+v, want out of date with empty current list", r)
	}

	// A member server's address deny without recorded ports is unaffected by the control server's ports.
	f.engine.SetFirewallProxyPorts([]uint16{443})
	memberRead, err := fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: memberSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	memberRules := memberRead.Msg.GetFirewall().GetDockwell().GetRules()
	if len(memberRules) != 1 || memberRules[0].GetExceptedProxyPortsOutOfDate() || len(memberRules[0].GetCurrentProxyPorts()) != 0 {
		t.Fatalf("member rule = %+v, want not out of date", memberRules)
	}

	// Planning an update while the ports change again marks the waiting rule out of date before Keep.
	update := propose(t, c, "Update kept-open ports", controlEdit)
	if !slices.ContainsFunc(update.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_proxy_ports_closed" && slices.Equal(note.GetNames(), []string{"8443/tcp"})
	}) {
		t.Fatalf("expected closed proxy port note in %v", update.GetPlan().GetNotes())
	}
	if slices.ContainsFunc(update.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_proxy_ports_opened"
	}) {
		t.Fatalf("did not expect opened proxy port note in %v", update.GetPlan().GetNotes())
	}
	// Apply and wait for the firewall timer so the updated rule sits in waiting_rules, then change configured ports.
	w := watchConfirm(t, c, update.GetId())
	if _, err := applyChange(t, c, &dockwellv1.ApplyChangeRequest{
		Id: update.GetId(), Fingerprint: update.GetPlan().GetFingerprint(),
	}); err != nil {
		t.Fatal(err)
	}
	pending := w.next()
	f.engine.SetFirewallProxyPorts([]uint16{443, 9443})
	waitingRead, err := fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: controlSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if wr := ruleByName(waitingRead.Msg.GetFirewall().GetDockwell().GetWaitingRules())["deny-address"]; wr == nil ||
		!wr.GetExceptedProxyPortsOutOfDate() || !slices.Equal(wr.GetCurrentProxyPorts(), []uint32{443, 9443}) {
		t.Fatalf("waiting rule = %+v, want out of date with current [443 9443]", wr)
	}
	// Restore [443] before confirming so the kept rule matches.
	f.engine.SetFirewallProxyPorts([]uint16{443})
	if _, err := c.ConfirmChange(t.Context(), confirmation(update.GetId(), pending)); err != nil {
		t.Fatal(err)
	}
	if applied := w.end().last(); applied.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("change did not apply: %v", applied)
	}
	read, err = fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: controlSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if r := ruleByName(read.Msg.GetFirewall().GetDockwell().GetRules())["deny-address"]; r == nil || r.GetExceptedProxyPortsOutOfDate() || !slices.Equal(r.GetExceptedProxyPorts(), []uint32{443}) {
		t.Fatalf("updated rule = %+v, want matching [443] and not out of date", r)
	}

	// A rule with recorded ports left on a former control server is flagged with an empty current list,
	// and planning its update warns that the previously kept-open ports will close.
	f.engine.SetControlServer(memberSrv.id.ServerID)
	formerRead, err := fw.GetServerFirewall(t.Context(), connect.NewRequest(&dockwellv1.GetServerFirewallRequest{ServerId: controlSrv.id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if r := ruleByName(formerRead.Msg.GetFirewall().GetDockwell().GetRules())["deny-address"]; r == nil ||
		!r.GetExceptedProxyPortsOutOfDate() || !slices.Equal(r.GetExceptedProxyPorts(), []uint32{443}) || len(r.GetCurrentProxyPorts()) != 0 {
		t.Fatalf("former control rule = %+v, want out of date with recorded [443] and empty current", r)
	}
	formerPlan := propose(t, c, "Clear kept-open ports on former control server", controlEdit)
	if !slices.ContainsFunc(formerPlan.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_proxy_ports_closed" &&
			slices.Equal(note.GetNames(), []string{"443/tcp"}) &&
			strings.Contains(note.GetMessage(), "no longer keeps 443/tcp open") &&
			strings.Contains(note.GetMessage(), "Add an allow rule")
	}) {
		t.Fatalf("former control update plan missing closed note: %v", formerPlan.GetPlan().GetNotes())
	}
}

func TestFirewallPlanChecksIntermediateSSHAccess(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	s, tbl := f.addFirewallServer(t, "ssh-host", time.Minute, func(s *testServer) {
		m := s.access.(*access.Manager)
		m.Pins = func(context.Context) (access.Pins, error) {
			return access.Pins{SSHPorts: []uint16{22, 2222}}, nil
		}
	})
	c := changeClient(b, b.origin)
	scope := s.id.ServerID
	policy := &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Kind: "firewall.policy", Scope: scope, Name: "default"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_FirewallPolicy{
			FirewallPolicy: &resourcev1.FirewallPolicy{DenyEverythingElse: true},
		}},
	}
	first := ruleOn(scope, "ssh-first", 22)
	second := ruleOn(scope, "ssh-second", 2222)
	initial := propose(t, c, "Keep both SSH ports open", policy, first, second)
	steps := initial.GetPlan().GetServers()[0].GetSteps()
	if got := steps[0].GetResource().GetName(); got != "ssh-first" {
		t.Fatalf("first step = %q, want ssh-first before enabling the deny policy", got)
	}
	if !slices.ContainsFunc(initial.GetPlan().GetNotes(), func(note *dockwellv1.PlanNote) bool {
		return note.GetReason() == "firewall_access_order"
	}) {
		t.Fatal("the plan did not explain the order")
	}
	keepFirewallChange(t, c, initial)
	_, err := c.ProposeChange(t.Context(), connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Swap SSH allow rules",
		Edits:   []*dockwellv1.Edit{ruleOn(scope, "ssh-first", 2222), ruleOn(scope, "ssh-second", 22)},
	}))
	if err == nil || !strings.Contains(err.Error(), "firewall step for ssh-first") || !strings.Contains(err.Error(), "add a rule that allows SSH") {
		t.Fatalf("planning an unsafe SSH step: %v", err)
	}
	if got := tbl.rules(); !slices.Equal(got, []string{"rule ssh-first", "rule ssh-second"}) {
		t.Fatalf("planning changed the firewall: %v", got)
	}
	// The policy deletion has to run before the edit even though the apply
	// queue normally collects deletions after updates.
	relax := propose(t, c, "Remove the default deny and change the allow",
		ruleOn(scope, "ssh-first", 8080), &dockwellv1.Edit{Resource: policy.Resource, Delete: true})
	if got := relax.GetPlan().GetServers()[0].GetSteps()[0].GetResource().GetName(); got != "default" {
		t.Fatalf("first step = %q, want the widening policy deletion", got)
	}
	keepFirewallChange(t, c, relax)
}
