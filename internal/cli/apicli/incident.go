// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"cmp"
	"fmt"
	"io"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// incidentText writes an incident for people. panel is the control plane's
// address, for the commands it names; empty where it isn't known.
func incidentText(w io.Writer, res *dockwellv1.GetAlertIncidentResponse, panel string, zh bool) {
	a := res.GetAlert()
	clean := func(s string) string { return terminalSafe(s, false) }
	at := func(ts *timestamppb.Timestamp) string { return ts.AsTime().Local().Format(time.RFC3339) }
	fmt.Fprintf(w, "%s  %s\n", clean(a.GetId()), clean(a.GetTitle()))
	fmt.Fprintf(w, "Fired %s\n", at(a.GetOpenTime()))
	if a.GetResolveTime() != nil {
		fmt.Fprintf(w, "Resolved %s\n", at(a.GetResolveTime()))
	}
	if detail := failoverIncidentDetail(a, zh); detail != "" {
		fmt.Fprintln(w, clean(detail))
	}

	if a.GetAcknowledgeTime() != nil {
		fmt.Fprintf(w, "Acknowledged %s  %s\n", at(a.GetAcknowledgeTime()), clean(a.GetAcknowledgedBy().GetName()))
	}

	fired := a.GetOpenTime().AsTime()
	end := time.Time{}
	if a.GetResolveTime() != nil {
		end = a.GetResolveTime().AsTime()
	}
	// A list keeps the rows nearest firing. Its note goes at the end that's cut:
	// below a list before firing, which lost its oldest, and above one since,
	// which lost its newest.
	changes := func(title string, entries []*dockwellv1.IncidentChange, empty string, more, since bool, from, until time.Time) {
		fmt.Fprintln(w, "\n"+title)
		if len(entries) == 0 {
			fmt.Fprintln(w, empty)
		}
		if more && since {
			fmt.Fprintln(w, incidentCut(res, fmt.Sprintf("Showing the first %d since it fired.", len(entries)), "change", false, from, until))
		}
		defer func() {
			if more && !since {
				fmt.Fprintln(w, incidentCut(res, fmt.Sprintf("Showing the %d nearest firing.", len(entries)), "change", false, from, until))
			}
		}()
		for _, c := range entries {
			number := ""
			if c.GetRevision() > 0 {
				number = fmt.Sprintf("  r%d", c.GetRevision())
			}
			fmt.Fprintf(w, "%s  %s%s  %s  %s\n", at(c.GetTime()), clean(c.GetChangeId()), number, clean(c.GetActor().GetName()), clean(c.GetSummary()))
		}
	}
	switch {
	case res.GetChangesApplicable() || len(res.GetChanges()) > 0:
		changes("Changes before firing", res.GetChanges(), "Nothing changed in the 30 minutes before", res.GetChangesCut(), false, res.GetWindowStart().AsTime(), fired)
		changes("Changes while the alert was open", res.GetChangesWhileOpen(), "No changes while the alert was open", res.GetChangesWhileOpenCut(), true, fired, end)
	case res.GetCheckAppUnavailable() && res.GetUnreadableRoute() != "":
		// A route revision never changes, so trying again can't help: removing it does.
		route := clean(res.GetUnreadableRoute())
		fmt.Fprintf(w, "\nRoute %s can't be read, so this check couldn't be matched to its app. Remove it with dockwell routes delete %s --environment %s, then add its domain again\n",
			route, route, clean(res.GetUnreadableRouteEnvironmentId()))
	case res.GetCheckAppUnavailable():
		fmt.Fprintf(w, "\nThe routes couldn't be read to match this check to its app, so its changes and logs aren't shown. Try again with dockwell alerts show %s\n", clean(a.GetId()))
	default:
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
	if res.GetEventsCut() {
		// The transitions since firing lost their newest, above the first shown.
		until := fired.Add(10 * time.Minute)
		if !end.IsZero() && end.Before(until) {
			until = end
		}
		fmt.Fprintln(w, incidentCut(res, "Showing the first health changes since it fired.", "health", true, fired, until))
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
	incidentLogText(w, res, panel)
}

// incidentLogText says what the logs hold when it isn't every line near firing,
// each state with what to do next.
func incidentLogText(w io.Writer, res *dockwellv1.GetAlertIncidentResponse, panel string) {
	a := res.GetAlert()
	clean := func(s string) string { return terminalSafe(s, false) }
	serverID := cmp.Or(res.GetServerId(), a.GetServerId())
	server := clean(cmp.Or(res.GetServerName(), a.GetServerName(), serverID))
	fired := a.GetOpenTime().AsTime()
	read := fmt.Sprintf("dockwell logs read %s --since %s --until %s", clean(res.GetServiceId()),
		fired.Add(-5*time.Minute).UTC().Format(time.RFC3339), fired.Add(5*time.Minute).UTC().Format(time.RFC3339))
	switch res.GetLogState() {
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_SERVER_AWAY:
		fmt.Fprintf(w, "\n%s is away, so its app logs can't be read now. See how it stands with dockwell servers get %s\n", server, clean(serverID))
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT:
		if res.GetLogsAfterNeedAgentUpdate() {
			fmt.Fprintln(w, "\nNo app logs were kept from the 5 minutes before it fired")
		} else {
			fmt.Fprintf(w, "\nNo app logs were kept for this window. Read what's kept with dockwell logs read %s\n", clean(res.GetServiceId()))
		}
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_TIMED_OUT:
		fmt.Fprintf(w, "\nReading app logs timed out. Try again with dockwell alerts show %s, or read them with %s\n", clean(a.GetId()), read)
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_UNAVAILABLE:
		fmt.Fprintf(w, "\nApp logs couldn't be read for this window. Read them with %s\n", read)
	case dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_PERMISSION_REQUIRED:
		// Only an API token gets here: local access reads logs. A token is made in
		// the panel, where the step-up it takes is a passkey's press.
		fmt.Fprintf(w, "\nThis API token can't read app logs, which often hold secrets that apps print. Make one that can in the panel, in Settings under API tokens, then run dockwell login %s\n",
			cmp.Or(clean(panel), "with the panel's address"))
	default:
		// Server-only alerts have no app logs.
	}
	if res.GetLogsAfterNeedAgentUpdate() && serverID != "" {
		fmt.Fprintf(w, "Upgrade the agent on %s to see the lines after it fired: dockwell servers upgrade-agent --server-ids %s\n", server, clean(serverID))
	}
}

// incidentCut says a list was cut, and the command that lists all of it: every
// event of a kind about the incident's app, or its server, between from and
// until (a zero until is now). Health is narrowed to both, as the list was. An
// incident with neither, such as a check leading to several apps, has no
// subject to narrow to, and says so in place of a command for the whole install.
func incidentCut(res *dockwellv1.GetAlertIncidentResponse, said, kind string, both bool, from, until time.Time) string {
	clean := func(s string) string { return terminalSafe(s, false) }
	server := cmp.Or(res.GetServerId(), res.GetAlert().GetServerId())
	var narrow string
	switch {
	case res.GetServiceId() != "" && both && server != "":
		narrow = " --resource-id " + clean(res.GetServiceId()) + " --server-id " + clean(server)
	case res.GetServiceId() != "":
		narrow = " --resource-id " + clean(res.GetServiceId())
	case server != "":
		narrow = " --server-id " + clean(server)
	default:
		return said + " The rest are spread over the apps this check leads to, so no list narrows to them"
	}
	cmd := "dockwell events list --kinds " + kind + narrow + " --since " + from.UTC().Format(time.RFC3339)
	if !until.IsZero() {
		// Events are kept to the millisecond: the second after holds the last.
		cmd += " --until " + until.UTC().Truncate(time.Second).Add(time.Second).Format(time.RFC3339)
	}
	return said + " See them all with " + cmd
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
