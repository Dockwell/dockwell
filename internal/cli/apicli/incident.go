// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"fmt"
	"io"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func incidentText(w io.Writer, res *dockwellv1.GetAlertIncidentResponse) {
	a := res.GetAlert()
	clean := func(s string) string { return terminalSafe(s, false) }
	at := func(ts *timestamppb.Timestamp) string { return ts.AsTime().Local().Format(time.RFC3339) }
	fmt.Fprintf(w, "%s  %s\n", clean(a.GetId()), clean(a.GetTitle()))
	fmt.Fprintf(w, "Fired %s\n", at(a.GetOpenTime()))
	if a.GetResolveTime() != nil {
		fmt.Fprintf(w, "Resolved %s\n", at(a.GetResolveTime()))
	}
	if a.GetDetail() != "" {
		fmt.Fprintln(w, clean(a.GetDetail()))
	}

	if a.GetAcknowledgeTime() != nil {
		fmt.Fprintf(w, "Acknowledged %s  %s\n", at(a.GetAcknowledgeTime()), clean(a.GetAcknowledgedBy().GetName()))
	}

	changes := func(title string, entries []*dockwellv1.IncidentChange, empty string) {
		fmt.Fprintln(w, "\n"+title)
		if len(entries) == 0 {
			fmt.Fprintln(w, empty)
		}
		for _, c := range entries {
			number := ""
			if c.GetRevision() > 0 {
				number = fmt.Sprintf("  r%d", c.GetRevision())
			}
			fmt.Fprintf(w, "%s  %s%s  %s  %s\n", at(c.GetTime()), clean(c.GetChangeId()), number, clean(c.GetActor().GetName()), clean(c.GetSummary()))
		}
	}
	if res.GetChangesApplicable() || len(res.GetChanges()) > 0 {
		changes("Changes before firing", res.GetChanges(), "Nothing changed in the 30 minutes before")
		changes("Changes while the alert was open", res.GetChangesWhileOpen(), "No changes while the alert was open")
	} else {
		fmt.Fprintln(w, "\nSee dockwell events list for activity around firing")
	}
	if s := res.GetSuspect(); s != nil {
		fmt.Fprintf(w, "\nPossible trigger  %s\n", clean(s.GetChange().GetChangeId()))
		if reason := incidentReason(s.GetReason()); reason != "" {
			fmt.Fprintln(w, reason)
		}
		if s.GetRollbackRevision() > 0 && a.GetState() == dockwellv1.AlertState_ALERT_STATE_FIRING {
			fmt.Fprintf(w, "Rollback target  r%d\n", s.GetRollbackRevision())
		}
	}

	fmt.Fprintln(w, "\nMetrics around firing")
	if res.GetMetricsUnavailable() {
		fmt.Fprintln(w, "Some metrics couldn't be loaded")
	} else if len(res.GetMetrics()) == 0 {
		fmt.Fprintln(w, "No metrics were recorded in this window")
	}
	for _, m := range res.GetMetrics() {
		points := m.GetPoints()
		if len(points) == 0 {
			continue
		}
		label, unit := incidentMetricWords(m.GetKind())
		value := func(n float64) string {
			if m.GetKind() == dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_BYTES {
				return humanBytes(uint64(max(n, 0)))
			}
			return fmt.Sprintf("%.3g%s", n, unit)
		}
		fired := a.GetOpenTime().AsTime()
		nearest, peak := points[0], points[0].GetValue()
		for _, p := range points[1:] {
			if p.GetTime().AsTime().Sub(fired).Abs() < nearest.GetTime().AsTime().Sub(fired).Abs() {
				nearest = p
			}
			peak = max(peak, p.GetValue())
		}
		fmt.Fprintf(w, "%s  %s  %s at %s  peak %s  (%d samples)\n", label, clean(m.GetSource()),
			value(nearest.GetValue()), at(nearest.GetTime()), value(peak), len(points))
	}
	if len(res.GetEvents()) > 0 {
		fmt.Fprintln(w, "\nIncident timeline")
	}
	for _, e := range res.GetEvents() {
		if h := e.GetHealth(); h != nil {
			state := h.GetState()
			fmt.Fprintf(w, "%s  %s  %s  %s\n", at(e.GetTime()), clean(h.GetServerName()), enumWord(state.Descriptor(), state.Number()), clean(h.GetOutput()))
		}
		if e.GetAlert() != nil {
			fmt.Fprintf(w, "%s  %s  %s\n", at(e.GetTime()), incidentEventWords(e.GetAction()), clean(e.GetActor().GetName()))
		}
	}
	if len(res.GetLogs()) > 0 {
		fmt.Fprintln(w, "\nApp logs near firing")
		for _, entry := range res.GetLogs() {
			line := entry.GetLine()
			fmt.Fprintf(w, "%s  %s  %s", at(line.GetTime()), clean(entry.GetContainer()), clean(line.GetText()))
			if n := line.GetCutBytes(); n > 0 {
				fmt.Fprintf(w, " (%s more)", humanBytes(uint64(n)))
			}
			fmt.Fprintln(w)
		}
	}
	switch res.GetLogState() {
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_SERVER_AWAY:
		fmt.Fprintln(w, "\nThe server is away")
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT:
		fmt.Fprintln(w, "\nNo app logs were kept for this window")
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_TIMED_OUT:
		fmt.Fprintln(w, "\nReading app logs timed out")

	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_UNAVAILABLE:
		fmt.Fprintln(w, "\nApp logs aren't available for this window")
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_PERMISSION_REQUIRED:
		fmt.Fprintln(w, "\nReading app logs requires the logs grant")
	default:
		// Server-only alerts have no app logs.
	}
}

func incidentMetricWords(kind dockwellv1.IncidentMetricKind) (label, unit string) {
	switch kind {
	case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_CPU_PERCENT:
		return "CPU", "%"
	case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_BYTES:
		return "Memory", ""
	case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_MEMORY_PERCENT:
		return "Memory in use", "%"
	case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_DISK_PERCENT:
		return "Fullest disk", "%"
	case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_SERVER_REPORTING:
		return "Server reporting (1 = reporting)", ""
	case dockwellv1.IncidentMetricKind_INCIDENT_METRIC_KIND_UPTIME_CHECK:
		return "Uptime check (1 = passed)", ""
	default:
		return "Measurement", ""
	}
}

func incidentReason(reason dockwellv1.IncidentSuspectReason) string {
	switch reason {
	case dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_FAILED_CHANGE:
		return "This is the change the alert reported as failed."
	case dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_APP_CHANGE:
		return "This was the latest change to the affected app before the alert fired."
	case dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_SERVER_CHANGE:
		return "This was the latest change to the affected server before the alert fired."
	default:
		return ""
	}
}

func incidentEventWords(action string) string {
	switch action {
	case "alert.firing":
		return "Alert fired"
	case "alert.resolved":
		return "Alert resolved"
	default:
		return "Alert activity"
	}
}
