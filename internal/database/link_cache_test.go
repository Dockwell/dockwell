// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestCacheLinkNeedsOneKnownListener(t *testing.T) {
	for _, tc := range []struct {
		name string
		cmd  []string
		want string
	}{
		{"default", nil, ""},
		{"pinned port", []string{"redis-server", "--requirepass", "password", "--port", "6380", "--cluster-enabled", "no"}, ""},
		{"cluster", []string{"--cluster-enabled", "yes"}, "uses cluster discovery"},
		{"cluster equals", []string{"--cluster-enabled=yes"}, "uses cluster discovery"},
		{"sentinel executable", []string{"redis-sentinel", "/etc/cache.conf"}, "has no confirmed cache topology"},
		{"sentinel mode", []string{"redis-server", "--sentinel"}, "runs Sentinel"},
		{"file without extension", []string{"redis-server", "/etc/redis"}, "has no confirmed cache topology"},
		{"include", []string{"redis-server", "--include", "/etc/extra"}, "has no confirmed cache topology"},
		{"wrapper", []string{"sh", "-c", "exec redis-server --cluster-enabled yes"}, "has no confirmed cache topology"},
		{"only a unix socket", []string{"--port", "0"}, "has no confirmed TCP port"},
		{"indirect port", []string{"--port=${PORT}"}, "has no confirmed TCP port"},
		{"two port flags", []string{"--port", "6379", "--port", "6380"}, "has no confirmed TCP port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const redis = resourcev1.LinkEngine_LINK_ENGINE_REDIS
			app := &resourcev1.Container{Image: "redis:6.2", Command: tc.cmd}
			if got := CacheLinkProblem(redis, app); got != tc.want {
				t.Errorf("cache topology: got %q, want %q", got, tc.want)
			}
		})
	}
	for _, image := range []string{"redis:5.0", "redis:6.0-alpine", "redis:6", "redis:latest"} {
		if RedisLinkVersion(image) {
			t.Errorf("%s doesn't prove Redis 6.2 or newer", image)
		}
	}
	for _, image := range []string{"redis:6.2", "redis:6.2.1-alpine", "redis:7"} {
		if !RedisLinkVersion(image) {
			t.Errorf("%s should support key and channel ACLs", image)
		}
	}
	const valkey = resourcev1.LinkEngine_LINK_ENGINE_VALKEY
	if got := CacheLinkProblem(valkey, &resourcev1.Container{Image: "valkey/valkey:9", Command: []string{"valkey-server", "--port=6380"}}); got != "" {
		t.Errorf("standalone Valkey: %s", got)
	}
}

func TestCachePortChecksUseTheContainerListener(t *testing.T) {
	for _, engine := range []resourcev1.LinkEngine{resourcev1.LinkEngine_LINK_ENGINE_REDIS, resourcev1.LinkEngine_LINK_ENGINE_VALKEY} {
		if !LinkCarriesAcross(engine) || !LinkChecksInEnvironment(engine) {
			t.Fatalf("%s must be checked from its remote reader", engine)
		}
		if got := LinkPorts(engine, nil); len(got) != 1 || got[0] != 6379 {
			t.Errorf("%s default port: %v", engine, got)
		}
		if got := LinkPorts(engine, []string{"--port", "6380"}); len(got) != 1 || got[0] != 6380 {
			t.Errorf("%s configured port: %v", engine, got)
		}
	}
}

func TestRedisLinkVersionUsesAReadingOfTheSameImage(t *testing.T) {
	storetest.Each(t, func(t *testing.T, b store.Backend) {
		db, _ := storetest.Open(t, b)
		ctx := t.Context()
		const service = "svc_cache"
		now := time.Now()
		if err := db.Update(ctx, func(tx *store.Tx) error {
			if RedisLinkVersionAt(ctx, tx, service, "redis:6") {
				t.Fatal("an ambiguous image passed without a reading")
			}
			for _, r := range []store.RedisVersion{
				{Image: "redis:6", Version: "6.2.20", ReadAt: now},
				{Image: "redis:6", Version: "6.0.1", ReadAt: now.Add(-time.Second)},
			} {
				if err := tx.KeepRedisVersion(ctx, service, r); err != nil {
					return err
				}
			}
			if !RedisLinkVersionAt(ctx, tx, service, "redis:6") ||
				RedisLinkVersionAt(ctx, tx, service, "redis:latest") ||
				RedisLinkVersionAt(ctx, tx, service, "redis:6.0") ||
				RedisLinkVersionAt(ctx, tx, "svc_other", "redis:6") {
				t.Fatal("the reading did not stay tied to its service and image")
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	})
}
