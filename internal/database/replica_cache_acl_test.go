// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

func TestCacheACLRequiresPasswordForDefaultUser(t *testing.T) {
	admin := "user default on nopass #" + strings.Repeat("a", 64) + " ~* +@all"
	if _, _, err := replicaCacheACLFile(admin, &agentv1.ReplicaCacheACL{}, redisServer{}); err == nil {
		t.Fatal("accepted a default user marked nopass")
	}
}

func TestReconciledCacheACLRemovesObsoleteLocalRecords(t *testing.T) {
	const scope, slot = "env_test", "dw_rep_test"
	d := &UserDriver{Dir: t.TempDir()}
	p := &spec.PostgresReplica{Service: "cache", Slot: slot}
	old := given{Env: scope, Service: p.GetService(), CacheReplicaSlot: slot, CacheReadOnly: true}
	keep, revoked, other := old, old, old
	keep.User, keep.Line = "reader", "old reader line"
	revoked.User = "revoked"
	other.User, other.CacheReplicaSlot = "other", "dw_rep_other"
	if err := d.writeUserRecords(map[string]given{"reader": keep, "revoked": revoked, "other": other}); err != nil {
		t.Fatal(err)
	}
	users := map[string]given{"reader": {Hash: "rotated", KeyPrefix: "app:", CacheReadOnly: true}}
	if err := d.reconcileCachedACLRecords(scope, p, users); err != nil {
		t.Fatal(err)
	}
	got, err := d.records()
	if err != nil || len(got) != 2 || got["reader"].Line != keep.Line || got["other"].User != other.User {
		t.Fatalf("unexpected records before loading ACL: %v, %v", got, err)
	}
	user := users["reader"]
	user.Line = "user reader on #rotated ~app:*"
	users["reader"] = user
	if err := d.reconcileCachedACLRecords(scope, p, users); err != nil {
		t.Fatal(err)
	}
	got, err = d.records()
	if err != nil || got["reader"].Line != user.Line || got["reader"].Hash != user.Hash || got["reader"].KeyPrefix != user.KeyPrefix || !got["reader"].CacheReadOnly {
		t.Fatalf("the keeper did not record the loaded read link: %v, %v", got, err)
	}
}

func TestCacheACLConfirmationKeepsRotatedReadLink(t *testing.T) {
	for _, name := range []string{"confirmed", "read failed"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			const scope, slot, key = "env_test", "dw_rep_test", "reader"
			const image = "redis:8.2"
			oldHash, newHash := strings.Repeat("a", 64), strings.Repeat("b", 64)
			oldRules := "on #" + oldHash + " ~app:* +@read"
			newRules := "on sanitize-payload #" + newHash + " ~app:* +@read"
			cache := &fakeRedis{users: map[string]string{key: oldRules}, aclfile: replicaACLPath}
			engine := dockertest.New(t)
			engine.AddLocalImage(image, dockertest.Image{Exec: cache.exec})
			client := engine.Client()
			t.Cleanup(client.Close)
			p := &spec.PostgresReplica{
				Service: "cache", Slot: slot, DatabaseId: "svc_cache", Port: 6379,
				Engine: spec.ReplicaEngine_REPLICA_ENGINE_REDIS, Image: image,
			}
			cid, err := client.CreateContainer(ctx, slot, &docker.CreateRequest{Config: docker.Config{
				Image: image, Labels: map[string]string{replicaLabel: scope + "/" + p.GetDatabaseId()},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := client.StartContainer(ctx, cid); err != nil {
				t.Fatal(err)
			}
			c, err := client.InspectContainer(ctx, cid)
			if err != nil {
				t.Fatal(err)
			}
			d := &UserDriver{Dir: t.TempDir(), Client: client}
			if err := d.writeUserRecords(map[string]given{key: {
				Env: scope, Service: p.GetService(), User: key, CacheReplicaSlot: slot, CacheReadOnly: true,
				KeyPrefix: "app:", Hash: oldHash, Redis: oldRules, Line: "user reader " + oldRules,
			}}); err != nil {
				t.Fatal(err)
			}
			loaded := false
			r := &ReplicaRuntime{Users: d, exec: func(_ context.Context, _ string, args []string, _ docker.ExecOptions, streams docker.Streams) (int, error) {
				if slices.Contains(args, "reviewed-replica-acl") {
					input, err := io.ReadAll(streams.Stdin)
					if err != nil || !strings.Contains(string(input), "#"+newHash) {
						t.Fatalf("ACL LOAD did not receive the rotated credential: %v", err)
					}
					loaded = true
					cache.mu.Lock()
					cache.users[key] = newRules
					cache.mu.Unlock()
					_, err = io.WriteString(streams.Stdout, "OK\n")
					return 0, err
				}
				if loaded && name == "read failed" {
					return 1, errors.New("ACL LIST confirmation unavailable")
				}
				return cache.exec(dockertest.Exec{Stdin: strings.NewReader("ACL LIST\n"), Stdout: streams.Stdout}), nil
			}}
			acl := &agentv1.ReplicaCacheACL{Users: []*agentv1.ReplicaCacheACL_User{{
				Name: key, PasswordHash: newHash, KeyPrefix: "app:", ReadOnly: true,
			}}}
			err = r.reconcileReplicaCacheACL(ctx, scope, c, p, acl)
			if name == "read failed" {
				if err == nil || !loaded {
					t.Fatalf("expected an error after ACL LOAD, got %v", err)
				}
				if err := d.putRedisUserBack(ctx, c, Recognise(image), key, redisServer{Subcommands: true}, "user reader "+newRules); err != nil {
					t.Fatal(err)
				}
				cache.mu.Lock()
				defer cache.mu.Unlock()
				if !strings.Contains(cache.users[key], "#"+newHash) || strings.Contains(strings.Join(cache.said, "\n"), "ACL SETUSER reader reset on #"+oldHash) {
					t.Fatal("the keeper restored a revoked read link credential")
				}
				return
			}
			all, readErr := d.records()
			if err != nil || readErr != nil || all[key].Line != "user reader "+newRules {
				t.Fatalf("the keeper did not record the confirmed ACL line: %v, %v, %q", err, readErr, all[key].Line)
			}
		})
	}
}
