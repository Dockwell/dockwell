// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/fleet"
	path "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func passPaths(string, *agentv1.MeshPathProbeEndpoint) string { return path.ProbePassed }

func reportPathTests(t *testing.T, m *Manager, reporters map[string]func(*agentv1.MeshReport), outcome func(string, *agentv1.MeshPathProbeEndpoint) string) {
	t.Helper()
	reviewCandidates(t, m)
	if err := m.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	for id, report := range reporters {
		r := proto.CloneOf(m.reports[id])
		checked := time.Now().Unix()
		for _, old := range r.GetPathResults() {
			checked = max(checked, old.GetCheckedUnix()+1)
		}
		r.PathResults = nil
		for _, probe := range m.streams[id].probes.GetPeers() {
			for _, ep := range probe.GetEndpoints() {
				state := outcome(id, ep)
				if state == path.ProbeNotChecked {
					continue
				}
				result := &agentv1.MeshPathProbeResult{
					ServerId: probe.GetServerId(), Endpoint: ep, Outcome: state, CheckedUnix: checked, GrantId: probe.GetGrantId(),
				}
				if state == path.ProbePassed {
					result.RttMicros = 2500
					for _, source := range m.fleet.List() {
						if source.GetId() == id && ep.GetKind() == path.PathIPv4 {
							result.ObservedSource = source.GetNetwork().GetIpv4().GetAddress()
						}
					}
					if ep.GetKind() == path.PathTailscale && len(r.GetTailscaleAddresses()) > 0 {
						result.ObservedSource = r.GetTailscaleAddresses()[0]
					}
				}
				r.PathResults = append(r.PathResults, result)
			}
		}
		report(r)
	}
}

func TestPathsNeedEvidenceAndReview(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		db, _ := storetest.Open(t, backend)
		ctx := t.Context()
		log := slog.New(slog.DiscardHandler)
		if _, err := revision.Setup(ctx, db, log); err != nil {
			t.Fatal(err)
		}
		hub, err := fleet.New(ctx, db, log)
		if err != nil {
			t.Fatal(err)
		}
		engine := revision.New(db, resource.NewRegistry(fleetmesh.Type{}), nil, nil, log)
		m := New(db, engine, hub, log)
		engine.SetMeshPathCheck(m.CheckPaths)
		reporters := map[string]func(*agentv1.MeshReport){}
		for i, id := range []string{"a", "b"} {
			server := store.Server{ID: id, Name: id, CertSerial: id}
			if err := db.Update(ctx, func(tx *store.Tx) error { return tx.CreateServer(ctx, server) }); err != nil {
				t.Fatal(err)
			}
			hub.Joined(server)
			detach, err := hub.Attach(ctx, server, &v1.ServerInventory{Addresses: []string{[]string{"198.51.100.1", "198.51.100.2"}[i]}}, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(detach)
			reporters[id] = m.Connect(ctx, id, func(*agentv1.MeshDesired) error { return nil })
			reporters[id](&agentv1.MeshReport{
				PublicKey: bytes.Repeat([]byte{byte(i + 1)}, 32), SupportsPathProbes: true,
				TailscaleAddresses: []string{[]string{"100.64.0.1", "100.64.0.2"}[i]},
			})
		}
		status := func() *v1.ServerMesh {
			t.Helper()
			out, err := m.Status(ctx)
			if err != nil {
				t.Fatal(err)
			}
			return out.GetServers()[0]
		}
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if m.streams["a"].probes != nil || m.streams["b"].probes != nil || m.pending == "" {
			t.Fatal("unreviewed inventory authorized probes or was not offered for review")
		}
		if row := status(); row.GetReason().GetCode() != "candidate_review" || row.GetAction().GetKind() != "review_plan" {
			t.Fatalf("unreviewed inventory got an incorrect status: %v", row)
		}
		s, err := m.load(ctx, hub.List())
		if err != nil {
			t.Fatal(err)
		}
		by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
		setup, err := m.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
		if err != nil || !engine.TouchesAccess(setup) {
			t.Fatalf("initial approval did not require the mesh passkey: %v", err)
		}
		legacy, _, err := s.candidate(&v1.PlanServerMeshRequest{}, false)
		if err != nil {
			t.Fatal(err)
		}
		legacy.ReviewedPaths, legacy.Candidates = false, nil
		draft, err := m.propose(ctx, s, legacy, nil, by, "Old public mesh draft")
		if err != nil {
			t.Fatal(err)
		}
		if r, err := engine.Change(ctx, draft.Change); err != nil || !r.StaleMeshDraft {
			t.Fatalf("old public draft wasn't marked out of date: %v", err)
		}
		if err := engine.Apply(ctx, draft.Change); !errors.Is(err, revision.ErrStale) {
			t.Fatalf("pre-measurement public draft reached commit: %v", err)
		}
		if err := engine.Apply(ctx, setup.Change); err != nil {
			t.Fatal(err)
		}
		if row := status(); row.GetState() != "checking_paths" || row.GetAddress() == "" || row.GetAction() != nil {
			t.Fatalf("unmeasured approved membership has the wrong status: %v", row)
		}
		reportPathTests(t, m, reporters, func(_ string, ep *agentv1.MeshPathProbeEndpoint) string {
			if ep.GetKind() == path.PathTailscale {
				return path.ProbeNoRoute
			}
			return path.ProbeNoAnswer
		})
		if row := status(); row.GetState() != "no_path" || row.GetBlockedPeer() != "b" ||
			row.GetAction().GetKind() != "configure" || row.GetPeers()[0].GetTests()[0].GetOutcome() != path.ProbeNoAnswer {
			t.Fatalf("failed evidence was lost: %v", row)
		}
		reportPathTests(t, m, reporters, func(_ string, ep *agentv1.MeshPathProbeEndpoint) string {
			if ep.GetKind() == path.PathTailscale {
				return path.ProbePassed
			}
			return path.ProbeNoAnswer
		})
		if row := status(); row.GetState() != "checking_paths" || row.GetAction() != nil ||
			row.GetPeers()[0].GetPlannedPath() != path.PathTailscale {
			t.Fatalf("Tailscale answer did not produce a reviewed fix: %v", row)
		}
		plan, err := m.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
		if err != nil {
			t.Fatal(err)
		}
		if engine.TouchesAccess(plan) || !slices.ContainsFunc(plan.Notes, func(n revision.Note) bool {
			return n.Reason == "mesh_pair_path" && strings.Contains(n.Message, "no answer") && strings.Contains(n.Message, "answered in 2.5 ms")
		}) {
			t.Fatalf("membership plan omitted its probe evidence or approval: %v", plan)
		}
		bReport := m.reports["b"]
		withdrawn := proto.CloneOf(bReport)
		withdrawn.TailscaleAddresses = nil
		reporters["b"](withdrawn)
		if err := engine.Apply(ctx, plan.Change); !errors.Is(err, revision.ErrStale) {
			t.Fatalf("a withdrawn endpoint with a recent pass reached commit: %v", err)
		}
		reporters["b"](bReport)
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if d := m.streams["a"].last; d.GetGeneration() != 2 || d.GetPathMtu() != path.TailscaleMTU || len(d.GetPeers()) != 1 || d.GetPeers()[0].GetEndpoint() != "100.64.0.2:51820" {
			t.Fatalf("the approved tailnet transport was not distributed: %v", d)
		}
		report := proto.CloneOf(m.reports["a"])
		report.Running = true
		report.Peers = []*agentv1.MeshHandshake{{ServerId: "b", LastHandshakeUnix: time.Now().Unix(), ProbePassed: true}}
		reporters["a"](report)
		if row := status(); row.GetState() != "running" || row.GetAction() != nil {
			t.Fatalf("the one-review setup never reached Running: %v", row)
		}
		reportPathTests(t, m, reporters, passPaths)
		plan, err = m.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
		if err != nil || engine.TouchesAccess(plan) {
			t.Fatalf("transport-only plan asked for a second passkey: %v, %v", plan, err)
		}
		reportPathTests(t, m, reporters, func(_ string, ep *agentv1.MeshPathProbeEndpoint) string {
			if ep.GetKind() == path.PathTailscale {
				return path.ProbePassed
			}
			return path.ProbeRefused
		})
		if err := engine.Apply(ctx, plan.Change); !errors.Is(err, revision.ErrStale) {
			t.Fatalf("an expired or failed path plan reached commit: %v", err)
		}

		for _, override := range []string{"192.0.2.22:51820", "", "100.64.0.2:51820", ""} {
			report := proto.CloneOf(m.reports["a"])
			report.Running = true
			report.Peers = []*agentv1.MeshHandshake{{ServerId: "b", LastHandshakeUnix: time.Now().Unix(), ProbePassed: true}}
			reporters["a"](report)
			plan, err := m.Plan(ctx, &v1.PlanServerMeshRequest{ServerId: "b", EndpointOverride: override}, by)
			if err != nil || !engine.TouchesAccess(plan) {
				t.Fatalf("override %q did not get its own approval: %v", override, err)
			}
			if err := engine.Apply(ctx, plan.Change); err != nil {
				t.Fatal(err)
			}
			if err := m.reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			d := m.streams["a"].last
			if d.GetListenPort() == 0 || d.GetPathMtu() != path.TailscaleMTU || d.GetPeers()[0].GetEndpoint() != "100.64.0.2:51820" {
				t.Fatalf("override %q took the running path down: %v", override, d)
			}
			if override == "100.64.0.2:51820" {
				job := m.streams["a"].probes.GetPeers()[0]
				if len(job.GetEndpoints()) != 1 || job.GetEndpoints()[0].GetKind() != path.PathTailscale {
					t.Fatalf("the approved tailnet override lost its kind: %v", job)
				}
			}
		}

		report = proto.CloneOf(m.reports["b"])
		report.TailscaleAddresses = nil
		reporters["b"](report)
		failed := proto.CloneOf(m.reports["a"])
		failed.Peers = nil
		reporters["a"](failed)
		if row := status(); row.GetState() != "no_path" || row.GetBlockedPeer() != "b" ||
			row.GetAction().GetKind() == "" || row.GetReason().GetCode() != "path_lost" {
			t.Fatalf("withdrawn endpoint hid the failed tunnel: %v", row)
		}
	})
}

func TestPathSelectionPrefersProvenPublicFamilies(t *testing.T) {
	a := &spec.FleetMeshMember{ServerId: "a", PublicKey: bytes.Repeat([]byte{1}, 32)}
	b := &spec.FleetMeshMember{ServerId: "b", PublicKey: bytes.Repeat([]byte{2}, 32)}
	s := snapshot{
		paths: pathInventory{
			endpoints: map[string][]*agentv1.MeshPathProbeEndpoint{
				"a": {{Address: "100.64.0.1:51820", Kind: path.PathTailscale}},
				"b": {
					{Address: "198.51.100.2:51820", Kind: path.PathIPv4},
					{Address: "[2001:db8::2]:51820", Kind: path.PathIPv6},
				},
			},
			results: map[pathProbeKey]*agentv1.MeshPathProbeResult{},
		},
	}
	for _, row := range []struct {
		key  pathProbeKey
		want string
	}{
		{pathProbeKey{"b", "a", path.PathTailscale, "100.64.0.1:51820"}, path.PathTailscale},
		{pathProbeKey{"a", "b", path.PathIPv6, "[2001:db8::2]:51820"}, path.PathIPv6},
		{pathProbeKey{"a", "b", path.PathIPv4, "198.51.100.2:51820"}, path.PathIPv4},
	} {
		s.paths.results[row.key] = &agentv1.MeshPathProbeResult{Outcome: path.ProbePassed}
		if got := s.chooseDirect(b, a); got.GetKind() != row.want || path.PathEndpoint(got, row.key.to) != row.key.endpoint {
			t.Fatalf("wanted %s, got %v", row.want, got)
		}
	}
}

func TestAppliedRelayFailsWhenItsEndpointWithdraws(t *testing.T) {
	relay := &spec.FleetMeshMember{ServerId: "relay", OuterAddress: "192.0.2.1"}
	applied := &spec.FleetMeshPath{FirstServer: "a", SecondServer: "b", Kind: path.PathRelay}
	s := snapshot{paths: pathInventory{discovered: map[string][]*agentv1.MeshPathProbeEndpoint{
		"relay": {{Kind: path.PathRelay, Address: "192.0.2.1:51821"}},
	}}}
	if s.pathFailed(applied, relay) {
		t.Fatal("an unchecked relay still present in inventory was marked failed")
	}
	s.paths.discovered["relay"][0].Address = "192.0.2.2:51821"
	if !s.pathFailed(applied, relay) {
		t.Fatal("the live relay's withdrawn endpoint was ignored")
	}
}

func TestPathReportRequiresExactFleetGrant(t *testing.T) {
	now := time.Now()
	approved := &agentv1.MeshPathProbeEndpoint{Kind: path.PathIPv4, Address: "198.51.100.2:51820"}
	cfg := &agentv1.MeshPathProbeConfig{ExpiresUnix: now.Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{
		{ServerId: "b", Endpoints: []*agentv1.MeshPathProbeEndpoint{approved}, GrantId: "reviewed"},
	}}
	result := &agentv1.MeshPathProbeResult{ServerId: "b", Endpoint: approved, Outcome: path.ProbePassed, RttMicros: 1, CheckedUnix: now.Unix(), GrantId: "reviewed"}
	fake := proto.CloneOf(result)
	fake.Endpoint.Address = "198.51.100.3:51820"
	outside := proto.CloneOf(result)
	outside.ServerId = "outside"
	expired := proto.CloneOf(result)
	expired.CheckedUnix = now.Add(-2 * time.Minute).Unix()
	report := &agentv1.MeshReport{PathResults: []*agentv1.MeshPathProbeResult{fake, outside, expired, result, result}}
	got := authorizedPathResults(report, cfg, now)
	if len(got) != 1 || got[0] != result {
		t.Fatalf("accepted an invented, stale or repeated result: %v", got)
	}
}

func TestPathResultsStayMonotonicAcrossReportFormatsAndGrants(t *testing.T) {
	m := New(nil, nil, nil, slog.New(slog.DiscardHandler))
	send := func(*agentv1.MeshDesired) error { return nil }
	a := &agentv1.MeshReport{SupportsPathProbes: true, PublicKey: bytes.Repeat([]byte{1}, 32)}
	b := &agentv1.MeshReport{SupportsPathProbes: true, PublicKey: bytes.Repeat([]byte{2}, 32)}
	reportA := m.Connect(t.Context(), "a", send)
	reportA(a)
	m.Connect(t.Context(), "b", send)(b)
	const endpoint = "198.51.100.2:51820"
	s := snapshot{
		config:  &spec.FleetMesh{EndpointOverrides: map[string]string{"b": endpoint}},
		servers: []*v1.Server{{Id: "a"}, {Id: "b"}},
	}
	now := time.Now()
	configure := func(at time.Time) *agentv1.MeshPathProbePeer {
		t.Helper()
		m.readPathReports(&s)
		s.inventoryPaths(at)
		m.mu.Lock()
		defer m.mu.Unlock()
		stream := m.streams["a"]
		cfg := m.probeConfig(s, "a", stream)
		stream.replaceWithProbes(&agentv1.MeshDesired{}, cfg, false)
		if len(cfg.GetPeers()) != 1 {
			t.Fatalf("expected a grant for b: %v", cfg)
		}
		return cfg.GetPeers()[0]
	}
	grant := configure(now)
	key := pathProbeKey{"a", "b", path.PathIPv4, endpoint}
	check := func(want *agentv1.MeshPathProbeResult) {
		t.Helper()
		m.readPathReports(&s)
		s.inventoryPaths(now)
		if got := s.paths.results[key]; !proto.Equal(want, got) {
			t.Fatalf("got path outcome %v, want %v", got, want)
		}
	}
	report := func(delta bool, rows ...*agentv1.MeshPathProbeResult) {
		r := proto.CloneOf(a)
		r.PathResultsDelta, r.PathResults = delta, rows
		reportA(r)
	}
	failed := &agentv1.MeshPathProbeResult{
		ServerId: "b", Endpoint: grant.GetEndpoints()[0], GrantId: grant.GetGrantId(),
		Outcome: path.ProbeNoAnswer, CheckedUnix: now.Unix(),
	}
	report(false, failed)
	for _, delta := range []bool{true, false} {
		for _, checked := range []int64{failed.GetCheckedUnix() - 1, failed.GetCheckedUnix()} {
			delayed := proto.CloneOf(failed)
			delayed.Outcome, delayed.RttMicros, delayed.CheckedUnix = path.ProbePassed, 1000, checked
			report(delta, delayed)
			check(failed)
		}
	}
	renewed := configure(now.Add(path.ProbeLifetime / 2))
	if renewed.GetGrantId() != grant.GetGrantId() || bytes.Equal(renewed.GetSendKey(), grant.GetSendKey()) {
		t.Fatal("credential renewal replaced the authorization or reused the same key")
	}
	check(failed)

	// The same endpoint on a replacement stream needs new evidence, even
	// before the next distribution has sent its new grant.
	m.Connect(t.Context(), "b", send)(b)
	check(nil)
	replaced := configure(now.Add(path.ProbeLifetime / 2))
	if replaced.GetGrantId() == grant.GetGrantId() {
		t.Fatal("a replacement stream inherited the previous grant")
	}
	passed := proto.CloneOf(failed)
	passed.Outcome, passed.RttMicros, passed.CheckedUnix = path.ProbePassed, 1000, failed.GetCheckedUnix()+1
	report(false, passed)
	check(nil)
	fresh := proto.CloneOf(passed)
	fresh.GrantId = replaced.GetGrantId()
	report(true, fresh)
	check(fresh)

	// Reapproving an endpoint after a different grant was issued cannot
	// resurrect the previous evidence for it.
	s.config.EndpointOverrides["b"] = "198.51.100.3:51820"
	configure(now.Add(path.ProbeLifetime / 2))
	s.config.EndpointOverrides["b"] = endpoint
	restored := configure(now.Add(path.ProbeLifetime / 2))
	if restored.GetGrantId() == replaced.GetGrantId() {
		t.Fatal("a withdrawn destination inherited its retired grant")
	}
	report(true, fresh)
	check(nil)
}

func reviewCandidates(t *testing.T, m *Manager) {
	t.Helper()
	ctx := t.Context()
	s, err := m.load(ctx, m.fleet.List())
	if err != nil {
		t.Fatal(err)
	}
	candidates := s.candidateReview(s.config.GetEndpointOverrides())
	if slices.EqualFunc(candidates, s.config.GetCandidates(), func(a, b *spec.FleetMeshCandidate) bool { return proto.Equal(a, b) }) {
		return
	}
	cfg := proto.CloneOf(s.config)
	cfg.Candidates = candidates
	p, err := m.propose(ctx, s, cfg, nil, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}, "Review test endpoints")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.engine.Apply(ctx, p.Change); err != nil {
		t.Fatal(err)
	}
}

func TestPathWithDifferentObservedSourcesUsesOneInitiator(t *testing.T) {
	a := &spec.FleetMeshMember{ServerId: "a", PublicKey: bytes.Repeat([]byte{1}, 32)}
	b := &spec.FleetMeshMember{ServerId: "b", PublicKey: bytes.Repeat([]byte{2}, 32)}
	ipA, ipB := netip.MustParseAddr("198.51.100.1"), netip.MustParseAddr("198.51.100.2")
	epA, epB := netip.AddrPortFrom(ipA, path.Port).String(), netip.AddrPortFrom(ipB, path.Port).String()
	s := snapshot{paths: pathInventory{
		endpoints: map[string][]*agentv1.MeshPathProbeEndpoint{
			"a": {{Kind: path.PathIPv4, Address: epA}},
			"b": {{Kind: path.PathIPv4, Address: epB}},
		},
		results: map[pathProbeKey]*agentv1.MeshPathProbeResult{
			{"a", "b", path.PathIPv4, epB}: {Outcome: path.ProbePassed, ObservedSource: "203.0.113.1"},
			{"b", "a", path.PathIPv4, epA}: {Outcome: path.ProbePassed, ObservedSource: "203.0.113.2"},
		},
	}}
	got := s.chooseDirect(a, b)
	if got.GetFirstEndpoint() != "" || got.GetSecondEndpoint() != epB {
		t.Fatalf("different SNAT sources produced two fixed firewall sources: %v", got)
	}
	s.paths.results[pathProbeKey{"a", "b", path.PathIPv4, epB}].ObservedSource = ipA.String()
	s.paths.results[pathProbeKey{"b", "a", path.PathIPv4, epA}].ObservedSource = ipB.String()
	got = s.chooseDirect(a, b)
	if got.GetFirstEndpoint() != epA || got.GetSecondEndpoint() != epB {
		t.Fatalf("two confirmed exact sources did not get fixed rules: %v", got)
	}
}
