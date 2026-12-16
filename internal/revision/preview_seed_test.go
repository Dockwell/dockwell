// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"slices"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

func TestPreviewBackupEligibility(t *testing.T) {
	yes, no := true, false
	base := store.Backup{ServerID: "A", Method: resource.BackupDump, Database: "PostgreSQL", SizeBytes: 2 << 30, SHA256: strings.Repeat("a", 64), EnvironmentProtected: &no, ExclusiveOwner: &yes}
	for _, tc := range []struct {
		reason string
		change func(*store.Backup)
	}{
		{"", func(*store.Backup) {}},
		{"unknown_origin", func(b *store.Backup) { b.EnvironmentProtected = nil }},
		{"unknown_origin", func(b *store.Backup) { b.ExclusiveOwner = nil }},
		{"protected_backup", func(b *store.Backup) { b.EnvironmentProtected = &yes }},
		{"shared_backup", func(b *store.Backup) { b.ExclusiveOwner = &no }},
		{"not_cluster_dump", func(b *store.Backup) { b.OneDatabase = "shop" }},
		{"not_cluster_dump", func(b *store.Backup) { b.Method = "files" }},
		{"not_cluster_dump", func(b *store.Backup) { b.ForLink = "link" }},
		{"different_server", func(b *store.Backup) { b.OffServer = true }},
		{"different_server", func(b *store.Backup) { b.ServerID = "B" }},
		{"different_release", func(b *store.Backup) { b.Database = "MariaDB" }},
		{"backup_unavailable", func(b *store.Backup) { b.SHA256 = "" }},
		{"over_limit", func(b *store.Backup) { b.SizeBytes++ }},
	} {
		b := base
		tc.change(&b)
		if got := backupRefusal(b, "A", "PostgreSQL", 0); got != tc.reason {
			t.Errorf("%+v = %q, want %q", b, got, tc.reason)
		}
	}
	base.SizeBytes = 20 << 30
	if backupRefusal(base, "A", "PostgreSQL", 20) != "" {
		t.Fatal("admin cap not applied")
	}
	base.SizeBytes++
	if backupRefusal(base, "A", "PostgreSQL", 21) != "over_limit" {
		t.Fatal("hard cap bypassed")
	}
}

func TestPreviewBackupLatestAndCurrentOwnership(t *testing.T) {
	ctx := t.Context()
	for _, shared := range []string{"incoming link", "shared database user", "unreadable link"} {
		t.Run(shared, func(t *testing.T) {
			f := setupPreviewEngine(t, "srv_A", "srv_B")
			svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17", Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/var/lib/postgresql/data"}}}}}
			apply(t, f.e, propose(t, f.e, "staging database", Edit{Ref: resource.Ref{Scope: f.staging, Kind: "volume", Name: "data"}, Spec: &resourcev1.Volume{}, Servers: []string{"srv_A"}}, Edit{Ref: resource.Ref{Scope: f.staging, Kind: "service", Name: "db"}, Spec: svc, Servers: []string{"srv_A"}}))
			target := proto.CloneOf(svc)
			now := time.Now().UTC()
			if err := f.db.Update(ctx, func(tx *store.Tx) error {
				db, err := tx.GetResource(ctx, "service", f.staging, "db")
				if err != nil {
					return err
				}
				deps, err := tx.LatestDeployments(ctx, []string{db.ID})
				if err != nil {
					return err
				}
				target.GetApp().Image = resource.PinnedImage("postgres:17", deps[db.ID][0].Digest)
				vol, err := tx.GetResource(ctx, "volume", f.staging, "data")
				if err != nil {
					return err
				}
				for i, name := range []string{"old", "newest", "protected", "unfinished"} {
					protected, exclusive := name == "protected", true
					b := store.Backup{ID: name, VolumeID: vol.ID, Volume: "data", EnvironmentID: f.staging, ServerID: "srv_A", Method: resource.BackupDump, Database: "PostgreSQL", StartedAt: now.Add(time.Duration(i) * time.Minute), SizeBytes: 40, SHA256: strings.Repeat("a", 64), State: store.BackupDone, EnvironmentProtected: &protected, ExclusiveOwner: &exclusive}
					if name == "unfinished" {
						b.State = "running"
					}
					if err := tx.CreateBackup(ctx, b); err != nil {
						return err
					}
					if err := tx.FinishBackup(ctx, b); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			check := func(server, chosen, want, reason string) {
				t.Helper()
				if err := f.db.View(ctx, func(tx *store.Tx) error {
					b, why := f.e.previewBackup(ctx, tx, f.staging, server, "db", target, 0, chosen)
					if b.ID != want || why != reason {
						t.Fatalf("selected %q, %q; want %q, %q", b.ID, why, want, reason)
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			}
			check("srv_A", "", "newest", "")
			check("srv_A", "protected", "", "protected_backup")
			check("srv_B", "newest", "", "different_server")
			scopeID, kind, reason := "env_other_project", "link", "shared_database"
			var msg proto.Message = &resourcev1.Link{Service: "db", MeetsEnvironment: f.staging}
			if shared == "shared database user" {
				scopeID, kind, msg = f.staging, "database.user", &resourcev1.DatabaseUser{Service: "db", Shared: true}
			}
			raw, err := proto.Marshal(msg)
			if err != nil {
				t.Fatal(err)
			}
			if shared == "unreadable link" {
				raw, reason = []byte{0xff}, "unknown_origin"
			}
			if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
				if err := tx.CreateChange(ctx, store.Change{ID: "chg_shared", Summary: "Add consumer", Actor: "test", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: now}); err != nil {
					return err
				}
				_, err := tx.AddRevision(ctx, store.NewRevision{ID: "consumer", Kind: kind, Scope: scopeID, Name: "shop", Spec: raw, Change: "chg_shared", Position: 1, At: now})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			check("srv_A", "newest", "", reason)
		})
	}
}

func TestPreviewSeedAccess(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		head      int64
		protected bool
		caps      []string
		reason    string
	}{
		{2, false, []string{"deploy", "seed"}, "fork"},
		{1, false, []string{"deploy"}, "not_approved"},
		{1, true, []string{"deploy", "seed"}, "protected"},
		{1, false, []string{"deploy", "seed"}, "update_agent"},
	} {
		eng := &Engine{}
		edits := []Edit{{Ref: resource.Ref{Kind: "service", Name: "db"}, Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}}}}
		var result PreviewPlanResult
		in := buildPreviewInput{PullRequest: 5, CreateNewEnv: true, Policy: &resourcev1.PreviewPolicy{Seed: true}, SourceProtected: tc.protected, BaseRepositoryID: 1, HeadRepositoryID: tc.head, Capabilities: tc.caps}
		if err := eng.previewSeeds(ctx, in, &loadedSource{}, edits, nil, &result); err != nil || edits[0].Restore != nil || len(result.Seeds) != 1 || result.Seeds[0].Result != tc.reason {
			t.Fatalf("%s: %+v %v", tc.reason, result.Seeds, err)
		}
	}
	for _, c := range []string{"seed", " SEED "} {
		if checkSeedGuard(nil, "env", 1, 1, 2, 2, "head", []string{"deploy", c}) == nil {
			t.Fatal("seed without approval")
		}
	}
}

func TestPreviewSeedLimitRequiresAdmin(t *testing.T) {
	f := setupPreviewEngine(t)
	for _, tc := range []struct {
		role  string
		limit uint32
		want  string
	}{{store.RoleDeveloper, 3, "only an admin"}, {store.RoleAdmin, 21, "20 GiB"}, {store.RoleAdmin, 20, ""}} {
		ctx := place.WithCaller(t.Context(), place.Caller{UserID: "usr_ed", Grants: []store.Grant{{UserID: "usr_ed", ProjectID: store.Install, Role: tc.role}}})
		_, err := f.e.Propose(ctx, Proposal{Summary: "Change cap", Actor: "editor", Edits: []Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"}, Spec: &resourcev1.Environment{Previews: &resourcev1.PreviewPolicy{Enabled: true, Server: "srv_A", Zone: "preview.example.com", Seed: true, SeedLimitGib: tc.limit}}}}})
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("%+v: %v", tc, err)
		}
	}
}

func TestPreviewSourceCredentialsStayOut(t *testing.T) {
	src := &loadedSource{}
	for _, tc := range []struct{ image, key string }{{"postgres:17", "POSTGRES_PASSWORD"}, {"mysql:8.4", "MYSQL_ROOT_PASSWORD"}, {"mariadb:11.4", "MARIADB_ROOT_PASSWORD"}} {
		t.Run(tc.image, func(t *testing.T) {
			svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: tc.image, Env: map[string]string{tc.key: "source-password", "MYSQL_ALLOW_EMPTY_PASSWORD": "yes"}}}, Secrets: map[string]string{tc.key: "SHARED"}, Variables: map[string]string{tc.key + "_FILE": "PW_FILE"}}
			src.services = []loadedRes[*resourcev1.Service]{{spec: svc}}
			secrets, vars := previewPasswordRefs(src)
			if !secrets["SHARED"] || !vars["PW_FILE"] {
				t.Fatal("database password could be copied through another alias")
			}
			var previous string
			for _, env := range []string{"env_g1", "env_g2"} {
				preview := proto.CloneOf(svc)
				var edits []Edit
				if err := previewDatabaseCredentials(buildPreviewInput{PreviewEnvID: env}, src, []Edit{{Ref: resource.Ref{Name: "db"}, Spec: preview, Restore: &resource.RestoreSource{}}}, map[string]bool{}, &edits); err != nil {
					t.Fatal(err)
				}
				if len(edits) != 1 || preview.GetSecrets()[tc.key] != edits[0].Ref.Name || len(preview.GetVariables()) != 0 || len(preview.GetApp().GetEnv()) != 0 {
					t.Fatal("unsafe source setting copied")
				}
				pw := edits[0].Spec.(*resourcev1.Secret).GetValue()
				if pw == "source-password" || len(pw) < 24 || pw == previous {
					t.Fatal("bootstrap credential reused")
				}
				previous = pw
			}
		})
	}
}

func TestPreviewSQLSettings(t *testing.T) {
	for _, seed := range []bool{false, true} {
		svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{
			Image: "postgres:17", Command: []string{"postgres", "-p", "5433", "-c", "shared_preload_libraries=pg_stat_statements"},
			Entrypoint: []string{"/usr/local/bin/docker-entrypoint.sh"}, User: "postgres", Env: map[string]string{"POSTGRES_INITDB_ARGS": "--locale=C"},
		}}}
		expected := proto.CloneOf(svc)
		ed := Edit{Ref: resource.Ref{Name: "db"}, Spec: svc}
		if seed {
			ed.Restore = &resource.RestoreSource{}
		}
		var edits []Edit
		if err := previewDatabaseCredentials(buildPreviewInput{CreateNewEnv: true, PreviewEnvID: "preview"}, &loadedSource{}, []Edit{ed}, map[string]bool{}, &edits); err != nil {
			t.Fatal(err)
		}
		if !proto.Equal(expected.GetApp(), svc.GetApp()) || !seed && (!proto.Equal(expected, svc) || len(edits) != 0) || seed && len(edits) != 1 {
			t.Errorf("seed=%v, changed SQL configuration: %v", seed, svc)
		}
	}
}

func TestPreviewRefusesAuthenticationOverrides(t *testing.T) {
	for _, tc := range []struct {
		image   string
		cmd     []string
		setting string
	}{
		{"mysql:8.4", []string{"mysqld", "--skip-grant-tables"}, "--skip-grant-tables"},
		{"mariadb:11.4", []string{"--skip_networking=0"}, "--skip-networking"},
		{"postgres:17", []string{"postgres", "-c", "hba_file=/tmp/auth"}, "hba_file"},
		{"postgres:17", []string{"-cpassword_encryption=md5"}, "password_encryption"},
		{"mysql:8.4", []string{"--authentication-policy=x"}, "--authentication-policy"},
		{"mysql:8.4", []string{"--default-authentication-plugin=x"}, "--default-authentication-plugin"},
	} {
		app := &resourcev1.Container{Image: tc.image, Command: tc.cmd}
		svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: app}}
		edits := []Edit{{Ref: resource.Ref{Name: "db"}, Spec: svc}}
		src := &loadedSource{links: []loadedRes[*resourcev1.Link]{{rec: store.Resource{Name: "db"}, spec: &resourcev1.Link{MeetsEnvironment: "env_external"}}}}
		in := buildPreviewInput{PullRequest: 5, CreateNewEnv: true, Policy: &resourcev1.PreviewPolicy{Seed: true}, BaseRepositoryID: 1, HeadRepositoryID: 1, Capabilities: []string{"deploy", "seed"}}
		var result PreviewPlanResult
		if err := (&Engine{}).previewSeeds(t.Context(), in, src, edits, nil, &result); err != nil || len(result.Seeds) != 2 || result.Seeds[0].Service == result.Seeds[1].Service || result.Seeds[1].Result != "unsafe_setting:"+tc.setting || edits[0].Restore != nil || !slices.Equal(app.GetCommand(), tc.cmd) {
			t.Errorf("%s: %+v, %v", tc.setting, result.Seeds, err)
		}
	}
}

func TestPreviewSeedVariableSettingsAndRedeploy(t *testing.T) {
	src := &loadedSource{variables: map[string]loadedRes[*resourcev1.Variable]{"db_user": {spec: &resourcev1.Variable{Value: "shop"}}, "args": {spec: &resourcev1.Variable{Value: "--locale=C --auth-host=trust"}}}}
	for image, key := range map[string]string{"postgres:17": "POSTGRES_USER", "mysql:8.4": "MYSQL_USER", "mariadb:11.4": "MARIADB_USER"} {
		svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: image}}, Variables: map[string]string{key: "db_user"}}
		if previewConfiguredUser(src, svc) != "shop" {
			t.Fatalf("%s: variable not resolved", image)
		}
		if key != "POSTGRES_USER" {
			if previewBootstrap(src, svc) != "root" {
				t.Fatal("MySQL app user treated as root")
			}
			continue
		}
		if previewBootstrap(src, svc) != "shop" {
			t.Fatal("custom bootstrap user missed")
		}
		svc.Variables["POSTGRES_INITDB_ARGS"] = "args"
		if previewUnsafeSetting(src, svc) != "--auth-host" {
			t.Fatal("missed variable auth override")
		}
		delete(svc.Variables, "POSTGRES_INITDB_ARGS")
		prior := proto.CloneOf(svc)
		prior.Secrets = map[string]string{"POSTGRES_PASSWORD": previewRootSecret("preview", "db"), "DOCKWELL_PREVIEW_PASSWORD_0": "linkSecret"}
		src.priorServices = map[string]*resourcev1.Service{"db": prior}
		src.priorSeeds = []store.PreviewSeed{{Service: "db", BackupID: "backup", Result: "verified"}}
		var links []Edit
		if err := previewDatabaseCredentials(buildPreviewInput{PreviewEnvID: "preview"}, src, []Edit{{Ref: resource.Ref{Scope: "preview", Name: "db"}, Spec: svc}}, map[string]bool{"linkSecret": true}, &links); err != nil || len(links) != 0 || !proto.Equal(prior, svc) {
			t.Fatalf("redeploy changed service: %v %v", svc, err)
		}
	}
}

func TestPreviewSeededRedeployKeepsValidatedCredentials(t *testing.T) {
	for _, image := range []string{"postgres:17", "mysql:8.4", "mariadb:11.4"} {
		t.Run(image, func(t *testing.T) {
			root := map[string]string{"postgres:17": "POSTGRES_PASSWORD", "mysql:8.4": "MYSQL_ROOT_PASSWORD", "mariadb:11.4": "MARIADB_ROOT_PASSWORD"}[image]
			app := &resourcev1.Container{Image: image, Env: map[string]string{root: "source"}}
			source := &resourcev1.Service{Runs: &resourcev1.Service_App{App: app}, ShownEnv: []string{root}, Preview: true}
			if image != "postgres:17" {
				app.Env["MYSQL_USER"] = "shop"
				source.ShownEnv = append(source.ShownEnv, "MYSQL_USER")
				source.Secrets = map[string]string{"MYSQL_PASSWORD": "SHOP_PASSWORD"}
			}
			src := &loadedSource{services: []loadedRes[*resourcev1.Service]{{rec: store.Resource{Name: "db"}, spec: source}}}
			prepare := func(first bool) *resourcev1.Service {
				svc := proto.CloneOf(source)
				ed := Edit{Ref: resource.Ref{Kind: "service", Scope: "preview", Name: "db"}, Spec: svc}
				svc.Secrets = nil
				if first {
					ed.Restore = &resource.RestoreSource{}
					if image != "postgres:17" {
						svc.Secrets = map[string]string{"DOCKWELL_PREVIEW_PASSWORD_0": "SHOP_PASSWORD"}
					}
				}
				var edits []Edit
				generated := map[string]bool{"SHOP_PASSWORD": true}
				passwords, _ := previewPasswordRefs(src)
				wirePreviewLinks(src, []Edit{ed}, generated, nil, passwords)
				if err := previewDatabaseCredentials(buildPreviewInput{PreviewEnvID: "preview", CreateNewEnv: first}, src, []Edit{ed}, generated, &edits); err != nil {
					t.Fatal(err)
				}
				if err := (&service.Driver{}).Validate(svc); err != nil {
					t.Fatalf("first=%v: %v", first, err)
				}
				return svc
			}
			first := prepare(true)
			src.priorServices = map[string]*resourcev1.Service{"db": first}
			src.priorSeeds = []store.PreviewSeed{{Service: "db", BackupID: "backup", Result: "restore_failed"}}
			if again := prepare(false); !proto.Equal(first, again) {
				t.Fatalf("redeploy changed database: %v -> %v", first, again)
			}
		})
	}
}

func TestPreviewPlannerRefusesIndirectStartupSettings(t *testing.T) {
	check := func(app *resourcev1.Container, vars map[string]string, want string) {
		t.Helper()
		svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: app}, Variables: vars}
		src := &loadedSource{variables: map[string]loadedRes[*resourcev1.Variable]{"options": {spec: &resourcev1.Variable{Value: "--skip_grant_tables"}}}}
		edits := []Edit{{Ref: resource.Ref{Name: "db"}, Spec: svc}}
		in := buildPreviewInput{PullRequest: 5, CreateNewEnv: true, Policy: &resourcev1.PreviewPolicy{Seed: true}, BaseRepositoryID: 1, HeadRepositoryID: 1, Capabilities: []string{"deploy", "seed"}}
		var result PreviewPlanResult
		if err := (&Engine{}).previewSeeds(t.Context(), in, src, edits, nil, &result); err != nil || len(result.Seeds) != 1 || result.Seeds[0].Result != "unsafe_setting:"+want || edits[0].Restore != nil {
			t.Errorf("%s: %+v, %v", want, result.Seeds, err)
		}
	}
	for _, shell := range []string{"sh", "bash", "ash", "dash", "zsh"} {
		check(&resourcev1.Container{Image: "postgres:17", Command: []string{shell, "-c", "POSTGRES_HOST_AUTH_METHOD=trust exec docker-entrypoint.sh postgres"}}, nil, shell+" -c")
		check(&resourcev1.Container{Image: "postgres:17", Entrypoint: []string{"/usr/bin/env", "/bin/" + shell}, Command: []string{"-ec", "POSTGRES_INITDB_ARGS=--auth=trust postgres"}}, nil, shell+" -c")
	}
	check(&resourcev1.Container{Image: "postgres:17", Command: []string{"bash", "-o", "pipefail", "-c", "postgres"}}, nil, "bash -c")
	for _, flag := range []string{"--init-file", "--plugin-load", "--plugin-load-add", "--defaults-file", "--defaults-extra-file", "--skip-gr", "--skip-grant", "--skip-grant-tables"} {
		check(&resourcev1.Container{Image: "mariadb:11.4", Command: []string{"mariadbd", flag + "=/x"}}, nil, flag)
	}
	for _, flag := range []string{"config_file", "hba_file"} {
		check(&resourcev1.Container{Image: "postgres:17", Command: []string{"postgres", "-c'" + flag + "=/x'"}}, nil, flag)
	}
	check(&resourcev1.Container{Image: "mysql:8.4", Entrypoint: []string{"docker-entrypoint.sh", "$OPTS"}, Env: map[string]string{"OPTS": "--skip-grant-tables"}}, nil, "$")
	check(&resourcev1.Container{Image: "mysql:8.4", Command: []string{"env", "OPTS=abc", "mysqld"}}, nil, "OPTS")
	check(&resourcev1.Container{Image: "mysql:8.4", Env: map[string]string{"OPTS": "--skip_grant_tables"}}, nil, "--skip-grant-tables")
	check(&resourcev1.Container{Image: "mysql:8.4"}, map[string]string{"OPTS": "options"}, "--skip-grant-tables")
	check(&resourcev1.Container{Image: "postgres:17", Env: map[string]string{"POSTGRES_INITDB_WALDIR": "/var/wal"}, Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/var/lib/postgresql/data"}}}, nil, "POSTGRES_INITDB_WALDIR")
}

func TestPreviewDeployOnlyRedeployKeepsLinkPasswords(t *testing.T) {
	for _, tc := range []struct{ image, root string }{
		{"postgres:17", "POSTGRES_PASSWORD"},
		{"mysql:8.4", "MYSQL_ROOT_PASSWORD"},
		{"mariadb:11.4", "MARIADB_ROOT_PASSWORD"},
	} {
		t.Run(tc.image, func(t *testing.T) {
			source := &resourcev1.Service{
				Runs:     &resourcev1.Service_App{App: &resourcev1.Container{Image: tc.image, Env: map[string]string{"MYSQL_USER": "shop"}}},
				Secrets:  map[string]string{tc.root: "ROOT_PW", "MYSQL_PASSWORD": "SHOP_PASSWORD"},
				ShownEnv: []string{"MYSQL_USER"}, Preview: true,
			}
			if tc.image == "postgres:17" {
				delete(source.Secrets, "MYSQL_PASSWORD")
				source.GetApp().Env = map[string]string{"POSTGRES_USER": "shop"}
				source.ShownEnv = []string{"POSTGRES_USER"}
			}
			if err := (&service.Driver{}).Validate(source); err != nil {
				t.Fatal(err)
			}
			src := &loadedSource{services: []loadedRes[*resourcev1.Service]{{rec: store.Resource{Name: "db"}, spec: source}}}
			passwords, _ := previewPasswordRefs(src)
			for _, first := range []bool{true, false} {
				svc := proto.CloneOf(source)
				svc.Secrets = nil
				edits := []Edit{{Ref: resource.Ref{Kind: "service", Scope: "preview", Name: "db"}, Spec: svc}}
				generated := map[string]bool{"ROOT_PW": true, "SHOP_PASSWORD": true}
				wirePreviewLinks(src, edits, generated, nil, passwords)
				var links []Edit
				if err := previewDatabaseCredentials(buildPreviewInput{PreviewEnvID: "preview", CreateNewEnv: first}, src, edits, generated, &links); err != nil {
					t.Fatal(err)
				}
				if err := (&service.Driver{}).Validate(svc); err != nil {
					t.Fatal(err)
				}
				if !proto.Equal(source, svc) || len(links) != 0 {
					t.Fatalf("first=%v: unexpected credentials: %v", first, svc)
				}
				src.priorServices = map[string]*resourcev1.Service{"db": svc}
				src.priorSeeds = []store.PreviewSeed{{Service: "db", Result: "not_approved"}, {Service: "other", BackupID: "backup"}}
			}
		})
	}
}

func TestPreviewStartupSettingsPlannerAndAgent(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cmd    []string
		env    map[string]string
		refuse bool
	}{
		{"env split", []string{"/usr/bin/env", "-S", "postgres"}, nil, true},
		{"env split attached", []string{"env", "-Spostgres"}, nil, true},
		{"env split path", []string{"env", "-S/bin/sh"}, nil, true},
		{"env split long", []string{"env", "--split-string", "postgres"}, nil, true},
		{"env split value", []string{"env", "--split-string=postgres"}, nil, true},
		{"su", []string{"/bin/su", "postgres", "-c", "postgres"}, nil, true},
		{"runuser", []string{"runuser", "postgres", "-c", "postgres"}, nil, true},
		{"su command", []string{"su", "--command=postgres", "postgres"}, nil, true},
		{"perl", []string{"perl", "-e", "exec 'postgres'"}, nil, true},
		{"python", []string{"python", "-c", "run()"}, nil, true},
		{"python3", []string{"/usr/bin/python3", "-c", "run()"}, nil, true},
		{"ruby", []string{"ruby", "-e", "exec 'postgres'"}, nil, true},
		{"awk", []string{"awk", "BEGIN {system(\"postgres\")}"}, nil, true},
		{"ksh", []string{"ksh", "-c", "postgres"}, nil, true},
		{"fish", []string{"/usr/bin/fish", "-c", "postgres"}, nil, true},
		{"fish eval", []string{"fish", "-e", "postgres"}, nil, true},
		{"enable", []string{"mysqld", "--enable-skip-grant-tables"}, nil, true},
		{"loose enable", []string{"mariadbd", "--loose-enable-skip-grant-tables"}, nil, true},
		{"auth flag", nil, map[string]string{"POSTGRES_INITDB_ARGS": "--auth=trust"}, true},
		{"host flag", nil, map[string]string{"POSTGRES_INITDB_ARGS": "--auth-host=trust"}, true},
		{"local flag", nil, map[string]string{"POSTGRES_INITDB_ARGS": "--auth-local=trust"}, true},
		{"postgres db", nil, map[string]string{"POSTGRES_DB": "auth"}, false},
		{"mysql user", nil, map[string]string{"MYSQL_USER": "auth"}, false},
		{"bare auth host", nil, map[string]string{"POSTGRES_DB": "auth-host"}, false},
		{"bare auth local", nil, map[string]string{"POSTGRES_DB": "auth-local"}, false},
		{"embedded auth", nil, map[string]string{"POSTGRES_DB": "app--auth"}, false},
		{"search path", []string{"postgres", "-c", "search_path=auth,public"}, nil, false},
		{"time zone", []string{"postgres", "-c", "TimeZone=UTC"}, nil, false},
		{"date style", []string{"postgres", "-c", "DateStyle=ISO, MDY"}, nil, false},
		{"log prefix", []string{"postgres", "-c", "log_line_prefix=%m user=%u "}, nil, false},
		{"shell path setting", []string{"postgres", "-c", "archive_command=/bin/sh", "-c", "x=1"}, nil, false},
		{"unsafe server setting", []string{"postgres", "-c", "HBA_FILE=/x"}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := &resourcev1.Container{Image: "postgres:17", Command: tc.cmd, Env: tc.env}
			if tc.env["MYSQL_USER"] != "" || slices.Contains(tc.cmd, "mysqld") {
				app.Image = "mysql:8.4"
			} else if slices.Contains(tc.cmd, "mariadbd") {
				app.Image = "mariadb:11.4"
			}
			svc := &resourcev1.Service{Runs: &resourcev1.Service_App{App: app}}
			agent := backup.PreviewAuthSetting(app)
			if (agent != "") != tc.refuse {
				t.Errorf("agent=%q, want refused=%v", agent, tc.refuse)
			}
			edits := []Edit{{Ref: resource.Ref{Name: "db"}, Spec: svc}}
			in := buildPreviewInput{PullRequest: 5, CreateNewEnv: true, Policy: &resourcev1.PreviewPolicy{Seed: true}, BaseRepositoryID: 1, HeadRepositoryID: 1, Capabilities: []string{"deploy", "seed"}}
			var result PreviewPlanResult
			want := "update_agent" // Safe settings proceed to the agent capability check.
			if tc.refuse {
				want = "unsafe_setting:" + agent
			}
			if err := (&Engine{}).previewSeeds(t.Context(), in, &loadedSource{}, edits, nil, &result); err != nil || len(result.Seeds) != 1 || result.Seeds[0].Result != want {
				t.Errorf("planner=%+v, %v, want %q", result.Seeds, err, want)
			}
		})
	}
}
