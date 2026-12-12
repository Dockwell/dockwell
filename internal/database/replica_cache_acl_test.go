// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"strings"
	"testing"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestCacheACLRequiresPasswordForDefaultUser(t *testing.T) {
	admin := "user default on nopass #" + strings.Repeat("a", 64) + " ~* +@all"
	if _, _, err := replicaCacheACLFile(admin, &agentv1.ReplicaCacheACL{}, redisServer{}); err == nil {
		t.Fatal("accepted a default user marked nopass")
	}
}

func TestReconciledCacheACLRemovesObsoleteLocalRecords(t *testing.T) {
	const scope, slot = "env_test", "dw_rep_test"
	d := &UserDriver{Dir: t.TempDir()}
	p := &spec.PostgresReplica{Service: "cache", Slot: slot}
	old := given{Env: scope, Service: p.GetService(), CacheReplicaSlot: slot, CacheReadOnly: true}
	keep, revoked, other := old, old, old
	keep.User, keep.Line = "reader", "old reader line"
	revoked.User = "revoked"
	other.User, other.CacheReplicaSlot = "other", "dw_rep_other"
	if err := d.writeUserRecords(map[string]given{"reader": keep, "revoked": revoked, "other": other}); err != nil {
		t.Fatal(err)
	}
	users := map[string]given{"reader": {Hash: "rotated", KeyPrefix: "app:", CacheReadOnly: true}}
	if err := d.reconcileCachedACLRecords(scope, p, users); err != nil {
		t.Fatal(err)
	}
	got, err := d.records()
	if err != nil || len(got) != 2 || got["reader"].Line != keep.Line || got["other"].User != other.User {
		t.Fatalf("unexpected records before loading ACL: %v, %v", got, err)
	}
	user := users["reader"]
	user.Line = "user reader on #rotated ~app:*"
	users["reader"] = user
	if err := d.reconcileCachedACLRecords(scope, p, users); err != nil {
		t.Fatal(err)
	}
	got, err = d.records()
	if err != nil || got["reader"].Line != user.Line || got["reader"].Hash != user.Hash || got["reader"].KeyPrefix != user.KeyPrefix || !got["reader"].CacheReadOnly {
		t.Fatalf("the keeper did not record the loaded read link: %v, %v", got, err)
	}
}
