// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
)

func postgresRetentionNote(ref resource.Ref, primary string, source *agentv1.PostgresReplicaResult) revision.Note {
	limit := source.GetWalLimitMib()
	current := source.GetCurrentRetention()
	names := []string{primary, strconv.FormatInt(current, 10), strconv.FormatUint(uint64(limit), 10)}
	switch {
	case current > int64(limit):
		return revision.Note{Reason: "postgres_replica_wal_limit_lowered", Ref: ref, Names: names, Message: fmt.Sprintf("Lowers slot retention on %s from %d to %d MiB for every standby", primary, current, limit)}
	case current == -1:
		return revision.Note{Reason: "postgres_replica_wal_limit_lowered", Ref: ref, Names: names, Message: fmt.Sprintf("Lowers slot retention on %s from unlimited to %d MiB for every standby", primary, limit)}
	default:
		return revision.Note{Reason: "postgres_replica_wal_limit", Ref: ref, Names: names, Message: fmt.Sprintf("Cap slot retention on the primary's WAL disk at %d MiB at checkpoints. If the slot loses required WAL, remove the replica and seed it again", limit)}
	}
}

func cacheReplicaEngine(engine spec.ReplicaEngine) bool {
	return engine == spec.ReplicaEngine_REPLICA_ENGINE_REDIS || engine == spec.ReplicaEngine_REPLICA_ENGINE_VALKEY
}

func (h *Handler) planPrimaryReplicaSettings(ctx context.Context, p *placed, command []string, summary, detail string) (*v1.Change, error) {
	planner, ok := h.changes.(replicaPlanner)
	if !ok || h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan database replication settings")
	}
	app := proto.CloneOf(p.spec)
	app.Revisions = nil
	app.GetApp().Command = command
	return planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{
			Summary: summary, Actor: by.Actor, Via: by.Via,
			Edits:   []revision.Edit{{Ref: p.ref, Spec: app, Base: p.revision, Servers: []string{p.servers[0].ID}}},
			Notes:   []revision.Note{{Reason: "database_replica_settings", Ref: p.ref, Message: detail}},
			Records: h.recordReplicaPlan(by, p.ref, summary),
		})
	})
}

func (h *Handler) cachePersistence(ctx context.Context, p *placed, engine spec.ReplicaEngine) *bool {
	if len(p.servers) != 1 || !h.replicaSupported(p.servers[0].ID, engine) {
		return nil
	}
	wait, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	status, err := h.replicaCall(wait, p.servers[0].ID, p.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS,
		&spec.PostgresReplica{Service: p.ref.Name, Engine: engine}, "")
	if err != nil {
		return nil
	}
	return status.CacheAppendonly
}

func replicaDuration(seconds int64) string {
	units := []struct {
		count int64
		name  string
	}{
		{86400, "day"}, {3600, "hour"}, {60, "minute"},
	}
	if seconds == 86400 {
		return "24 hours"
	}
	for _, u := range units {
		if seconds >= u.count && seconds%u.count == 0 {
			if seconds == u.count {
				return "1 " + u.name
			}
			return fmt.Sprintf("%d %ss", seconds/u.count, u.name)
		}
	}
	return strconv.FormatInt(seconds, 10) + " s"
}

func replicaSize(size int64) string {
	for _, unit := range []struct {
		bytes int64
		name  string
	}{{1 << 30, "GiB"}, {1 << 20, "MiB"}, {1 << 10, "KiB"}} {
		if size >= unit.bytes {
			return fmt.Sprintf("%g %s", float64(size)/float64(unit.bytes), unit.name)
		}
	}
	return strconv.FormatInt(size, 10) + " B"
}
