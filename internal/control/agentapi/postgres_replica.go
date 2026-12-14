// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"errors"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// PostgresReplicas reports whether the agent manages PostgreSQL replication.
func (s *Session) PostgresReplicas() bool { return s.postgresReplicas }

// DatabaseFailoverLease reports whether the agent supports automatic database
// failover write leases and kernel fencing (ADR 0137).
func (s *Session) DatabaseFailoverLease() bool { return s.databaseFailoverLease }

// DatabaseFailoverSync reports whether the agent supports PostgreSQL
// synchronous failover operations (OPERATION_SET_SYNC and sync reset on
// promotion, deauthorization, and disarm; ADR 0137 Slice 2).
func (s *Session) DatabaseFailoverSync() bool { return s.databaseFailoverSync }

// RetiredDatabaseExport reports support for verified old-primary volume backups.
func (s *Session) RetiredDatabaseExport() bool { return s.retiredDatabaseExport }

// DatabaseFailoverLeaseProblem reports why the agent cannot hold failover leases, if any.
func (s *Session) DatabaseFailoverLeaseProblem() string { return s.databaseFailoverLeaseProblem }

// DatabaseFailoverStates returns the failover generation and fence states the
// agent advertised on Hello (ADR 0137 M1).
func (s *Session) DatabaseFailoverStates() []*agentv1.DatabaseFailoverAgentState {
	return s.databaseFailoverStates
}

// PortPaths says the agent keeps the port paths of links across servers (ADR 0134).
func (s *Session) PortPaths() bool { return s.portPaths }

// SameEnvironmentPortChecks reports support for reader checks on a shared environment network.
func (s *Session) SameEnvironmentPortChecks() bool { return s.sameEnvironmentPortChecks }

// CacheSessionRevocation reports whether the agent ends Redis and Valkey sessions on request.
func (s *Session) CacheSessionRevocation() bool { return s.cacheSessionRevocation }

// KeepsPortPaths says a server's agent, connected now, keeps port paths.
func (a *Agents) KeepsPortPaths(server string) bool {
	s, ok := a.Session(server)
	return ok && s.PortPaths()
}

// DatabaseFailoverEngines reports lease and promotion support beyond PostgreSQL.
func (s *Session) DatabaseFailoverEngines() bool { return s.databaseFailoverEngines }

// DatabaseReplicaEngines reports support for replicas beyond PostgreSQL.
func (s *Session) DatabaseReplicaEngines() bool { return s.databaseReplicaEngines }

// PostgresReplica runs a typed replication operation on the authenticated server.
func (s *Session) PostgresReplica(ctx context.Context, ask *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	if !s.PostgresReplicas() || ask.GetReplica().GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !s.DatabaseReplicaEngines() {
		return nil, ErrOlderAgent
	}
	switch ask.GetOperation() {
	case agentv1.PostgresReplicaCall_OPERATION_ARM_LEASE, agentv1.PostgresReplicaCall_OPERATION_VETO_LEASE:
		if !s.DatabaseFailoverLease() || ask.GetReplica().GetEngine() != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && !s.DatabaseFailoverEngines() {
			return nil, ErrOlderAgent
		}
	case agentv1.PostgresReplicaCall_OPERATION_DISARM_LEASE:
		if !s.DatabaseFailoverLease() {
			return nil, ErrOlderAgent
		}
	case agentv1.PostgresReplicaCall_OPERATION_SET_SYNC:
		if !s.DatabaseFailoverSync() {
			return nil, ErrOlderAgent
		}
	default:
	}
	if ask.GetCacheAcl() != nil && !s.DatabaseFailoverEngines() {
		return nil, ErrOlderAgent
	}
	timeout := 30 * time.Second
	switch ask.GetOperation() {
	case agentv1.PostgresReplicaCall_OPERATION_PREPARE:
		timeout = 5 * time.Minute
	case agentv1.PostgresReplicaCall_OPERATION_SEED:
		timeout = 30 * time.Minute
	case agentv1.PostgresReplicaCall_OPERATION_FENCE, agentv1.PostgresReplicaCall_OPERATION_PROMOTE:
		// Promotion also has to stop the temporary database cleanly after it
		// switches timelines and takes over the managed accounts.
		timeout = 90 * time.Second
	default:
		// The other calls use the ordinary read and mutation deadline.
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_PostgresReplica{PostgresReplica: ask}}, timeout, nil)
	if err != nil {
		return nil, err
	}
	out := r.GetPostgresReplica()
	if out == nil {
		return nil, errors.New("the agent did not answer the PostgreSQL replica operation")
	}
	if out.GetError() != "" {
		if out.GetRelayDrainPending() {
			return nil, resource.ErrReplicaRelayDrainPending
		}
		if out.GetDrainAborted() {
			return nil, errors.Join(errors.New(out.GetError()), resource.ErrPostgresDrainAborted)
		}
		err := errors.New(out.GetError())
		switch reason := out.GetRelayDrainFailure(); reason {
		case resource.ReasonReplicaApplierFailed, resource.ReasonReplicaApplierStalled:
			err = resource.PlainlyBecause(reason, out.GetError(), err)
		default:
		}
		return nil, err
	}
	return out, nil
}
