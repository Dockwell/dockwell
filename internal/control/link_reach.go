// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"cmp"
	"fmt"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	meshcontrol "github.com/dockwell/dockwell/internal/control/mesh"
)

// unreachedLinks are the apps on one server whose links to a database on another
// fail their checks, for the built-in alert "can't reach its database" (ADR 0134),
// each saying where its app is on a fleet route. The alert states fleet ingress's
// rule for it rather than what ingress does at the moment it opens, which an open
// alert would go on saying after it changed (the review's L3).
func unreachedLinks(reach func() []meshcontrol.Reach, servers func() []*dockwellv1.Server, routed func(environment, service string) bool) func() []alerts.Unreached {
	return func() []alerts.Unreached {
		names := map[string]string{}
		for _, s := range servers() {
			names[s.GetId()] = s.GetName()
		}
		var out []alerts.Unreached
		all := reach()
		for i := range all {
			r := &all[i]
			if !r.Checked && !r.AgentOutdated {
				continue
			}
			app, appID := "", ""
			if len(r.Link.Readers) > 0 {
				app, appID = r.Link.Readers[0], r.Link.ReaderIDs[0]
			}
			u := alerts.Unreached{
				Link: r.Link.Key, App: app, AppID: appID, Server: r.AppServer, ServerName: names[r.AppServer],
				Database: r.Link.DatabaseService, DatabaseServer: names[r.DBServer],
				Problem: reachWords(r.Problem, r.Link.DatabaseService, names[r.AppServer], names[r.DBServer], cmp.Or(r.ProblemPort, r.Link.Port)),
				Since:   r.Since, OK: r.Problem == dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_UNSPECIFIED,
			}
			for _, reader := range r.Link.Readers {
				u.Fleet = u.Fleet || routed != nil && routed(r.Link.AppEnvironment, reader)
			}
			out = append(out, u)
		}
		return out
	}
}

// linkFailures are, for fleet ingress, the replicas whose links to a database on
// another server fail the check their server's agent last made (ADR 0134).
func linkFailures(m *meshcontrol.Manager) fleetingress.Links {
	return func() []fleetingress.LinkFailure { return meshcontrol.Failures(m.LinkReach()) }
}

// reachWords say a link's problem as ADR 0134's table has it.
func reachWords(p dockwellv1.LinkReachProblem, db, from, to string, port uint32) string {
	switch p {
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED:
		return db + " isn't running, so its name has no address"
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH:
		return from + " has no working path to " + to
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_REFUSED:
		return fmt.Sprintf("%s doesn't take connections on port %d", db, port)
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT:
		return db + " didn't answer within 5 s"
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_ADDRESS_TAKEN:
		return db + " came back at another address"
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_AGENT_OUTDATED:
		return from + "'s agent can't keep this link's path"
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_UNREADABLE:
		return "Dockwell can't read this link, so its path stays closed until it can"
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_UNSPECIFIED:
	}
	return ""
}
