// SPDX-License-Identifier: AGPL-3.0-only

package backup_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/compose"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

// Exercise the actual dump, loader, login verification and volume wipe.
// PostgreSQL probes use TCP because its local socket is trusted. MySQL and
// MariaDB keep only root@localhost, so probe root on the password-checked socket.
func TestPreviewComposeSeedsOnRealDocker(t *testing.T) {
	client := dockertest.Real(t)
	ctx := t.Context()
	stack, err := compose.Parse(ctx, []byte(`
services:
  pg:
    image: postgres:17-alpine
    volumes: ["pgdata:/var/lib/postgresql/data"]
  mysql:
    image: mysql:8.4
    volumes: ["mydata:/var/lib/mysql"]
  maria:
    image: mariadb:11.4
    volumes: ["mariadata:/var/lib/mysql"]
volumes:
  pgdata: {}
  mydata: {}
  mariadata: {}
`), nil)
	if err != nil || len(stack.Services) != 3 {
		t.Fatalf("import Compose: %v", err)
	}
	helper := filepath.Join(t.TempDir(), "dockwell")
	build := exec.CommandContext(ctx, "go", "build", "-trimpath", "-tags", "agent", "-o", helper, "./cmd/dockwell")
	build.Dir = filepath.Join("..", "..")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build helper: %v\n%s", err, out)
	}
	for _, svc := range stack.Services {
		t.Run(svc.Name, func(t *testing.T) {
			ctx := t.Context()
			r := &backup.Runner{Client: client, Root: t.TempDir(), Binary: helper}
			app := proto.CloneOf(svc.Spec.GetApp())
			tag := app.GetImage()
			if err := client.PullImage(ctx, tag, nil); err != nil {
				t.Fatal(err)
			}
			img, err := client.InspectImage(ctx, tag)
			if err != nil {
				t.Fatal(err)
			}
			mount := app.GetMounts()[0]
			root, key, tool := "root", "MYSQL_ROOT_PASSWORD", "mysql"
			if svc.Name == "pg" {
				root, key, tool = "postgres", "POSTGRES_PASSWORD", "psql"
			}
			if svc.Name == "maria" {
				key, tool = "MARIADB_ROOT_PASSWORD", "mariadb"
			}
			const original = "stagingPassword123"
			const fresh = "PreviewBootstrapPassword1234"
			const linked = "PreviewLinkPassword12345678"
			makeVolume := func(identity string) resource.Ref {
				t.Helper()
				env := dockertest.Scope(t)
				ref := resource.Ref{Kind: volume.Kind, Scope: env, Name: mount.GetVolume()}
				target := volume.TargetOf(ref)
				dockertest.Cleanup(t, client, target.Project)
				labels := map[string]string{docker.LabelProject: target.Project, docker.LabelVolume: ref.Name}
				if identity != "" {
					labels[docker.LabelPreviewStorageIdentity] = docker.PreviewStorageIdentity(env, 1, identity)
				}
				if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: target.Name, Labels: labels}); err != nil {
					t.Fatal(err)
				}
				return ref
			}
			query := func(cid, user, password, sql string) (string, bool) {
				t.Helper()
				cmd := []string{"env", "MYSQL_PWD=" + password, tool, "-N", "-B", "--protocol=TCP", "-h127.0.0.1", "-u" + user, "-e", sql}
				if user == "root" {
					cmd = []string{"env", "MYSQL_PWD=" + password, tool, "-N", "-B", "--protocol=SOCKET", "-uroot", "-e", sql}
				}
				if svc.Name == "pg" {
					db := "postgres"
					if user == "shop" {
						db = "shop"
					}
					cmd = []string{"env", "PGPASSWORD=" + password, "psql", "-wXAt", "-h", "127.0.0.1", "-U", user, "-d", db, "-v", "ON_ERROR_STOP=1", "-c", sql}
				}
				var out bytes.Buffer
				code, err := client.Exec(ctx, cid, cmd, docker.Streams{Stdout: &out})
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(out.String()), code == 0
			}
			start := func(ref resource.Ref, pw string) string {
				t.Helper()
				target := volume.TargetOf(ref)
				env := []string{key + "=" + pw}
				if svc.Name == "pg" {
					env = append(env, "POSTGRES_INITDB_ARGS=--auth-host=scram-sha-256")
				}
				cid, err := client.CreateContainer(ctx, docker.ContainerName(target.Project, svc.Name), &docker.CreateRequest{
					Config:     docker.Config{Image: tag, Env: env, Labels: map[string]string{docker.LabelProject: target.Project, docker.LabelService: svc.Name, docker.LabelNumber: "1"}},
					HostConfig: docker.HostConfig{Mounts: []docker.Mount{{Type: "volume", Source: target.Name, Target: mount.GetTarget()}}},
				})
				if err != nil {
					t.Fatal(err)
				}
				if err := client.StartContainer(ctx, cid); err != nil {
					t.Fatal(err)
				}
				ready := "SELECT 1"
				if svc.Name != "pg" {
					ready = "SELECT NOT @@skip_networking"
				}
				for end := time.Now().Add(2 * time.Minute); time.Now().Before(end); time.Sleep(time.Second) {
					if out, ok := query(cid, root, pw, ready); ok && out == "1" {
						return cid
					}
				}
				t.Fatal("database did not accept its bootstrap credential")
				return ""
			}
			source := makeVolume("")
			live := start(source, original)
			setup := "CREATE DATABASE shop; CREATE TABLE shop.notes (n INT); INSERT INTO shop.notes VALUES (42); CREATE USER 'shop'@'%' IDENTIFIED BY 'stagingLink123'; CREATE USER 'legacy'@'%' IDENTIFIED BY 'legacy123';"
			read := "SELECT n FROM shop.notes"
			if svc.Name == "pg" {
				setup = "CREATE TABLE notes (n INT); INSERT INTO notes VALUES (42); CREATE ROLE shop LOGIN PASSWORD 'stagingLink123'; CREATE ROLE legacy LOGIN PASSWORD 'legacy123';"
				read = "SELECT n FROM notes"
			}
			if svc.Name == "pg" {
				if _, ok := query(live, root, original, "CREATE DATABASE shop"); !ok {
					t.Fatal("create shop")
				}
			}
			if _, ok := query(live, root, original, setup); !ok {
				t.Fatal("set up source")
			}
			m, err := r.Take(ctx, backup.Take{ID: id.New(id.Backup), Ref: source})
			if err != nil {
				t.Fatal(err)
			}
			app.Image = resource.PinnedImage(tag, img.Digest(tag))
			app.Env = map[string]string{key: fresh, backup.PreviewPasswordBinding(0): linked}
			for _, interrupt := range []bool{true, false} {
				target := makeVolume("vol_preview")
				name := volume.TargetOf(target).Name
				s := backup.Seed{
					Service: resource.Ref{Kind: "service", Scope: target.Scope, Name: svc.Name}, From: source, Change: id.New(id.Change), Backup: m.ID, App: app,
					Preview: &agentv1.PreviewSeedSource{Sha256: m.SHA256, StoredBytes: m.Size, StorageIdentity: docker.PreviewStorageIdentity(target.Scope, 1, "vol_preview"), Users: []*agentv1.PreviewSeedUser{{Name: "shop", Database: "shop"}}},
				}
				plan, err := r.JudgeSeed(ctx, s)
				if err != nil || plan.PreviewEmptyReason != "" {
					t.Fatalf("judge: %v %s", err, plan.PreviewEmptyReason)
				}
				s.Preview.ReservedBytes = plan.PreviewSeedBytes
				result := ""
				seedCtx := resource.WithOutcome(ctx, func(o resource.Outcome) {
					if o.PreviewSeedResult != "" {
						result = o.PreviewSeedResult
					}
				})
				isolated := false
				filter := map[string][]string{"volume": {name}}
				seedCtx = resource.WithProgress(seedCtx, func(msg string) {
					if msg != "Verifying preview database logins" {
						return
					}
					list, err := client.ListContainers(ctx, filter)
					if err != nil || len(list) != 1 {
						t.Fatalf("expected one isolated loader: %v %v", list, err)
					}
					c, err := client.InspectContainer(ctx, list[0].ID)
					if err != nil || c.HostConfig.NetworkMode != "none" {
						t.Fatalf("loader was not isolated: %v", err)
					}
					isolated = true
					if interrupt {
						if err := client.StopContainer(ctx, c.ID, time.Second); err != nil {
							t.Fatal(err)
						}
					}
				})
				if err := r.SeedNew(seedCtx, s); err != nil || !isolated {
					t.Fatalf("seed: %s %v, isolated=%v", result, err, isolated)
				}
				list, err := client.ListContainers(ctx, filter)
				if err != nil || len(list) != 0 {
					t.Fatal("loader stayed on preview volume")
				}
				stage, err := r.SeedStage(ctx, s)
				if err != nil {
					t.Fatal(err)
				}
				if interrupt {
					n, err := r.MeasureFleetVolume(ctx, name)
					if err != nil || n != 0 || stage == backup.SeedDone || result != "login_verification_failed" {
						t.Fatalf("unverified database: %d bytes, %s %s %v", n, stage, result, err)
					}
					continue
				}
				if stage != backup.SeedDone || result != "verified" {
					t.Fatalf("stage %s, result %s", stage, result)
				}
				preview := start(target, fresh)
				for _, tc := range []struct {
					cid, user, pw string
					want          bool
				}{
					{live, root, fresh, false},
					{live, "shop", linked, false},
					{live, "shop", "stagingLink123", true},
					{live, "legacy", "legacy123", true},
					{preview, root, original, false},
					{preview, "shop", "stagingLink123", false},
					{preview, "legacy", "legacy123", false},
					{preview, "shop", linked, true},
				} {
					if _, ok := query(tc.cid, tc.user, tc.pw, "SELECT 1"); ok != tc.want {
						t.Errorf("login %s on preview=%v: got %v", tc.user, tc.cid == preview, ok)
					}
				}
				audit := "SELECT COUNT(*) FROM mysql.user WHERE account_locked='N' AND NOT ((User='root' AND Host='localhost') OR (User='shop' AND Host='%'))"
				if svc.Name == "pg" {
					audit = "SELECT count(*) FROM pg_catalog.pg_authid WHERE rolname NOT IN ('postgres','shop') AND (rolcanlogin OR rolpassword IS NOT NULL)"
				}
				if svc.Name == "maria" {
					audit = "SELECT COUNT(*) FROM mysql.user WHERE User NOT IN ('root','shop','mariadb.sys','PUBLIC')"
				}
				if svc.Name == "mysql" {
					locked := "SELECT COUNT(*) FROM mysql.user WHERE Host='localhost' AND User IN ('mysql.sys','mysql.infoschema','mysql.session') AND account_locked='Y'"
					if got, ok := query(preview, root, fresh, locked); !ok || got != "3" {
						t.Fatalf("locked MySQL system accounts: %q", got)
					}
				}
				if got, ok := query(preview, root, fresh, audit); !ok || got != "0" {
					t.Fatalf("remaining imported accounts: %q", got)
				}
				for cid, pw := range map[string]string{live: original, preview: fresh} {
					if got, ok := query(cid, root, pw, read); !ok || got != "42" {
						t.Errorf("data after restore: %s", got)
					}
				}
			}
		})
	}
}
