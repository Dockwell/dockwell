// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/store"
)

func TestCacheUserRevocationSurvivesAwayPromotion(t *testing.T) {
	f := newReplicaFixture(t, store.SQLite)
	f.FailoverWith(func() string { return "srv_other" }, nil)
	now := time.Unix(1770000000, 0)
	f.failover.monoNow = func() time.Time { return now }
	ctx := t.Context()
	p := fixtureReplica()
	p.Engine, p.Major, p.Port = spec.ReplicaEngine_REPLICA_ENGINE_REDIS, 6, 6379
	p.Image = failoverRedisImage
	p.AutomaticFailover, p.FailoverGeneration, p.FailoverLeaseKey = true, 1, make([]byte, 32)
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", p, p.GetServer())
	const revoked, password = "revoked_app", "test-revoked-password"
	const active, activePassword = "active_app", "test-active-password"
	saveReplicaCacheUser(t, f, replicaEnv, p, revoked, password)
	saveReplicaCacheUser(t, f, replicaEnv, p, active, activePassword)
	var access map[string]string
	auth := func(user, pass string) bool {
		hash := sha256.Sum256([]byte(pass))
		return access[user] == hex.EncodeToString(hash[:])
	}
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		switch call.GetOperation() {
		case agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL, agentv1.PostgresReplicaCall_OPERATION_PROMOTE:
			acl := call.GetCacheAcl()
			if acl == nil {
				t.Fatal("the standby was not sent the committed allowlist")
			}
			access = make(map[string]string)
			for _, entry := range acl.GetUsers() {
				access[entry.GetName()] = entry.GetPasswordHash()
			}
		default:
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	if _, err := f.applyFailoverLease(ctx, replicaEnv, nil, p); err != nil || !auth(revoked, password) {
		t.Fatalf("arming did not load the current cache users: %v", err)
	}
	seeded := access
	revokeReplicaCacheUser(t, f, replicaEnv, revoked)
	f.up[p.GetServer()] = false
	if err := f.cacheReplicaUsersChanged(ctx, replicaEnv, p.GetService()); err != nil {
		t.Fatal(err)
	}
	f.up[p.GetServer()] = true
	f.retryReplicaJobs(ctx)
	if auth(revoked, password) || !auth(active, activePassword) {
		t.Fatal("queued refresh did not remove only the revoked credential")
	}
	access = seeded
	now = now.Add(failoverBarrierDuration)
	f.up[p.GetPrimaryServer()] = false
	next := proto.CloneOf(p)
	next.Promoted, next.PrimaryAway, next.AutomaticFailover, next.FailoverGeneration = true, true, false, 2
	// The promotion commits the user's placement on the new primary before
	// asking the standby to promote.
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", next, p.GetServer())
	f.save(t, string(database.UserKind), replicaEnv, active, "dbu_"+active, &spec.DatabaseUser{
		Service: p.GetService(), Password: active + "_password", Revisions: map[string]int64{database.CacheUserPasswordBinding: 1},
	}, p.GetServer())
	if _, err := f.promoteReplicaFrom(ctx, replicaEnv, p, next); err != nil {
		t.Fatal(err)
	}
	if auth(revoked, password) || !auth(active, activePassword) {
		t.Fatal("promotion reused the seeded credentials")
	}
}
