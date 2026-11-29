// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestIncidentText(t *testing.T) {
	at := timestamppb.New(time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC))
	change := &dockwellv1.IncidentChange{
		ChangeId: "chg_example", Summary: "Deploy web", Revision: 2, Time: at,
		Actor: &dockwellv1.Actor{Name: "Mira"},
	}
	var w strings.Builder
	Render(&w, &dockwellv1.GetAlertIncidentResponse{
		Alert:   &dockwellv1.Alert{Id: "alt_example", Title: "Web is down", OpenTime: at, State: dockwellv1.AlertState_ALERT_STATE_FIRING},
		Changes: []*dockwellv1.IncidentChange{change},
		Suspect: &dockwellv1.IncidentSuspect{Change: change, Reason: dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_APP_CHANGE, RollbackRevision: 1},
		Metrics: []*dockwellv1.IncidentMetric{{
			Kind:   dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_CPU_PERCENT,
			Points: []*dockwellv1.IncidentMetricPoint{{Time: at, Value: 21}},
		}, {
			Kind:   dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_BYTES,
			Points: []*dockwellv1.IncidentMetricPoint{{Time: at, Value: 64 << 20}, {Time: timestamppb.New(at.AsTime().Add(time.Minute)), Value: 96 << 20}},
		}},
		LogState: dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_AVAILABLE,
		Logs: []*dockwellv1.IncidentLog{{
			Container: "web-1", Line: &dockwellv1.LogLine{Time: at, Text: "\x1b[2JERROR opening socket"},
		}},
	}, at.AsTime())
	for _, want := range []string{
		"alt_example  Web is down", "chg_example  r2  Mira  Deploy web",
		"Possible trigger  chg_example", "Rollback target  r1", "21%", "64.0 MB", "peak 96.0 MB", "web-1  ERROR opening socket",
	} {
		if !strings.Contains(w.String(), want) {
			t.Errorf("incident text doesn't show %q:\n%s", want, w.String())
		}
	}
	if strings.ContainsRune(w.String(), '\x1b') {
		t.Errorf("incident text carries a terminal escape: %q", w.String())
	}
}
