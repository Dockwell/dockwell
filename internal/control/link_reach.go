// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"cmp"
	"fmt"
	"slices"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/alerts"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	meshcontrol "github.com/dockwell/dockwell/internal/control/mesh"
)

// unreachedLinks are the apps on one server whose links to a database on another
// fail their checks, for the built-in alert "can't reach its database" (ADR 0134),
// each with what fleet ingress does with the app's replica there.
func unreachedLinks(m *meshcontrol.Manager, hub *fleet.Hub, ingress *fleetIngress) func() []alerts.Unreached {
	return func() []alerts.Unreached {
		names := map[string]string{}
		for _, s := range hub.List() {
			names[s.GetId()] = s.GetName()
		}
		var holds map[fleetingress.Replica]fleetingress.LinkHold
		if ingress != nil {
			holds = ingress.keeper.LinkHoldsNow()
		}
		var out []alerts.Unreached
		all := m.LinkReach()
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
				h, held := holds[fleetingress.Replica{Server: r.AppServer, Environment: r.Link.AppEnvironment, Service: reader}]
				switch {
				case !held:
				case h.PassedOver:
					u.PassedOver = true
				case h.KeptAlone:
					u.KeptAlone = true
				default:
					u.KeptServing = true
				}
			}
			out = append(out, u)
		}
		return out
	}
}

// linkFailures are, for fleet ingress, the replicas whose links to a database on
// another server fail the check their server's agent last made (ADR 0134): each
// reader of a failing link on that server. Only what a check measured counts: an
// agent too old to keep the path, or a link Dockwell can't read, says nothing of
// the link itself. Where the database itself doesn't serve, isn't running or
// refuses its port, its readers on its own server, which reach it through the
// link network with no check of their own, can't reach it either, so ingress
// keeps every replica rather than send them all its requests.
func linkFailures(m *meshcontrol.Manager) fleetingress.Links {
	return func() []fleetingress.LinkFailure { return failuresOf(m.LinkReach()) }
}

// failuresOf are linkFailures' failures, from each link's reach as last checked.
func failuresOf(all []meshcontrol.Reach) []fleetingress.LinkFailure {
	var out []fleetingress.LinkFailure
	add := func(r *meshcontrol.Reach, server string) {
		for _, reader := range r.Link.Readers {
			f := fleetingress.LinkFailure{
				Replica: fleetingress.Replica{Server: server, Environment: r.Link.AppEnvironment, Service: reader},
				Link:    r.Link.Name, Database: r.Link.DatabaseService, DatabaseID: r.Link.DatabaseID, DatabaseServer: r.DBServer,
				Problem: r.Problem, Port: cmp.Or(r.ProblemPort, r.Link.Port), Since: r.Since,
			}
			if i := slices.IndexFunc(out, func(o fleetingress.LinkFailure) bool { return o.Replica == f.Replica && o.Link == f.Link }); i >= 0 {
				if f.Since.Before(out[i].Since) {
					out[i] = f
				}
				continue
			}
			out = append(out, f)
		}
	}
	for i := range all {
		r := &all[i]
		if !measured(r.Problem) || r.Since.IsZero() {
			continue
		}
		add(r, r.AppServer)
		if databaseDown(r.Problem) && slices.Contains(r.Link.AppServers, r.DBServer) {
			add(r, r.DBServer)
		}
	}
	return out
}

// measured says a link's problem is what its check found.
func measured(p dockwellv1.LinkReachProblem) bool {
	switch p {
	case dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED, dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NO_PATH,
		dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_REFUSED, dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_TIMED_OUT,
		dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_ADDRESS_TAKEN:
		return true
	default:
		return false
	}
}

// databaseDown says a link's problem is the database's own, which a reader on any
// server meets.
func databaseDown(p dockwellv1.LinkReachProblem) bool {
	return p == dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_NOT_ANSWERED || p == dockwellv1.LinkReachProblem_LINK_REACH_PROBLEM_REFUSED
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
