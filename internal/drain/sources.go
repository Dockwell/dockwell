// SPDX-License-Identifier: AGPL-3.0-only

package drain

import "slices"

// A server's own sources (ADR 0141 slice 4a): read on each server the drain's
// allowlist names, never for a service.
const (
	// SourceDockwellLogs is the dockwell unit's journal, which on the control
	// server covers the control plane too.
	SourceDockwellLogs = "dockwell-logs"
	// SourceSystemLog is the system log: the journal, or /var/log/messages
	// where there's no journal (ADR 0067).
	SourceSystemLog = "system-log"
	// SourceUnmanagedLogs sends unmasked lines only from containers Dockwell has never managed.
	SourceUnmanagedLogs = "unmanaged-logs"
	// SourceAccessLogs is the ingress's access log, one record a request.
	SourceAccessLogs = "access-logs"
)

// ServerSourceList is every server source, in the order a drain keeps them.
var ServerSourceList = []string{SourceDockwellLogs, SourceSystemLog, SourceUnmanagedLogs, SourceAccessLogs}

// AllSources is every source, in the order a drain keeps them.
var AllSources = []string{SourceLogs, SourceContainerMetrics, SourceHostMetrics, SourceDockwellLogs, SourceSystemLog, SourceUnmanagedLogs, SourceAccessLogs}

// ApprovalKey separates the new never-managed source from the retired
// experiment with the same name. Its old approvals cannot start a run.
func ApprovalKey(source string) string {
	if source == SourceUnmanagedLogs {
		return source + "/4c"
	}
	return source
}

// Known reports whether this build knows every source.
func Known(sources []string) bool {
	return !slices.ContainsFunc(sources, func(s string) bool { return !slices.Contains(AllSources, s) })
}

// OnServers reports a server source among sources.
func OnServers(sources []string) bool {
	return slices.ContainsFunc(sources, func(s string) bool { return slices.Contains(ServerSourceList, s) })
}

// ServerSources is the server sources among sources, in order.
func ServerSources(sources []string) []string {
	var out []string
	for _, s := range ServerSourceList {
		if slices.Contains(sources, s) {
			out = append(out, s)
		}
	}
	return out
}

// SessionOnly reports a source only a person in a session may export, with a
// passkey: Dockwell's own logs and the system log, as ADR 0067 holds for the
// journal they come from (ADR 0141 section 6).
func SessionOnly(sources []string) bool {
	return slices.Contains(sources, SourceAudit) || slices.Contains(sources, SourceDockwellLogs) || slices.Contains(sources, SourceSystemLog)
}

// Reads reports a source of log lines: container logs, or a server's own.
func Reads(sources []string) bool { return Logs(sources) || OnServers(sources) || ControlOnly(sources) }

// ServerKey names a server source where a service's ID would be: in a
// drain's positions, its counts and logs.read's subject.
func ServerKey(source string) string { return "server:" + source }

// LokiSource is the dockwell_source label a source's lines carry
// (ADR 0141 section 7): a container's, Dockwell's own, the journal's, or the
// ingress's access log.
func LokiSource(source string) string {
	switch source {
	case SourceActivity, SourceAudit:
		return source
	case SourceDockwellLogs:
		return "dockwell"
	case SourceSystemLog:
		return "journal"
	case SourceAccessLogs:
		return "access"
	}
	return "container"
}

// These sources belong to the control plane. They must never appear in
// AllSources (the agent's advertised capabilities) or pass Known (grants).
const (
	SourceActivity = "activity"
	SourceAudit    = "audit-log"
)

// ControlSource identifies an install event stream.
func ControlSource(source string) bool { return source == SourceActivity || source == SourceAudit }

// ControlOnly rejects mixed and unknown sources, even in a stored grant.
func ControlOnly(sources []string) bool {
	return len(sources) > 0 && !slices.ContainsFunc(sources, func(s string) bool { return !ControlSource(s) })
}
