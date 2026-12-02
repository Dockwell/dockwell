// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"log/slog"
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
	if err := m.reconcile(t.Context()); err != nil {
		t.Fatal(err)
	}
	for id, report := range reporters {
		r := proto.CloneOf(m.reports[id])
		r.PathResults = nil
		for _, probe := range m.streams[id].probes.GetPeers() {
			for _, ep := range probe.GetEndpoints() {
				state := outcome(id, ep)
				if state == path.ProbeNotChecked {
					continue
				}
				result := &agentv1.MeshPathProbeResult{
					ServerId: probe.GetServerId(), Endpoint: ep, Outcome: state, CheckedUnix: time.Now().Unix(),
				}
				if state == path.ProbePassed {
					result.RttMicros = 2500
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
		if row := status(); row.GetState() != "checking_paths" {
			t.Fatalf("unmeasured endpoints have state %q", row.GetState())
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
		if row := status(); row.GetState() != "not_joined" || row.GetAction().GetKind() != "use_tailscale" ||
			row.GetPeers()[0].GetPlannedPath() != path.PathTailscale {
			t.Fatalf("Tailscale answer did not produce a reviewed fix: %v", row)
		}
		by := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
		plan, err := m.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
		if err != nil {
			t.Fatal(err)
		}
		if !engine.TouchesAccess(plan) || !slices.ContainsFunc(plan.Notes, func(n revision.Note) bool {
			return n.Reason == "mesh_pair_path" && strings.Contains(n.Message, "no answer") && strings.Contains(n.Message, "answered in 2.5 ms")
		}) {
			t.Fatalf("membership plan omitted its probe evidence or approval: %v", plan)
		}
		if err := engine.Apply(ctx, plan.Change); err != nil {
			t.Fatal(err)
		}
		if err := m.reconcile(ctx); err != nil {
			t.Fatal(err)
		}
		if d := m.streams["a"].last; d.GetPathMtu() != path.TailscaleMTU || d.GetPeers()[0].GetEndpoint() != "100.64.0.2:51820" {
			t.Fatalf("the approved tailnet transport was not distributed: %v", d)
		}
		reportPathTests(t, m, reporters, passPaths)
		plan, err = m.Plan(ctx, &v1.PlanServerMeshRequest{}, by)
		if err != nil || engine.TouchesAccess(plan) {
			t.Fatalf("transport-only plan asked for a second passkey: %v, %v", plan, err)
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

func TestPathReportRequiresExactFleetGrant(t *testing.T) {
	now := time.Now()
	approved := &agentv1.MeshPathProbeEndpoint{Kind: path.PathIPv4, Address: "198.51.100.2:51820"}
	cfg := &agentv1.MeshPathProbeConfig{ExpiresUnix: now.Add(time.Minute).Unix(), Peers: []*agentv1.MeshPathProbePeer{
		{ServerId: "b", Endpoints: []*agentv1.MeshPathProbeEndpoint{approved}},
	}}
	result := &agentv1.MeshPathProbeResult{ServerId: "b", Endpoint: approved, Outcome: path.ProbePassed, RttMicros: 1, CheckedUnix: now.Unix()}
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
