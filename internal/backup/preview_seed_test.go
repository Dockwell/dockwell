// SPDX-License-Identifier: AGPL-3.0-only

package backup

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

func TestPreviewRestoreAdmission(t *testing.T) {
	for _, tt := range []struct{ size, unpacked, want int64 }{
		{10 << 30, 10, (2 << 30) + 30}, {100 << 30, 9, (10 << 30) + 27}, {0, 2, 0}, {100, 0, 0}, {100, math.MaxInt64, 0},
	} {
		if got := previewRoom(tt.unpacked, drillDisk{size: tt.size}); got != tt.want {
			t.Errorf("room for %d on %d = %d", tt.unpacked, tt.size, got)
		}
	}
}

func TestPreviewSeedVerificationBeforePublication(t *testing.T) {
	for _, tc := range []struct{ scenario, want string }{
		{"clean", "verified"}, {"custom_port", "verified"}, {"verified_before_crash", "verified"}, {"other_restore", "insufficient_space"}, {"auth_override", "unsafe_setting:--auth-host"}, {"interrupted", "verified"}, {"unverified", "login_verification_failed"}, {"no_answer", "login_verification_failed"}, {"disk_shrank", "insufficient_space"}, {"load_failed", "restore_failed"}, {"became_shared", "shared_database"}, {"wrong_release", "different_release"}, {"another_generation", "refused"},
	} {
		t.Run(tc.scenario, func(t *testing.T) {
			b, s, source := seedBench(t, false)
			m, _, err := b.runner.backupIn(s.From, s.Backup)
			if err != nil {
				t.Fatal(err)
			}
			v := b.engine.Volume(volume.TargetOf(s.to()).Name)
			identity := docker.PreviewStorageIdentity(s.Service.Scope, 1, "vol_preview")
			v.Labels = map[string]string{docker.LabelPreviewStorageIdentity: identity}
			b.engine.AddVolume(*v)
			s.Preview = &agentv1.PreviewSeedSource{Sha256: m.SHA256, StoredBytes: m.Size, StorageIdentity: identity, Users: []*agentv1.PreviewSeedUser{{Name: "shop", Database: "shop"}}}
			if tc.scenario == "another_generation" {
				s.Preview.StorageIdentity = "different"
			}
			s.App.Env["POSTGRES_PASSWORD"] = strings.Repeat("a", 32)
			s.App.Env[PreviewPasswordBinding(0)] = strings.Repeat("b", 24)
			if tc.scenario == "wrong_release" {
				s.App.Image = "postgres:16"
			}
			s.App.Image += "@sha256:" + strings.Repeat("3", 64)
			if tc.scenario == "custom_port" {
				s.App.Command = []string{"postgres", "-p", "5433", "-c", "shared_preload_libraries=pg_stat_statements"}
				s.App.Entrypoint = []string{"docker-entrypoint.sh"}
				s.App.User = "postgres"
				s.App.Env["POSTGRES_INITDB_ARGS"] = "--locale=C"
			}
			if tc.scenario == "auth_override" {
				s.App.Env["POSTGRES_INITDB_ARGS"] = "--auth-host=trust"
			}
			var queries []string
			b.engine.AddLocalImage("postgres@sha256:"+strings.Repeat("3", 64), dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: func(x dockertest.Exec) int {
				if tc.scenario == "custom_port" && (!slices.Contains(x.Cmd, "PGPORT=5433") || !slices.Contains(x.Env, "POSTGRES_INITDB_ARGS=--locale=C --auth-host=scram-sha-256")) {
					t.Errorf("custom loader settings missing: %v", x.Cmd)
					return 1
				}
				if !strings.Contains(strings.Join(x.Cmd, " "), "ON_ERROR_STOP") {
					return b.postgres(x)
				}
				data, err := io.ReadAll(x.Stdin)
				if err != nil {
					return 1
				}
				sql := string(data)
				queries = append(queries, sql)
				if strings.Contains(sql, "SELECT count(*) FROM pg_catalog.pg_authid") {
					if tc.scenario == "no_answer" {
						return 0
					}
					if tc.scenario == "unverified" {
						_, _ = io.WriteString(x.Stdout, "1\n")
					} else {
						_, _ = io.WriteString(x.Stdout, "0\n")
					}
				}
				return 0
			}})
			b.runner.DrillDisk = func() drillDisk { return drillDisk{size: 100 << 30, free: 50 << 30} }
			result := ""
			ctx := resource.WithOutcome(t.Context(), func(o resource.Outcome) {
				if o.PreviewSeedResult != "" {
					result = o.PreviewSeedResult
				}
			})
			if tc.scenario == "custom_port" {
				ctx = resource.WithProgress(ctx, func(message string) {
					if message != "Verifying preview database logins" {
						return
					}
					containers, err := b.client.ListContainers(ctx, map[string][]string{"volume": {volume.TargetOf(s.to()).Name}})
					if err != nil || len(containers) != 1 {
						t.Fatalf("isolated loader: %v %v", containers, err)
					}
					c, err := b.client.InspectContainer(ctx, containers[0].ID)
					if err != nil || !slices.Equal(c.Config.Cmd, s.App.Command) || !slices.Equal(c.Config.Entrypoint, s.App.Entrypoint) || c.Config.User != "postgres" || c.HostConfig.NetworkMode != "none" {
						t.Fatalf("loader command, user or network: %v, %v", c, err)
					}
				})
			}
			p, err := b.runner.JudgeSeed(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			s.Preview.EmptyReason = p.PreviewEmptyReason
			s.Preview.ReservedBytes = p.PreviewSeedBytes
			switch tc.scenario {
			case "other_restore":
				// B was planned before C consumed the available space. It
				// still fits in isolation, but A holds the remaining margin.
				s.Preview.OtherReservedBytes = p.PreviewSeedBytes
				b.runner.DrillDisk = func() drillDisk { return drillDisk{size: 100 << 30, free: 2*p.PreviewSeedBytes - 1} }
			case "disk_shrank":
				b.runner.DrillDisk = func() drillDisk { return drillDisk{size: 100 << 30, free: p.PreviewSeedBytes - 1} }
			case "load_failed":
				b.loadFails = true
			case "became_shared":
				s.Preview.EmptyReason = "shared_database"
			case "interrupted":
				if err := os.MkdirAll(b.runner.dir(s.to()), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := b.runner.noteSeed(s, SeedFilling); err != nil {
					t.Fatal(err)
				}
			}
			err = b.runner.SeedNew(ctx, s)
			if tc.want == "refused" {
				if err == nil {
					t.Fatal("wrong volume accepted")
				}
				return
			}
			if err != nil || result != tc.want {
				t.Fatalf("seed result = %q, %v, want %s", result, err, tc.want)
			}
			if tc.scenario == "verified_before_crash" {
				b.runner.DrillDisk = func() drillDisk { t.Fatal("remeasured verified volume"); return drillDisk{} }
				if _, err := b.runner.JudgeSeed(ctx, s); err != nil {
					t.Fatal(err)
				}
				s.Preview.EmptyReason = "insufficient_space"
				result = ""
				if err := b.runner.SeedNew(ctx, s); err != nil || result != "verified" {
					t.Fatalf("lost verified seed: %s %v", result, err)
				}
			}
			stage, err := b.runner.SeedStage(ctx, s)
			if err != nil {
				t.Fatal(err)
			}
			data := b.newVolume(s, "data.sql")
			if result == "verified" {
				if stage != SeedDone || !strings.Contains(data, "CREATE TABLE notes;") || strings.Contains(data, "since") {
					t.Fatalf("stage=%s data=%s", stage, data)
				}
				if len(queries) != 3 || !strings.Contains(queries[0], "NOLOGIN PASSWORD NULL") || !strings.Contains(queries[0], s.App.Env["POSTGRES_PASSWORD"]) || !strings.Contains(queries[1], "count(*)") || !strings.Contains(queries[2], "CREATE ROLE") {
					t.Fatal("login removal, verification and link creation ran out of order")
				}
				if !strings.Contains(queries[2], `GRANT CONNECT ON DATABASE "shop" TO "shop"`) {
					t.Fatal("a linked role needs access even when a different role owns the restored database")
				}
			} else if stage == SeedDone || data != "" || len(queries) > 2 {
				t.Fatalf("unverified seed published: stage=%s, data=%s", stage, data)
			}
			for _, h := range b.engine.Helpers() {
				if h.HostConfig.NetworkMode != "none" {
					t.Fatal("loader could reach a network")
				}
			}
			b.unchanged(source)
		})
	}
}

func TestPreviewMySQLAndMariaDBLogins(t *testing.T) {
	for _, engine := range []string{"MySQL", "MariaDB"} {
		for _, verify := range []string{"0", "1", ""} {
			t.Run(engine+"/remaining-"+verify, func(t *testing.T) {
				b := newBench(t)
				image, key, table := "mysql:8.4", "MYSQL_ROOT_PASSWORD", "mysql.user"
				if engine == "MariaDB" {
					image, key, table = "mariadb:11.4", "MARIADB_ROOT_PASSWORD", "mysql.global_priv"
				}
				var queries []string
				b.engine.AddLocalImage(image, dockertest.Image{Config: docker.Config{Cmd: []string{"mysqld"}}, Exec: func(x dockertest.Exec) int {
					data, err := io.ReadAll(x.Stdin)
					if err != nil {
						return 1
					}
					sql := string(data)
					queries = append(queries, sql)
					switch {
					case strings.Contains(sql, "HEX(User)"):
						_, _ = io.WriteString(x.Stdout, "73686F70:25\n726F6F74:25\n612762:686F7374\n")
					case strings.Contains(sql, "COUNT(*)"):
						_, _ = io.WriteString(x.Stdout, verify+"\n")
					}
					return 0
				}})
				cid := b.run("loader", image, "/var/lib/mysql")
				db := &database{kind: kindNamed(engine), user: &user{id: cid}}
				var dump bytes.Buffer
				gz := gzip.NewWriter(&dump)
				_, _ = gz.Write([]byte("CREATE DATABASE shop;\n"))
				if err := gz.Close(); err != nil {
					t.Fatal(err)
				}
				pw := strings.Repeat("a", 32)
				s := Seed{App: &resourcev1.Container{Image: image, Env: map[string]string{key: pw, PreviewPasswordBinding(0): strings.Repeat("b", 24)}, Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: "data"}, Target: "/var/lib/mysql"}}}, Preview: &agentv1.PreviewSeedSource{Users: []*agentv1.PreviewSeedUser{{Name: "shop", Database: "shop"}}}}
				err := b.runner.loadPreview(t.Context(), db, s, &dump)
				if verify == "0" {
					if engine == "MySQL" && len(queries) >= 5 {
						for _, name := range []string{"mysql.sys", "mysql.infoschema", "mysql.session"} {
							if !strings.Contains(queries[4], "CREATE USER '"+name+"'@'localhost' ACCOUNT LOCK") {
								t.Errorf("missing locked %s", name)
							}
						}
					}
					if err != nil || len(queries) != 6 || !strings.Contains(queries[4], "ACCOUNT LOCK") || !strings.Contains(queries[5], "CREATE USER") {
						t.Fatalf("recreate link: %v (%d queries)", err, len(queries))
					}
				} else if !errors.Is(err, errPreviewLogins) || len(queries) != 4 {
					t.Fatalf("accepted uncertain logins: %v (%d queries)", err, len(queries))
				}
				if !strings.Contains(queries[0], "CREATE DATABASE shop;") || !strings.Contains(queries[0], "ALTER USER 'root'@'localhost' IDENTIFIED BY '"+pw+"'") || !strings.Contains(queries[1], table) || !strings.Contains(queries[2], "DROP USER 'root'@'%'") || !strings.Contains(queries[2], "DROP USER 'a''b'@'host'") || !strings.Contains(queries[3], "COUNT(*)=1") {
					t.Fatal("root reset, enumeration, account drops and verification must precede link creation")
				}
			})
		}
	}
}
