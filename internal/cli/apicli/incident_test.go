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

// Each log state that isn't every line near firing says what to do next, and a
// cut list says how to see all of it (#979).
func TestIncidentTextNextSteps(t *testing.T) {
	fired := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)
	at := timestamppb.New(fired)
	base := func() *dockwellv1.GetAlertIncidentResponse {
		return &dockwellv1.GetAlertIncidentResponse{
			Alert:       &dockwellv1.Alert{Id: "alt_example", Title: "Web is down", OpenTime: at, State: dockwellv1.AlertState_ALERT_STATE_FIRING},
			ServiceId:   "svc_web",
			ServerId:    "srv_hz1",
			ServerName:  "hz-1",
			WindowStart: timestamppb.New(fired.Add(-30 * time.Minute)),
		}
	}
	for _, tt := range []struct {
		name string
		edit func(*dockwellv1.GetAlertIncidentResponse)
		want []string
	}{
		{"away", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_SERVER_AWAY
		}, []string{"hz-1 is away, so its app logs can't be read now. See how it stands with dockwell servers get srv_hz1"}},
		{"not kept", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT
		}, []string{"Read what's kept with dockwell logs read svc_web"}},
		{"timed out", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_TIMED_OUT
		}, []string{"Try again with dockwell alerts show alt_example", "dockwell logs read svc_web --since 2026-11-27T11:55:00Z --until 2026-11-27T12:05:00Z"}},
		{"unavailable", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_UNAVAILABLE
		}, []string{"Read them with dockwell logs read svc_web --since"}},
		{"permission", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_PERMISSION_REQUIRED
		}, []string{"This API token can't read app logs, which often hold secrets that apps print. Make one that can in the panel, in Settings under API tokens, then run dockwell login with the panel's address"}},
		{"older agent", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.LogState, r.LogsAfterNeedAgentUpdate = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT, true
		}, []string{"No app logs were kept from the 5 minutes before it fired", "Upgrade the agent on hz-1 to see the lines after it fired: dockwell servers upgrade-agent --server-ids srv_hz1"}},
		{"cut", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.ChangesApplicable, r.ChangesCut, r.ChangesWhileOpenCut, r.EventsCut = true, true, true, true
			r.Changes = []*dockwellv1.IncidentChange{{ChangeId: "chg_0", Time: timestamppb.New(fired.Add(-time.Minute))}}
			r.ChangesWhileOpen = []*dockwellv1.IncidentChange{{ChangeId: "chg_1", Time: at}}
		}, []string{
			// Before firing the oldest are cut, below the list; since, the newest, above it.
			"chg_0    \nShowing the 1 nearest firing. See them all with dockwell events list --kinds change --resource-id svc_web --since 2026-11-27T11:30:00Z --until 2026-11-27T12:00:01Z\n",
			"Changes while the alert was open\nShowing the first 1 since it fired. See them all with dockwell events list --kinds change --resource-id svc_web --since 2026-11-27T12:00:00Z\n2026",
			// Health is narrowed to the app on its server, as the list was.
			"Showing the first health changes since it fired. See them all with dockwell events list --kinds health --resource-id svc_web --server-id srv_hz1 --since 2026-11-27T12:00:00Z --until 2026-11-27T12:10:01Z",
		}},
		{"cut, no subject", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.ServiceId, r.ServerId = "", ""
			r.ChangesApplicable, r.ChangesCut = true, true
			r.Changes = []*dockwellv1.IncidentChange{{ChangeId: "chg_0", Time: at}}
		}, []string{"Showing the 1 nearest firing. The rest are spread over the apps this check leads to, so no list narrows to them"}},
		{"route unreadable", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.ServiceId, r.CheckAppUnavailable, r.UnreadableRoute, r.UnreadableRouteEnvironmentId = "", true, "shop", "env_prod"
		}, []string{"Route shop can't be read, so this check couldn't be matched to its app. Remove it with dockwell routes delete shop --environment env_prod, then add its domain again"}},
		{"check unmatched", func(r *dockwellv1.GetAlertIncidentResponse) {
			r.ServiceId, r.CheckAppUnavailable = "", true
		}, []string{"couldn't be read to match this check to its app", "Try again with dockwell alerts show alt_example"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			res := base()
			tt.edit(res)
			var w strings.Builder
			Render(&w, res, fired)
			for _, want := range tt.want {
				if !strings.Contains(w.String(), want) {
					t.Errorf("incident text doesn't say %q:\n%s", want, w.String())
				}
			}
		})
	}
}

// The command a token without the logs grant is given signs in at the panel's
// own address (#979's review, M2).
func TestIncidentTextSignsInAtThePanel(t *testing.T) {
	var w strings.Builder
	incidentText(&w, &dockwellv1.GetAlertIncidentResponse{
		Alert:     &dockwellv1.Alert{Id: "alt_example", OpenTime: timestamppb.Now()},
		ServiceId: "svc_web",
		LogState:  dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_PERMISSION_REQUIRED,
	}, "https://panel.acme.dev", false)
	if want := "then run dockwell login https://panel.acme.dev\n"; !strings.Contains(w.String(), want) {
		t.Errorf("incident text doesn't say %q:\n%s", want, w.String())
	}
}
