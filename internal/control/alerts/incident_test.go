// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/actors"
	"github.com/dockwell/dockwell/internal/control/health"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

const incidentTestContainer = "aaaaaaaaaaaa" + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

type testIncidentLogs struct {
	page *dockwellv1.ReadLogsResponse
	err  error
	// older is an agent too old to read the lines after firing.
	older bool
}

func (f testIncidentLogs) ReadIncident(_ context.Context, _, _ string, _, _, _ time.Time) (*dockwellv1.ReadLogsResponse, bool, error) {
	return f.page, f.older, f.err
}

func seedIncident(t testing.TB, backend store.Backend, noise int) (*store.DB, *Handler, time.Time, string) {
	t.Helper()
	db, location := storetest.Open(t, backend)
	ctx := t.Context()
	at := t0.Add(31 * time.Second)
	a := store.Alert{
		ID: "alt_app", RuleID: "alr_down", RuleName: "app-down", Thing: "svc:svc_app@srv_example",
		SubjectID: "svc_app", SubjectName: "app", ServerID: "srv_example", OpenedAt: at,
		Title: "app fails its health check", Condition: int32(resourcev1.AlertRule_CONDITION_SERVICE_DOWN),
	}
	if err := db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.CreateServer(ctx, store.Server{ID: a.ServerID, Name: "example", CreatedAt: at.Add(-time.Hour)}); err != nil {
			return err
		}
		if err := tx.OpenAlert(ctx, a); err != nil {
			return err
		}
		if err := record(ctx, tx, ActionFiring, a, at); err != nil {
			return err
		}
		for i := range noise {
			subject := "svc_other"
			if i%3 == 0 {
				subject = a.SubjectID
			}
			if err := tx.RecordEvent(ctx, store.Event{
				ID: fmt.Sprintf("evt_%05d", i), At: at.Add(time.Duration(i-noise/2) * time.Second),
				Actor: "dockwell", Action: health.Action, Subject: subject, Target: a.ServerID,
			}); err != nil {
				return err
			}
		}
		return tx.AddContainerHistoryRows(ctx, []store.ContainerHistoryRow{{
			ServerID: a.ServerID, ContainerID: incidentTestContainer, Tier: store.HistoryMinute, Start: at.Truncate(time.Minute),
			CoveredMs: 1000, CPUSum: 21_000_000, MemorySum: 256_000,
		}})
	}); err != nil {
		t.Fatal(err)
	}

	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		create := func(changeID, resourceID, name string, when time.Time, applied bool) error {
			c := store.Change{
				ID: changeID, State: store.ChangePlanned, Summary: "Deploy " + name, Actor: "cli:planner",
				CreatedAt: when, Plan: []byte("{}"), Servers: []string{a.ServerID},
				Items: []store.ChangeItem{{ResourceID: resourceID, Kind: "service", Scope: "env_demo", Name: name}},
			}
			if changeID == "chg_suspect" {
				c.Plan = []byte(`{"SummaryMessage":{"kind":11,"parts":{"artifact":"nginx:1.27","name":"app"}}}`)
			}
			if err := tx.CreateChange(ctx, c); err != nil || !applied {
				return err
			}
			if err := tx.StartApplying(ctx, c.ID, "cli:operator", "cli", nil, when); err != nil {
				return err
			}
			r, err := tx.AddRevision(ctx, store.NewRevision{
				Kind: "service", Scope: "env_demo", Name: name,
				ID: resourceID, Spec: []byte{0x01}, Change: changeID, At: when,
			})
			if err != nil {
				return err
			}
			if err := tx.PlaceRevision(ctx, resourceID, r.Revision, []string{a.ServerID}, when); err != nil {
				return err
			}
			if err := tx.SetDeploymentState(ctx, store.Deployment{
				ResourceID: resourceID, Revision: r.Revision,
				Server: a.ServerID, State: store.DeploymentLive, UpdatedAt: when,
			}); err != nil {
				return err
			}
			return tx.SetChangeState(ctx, c.ID, store.ChangeApplied, "", time.Time{})
		}
		if err := create("chg_initial", a.SubjectID, "app", at.Add(-time.Hour), true); err != nil {
			return err
		}
		for i := range noise / 5 {
			// A busy app has many older deploys to skip. Some changes belong to
			// another app on the same server.
			resource, name := "svc_app", "app"
			if i%3 == 1 {
				resource, name = "svc_other", "other"
			}
			if err := create(fmt.Sprintf("chg_%05d", i), resource, name, at.Add(-time.Hour-time.Duration(i)*time.Minute), true); err != nil {
				return err
			}
		}
		for i := range min(noise/30, 75) {
			if err := create(fmt.Sprintf("chg_busy_%03d", i), a.SubjectID, "app", at.Add(-20*time.Minute+time.Duration(i)*time.Second), true); err != nil {
				return err
			}
		}
		if err := create("chg_suspect", a.SubjectID, "app", at.Add(-4*time.Minute), true); err != nil {
			return err
		}
		if err := create("chg_elsewhere", "svc_other", "other", at.Add(-2*time.Minute), true); err != nil {
			return err
		}
		return create("chg_draft", a.SubjectID, "app", at.Add(-time.Minute), false)
	}); err != nil {
		t.Fatal(err)
	}

	chunk := &dockwellv1.LogChunk{SourceId: incidentTestContainer[:12]}
	for i := range 40 {
		chunk.Lines = append(chunk.Lines, &dockwellv1.LogLine{
			Time: timestamppb.New(at.Add(time.Duration(i-19) * time.Second)),
			Text: strings.Repeat("a", 200),
		})
	}
	chunk.Lines[18].Level = dockwellv1.LogLevel_LOG_LEVEL_ERROR
	chunk.Lines[18].Text = "ERROR opening socket"
	page := &dockwellv1.ReadLogsResponse{
		Sources: []*dockwellv1.LogSource{{Id: incidentTestContainer[:12], ServerId: a.ServerID, ContainerName: "app-1"}},
		Chunks:  []*dockwellv1.LogChunk{chunk},
	}
	e := &Evaluator{DB: db, Now: func() time.Time { return at.Add(time.Hour) }}
	h := New(e, slog.New(slog.DiscardHandler)).WithIncident(testIncidentLogs{page: page}, func(e *store.Event, names actors.Lookup) *dockwellv1.Event {
		return &dockwellv1.Event{Id: e.ID, Action: e.Action, Actor: names.Actor(e.Actor), Time: timestamppb.New(e.At)}
	})
	return db, h, at, location
}

func TestIncidentEvidence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, h, at, _ := seedIncident(t, backend, 0)
		request := connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_app"})
		get := func() *dockwellv1.GetAlertIncidentResponse {
			t.Helper()
			res, err := h.GetAlertIncident(t.Context(), request)
			if err != nil {
				t.Fatal(err)
			}
			return res.Msg
		}
		got := get()
		if got.GetAlert().GetState() != dockwellv1.AlertState_ALERT_STATE_FIRING || got.GetAlert().GetServerName() != "example" ||
			!got.GetWindowStart().AsTime().Equal(at.Add(-30*time.Minute)) || !got.GetWindowEnd().AsTime().Equal(at.Add(10*time.Minute)) {
			t.Fatalf("incident alert and window = %v, %v to %v", got.GetAlert(), got.GetWindowStart(), got.GetWindowEnd())
		}
		if s := got.GetSuspect(); len(got.GetChanges()) != 1 || s.GetChange().GetChangeId() != "chg_suspect" ||
			s.GetChange().GetActor().GetName() != "operator" || s.GetChange().GetRevision() != 2 || s.GetRollbackRevision() != 1 {
			t.Errorf("incident changes and suspect = %v, %v", got.GetChanges(), s)
		}
		if summary := got.GetSuspect().GetChange().GetSummaryMessage(); summary.GetKind() != dockwellv1.ChangeSummaryKind_CHANGE_SUMMARY_KIND_DEPLOY_APP ||
			summary.GetParts()["artifact"] != "nginx:1.27" || summary.GetParts()["name"] != "app" {
			t.Errorf("incident change summary message = %v", summary)
		}
		if m := got.GetMetrics(); len(m) != 2 || m[0].GetPoints()[0].GetValue() != 21 || m[1].GetPoints()[0].GetValue() != 262144 {
			t.Errorf("incident metrics = %v", m)
		}
		if logs := got.GetLogs(); got.GetLogState() != dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_AVAILABLE ||
			len(logs) != 40 || logs[18].GetLine().GetText() != "ERROR opening socket" {
			t.Errorf("incident log state = %v, %d lines", got.GetLogState(), len(logs))
		}

		if err := db.Revise(t.Context(), func(tx *store.RevisionTx) error {
			for _, c := range []struct {
				id     string
				offset time.Duration
			}{
				{"chg_fix", 25 * time.Minute}, {"chg_later", 26 * time.Minute},
			} {
				if err := incidentTestChange(t.Context(), tx, c.id, store.ChangeApplied, at.Add(c.offset)); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if got := get().GetChangesWhileOpen(); len(got) != 2 || got[0].GetChangeId() != "chg_later" {
			t.Fatalf("changes while firing = %v", got)
		}

		if err := db.Update(t.Context(), func(tx *store.Tx) error {
			resolved := at.Add(25 * time.Minute)
			if err := tx.ResolveAlert(t.Context(), "alt_app", resolved, "", true); err != nil {
				return err
			}
			a, err := tx.GetAlert(t.Context(), "alt_app")
			if err != nil {
				return err
			}
			return record(t.Context(), tx, ActionResolved, a, resolved)
		}); err != nil {
			t.Fatal(err)
		}
		got = get()
		if got.GetAlert().GetState() != dockwellv1.AlertState_ALERT_STATE_RESOLVED ||
			!got.GetWindowStart().AsTime().Equal(at.Add(-30*time.Minute)) ||
			len(got.GetEvents()) != 2 || got.GetEvents()[0].GetAction() != ActionResolved {
			t.Errorf("resolved incident = %v, events %v", got.GetAlert(), got.GetEvents())
		}
		if changes := got.GetChangesWhileOpen(); len(changes) != 1 || changes[0].GetChangeId() != "chg_fix" || got.GetSuspect().GetRollbackRevision() != 0 {
			t.Errorf("resolved changes and suspect = %v, %v", changes, got.GetSuspect())
		}
	})
}

func TestServerIncidentUsesServerEvidence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, h, at, _ := seedIncident(t, backend, 0)
		ctx := t.Context()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.OpenAlert(ctx, store.Alert{
				ID: "alt_disk", RuleID: "alr_disk", RuleName: "disk-full", Thing: "disk:srv_example:/var",
				ServerID: "srv_example", OpenedAt: at, Condition: int32(resourcev1.AlertRule_CONDITION_DISK_FULL),
				Facts: Facts{Where: "/var", Value: 93}.json(),
			}); err != nil {
				return err
			}
			return tx.AddHistoryRows(ctx, []store.HistoryRow{{
				ServerID: "srv_example", Tier: store.HistoryMinute, Start: at.Truncate(time.Minute),
				CoveredMs: 60_000, DiskMax: 940,
			}})
		}); err != nil {
			t.Fatal(err)
		}
		res, err := h.GetAlertIncident(ctx, connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_disk"}))
		if err != nil {
			t.Fatal(err)
		}
		got := res.Msg
		if got.GetServiceId() != "" || got.GetSuspect().GetReason() != dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_SERVER_CHANGE ||
			len(got.GetChanges()) != 2 || got.GetChanges()[1].GetChangeId() != "chg_suspect" || got.GetChanges()[1].GetResourceName() != "app" ||
			got.GetLogState() != dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_APPLICABLE ||
			got.GetAlert().GetWhere() != "/var" || got.GetAlert().GetValue() != 93 {
			t.Errorf("server evidence = %v", got)
		}
		if m := got.GetMetrics(); len(m) != 1 || m[0].GetKind() != dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_DISK_PERCENT ||
			m[0].GetPoints()[0].GetValue() != 94 {
			t.Errorf("disk history = %v", m)
		}
	})
}

func incidentTestChange(ctx context.Context, tx *store.RevisionTx, changeID, state string, at time.Time) error {
	c := store.Change{
		ID: changeID, State: store.ChangePlanned, Summary: changeID, Actor: "cli:planner", CreatedAt: at, Plan: []byte("{}"),
		Items:   []store.ChangeItem{{ResourceID: "svc_app", Kind: "service", Scope: "env_demo", Name: "app"}},
		Servers: []string{"srv_example"},
	}
	if err := tx.CreateChange(ctx, c); err != nil {
		return err
	}
	if err := tx.StartApplying(ctx, changeID, "cli:operator", "cli", nil, at); err != nil {
		return err
	}
	return tx.SetChangeState(ctx, changeID, state, "", time.Time{})
}

func TestIncidentUptimeAndFailedChangeTargets(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, h, at, _ := seedIncident(t, backend, 0)
		ctx := t.Context()
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := incidentTestChange(ctx, tx, "chg_slow", store.ChangeFailed, at.Add(-45*time.Minute)); err != nil {
				return err
			}
			spec, err := proto.Marshal(&resourcev1.Route{Domain: "app.example.com", Path: "/", Service: "app"})
			if err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{
				ID: "rt_app", Kind: string(route.Kind), Scope: "env_demo", Name: "app", Change: "chg_suspect", At: at, Spec: spec,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			for _, a := range []store.Alert{
				{ID: "alt_match", Thing: "check:match", SubjectID: "chk_match", Condition: int32(resourcev1.AlertRule_CONDITION_CHECK_DOWN), Facts: Facts{Where: "app.example.com"}.json()},
				{ID: "alt_external", Thing: "check:external", SubjectID: "chk_external", Condition: int32(resourcev1.AlertRule_CONDITION_CHECK_DOWN), Facts: Facts{Where: "external.example.com"}.json()},
				{ID: "alt_slow", Thing: "change:slow", SubjectID: "chg_slow", Condition: int32(resourcev1.AlertRule_CONDITION_CHANGE_FAILED)},
			} {
				a.RuleID, a.OpenedAt = "alr_example", at
				if err := tx.OpenAlert(ctx, a); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			id, app, change string
			applicable      bool
		}{
			{"alt_match", "svc_app", "chg_suspect", true},
			{"alt_external", "", "", false},
			{"alt_slow", "svc_app", "chg_slow", true},
		} {
			res, err := h.GetAlertIncident(ctx, connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: tt.id}))
			if err != nil {
				t.Fatal(err)
			}
			got := res.Msg
			if got.GetServiceId() != tt.app || got.GetSuspect().GetChange().GetChangeId() != tt.change ||
				got.GetChangesApplicable() != tt.applicable {
				t.Errorf("%s: app %q, changes applicable %t, suspect %v", tt.id, got.GetServiceId(), got.GetChangesApplicable(), got.GetSuspect())
			}
			// The server a failed change or a check's routes name, which the alert itself doesn't.
			if want := map[bool]string{true: "srv_example"}[tt.applicable]; got.GetServerId() != want || got.GetAlert().GetServerId() != "" {
				t.Errorf("%s: evidence server %q, alert server %q", tt.id, got.GetServerId(), got.GetAlert().GetServerId())
			}
			if tt.id == "alt_slow" && (got.GetSuspect().GetReason() != dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_FAILED_CHANGE ||
				!got.GetSuspect().GetChange().GetTime().AsTime().Equal(at.Add(-45*time.Minute))) {
				t.Errorf("failed change = %v", got.GetSuspect())
			}
		}
	})
}

// A route that can't be read costs the uptime check's app match alone, never the
// alert, and each read opens only the routes that changed (#979).
func TestIncidentUptimeMatchDegradesAndCaches(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, h, at, _ := seedIncident(t, backend, 0)
		ctx := t.Context()
		addRoute := func(id, name, change string, spec []byte) {
			t.Helper()
			if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
				_, err := tx.AddRevision(ctx, store.NewRevision{
					ID: id, Kind: string(route.Kind), Scope: "env_demo", Name: name, Change: change, At: at, Spec: spec,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}
		spec, err := proto.Marshal(&resourcev1.Route{Domain: "app.example.com", Path: "/", Service: "app"})
		if err != nil {
			t.Fatal(err)
		}
		addRoute("rt_app", "app", "chg_suspect", spec)
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.OpenAlert(ctx, store.Alert{
				ID: "alt_check", RuleID: "alr_example", Thing: "check:match", SubjectID: "chk_match", OpenedAt: at,
				Condition: int32(resourcev1.AlertRule_CONDITION_CHECK_DOWN), Facts: Facts{Where: "app.example.com"}.json(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		get := func() *dockwellv1.GetAlertIncidentResponse {
			t.Helper()
			res, err := h.GetAlertIncident(ctx, connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_check"}))
			if err != nil {
				t.Fatalf("one route's trouble failed the incident: %v", err)
			}
			return res.Msg
		}
		var opened atomic.Int32
		openRoute = func(ctx context.Context, tx *store.Tx, r *store.Resource) (routeTarget, error) {
			opened.Add(1)
			return openRouteTarget(ctx, tx, r)
		}
		t.Cleanup(func() { openRoute = openRouteTarget })
		if got := get(); got.GetServiceId() != "svc_app" || got.GetCheckAppUnavailable() || opened.Load() != 1 {
			t.Fatalf("matched check = %q, unavailable %t, %d routes opened", got.GetServiceId(), got.GetCheckAppUnavailable(), opened.Load())
		}
		// A page read again every 15 seconds opens no route that hasn't changed.
		if got := get(); got.GetServiceId() != "svc_app" || opened.Load() != 1 {
			t.Errorf("read again = app %q, %d routes opened", got.GetServiceId(), opened.Load())
		}

		// A route that can't be read is said once, and named, however often the page reads.
		warned := &countingHandler{}
		h.logger = slog.New(warned)
		addRoute("rt_broken", "broken", "chg_suspect", []byte{0xff, 0xff})
		got := get()
		if !got.GetCheckAppUnavailable() || got.GetServiceId() != "" || got.GetChangesApplicable() ||
			got.GetAlert().GetId() != "alt_check" || got.GetLogState() != dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_APPLICABLE {
			t.Errorf("unreadable route = unavailable %t, app %q, changes %t, alert %v", got.GetCheckAppUnavailable(), got.GetServiceId(), got.GetChangesApplicable(), got.GetAlert())
		}
		if got.GetUnreadableRoute() != "broken" || got.GetUnreadableRouteEnvironmentId() != "env_demo" {
			t.Errorf("unreadable route named %q in %q", got.GetUnreadableRoute(), got.GetUnreadableRouteEnvironmentId())
		}
		// A revision never changes, so reading again neither opens it nor says it again.
		was := opened.Load()
		for range 3 {
			if got := get(); !got.GetCheckAppUnavailable() || got.GetUnreadableRoute() != "broken" {
				t.Errorf("unreadable route read again = unavailable %t, route %q", got.GetCheckAppUnavailable(), got.GetUnreadableRoute())
			}
		}
		if opened.Load() != was || warned.count.Load() != 1 {
			t.Errorf("read again 3 times: %d more opened, %d warnings", opened.Load()-was, warned.count.Load())
		}
		// Its next revision reads, the match comes back, and what the cache held
		// of the revision before goes.
		fixed, err := proto.Marshal(&resourcev1.Route{Domain: "other.example.com", Service: "other"})
		if err != nil {
			t.Fatal(err)
		}
		addRoute("rt_broken", "broken", "chg_suspect", fixed)
		if got := get(); got.GetCheckAppUnavailable() || got.GetUnreadableRoute() != "" || got.GetServiceId() != "svc_app" {
			t.Errorf("after the route reads = unavailable %t, route %q, app %q", got.GetCheckAppUnavailable(), got.GetUnreadableRoute(), got.GetServiceId())
		}
		h.checkRoutes.mu.Lock()
		cached := slices.Collect(maps.Keys(h.checkRoutes.read))
		_, old := h.checkRoutes.read[routeKey{"rt_broken", 1}]
		_, current := h.checkRoutes.read[routeKey{"rt_broken", 2}]
		h.checkRoutes.mu.Unlock()
		if len(cached) != 2 || old || !current {
			t.Errorf("cached %v, want rt_app and rt_broken's second revision alone", cached)
		}
	})
}

// countingHandler counts the warnings a handler logs.
type countingHandler struct{ count atomic.Int32 }

func (c *countingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (c *countingHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Level == slog.LevelWarn {
		c.count.Add(1)
	}
	return nil
}
func (c *countingHandler) WithAttrs([]slog.Attr) slog.Handler { return c }
func (c *countingHandler) WithGroup(string) slog.Handler      { return c }

func TestIncidentMetricsErrorKeepsEvidence(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		_, h, _, location := seedIncident(t, backend, 0)
		storetest.Exec(t, location, "ALTER TABLE history_chunks RENAME TO missing_history_chunks")
		res, err := h.GetAlertIncident(t.Context(), connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_app"}))
		if err != nil || !res.Msg.GetMetricsUnavailable() || res.Msg.GetAlert().GetId() != "alt_app" ||
			len(res.Msg.GetChanges()) == 0 || len(res.Msg.GetLogs()) == 0 {
			t.Fatalf("incident with a metrics error = %v, %v", res, err)
		}
	})
}

func TestIncidentLogStates(t *testing.T) {
	before := &dockwellv1.ReadLogsResponse{
		Sources: []*dockwellv1.LogSource{{Id: "c1", ServerId: "srv_example", ContainerName: "app-1"}},
		Chunks: []*dockwellv1.LogChunk{{SourceId: "c1", Lines: []*dockwellv1.LogLine{{
			Time: timestamppb.New(t0.Add(-time.Second)), Text: "ERROR can't reach the database",
		}}}},
	}
	for _, tt := range []struct {
		name  string
		logs  testIncidentLogs
		want  dockwellv1.IncidentLogState
		lines int
	}{
		{"empty", testIncidentLogs{page: &dockwellv1.ReadLogsResponse{}}, dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT, 0},
		{"away", testIncidentLogs{page: &dockwellv1.ReadLogsResponse{Servers: []*dockwellv1.ServerLogStatus{{
			State: dockwellv1.ServerLogState_SERVER_LOG_STATE_OFFLINE,
		}}}}, dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_SERVER_AWAY, 0},
		{"timeout", testIncidentLogs{err: context.DeadlineExceeded}, dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_TIMED_OUT, 0},
		// An older agent serves the half before firing: what it has is available.
		{"older agent", testIncidentLogs{page: before, older: true}, dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_AVAILABLE, 1},
		// With nothing before firing, the half it read held nothing: not that logs can't be read.
		{"older agent, nothing before", testIncidentLogs{page: &dockwellv1.ReadLogsResponse{}, older: true}, dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := &Handler{incidentLogs: tt.logs}
			res := &dockwellv1.GetAlertIncidentResponse{
				ServiceId: "svc_app", Alert: &dockwellv1.Alert{OpenTime: timestamppb.New(t0)},
			}
			h.incidentLogPage(t.Context(), res, "srv_example", true)
			if got := res.GetLogState(); got != tt.want || len(res.GetLogs()) != tt.lines {
				t.Errorf("log state = %v with %d lines, want %v with %d", got, len(res.GetLogs()), tt.want, tt.lines)
			}
			if res.GetLogsAfterNeedAgentUpdate() != tt.logs.older {
				t.Errorf("logs after need an agent update = %t, want %t", res.GetLogsAfterNeedAgentUpdate(), tt.logs.older)
			}
		})
	}
}

// A crash loop or a long-open alert has more rows than an incident keeps: it
// keeps those nearest firing and says the list is cut (#979).
func TestIncidentListsKeepWhatsNearestFiring(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, h, at, _ := seedIncident(t, backend, 0)
		ctx := t.Context()
		get := func() *dockwellv1.GetAlertIncidentResponse {
			t.Helper()
			res, err := h.GetAlertIncident(ctx, connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_app"}))
			if err != nil {
				t.Fatal(err)
			}
			return res.Msg
		}
		if got := get(); got.GetChangesCut() || got.GetChangesWhileOpenCut() || got.GetEventsCut() {
			t.Fatalf("a short incident reads as cut: %t, %t, %t", got.GetChangesCut(), got.GetChangesWhileOpenCut(), got.GetEventsCut())
		}
		// Rows i from..to: changes before firing, older for each i; changes while
		// open, and health transitions after firing, newer for each.
		seed := func(from, to int) {
			t.Helper()
			if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
				for i := from; i < to; i++ {
					if err := incidentTestChange(ctx, tx, fmt.Sprintf("chg_before_%02d", i), store.ChangeApplied, at.Add(-5*time.Minute-time.Duration(i)*10*time.Second)); err != nil {
						return err
					}
					if err := incidentTestChange(ctx, tx, fmt.Sprintf("chg_open_%02d", i), store.ChangeApplied, at.Add(time.Duration(i+1)*time.Minute)); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := db.Update(ctx, func(tx *store.Tx) error {
				for i := from; i < to; i++ {
					if err := tx.RecordEvent(ctx, store.Event{
						ID: fmt.Sprintf("evt_flap_%02d", i), At: at.Add(time.Duration(i+1) * time.Second),
						Actor: "dockwell", Action: health.Action, Subject: "svc_app", Target: "srv_example",
					}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
		flapsOf := func(got *dockwellv1.GetAlertIncidentResponse) []*dockwellv1.Event {
			var out []*dockwellv1.Event
			for _, e := range got.GetEvents() {
				if e.GetAction() == health.Action {
					out = append(out, e)
				}
			}
			return out
		}
		// Exactly as many as a list keeps isn't cut: chg_suspect and 29 more before.
		seed(0, incidentRows-1)
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			return incidentTestChange(ctx, tx, fmt.Sprintf("chg_open_%02d", incidentRows-1), store.ChangeApplied, at.Add(incidentRows*time.Minute))
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.RecordEvent(ctx, store.Event{
				ID: fmt.Sprintf("evt_flap_%02d", incidentRows-1), At: at.Add(incidentRows * time.Second),
				Actor: "dockwell", Action: health.Action, Subject: "svc_app", Target: "srv_example",
			})
		}); err != nil {
			t.Fatal(err)
		}
		if got := get(); got.GetChangesCut() || got.GetChangesWhileOpenCut() || got.GetEventsCut() ||
			len(got.GetChanges()) != incidentRows || len(got.GetChangesWhileOpen()) != incidentRows || len(flapsOf(got)) != incidentRows {
			t.Fatalf("exactly %d rows = cut %t, %t, %t with %d, %d, %d", incidentRows, got.GetChangesCut(), got.GetChangesWhileOpenCut(), got.GetEventsCut(),
				len(got.GetChanges()), len(got.GetChangesWhileOpen()), len(flapsOf(got)))
		}
		// One more each, farthest from firing, cuts each, and keeps what was there.
		if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
			if err := incidentTestChange(ctx, tx, "chg_before_far", store.ChangeApplied, at.Add(-29*time.Minute)); err != nil {
				return err
			}
			return incidentTestChange(ctx, tx, "chg_open_far", store.ChangeApplied, at.Add(50*time.Minute))
		}); err != nil {
			t.Fatal(err)
		}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return tx.RecordEvent(ctx, store.Event{
				ID: "evt_flap_far", At: at.Add(5 * time.Minute), Actor: "dockwell", Action: health.Action, Subject: "svc_app", Target: "srv_example",
			})
		}); err != nil {
			t.Fatal(err)
		}
		got := get()
		if before := got.GetChanges(); !got.GetChangesCut() || len(before) != incidentRows || before[0].GetChangeId() != "chg_suspect" ||
			before[len(before)-1].GetChangeId() != "chg_before_28" {
			t.Errorf("changes before = cut %t, %d, from %v to %v", got.GetChangesCut(), len(before), before[0], before[len(before)-1])
		}
		open := got.GetChangesWhileOpen()
		if !got.GetChangesWhileOpenCut() || len(open) != incidentRows ||
			open[len(open)-1].GetChangeId() != "chg_open_00" || open[0].GetChangeId() != "chg_open_29" {
			t.Errorf("changes while open = cut %t, %d, from %v to %v", got.GetChangesWhileOpenCut(), len(open), open[len(open)-1], open[0])
		}
		flaps := flapsOf(got)
		if !got.GetEventsCut() || len(flaps) != incidentRows || flaps[len(flaps)-1].GetId() != "evt_flap_00" || flaps[0].GetId() != "evt_flap_29" {
			t.Errorf("health after firing = cut %t, %d transitions: %v", got.GetEventsCut(), len(flaps), flaps)
		}
		if got.GetServerId() != "srv_example" || got.GetServerName() != "example" {
			t.Errorf("evidence server = %q, %q", got.GetServerId(), got.GetServerName())
		}
	})
}

func BenchmarkAlertIncident(b *testing.B) {
	for _, backend := range storetest.Backends {
		b.Run(string(backend), func(b *testing.B) {
			_, h, _, _ := seedIncident(b, backend, 5000)
			request := connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_app"})
			b.ReportAllocs()
			for b.Loop() {
				got, err := h.GetAlertIncident(b.Context(), request)
				if err != nil {
					b.Fatal(err)
				}
				if len(got.Msg.GetChanges()) != 30 || len(got.Msg.GetLogs()) != 40 || len(got.Msg.GetMetrics()) != 2 {
					b.Fatal("incident did not return bounded evidence")
				}
			}
		})
	}
}

// BenchmarkLongOpenAlertIncident measures an alert left firing for 92 days
// while the install records an unrelated event every 20 seconds.
func BenchmarkLongOpenAlertIncident(b *testing.B) {
	for _, backend := range storetest.Backends {
		b.Run(string(backend), func(b *testing.B) {
			db, h, at, location := seedIncident(b, backend, 0)
			ack := at.Add(time.Hour)
			if err := db.Update(b.Context(), func(tx *store.Tx) error {
				_, err := tx.AcknowledgeAlert(b.Context(), "alt_app", ack, "cli:operator")
				return err
			}); err != nil {
				b.Fatal(err)
			}
			h.eval.Now = func() time.Time { return at.Add(400_000 * 20 * time.Second) }
			storetest.Exec(b, location, fmt.Sprintf(`WITH RECURSIVE seq(n) AS (
				SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < 400000
			) INSERT INTO audit_events (id, at, actor, action, subject, target)
			SELECT 'evt_later_' || n, %d + CAST(n AS BIGINT) * 20000, 'dockwell', 'logs.read', 'svc_app', 'srv_example' FROM seq`, at.UnixMilli()))
			request := connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: "alt_app"})
			b.ReportAllocs()
			for b.Loop() {
				res, err := h.GetAlertIncident(b.Context(), request)
				if err != nil || len(res.Msg.GetEvents()) != 1 || !res.Msg.GetAlert().GetAcknowledgeTime().AsTime().Equal(ack) ||
					res.Msg.GetAlert().GetAcknowledgedBy().GetName() != "operator" {
					b.Fatalf("long-open incident did not return current acknowledgement and the firing event: %v, %v", res, err)
				}
			}
		})
	}
}
