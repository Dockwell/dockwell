// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"hash/fnv"
	"slices"
	"strconv"
	"strings"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

// ReplicaEngine maps an official database image family to a replica revision.
func ReplicaEngine(kind v1.DatabaseEngine) (spec.ReplicaEngine, bool) {
	switch kind {
	case v1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL:
		return spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED, true
	case v1.DatabaseEngine_DATABASE_ENGINE_MYSQL:
		return spec.ReplicaEngine_REPLICA_ENGINE_MYSQL, true
	case v1.DatabaseEngine_DATABASE_ENGINE_MARIADB:
		return spec.ReplicaEngine_REPLICA_ENGINE_MARIADB, true
	case v1.DatabaseEngine_DATABASE_ENGINE_REDIS:
		return spec.ReplicaEngine_REPLICA_ENGINE_REDIS, true
	case v1.DatabaseEngine_DATABASE_ENGINE_VALKEY:
		return spec.ReplicaEngine_REPLICA_ENGINE_VALKEY, true
	default:
		return 0, false
	}
}

func matchesReplicaEngine(image string, kind spec.ReplicaEngine) bool {
	repo := Repository(image)
	for _, e := range Engines {
		if actual, ok := ReplicaEngine(e.Kind); ok && actual == kind {
			for _, name := range e.Images {
				if name == repo {
					return true
				}
			}
		}
	}
	return false
}

// ReplicaSQL reports whether a replica uses GTID-based SQL replication.
func ReplicaSQL(kind spec.ReplicaEngine) bool {
	return kind == spec.ReplicaEngine_REPLICA_ENGINE_MYSQL || kind == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB
}

func replicaMaria(p *spec.PostgresReplica) bool {
	return p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB
}

// ReplicaServerID gives distinct source and target IDs within the SQL pair.
func ReplicaServerID(key string) uint32 {
	h := fnv.New32a()
	_, _ = h.Write([]byte(key))
	return (h.Sum32() & 0x7fffffff) | 1
}

func sqlStandbyID(p *spec.PostgresReplica) uint32 {
	candidate := ReplicaServerID(p.GetSlot())
	if candidate == p.GetSourceServerId() {
		return candidate ^ (1 << 31)
	}
	return candidate
}

// ReplicaPrimaryCommand applies the persistent replication settings from the
// reviewed plan. The official image's original command and unrelated flags stay.
func ReplicaPrimaryCommand(p *spec.PostgresReplica, cmd []string, promoted bool) []string {
	if !ReplicaSQL(p.GetEngine()) {
		args := withoutReplicaOptions(cmd, map[string]int{"repl-backlog-size": 1})
		if promoted {
			args = withoutReplicaOptions(args, map[string]int{"appendonly": 1, "aclfile": 1, "replicaof": 2, "slaveof": 2})
			args = append(args, "--appendonly", "yes", "--aclfile", replicaACLPath)
		}
		return append(args, "--repl-backlog-size", strconv.FormatInt(p.GetRetention(), 10))
	}
	serverID := p.GetSourceServerId()
	if promoted {
		serverID = sqlStandbyID(p)
	}
	// MySQL already logs to binlog by default. Keep that index so its old
	// files remain eligible for expiry when the first replica enables GTIDs.
	binlog := "binlog"
	if replicaMaria(p) {
		binlog = "dockwell-bin"
	}
	options := []string{
		"--server-id=" + strconv.FormatUint(uint64(serverID), 10),
		"--log-bin=" + binlog,
		"--binlog-format=ROW",
		"--binlog-expire-logs-seconds=" + strconv.FormatInt(p.GetRetention(), 10),
		"--read-only=OFF",
	}
	if replicaMaria(p) {
		limit := p.GetBinlogSizeLimit()
		if limit <= 0 {
			limit = ReplicaBinlogBytes
		}
		options = append(options, "--gtid-strict-mode=ON", "--log-slave-updates=ON", "--slave-connections-needed-for-purge=0",
			"--max-binlog-total-size="+strconv.FormatInt(limit, 10))
	} else {
		options = append(options, "--gtid-mode=ON", "--enforce-gtid-consistency=ON", "--log-replica-updates=ON", "--super-read-only=OFF", "--binlog-expire-logs-auto-purge=ON")
	}
	return append(withoutSQLReplicaOptions(cmd), options...)
}

// HasSQLReplicaSettings reports whether the service starts with GTID replication enabled.
func HasSQLReplicaSettings(cmd []string) bool {
	return strings.EqualFold(FlagValue(cmd, "--gtid-mode"), "ON") || strings.EqualFold(FlagValue(cmd, "--gtid-strict-mode"), "ON")
}

// WithoutSQLReplicaSettings leaves ordinary database options and turns off binary logging.
func WithoutSQLReplicaSettings(cmd []string) []string {
	return append(withoutSQLReplicaOptions(cmd), "--skip-log-bin")
}

func withoutSQLReplicaOptions(cmd []string) []string {
	return withoutReplicaOptions(cmd, map[string]int{
		"server-id": 1, "log-bin": 0, "skip-log-bin": 0, "disable-log-bin": 0,
		"binlog-format": 1, "binlog-expire-logs-seconds": 1, "read-only": 0, "super-read-only": 0,
		"max-binlog-total-size": 1, "slave-connections-needed-for-purge": 1, "binlog-expire-logs-auto-purge": 0,
		"gtid-mode": 1, "gtid-strict-mode": 0, "enforce-gtid-consistency": 0, "log-slave-updates": 0, "log-replica-updates": 0,
	})
}

// AppendOnlyCacheCommand persists append-only mode without changing other options.
func AppendOnlyCacheCommand(cmd []string) []string {
	return append(withoutReplicaOptions(cmd, map[string]int{"appendonly": 1}), "--appendonly", "yes")
}

func withoutReplicaOptions(cmd []string, names map[string]int) []string {
	args := make([]string, 0, len(cmd))
	for i := 0; i < len(cmd); i++ {
		arg := cmd[i]
		option, hasPrefix := strings.CutPrefix(arg, "--")
		name, _, hasValue := strings.Cut(option, "=")
		count, managed := names[strings.ReplaceAll(name, "_", "-")]
		if !hasPrefix || !managed {
			args = append(args, arg)
			continue
		}
		if !hasValue {
			for count > 0 && i+1 < len(cmd) && !strings.HasPrefix(cmd[i+1], "--") {
				i++
				count--
			}
		}
	}
	return slices.Clip(args)
}

func standbyBoot(p *spec.PostgresReplica) (string, []string, []string) {
	port := strconv.FormatUint(uint64(p.GetPort()), 10)
	switch {
	case p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		mount := postgresVolume(int(p.GetMajor()))
		return mount, []string{replicaEntry}, []string{"PGDATA=" + mount + "/dockwell-data", "DOCKWELL_POSTGRES_PORT=" + port}
	case ReplicaSQL(p.GetEngine()):
		cmd := ReplicaPrimaryCommand(p, nil, true)
		bin := "mysqld"
		if replicaMaria(p) {
			bin = "mariadbd"
		}
		cmd = append([]string{sqlReplicaEntry, "sql-replica", bin, "--port=" + port}, cmd...)
		return "/var/lib/mysql", cmd, nil
	default:
		bin := "redis-server"
		if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY {
			bin = "valkey-server"
		}
		return "/data", []string{keyValueReplicaEntry, "cache-replica", bin, "--port=" + port}, nil
	}
}

func (r *ReplicaRuntime) inspectReplicaPrimary(ctx context.Context, scope string, c *docker.Container, p *spec.PostgresReplica) (*agentv1.PostgresReplicaResult, error) {
	if p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_MYSQL {
		version, err := r.sqlReplicaQuery(ctx, c.ID, "SELECT VERSION()")
		if err != nil {
			return nil, err
		}
		if err := checkMySQLReplicaVersion(version); err != nil {
			return nil, err
		}
	}
	result, err := r.nonPostgresPrimaryStatus(ctx, c, p)
	if err != nil {
		return nil, err
	}
	if ReplicaSQL(p.GetEngine()) && !p.GetPromoted() {
		if err := r.checkTransactionalSeed(ctx, c.ID); err != nil {
			return nil, err
		}
	}
	result.Address, err = r.Address(ctx, scope, c)
	if err != nil {
		return nil, err
	}
	result.Container, result.Image = c.ID, c.Config.Image
	target, _, _ := standbyBoot(p)
	for _, m := range c.Mounts {
		if m.Type != "volume" || !m.RW || m.Destination != target {
			continue
		}
		vol, err := r.Client.InspectVolume(ctx, m.Name)
		if err != nil {
			return nil, err
		}
		result.PrimaryVolume, result.PrimaryVolumeCreated = m.Name, vol.CreatedAt
		break
	}
	return result, nil
}

func (r *ReplicaRuntime) nonPostgresPrimaryStatus(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) (*agentv1.PostgresReplicaResult, error) {
	if ReplicaSQL(p.GetEngine()) {
		return r.sqlPrimaryStatus(ctx, c, p)
	}
	return r.keyValuePrimaryStatus(ctx, c, p)
}

func (r *ReplicaRuntime) authorizeReplica(ctx context.Context, c *docker.Container, call *agentv1.PostgresReplicaCall) error {
	if ReplicaSQL(call.GetReplica().GetEngine()) {
		return r.sqlAuthorize(ctx, c, call)
	}
	return r.keyValueAuthorize(ctx, c, call)
}

func (r *ReplicaRuntime) seedReplica(ctx context.Context, c *docker.Container, p *spec.PostgresReplica) error {
	if p.GetSourcePassword() == "" || strings.ContainsAny(p.GetSourcePassword(), "\x00\r\n") {
		return errors.New("the source needs a supported administrator password in its Dockwell secret")
	}
	if ReplicaSQL(p.GetEngine()) {
		return r.sqlSeed(ctx, c, p)
	}
	return r.keyValueSeed(ctx, c, p)
}

func (r *ReplicaRuntime) nonPostgresStatus(ctx context.Context, c *docker.Container, p *spec.PostgresReplica, res *agentv1.PostgresReplicaResult) (*agentv1.PostgresReplicaResult, error) {
	var err error
	if ReplicaSQL(p.GetEngine()) {
		err = r.sqlReplicaStatus(ctx, c, p, res)
	} else {
		err = r.keyValueReplicaStatus(ctx, c, p, res)
	}
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil && c.State.StartedAt.Before(time.Now().Add(-time.Minute)) {
		res.State = "broken"
	}
	return res, nil
}

func replicaVersion(version string) (uint32, error) {
	major, _, _ := strings.Cut(version, ".")
	v, err := strconv.ParseUint(major, 10, 32)
	if err != nil || v == 0 {
		return 0, errors.New("the database did not report its major version")
	}
	return uint32(v), nil
}

func replicaPort(value string) (uint32, error) {
	port, err := strconv.ParseUint(value, 10, 16)
	if err != nil || port == 0 {
		return 0, errors.New("the database did not report its TCP port")
	}
	return uint32(port), nil
}
