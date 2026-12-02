// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestPickFleetBuilder(t *testing.T) {
	fleet := []scheduler.Server{
		{ID: "web-1", Name: "web-1", Connected: true},
		{ID: "web-2", Name: "web-2", Connected: true, Labels: map[string]string{"role": "builder"}, Known: true, FreeBytes: 6 << 30},
		{ID: "web-3", Name: "web-3", Cordoned: true, Connected: true, Labels: map[string]string{"role": "builder"}},
		{ID: "web-4", Name: "web-4"},
	}
	for _, tt := range []struct {
		name, want, words string
		setting           *spec.BuildServer
	}{
		{"default", "web-2", "labelled role:builder", nil},
		{"selector", "web-2", "matches role:builder", &spec.BuildServer{Selection: &spec.BuildServer_Selector{Selector: "role:builder"}}},
		{"named", "web-1", "selected builder", &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: "web-1"}}},
		{"cordoned", "web-3", "cordoned", &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: "web-3"}}},
		{"offline", "web-4", "offline", &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: "web-4"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, why, err := chooseBuilder(fleet, []string{"web-1", "web-2"}, tt.setting, func(s scheduler.Server) string {
				if s.Cordoned {
					return "is cordoned"
				}
				return ""
			})
			if err != nil {
				why = err.Error()
			}
			if got.ID != tt.want || !strings.Contains(why, tt.words) {
				t.Fatalf("picked %s (%s), want %s (%s)", got.ID, why, tt.want, tt.words)
			}
			if tt.name == "default" && !strings.Contains(why, "GB memory free") {
				t.Fatalf("the plan omitted memory headroom: %s", why)
			}
		})
	}
	got, why, err := chooseBuilder(fleet, []string{"web-1"}, nil, func(scheduler.Server) string { t.Fatal("the app has one server"); return "" })
	if err != nil || got.ID != "web-1" || why != "first placed server" {
		t.Fatalf("fallback = %s (%s), %v", got.ID, why, err)
	}
	// A name is no server's: a setting kept from before ADR 0128 that names one never
	// sends a build to a server that has the name now.
	renamed := []scheduler.Server{{ID: "srv_B", Name: "web-a", Connected: true}}
	if got, _, err := chooseBuilder(renamed, []string{"srv_B"}, &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: "web-a"}}, func(scheduler.Server) string { return "" }); err == nil {
		t.Errorf("a name picked %s", got.ID)
	}
}

type fleetBuildAgent struct {
	resource.Agent
	builds, pulls int
	remembered    *spec.Service
}

func (*fleetBuildAgent) SupportsFleetImages() bool { return true }
func (*fleetBuildAgent) InspectFleetImage(context.Context, resource.Ref, string) (string, error) {
	return "", nil
}

func (*fleetBuildAgent) BuildImageInputs(_ context.Context, b *resource.FleetBuild, _ *spec.Service) error {
	b.RegistryVersion = "registry@1"
	return nil
}

func (a *fleetBuildAgent) PrepareFleetImage(context.Context, resource.FleetBuild, *spec.Service, map[string]string) (resource.FleetImage, error) {
	a.builds++
	return resource.FleetImage{Digest: "sha256:" + strings.Repeat("a", 64)}, nil
}

func (a *fleetBuildAgent) PullFleetImage(context.Context, resource.FleetBuild, resource.FleetImage, string) error {
	a.pulls++
	return nil
}
func (*fleetBuildAgent) CloseFleetImage(context.Context, string) error { return nil }
func (*fleetBuildAgent) Holds() (map[resource.Ref]int64, string, bool) { return nil, "", false }

func (*fleetBuildAgent) Forget(context.Context, resource.Ref, int64) (bool, error) { return false, nil }

func (a *fleetBuildAgent) Remember(_ context.Context, _ resource.Ref, m proto.Message, _ int, _, _ string) (bool, error) {
	a.remembered = proto.CloneOf(m.(*spec.Service))
	return true, nil
}

func fleetBuildInventory(t *testing.T, db *store.DB, arches map[string]string) {
	t.Helper()
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		for server, architecture := range arches {
			b, err := proto.Marshal(&v1.ServerInventory{Architecture: architecture})
			if err != nil {
				return err
			}
			if err := tx.SaveServerReport(t.Context(), server, store.ServerReport{Inventory: b}, time.Now()); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func fleetGitApp(env string, replicas int32) Edit {
	ed := scaled(env, replicas, "")
	svc := ed.Spec.(*spec.Service)
	svc.GetApp().Image = ""
	svc.Build = &spec.ImageBuild{
		Source:  &spec.ImageBuild_Git{Git: &spec.GitSource{Url: "https://example.com/demo.git", Ref: "refs/heads/main", Commit: strings.Repeat("a", 40)}},
		Builder: spec.ImageBuild_BUILDER_DOCKERFILE,
	}
	return ed
}

func fleetProject(t *testing.T, db *store.DB, env string) resource.Ref {
	t.Helper()
	var project store.Resource
	if err := db.View(t.Context(), func(tx *store.Tx) error {
		envRow, err := tx.GetResourceByID(t.Context(), env)
		if err != nil {
			return err
		}
		project, err = tx.GetResourceByID(t.Context(), envRow.Scope)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return resource.Ref{Kind: "project", Scope: project.Scope, Name: project.Name}
}

func TestFleetBuildPlanOnBothStores(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, f, db := setupFleet(t, backend, map[string]float64{"srv_A": 0.2, "srv_B": 0.6, "srv_C": 0.41})
		for _, s := range f {
			s.agent = &fleetBuildAgent{Agent: s.agent}
		}
		apply(t, e, propose(t, e, "Designate builder", labelled("srv_C", map[string]string{"role": "builder"})))
		env := production(t, db)
		fleetBuildInventory(t, db, map[string]string{"srv_A": "amd64", "srv_B": "amd64", "srv_C": "amd64"})
		ed := fleetGitApp(env, 3)
		// The first plan must refuse when neither an enabled mesh nor a private
		// project repository can reach the replicas.
		if _, err := e.Propose(t.Context(), Proposal{Actor: SystemActor, Via: ViaAutomatic, Edits: []Edit{ed}}); err == nil || !strings.Contains(err.Error(), "configure a private build registry") {
			t.Fatalf("planning without a route = %v", err)
		}
		apply(t, e, propose(t, e, "Set a build registry", Edit{
			Ref:  fleetProject(t, db, env),
			Spec: &spec.Project{BuildRegistry: &spec.BuildRegistry{Repository: "registry.example.com/demo/images", Login: "demo"}},
		}))
		p := propose(t, e, "Deploy the app", ed)
		if len(p.FleetBuilds) != 1 || p.FleetBuilds[0].Server != "srv_C" ||
			p.FleetBuilds[0].Build == nil || !strings.HasPrefix(p.FleetBuilds[0].RegistryReference, "registry.example.com/demo/images:dw-") ||
			!strings.Contains(noteOf(p, "build_transfer"), "registry.example.com/demo/images") {
			t.Fatalf("unexpected fleet build plan %+v", p.FleetBuilds)
		}
		targets := p.FleetBuilds[0].Targets
		if len(targets) != 2 || slices.ContainsFunc(targets, func(target resource.FleetBuildTarget) bool { return target.Server == "srv_C" }) {
			t.Fatalf("unexpected destinations %+v", targets)
		}
		saved, err := DecodePlan(stored(t, db, p.Change).Plan)
		if err != nil || len(saved.FleetBuilds) != 1 || buildFingerprint(saved.FleetBuilds[0]) != buildFingerprint(p.FleetBuilds[0]) {
			t.Fatalf("persisted plan = %v, %v", saved, err)
		}
		apply(t, e, p)
		for _, server := range []string{"srv_A", "srv_B", "srv_C"} {
			a := f[server].agent.(*fleetBuildAgent)
			if server == p.FleetBuilds[0].Server && (a.builds != 1 || a.pulls != 0) ||
				server != p.FleetBuilds[0].Server && (a.builds != 0 || a.pulls != 1) {
				t.Fatalf("%s ran %d builds and %d pulls", server, a.builds, a.pulls)
			}
		}
		if got := placedOn(t, db, ed.Ref); !slices.Equal(got, []string{"srv_A", "srv_B", "srv_C"}) {
			t.Fatalf("applied placements %v", got)
		}
	})
}

func TestFleetBuilderLabelAndScaleUpOnBothStores(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, f, db := setupFleet(t, backend, map[string]float64{"srv_A": 0.9, "srv_B": 0.6, "srv_C": 0.4})
		for _, s := range f {
			s.agent = &fleetBuildAgent{Agent: s.agent}
		}
		fleetBuildInventory(t, db, map[string]string{"srv_A": "amd64", "srv_B": "amd64", "srv_C": "arm64"})
		apply(t, e, propose(t, e, "Designate builder", labelled("srv_C", map[string]string{"role": "builder"})))
		env := production(t, db)
		ed := fleetGitApp(env, 1)
		p := propose(t, e, "Deploy Git on one server without the mesh", ed)
		if len(p.FleetBuilds) != 0 || len(p.Servers) != 1 || p.Servers[0].Server != "srv_A" {
			t.Fatalf("single placement depends on a builder label: %+v, %+v", p.FleetBuilds, p.Servers)
		}
		apply(t, e, p)
		tag := running(t, f["srv_A"], ed.Ref)

		apply(t, e, propose(t, e, "Set a build registry", Edit{
			Ref:  fleetProject(t, db, env),
			Spec: &spec.Project{BuildRegistry: &spec.BuildRegistry{Repository: "registry.example.com/demo/images", Login: "demo"}},
		}))
		ed = fleetGitApp(env, 2)
		ed.Spec.(*spec.Service).GetApp().Image = tag
		p = propose(t, e, "Add a replica using the existing build", ed)
		if len(p.FleetBuilds) != 1 || p.FleetBuilds[0].Build != nil || p.FleetBuilds[0].Server != "srv_A" {
			t.Fatalf("scale-up delivery = %+v", p.FleetBuilds)
		}
		for _, server := range p.Servers {
			if server.Server == "srv_A" && len(server.Steps) > 0 {
				t.Fatalf("scale-up touches the running replica: %+v", server.Steps)
			}
		}
		apply(t, e, p)
		if got := f["srv_A"].agent.(*fleetBuildAgent).remembered; !got.GetBuild().GetDistributed() || got.GetApp().GetImage() != tag {
			t.Fatalf("the running replica did not keep its delivery policy: %+v", got)
		}

		ed = fleetGitApp(env, 2)
		p = propose(t, e, "Build a new revision", ed)
		note := noteOf(p, "build_server")
		if len(p.FleetBuilds) != 1 || p.FleetBuilds[0].Server != "srv_A" ||
			!strings.Contains(note, "first placed server") || !strings.Contains(note, "different architecture") {
			t.Fatalf("label fallback = %+v, %q", p.FleetBuilds, note)
		}
	})
}

type fleetPrepareWithoutReply struct {
	fleetBuildAgent
	opened, closed string
}

func (a *fleetPrepareWithoutReply) PrepareFleetImage(_ context.Context, b resource.FleetBuild, _ *spec.Service, tickets map[string]string) (resource.FleetImage, error) {
	a.opened = b.Publication
	if len(tickets) != 1 || a.opened == "" {
		return resource.FleetImage{}, errors.New("prepare did not get a publication ID and a ticket")
	}
	return resource.FleetImage{}, context.DeadlineExceeded
}

func (a *fleetPrepareWithoutReply) CloseFleetImage(_ context.Context, publication string) error {
	a.closed = publication
	return nil
}

func TestFleetClosesPublicationWhenPrepareLosesItsReply(t *testing.T) {
	e, f, _ := setup(t, store.SQLite, "srv_A")
	a := &fleetPrepareWithoutReply{fleetBuildAgent: fleetBuildAgent{Agent: f["srv_A"].agent}}
	f["srv_A"].agent = a
	b := resource.FleetBuild{Server: "srv_A", Targets: []resource.FleetBuildTarget{{Server: "srv_B"}}}
	err := e.prepareFleetBuild(t.Context(), b, nil, "", nil)
	if !errors.Is(err, context.DeadlineExceeded) || a.opened == "" || a.closed != a.opened {
		t.Fatalf("prepare error %v with publication %q and close %q", err, a.opened, a.closed)
	}
}

func TestProjectBuildPlansPreserveAndClearSettings(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, _, db := setup(t, backend, "srv_A", "srv_B")
		ref := fleetProject(t, db, production(t, db))
		builder := &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: "srv_B"}}
		registry := &spec.BuildRegistry{Repository: "registry.example.com/team/images", Login: "images"}
		edit := func(summary string, p *spec.Project) {
			t.Helper()
			apply(t, e, propose(t, e, summary, Edit{Ref: ref, Spec: p}))
		}
		read := func() *spec.Project {
			t.Helper()
			var p spec.Project
			if err := db.View(t.Context(), func(tx *store.Tx) error {
				row, err := tx.GetResource(t.Context(), string(ref.Kind), ref.Scope, ref.Name)
				if err != nil {
					return err
				}
				return proto.Unmarshal(row.Spec, &p)
			}); err != nil {
				t.Fatal(err)
			}
			return &p
		}
		edit("Set build server", &spec.Project{BuildServer: builder})
		edit("Set build registry", &spec.Project{BuildRegistry: registry})
		edit("Rename project", &spec.Project{DisplayName: "Shop"})
		if got := read(); !proto.Equal(got.GetBuildServer(), builder) || !proto.Equal(got.GetBuildRegistry(), registry) {
			t.Fatalf("rename lost a build setting: %v", got)
		}
		edit("Select the automatic builder", &spec.Project{DisplayName: "Shop", BuildServer: &spec.BuildServer{}})
		if got := read(); got.GetBuildServer() != nil || !proto.Equal(got.GetBuildRegistry(), registry) {
			t.Fatalf("clearing the build server changed the wrong setting: %v", got)
		}
		edit("Clear build registry", &spec.Project{DisplayName: "Shop", BuildRegistry: &spec.BuildRegistry{}})
		if got := read(); got.GetBuildRegistry() != nil || got.GetDisplayName() != "Shop" {
			t.Fatalf("clearing the build registry changed the wrong setting: %v", got)
		}
	})
}

type retainedFleetAgent struct {
	fleetBuildAgent
	images   map[string]string
	ran      []string
	failPull bool
}

func (a *retainedFleetAgent) InspectFleetImage(_ context.Context, _ resource.Ref, image string) (string, error) {
	return a.images[image], nil
}

func (a *retainedFleetAgent) PrepareFleetImage(_ context.Context, b resource.FleetBuild, _ *spec.Service, _ map[string]string) (resource.FleetImage, error) {
	if b.Build != nil {
		a.builds++
		a.images[b.Image] = fmt.Sprintf("sha256:%064x", a.builds)
	}
	digest := a.images[b.Image]
	if digest == "" || b.ImageID != "" && b.ImageID != digest {
		return resource.FleetImage{}, errors.New("the source has no matching image")
	}
	return resource.FleetImage{Digest: digest}, nil
}

func (a *retainedFleetAgent) PullFleetImage(_ context.Context, b resource.FleetBuild, image resource.FleetImage, _ string) error {
	if a.failPull {
		return errors.New("the replica could not receive the saved image")
	}
	a.pulls++
	a.images[b.Image] = image.Digest
	return nil
}

func (a *retainedFleetAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	svc, _ := desired.(*spec.Service)
	if svc.GetBuild().GetDistributed() {
		image := svc.GetApp().GetImage()
		if a.images[image] == "" {
			return errors.New("replica is missing the requested image")
		}
		a.ran = append(a.ran, image)
	}
	if err := a.Agent.Apply(ctx, step, desired); err != nil {
		return err
	}
	if svc.GetBuild().GetDistributed() {
		resource.Report(ctx, resource.Outcome{LocalImageID: a.images[svc.GetApp().GetImage()]})
	}
	return nil
}

func TestFleetRollbackRestoresEveryReplicaOnBothStores(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		e, f, db := setupFleet(t, backend, map[string]float64{"srv_A": .9, "srv_B": .6, "srv_C": .4})
		for _, s := range f {
			s.agent = &retainedFleetAgent{fleetBuildAgent: fleetBuildAgent{Agent: s.agent}, images: map[string]string{}}
		}
		fleetBuildInventory(t, db, map[string]string{"srv_A": "amd64", "srv_B": "amd64", "srv_C": "amd64"})
		env := production(t, db)
		apply(t, e, propose(t, e, "Set the project builder and registry", Edit{
			Ref: fleetProject(t, db, env),
			Spec: &spec.Project{
				BuildServer:   &spec.BuildServer{Selection: &spec.BuildServer_Server{Server: "srv_A"}},
				BuildRegistry: &spec.BuildRegistry{Repository: "registry.example.com/team/images", Login: "images"},
			},
		}))
		// An explicitly empty app selector still inherits the project setting.
		single := fleetGitApp(env, 1)
		single.Spec.(*spec.Service).Build.BuildServer = &spec.BuildServer{}
		if p := propose(t, e, "Check the project builder on one server", single); len(p.FleetBuilds) != 1 || p.FleetBuilds[0].Server != "srv_A" {
			t.Fatalf("one replica ignored the project setting: %+v", p.FleetBuilds)
		}
		var appID string
		var tags []string
		ed := fleetGitApp(env, 3)
		for range 4 {
			p := propose(t, e, "Build and deploy", ed)
			appID = p.Resources[0].ID
			apply(t, e, p)
			tags = append(tags, p.FleetBuilds[0].Image)
		}
		for _, server := range []string{"srv_B", "srv_C"} {
			delete(f[server].agent.(*retainedFleetAgent).images, tags[1])
		}
		rollback := func(revision int) (*Plan, error) {
			return e.RollBackTo(t.Context(), appID, revision, func(store.Resource, proto.Message) (string, []Note) {
				return "Roll back web", nil
			}, By{Actor: "usr_test"})
		}
		p, err := rollback(2)
		if err != nil {
			t.Fatal(err)
		}
		if len(p.FleetBuilds) != 1 {
			t.Fatalf("rollback did not plan image delivery: %+v", p.FleetBuilds)
		}
		b := p.FleetBuilds[0]
		if b.Server != "srv_A" || b.Build != nil || b.Image != tags[1] || len(b.Targets) != 2 || len(b.Holders) != 1 {
			t.Fatalf("unexpected rollback delivery: %+v", b)
		}
		for _, s := range f {
			s.agent.(*retainedFleetAgent).ran = nil
		}
		failing := f["srv_C"].agent.(*retainedFleetAgent)
		failing.failPull = true
		if err := e.Apply(t.Context(), p.Change); err == nil {
			t.Fatal("rollback applied despite a failed transfer")
		}
		for server, s := range f {
			a := s.agent.(*retainedFleetAgent)
			if slices.Contains(a.ran, tags[1]) || running(t, s, ed.Ref) != tags[3] {
				t.Fatalf("%s changed when a replica could not receive the rollback image", server)
			}
		}
		failing.failPull = false
		p, err = rollback(2)
		if err != nil {
			t.Fatal(err)
		}
		apply(t, e, p)
		for server, s := range f {
			if got := running(t, s, ed.Ref); got != tags[1] {
				t.Fatalf("%s runs %s, want %s on all replicas", server, got, tags[1])
			}
			delete(s.agent.(*retainedFleetAgent).images, tags[0])
		}
		if got := f["srv_A"].agent.(*retainedFleetAgent).builds; got != 4 {
			t.Fatalf("rollback rebuilt the app: %d builds", got)
		}
		if _, err := rollback(1); !errors.Is(err, ErrCantUndo) || !strings.Contains(err.Error(), "no replica can roll back") {
			t.Fatalf("plan for a pruned build = %v", err)
		}
	})
}
