// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"cmp"
	"slices"
	"strings"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource/alert"
)

// Fleet ingress follows database links (ADR 0134): a replica whose link to a
// database on another server has failed its agent's check for as long as the
// built-in alert waits is passed over, as ADR 0120 passes over a replica that
// drains, while another replica of its service doesn't fail. It's listed again as
// soon as its check passes. Passing over is the drain's own mark on each ingress's
// list, without the drain's fence or its wait, so every agent that balances fleet
// routes follows it, and the rule that never leaves an ingress with nothing to
// send to holds for it first.

// LinkFailsAfter is how long a replica's link fails before ingress passes over
// it: as long as the built-in rule "can't reach its database" waits.
const LinkFailsAfter = alert.DatabaseUnreachableFor

// LinkFailure is a replica whose link to a database on another server fails its
// check, as its server's agent last reported.
type LinkFailure struct {
	Replica
	// Link is the link's name, and Database the service it reaches, by name and
	// ID, on DatabaseServer.
	Link, Database, DatabaseID, DatabaseServer string
	// Problem is why the check fails, on Port.
	Problem dockwellv1.LinkReachProblem
	Port    uint32
	// Since is when the check first failed, as the agent says.
	Since time.Time
}

// Links are the replicas whose database links fail now, read once per refresh.
type Links func() []LinkFailure

// LinkHold is a replica whose link has failed for LinkFailsAfter, and what fleet
// ingress does with it.
type LinkHold struct {
	LinkFailure
	// PassedOver says ingress sends it no new request, as another replica of its
	// service doesn't fail. False keeps it, as every replica fails, or an ingress
	// would be left with nothing else to send to.
	PassedOver bool
	// KeptAlone says an ingress keeps sending to it, as it reaches no other
	// replica, though another replica of its service reaches the database.
	KeptAlone bool
}

// HoldsFor decides, for each replica of a fleet route whose link has failed for
// LinkFailsAfter by now, whether ingress passes over it: it does while one of its
// service's replicas doesn't fail, and keeps every one where all of them do. A
// replica with several failing links is held for the one that failed first. It's
// pure.
func HoldsFor(routes []Route, failing []LinkFailure, now time.Time) map[Replica]LinkHold {
	if len(failing) == 0 || len(routes) == 0 {
		return nil
	}
	first := map[Replica]LinkFailure{}
	for i := range failing {
		f := &failing[i]
		if f.Since.IsZero() || now.Sub(f.Since) < LinkFailsAfter {
			continue
		}
		if was, ok := first[f.Replica]; ok && compareFailures(&was, f) <= 0 {
			continue
		}
		first[f.Replica] = *f
	}
	if len(first) == 0 {
		return nil
	}
	type scope struct{ environment, service string }
	replicas := map[scope][]string{}
	for i := range routes {
		r := &routes[i]
		key := scope{r.Environment, r.Service}
		for _, s := range r.Replicas {
			if !slices.Contains(replicas[key], s) {
				replicas[key] = append(replicas[key], s)
			}
		}
	}
	out := map[Replica]LinkHold{}
	for key, servers := range replicas {
		answering := slices.ContainsFunc(servers, func(s string) bool {
			_, fails := first[Replica{Server: s, Environment: key.environment, Service: key.service}]
			return !fails
		})
		for _, s := range servers {
			r := Replica{Server: s, Environment: key.environment, Service: key.service}
			if f, fails := first[r]; fails {
				out[r] = LinkHold{LinkFailure: f, PassedOver: answering}
			}
		}
	}
	return out
}

// compareFailures orders the failure that began first first, then by link.
func compareFailures(a, b *LinkFailure) int {
	return cmp.Or(a.Since.Compare(b.Since), strings.Compare(a.Link, b.Link), strings.Compare(a.Database, b.Database))
}

// passOver are the replicas ingress passes over for their links, as Compute takes
// them.
func passOver(holds map[Replica]LinkHold) map[Replica]bool {
	var out map[Replica]bool
	for r := range holds {
		if !holds[r].PassedOver {
			continue
		}
		if out == nil {
			out = map[Replica]bool{}
		}
		out[r] = true
	}
	return out
}
