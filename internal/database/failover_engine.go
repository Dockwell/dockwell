// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"strings"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
)

// ReplicaCache reports whether a replica uses offset-based cache replication.
func ReplicaCache(engine spec.ReplicaEngine) bool {
	return engine == spec.ReplicaEngine_REPLICA_ENGINE_REDIS || engine == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY
}

type failoverEngine interface {
	checkArm(context.Context, *ReplicaRuntime, *docker.Container, *spec.PostgresReplica, string) error
	lockWrites(context.Context, *ReplicaRuntime, *docker.Container, *FailoverLeaseRecord)
	sample(context.Context, *ReplicaRuntime, *FailoverLeaseRecord) (primaryWALSample, error)
}

func failoverEngineFor(engine spec.ReplicaEngine) failoverEngine {
	switch {
	case engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED:
		return postgresFailover{}
	case ReplicaSQL(engine):
		return sqlFailover{}
	case ReplicaCache(engine):
		return cacheFailover{}
	default:
		return nil
	}
}

type postgresFailover struct{}

func (postgresFailover) checkArm(context.Context, *ReplicaRuntime, *docker.Container, *spec.PostgresReplica, string) error {
	return nil
}

func (postgresFailover) lockWrites(ctx context.Context, r *ReplicaRuntime, c *docker.Container, rec *FailoverLeaseRecord) {
	if rec.FirstUser != "" {
		_, _ = r.psql(ctx, c.ID, rec.FirstUser, `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()`)
	}
}

func (postgresFailover) sample(ctx context.Context, r *ReplicaRuntime, rec *FailoverLeaseRecord) (primaryWALSample, error) {
	return r.primaryFailoverWAL(ctx, rec.Scope, rec)
}

type sqlFailover struct{}

func (sqlFailover) checkArm(context.Context, *ReplicaRuntime, *docker.Container, *spec.PostgresReplica, string) error {
	return nil
}

func (sqlFailover) lockWrites(ctx context.Context, r *ReplicaRuntime, c *docker.Container, rec *FailoverLeaseRecord) {
	query := "SET GLOBAL super_read_only = ON"
	if rec.Engine == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB {
		query = "SET GLOBAL read_only = NO_LOCK_NO_ADMIN"
	}
	_, _ = r.sqlReplicaQuery(ctx, c.ID, query)
}

func (sqlFailover) sample(ctx context.Context, r *ReplicaRuntime, rec *FailoverLeaseRecord) (primaryWALSample, error) {
	query := "SELECT @@global.gtid_executed"
	if rec.Engine == spec.ReplicaEngine_REPLICA_ENGINE_MARIADB {
		query = "SELECT @@global.gtid_binlog_pos"
	}
	pos, err := r.sqlReplicaQuery(ctx, rec.ContainerID, query)
	if err != nil {
		return primaryWALSample{}, err
	}
	return primaryWALSample{primaryGTIDs: &pos}, nil
}

type cacheFailover struct{}

func (cacheFailover) checkArm(ctx context.Context, r *ReplicaRuntime, c *docker.Container, p *spec.PostgresReplica, addr string) error {
	pinned := false
	for _, ep := range c.NetworkSettings.Networks {
		if ep != nil && ep.IPAMConfig != nil && ep.IPAMConfig.IPv4Address == addr && addr == p.GetPrimaryAddress() {
			pinned = true
			break
		}
	}
	if addr == "" || !pinned {
		return errors.New("the cache has no pinned private address. Pin its address before turning on automatic failover")
	}
	out, err := r.keyValueQuery(ctx, c, p.GetPort(), "INFO persistence")
	if err != nil {
		return err
	}
	f := keyValueFields(out)
	if f["aof_enabled"] != "1" || f["aof_last_write_status"] != "ok" {
		return errors.New("append-only persistence is unavailable. Turn on append-only persistence and check storage before turning on automatic failover")
	}
	return nil
}

func (cacheFailover) lockWrites(ctx context.Context, r *ReplicaRuntime, c *docker.Container, rec *FailoverLeaseRecord) {
	_, _ = r.keyValueQuery(ctx, c, rec.ContainerPort, "CLIENT PAUSE 30000 WRITE")
}

func (cacheFailover) sample(ctx context.Context, r *ReplicaRuntime, rec *FailoverLeaseRecord) (primaryWALSample, error) {
	c, err := r.Client.InspectContainer(ctx, rec.ContainerID)
	if err != nil {
		return primaryWALSample{}, err
	}
	out, err := r.keyValueQuery(ctx, c, rec.ContainerPort, "INFO replication")
	if err != nil {
		return primaryWALSample{}, err
	}
	f := keyValueFields(out)
	backlog := nonnegativeReading(f["repl_backlog_size"])
	offset := nonnegativeReading(f["master_repl_offset"])
	if f["role"] != "master" || backlog == nil || *backlog == 0 || offset == nil || f["master_replid"] == "" {
		return primaryWALSample{}, errors.New("the cache did not report its primary replication offset and backlog")
	}
	ack := keyValueACK(f, rec.ReplicaAddress)
	sample := primaryWALSample{cacheBacklog: *backlog, cacheReplID: f["master_replid"], cacheOffset: offset}
	if applied := nonnegativeReading(ack["offset"]); applied != nil && *applied <= *offset {
		sample.cachePendingBytes = new(*offset - *applied)
		sample.cacheAckAge = nonnegativeReading(ack["lag"])
	}
	return sample, nil
}

func (s primaryWALSample) reportEngineSample(req *agentv1.DatabaseLeaseRenew, ageMs int64) {
	req.PrimaryGtids = s.primaryGTIDs
	req.EngineSampleAgeMs = ageMs
	req.CachePendingBytes = s.cachePendingBytes
	req.CacheAckAgeSeconds = s.cacheAckAge
	req.CacheBacklogBytes = s.cacheBacklog
	req.CacheReplId = s.cacheReplID
	req.CachePrimaryOffset = s.cacheOffset
}

func sqlReceivedGTIDs(ctx context.Context, r *ReplicaRuntime, c *docker.Container, p *spec.PostgresReplica, res *agentv1.PostgresReplicaResult) error {
	query := "SELECT @@global.gtid_executed"
	if replicaMaria(p) {
		query = "SELECT @@global.gtid_slave_pos"
	}
	executed, err := r.sqlReplicaQuery(ctx, c.ID, query)
	if err != nil {
		return err
	}
	// Include the seeded and already-applied GTIDs, which can be absent from
	// the receiver's status after a restart or before the first replicated write.
	res.ReceivedGtids = new(strings.TrimSpace(executed) + "|" + res.GetReceivedLsn())
	return nil
}
