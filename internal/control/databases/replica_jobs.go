// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"golang.org/x/sync/errgroup"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/store"
)

type replicaJob struct {
	Operation agentv1.PostgresReplicaCall_Operation
	Server    string
	Scope     string
	Replica   *spec.PostgresReplica
}

func replicaFenceKey(p *spec.PostgresReplica) string {
	return "postgres.replica.fenced." + p.GetDatabaseId() + "." + p.GetSlot()
}

func (h *Handler) fenceRecorded(ctx context.Context, p *spec.PostgresReplica) bool {
	return h.fenceReceipt(ctx, p) != ""
}

func (h *Handler) fenceReceipt(ctx context.Context, p *spec.PostgresReplica) string {
	var receipt string
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		value, err := tx.GetSetting(ctx, replicaFenceKey(p))
		receipt = string(value)
		return err
	})
	return receipt
}

func (h *Handler) queueReplicaJob(ctx context.Context, op agentv1.PostgresReplicaCall_Operation, server, scope string, p *spec.PostgresReplica) error {
	// Only what the cleanup needs. Passwords and accounts stay in sealed revisions.
	ask := &spec.PostgresReplica{
		DatabaseId: p.GetDatabaseId(), Service: p.GetService(), Slot: p.GetSlot(),
		Server:           p.GetServer(),
		PrimaryContainer: p.GetPrimaryContainer(), PrimaryVolume: p.GetPrimaryVolume(),
		FirstUser: p.GetFirstUser(), PrimaryAway: p.GetPrimaryAway(), Engine: p.GetEngine(), PrimaryVolumeCreated: p.GetPrimaryVolumeCreated(),
	}
	key := fmt.Sprintf("postgres.replica.job.%d.%s", op, p.GetSlot())
	payload, err := json.Marshal(replicaJob{Operation: op, Server: server, Scope: scope, Replica: ask})
	if err != nil {
		return err
	}
	return h.db.Update(ctx, func(tx *store.Tx) error { return tx.PutSetting(ctx, key, payload) })
}

func (h *Handler) completeReplicaJob(ctx context.Context, key string, job replicaJob) error {
	if _, err := h.replicaCall(ctx, job.Server, job.Scope, job.Operation, job.Replica, ""); err != nil {
		return err
	}
	if job.Operation == agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE {
		if _, err := h.cleanReplicaVolume(ctx, job.Scope, job.Replica); err != nil {
			return err
		}
	}
	return h.db.Update(ctx, func(tx *store.Tx) error {
		if job.Operation == agentv1.PostgresReplicaCall_OPERATION_FENCE {
			if err := tx.PutSetting(ctx, replicaFenceKey(job.Replica), []byte("fenced")); err != nil {
				return err
			}
		}
		return tx.DeleteSetting(ctx, key)
	})
}

// RunReplicaJobs retries pending fences and cleanup for as long as the control plane runs.
func (h *Handler) RunReplicaJobs(ctx context.Context) {
	tick := time.NewTicker(10 * time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		h.retryReplicaJobs(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (h *Handler) retryReplicaJobs(ctx context.Context) {
	var jobs map[string][]byte
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		jobs, err = tx.PostgresReplicaJobs(ctx)
		return err
	}); err != nil {
		h.logger.WarnContext(ctx, "could not read pending database replica operations", "error", err)
		return
	}
	var work errgroup.Group
	work.SetLimit(8)
	for key, payload := range jobs {
		work.Go(func() error {
			var job replicaJob
			if err := json.Unmarshal(payload, &job); err != nil {
				return err
			}
			limited, cancel := context.WithTimeout(ctx, 90*time.Second)
			defer cancel()
			if !h.replicaOnline(job.Server) {
				return h.retireRevokedReplicaJob(limited, key, job)
			}
			if err := h.completeReplicaJob(limited, key, job); err != nil {
				return err
			}
			if job.Operation == agentv1.PostgresReplicaCall_OPERATION_FENCE && h.replicaEngine != nil {
				return h.replicaEngine.Resume(limited)
			}
			return nil
		})
	}
	if err := work.Wait(); err != nil && ctx.Err() == nil {
		h.logger.WarnContext(ctx, "database replica operation will retry", "error", err)
	}
}

func (h *Handler) retireRevokedReplicaJob(ctx context.Context, key string, job replicaJob) error {
	obsolete := false
	err := h.db.View(ctx, func(tx *store.Tx) error {
		server, err := tx.GetServer(ctx, job.Server)
		obsolete = errors.Is(err, store.ErrNotFound) || err == nil && server.RevokedAt != nil
		if obsolete {
			return nil
		}
		return err
	})
	if err != nil || !obsolete {
		return err
	}
	if job.Operation == agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE {
		if _, err := h.cleanReplicaVolume(ctx, job.Scope, job.Replica); err != nil {
			return err
		}
	}
	err = h.db.Update(ctx, func(tx *store.Tx) error {
		if job.Operation == agentv1.PostgresReplicaCall_OPERATION_FENCE {
			if err := tx.PutSetting(ctx, replicaFenceKey(job.Replica), []byte("revoked")); err != nil {
				return err
			}
		}
		return tx.DeleteSetting(ctx, key)
	})
	if err == nil && job.Operation == agentv1.PostgresReplicaCall_OPERATION_FENCE && h.replicaEngine != nil {
		return h.replicaEngine.Resume(ctx)
	}
	return err
}
