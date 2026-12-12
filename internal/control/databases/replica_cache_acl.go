// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

type cacheACLLock struct {
	mu    sync.Mutex
	users int
}

func (h *Handler) lockCacheReplicaACL(slot string) func() {
	h.cacheACLMu.Lock()
	if h.cacheACLLocks == nil {
		h.cacheACLLocks = make(map[string]*cacheACLLock)
	}
	lock := h.cacheACLLocks[slot]
	if lock == nil {
		lock = &cacheACLLock{}
		h.cacheACLLocks[slot] = lock
	}
	lock.users++
	h.cacheACLMu.Unlock()
	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		h.cacheACLMu.Lock()
		lock.users--
		if lock.users == 0 {
			delete(h.cacheACLLocks, slot)
		}
		h.cacheACLMu.Unlock()
	}
}

func (h *Handler) cacheReplicaACLNeedsUpgrade(server string) bool {
	if h.failoverAgentCaps != nil {
		_, _, engines, connected := h.failoverAgentCaps(server)
		return connected && !engines
	}
	if h.agents == nil {
		return false
	}
	s, connected := h.agents.Session(server)
	return connected && !s.DatabaseFailoverEngines()
}

func (h *Handler) checkCachePromotionAgent(ctx context.Context, replica *spec.PostgresReplica) error {
	if cacheReplicaEngine(replica.GetEngine()) && h.cacheReplicaACLNeedsUpgrade(replica.GetServer()) {
		name := h.replicaServerName(ctx, replica.GetServer())
		return replicaProblem("failover_agent_outdated", fmt.Sprintf("Update the agent on %s so promotion can apply the current cache users", name))
	}
	return nil
}

type cacheUserValues interface {
	Values(context.Context, string, resource.Ref, proto.Message) (map[string]string, error)
}

// cacheReplicaACL builds a complete allowlist from committed database.user
// revisions. Deleted users are absent. A password is resolved at the user's
// pinned revision and only its Redis password hash goes to the standby.
func (h *Handler) cacheReplicaACL(ctx context.Context, scope string, replica *spec.PostgresReplica) (*agentv1.ReplicaCacheACL, error) {
	acl := &agentv1.ReplicaCacheACL{}
	var rows []store.Resource
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		rows, err = tx.ListResources(ctx, scope, string(database.UserKind))
		return err
	}); err != nil {
		return nil, err
	}
	for _, row := range rows {
		var user spec.DatabaseUser
		if err := proto.Unmarshal(row.Spec, &user); err != nil {
			return nil, err
		}
		if user.GetService() != replica.GetService() || user.GetCacheReplicaSlot() != "" && user.GetCacheReplicaSlot() != replica.GetSlot() {
			continue
		}
		keeper, ok := h.keeper.(cacheUserValues)
		if !ok {
			return nil, errors.New("could not open the managed cache credentials")
		}
		// When promotion has committed, the regular users run on the new
		// primary too. During replication only read links run on the standby.
		server := replica.GetPrimaryServer()
		if replica.GetPromoted() || user.GetCacheReplicaSlot() != "" {
			server = replica.GetServer()
		}
		ref := resource.Ref{Kind: database.UserKind, Scope: scope, Name: row.Name}
		values, err := keeper.Values(ctx, server, ref, &user)
		if err != nil {
			return nil, err
		}
		password := values[database.CacheUserPasswordBinding]
		if password == "" {
			return nil, fmt.Errorf("could not read the password revision for cache user %s", row.Name)
		}
		hash := sha256.Sum256([]byte(password))
		acl.Users = append(acl.Users, &agentv1.ReplicaCacheACL_User{
			Name: row.Name, PasswordHash: hex.EncodeToString(hash[:]), KeyPrefix: user.GetKeyPrefix(),
			Shared: user.GetShared(), ReadOnly: user.GetCacheReadOnly(),
		})
	}
	return acl, nil
}

func (h *Handler) syncCacheReplicaACL(ctx context.Context, scope string, replica *spec.PostgresReplica) error {
	acl, err := h.cacheReplicaACL(ctx, scope, replica)
	if err != nil {
		return err
	}
	_, err = h.replicaCallWithACL(ctx, replica.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, replica, "", acl)
	return err
}

// cacheReplicaUsersChanged runs from the applying user step. The queue stores
// only the standby identity. When it retries, it reads the latest users again.
func (h *Handler) cacheReplicaUsersChanged(ctx context.Context, scope, service string) error {
	replicas, err := h.cacheStandbys(ctx, scope, service)
	if err != nil {
		return err
	}
	for _, replica := range replicas {
		if err := h.refreshCacheReplicaUsers(ctx, scope, replica); err != nil {
			return err
		}
	}
	return nil
}

func (h *Handler) cacheStandbys(ctx context.Context, scope, service string) ([]*spec.PostgresReplica, error) {
	var out []*spec.PostgresReplica
	err := h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListResources(ctx, scope, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		standbys, err := h.decodeCacheStandbys(ctx, tx, rows)
		for _, standby := range standbys {
			if standby.spec.GetService() == service {
				out = append(out, standby.spec)
			}
		}
		return err
	})
	return out, err
}

func (h *Handler) decodeCacheStandbys(ctx context.Context, tx *store.Tx, rows []store.Resource) ([]replicaStoreRow, error) {
	stored := make([]store.StoredSpec, 0, len(rows))
	for _, row := range rows {
		stored = append(stored, store.StoredSpec{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec})
	}
	specs, rejected, err := h.keeper.DecodeEach(ctx, tx, stored)
	if err != nil {
		return nil, err
	}
	var standbys []replicaStoreRow
	for i, decoded := range specs {
		if rejected[i] != nil {
			if h.logger != nil {
				h.logger.WarnContext(ctx, "skipping an unreadable replica during cache user reconciliation", "replica", rows[i].ID, "error", rejected[i])
			}
			continue
		}
		p := decoded.(*spec.PostgresReplica)
		if !p.GetPromoted() && cacheReplicaEngine(p.GetEngine()) {
			standbys = append(standbys, replicaStoreRow{row: rows[i], spec: p})
		}
	}
	return standbys, nil
}

// Reconnects include agent upgrades. Review the current users on each cache
// standby on the server, including edits committed while the agent was outdated.
func (h *Handler) queueCacheACLOnConnect(ctx context.Context, server string) error {
	if !h.replicaOnline(server) || h.cacheReplicaACLNeedsUpgrade(server) {
		return nil
	}
	var standbys []replicaStoreRow
	if err := h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		standbys, err = h.decodeCacheStandbys(ctx, tx, rows)
		return err
	}); err != nil {
		return err
	}
	var errs []error
	for _, standby := range standbys {
		if standby.spec.GetServer() == server {
			errs = append(errs, h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, server, standby.row.Scope, standby.spec))
		}
	}
	return errors.Join(errs...)
}

func (h *Handler) refreshCacheReplicaUsers(ctx context.Context, scope string, replica *spec.PostgresReplica) error {
	if h.cacheReplicaACLNeedsUpgrade(replica.GetServer()) {
		return nil
	}
	defer h.lockCacheReplicaACL(replica.GetSlot())()
	op := agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL
	if err := h.queueReplicaJob(ctx, op, replica.GetServer(), scope, replica); err != nil {
		return err
	}
	key := replicaJobKey(op, replica)
	if err := h.deliverCacheReplicaACL(ctx, key, scope, replica); err != nil {
		h.wakeReplicaJobs()
	}
	return nil
}

// deliverCacheReplicaACL holds the replica's lock so a queued snapshot cannot
// overwrite a newer one. The committed placement can retire while a job waits.
func (h *Handler) deliverCacheReplicaACL(ctx context.Context, key, scope string, replica *spec.PostgresReplica) error {
	standbys, err := h.cacheStandbys(ctx, scope, replica.GetService())
	if err != nil {
		return err
	}
	for _, current := range standbys {
		if current.GetSlot() == replica.GetSlot() && current.GetDatabaseId() == replica.GetDatabaseId() {
			if h.cacheReplicaACLNeedsUpgrade(current.GetServer()) {
				break
			}
			if err := h.syncCacheReplicaACL(ctx, scope, current); err != nil && !errors.Is(err, agentapi.ErrOlderAgent) {
				return err
			}
			break
		}
	}
	return h.db.Update(ctx, func(tx *store.Tx) error { return tx.DeleteSetting(ctx, key) })
}
