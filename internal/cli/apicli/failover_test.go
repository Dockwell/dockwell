// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"strings"
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestCLIUsesTheRecordedFailoverLossBound(t *testing.T) {
	note := &dockwellv1.PlanNote{Reason: "automatic_failover_data_loss", Names: []string{"db-1", "db-2", "2", "0", "async", "42"}}
	result := &dockwellv1.ListDatabaseReplicasResponse{Failover: &dockwellv1.DatabaseFailoverStatus{
		State:       "failed_over",
		LastOutcome: &dockwellv1.DatabaseFailoverLastOutcome{Outcome: "promoted", LossBoundSeconds: new(int64(42))},
	}}
	for _, tc := range []struct {
		locale string
		zh     bool
		want   string
	}{
		{"en", false, "Up to 42 s of recent writes may have been lost."},
		{"zh-CN", true, "最近最多 42 秒的写入可能已丢失。"},
	} {
		t.Run(tc.locale, func(t *testing.T) {
			var out strings.Builder
			result.Failover.State = "failed_over"
			render(&out, result, time.Now(), tc.zh)
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("status should say %q, got %q", tc.want, out.String())
			}
			result.Failover.State = "armed"
			out.Reset()
			render(&out, result, time.Now(), tc.zh)
			if strings.Contains(out.String(), tc.want) {
				t.Fatalf("re-armed status should omit the old incident sentence, got %q", out.String())
			}
			if got, _ := failoverPlanNote(note, tc.zh); !strings.Contains(got, tc.want) {
				t.Fatalf("plan should say %q, got %q", tc.want, got)
			}
		})
	}
	wantPlan := "最近最多 42 秒的写入可能已丢失。自动故障转移已关闭，请将 db-1 重建为副本。"
	if got, _ := failoverPlanNote(note, true); got != wantPlan {
		t.Fatalf("zh-CN plan detail = %q, want %q", got, wantPlan)
	}
	note.Names = note.Names[:4]
	if got, _ := failoverPlanNote(note, false); !strings.Contains(got, "could not bound the loss window") {
		t.Fatalf("older plans should show an unknown loss window, got %q", got)
	}
}

func TestCLIUsesTheUnfinishedFailoverChangeFact(t *testing.T) {
	alert := &dockwellv1.Alert{
		Variant: "failover_completed", FailoverChangeUnfinished: true,
		LossBoundSeconds: new(int64(42)), Detail: "Text from the alert provider.",
	}
	want := "最近最多 42 秒的写入可能已丢失。自动故障转移已关闭。请打开变更以检查剩余步骤。"
	if got := failoverIncidentDetail(alert, true); got != want {
		t.Fatalf("incident detail = %q, want %q", got, want)
	}
}
