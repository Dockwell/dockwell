// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"cmp"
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
		resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE:
		return true
	default:
		return false
	}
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
