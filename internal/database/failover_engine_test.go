// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestEngineLeaseArmFenceAndPromote(t *testing.T) {
	for _, tc := range []struct {
		name, image string
		engine      spec.ReplicaEngine
		port        uint32
		writeStop   string
	}{
		{"mysql", "mysql:8.4", spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, 3306, "SET GLOBAL super_read_only = ON"},
		{"mariadb", "mariadb:12.3", spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, 3306, "SET GLOBAL read_only = NO_LOCK_NO_ADMIN"},
		{"redis", "redis:6.2", spec.ReplicaEngine_REPLICA_ENGINE_REDIS, 6379, "CLIENT PAUSE 30000 WRITE"},
		{"valkey", "valkey/valkey:8", spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, 6379, "CLIENT PAUSE 30000 WRITE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			scope := id.New(id.Environment)
			project := docker.Project(scope)
			fake := dockertest.New(t)
			fake.AddLocalImage(tc.image, dockertest.Image{})
			client := fake.Client()
			t.Cleanup(client.Close)
			const bridge, address = "failover", "10.112.5.5"
			if _, err := client.CreateNetwork(ctx, &docker.NetworkCreate{Name: bridge, Driver: "bridge", IPAM: &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: "10.112.5.0/26"}}}}); err != nil {
				t.Fatal(err)
			}
			p := &spec.PostgresReplica{
				DatabaseId: "svc_test", Service: "db", Engine: tc.engine, Port: tc.port,
				PrimaryAddress: address, ReplicaAddress: "10.112.5.6", Image: tc.image,
				Slot: "dw_rep_1234567890abcdef12345678", PrimaryVolume: "data",
			}
			mount, _, _ := standbyBoot(p)
			cid, err := client.CreateContainer(ctx, docker.ContainerName(project, "db"), &docker.CreateRequest{
				Config: docker.Config{Image: tc.image, Labels: map[string]string{docker.LabelProject: project, docker.LabelService: "db", docker.LabelNumber: "1"}},
				HostConfig: docker.HostConfig{
					NetworkMode: bridge, RestartPolicy: docker.RestartPolicy{Name: "always"},
					Mounts: []docker.Mount{{Type: "volume", Source: p.GetPrimaryVolume(), Target: mount}},
				},
				NetworkingConfig: docker.NetworkingConfig{EndpointsConfig: map[string]*docker.EndpointSettings{
					bridge: {IPAMConfig: &docker.EndpointIPAM{IPv4Address: address}},
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := client.StartContainer(ctx, cid); err != nil {
				t.Fatal(err)
			}
			var commands []string
			aof := false
			drainTimedOut := false
			applierError, failDuringWait, applierStopped, busy := false, false, false, false
			advancing := true
			appliedReads := 0
			r := &ReplicaRuntime{
				Client: client, FenceDir: t.TempDir(),
				Address: func(context.Context, string, *docker.Container) (string, error) { return address, nil },
				exec: func(_ context.Context, _ string, args []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
					raw, err := io.ReadAll(streams.Stdin)
					if err != nil {
						return 1, err
					}
					input := strings.TrimSpace(string(raw))
					commands = append(commands, input)
					switch {
					case input == "INFO persistence" && aof:
						_, _ = io.WriteString(streams.Stdout, "aof_enabled:1\naof_last_write_status:ok\n")
					case input == "REPLICAOF NO ONE":
						_, _ = io.WriteString(streams.Stdout, "OK\n")
					case strings.Contains(input, "ACL LIST"):
						_, _ = io.WriteString(streams.Stdout, "user default on #"+strings.Repeat("a", 64)+" +@all\n")
					case slices.Contains(args, "reviewed-replica-acl"):
						commands = append(commands, "ACL LOAD")
						_, _ = io.WriteString(streams.Stdout, "OK\n")
					case strings.HasSuffix(input, "\\G"):
						state := "Yes\n"
						if applierStopped {
							state = "No\n"
						}
						if applierError {
							state = "No\nLast_SQL_Errno: 1062\nLast_SQL_Error: duplicate key\n"
						}
						if replicaMaria(p) {
							_, _ = io.WriteString(streams.Stdout, "Gtid_IO_Pos: 0-19-42\nSlave_SQL_Running: "+state)
						} else {
							_, _ = io.WriteString(streams.Stdout, "Retrieved_Gtid_Set: aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee:1-42\nReplica_SQL_Running: "+state)
						}
					case input == "START REPLICA SQL_THREAD" || input == "START SLAVE SQL_THREAD":
						applierStopped = false
					case strings.HasPrefix(input, "SELECT EXISTS("):
						if !applierStopped && busy {
							_, _ = io.WriteString(streams.Stdout, "1\n")
						} else {
							_, _ = io.WriteString(streams.Stdout, "0\n")
						}
					case strings.HasPrefix(input, "SELECT @@global.gtid_"):
						if advancing {
							appliedReads++
						}
						_, _ = fmt.Fprintln(streams.Stdout, appliedReads)
					case strings.HasPrefix(input, "SELECT "):
						reply := "0\n"
						if drainTimedOut {
							reply = "1\n"
						}
						if failDuringWait {
							applierError = true
						}
						_, _ = io.WriteString(streams.Stdout, reply)
					case strings.HasPrefix(input, "SHOW "):
						_, _ = io.WriteString(streams.Stdout, "channel\n")
					}
					return 0, nil
				},
			}
			kernel := newFakeLeaseKernel()
			mgr, err := NewFailoverLeaseManager(t.TempDir(), r)
			if err != nil {
				t.Fatal(err)
			}
			mgr.Kernel = kernel
			mgr.Clock = func() time.Duration { return time.Minute }
			r.Leases = mgr
			r.InstallFence()
			call := &agentv1.PostgresReplicaCall{
				Scope: scope, Replica: p,
				Operation: agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE, ReplicaAddress: "primary", Generation: 1, LeaseKey: testLeaseKey(t),
			}
			if ReplicaCache(tc.engine) {
				if _, err := r.Call(ctx, call); err == nil || !strings.Contains(err.Error(), "append-only persistence") {
					t.Fatalf("arm without AOF: %v", err)
				}
				p.PrimaryAddress = "10.112.5.7"
				if _, err := r.Call(ctx, call); err == nil || !strings.Contains(err.Error(), "pinned private address") {
					t.Fatalf("arm without pinned address: %v", err)
				}
				p.PrimaryAddress, aof = address, true
			}
			if _, err := r.Call(ctx, call); err != nil {
				t.Fatal(err)
			}
			rec, ok := mgr.RecordSnapshot(p.GetDatabaseId())
			c, err := client.InspectContainer(ctx, cid)
			if err != nil || !ok || !rec.Armed || c.HostConfig.RestartPolicy.Name != "no" || !kernel.isActive(address, tc.port) {
				t.Fatalf("arm did not install the guards: %+v, %v", rec, err)
			}
			mgr.executeSelfFence(ctx, &rec)
			c, err = client.InspectContainer(ctx, cid)
			rec, _ = mgr.RecordSnapshot(p.GetDatabaseId())
			if err != nil || c.State.Running || !rec.LeaseExpired || kernel.isActive(address, tc.port) || !slices.Contains(commands, tc.writeStop) {
				t.Fatalf("self-fence did not close the primary: %v, %v", err, commands)
			}
			standby, err := client.CreateContainer(ctx, p.GetSlot(), &docker.CreateRequest{
				Config: docker.Config{Image: p.GetImage(), Labels: map[string]string{replicaLabel: scope + "/" + p.GetDatabaseId()}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := client.StartContainer(ctx, standby); err != nil {
				t.Fatal(err)
			}
			p.PrimaryAway, p.FailoverGeneration = true, 2
			call.Operation = agentv1.PostgresReplicaCall_OPERATION_PROMOTE
			if ReplicaCache(tc.engine) {
				call.CacheAcl = &agentv1.ReplicaCacheACL{}
			}
			commands = nil
			if ReplicaSQL(tc.engine) {
				applierError = true
				if _, err := r.Call(ctx, call); err == nil || !strings.Contains(err.Error(), "duplicate key") || errors.Is(err, resource.ErrReplicaRelayDrainPending) {
					t.Fatalf("applier failure was not surfaced: %v", err)
				}
				applierError = false
				drainTimedOut = true
				advancing = false
				failDuringWait = true
				if _, err := r.Call(ctx, call); err == nil || !strings.Contains(err.Error(), "duplicate key") || resource.ReasonOf(err) != resource.ReasonReplicaApplierFailed {
					t.Fatalf("applier error during the wait was not surfaced: %v", err)
				}
				applierError, failDuringWait = false, false
				if _, err := r.Call(ctx, call); err == nil || !strings.Contains(err.Error(), "did not advance") || errors.Is(err, resource.ErrReplicaRelayDrainPending) {
					t.Fatalf("stalled applier was retried: %v", err)
				}
				busy, applierStopped = true, true
				if _, err := r.Call(ctx, call); !errors.Is(err, resource.ErrReplicaRelayDrainPending) || applierStopped {
					t.Fatalf("a cleanly stopped applier did not start and keep the busy transaction pending: %v", err)
				}
				advancing, busy = true, false
				if _, err := r.Call(ctx, call); !errors.Is(err, resource.ErrReplicaRelayDrainPending) {
					t.Fatalf("relay drain timeout did not leave promotion pending: %v", err)
				}
				if got := strings.Join(commands, "\n"); strings.Contains(got, "RESET ") || strings.Contains(got, "read_only=OFF") {
					t.Fatalf("timed-out promotion reset the channel or enabled writes: %s", got)
				}
				drainTimedOut = false
				commands = nil
			}
			if _, err := r.Call(ctx, call); err != nil {
				t.Fatal(err)
			}
			joined := strings.Join(commands, "\n")
			switch {
			case ReplicaCache(tc.engine):
				if acl, promote := slices.Index(commands, "ACL LOAD"), slices.Index(commands, "REPLICAOF NO ONE"); acl < 0 || promote <= acl {
					t.Fatalf("cache promotion did not load the ACL before enabling writes: %s", joined)
				}
			case replicaMaria(p):
				if wait, reset := strings.Index(joined, "MASTER_GTID_WAIT"), strings.Index(joined, "RESET SLAVE ALL"); wait < 0 || reset <= wait {
					t.Fatalf("relay logs were not drained before reset: %s", joined)
				}
			default:
				if wait, reset := strings.Index(joined, "WAIT_FOR_EXECUTED_GTID_SET"), strings.Index(joined, "RESET REPLICA ALL"); wait < 0 || reset <= wait {
					t.Fatalf("relay logs were not drained before reset: %s", joined)
				}
			}
			if _, err := r.Call(ctx, call); err != nil {
				t.Fatalf("retry after removing the temporary standby: %v", err)
			}
		})
	}
}

func TestCacheFullSyncCannotWitnessRecovery(t *testing.T) {
	const report = "role:slave\nmaster_host:10.112.5.5\nmaster_link_status:up\nslave_repl_offset:1000\nmaster_replid:cache-stream\nmaster_sync_in_progress:"
	for _, syncInProgress := range []string{"0", "1", ""} {
		r := &ReplicaRuntime{exec: func(_ context.Context, _ string, _ []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
			_, err := io.WriteString(streams.Stdout, report+syncInProgress+"\n")
			return 0, err
		}}
		res := &agentv1.PostgresReplicaResult{}
		p := &spec.PostgresReplica{PrimaryAddress: "10.112.5.5", Port: 6379}
		if err := r.keyValueReplicaStatus(t.Context(), &docker.Container{}, p, res); err != nil {
			t.Fatal(err)
		}
		wantRecovery := syncInProgress == "0"
		if res.GetInRecovery() != wantRecovery || (res.GetCacheReplId() != "") != wantRecovery || (res.GetReceivedLsn() != "") != wantRecovery {
			t.Fatalf("full sync %q: unexpected witness %v", syncInProgress, res)
		}
	}
}
