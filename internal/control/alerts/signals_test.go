// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/checks"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/control/publish"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// standing is a runner's checks as a test sets them.
type standing []checks.Status

func (s standing) Statuses() []checks.Status { return s }
func (standing) Loaded() bool                { return true }

// A check that's down says what its newest failed run said: not a run that
// couldn't start, nor a pass on its way back up.
func TestADownCheckQuotesItsNewestFailedRun(t *testing.T) {
	spec := &resourcev1.AlertCheck{Address: "https://shop.example.com/", DownAfter: 2}
	run := func(ok, skipped bool, said string) *dockwellv1.AlertCheckRun {
		return &dockwellv1.AlertCheckRun{Time: timestamppb.New(t0), Ok: ok, Skipped: skipped, Said: said}
	}
	s := &signals{e: &Evaluator{Checks: standing{{
		ID: "chk_1", Name: "shop", Spec: spec, State: dockwellv1.AlertCheckState_ALERT_CHECK_STATE_DOWN, Since: t0,
		Runs: []*dockwellv1.AlertCheckRun{
			run(true, false, ""),
			run(false, true, "skipped: every slot was taken"),
			run(false, false, "502, outside 200 to 399"),
			run(false, false, "no answer within 10s"),
		},
	}}}}
	got := s.checksDown()
	if len(got) != 1 || got[0].verdict != holds || !strings.Contains(got[0].detail, ": 502, outside 200 to 399, 2 runs in a row") {
		t.Errorf("a down check says %+v", got)
	}
}

// What each state of a check says of its alert (ADR 0066): failing and unreadable
// keep what's open, and only up clears it.
func TestWhatEachStateOfACheckSaysOfItsAlert(t *testing.T) {
	spec := &resourcev1.AlertCheck{Address: "https://shop.example.com/"}
	for _, tc := range []struct {
		name    string
		status  checks.Status
		verdict verdict
	}{
		{"up", checks.Status{State: dockwellv1.AlertCheckState_ALERT_CHECK_STATE_UP}, fine},
		{"down", checks.Status{State: dockwellv1.AlertCheckState_ALERT_CHECK_STATE_DOWN}, holds},
		{"failing", checks.Status{State: dockwellv1.AlertCheckState_ALERT_CHECK_STATE_FAILING}, nearly},
		{"waiting", checks.Status{State: dockwellv1.AlertCheckState_ALERT_CHECK_STATE_WAITING}, unknown},
		{"up when last read, unreadable now", checks.Status{State: dockwellv1.AlertCheckState_ALERT_CHECK_STATE_UP, Problem: checks.Unreadable}, unknown},
	} {
		tc.status.ID, tc.status.Spec = "chk_1", spec
		s := &signals{e: &Evaluator{Checks: standing{tc.status}}}
		if got := s.checksDown(); len(got) != 1 || got[0].verdict != tc.verdict {
			t.Errorf("%s: %+v, want %v", tc.name, got, tc.verdict)
		}
	}
}

// A catalog source that follows a branch holds its alert while the last look left
// it short of the branch's commit, from the first look that failed; one at its
// branch's commit clears it, and one not looked at since a start keeps what's open
// (ADR 0077).
func TestWhatAFollowingCatalogSaysOfItsAlert(t *testing.T) {
	since := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	s := &signals{e: &Evaluator{Catalogs: func(context.Context) []Following {
		return []Following{
			{Name: "community", Branch: "main", Looked: true, Problem: "None of the entries at 89abcdef0123 pass Dockwell's checks. It stays at 0123456789ab.", Since: since},
			{Name: "dockwell", Branch: "main", Looked: true},
			{Name: "fresh", Branch: "main"},
		}
	}}}
	got := s.catalogsStuck(t.Context())
	if len(got) != 3 {
		t.Fatalf("findings: %+v", got)
	}
	if got[0].verdict != holds || !got[0].since.Equal(since) || got[0].title != "The catalog community can't follow main" ||
		!strings.Contains(got[0].detail, "It stays at 0123456789ab. What it offers stays as it was") || got[0].path != "/catalog/sources" {
		t.Errorf("a stuck catalog: %+v", got[0])
	}
	if got[1].verdict != fine || got[2].verdict != unknown {
		t.Errorf("a catalog at its branch: %v; one not looked at: %v", got[1].verdict, got[2].verdict)
	}
	if (&signals{e: &Evaluator{}}).catalogsStuck(t.Context()) != nil {
		t.Error("with no follower, it watched something")
	}
}

// A key a server that went had, whose revocation fails, holds an alert of a failed
// certificate that names the server and says why, from when it began to fail; one
// waiting its turn is fine, and one revoked, gone from the list, resolves (ADR 0090).
func TestAKeyThatIsntRevokedSaysSo(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	now := time.Date(2026, 11, 13, 9, 0, 0, 0, time.UTC)
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.CreateServer(t.Context(), store.Server{ID: "srv_2", Name: "hz-2", CreatedAt: now, CertSerial: "x", CertNotAfter: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	s := &signals{e: &Evaluator{DB: db, Revocations: func(context.Context) ([]Revocation, error) {
		return []Revocation{
			{Serial: "aa", Names: []string{"*.example.com"}, Servers: []string{"srv_2"}, Message: "The CA answered 503: down for upkeep.", Since: now},
			{Serial: "bb", Names: []string{"api.example.com"}, Servers: []string{"srv_2"}},
		}, nil
	}}}
	got, err := s.revocations(t.Context())
	if err != nil || len(got) != 2 {
		t.Fatalf("findings: %+v, %v", got, err)
	}
	if f := got[0]; f.verdict != holds || !f.since.Equal(now) || f.thing != "revoke:aa" || f.title != "The key hz-2 had for *.example.com isn't revoked" ||
		!strings.Contains(f.detail, "down for upkeep. Until it is, a copy of it still works") || !strings.Contains(f.detail, "check the CA's status") ||
		strings.Contains(f.detail, "DNS") || f.facts.Server != "hz-2" {
		t.Errorf("a failing revocation: %+v", f)
	}
	if got[1].verdict != fine {
		t.Errorf("a revocation waiting its turn: %v", got[1].verdict)
	}
	if out, err := (&signals{e: &Evaluator{}}).revocations(t.Context()); out != nil || err != nil {
		t.Errorf("with no certificates, it watched %v, %v", out, err)
	}
}

// An edit made in Cloudflare that a write of Dockwell's replaced raises the domain
// alert once, naming the tunnel and what Dockwell added (the review's M5).
func TestAnEditReplacedAtCloudflareIsSaid(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	now := time.Date(2026, 11, 17, 9, 0, 0, 0, time.UTC)
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.RecordEvent(t.Context(), store.Event{
			ID: "evt_race", At: now.Add(-time.Minute), Actor: "dockwell", Action: publish.ActionReplaced, Subject: "rte_1",
			Detail: `{"provider":"cloudflare","target":"web-1","name":"*.example.com","action":6,"version":9,"read_version":7}`,
		})
	}); err != nil {
		t.Fatal(err)
	}
	s := &signals{e: &Evaluator{DB: db}, now: now}
	got, err := s.unpublished(t.Context(), rule{id: "alr_1"})
	if err != nil || len(got) != 1 {
		t.Fatalf("findings: %+v, %v", got, err)
	}
	if f := got[0]; f.verdict != holds || f.thing != "cloudflare-edit:evt_race" || f.title != "An edit to the tunnel web-1 in Cloudflare was replaced" ||
		!strings.Contains(f.detail, "Make the edit again in Cloudflare") {
		t.Errorf("the finding: %+v", f)
	}
}

func TestReplicaAlertsIdentifyTheDiskAndPendingFence(t *testing.T) {
	held := int64(100 << 20)
	limit := uint32(128)
	replicas := []ReplicaReading{
		{DatabaseID: "svc_db", ReplicaID: "dbr_slot", ServerID: "srv_replica", Database: "db", Primary: "primary example", Replica: "replica example", State: "broken", WalLimitMiB: &limit, RetainedWAL: &held},
		{DatabaseID: "svc_db", ReplicaID: "dbr_retired", ServerID: "srv_old", Database: "db", Replica: "old example", State: "fence_pending"},
	}
	rule := rule{spec: &resourcev1.AlertRule{Condition: resourcev1.AlertRule_CONDITION_DATABASE_REPLICA}}
	read := func() []finding {
		t.Helper()
		s := &signals{e: &Evaluator{Replicas: func(context.Context) ([]ReplicaReading, error) { return replicas, nil }}}
		found, err := s.databaseReplicas(t.Context(), rule)
		if err != nil || len(found) != 2 {
			t.Fatalf("replica findings = %v, %v", found, err)
		}
		return found
	}
	found := read()
	if f := found[0]; f.verdict != holds || f.facts.Variant != "slot_wal" || !strings.Contains(f.title, "primary example's WAL disk") ||
		!strings.Contains(f.title, "replica example") || !strings.Contains(f.detail, "Remove the replica") {
		t.Errorf("high retained WAL alert = %+v", f)
	}
	if f := found[1]; f.verdict != holds || f.title != "Old primary on old example not fenced yet" {
		t.Errorf("pending fence alert = %+v", f)
	}
	replicas[1].State = "retired"
	if f := read()[1]; f.verdict != fine {
		t.Errorf("completed fence did not resolve the alert: %+v", f)
	}
	limit = 0
	if f := read()[0]; f.facts.Variant != "slot_wal" {
		t.Errorf("retained WAL with a zero cap should still warn: %+v", f)
	}
}

func TestReplicaFenceAlertResolvesWithTheReasonWhenServerLosesAccess(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		row := ReplicaReading{DatabaseID: "svc_db", ReplicaID: "dbr_old", ServerID: "srv_old", Database: "db", Replica: "old example", State: "fence_pending"}
		e := &Evaluator{DB: db, Replicas: func(context.Context) ([]ReplicaReading, error) { return []ReplicaReading{row}, nil }}
		e.init()
		r := rule{id: "alr_replica", spec: &resourcev1.AlertRule{Condition: resourcev1.AlertRule_CONDITION_DATABASE_REPLICA, Duration: "2m"}}
		read := func() []finding {
			t.Helper()
			s := &signals{e: e}
			found, err := s.databaseReplicas(ctx, r)
			if err != nil {
				t.Fatal(err)
			}
			return found
		}
		e.judge(r, read(), nil, t0, false)
		openedAt := t0.Add(2 * time.Minute)
		open, _ := e.judge(r, read(), nil, openedAt, false)
		if len(open) != 1 {
			t.Fatalf("pending fence opened %d alerts", len(open))
		}
		if err := e.write(ctx, open, nil, openedAt); err != nil {
			t.Fatal(err)
		}
		row.State = "fence_revoked"
		now := openedAt.Add(time.Second)
		_, resolved := e.judge(r, read(), open, now, false)
		if len(resolved) != 1 {
			t.Fatalf("access revoked, got %d resolutions", len(resolved))
		}
		if err := e.write(ctx, nil, resolved, now); err != nil {
			t.Fatal(err)
		}
		if err := db.View(ctx, func(tx *store.Tx) error {
			a, err := tx.GetAlert(ctx, open[0].ID)
			if err != nil {
				return err
			}
			if a.ResolvedAt == nil || a.Ended != replicaFenceRetired {
				t.Errorf("alert resolved without its reason: %+v", a)
			}
			message := (Message{Status: "resolved", Alerts: []store.Alert{a}}).Text()
			if !strings.Contains(message, "old example lost access to Dockwell") || !strings.Contains(message, "Stop the old primary on old example") {
				t.Errorf("resolution notification = %q", message)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}

// An app on one server that can't reach its database on another holds, naming the
// app, its server, the database's server and the problem, with Open the app; one
// whose check passes again resolves it (ADR 0134).
func TestAnAppThatCantReachItsDatabase(t *testing.T) {
	rows := []Unreached{{
		Link: "env_APP/db", App: "blog", AppID: "svc_blog", Server: "srv_web", ServerName: "web-1",
		Database: "shared-db", DatabaseServer: "vps-2", Problem: "web-1 has no working path to vps-2",
	}}
	s := &signals{e: &Evaluator{Unreached: func() []Unreached { return rows }}}
	found := s.unreached()
	if len(found) != 1 || found[0].verdict != holds || found[0].title != "blog on web-1 can't reach its database" ||
		found[0].detail != "shared-db on vps-2: web-1 has no working path to vps-2." ||
		found[0].subjectID != "svc_blog" || found[0].serverID != "srv_web" || found[0].facts.Where != "shared-db · vps-2" {
		t.Fatalf("a failing link: %+v", found)
	}
	rows[0].OK = true
	if f := s.unreached(); len(f) != 1 || f[0].verdict != fine || f[0].thing != found[0].thing {
		t.Fatalf("a link that answers again: %+v", f)
	}
	// Where the app is on a fleet route, what fleet ingress does, as its rule,
	// which stays true while the alert is open (ADR 0134, the review's L3).
	rows[0].OK, rows[0].Fleet = false, true
	if f := s.unreached(); f[0].detail != "shared-db on vps-2: web-1 has no working path to vps-2. Fleet ingress sends blog's requests to its replicas that reach shared-db where an ingress can reach one of them, and still sends them here where it can't." {
		t.Fatalf("an app on a fleet route: %q", f[0].detail)
	}
}

// U2: a name dropped from a reissued shared certificate raises
// CONDITION_CERTIFICATE_FAILED naming the dropped domain and certificate; when
// the name is issued again, it leaves the list so any open alert resolves.
func TestADroppedCertificateNameRaisesCertificateFailedAlert(t *testing.T) {
	s := &signals{e: &Evaluator{DroppedCertificates: func(context.Context) ([]DroppedCertificate, error) {
		return []DroppedCertificate{{
			Holder:  "crt_wild",
			Name:    "example-wild",
			Dropped: []string{"*.example.com"},
			Message: "Issued without *.example.com: DNS-01 authorization failed",
		}}, nil
	}}}
	got, err := s.droppedCertificates(t.Context())
	if err != nil || len(got) != 1 {
		t.Fatalf("droppedCertificates = (%+v, %v), want 1 finding", got, err)
	}
	f := got[0]
	if f.verdict != holds || f.thing != "cert-dropped:crt_wild:*.example.com" || f.subjectID != "crt_wild" ||
		f.subjectName != "*.example.com" || f.path != "/domains" ||
		f.title != "*.example.com was dropped from certificate example-wild" ||
		!strings.Contains(f.detail, "Issued without *.example.com") {
		t.Fatalf("unexpected dropped certificate finding: %+v", f)
	}
	if out, err := (&signals{e: &Evaluator{}}).droppedCertificates(t.Context()); out != nil || err != nil {
		t.Fatalf("with nil DroppedCertificates: (%+v, %v)", out, err)
	}
}

func TestDrainFailingAfterTenMinutes(t *testing.T) {
	db, _ := storetest.Open(t, store.SQLite)
	now := t0
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		return tx.CreateServer(t.Context(), store.Server{ID: "srv_2", Name: "west", CreatedAt: now, CertSerial: "x", CertNotAfter: now.Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	e := evaluator(&now)
	e.DB = db
	e.DrainFailures = func(context.Context) (map[string]string, error) {
		return map[string]string{"drn_one/srv_2": "receiver"}, nil
	}
	r := rule{id: "alr_drain", name: "drain-failing"}
	for _, d := range alert.Defaults() {
		if d.Name == r.name {
			r.spec = d.Rule
		}
	}
	if r.spec.GetCondition() != resourcev1.AlertRule_CONDITION_DRAIN_FAILING {
		t.Fatal("missing default")
	}
	for _, elapsed := range []time.Duration{0, 10*time.Minute - time.Second, 10 * time.Minute} {
		now = t0.Add(elapsed)
		s := &signals{e: e, now: e.Now()}
		results, err := s.of(t.Context(), r)
		if err != nil {
			t.Fatal(err)
		}
		opens, _ := e.judge(r, results, nil, e.Now(), false)
		if elapsed < 10*time.Minute {
			if len(opens) > 0 {
				t.Fatalf("opened after %v", elapsed)
			}
		} else if len(opens) != 1 || opens[0].Thing != "drain:drn_one/srv_2" || opens[0].Title != "receiver cannot send logs on west" {
			t.Fatalf("after ten minutes: %v", opens)
		}
	}
}

func TestControlDrainFailureNeedsNoServer(t *testing.T) {
	e := &Evaluator{DrainFailures: func(context.Context) (map[string]string, error) {
		return map[string]string{"drn_history/": "history"}, nil
	}}
	r := rule{spec: &resourcev1.AlertRule{Condition: resourcev1.AlertRule_CONDITION_DRAIN_FAILING}}
	results, err := (&signals{e: e}).of(t.Context(), r)
	if err != nil || len(results) != 1 || results[0].title != "history cannot send events on the control server" || results[0].subjectID != "drn_history" || results[0].serverID != "" {
		t.Fatal(results, err)
	}
}

func TestAuditDrainAlertIsPrivate(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		ctx := t.Context()
		db, _ := storetest.Open(t, b)
		now := t0
		e := evaluator(&now)
		e.DB = db
		e.DrainFailures = func(context.Context) (map[string]string, error) {
			return map[string]string{"audit:drn_history/": "history"}, nil
		}
		r := rule{id: "alr_drain", name: "drain-failing"}
		for _, d := range alert.Defaults() {
			if d.Name == r.name {
				r.spec = d.Rule
			}
		}
		results, err := (&signals{e: e}).of(ctx, r)
		if err != nil {
			t.Fatal(err)
		}
		e.judge(r, results, nil, now, false)
		now = now.Add(10 * time.Minute)
		opens, _ := e.judge(r, results, nil, now, false)
		if len(opens) != 1 || opens[0].SubjectID != "drn_history" {
			t.Fatal(opens)
		}
		if err := e.write(ctx, opens, nil, now); err != nil {
			t.Fatal(err)
		}
		h := New(e, slog.Default())
		for _, resolved := range []bool{false, true} {
			if resolved {
				if err := e.write(ctx, nil, []resolution{{alert: opens[0]}}, now.Add(time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			for role, want := range map[string]int{store.RoleAdmin: 0, store.RoleOwner: 1} {
				caller := place.WithCaller(ctx, place.Caller{UserID: "usr_a", Grants: []store.Grant{{ProjectID: store.Install, Role: role}}})
				if role == store.RoleAdmin {
					if _, err := h.GetAlertIncident(caller, connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: opens[0].ID})); connect.CodeOf(err) != connect.CodeNotFound {
						t.Errorf("private incident: %v", err)
					}
					if _, err := h.ListAlertDeliveries(caller, connect.NewRequest(&dockwellv1.ListAlertDeliveriesRequest{AlertId: opens[0].ID})); connect.CodeOf(err) != connect.CodeNotFound {
						t.Errorf("private deliveries: %v", err)
					}
				}
				if err := db.View(ctx, func(tx *store.Tx) error {
					f := store.TimelineFilter{Actions: []string{ActionFiring, ActionResolved}, IncludeOwnerEvents: ownerSession(caller)}
					entries, err := tx.Timeline(ctx, store.TimelineQuery{Filter: f})
					expected := want
					if resolved {
						expected *= 2
					}
					if len(entries) != expected {
						t.Errorf("%s sees %d alert events, want %d", role, len(entries), expected)
					}
					return err
				}); err != nil {
					t.Fatal(err)
				}
				list, err := h.ListAlerts(caller, connect.NewRequest(&dockwellv1.ListAlertsRequest{}))
				if err != nil {
					t.Fatal(err)
				}
				if n := len(list.Msg.GetAlerts()); n != want || !resolved && int(list.Msg.GetFiring()) != want {
					t.Errorf("%s sees %d alerts, firing=%d", role, n, list.Msg.GetFiring())
				}
			}
		}
	})
}
