// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPreviewSleepReportScopeActivityAndReconnect(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		h := New(nil, nil, db, slog.New(slog.DiscardHandler))
		p := store.Preview{ID: "prv_1", ProjectID: "prj_1", EnvironmentID: "env_one", SourceEnvironmentID: "env_src", EnvironmentName: "branch", Generation: 1, Branch: "branch", State: store.PreviewActive, CreatedAt: time.Now().UTC()}
		rows := []store.PreviewPlacement{{Server: "srv_a", Environment: p.EnvironmentID}, {Server: "srv_b", Environment: "env_two"}}
		sleeping := &agentv1.PreviewSleepState{EnvironmentId: p.EnvironmentID, Asleep: true, LastRequest: timestamppb.Now()}
		other := &agentv1.PreviewSleepState{EnvironmentId: "env_two", Asleep: true}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if err := tx.CreatePreview(ctx, p); err != nil {
				return err
			}
			report := &agentv1.PreviewSleep{Previews: []*agentv1.PreviewSleepState{sleeping, other}}
			for range 2 {
				if err := h.saveReport(ctx, tx, "srv_a", rows, report, p.EnvironmentID, revision.By{Actor: "mira"}); err != nil {
					return err
				}
			}
			got, err := readSleep(ctx, tx, p.EnvironmentID)
			if err != nil || !proto.Equal(got, sleeping) {
				t.Fatalf("cached state %v: %v", got, err)
			}
			if got, err := readSleep(ctx, tx, "env_two"); err != nil || got != nil {
				t.Fatalf("accepted another server's preview: %v, %v", got, err)
			}
			sleeping.Asleep = false
			sleeping.SleepsAt = timestamppb.New(time.Now().Add(30 * time.Minute))
			if err := h.saveReport(ctx, tx, "srv_a", rows, report, "", revision.By{}); err != nil {
				return err
			}
			for action, actor := range map[string]string{ActionSlept: "mira", ActionWoke: revision.SystemActor} {
				events, err := tx.EventsOfAction(ctx, action)
				if err != nil || len(events) != 1 || events[0].Actor != actor || action == ActionWoke && events[0].Surface != store.SurfaceAutomatic {
					t.Fatalf("events for %s: %v, %v", action, events, err)
				}
			}
			sleeping.Asleep = true
			if err := h.saveReport(ctx, tx, "srv_a", rows, report, "", revision.By{}); err != nil {
				return err
			}
			events, err := tx.EventsOfAction(ctx, ActionSlept)
			if err != nil || len(events) != 2 || (events[0].Surface != store.SurfaceAutomatic && events[1].Surface != store.SurfaceAutomatic) {
				t.Fatalf("automatic sleep attribution: %+v, %v", events, err)
			}
			sleeping.Asleep = false
			if err := h.saveReport(ctx, tx, "srv_a", rows, report, p.EnvironmentID, revision.By{Actor: "mira"}); err != nil {
				return err
			}
			wakes, err := tx.EventsOfAction(ctx, ActionWoke)
			if err != nil || len(wakes) != 2 || (wakes[0].Actor != "mira" && wakes[1].Actor != "mira") {
				t.Fatalf("manual wake attribution: %+v, %v", wakes, err)
			}
			if err := h.saveReport(ctx, tx, "srv_a", rows, &agentv1.PreviewSleep{}, "", revision.By{}); err != nil {
				return err
			}
			if got, err := readSleep(ctx, tx, p.EnvironmentID); err != nil || got != nil {
				t.Fatalf("stale state after empty report: %v, %v", got, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		crashed := &agentv1.PreviewSleepState{EnvironmentId: p.EnvironmentID, Asleep: true, SleepReason: "crashed", SleepExitCode: 17}
		if err := db.Update(ctx, func(tx *store.Tx) error {
			return h.saveReport(ctx, tx, "srv_a", rows, &agentv1.PreviewSleep{Previews: []*agentv1.PreviewSleepState{crashed}}, "", revision.By{})
		}); err != nil {
			t.Fatal(err)
		}
		card := h.enrichedPreviewProto(ctx, p, scope.Tree{})
		if !card.GetAsleep() || card.GetSleepReason() != "crashed" || card.GetSleepExitCode() != 17 {
			t.Fatalf("crash report did not reach the card: %v", card)
		}
	})
}

func TestPreviewCommentSleepDuration(t *testing.T) {
	h := &Handler{}
	for raw, want := range map[string]string{"10m": "10 minutes", "60m": "1 hour", "24h": "24 hours"} {
		got := h.formatPreviewComment(store.Preview{State: store.PreviewActive}, "", raw)
		if !strings.Contains(got, "Sleeps after "+want+" without a request.") {
			t.Errorf("%s: %s", raw, got)
		}
	}
}

func TestPlacementPollingOnlyWithEnabledPolicy(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		h := New(nil, nil, db, slog.New(slog.DiscardHandler))
		if enabled, err := h.hasPreviewPolicy(ctx); err != nil || enabled {
			t.Fatalf("empty project: %t, %v", enabled, err)
		}
		for _, enabled := range []bool{true, false} {
			if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
				spec, err := proto.Marshal(&resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{Enabled: enabled}})
				if err != nil {
					return err
				}
				at := time.Now()
				if enabled {
					if err := tx.CreateChange(ctx, store.Change{ID: "chg_rules", Summary: "Preview rules", Actor: "mira", State: store.ChangeApplying, Fingerprint: "f", Plan: []byte("{}"), CreatedAt: at}); err != nil {
						return err
					}
				}
				_, err = tx.AddRevision(ctx, store.NewRevision{ID: "env_staging", Scope: "prj_1", Kind: string(scope.EnvironmentKind), Name: "staging", Spec: spec, Change: "chg_rules", At: at})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if got, err := h.hasPreviewPolicy(ctx); err != nil || got != enabled {
				t.Fatalf("enabled=%t: %t, %v", enabled, got, err)
			}
		}
	})
}
