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
			render(&out, result, time.Now(), tc.zh)
			if !strings.Contains(out.String(), tc.want) {
				t.Fatalf("status should say %q, got %q", tc.want, out.String())
			}
			if got, _ := failoverPlanNote(note, tc.zh); !strings.Contains(got, tc.want) {
				t.Fatalf("plan should say %q, got %q", tc.want, got)
			}
		})
	}
	note.Names = note.Names[:4]
	if got, _ := failoverPlanNote(note, false); !strings.Contains(got, "could not bound the loss window") {
		t.Fatalf("older plans should show an unknown loss window, got %q", got)
	}
}
