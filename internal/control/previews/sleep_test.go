// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"log/slog"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/revision"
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
				if err != nil || len(events) != 1 || events[0].Actor != actor {
					t.Fatalf("events for %s: %v, %v", action, events, err)
				}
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
	})
}
