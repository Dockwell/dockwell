// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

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
		for _, row := range rows {
			specs, rejected, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(row.ID, row.Kind, row.Revision), Spec: row.Spec}})
			if err != nil {
				return err
			}
			if rejected[0] != nil {
				return rejected[0]
			}
			p := specs[0].(*spec.PostgresReplica)
			if p.GetService() == service && !p.GetPromoted() && cacheReplicaEngine(p.GetEngine()) {
				out = append(out, p)
			}
		}
		return nil
	})
	return out, err
}

func (h *Handler) refreshCacheReplicaUsers(ctx context.Context, scope string, replica *spec.PostgresReplica) error {
	h.cacheACLMu.Lock()
	defer h.cacheACLMu.Unlock()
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

// deliverCacheReplicaACL runs under cacheACLMu so a queued snapshot cannot
// overwrite a newer one. The committed placement can retire while a job waits.
func (h *Handler) deliverCacheReplicaACL(ctx context.Context, key, scope string, replica *spec.PostgresReplica) error {
	standbys, err := h.cacheStandbys(ctx, scope, replica.GetService())
	if err != nil {
		return err
	}
	for _, current := range standbys {
		if current.GetSlot() == replica.GetSlot() && current.GetDatabaseId() == replica.GetDatabaseId() {
			if err := h.syncCacheReplicaACL(ctx, scope, current); err != nil {
				return err
			}
			break
		}
	}
	return h.db.Update(ctx, func(tx *store.Tx) error { return tx.DeleteSetting(ctx, key) })
}
