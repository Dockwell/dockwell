// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"cmp"
	"context"
	"path"
	"slices"
	"strconv"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// LinkCarriesAcross is the set of engines with a private database link (ADR 0134).
func LinkCarriesAcross(engine resourcev1.LinkEngine) bool {
	switch engine {
	case resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL, resourcev1.LinkEngine_LINK_ENGINE_MYSQL,
		resourcev1.LinkEngine_LINK_ENGINE_MARIADB, resourcev1.LinkEngine_LINK_ENGINE_MONGODB,
		resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE, resourcev1.LinkEngine_LINK_ENGINE_REDIS,
		resourcev1.LinkEngine_LINK_ENGINE_VALKEY:
		return true
	default:
		return false
	}
}

// CacheLink reports whether the link uses Redis or Valkey.
func CacheLink(engine resourcev1.LinkEngine) bool {
	return engine == resourcev1.LinkEngine_LINK_ENGINE_REDIS || engine == resourcev1.LinkEngine_LINK_ENGINE_VALKEY
}

// CacheLinkProblem checks what can be proved from the managed service spec. The
// official image's direct command is readable. Config files and scripts can
// start a cluster, Sentinel, or a listener whose port we can't derive.
func CacheLinkProblem(engine resourcev1.LinkEngine, app *resourcev1.Container) (reason string) {
	if !CacheLink(engine) {
		return ""
	}
	e := Recognise(app.GetImage())
	if e == nil || e.Kind != dockwellv1.DatabaseEngine(engine) || app.GetNoEntrypoint() {
		return "has no confirmed cache topology"
	}
	if ep := app.GetEntrypoint(); len(ep) != 0 && (len(ep) != 1 || !slices.Contains(entrypoints, path.Base(ep[0]))) {
		return "has no confirmed cache topology"
	}
	cmd := app.GetCommand()
	if len(cmd) != 0 && slices.Contains(e.Servers, path.Base(cmd[0])) {
		cmd = cmd[1:]
	}
	if len(cmd) != 0 && !strings.HasPrefix(cmd[0], "--") {
		return "has no confirmed cache topology"
	}
	portSet := false
	for i, arg := range cmd {
		flag, value, combined := strings.Cut(arg, "=")
		if !combined && i+1 < len(cmd) {
			value = cmd[i+1]
		}
		switch flag {
		case "--sentinel":
			return "runs Sentinel"
		case "--include":
			return "has no confirmed cache topology"
		case "--cluster-enabled":
			if !strings.EqualFold(value, "no") {
				return "uses cluster discovery"
			}
		case "--port":
			if p, err := strconv.ParseUint(value, 10, 16); err != nil || p == 0 || portSet {
				return "has no confirmed TCP port"
			}
			portSet = true
		}
	}
	return ""
}

// RedisLinkVersion reports whether the image identifies a Redis release with
// both key and channel ACLs. Redis 6 needs an explicit minor version.
func RedisLinkVersion(image string) bool {
	n := versionNumbers(Version(image))
	return len(n) > 0 && (n[0] > 6 || n[0] == 6 && len(n) > 1 && n[1] >= 2)
}

// RedisLinkVersionNeedsReading identifies official Redis tags that can use a
// live version check. An explicit older release can't pass this check.
func RedisLinkVersionNeedsReading(image string) bool {
	if Repository(image) != "redis" {
		return false
	}
	switch Tag(image) {
	case "6", "6-alpine", "latest", "alpine":
		return true
	}
	return false
}

// RedisLinkVersionAt uses the successful INFO reading for this image when the
// tag alone doesn't establish support. Keep the same evidence for picker,
// plan and path derivation, including after a control-plane restart.
func RedisLinkVersionAt(ctx context.Context, readings interface {
	RedisImageVersion(ctx context.Context, service, image string) string
}, service, image string,
) bool {
	if RedisLinkVersion(image) {
		return true
	}
	if service == "" || !RedisLinkVersionNeedsReading(image) {
		return false
	}
	n := versionNumbers(readings.RedisImageVersion(ctx, service, image))
	return len(n) >= 2 && (n[0] > 6 || n[0] == 6 && n[1] >= 2)
}

// CacheStandaloneLink is the fix for a cache that can't be reached at one address.
const CacheStandaloneLink = "Choose a standalone Redis or Valkey with an explicit server command and port, or keep the app beside the cache"

// CacheKeyPrefixLink is the fix for an app that can't keep to its own keys.
const CacheKeyPrefixLink = "Choose an app that sets a key prefix, or run the app beside the cache"

// CacheDiscoveryURL reports a connection template that asks its client to
// discover other cache servers, whose addresses aren't carried by one link.
func CacheDiscoveryURL(text string) bool {
	scheme, _, ok := strings.Cut(strings.ToLower(strings.TrimSpace(text)), "://")
	return ok && (strings.Contains(scheme, "sentinel") || strings.Contains(scheme, "cluster"))
}

// LinkChecksInEnvironment reports whether a link needs a reader-side check when
// it crosses servers on the environment's own network.
func LinkChecksInEnvironment(engine resourcev1.LinkEngine) bool {
	return engine != resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL && LinkCarriesAcross(engine)
}

// LinkPorts returns the ports a link uses in the database container, HTTP first
// for ClickHouse. The three engine enums share their numbers.
func LinkPorts(engine resourcev1.LinkEngine, cmd []string) []uint32 {
	e := Of(dockwellv1.DatabaseEngine(engine))
	if e == nil {
		return nil
	}
	port := cmp.Or(PortOf(e, cmd), e.Port)
	if !e.ClickHouse() {
		return []uint32{port}
	}
	http := clickHousePort(cmd, "--http_port", ClickHouseHTTPPort)
	if http == port {
		return []uint32{http}
	}
	return []uint32{http, port}
}

// LinkPathKeys gives each port its own path on agents that keep the original
// one-port policy. The primary port keeps the original link key.
func LinkPathKeys(key string, ports []uint32) []string {
	keys := make([]string, len(ports))
	for i, port := range ports {
		keys[i] = key
		if i > 0 {
			keys[i] += ":" + strconv.FormatUint(uint64(port), 10)
		}
	}
	return keys
}

// MongoStandaloneCommand reports whether the official image starts a MongoDB
// we can reach at one address. A router answers at its own address. A mongod
// config file can enable discovery even without a replica-set flag.
func MongoStandaloneCommand(cmd []string) bool {
	if MongoRouterCommand(cmd) {
		return true
	}
	return !slices.ContainsFunc(cmd, func(arg string) bool {
		flag, _, _ := strings.Cut(arg, "=")
		switch flag {
		case "--replSet", "--configsvr", "--shardsvr", "--config", "-f":
			return true
		default:
			return strings.HasPrefix(flag, "-f") && !strings.HasPrefix(flag, "--")
		}
	})
}

// MongoRouterCommand reports a command that explicitly runs a MongoDB router.
func MongoRouterCommand(cmd []string) bool { return len(cmd) > 0 && path.Base(cmd[0]) == "mongos" }

// MongoDirectCommand reports a command whose topology flags can be read without
// interpreting a script or a custom entrypoint.
func MongoDirectCommand(app *resourcev1.Container) bool {
	if app == nil || app.GetNoEntrypoint() {
		return false
	}
	if ep := app.GetEntrypoint(); len(ep) != 0 && (len(ep) != 1 || !slices.Contains(entrypoints, path.Base(ep[0]))) {
		return false
	}
	cmd := app.GetCommand()
	return len(cmd) == 0 || strings.HasPrefix(cmd[0], "-") || path.Base(cmd[0]) == "mongod" || MongoRouterCommand(cmd)
}

// MongoStandaloneLink gives a fix for a topology a single private name cannot reach.
const MongoStandaloneLink = "Choose a standalone MongoDB or a MongoDB router for a link across servers"
