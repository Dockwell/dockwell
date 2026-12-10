// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"testing"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestArmsDatabaseFailoverAndHoldPolicy(t *testing.T) {
	off := &spec.DatabaseFailover{Enabled: false, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	onDefault := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 30}
	onTighter := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 60, MaxLagSeconds: 20}
	onLooserWait := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 45, MaxLagSeconds: 20}
	onLooserLag := &spec.DatabaseFailover{Enabled: true, Mode: spec.DatabaseFailoverMode_DATABASE_FAILOVER_MODE_ASYNC, WaitSeconds: 60, MaxLagSeconds: 45}

	if !armsDatabaseFailover(nil, onDefault) {
		t.Fatal("turning on from nil must require passkey")
	}
	if !armsDatabaseFailover(off, onDefault) {
		t.Fatal("turning on from off must require passkey")
	}
	if armsDatabaseFailover(onDefault, off) {
		t.Fatal("turning off must not require passkey")
	}
	if armsDatabaseFailover(onDefault, onTighter) {
		t.Fatal("tightening wait and lag bounds must not require passkey")
	}
	if !armsDatabaseFailover(onTighter, onLooserWait) {
		t.Fatal("shortening wait time must require passkey")
	}
	if !armsDatabaseFailover(onTighter, onLooserLag) {
		t.Fatal("raising max lag must require passkey")
	}

	cur := &spec.Service{DatabaseFailover: onDefault}
	desired := &spec.Service{}
	holdDatabaseFailover(cur, desired)
	if !desired.GetDatabaseFailover().GetEnabled() || desired.GetDatabaseFailover().GetWaitSeconds() != 45 {
		t.Fatalf("holdDatabaseFailover did not preserve policy: %+v", desired.GetDatabaseFailover())
	}
}
