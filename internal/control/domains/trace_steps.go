// SPDX-License-Identifier: AGPL-3.0-only

package domains

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/route"
)

// ingressStep is whether a server serves the domain, as Traffic path says.
// isCloudflare says whether an address is Cloudflare's own.
func isCloudflare(a netip.Addr) bool { return ingress.IsCloudflare(a) }

// shown is an address as the caller may see it: a private one, which public DNS
// can return, only to an install admin; "" to anyone else, said as "a private
// address".
func (t *tracer) shown(a string) string {
	ip, err := netip.ParseAddr(a)
	if t.admin || err != nil || netguard.ForbiddenAtDial(ip, netguard.Options{}) == "" {
		return a
	}
	return ""
}

// standing is whether a server serves the domain at the address families the
// DNS answer reaches it by, each judged on its own: a family that fails fails it;
// one not looked at yet leaves it unknown. With none reached, as when DNS wasn't
// read, its standing over every family.
func (t *tracer) standing(id string, reached []netip.Addr) (healthy, known bool) {
	if len(reached) == 0 {
		return t.h.Fleet.Standing(id, t.domain)
	}
	healthy, known = true, true
	for _, a := range reached {
		h, k := t.h.Fleet.FamilyStanding(id, t.domain, familyOf(a))
		switch {
		case k && !h:
			return false, true
		case !k:
			known = false
		}
	}
	return healthy && known, known
}

func (t *tracer) ingressStep(srv *dockwellv1.Server, st fleetingress.Status, fleet bool, reached []netip.Addr) *dockwellv1.TraceStep {
	step := &dockwellv1.TraceStep{Kind: dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS, State: dockwellv1.TraceState_TRACE_STATE_OK}
	problem := func(tp dockwellv1.TrafficProblem, message string) {
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_INGRESS_NOT_SERVING
		step.TrafficProblem = tp
		// The agent's own words can name private ranges and Docker networks, as a
		// subnet conflict's do: an install admin reads them, anyone else the
		// structured problem the panel words.
		step.IngressProblem = srv.GetIngress().GetProblem()
		if t.admin {
			step.Message = message
		}
	}
	switch {
	case srv == nil:
		step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
	case srv.GetConnection() == dockwellv1.Connection_CONNECTION_PENDING:
		problem(dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_WAITING_AGENT, "")
	case srv.GetConnection() != dockwellv1.Connection_CONNECTION_CONNECTED:
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_INGRESS_DOWN
		step.TrafficProblem = dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_OFFLINE
	case fleet:
		old := false
		if t.h.Agents != nil {
			if session, ok := t.h.Agents.Session(srv.GetId()); ok && !session.BalancesFleet() {
				old = true
			}
		}
		healthy, known := t.standing(srv.GetId(), reached)
		tp, message := ingressProblem(srv, old, st.Result.GetRemotesClosed(), known, healthy)
		switch {
		case tp == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED && known && healthy:
			// It still serves, from its own replicas.
			step.State, step.TrafficProblem = dockwellv1.TraceState_TRACE_STATE_NOTE, tp
		case tp == dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_REMOTES_CLOSED && !known:
			// Whether it still serves from its own replicas isn't known yet.
			step.State, step.TrafficProblem = dockwellv1.TraceState_TRACE_STATE_UNKNOWN, tp
		case tp != dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_UNSPECIFIED:
			problem(tp, message)
		case !known:
			// The record keeper hasn't looked yet.
			step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
		}
	case srv.GetIngress().GetProblem() != dockwellv1.IngressProblem_INGRESS_PROBLEM_UNSPECIFIED:
		problem(dockwellv1.TrafficProblem_TRAFFIC_PROBLEM_INGRESS, srv.GetIngress().GetMessage())
	}
	return step
}

// readable says whether the caller may read a domain of the install.
func (t *tracer) readable(domain string) bool {
	if t.admin {
		return true
	}
	routes := t.w.byDomain[domain]
	return len(routes) > 0 && mayReadIn(t, routes[0].projectID)
}

// controlServer is the control server's ID, as the fleet lists it.
func (t *tracer) controlServer() string {
	if t.h.Fleet == nil || t.h.Fleet.Servers == nil {
		return ""
	}
	for _, s := range t.h.Fleet.Servers() {
		if s.GetControlServer() {
			return s.GetId()
		}
	}
	return ""
}

// certificateStep is the certificate the route takes on a server, its holder as
// a plan's key rules pick it (certificate.HolderOf), its approval and its
// delivery read apart, and only names of domains the caller may read.
func (t *tracer) certificateStep(_ context.Context, srv *dockwellv1.Server, r *tracedRoute) *dockwellv1.TraceStep {
	step := &dockwellv1.TraceStep{Kind: dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE, State: dockwellv1.TraceState_TRACE_STATE_OK}
	if r == nil {
		r = &t.routes[0]
	}
	rt := r.spec
	tc := &dockwellv1.TraceCertificate{}
	step.Certificate = tc
	if rt.GetTls() != "" {
		// The domain takes no certificate.
		return step
	}
	if rt.GetCustomCert() != nil {
		tc.Holder = dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_CUSTOM
		return step
	}
	server := srv.GetId()
	// How the route proves its domain, as the certificates by DNS read it: a fleet
	// route by DNS, by the control plane alone; one left automatic as its last
	// plan applied decided (revision.Proofs); otherwise as it says.
	proof := rt.GetProof()
	switch {
	case rt.GetFleet() != nil:
		proof = route.ProofDNS
	case proof == "":
		proof = t.w.proofs[r.res.Scope+"/"+r.res.Name]
	}
	kind, holder, shared := certificate.HolderOf(rt, t.w.shared, r.projectID, server, t.controlServer(), t.h.panelDomains())
	held, isHeld := t.w.holdings[holder]
	switch {
	case proof != route.ProofDNS:
		// The server's proxy gets it by HTTP; the control plane holds nothing of it.
		tc.Holder = dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_PROXY
	case kind == certificate.HolderOwnerFleet || kind == certificate.HolderFleet:
		tc.Holder = dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_FLEET
	case kind == certificate.HolderShared:
		tc.Holder = dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_SHARED
		if t.admin {
			tc.SharedName = shared.Name
		}
	default:
		tc.Holder = dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_SERVER
	}
	if tc.Holder == dockwellv1.TraceCertificateHolder_TRACE_CERTIFICATE_HOLDER_PROXY {
		return step
	}
	if !isHeld {
		step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
		return step
	}
	tc.Held = true
	tc.NotAfter = timestamppb.New(held.NotAfter)
	for _, n := range held.Names {
		// A server's own certificate and a shared one can name other projects'
		// domains: the caller sees only those they may read, and not how many
		// others there are.
		if t.readable(n) {
			tc.Names = append(tc.Names, n)
		}
	}
	tc.Approved = t.w.keys[server][holder]
	tc.Delivered = slices.Contains(held.Delivered, server)
	switch {
	case !tc.Approved:
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_CERTIFICATE_WAITING_KEY
	case !tc.Delivered:
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_CERTIFICATE_NOT_TAKEN
	case held.NotAfter.Sub(t.now) < certificateSoon:
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_CERTIFICATE_EXPIRING
	}
	return step
}

// meshPaths are, by ingress server and then by peer, the private network's
// selected path between them (ADR 0127), read once per trace.
func (t *tracer) meshPaths(ctx context.Context) map[string]map[string]string {
	if t.paths != nil || t.h.MeshStatus == nil {
		return t.paths
	}
	t.paths = map[string]map[string]string{}
	status, err := t.h.MeshStatus(ctx)
	if err != nil {
		return t.paths
	}
	for _, s := range status.GetServers() {
		peers := map[string]string{}
		for _, p := range s.GetPeers() {
			peers[p.GetServerId()] = p.GetPath()
		}
		t.paths[s.GetServerId()] = peers
	}
	return t.paths
}

// replicaStep is the replicas a server lists for the route, how it picks one, and
// the path to each.
func (t *tracer) replicaStep(ctx context.Context, out *dockwellv1.RequestTrace, srv *dockwellv1.Server, st fleetingress.Status, fleet bool, r *tracedRoute) *dockwellv1.TraceStep {
	step := &dockwellv1.TraceStep{Kind: dockwellv1.TraceStepKind_TRACE_STEP_KIND_REPLICA, State: dockwellv1.TraceState_TRACE_STATE_OK}
	step.Balancing = dockwellv1.TrafficBalancing_TRAFFIC_BALANCING_LEAST_CONNECTIONS
	if r.spec.GetFleet().GetSticky() {
		step.Balancing = dockwellv1.TrafficBalancing_TRAFFIC_BALANCING_STICKY
	}
	servers := map[string]*dockwellv1.Server{}
	if t.h.Fleet != nil && t.h.Fleet.Servers != nil {
		for _, s := range t.h.Fleet.Servers() {
			servers[s.GetId()] = s
		}
	}
	region := srv.GetLabels()[fleetingress.RegionLabel]
	healthy := 0
	if !fleet {
		// One server: its own replicas, as its health says.
		h := t.h.Fleet.Replica(resource.Ref{Kind: "service", Scope: r.res.Scope, Name: r.spec.GetService()}, srv.GetId())
		tr := &dockwellv1.TraceReplica{Service: r.spec.GetService(), ServerId: srv.GetId(), ServerName: srv.GetName(), Region: region, Local: true, SameRegion: true}
		switch h {
		case dockwellv1.HealthState_HEALTH_STATE_HEALTHY, dockwellv1.HealthState_HEALTH_STATE_NO_CHECK:
			tr.Healthy = true
			healthy++
		case dockwellv1.HealthState_HEALTH_STATE_UNKNOWN, dockwellv1.HealthState_HEALTH_STATE_UNSPECIFIED, dockwellv1.HealthState_HEALTH_STATE_STARTING:
			step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
		case dockwellv1.HealthState_HEALTH_STATE_UNHEALTHY, dockwellv1.HealthState_HEALTH_STATE_NOT_RUNNING, dockwellv1.HealthState_HEALTH_STATE_PAUSED:
			// Not serving: no replica it can reach, below.
		}
		step.Replicas = append(step.Replicas, tr)
		if healthy == 0 && step.State != dockwellv1.TraceState_TRACE_STATE_UNKNOWN {
			step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_REPLICA_NONE
		}
		return step
	}
	if st.Result == nil || st.Stale(t.now) {
		step.State = dockwellv1.TraceState_TRACE_STATE_UNKNOWN
		if st.Result == nil && errors.Is(st.Err, context.DeadlineExceeded) {
			step.State = dockwellv1.TraceState_TRACE_STATE_PENDING
		}
		t.unknown(out, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_STALE_STATUS, srv.GetId(), srv.GetName(), st.ReadAt)
		return step
	}
	paths := t.meshPaths(ctx)
	relay := false
	for _, u := range st.Result.GetUpstreams() {
		if u.GetEnvironment() != r.res.Scope || u.GetName() != r.res.Name {
			continue
		}
		to := u.GetServerId()
		if to == "" {
			to = srv.GetId()
		}
		other := servers[to]
		tr := &dockwellv1.TraceReplica{
			Service: r.spec.GetService(), ServerId: to, ServerName: cmpOr(other.GetName(), to),
			Region: other.GetLabels()[fleetingress.RegionLabel], Healthy: u.GetHealthy(), InFlight: u.GetInFlight(),
			Local: to == srv.GetId(),
		}
		tr.SameRegion = tr.Local || region == "" || tr.GetRegion() == region
		if !tr.Local {
			tr.MeshPath = paths[srv.GetId()][to]
		}
		if t.admin {
			tr.Address = cmpOr(u.GetFleetAddress(), u.GetAddress())
		}
		if tr.Healthy {
			healthy++
			relay = relay || tr.GetMeshPath() == mesh.PathRelay
		}
		step.Replicas = append(step.Replicas, tr)
	}
	switch {
	case healthy == 0:
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_PROBLEM, dockwellv1.TraceProblem_TRACE_PROBLEM_REPLICA_NONE
	case relay:
		step.State, step.Problem = dockwellv1.TraceState_TRACE_STATE_NOTE, dockwellv1.TraceProblem_TRACE_PROBLEM_REPLICA_RELAY
	}
	if healthy > 1 {
		t.unknown(out, dockwellv1.TraceUnknownKind_TRACE_UNKNOWN_KIND_WHICH_REPLICA, "", "", time.Time{})
	}
	return step
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// rank orders states from passing to failing.
func rank(s dockwellv1.TraceState) int {
	switch s {
	case dockwellv1.TraceState_TRACE_STATE_PROBLEM:
		return 4
	case dockwellv1.TraceState_TRACE_STATE_UNKNOWN, dockwellv1.TraceState_TRACE_STATE_PENDING:
		return 3
	case dockwellv1.TraceState_TRACE_STATE_NOTE:
		return 2
	case dockwellv1.TraceState_TRACE_STATE_UNSPECIFIED, dockwellv1.TraceState_TRACE_STATE_OK:
	}
	return 1
}

// worst is how a server stands overall.
func worst(steps []*dockwellv1.TraceStep) dockwellv1.TraceState {
	out := dockwellv1.TraceState_TRACE_STATE_OK
	for _, s := range steps {
		if rank(s.GetState()) > rank(out) {
			out = s.GetState()
		}
	}
	return out
}

// result is the trace's one line: the first step that fails, in the order a
// request takes them, with how many servers share it.
func (t *tracer) result(out *dockwellv1.RequestTrace) *dockwellv1.TraceResult {
	var of uint32
	for _, ti := range out.GetIngress() {
		if !t.judged || ti.GetReached() {
			of++
		}
	}
	kinds := []dockwellv1.TraceStepKind{
		dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS, dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS,
		dockwellv1.TraceStepKind_TRACE_STEP_KIND_CERTIFICATE, dockwellv1.TraceStepKind_TRACE_STEP_KIND_ROUTE,
		dockwellv1.TraceStepKind_TRACE_STEP_KIND_REPLICA,
	}
	// first finds, in the order a request takes the steps, the first one in
	// any of states, across every server, with how many servers share it.
	first := func(states ...dockwellv1.TraceState) *dockwellv1.TraceResult {
		for _, kind := range kinds {
			for _, s := range out.GetSteps() {
				if s.GetKind() == kind && slices.Contains(states, s.GetState()) {
					res := &dockwellv1.TraceResult{State: s.GetState(), Step: kind, Problem: s.GetProblem(), Of: of}
					if kind == dockwellv1.TraceStepKind_TRACE_STEP_KIND_DNS {
						res.Address, res.ServerName = t.shown(t.dnsAddress), t.dnsServer
						res.PrivateAddress = t.dnsAddress != "" && res.GetAddress() == ""
					}
					return res
				}
			}
			var res *dockwellv1.TraceResult
			for _, ti := range out.GetIngress() {
				if t.judged && !ti.GetReached() {
					// DNS sends no visitor there, so it fails nobody's request.
					continue
				}
				for _, s := range ti.GetSteps() {
					if s.GetKind() != kind || !slices.Contains(states, s.GetState()) {
						continue
					}
					if res == nil {
						res = &dockwellv1.TraceResult{State: s.GetState(), Step: kind, Problem: s.GetProblem(), Of: of, ServerId: ti.GetServerId(), ServerName: ti.GetServerName()}
						if len(ti.GetAddresses()) > 0 {
							res.Address = ti.GetAddresses()[0]
						}
					}
					res.Servers++
				}
			}
			if res != nil {
				return res
			}
		}
		return nil
	}
	if res := first(dockwellv1.TraceState_TRACE_STATE_PROBLEM); res != nil {
		return res
	}
	// A step every request needs that Dockwell can't resolve keeps the trace from
	// passing: it says which, and the steps after it are as Dockwell knows them.
	if res := first(dockwellv1.TraceState_TRACE_STATE_PENDING, dockwellv1.TraceState_TRACE_STATE_UNKNOWN); res != nil {
		return res
	}
	res := &dockwellv1.TraceResult{State: dockwellv1.TraceState_TRACE_STATE_OK, Of: of}
	replicas := map[string]bool{}
	for _, ti := range out.GetIngress() {
		if t.judged && !ti.GetReached() {
			continue
		}
		for _, s := range ti.GetSteps() {
			if s.GetKind() == dockwellv1.TraceStepKind_TRACE_STEP_KIND_INGRESS && rank(s.GetState()) <= rank(dockwellv1.TraceState_TRACE_STATE_NOTE) {
				res.IngressCount++
			}
			for _, r := range s.GetReplicas() {
				if r.GetHealthy() {
					replicas[r.GetService()+"@"+r.GetServerId()] = true
				}
			}
		}
	}
	res.ReplicaCount = uint32(len(replicas)) //nolint:gosec // a fleet's replicas
	return res
}
