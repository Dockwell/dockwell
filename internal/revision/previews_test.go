// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/route/routehash"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/secrets/secretstest"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type fakePreviewSources struct {
	commits map[string]string // branch -> commit
	logins  []string
	refs    []string
}

func (f *fakePreviewSources) Resolve(ctx context.Context, _, ref string) (string, string, error) {
	f.logins = append(f.logins, GitLoginOf(ctx))
	f.refs = append(f.refs, ref)
	branch := strings.TrimPrefix(ref, "refs/heads/")
	c, ok := f.commits[branch]
	if !ok {
		return "", "", errors.New("branch not found")
	}
	return c, "refs/heads/" + branch, nil
}

type fakePreviewBuilder struct {
	eng     *dockertest.Engine
	volumes []string
	commits []string
	images  []string
}

func (b *fakePreviewBuilder) Has(_ context.Context, image string) (bool, error) {
	return false, nil
}

func (b *fakePreviewBuilder) Build(_ context.Context, req service.BuildRequest) error {
	b.commits = append(b.commits, req.Commit)
	b.images = append(b.images, req.Image)
	b.eng.AddLocalImage(req.Image, dockertest.Image{
		Config:  docker.Config{Cmd: []string{"app"}},
		Volumes: slices.Clone(b.volumes),
	})
	return nil
}

type previewFixture struct {
	dbFile   string
	e        *Engine
	db       *store.DB
	agents   onDocker
	builders map[string]*fakePreviewBuilder
	docker   map[string]*dockertest.Engine
	kept     map[string]*volume.Kept
	ingress  map[string]*memIngress
	projID   string
	staging  string
}

func setupPreviewEngine(t *testing.T, serverIDs ...string) *previewFixture {
	t.Helper()
	if len(serverIDs) == 0 {
		serverIDs = []string{"srv_A"}
	}
	db, dbFile := storetest.Open(t, store.SQLite)
	if _, err := Setup(t.Context(), db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	agents := onDocker{}
	builders := map[string]*fakePreviewBuilder{}
	dockers := map[string]*dockertest.Engine{}
	kepts := map[string]*volume.Kept{}
	ingresses := map[string]*memIngress{}
	if err := db.Update(t.Context(), func(tx *store.Tx) error {
		for _, sid := range serverIDs {
			if err := tx.CreateServer(t.Context(), store.Server{ID: sid, Name: sid, CreatedAt: now, CertSerial: sid, CertNotAfter: now.Add(time.Hour)}); err != nil {
				return err
			}
			eng := dockertest.New(t)
			eng.Mountpoints = true
			eng.Registry["nginx:1.27"] = dockertest.Image{Config: docker.Config{Cmd: []string{"nginx"}}}
			eng.Registry["postgres:17"] = dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Volumes: []string{"/var/lib/postgresql/data"}}
			eng.Registry["ghcr.io/acme/private:1"] = dockertest.Image{Config: docker.Config{Cmd: []string{"app"}}}
			client := eng.Client()
			kept := &volume.Kept{}
			helper := filepath.Join(t.TempDir(), "dockwell")
			if err := os.WriteFile(helper, []byte("#!agent\n"), 0o600); err != nil {
				return err
			}
			runner := &backup.Runner{Client: client, Root: t.TempDir(), Binary: helper}
			builder := &fakePreviewBuilder{eng: eng}
			containers := container.Driver{Runtime: &container.Docker{Client: client, Settle: time.Millisecond, Poll: time.Millisecond, Soak: -1, Deleted: kept, Files: &container.Files{Client: client, Dir: t.TempDir()}}}
			ing := &memIngress{routes: map[resource.Ref]*resourcev1.Route{}}
			dockers[sid] = eng
			kepts[sid] = kept
			ingresses[sid] = ing
			builders[sid] = builder
			agents[sid] = resource.Local{
				Server: sid,
				Drivers: resource.NewRegistry(
					&containers,
					&service.Driver{Containers: containers, Builds: builder},
					&volume.Driver{Runtime: &volume.Docker{Client: client, Kept: kept}, Moves: runner},
					&network.Driver{Client: client},
					&route.Driver{Ingress: ing, Reserved: panelDomain},
					fakeKindDriver{Type: &database.UserDriver{}, state: map[resource.Ref]proto.Message{}},
				),
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	kinds := resource.NewRegistry(
		&container.Driver{},
		&service.Driver{},
		&volume.Driver{},
		&network.Driver{},
		&route.Driver{Reserved: panelDomain, Hash: routehash.Hash},
		variable.Type{},
		variable.SecretType{},
		connection.Type{},
		dnsprovider.Type{},
		certificate.Type{},
		link.Type{},
		&database.UserDriver{},
	)
	keeper := secretstest.Keeper(db, kinds.With(scope.Types()...))
	for sid, a := range agents {
		l := a.(resource.Local)
		l.Values = keeper
		agents[sid] = movingAgent{Local: l}
	}
	e := New(db, kinds, agents, keeper, slog.New(slog.DiscardHandler))
	e.SetPreviewStorage(func(string) bool { return true })
	_ = production(t, db)
	projID := tree(t, db).Projects[0].ID
	apply(t, e, propose(t, e, "Add staging", Edit{
		Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: projID, Name: "staging"},
		Spec: &resourcev1.Environment{
			Previews: &resourcev1.PreviewPolicy{
				Enabled:     true,
				Server:      serverIDs[0],
				Zone:        "preview.example.com",
				TtlDays:     7,
				MaxPreviews: 5,
			},
		},
	}))
	_, stg, err := tree(t, db).Resolve("", "staging")
	if err != nil {
		t.Fatal(err)
	}
	return &previewFixture{
		dbFile:   dbFile,
		e:        e,
		db:       db,
		agents:   agents,
		builders: builders,
		docker:   dockers,
		kept:     kepts,
		ingress:  ingresses,
		projID:   projID,
		staging:  stg.ID,
	}
}

func TestPreviewAllowlistAndCommitPinning(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")
	const (
		commit1 = "1111111111111111111111111111111111111111"
		commit2 = "2222222222222222222222222222222222222222"
		repoURL = "https://github.com/acme/shop.git"
	)
	sources := &fakePreviewSources{commits: map[string]string{"feature/login": commit1}}
	f.e.SetSources(sources)
	f.e.SetImageVolumes(func(_ context.Context, _ resource.Ref, _ []string, img string) ([]string, bool) {
		if strings.HasPrefix(img, "postgres:17") {
			return []string{"/var/lib/postgresql/data"}, true
		}
		return nil, true
	})

	// Seed rich source environment in staging directly via Revisions so build-based
	// services and forbidden resources are present without running real Docker builds.
	now := time.Now().UTC()
	mustSeal := func(tx *store.RevisionTx, id, kind string, spec proto.Message) []byte {
		raw, err := proto.Marshal(spec)
		if err != nil {
			t.Fatal(err)
		}
		if kind == string(service.Kind) || kind == string(variable.SecretKind) || kind == string(volume.Kind) {
			raw, err = f.e.sealer.Seal(ctx, tx.Tx, store.InRevision(id, kind, 1), raw)
			if err != nil {
				t.Fatal(err)
			}
		}
		return raw
	}
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_src", Summary: "seed source", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		pos := 0
		add := func(id, kind, name string, spec proto.Message, servers []string) error {
			pos++
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: id, Kind: kind, Scope: f.staging, Name: name, Spec: mustSeal(tx, id, kind, spec), Change: "chg_src", Position: pos, At: now,
			}); err != nil {
				return err
			}
			if len(servers) > 0 {
				return tx.PlaceRevision(ctx, id, 1, servers, now)
			}
			return nil
		}
		if err := add("var_flag", string(variable.VariableKind), "PUBLIC_FLAG", &resourcev1.Variable{Value: "on"}, nil); err != nil {
			return err
		}
		if err := add("var_dbhost", string(variable.VariableKind), "DB_HOST", &resourcev1.Variable{Value: "db"}, nil); err != nil {
			return err
		}
		if err := add("sec_stripe", string(variable.SecretKind), "STRIPE_KEY", &resourcev1.Secret{Value: "sk_live_secret"}, nil); err != nil {
			return err
		}
		if err := add("sec_dbpw", string(variable.SecretKind), "DB_PASSWORD", &resourcev1.Secret{Value: "source-pg-secret"}, nil); err != nil {
			return err
		}
		if err := add("vol_uploads", string(volume.Kind), "uploads", &resourcev1.Volume{Driver: "local"}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("svc_web", string(service.Kind), "web", &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Env: map[string]string{
					"APP_ENV":    "staging",
					"API_SECRET": "hidden-inline-secret",
				},
				Ports:  []*resourcev1.PortMapping{{HostPort: 8080, ContainerPort: 3000}},
				Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "uploads"}, Target: "/uploads"}},
			}},
			ShownEnv:  []string{"APP_ENV"},
			Variables: map[string]string{"PUBLIC_FLAG": "PUBLIC_FLAG", "DB_HOST": "DB_HOST"},
			Secrets:   map[string]string{"STRIPE_KEY": "STRIPE_KEY", "DB_PASSWORD": "DB_PASSWORD"},
			Build: &resourcev1.ImageBuild{
				Source:         &resourcev1.ImageBuild_Git{Git: &resourcev1.GitSource{Url: repoURL, Ref: "main"}},
				Context:        ".",
				Dockerfile:     "Dockerfile",
				Args:           map[string]string{"NODE_ENV": "preview"},
				Secrets:        map[string]string{"NPM_TOKEN": "STRIPE_KEY"},
				RegistryLogins: []string{"ghcr"},
				GitLogin:       "dockwell-deploy/7",
			},
		}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("svc_db", string(service.Kind), "db", &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}},
		}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("lnk_db", string(link.Kind), "db", &resourcev1.Link{
			Label:        "Database",
			Service:      "db",
			Engine:       resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
			Accepts:      []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
			DatabaseName: "shop",
			User:         "shop",
			Sets: []*resourcev1.LinkSet{
				{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST},
				{Name: "DB_PASSWORD", Part: resourcev1.LinkPart_LINK_PART_PASSWORD},
			},
		}, nil); err != nil {
			return err
		}
		// Services that MUST be omitted by the allowlist:
		if err := add("svc_priv", string(service.Kind), "private-img", &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "ghcr.io/acme/private:1", RegistryLogin: "ghcr"}},
		}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("svc_extvol", string(service.Kind), "ext-vol", &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:  "nginx:1.27",
				Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "taken-on"}, Target: "/data", External: true}},
			}},
		}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("svc_sock", string(service.Kind), "docker-sock", &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:  "nginx:1.27",
				Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_HostPath{HostPath: "/var/run/docker.sock"}, Target: "/var/run/docker.sock"}},
			}},
		}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("svc_ssh", string(service.Kind), "ssh-build", &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{}},
			Build: &resourcev1.ImageBuild{
				Source:   &resourcev1.ImageBuild_Git{Git: &resourcev1.GitSource{Url: "https://github.com/acme/other.git", Ref: "main"}},
				GitLogin: "ssh:deploy-key",
			},
		}, []string{"srv_A"}); err != nil {
			return err
		}
		if err := add("rt_web", string(route.Kind), "web", &resourcev1.Route{
			Domain: "staging.example.com", Service: "web", Port: 3000,
		}, []string{"srv_A"}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Plan opening the preview at commit 1.
	plan1, res1, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/login",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen failed: %v", err)
	}
	if res1.Commit != commit1 {
		t.Fatalf("Commit = %s, want %s", res1.Commit, commit1)
	}
	for _, omitted := range []string{"private-img", "ext-vol", "docker-sock", "ssh-build"} {
		if !slices.Contains(res1.OmittedServices, omitted) {
			t.Errorf("OmittedServices = %v, missing %s", res1.OmittedServices, omitted)
		}
	}
	if len(sources.logins) == 0 || sources.logins[0] != "dockwell-deploy/7" {
		t.Errorf("Git resolve logins = %v, want GitHub App login dockwell-deploy/7", sources.logins)
	}

	// Inspect the planned change items (specs & build inputs) for commit 1.
	inspectPlan := func(changeID, wantCommit string) (dbSpec *resourcev1.Service, previewPw string, imgVolIdentity string) {
		t.Helper()
		var webSpec *resourcev1.Service
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			ch, err := tx.GetChange(ctx, changeID)
			if err != nil {
				return err
			}
			for i, it := range ch.Items {
				if it.Spec == nil {
					continue
				}
				decoded, err := f.e.decode(ctx, tx, store.InChange(it.ResourceID, it.Kind, changeID, i), it.Spec)
				if err != nil {
					return err
				}
				switch resource.Kind(it.Kind) {
				case service.Kind:
					s := decoded.(*resourcev1.Service)
					switch it.Name {
					case "web":
						webSpec = s
					case "db":
						dbSpec = s
					case "private-img", "ext-vol", "docker-sock", "ssh-build":
						t.Errorf("omitted service %s appeared in preview plan", it.Name)
					}
				case variable.SecretKind:
					if it.Name == "STRIPE_KEY" {
						t.Errorf("source secret STRIPE_KEY leaked into preview plan")
					}
					if it.Name == "DB_PASSWORD" {
						previewPw = decoded.(*resourcev1.Secret).GetValue()
					}
				case volume.Kind:
					v := decoded.(*resourcev1.Volume)
					if strings.HasPrefix(it.Name, "img-db-") {
						imgVolIdentity = v.GetStorageIdentity()
					}
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if webSpec == nil {
			t.Fatal("web service missing from preview plan")
		}
		if webSpec.GetSleepAfter() != "30m" {
			t.Errorf("sleep after = %q", webSpec.GetSleepAfter())
		}
		if !webSpec.GetPreview() {
			t.Error("web service missing Preview=true")
		}
		if _, hasHidden := webSpec.GetApp().GetEnv()["API_SECRET"]; hasHidden {
			t.Error("hidden inline value API_SECRET leaked into preview web spec")
		}
		if got := webSpec.GetApp().GetEnv()["APP_ENV"]; got != "staging" {
			t.Errorf("plain inline APP_ENV = %q, want staging", got)
		}
		if _, hasStripe := webSpec.GetSecrets()["STRIPE_KEY"]; hasStripe {
			t.Error("source secret reference STRIPE_KEY leaked into preview web spec")
		}
		if _, hasDBPw := webSpec.GetSecrets()["DB_PASSWORD"]; !hasDBPw {
			t.Error("rebuilt preview link secret DB_PASSWORD missing from preview web spec")
		}
		if len(webSpec.GetApp().GetPorts()) != 0 {
			t.Errorf("published host ports leaked into preview web spec: %+v", webSpec.GetApp().GetPorts())
		}
		if !slices.Contains(webSpec.GetApp().GetExpose(), "3000/tcp") {
			t.Errorf("Expose = %v, want 3000/tcp", webSpec.GetApp().GetExpose())
		}
		if webSpec.GetApp().GetResources().GetMemory() != "512M" {
			t.Errorf("Memory = %q, want default 512M", webSpec.GetApp().GetResources().GetMemory())
		}
		b := webSpec.GetBuild()
		if b == nil || b.GetGit().GetCommit() != wantCommit {
			t.Fatalf("web Build = %+v, want pinned commit %s", b, wantCommit)
		}
		if len(b.GetSecrets()) != 0 {
			t.Errorf("BuildKit secrets leaked into preview build: %+v", b.GetSecrets())
		}
		if len(b.GetRegistryLogins()) != 0 {
			t.Errorf("build registry logins leaked into preview build: %+v", b.GetRegistryLogins())
		}
		if b.GetArgs()["NODE_ENV"] != "preview" {
			t.Errorf("plain build arg NODE_ENV missing: %+v", b.GetArgs())
		}
		return dbSpec, previewPw, imgVolIdentity
	}

	dbSpec1, pw1, imgVolID1 := inspectPlan(plan1.Change, commit1)
	if pw1 == "" || pw1 == "source-pg-secret" {
		t.Errorf("preview DB_PASSWORD = %q, want freshly generated password distinct from source", pw1)
	}
	if dbSpec1 == nil || len(dbSpec1.GetApp().GetMounts()) != 1 || dbSpec1.GetApp().GetMounts()[0].GetTarget() != "/var/lib/postgresql/data" {
		t.Fatalf("db mounts = %+v, want named preview volume covering image VOLUME /var/lib/postgresql/data", dbSpec1.GetApp().GetMounts())
	}
	if !strings.HasPrefix(imgVolID1, res1.EnvironmentID+":1:") {
		t.Errorf("image volume storage_identity = %q, want prefix %s:1:", imgVolID1, res1.EnvironmentID)
	}

	// Simulate commit 1 being live in the preview environment, then a push moving the branch to commit 2.
	// Verify the pinned commit stays commit 1 until explicit PlanPreviewRedeploy, and redeploy checks commit 2.
	sources.commits["feature/login"] = commit2
	// Commit the preview env + resources via RevisionTx to emulate applied open, then run PlanPreviewRedeploy.
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		ch, err := tx.GetChange(ctx, plan1.Change)
		if err != nil {
			return err
		}
		for pos, it := range ch.Items {
			raw, err := f.e.sealer.Open(ctx, tx.Tx, store.InChange(it.ResourceID, it.Kind, plan1.Change, pos), it.Spec)
			if err != nil {
				return err
			}
			if it.Kind == string(service.Kind) || it.Kind == string(variable.SecretKind) || it.Kind == string(volume.Kind) {
				raw, err = f.e.sealer.Seal(ctx, tx.Tx, store.InRevision(it.ResourceID, it.Kind, 1), raw)
				if err != nil {
					return err
				}
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: it.ResourceID, Kind: it.Kind, Scope: it.Scope, Name: it.Name, Spec: raw, Change: plan1.Change, Position: pos + 1, At: now,
			}); err != nil {
				return err
			}
			// This fixture bypasses commitOwned. Persist the same ownership
			// proof as the open plan for passwords the planner generated.
			if slices.Contains(plan1.PreviewProvenance.GeneratedPasswords, it.ResourceID) {
				if err := tx.RecordPreviewResource(ctx, store.PreviewResource{
					ResourceID: it.ResourceID, EnvironmentID: res1.EnvironmentID, Generation: 1,
					ChangeID: plan1.Change, Kind: it.Kind, Name: it.Name, GeneratedPassword: true,
				}); err != nil {
					return err
				}
			}
			if len(it.Servers) > 0 {
				if err := tx.PlaceRevision(ctx, it.ResourceID, 1, it.Servers, now); err != nil {
					return err
				}
			}
		}
		return tx.SetChangeState(ctx, plan1.Change, store.ChangeApplied, "", now)
	}); err != nil {
		t.Fatal(err)
	}

	// Verify the live preview env is STILL pinned to commit 1 after the branch moved to commit 2.
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetResourceByID(ctx, res1.EnvironmentID)
		if err != nil {
			return err
		}
		var env resourcev1.Environment
		if err := proto.Unmarshal(rec.Spec, &env); err != nil {
			return err
		}
		if env.GetPreview().GetCommit() != commit1 {
			t.Fatalf("live preview commit drifted to %s before redeploy, want pinned %s", env.GetPreview().GetCommit(), commit1)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Explicit redeploy resolves commit 2 and preserves allowlist stripping + rebuilt link secret.
	plan2, res2, err := f.e.PlanPreviewRedeploy(ctx, PreviewRedeployRequest{
		PreviewEnvID: res1.EnvironmentID,
		By:           By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewRedeploy failed: %v", err)
	}
	if res2.Commit != commit2 {
		t.Fatalf("redeploy commit = %s, want %s", res2.Commit, commit2)
	}
	inspectPlan(plan2.Change, commit2)
}

func TestPreviewForgedFieldsDirectEditsAndUndoRefused(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")

	// Seed a simple image service in staging and open + apply a preview cleanly.
	apply(t, f.e, propose(t, f.e, "Add app in staging",
		Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
			Servers: []string{"srv_A"},
		},
	))
	openPlan, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/ui",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, openPlan)

	// 1. Forged Environment.preview refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "forge env preview",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "forged-prv"},
			Spec: &resourcev1.Environment{Preview: &resourcev1.PreviewSource{
				SourceEnvironmentId: f.staging,
				Branch:              "main",
				Generation:          1,
			}},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("forged Environment.preview = %v, want ErrInvalid", err)
	}

	// 2. Forged Volume.storage_identity refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "forge vol storage identity",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref:     resource.Ref{Kind: volume.Kind, Scope: f.staging, Name: "forged-vol"},
			Spec:    &resourcev1.Volume{StorageIdentity: f.staging + ":1:vol_fake"},
			Servers: []string{"srv_A"},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("forged Volume.storage_identity = %v, want ErrInvalid", err)
	}

	// 3. Forged Service.preview refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "forge svc preview",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "forged-svc"},
			Spec:    &resourcev1.Service{Preview: true, Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
			Servers: []string{"srv_A"},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("forged Service.preview = %v, want ErrInvalid", err)
	}

	// 4. Forged Route.preview refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "forge route preview",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref:     resource.Ref{Kind: route.Kind, Scope: f.staging, Name: "forged-rt"},
			Spec:    &resourcev1.Route{Preview: true, Domain: "other.example.net", Service: "web", Port: 80},
			Servers: []string{"srv_A"},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("forged Route.preview = %v, want ErrInvalid", err)
	}

	// 5. Direct edit inside a preview environment refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "direct edit in preview",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref:  resource.Ref{Kind: variable.VariableKind, Scope: res.EnvironmentID, Name: "EXTRA"},
			Spec: &resourcev1.Variable{Value: "nope"},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("direct edit inside preview env = %v, want ErrInvalid", err)
	}

	// 6. Direct delete of a preview environment outside PlanPreviewTeardown refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "direct delete preview env",
		Actor:   "mallory",
		Edits: []Edit{{
			Ref:          resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: res.EnvironmentName},
			WithContents: true,
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("direct delete of preview env = %v, want ErrInvalid", err)
	}

	// 7. Undo, rollback (Restores), and drift adoption (Observed) in a preview env are refused (M3).
	if _, err := f.e.Undo(ctx, openPlan.Change, By{Actor: "alice", Via: "cli"}); !errors.Is(err, ErrCantUndo) {
		t.Errorf("Undo on preview change = %v, want ErrCantUndo", err)
	}
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "rollback preview service",
		Actor:   "alice",
		Edits: []Edit{{
			Ref:      resource.Ref{Kind: service.Kind, Scope: res.EnvironmentID, Name: "web"},
			Spec:     &resourcev1.Service{Preview: true, Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
			Servers:  []string{"srv_A"},
			Restores: true,
		}},
	}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "Redeploy or Close the preview instead") {
		t.Errorf("Restores (rollback) in preview env = %v, want ErrInvalid with Redeploy or Close guidance", err)
	}
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "adopt drift in preview service",
		Actor:   "alice",
		Edits: []Edit{{
			Ref:      resource.Ref{Kind: service.Kind, Scope: res.EnvironmentID, Name: "web"},
			Spec:     &resourcev1.Service{Preview: true, Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
			Servers:  []string{"srv_A"},
			Observed: true,
		}},
	}); !errors.Is(err, ErrInvalid) || !strings.Contains(err.Error(), "Redeploy or Close the preview instead") {
		t.Errorf("Observed (drift adopt) in preview env = %v, want ErrInvalid with Redeploy or Close guidance", err)
	}

	// 8. Generic edit of the preview environment's description preserves Environment.preview.
	envEditPlan, err := f.e.Propose(ctx, Proposal{
		Summary: "update preview description",
		Actor:   "alice",
		Edits: []Edit{{
			Ref:  resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: res.EnvironmentName},
			Spec: &resourcev1.Environment{DisplayName: "QA Check"},
		}},
	})
	if err != nil {
		t.Fatalf("generic preview env description edit failed: %v", err)
	}
	apply(t, f.e, envEditPlan)
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		rec, err := tx.GetResourceByID(ctx, res.EnvironmentID)
		if err != nil {
			return err
		}
		var env resourcev1.Environment
		if err := proto.Unmarshal(rec.Spec, &env); err != nil {
			return err
		}
		if env.GetPreview() == nil || env.GetPreview().GetBranch() != "feature/ui" {
			t.Fatalf("Environment.preview was lost on generic edit: %+v", env.GetPreview())
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func openSimplePreview(t *testing.T, f *previewFixture, branch string) *PreviewPlanResult {
	t.Helper()
	p, res, err := f.e.PlanPreviewOpen(t.Context(), PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              branch,
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, p)
	return res
}

func seedStagingWithVolume(t *testing.T, f *previewFixture) {
	t.Helper()
	apply(t, f.e, propose(t, f.e, "Seed staging web + volume",
		Edit{Ref: resource.Ref{Kind: volume.Kind, Scope: f.staging, Name: "data"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_A"}},
		Edit{
			Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:  "nginx:1.27",
				Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data"}},
			}}},
			Servers: []string{"srv_A"},
		},
	))
}

func TestPreviewTeardownVerificationAtPlanAndApply(t *testing.T) {
	ctx := t.Context()

	t.Run("clean teardown clears Destroys and removes preview volume immediately as system", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		res := openSimplePreview(t, f, "feature/clean")

		// Verify provenance rows exist and Docker volume carries storage_identity.
		var provRows []store.PreviewResource
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			var err error
			provRows, err = tx.ListPreviewResources(ctx, res.EnvironmentID, 1)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if len(provRows) < 3 {
			t.Fatalf("expected provenance rows for env, volume, and service; got %d", len(provRows))
		}
		volDockerName := strings.ToLower(res.EnvironmentID) + "_data"
		if v := f.docker["srv_A"].Volume(volDockerName); v == nil || !strings.HasPrefix(v.Labels[docker.LabelPreviewStorageIdentity], res.EnvironmentID+":1:") {
			t.Fatalf("Docker preview volume missing storage_identity label: %+v", v)
		}

		td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
			PreviewEnvID: res.EnvironmentID,
			Generation:   1,
			Reason:       "expired",
			By:           By{Actor: "system", Via: "automatic"},
		})
		if err != nil {
			t.Fatalf("PlanPreviewTeardown failed: %v", err)
		}
		if !td.PreviewTeardown {
			t.Fatalf("clean teardown has PreviewTeardown=false; notes=%+v", td.Notes)
		}
		if td.Destructive() {
			t.Fatalf("clean teardown stayed Destructive()=true; want Destroys cleared on verified provenance")
		}
		if err := f.e.ApplyBy(ctx, td.Change, By{Actor: "system", Via: "automatic"}); err != nil {
			t.Fatalf("system apply of clean teardown failed: %v", err)
		}
		if v := f.docker["srv_A"].Volume(volDockerName); v != nil {
			t.Fatalf("preview volume %s survived teardown; want immediate removal", volDockerName)
		}
		if _, isKept, _ := f.kept["srv_A"].Since(volDockerName); isKept {
			t.Fatalf("preview volume %s was placed in 7-day kept ledger", volDockerName)
		}
	})

	t.Run("volume added by hand without provenance waits for a person", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		res := openSimplePreview(t, f, "feature/hand-vol")

		// Insert a hand-made volume directly into the preview environment with NO preview_resources row.
		now := time.Now().UTC()
		if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
			raw, err := proto.Marshal(&resourcev1.Volume{})
			if err != nil {
				return err
			}
			raw, err = f.e.sealer.Seal(ctx, tx.Tx, store.InRevision("vol_hand", string(volume.Kind), 1), raw)
			if err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_hand", Summary: "hand vol", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			if _, err := tx.AddRevision(ctx, store.NewRevision{
				ID: "vol_hand", Kind: string(volume.Kind), Scope: res.EnvironmentID, Name: "extra", Spec: raw, Change: "chg_hand", Position: 1, At: now,
			}); err != nil {
				return err
			}
			return tx.PlaceRevision(ctx, "vol_hand", 1, []string{"srv_A"}, now)
		}); err != nil {
			t.Fatal(err)
		}
		f.docker["srv_A"].AddVolume(docker.Volume{Name: strings.ToLower(res.EnvironmentID) + "_extra", Driver: "local"})

		td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
			PreviewEnvID: res.EnvironmentID,
			Generation:   1,
			Reason:       "closed",
			By:           By{Actor: "alice", Via: "cli"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if td.PreviewTeardown || !td.Destructive() {
			t.Fatalf("hand-added volume teardown: PreviewTeardown=%t Destructive=%t, want false, true (waiting for a person)", td.PreviewTeardown, td.Destructive())
		}
	})

	t.Run("cross-project link triggers real AppMove, blocks automatic teardown, and strips preview fields on person apply (M7)", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		res := openSimplePreview(t, f, "feature/moved-db")

		// Create another project `consumer` with a real cross-project link meeting
		// the preview's stateful service `web` (which mounts preview volume `data`).
		orgID := tree(t, f.db).Organization.ID
		consumerProjID := id.New(id.Project)
		consumerEnvID := id.New(id.Environment)
		apply(t, f.e, propose(t, f.e, "Add consumer project with cross-project link",
			Edit{Ref: resource.Ref{Kind: scope.ProjectKind, Scope: orgID, Name: "consumer"}, ID: consumerProjID, Spec: &resourcev1.Project{}},
			Edit{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: consumerProjID, Name: "production"}, ID: consumerEnvID, Spec: &resourcev1.Environment{}},
			Edit{
				Ref: resource.Ref{Kind: link.Kind, Scope: consumerEnvID, Name: "shared-preview-db"},
				Spec: &resourcev1.Link{
					Label:            "Shared DB",
					Service:          "web",
					Engine:           resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
					Accepts:          []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
					MeetsEnvironment: res.EnvironmentID,
					Sets:             []*resourcev1.LinkSet{{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}},
				},
			},
		))

		td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
			PreviewEnvID: res.EnvironmentID,
			Generation:   1,
			Reason:       "closed",
			By:           By{Actor: "alice", Via: "cli"},
		})
		if err != nil {
			t.Fatalf("PlanPreviewTeardown with cross-project link failed: %v", err)
		}
		if td.PreviewTeardown {
			t.Fatalf("teardown with cross-project AppMove had PreviewTeardown=true, want false (waiting for a person)")
		}
		hasMoveNote := false
		for _, n := range td.Notes {
			if n.Reason == "keeps_shared" {
				hasMoveNote = true
			}
		}
		if !hasMoveNote {
			t.Fatalf("expected keeps_shared note from real AppMove, got notes: %+v", td.Notes)
		}

		// A person reviews and applies the teardown plan, moving `web` and `data` into a normal project.
		apply(t, f.e, td)

		// Find the newly created normal project/env holding the moved `web` service and `data` volume.
		tr := tree(t, f.db)
		var movedEnvID string
		for _, p := range tr.Projects {
			if p.ID == f.projID || p.ID == consumerProjID {
				continue
			}
			if len(p.Environments) > 0 {
				movedEnvID = p.Environments[0].ID
				break
			}
		}
		if movedEnvID == "" {
			t.Fatalf("expected AppMove to create a destination project for moved service, projects = %+v", tr.Projects)
		}
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			svcRec, err := tx.GetResource(ctx, string(service.Kind), movedEnvID, "web")
			if err != nil {
				return err
			}
			plainSvc, err := f.e.decode(ctx, tx, store.InRevision(svcRec.ID, svcRec.Kind, svcRec.Revision), svcRec.Spec)
			if err != nil {
				return err
			}
			movedSvc := plainSvc.(*resourcev1.Service)
			if movedSvc.GetPreview() || movedSvc.GetSleepAfter() != "" {
				t.Errorf("moved service still carries Service.preview=true in normal environment")
			}

			volRec, err := tx.GetResource(ctx, string(volume.Kind), movedEnvID, "data")
			if err != nil {
				return err
			}
			plainVol, err := f.e.decode(ctx, tx, store.InRevision(volRec.ID, volRec.Kind, volRec.Revision), volRec.Spec)
			if err != nil {
				return err
			}
			movedVol := plainVol.(*resourcev1.Volume)
			if movedVol.GetStorageIdentity() != "" {
				t.Errorf("moved volume still carries storage_identity=%q in normal environment", movedVol.GetStorageIdentity())
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		movedDockerVol := f.docker["srv_A"].Volume(strings.ToLower(movedEnvID) + "_data")
		if movedDockerVol == nil {
			t.Fatalf("expected moved Docker volume %s_data to exist", strings.ToLower(movedEnvID))
		}
		if got := movedDockerVol.Labels[docker.LabelPreviewStorageIdentity]; got != "" {
			t.Errorf("moved Docker volume carries preview storage identity label %q, want empty", got)
		}
		movedCtr := f.docker["srv_A"].Container(strings.ToLower(movedEnvID) + "-web-1")
		if movedCtr == nil {
			t.Fatalf("expected moved container %s-web-1 to exist", strings.ToLower(movedEnvID))
		}
		if got := movedCtr.Config.Labels[binding.PreviewLabelKey]; got != "" {
			t.Errorf("moved container carries preview label %s=%q, want empty", binding.PreviewLabelKey, got)
		}
	})

	t.Run("cross-project link pointing into preview waits for a person", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		apply(t, f.e, propose(t, f.e, "Add stateless api in staging",
			Edit{
				Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "api"},
				Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
				Servers: []string{"srv_A"},
			},
		))
		res := openSimplePreview(t, f, "feature/linked")

		now := time.Now().UTC()
		if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
			raw, err := proto.Marshal(&resourcev1.Link{
				Label:            "Database",
				Service:          "api",
				Engine:           resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts:          []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				MeetsEnvironment: res.EnvironmentID,
				Sets:             []*resourcev1.LinkSet{{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST}},
			})
			if err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_xlink", Summary: "cross link", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{
				ID: "lnk_ext", Kind: string(link.Kind), Scope: f.staging, Name: "into-preview", Spec: raw, Change: "chg_xlink", Position: 1, At: now,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
			PreviewEnvID: res.EnvironmentID,
			Generation:   1,
			Reason:       "closed",
			By:           By{Actor: "alice", Via: "cli"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if td.PreviewTeardown || !td.Destructive() {
			t.Fatalf("cross-link teardown: PreviewTeardown=%t Destructive=%t, want false, true", td.PreviewTeardown, td.Destructive())
		}
	})

	t.Run("mixed destructive change with non-preview deletion waits for a person", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		apply(t, f.e, propose(t, f.e, "Add unmounted staging volume",
			Edit{Ref: resource.Ref{Kind: volume.Kind, Scope: f.staging, Name: "orphan"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_A"}},
		))
		res := openSimplePreview(t, f, "feature/mixed")

		// Combine deleting the preview env with deleting an unrelated staging volume in one proposal.
		p, err := f.e.propose(ctx, Proposal{
			Summary: "mixed delete",
			Actor:   "alice",
			Edits: []Edit{
				{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: res.EnvironmentName}, WithContents: true, previewOwned: true},
				{Ref: resource.Ref{Kind: volume.Kind, Scope: f.staging, Name: "orphan"}},
			},
			previewTeardown: &previewTeardownPlan{EnvironmentID: res.EnvironmentID, Generation: 1},
		}, "", true)
		if err != nil {
			t.Fatal(err)
		}
		if p.PreviewTeardown || !p.Destructive() {
			t.Fatalf("mixed destructive change: PreviewTeardown=%t Destructive=%t, want false, true", p.PreviewTeardown, p.Destructive())
		}
	})

	t.Run("attachment added between plan and apply is blocked at apply", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		res := openSimplePreview(t, f, "feature/race-attach")

		// 1. Plan teardown while clean -> PreviewTeardown=true, Destructive=false.
		td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
			PreviewEnvID: res.EnvironmentID,
			Generation:   1,
			Reason:       "expired",
			By:           By{Actor: "system", Via: "automatic"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !td.PreviewTeardown || td.Destructive() {
			t.Fatalf("clean teardown plan = PreviewTeardown:%t Destructive:%t, want true, false", td.PreviewTeardown, td.Destructive())
		}

		// 2. Between plan and apply, an external link attaches to the preview environment.
		now := time.Now().UTC()
		if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
			raw, err := proto.Marshal(&resourcev1.Link{Service: "web", MeetsEnvironment: res.EnvironmentID})
			if err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_late", Summary: "late link", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{
				ID: "lnk_late", Kind: string(link.Kind), Scope: f.staging, Name: "late-link", Spec: raw, Change: "chg_late", Position: 1, At: now,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// 3. Apply MUST block teardown and leave preview volume untouched.
		err = f.e.ApplyBy(ctx, td.Change, By{Actor: "system", Via: "automatic"})
		if err == nil {
			t.Fatal("Apply after late link attachment succeeded; want refusal")
		}
		volDockerName := strings.ToLower(res.EnvironmentID) + "_data"
		if f.docker["srv_A"].Volume(volDockerName) == nil {
			t.Fatal("preview volume was removed despite late link attachment")
		}
	})

	t.Run("provenance violation between plan and apply is blocked inside Revise with ErrPreviewTeardownBlocked", func(t *testing.T) {
		f := setupPreviewEngine(t, "srv_A")
		seedStagingWithVolume(t, f)
		res := openSimplePreview(t, f, "feature/race-prov")

		td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
			PreviewEnvID: res.EnvironmentID,
			Generation:   1,
			Reason:       "expired",
			By:           By{Actor: "system", Via: "automatic"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !td.PreviewTeardown || td.Destructive() {
			t.Fatalf("clean teardown plan = PreviewTeardown:%t Destructive:%t, want true, false", td.PreviewTeardown, td.Destructive())
		}

		// Simulate an untracked resource appearing in the preview environment between plan and apply:
		// verify that Apply refuses before deleting any Docker volume.
		now := time.Now().UTC()
		if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
			raw, err := proto.Marshal(&resourcev1.Variable{Value: "stray"})
			if err != nil {
				return err
			}
			if err := tx.CreateChange(ctx, store.Change{ID: "chg_stray", Summary: "stray", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
				return err
			}
			_, err = tx.AddRevision(ctx, store.NewRevision{
				ID: "var_stray", Kind: string(variable.VariableKind), Scope: res.EnvironmentID, Name: "STRAY", Spec: raw, Change: "chg_stray", Position: 1, At: now,
			})
			return err
		}); err != nil {
			t.Fatal(err)
		}

		// Apply MUST fail (never removing the volume) and verifyPreviewTeardown inside tx MUST report the untracked resource.
		err = f.e.ApplyBy(ctx, td.Change, By{Actor: "system", Via: "automatic"})
		if err == nil {
			t.Fatal("Apply after late untracked resource succeeded; want refusal")
		}
		if verr := f.db.View(ctx, func(tx *store.Tx) error {
			ch, err := tx.GetChange(ctx, td.Change)
			if err != nil {
				return err
			}
			items := make([]item, len(ch.Items))
			for i, ci := range ch.Items {
				items[i] = item{id: ci.ResourceID, ref: resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}}
			}
			_, err = f.e.verifyPreviewTeardown(ctx, tx, res.EnvironmentID, 1, items, td)
			if !errors.Is(err, ErrPreviewTeardownBlocked) {
				t.Errorf("verifyPreviewTeardown = %v, want ErrPreviewTeardownBlocked", err)
			}
			return nil
		}); verr != nil {
			t.Fatal(verr)
		}
		volDockerName := strings.ToLower(res.EnvironmentID) + "_data"
		if f.docker["srv_A"].Volume(volDockerName) == nil {
			t.Fatal("preview volume was removed despite late untracked resource")
		}
	})
}

func TestPreviewOldAgentRefusedByPlanner(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")
	f.e.SetPreviewStorage(func(string) bool { return false })

	_, _, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/old-agent",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if !errors.Is(err, ErrPreviewAgentOutdated) || !strings.Contains(err.Error(), "Update the agent") {
		t.Fatalf("PlanPreviewOpen with old agent = %v, want ErrPreviewAgentOutdated with update fix", err)
	}
}

func TestPreviewHostnamesLimitsAndCollisions(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")

	// 1. Label <= 63 bytes and FQDN <= 253 bytes even for huge branch/service/zone names.
	longBranch := strings.Repeat("very-long-feature-branch-segment-", 6)
	longSvc := strings.Repeat("microservice-", 6)
	host, err := PreviewHostname("preview.example.com", f.projID, "https://github.com/acme/web", longBranch, 0, 1, longSvc)
	if err != nil {
		t.Fatalf("PreviewHostname(long) failed: %v", err)
	}
	if len(host) > 253 {
		t.Errorf("FQDN length = %d > 253: %s", len(host), host)
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			t.Errorf("label %q in %s violates 1..63 byte DNS limit", label, host)
		}
	}
	prHost, err := PreviewHostname("preview.example.com", f.projID, "https://github.com/acme/web", "feat/x", 482, 1, "api")
	if err != nil || !strings.Contains(prHost, "pr482") || !strings.HasSuffix(prHost, ".preview.example.com") {
		t.Errorf("PR hostname = %q, %v", prHost, err)
	}

	// 2. Collision with an existing route is refused before publishing.
	apply(t, f.e, propose(t, f.e, "Add staging app + route",
		Edit{Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{"srv_A"}},
		Edit{Ref: resource.Ref{Kind: route.Kind, Scope: f.staging, Name: "web"}, Spec: &resourcev1.Route{Domain: "staging.example.com", Service: "web", Port: 80}, Servers: []string{"srv_A"}},
	))
	collidingHost, err := PreviewHostname("preview.example.com", f.projID, "", "feature/dup", 0, 1, "web")
	if err != nil {
		t.Fatal(err)
	}
	// Plant an existing route with the exact colliding hostname in the store.
	now := time.Now().UTC()
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		raw, err := proto.Marshal(&resourcev1.Route{Domain: collidingHost, Service: "web", Port: 80})
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_col", Summary: "collide", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		_, err = tx.AddRevision(ctx, store.NewRevision{
			ID: "rt_col", Kind: string(route.Kind), Scope: f.staging, Name: "collider", Spec: raw, Change: "chg_col", Position: 1, At: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	_, _, err = f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/dup",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if !errors.Is(err, ErrPreviewCollision) {
		t.Fatalf("PlanPreviewOpen on colliding route = %v, want ErrPreviewCollision", err)
	}

	// 3. Collision with a published Cloudflare DNS record is also caught.
	otherHost, err := PreviewHostname("preview.example.com", f.projID, "", "feature/dns-col", 0, 1, "web")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return tx.PutCloudflareRecord(ctx, store.CloudflareRecord{
			ID: "rec_1", Provider: "cf", ProviderKind: "cloudflare", ZoneID: "z1", Zone: "example.com",
			Name: otherHost, Type: "A", Content: "1.2.3.4", RouteID: "rt_other", State: store.CloudflarePublished, CreatedAt: now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	_, _, err = f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/dns-col",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if !errors.Is(err, ErrPreviewCollision) {
		t.Fatalf("PlanPreviewOpen on colliding published DNS record = %v, want ErrPreviewCollision", err)
	}
}

func TestPreviewZoneRuleEnforcement(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")
	// Set panel domain to panel.example.com.
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return tx.PutSetting(ctx, "panel_domain", []byte("panel.example.com"))
	}); err != nil {
		t.Fatal(err)
	}

	// 1. sslip.io refused.
	if err := CheckPreviewZoneName("preview.1.2.3.4.sslip.io"); err == nil {
		t.Error("sslip.io preview zone was allowed")
	}

	// 2. Zone equal to, parent of, or subdomain of the panel domain is refused.
	for _, badZone := range []string{"panel.example.com", "example.com", "sub.panel.example.com"} {
		_, err := f.e.Propose(ctx, Proposal{
			Summary: "bad zone " + badZone,
			Actor:   "admin",
			Edits: []Edit{{
				Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
				Spec: &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{
					Enabled: true, Server: "srv_A", Zone: badZone, TtlDays: 7, MaxPreviews: 5,
				}},
			}},
		})
		if !errors.Is(err, ErrInvalid) {
			t.Errorf("zone %s overlapping panel.example.com = %v, want ErrInvalid", badZone, err)
		}
	}

	// 3. Adding a non-preview route under the active preview zone (preview.example.com) is refused.
	apply(t, f.e, propose(t, f.e, "Add web", Edit{
		Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{"srv_A"},
	}))
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "non-preview route under preview zone",
		Actor:   "alice",
		Edits: []Edit{{
			Ref:     resource.Ref{Kind: route.Kind, Scope: f.staging, Name: "steal"},
			Spec:    &resourcev1.Route{Domain: "app.preview.example.com", Service: "web", Port: 80},
			Servers: []string{"srv_A"},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("non-preview route under preview zone = %v, want ErrInvalid", err)
	}

	// 4. Setting a preview zone over a domain that already holds a non-preview route is refused.
	apply(t, f.e, propose(t, f.e, "Add app route", Edit{
		Ref:     resource.Ref{Kind: route.Kind, Scope: f.staging, Name: "prod-app"},
		Spec:    &resourcev1.Route{Domain: "blog.other.net", Service: "web", Port: 80},
		Servers: []string{"srv_A"},
	}))
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "zone holding existing route",
		Actor:   "admin",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{
				Enabled: true, Server: "srv_A", Zone: "other.net", TtlDays: 7, MaxPreviews: 5,
			}},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("zone holding existing route = %v, want ErrInvalid", err)
	}
}

// Test gap: Commit pinning — apply the open plan AFTER the branch moves and
// verify the build receives the first commit, not the moved branch head.
func TestPreviewCommitPinningBuildsFirstCommitAfterBranchMoves(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")
	const (
		commit1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		commit2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		repoURL = "https://github.com/acme/pinned.git"
	)
	sources := &fakePreviewSources{commits: map[string]string{"feature/pin": commit1}}
	f.e.SetSources(sources)

	// Seed a build service in staging.
	now := time.Now().UTC()
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		raw, err := proto.Marshal(&resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{}},
			Build: &resourcev1.ImageBuild{
				Source: &resourcev1.ImageBuild_Git{Git: &resourcev1.GitSource{Url: repoURL, Ref: "main"}},
			},
		})
		if err != nil {
			return err
		}
		sealed, err := f.e.sealer.Seal(ctx, tx.Tx, store.InRevision("svc_pin", string(service.Kind), 1), raw)
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_seed_pin", Summary: "seed", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "svc_pin", Kind: string(service.Kind), Scope: f.staging, Name: "app", Spec: sealed, Change: "chg_seed_pin", Position: 1, At: now}); err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, "svc_pin", 1, []string{"srv_A"}, now)
	}); err != nil {
		t.Fatal(err)
	}

	plan, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/pin",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen failed: %v", err)
	}
	if res.Commit != commit1 {
		t.Fatalf("planned commit = %s, want %s", res.Commit, commit1)
	}

	// Move the branch head to commit2 BEFORE applying plan!
	sources.commits["feature/pin"] = commit2

	apply(t, f.e, plan)

	b := f.builders["srv_A"]
	if len(b.commits) != 1 || b.commits[0] != commit1 {
		t.Fatalf("builder received commits %v, want [%s] (pinned commit 1, not moved branch commit 2)", b.commits, commit1)
	}
}

// M6: Built preview service whose Dockerfile declares VOLUME gets a named
// preview volume with the generation's storage identity after building and
// before container start, has zero drift on Observe, and is removed cleanly on
// teardown. Unknown image volumes on registry images are omitted/refused at
// plan time with a fact-consequence-fix note.
func TestPreviewBuiltImageVolumeAndUnknownImageVolumeRefusal(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")
	const (
		commit1 = "cccccccccccccccccccccccccccccccccccccccc"
		repoURL = "https://github.com/acme/dockerfile-vol.git"
	)
	sources := &fakePreviewSources{commits: map[string]string{"feature/vol": commit1}}
	f.e.SetSources(sources)
	f.builders["srv_A"].volumes = []string{"/cache"}

	now := time.Now().UTC()
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		raw, err := proto.Marshal(&resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{}},
			Build: &resourcev1.ImageBuild{
				Source: &resourcev1.ImageBuild_Git{Git: &resourcev1.GitSource{Url: repoURL, Ref: "main"}},
			},
		})
		if err != nil {
			return err
		}
		sealed, err := f.e.sealer.Seal(ctx, tx.Tx, store.InRevision("svc_bvol", string(service.Kind), 1), raw)
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_bvol", Summary: "seed build svc", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		if _, err := tx.AddRevision(ctx, store.NewRevision{ID: "svc_bvol", Kind: string(service.Kind), Scope: f.staging, Name: "worker", Spec: sealed, Change: "chg_bvol", Position: 1, At: now}); err != nil {
			return err
		}
		return tx.PlaceRevision(ctx, "svc_bvol", 1, []string{"srv_A"}, now)
	}); err != nil {
		t.Fatal(err)
	}

	openPlan, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/vol",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen failed: %v", err)
	}
	apply(t, f.e, openPlan)

	// Container must be running with a named preview volume at /cache tagged with generation storage identity.
	ctrName := strings.ToLower(res.EnvironmentID) + "-worker-1"
	ctr := f.docker["srv_A"].Container(ctrName)
	if ctr == nil || !ctr.State.Running {
		t.Fatalf("built preview container %s not running: %+v", ctrName, ctr)
	}
	if len(ctr.Mounts) != 1 || ctr.Mounts[0].Destination != "/cache" || ctr.Mounts[0].Type != "volume" {
		t.Fatalf("built preview container mounts = %+v, want 1 named volume at /cache", ctr.Mounts)
	}
	volName := ctr.Mounts[0].Name
	if !strings.Contains(volName, "img-build-") {
		t.Fatalf("built preview volume name = %q, want img-build-*", volName)
	}
	dv := f.docker["srv_A"].Volume(volName)
	if dv == nil || !strings.HasPrefix(dv.Labels[docker.LabelPreviewStorageIdentity], res.EnvironmentID+":1:") {
		t.Fatalf("built preview image volume = %+v, want %s label prefixed with %s:1:", dv, docker.LabelPreviewStorageIdentity, res.EnvironmentID)
	}

	// Clean teardown removes the built-image volume immediately and does not keep it.
	td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
		PreviewEnvID: res.EnvironmentID,
		Generation:   1,
		Reason:       "closed",
		By:           By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewTeardown failed: %v", err)
	}
	if !td.PreviewTeardown || td.Destructive() {
		t.Fatalf("built-volume teardown: PreviewTeardown=%t Destructive=%t, want true, false", td.PreviewTeardown, td.Destructive())
	}
	apply(t, f.e, td)
	if f.docker["srv_A"].Volume(volName) != nil {
		t.Fatalf("built-image preview volume %s still exists after teardown", volName)
	}
	if has, err := f.kept["srv_A"].Has(volName); err != nil || has {
		t.Fatalf("built-image preview volume %s was kept in 7-day ledger: has=%t err=%v", volName, has, err)
	}

	// Unknown image volumes on a registry image are refused at plan time with a fact-consequence-fix note.
	f2 := setupPreviewEngine(t, "srv_A")
	apply(t, f2.e, propose(t, f2.e, "Add nginx + unknown-img",
		Edit{Ref: resource.Ref{Kind: service.Kind, Scope: f2.staging, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{"srv_A"}},
		Edit{Ref: resource.Ref{Kind: service.Kind, Scope: f2.staging, Name: "mystery"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}, Servers: []string{"srv_A"}},
	))
	f2.e.SetImageVolumes(func(_ context.Context, _ resource.Ref, _ []string, img string) ([]string, bool) {
		if strings.HasPrefix(img, "postgres:17") {
			return nil, false // unknown!
		}
		return nil, true
	})
	plan2, res2, err := f2.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f2.projID,
		SourceEnvironmentID: f2.staging,
		Branch:              "feature/unknown-vol",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen with one unknown-volume service failed: %v", err)
	}
	if !slices.Contains(res2.OmittedServices, "mystery") {
		t.Fatalf("OmittedServices = %v, want mystery omitted when image volumes unknown", res2.OmittedServices)
	}
	foundUnknownNote := false
	for _, n := range plan2.Notes {
		if n.Reason == "preview_service_omitted" && slices.Contains(n.Names, "mystery") && strings.Contains(n.Message, "VOLUME") {
			foundUnknownNote = true
		}
	}
	if !foundUnknownNote {
		t.Errorf("expected preview_service_omitted note explaining unknown VOLUME declarations, got %+v", plan2.Notes)
	}
}

// stallVolumeDeleteAgent wraps an Agent and blocks on the first volume delete
// until the control plane shuts down (e.Stop), leaving the teardown change in
// ChangeApplying so a restarted Engine must finish it via Resume (M4).
type stallVolumeDeleteAgent struct {
	resource.Agent
	hit     chan struct{}
	release chan struct{}
}

func (a *stallVolumeDeleteAgent) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	if step.Ref.Kind == volume.Kind && step.Action == resource.ActionDelete {
		close(a.hit)
		select {
		case <-a.release:
		case <-ctx.Done():
		}
		return ctx.Err()
	}
	return a.Agent.Apply(ctx, step, desired)
}

// M4: A resumed teardown re-attaches provenance storage identities before
// planning, so the preview volume is removed immediately on Resume and NOT kept
// for 7 days.
func TestPreviewResumedTeardownRemovesVolumeWithoutKeeping(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")
	seedStagingWithVolume(t, f)
	res := openSimplePreview(t, f, "feature/resume-td")

	volDockerName := strings.ToLower(res.EnvironmentID) + "_data"
	if f.docker["srv_A"].Volume(volDockerName) == nil {
		t.Fatalf("expected preview volume %s before teardown", volDockerName)
	}

	td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
		PreviewEnvID: res.EnvironmentID,
		Generation:   1,
		Reason:       "closed",
		By:           By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Stall the volume delete step and shut down the engine while the teardown
	// is mid-apply, leaving the change in `applying` with the volume still present.
	origAgent := f.agents["srv_A"]
	stall := &stallVolumeDeleteAgent{Agent: origAgent, hit: make(chan struct{}), release: make(chan struct{})}
	f.agents["srv_A"] = stall
	applyDone := make(chan error, 1)
	go func() {
		applyDone <- f.e.Apply(ctx, td.Change)
	}()
	<-stall.hit
	grace, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	if err := f.e.Stop(grace); err != nil {
		t.Fatalf("Stop = %v", err)
	}
	close(stall.release)
	if err := <-applyDone; err == nil {
		t.Fatal("expected interrupted Apply to return an error")
	}

	// Verify the change is still applying and volume was NOT removed yet.
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		ch, err := tx.GetChange(ctx, td.Change)
		if err != nil {
			return err
		}
		if ch.State != store.ChangeApplying {
			t.Fatalf("change state after stop = %s, want applying", ch.State)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if f.docker["srv_A"].Volume(volDockerName) == nil {
		t.Fatal("volume disappeared before Resume")
	}

	// Start a fresh Engine over the same DB with srv_A online and call Resume.
	f.agents["srv_A"] = origAgent
	next := New(f.db, f.e.kinds, f.agents, f.e.sealer, slog.New(slog.DiscardHandler))
	next.SetPreviewStorage(func(string) bool { return true })
	if err := next.Resume(ctx); err != nil {
		t.Fatalf("Resume teardown failed: %v", err)
	}
	next.Wait()

	// Change must be applied, volume must be gone from Docker AND NOT on the 7-day kept list!
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		ch, err := tx.GetChange(ctx, td.Change)
		if err != nil {
			return err
		}
		if ch.State != store.ChangeApplied {
			t.Fatalf("change state after Resume = %s (err=%q), want applied", ch.State, ch.Error)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if f.docker["srv_A"].Volume(volDockerName) != nil {
		t.Fatalf("preview volume %s still exists after resumed teardown", volDockerName)
	}
	if has, err := f.kept["srv_A"].Has(volDockerName); err != nil || has {
		t.Fatalf("resumed teardown kept preview volume %s for 7 days: has=%t err=%v", volDockerName, has, err)
	}
}

// Test gap: Clean teardown of a preview with a real database service, volume,
// rebuilt link, generated secret, and database.user.
func previewWithDatabase(t *testing.T) *previewFixture {
	t.Helper()
	f := setupPreviewEngine(t, "srv_A")
	f.e.SetImageVolumes(func(_ context.Context, _ resource.Ref, _ []string, img string) ([]string, bool) {
		if strings.HasPrefix(img, "postgres:17") {
			return []string{"/var/lib/postgresql/data"}, true
		}
		return nil, true
	})

	// Seed staging with postgres + volume + link + database.user + secret + web app using the link.
	apply(t, f.e, propose(t, f.e, "Seed staging database stack",
		Edit{Ref: resource.Ref{Kind: volume.Kind, Scope: f.staging, Name: "pgdata"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_A"}},
		Edit{Ref: resource.Ref{Kind: variable.SecretKind, Scope: f.staging, Name: "DB_PASSWORD"}, Spec: &resourcev1.Secret{Value: "prod-secret-pw"}},
		Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: f.staging, Name: "DB_HOST"}, Spec: &resourcev1.Variable{Value: "db"}},
		Edit{
			Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "db"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "postgres:17",
					Mounts: []*resourcev1.Mount{{
						Source: &resourcev1.Mount_Volume{Volume: "pgdata"},
						Target: "/var/lib/postgresql/data",
					}},
				}},
			},
			Servers: []string{"srv_A"},
		},
		Edit{
			Ref: resource.Ref{Kind: database.UserKind, Scope: f.staging, Name: "appuser"},
			Spec: &resourcev1.DatabaseUser{
				Service:      "db",
				DatabaseName: "appdb",
				Password:     "DB_PASSWORD",
			},
			Servers: []string{"srv_A"},
		},
		Edit{
			Ref: resource.Ref{Kind: link.Kind, Scope: f.staging, Name: "db"},
			Spec: &resourcev1.Link{
				Label:        "App DB",
				Service:      "db",
				Engine:       resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts:      []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				DatabaseName: "appdb",
				User:         "appuser",
				Sets: []*resourcev1.LinkSet{
					{Name: "DB_HOST", Part: resourcev1.LinkPart_LINK_PART_HOST},
					{Name: "DB_PASSWORD", Part: resourcev1.LinkPart_LINK_PART_PASSWORD},
				},
			},
		},
		Edit{
			Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Spec: &resourcev1.Service{
				Runs:      &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}},
				Variables: map[string]string{"DB_HOST": "DB_HOST"},
				Secrets:   map[string]string{"DB_PASSWORD": "DB_PASSWORD"},
			},
			Servers: []string{"srv_A"},
		},
	))
	return f
}

func TestPreviewTeardownWithRealDatabaseLinksAndUsers(t *testing.T) {
	ctx := t.Context()
	f := previewWithDatabase(t)

	openPlan, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: f.staging,
		Branch:              "feature/real-db",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen failed: %v", err)
	}
	apply(t, f.e, openPlan)

	// Verify link and database.user were created inside the preview environment with provenance.
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.GetResource(ctx, string(link.Kind), res.EnvironmentID, "db"); err != nil {
			return err
		}
		if _, err := tx.GetResource(ctx, string(database.UserKind), res.EnvironmentID, "appuser"); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("preview database link/user missing: %v", err)
	}

	// A generated link password and its bindings survive a protection strip.
	if live, shared := f.e.PreviewHoldsSourceSharedValues(ctx, res.EnvironmentID, f.staging); !live || shared {
		t.Fatal("preview-generated password was classified as shared")
	}

	volDockerName := strings.ToLower(res.EnvironmentID) + "_pgdata"
	if f.docker["srv_A"].Volume(volDockerName) == nil {
		t.Fatalf("expected preview pgdata volume %s", volDockerName)
	}

	// Clean teardown removes database, volume, link, database.user, and secret with no Destructive gate.
	td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
		PreviewEnvID: res.EnvironmentID,
		Generation:   1,
		Reason:       "closed",
		By:           By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewTeardown failed: %v", err)
	}
	if !td.PreviewTeardown || td.Destructive() {
		t.Fatalf("real-db teardown: PreviewTeardown=%t Destructive=%t, want true, false (notes=%+v)", td.PreviewTeardown, td.Destructive(), td.Notes)
	}
	apply(t, f.e, td)

	if f.docker["srv_A"].Volume(volDockerName) != nil {
		t.Fatalf("preview pgdata volume %s still exists after teardown", volDockerName)
	}
	if has, err := f.kept["srv_A"].Has(volDockerName); err != nil || has {
		t.Fatalf("preview pgdata volume %s was kept after teardown: has=%t err=%v", volDockerName, has, err)
	}
}

// L1 (nested zones + route exemption scoped to own policy's zone) and
// L2 (pre-existing unrelated violation does not block unrelated changes).
func TestPreviewZoneNestingAndScopedChecks(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t, "srv_A")

	// L1: Setting a second preview policy whose zone nests under preview.example.com is refused.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "nested preview zone",
		Actor:   "admin",
		Edits: []Edit{{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "qa"},
			Spec: &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{
				Enabled: true, Server: "srv_A", Zone: "sub.preview.example.com", TtlDays: 7, MaxPreviews: 5,
			}},
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("nested preview zone sub.preview.example.com = %v, want ErrInvalid", err)
	}

	// L1: A preview route belonging to policy B (zone-b.example.net) is NOT exempted from zone A (preview.example.com).
	apply(t, f.e, propose(t, f.e, "Add qa with distinct zone",
		Edit{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "qa"},
			Spec: &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{
				Enabled: true, Server: "srv_A", Zone: "zone-b.example.net", TtlDays: 7, MaxPreviews: 5,
			}},
		},
	))
	_, qaEnv, err := tree(t, f.db).Resolve("", "qa")
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, propose(t, f.e, "Add web in qa",
		Edit{Ref: resource.Ref{Kind: service.Kind, Scope: qaEnv.ID, Name: "web"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}}, Servers: []string{"srv_A"}},
	))
	qaOpen, qaRes, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f.projID,
		SourceEnvironmentID: qaEnv.ID,
		Branch:              "feature/qa",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, qaOpen)
	// Even with previewOwned=true, a preview route inside qaRes targeting staging's zone preview.example.com must be refused!
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "preview route crossing into another policy's zone",
		Actor:   "system",
		Edits: []Edit{{
			Ref:          resource.Ref{Kind: route.Kind, Scope: qaRes.EnvironmentID, Name: "cross-zone"},
			Spec:         &resourcev1.Route{Domain: "stolen.preview.example.com", Service: "web", Port: 80, Preview: true},
			Servers:      []string{"srv_A"},
			previewOwned: true,
		}},
	}); !errors.Is(err, ErrInvalid) {
		t.Errorf("preview route crossing into another policy's zone = %v, want ErrInvalid", err)
	}

	// L2: A pre-existing violating route in the DB does NOT block an unrelated variable edit or unrelated route edit.
	now := time.Now().UTC()
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		raw, err := proto.Marshal(&resourcev1.Route{Domain: "legacy.preview.example.com", Service: "web", Port: 80})
		if err != nil {
			return err
		}
		if err := tx.CreateChange(ctx, store.Change{ID: "chg_legacy_viol", Summary: "legacy", Actor: "ops", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
			return err
		}
		_, err = tx.AddRevision(ctx, store.NewRevision{
			ID: "rt_legacy_viol", Kind: string(route.Kind), Scope: f.staging, Name: "legacy-viol", Spec: raw, Change: "chg_legacy_viol", Position: 1, At: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	// Editing a plain variable succeeds despite the pre-existing violation.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "unrelated var edit",
		Actor:   "alice",
		Edits:   []Edit{{Ref: resource.Ref{Kind: variable.VariableKind, Scope: f.staging, Name: "OK"}, Spec: &resourcev1.Variable{Value: "1"}}},
	}); err != nil {
		t.Errorf("unrelated variable edit was blocked by pre-existing route violation: %v", err)
	}
	// Adding an unrelated route outside preview.example.com also succeeds.
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "unrelated safe route",
		Actor:   "alice",
		Edits: []Edit{{
			Ref:     resource.Ref{Kind: route.Kind, Scope: qaEnv.ID, Name: "safe"},
			Spec:    &resourcev1.Route{Domain: "safe.unrelated.org", Service: "web", Port: 80},
			Servers: []string{"srv_A"},
		}},
	}); err != nil {
		t.Errorf("unrelated safe route was blocked by pre-existing route violation: %v", err)
	}
}

// L3 (https:// only), L4 (branch names only), L5 (offline vs outdated),
// L7 (Route.Path, multiple routes, MakeOwner, file mount/host_port/redirect notes),
// L9 (case-only branch names).
func TestPreviewGitURLBranchValidationOfflineRoutesAndCaseNames(t *testing.T) {
	ctx := t.Context()

	// L3: isAllowedPreviewGitURL allows https:// only, never http:// or ssh.
	if !isAllowedPreviewGitURL("https://github.com/acme/web.git") {
		t.Error("https:// URL rejected")
	}
	if isAllowedPreviewGitURL("http://github.com/acme/web.git") {
		t.Error("http:// URL allowed; want refused (L3)")
	}
	if isAllowedPreviewGitURL("git@github.com:acme/web.git") {
		t.Error("SSH URL allowed; want refused")
	}

	// L9: Branch names differing only in case get distinct PreviewEnvironmentNames.
	upper := PreviewEnvironmentName("", false, "Feature", 0, 1)
	lower := PreviewEnvironmentName("", false, "feature", 0, 1)
	if upper == lower {
		t.Errorf("case-only branches collided: Feature=%q feature=%q", upper, lower)
	}

	// L4: Fork PR refs, tags, HEAD, and commit SHAs are refused as branch names.
	f := setupPreviewEngine(t, "srv_A")
	seedStagingWithVolume(t, f)
	for _, badBranch := range []string{
		"refs/pull/42/head",
		"refs/tags/v1.0.0",
		"refs/heads/main",
		"HEAD",
		"1111111111111111111111111111111111111111",
		"../escape",
		"has space",
	} {
		if _, _, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
			ProjectID:           f.projID,
			SourceEnvironmentID: f.staging,
			Branch:              badBranch,
			Generation:          1,
			By:                  By{Actor: "alice", Via: "cli"},
		}); !errors.Is(err, ErrInvalid) {
			t.Errorf("PlanPreviewOpen(branch=%q) = %v, want ErrInvalid", badBranch, err)
		}
	}

	// L5: Offline preview server returns ErrOffline, NOT ErrPreviewAgentOutdated.
	fOffline := setupPreviewEngine(t, "srv_A")
	seedStagingWithVolume(t, fOffline)
	delete(fOffline.agents, "srv_A")
	fOffline.e.SetPreviewStorage(func(string) bool { return false }) // would look outdated if offline wasn't checked first
	_, _, err := fOffline.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           fOffline.projID,
		SourceEnvironmentID: fOffline.staging,
		Branch:              "feature/offline",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("offline preview server = %v, want ErrOffline (not ErrPreviewAgentOutdated)", err)
	}

	// L7: MakeOwner, Route.Path, multiple routes per service (distinct path + distinct port),
	// and plan notes for Mount_File, HostPort, Redirect, and duplicate routes.
	f7 := setupPreviewEngine(t, "srv_A")
	apply(t, f7.e, propose(t, f7.e, "Seed L7 staging",
		Edit{Ref: resource.Ref{Kind: volume.Kind, Scope: f7.staging, Name: "data"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_A"}},
		Edit{
			Ref: resource.Ref{Kind: service.Kind, Scope: f7.staging, Name: "web"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "nginx:1.27",
					Mounts: []*resourcev1.Mount{
						{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/data", MakeOwner: "1000:1000"},
						{Source: &resourcev1.Mount_File{File: &resourcev1.MountFile{Content: "hello"}}, Target: "/etc/app.conf"},
					},
				}},
			},
			Servers: []string{"srv_A"},
		},
		Edit{Ref: resource.Ref{Kind: route.Kind, Scope: f7.staging, Name: "r1-root"}, Spec: &resourcev1.Route{Domain: "a.example.org", Path: "/", Service: "web", Port: 80}, Servers: []string{"srv_A"}},
		Edit{Ref: resource.Ref{Kind: route.Kind, Scope: f7.staging, Name: "r2-api"}, Spec: &resourcev1.Route{Domain: "a.example.org", Path: "/api", Service: "web", Port: 8080}, Servers: []string{"srv_A"}},
		Edit{Ref: resource.Ref{Kind: route.Kind, Scope: f7.staging, Name: "r3-admin"}, Spec: &resourcev1.Route{Domain: "b.example.org", Path: "/", Service: "web", Port: 9090}, Servers: []string{"srv_A"}},
		Edit{Ref: resource.Ref{Kind: route.Kind, Scope: f7.staging, Name: "r4-redir"}, Spec: &resourcev1.Route{Domain: "old.example.org", Redirect: &resourcev1.RouteRedirect{To: "https://a.example.org"}}, Servers: []string{"srv_A"}},
	))
	plan7, res7, err := f7.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID:           f7.projID,
		SourceEnvironmentID: f7.staging,
		Branch:              "feature/routes",
		Generation:          1,
		By:                  By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen(L7) failed: %v", err)
	}
	if len(res7.URLs) != 3 {
		t.Fatalf("L7 URLs = %v, want 3 routes (/, /api, and distinct port 9090)", res7.URLs)
	}
	hasAPIPath := false
	for _, u := range res7.URLs {
		if strings.HasSuffix(u, "/api") {
			hasAPIPath = true
		}
	}
	if !hasAPIPath {
		t.Errorf("Route.Path /api was not preserved in preview URLs: %v", res7.URLs)
	}
	// Inspect planned service for MakeOwner and notes for file mount + redirect omission.
	if err := f7.db.View(ctx, func(tx *store.Tx) error {
		ch, err := tx.GetChange(ctx, plan7.Change)
		if err != nil {
			return err
		}
		for i, it := range ch.Items {
			if it.Kind != string(service.Kind) || it.Name != "web" {
				continue
			}
			decoded, err := f7.e.decode(ctx, tx, store.InChange(it.ResourceID, it.Kind, plan7.Change, i), it.Spec)
			if err != nil {
				return err
			}
			s := decoded.(*resourcev1.Service)
			if len(s.GetApp().GetMounts()) != 1 || s.GetApp().GetMounts()[0].GetMakeOwner() != "1000:1000" {
				t.Errorf("preview mounts = %+v, want MakeOwner=1000:1000 and no Mount_File", s.GetApp().GetMounts())
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var gotFileNote, gotRedirNote bool
	for _, n := range plan7.Notes {
		if n.Reason == "preview_stripped" && strings.Contains(n.Message, "/etc/app.conf") {
			gotFileNote = true
		}
		if n.Reason == "preview_route_omitted" && strings.Contains(n.Message, "r4-redir") {
			gotRedirNote = true
		}
	}
	if !gotFileNote {
		t.Errorf("missing preview_stripped note for Mount_File: %+v", plan7.Notes)
	}
	if !gotRedirNote {
		t.Errorf("missing preview_route_omitted note for Redirect: %+v", plan7.Notes)
	}
}

func TestPreviewPlanWarnsAboutTotalMemory(t *testing.T) {
	f := setupPreviewEngine(t)
	var edits []Edit
	for _, name := range []string{"db", "web"} {
		edits = append(edits, Edit{
			Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: name},
			Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image: "nginx:1.27", Resources: &resourcev1.Resources{Memory: "2304M"},
			}}},
			Servers: []string{"srv_A"},
		})
	}
	apply(t, f.e, propose(t, f.e, "Add two services", edits...))
	p, _, err := f.e.PlanPreviewOpen(t.Context(), PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "too-large", Generation: 1, By: By{Actor: "alice", Via: "cli"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range p.Notes {
		if n.Reason == "preview_over_budget" && strings.Contains(n.Message, "4.5 GiB") && strings.Contains(n.Message, "4 GiB") {
			return
		}
	}
	t.Fatalf("missing memory warning: %+v", p.Notes)
}
