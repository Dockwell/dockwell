// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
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

func TestManualCachePromotionKeepsReadOnlyLinks(t *testing.T) {
	for _, tc := range []struct {
		name string
		away bool
	}{
		{name: "connected"},
		{name: "away", away: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReplicaFixture(t, store.SQLite)
			ctx := t.Context()
			p := fixtureReplica()
			p.Engine, p.Major, p.Port, p.Image = spec.ReplicaEngine_REPLICA_ENGINE_REDIS, 6, 6379, failoverRedisImage
			f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", p, p.GetServer())
			const name, password, prefix = "reader", "test-read-link-password", "app:"
			saveReplicaCacheUser(t, f, replicaEnv, p, name, password)
			reader := &spec.DatabaseUser{
				Service: p.GetService(), Password: name + "_password", Revisions: map[string]int64{database.CacheUserPasswordBinding: 1},
				CacheReplicaSlot: p.GetSlot(), CacheReadOnly: true, KeyPrefix: prefix,
			}
			f.save(t, string(database.UserKind), replicaEnv, name, "dbu_"+name, reader, p.GetServer())
			saveReplicaCacheUser(t, f, replicaEnv, p, "revoked", "obsolete")
			revokeReplicaCacheUser(t, f, replicaEnv, "revoked")
			hash := sha256.Sum256([]byte(password))
			want := &agentv1.ReplicaCacheACL{Users: []*agentv1.ReplicaCacheACL_User{{
				Name: name, PasswordHash: hex.EncodeToString(hash[:]), ReadOnly: true, KeyPrefix: prefix,
			}}}
			type op = agentv1.PostgresReplicaCall_Operation
			const (
				refresh = agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL
				promote = agentv1.PostgresReplicaCall_OPERATION_PROMOTE
				fence   = agentv1.PostgresReplicaCall_OPERATION_FENCE
			)
			var ops []op
			f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
				switch call.GetOperation() {
				case refresh, promote:
					if !proto.Equal(call.GetCacheAcl(), want) {
						t.Fatalf("%s did not use the stored read link rules and credential", call.GetOperation())
					}
					fallthrough
				case fence:
					ops = append(ops, call.GetOperation())
				default:
				}
				return &agentv1.PostgresReplicaResult{}, nil
			}
			if err := f.cacheReplicaUsersChanged(ctx, replicaEnv, p.GetService()); err != nil || !slices.Equal(ops, []op{refresh}) {
				t.Fatalf("refresh after a user change: %v, %v", ops, err)
			}
			ops = nil
			f.up[p.GetPrimaryServer()] = !tc.away
			next := proto.CloneOf(p)
			next.Promoted, next.PrimaryAway = true, tc.away
			reader.CacheReplicaSlot = ""
			f.save(t, string(database.UserKind), replicaEnv, name, "dbu_"+name, reader, p.GetServer())
			f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", next, p.GetServer())
			if _, err := f.promoteReplicaFrom(ctx, replicaEnv, p, next); err != nil {
				t.Fatal(err)
			}
			wantOps := []op{refresh, fence, promote}
			if tc.away {
				wantOps = []op{promote}
			}
			if !slices.Equal(ops, wantOps) {
				t.Fatalf("promotion operations: got %v, want %v", ops, wantOps)
			}
		})
	}
}

func TestCacheACLUpgradeDiscardsIncompatibleJobsAndKeepsOtherReplicas(t *testing.T) {
	f := newReplicaFixture(t, store.SQLite)
	ctx := t.Context()
	p := fixtureReplica()
	p.Engine, p.Major, p.Port, p.Image = spec.ReplicaEngine_REPLICA_ENGINE_REDIS, 6, 6379, failoverRedisImage
	f.save(t, string(pgreplica.Kind), replicaEnv, "dbr_1", "dbr_1", p, p.GetServer())
	if err := f.store.Revise(ctx, func(tx *store.RevisionTx) error {
		const change = "chg_unreadable_replica"
		if err := tx.CreateChange(ctx, store.Change{ID: change, Summary: "Unreadable replica", State: store.ChangeApplied, Plan: []byte("{}"), CreatedAt: f.now()}); err != nil {
			return err
		}
		_, err := tx.AddRevision(ctx, store.NewRevision{ID: "dbr_unreadable", Name: "dbr_unreadable", Kind: string(pgreplica.Kind), Scope: replicaEnv, Spec: []byte("unreadable"), Change: change, At: f.now()})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	const refresh = agentv1.PostgresReplicaCall_OPERATION_REFRESH_ACL
	calls := 0
	f.ask = func(_ string, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
		if call.GetOperation() == refresh {
			calls++
		}
		return &agentv1.PostgresReplicaResult{}, nil
	}
	if err := f.cacheReplicaUsersChanged(ctx, replicaEnv, p.GetService()); err != nil || calls != 1 {
		t.Fatalf("the unreadable record blocked the healthy replica's refresh: %v, %d calls", err, calls)
	}
	f.failoverAgentCaps = func(string) (bool, bool, bool, bool) { return true, true, false, true }
	key := replicaJobKey(refresh, p)
	queued := func() bool {
		t.Helper()
		err := f.store.View(ctx, func(tx *store.Tx) error {
			_, err := tx.GetSetting(ctx, key)
			return err
		})
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			t.Fatal(err)
		}
		return err == nil
	}
	if err := f.cacheReplicaUsersChanged(ctx, replicaEnv, p.GetService()); err != nil || queued() || calls != 1 {
		t.Fatalf("queued or sent a refresh to an incompatible standby: %v, %d calls", err, calls)
	}
	if err := f.queueReplicaJob(ctx, refresh, p.GetServer(), replicaEnv, p); err != nil {
		t.Fatal(err)
	}
	f.retryReplicaJobs(ctx)
	if queued() || calls != 1 {
		t.Fatal("job from before the downgrade was not cleared")
	}
	if got := f.replicaStatus(ctx, replicaEnv, p); got.GetState() != "agent_outdated" || got.GetCanPromote() {
		t.Fatalf("standby does not show that it needs an agent update: %v", got)
	}
}
