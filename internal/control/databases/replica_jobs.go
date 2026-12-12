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
	Operation        agentv1.PostgresReplicaCall_Operation
	Server           string
	ServerName       string
	Scope            string
	Replica          *spec.PostgresReplica
	ThenDisarmServer string
}

type replicaFenceOutcome struct {
	State      string
	ServerName string
}

func recordReplicaFence(ctx context.Context, tx *store.Tx, p *spec.PostgresReplica, outcome replicaFenceOutcome) error {
	key := replicaFenceKey(p)
	if err := tx.PutSetting(ctx, key, []byte(outcome.State)); err != nil {
		return err
	}
	if outcome.ServerName == "" {
		return nil
	}
	return tx.PutSetting(ctx, key+".server-name", []byte(outcome.ServerName))
}

func replicaFenceKey(p *spec.PostgresReplica) string {
	return "postgres.replica.fenced." + p.GetDatabaseId() + "." + p.GetSlot()
}

func replicaJobKey(op agentv1.PostgresReplicaCall_Operation, p *spec.PostgresReplica) string {
	return fmt.Sprintf("postgres.replica.job.%d.%s", op, p.GetSlot())
}

func disarmReplicaJobKey(server string, p *spec.PostgresReplica) string {
	return fmt.Sprintf("postgres.replica.job.%d.%s.%s", agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, p.GetSlot(), server)
}

func (h *Handler) fenceRecorded(ctx context.Context, p *spec.PostgresReplica) bool {
	return h.fenceReceipt(ctx, p) != ""
}

func (h *Handler) fenceReceipt(ctx context.Context, p *spec.PostgresReplica) string {
	return h.fenceOutcome(ctx, p).State
}

func (h *Handler) fenceOutcome(ctx context.Context, p *spec.PostgresReplica) replicaFenceOutcome {
	var outcome replicaFenceOutcome
	_ = h.db.View(ctx, func(tx *store.Tx) error {
		key := replicaFenceKey(p)
		value, err := tx.GetSetting(ctx, key)
		if err != nil {
			return err
		}
		outcome.State = string(value)
		name, err := tx.GetSetting(ctx, key+".server-name")
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		outcome.ServerName = string(name)
		if outcome.State == "revoked" {
			// Older receipts used revoked for both cases.
			if current, err := retiredReplicaServer(ctx, tx, p.GetPrimaryServer()); err == nil && current != "" {
				outcome.State = current
			}
		}
		return nil
	})
	return outcome
}

func retiredReplicaServer(ctx context.Context, tx *store.Tx, serverID string) (string, error) {
	server, err := tx.GetServer(ctx, serverID)
	if errors.Is(err, store.ErrNotFound) {
		return "removed", nil
	}
	if err != nil || server.RevokedAt == nil {
		return "", err
	}
	// Normal removal records the change that took the server out. Revoking a
	// credential directly has no change, and a compromised removal is a revoke.
	_, err = tx.GetSetting(ctx, store.SettingCompromised(serverID))
	if err == nil {
		return "revoked", nil
	}
	if !errors.Is(err, store.ErrNotFound) {
		return "", err
	}
	event, found, err := tx.LatestEvent(ctx, "server.revoke", serverID, serverID)
	if err != nil {
		return "", err
	}
	if found && event.Detail != "" {
		return "removed", nil
	}
	return "revoked", nil
}

func (h *Handler) queueReplicaJob(ctx context.Context, op agentv1.PostgresReplicaCall_Operation, server, scope string, p *spec.PostgresReplica) error {
	return h.queueReplicaJobWithFollowup(ctx, op, server, scope, p, "")
}

func (h *Handler) queueReplicaJobWithFollowup(ctx context.Context, op agentv1.PostgresReplicaCall_Operation, server, scope string, p *spec.PostgresReplica, thenDisarmServer string) error {
	// Only what the cleanup needs. Passwords and accounts stay in sealed revisions.
	ask := &spec.PostgresReplica{
		DatabaseId: p.GetDatabaseId(), Service: p.GetService(), Slot: p.GetSlot(),
		Server: p.GetServer(), PrimaryServer: p.GetPrimaryServer(),
		PrimaryAddress: p.GetPrimaryAddress(), ReplicaAddress: p.GetReplicaAddress(), Port: p.GetPort(),
		PrimaryContainer: p.GetPrimaryContainer(), PrimaryVolume: p.GetPrimaryVolume(),
		FirstUser: p.GetFirstUser(), PrimaryAway: p.GetPrimaryAway(), Engine: p.GetEngine(),
		PrimaryVolumeCreated: p.GetPrimaryVolumeCreated(),
		FailoverGeneration:   p.GetFailoverGeneration(),
	}
	key := replicaJobKey(op, p)
	if op == agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE {
		key = disarmReplicaJobKey(server, p)
	}
	return h.db.Update(ctx, func(tx *store.Tx) error {
		job := replicaJob{Operation: op, Server: server, Scope: scope, Replica: ask, ThenDisarmServer: thenDisarmServer}
		if op == agentv1.PostgresReplicaCall_OPERATION_FENCE {
			_, err := tx.GetSetting(ctx, replicaFenceKey(p))
			if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if _, err := tx.GetSetting(ctx, key); !errors.Is(err, store.ErrNotFound) {
				return err
			}
			old, err := tx.GetServer(ctx, server)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			job.ServerName = old.Name
		}
		payload, err := json.Marshal(job)
		if err != nil {
			return err
		}
		return tx.PutSetting(ctx, key, payload)
	})
}

// On the first run, the old primary may reconnect between commit and promotion.
// Fence it before making the standby writable if its agent can answer. A fence
// already queued by an interrupted run belongs to the worker.
func (h *Handler) tryReturningPrimaryFence(ctx context.Context, scope string, p *spec.PostgresReplica) bool {
	server := p.GetPrimaryServer()
	if !h.replicaOnline(server) {
		return false
	}
	ready := false
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		s, err := tx.GetServer(ctx, server)
		if err != nil || s.RevokedAt != nil {
			return err
		}
		_, err = tx.GetSetting(ctx, replicaJobKey(agentv1.PostgresReplicaCall_OPERATION_FENCE, p))
		if errors.Is(err, store.ErrNotFound) {
			ready = true
			return nil
		}
		return err
	}); err != nil || !ready {
		return false
	}
	_, err := h.replicaCall(ctx, server, scope, agentv1.PostgresReplicaCall_OPERATION_FENCE, p, "")
	return err == nil
}

func (h *Handler) completeReplicaJob(ctx context.Context, key string, job replicaJob) error {
	if job.Operation == agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL {
		defer h.lockCacheReplicaACL(job.Replica.GetSlot())()
		return h.deliverCacheReplicaACL(ctx, key, job.Scope, job.Replica)
	}
	if job.Operation == agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE {
		if err := h.failoverLeaseCall(ctx, job.Server, job.Scope, job.Operation, job.Replica, "", job.Replica.GetFailoverGeneration(), nil, ""); err != nil {
			return err
		}
		if job.ThenDisarmServer != "" {
			if err := h.disarmFollowupStandby(ctx, job); err != nil {
				return err
			}
		}
		if err := h.db.Update(ctx, func(tx *store.Tx) error { return tx.DeleteSetting(ctx, key) }); err != nil {
			return err
		}
		h.wakeFailoverMesh()
		return nil
	}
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
			if err := recordReplicaFence(ctx, tx, job.Replica, replicaFenceOutcome{State: "fenced", ServerName: job.ServerName}); err != nil {
				return err
			}
		}
		return tx.DeleteSetting(ctx, key)
	})
}

func (h *Handler) disarmFollowupStandby(ctx context.Context, job replicaJob) error {
	if job.ThenDisarmServer == "" {
		return nil
	}
	if h.replicaOnline(job.ThenDisarmServer) {
		return h.failoverLeaseCall(ctx, job.ThenDisarmServer, job.Scope, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, job.Replica, "", job.Replica.GetFailoverGeneration(), nil, "")
	}
	return h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE, job.ThenDisarmServer, job.Scope, job.Replica)
}

func (h *Handler) wakeReplicaJobs() {
	select {
	case h.replicaJobWake <- struct{}{}:
	default:
	}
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
		case <-h.replicaJobWake:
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
			retired, err := h.retireRevokedReplicaJob(limited, key, job)
			if err != nil || retired || !h.replicaOnline(job.Server) {
				return err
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

func (h *Handler) retireRevokedReplicaJob(ctx context.Context, key string, job replicaJob) (bool, error) {
	var receipt string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		receipt, err = retiredReplicaServer(ctx, tx, job.Server)
		return err
	})
	if err != nil || receipt == "" {
		return false, err
	}
	if job.Operation == agentv1.PostgresReplicaCall_OPERATION_DEAUTHORIZE {
		if _, err := h.cleanReplicaVolume(ctx, job.Scope, job.Replica); err != nil {
			return false, err
		}
	}
	if job.Operation == agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE && job.ThenDisarmServer != "" {
		if err := h.disarmFollowupStandby(ctx, job); err != nil {
			return false, err
		}
	}
	err = h.db.Update(ctx, func(tx *store.Tx) error {
		if job.Operation == agentv1.PostgresReplicaCall_OPERATION_FENCE {
			if err := recordReplicaFence(ctx, tx, job.Replica, replicaFenceOutcome{State: receipt, ServerName: job.ServerName}); err != nil {
				return err
			}
		}
		return tx.DeleteSetting(ctx, key)
	})
	if err == nil && job.Operation == agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE {
		h.wakeFailoverMesh()
	}
	if err == nil && job.Operation == agentv1.PostgresReplicaCall_OPERATION_FENCE && h.replicaEngine != nil {
		return true, h.replicaEngine.Resume(ctx)
	}
	return true, err
}
