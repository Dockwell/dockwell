// SPDX-License-Identifier: AGPL-3.0-only

package provision

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The re-check of retirement (ADR 0146): a retired receipt never blocks a key
// or a reconnection, never acts on a plan made before it changed, takes no
// delete once retired, and stays in view while it may be billed.

// retiredByHand makes web-4 at Vultr, deletes it there by hand, fails its
// removal with the key revoked, and retires the receipt with token, or with
// the revoked key kept when token is empty.
func retiredByHand(t *testing.T, m *Manager, fake *fakeDO, token string) store.CloudAsset {
	t.Helper()
	if err := m.Engine.Apply(t.Context(), planInstance(t, m).Change); err != nil {
		t.Fatal(err)
	}
	a := onlyVultr(t, m)
	edit, notes, err := m.Removal(t.Context(), a.ServerID)
	if err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	delete(fake.droplets, 501)
	fake.revoked = vultrKey
	fake.mu.Unlock()
	remove, err := m.Engine.RemoveServer(t.Context(), revision.RemoveServer{Server: a.ServerID, Apps: revision.AppsStop, CloudDelete: &edit, CloudAt: "Vultr", Notes: notes}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Engine.Apply(t.Context(), remove.Change); !errors.Is(err, revision.ErrCloudCleanup) {
		t.Fatalf("a delete with a revoked key = %v", err)
	}
	retire, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: token, RetireOpen: true}, byAdmin)
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Engine.Apply(t.Context(), retire.Change); err != nil {
		t.Fatal(err)
	}
	a = onlyVultr(t, m)
	if a.State != stateRetired {
		t.Fatalf("receipt = %+v", a)
	}
	return a
}

func applyProject(t *testing.T, m *Manager, req *api.PlanCloudProjectRequest) error {
	t.Helper()
	plan, err := m.PlanCloudProject(t.Context(), req, byAdmin)
	if err != nil {
		return err
	}
	return m.Engine.Apply(t.Context(), plan.Change)
}

func connectedKey(t *testing.T, m *Manager) string {
	t.Helper()
	_, project, err := m.projectAt(t.Context(), Vultr, true)
	if err != nil {
		t.Fatal(err)
	}
	return project.GetApiToken()
}

// 1: after a retirement that kept the revoked key, the same team's new key
// rotates in, and a disconnect and reconnection go through.
func TestARetiredReceiptBlocksNoKey(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "")
		connectVultr(t, m)
		retiredByHand(t, m, fake, "")
		if err := applyProject(t, m, &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-rotated"}); err != nil {
			t.Fatalf("rotating after a retirement: %v", err)
		}
		if err := applyProject(t, m, &api.PlanCloudProjectRequest{Provider: Vultr, Disconnect: true}); err != nil {
			t.Fatalf("disconnecting after a retirement: %v", err)
		}
		if err := applyProject(t, m, &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-again"}); err != nil {
			t.Fatalf("reconnecting after a retirement: %v", err)
		}
		if key := connectedKey(t, m); key != vultrKey+"-again" {
			t.Fatalf("connected with %q", key)
		}
	})
}

// 2: a retirement planned while a create was under way is stale once the
// create finished, so it can't commit a key that ordinary rotation refuses.
func TestARetirementPlannedBeforeACreateFinishedIsStale(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, _ := vultrFixture(t, backend, "")
		connectVultr(t, m)
		a := store.CloudAsset{
			ResourceID: "csv_flight", ChangeID: "chg_flight", Marker: "dw-flight", Kind: "cloud.server", Name: "web-7", Location: "fra",
			Provider: Vultr, ProviderKey: vid(777), ProviderClaim: vid(777), State: stateCreating, ExpiresAt: time.Now().Add(time.Hour),
		}
		if err := m.record(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		retire, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-other", RetireOpen: true}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		// The create finishes: its server is ready, and the other key can't see it.
		a, _ = m.asset(t.Context(), "csv_flight")
		a.State = stateReady
		if err := m.record(t.Context(), a); err != nil {
			t.Fatal(err)
		}
		if _, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-other"}, byAdmin); err == nil {
			t.Fatal("ordinary rotation took a key that can't see web-7")
		}
		if err := m.Engine.Apply(t.Context(), retire.Change); err == nil || !strings.Contains(err.Error(), "changed since review") {
			t.Fatalf("a retirement after the create finished = %v", err)
		}
		if key := connectedKey(t, m); key != vultrKey {
			t.Fatalf("the stale retirement committed %q", key)
		}
		if left, _ := m.asset(t.Context(), "csv_flight"); left.State != stateReady {
			t.Fatalf("receipt = %+v", left)
		}
	})
}

// 3: a retry of a resolution's delete sends nothing at Vultr once the receipt
// was retired under it, and a delete already sent as it was retired is
// recorded on it, so it no longer reads as maybe billed.
func TestARetiredReceiptTakesNoDelete(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		deleting := func(t *testing.T) (*Manager, *fakeDO, *revision.Plan) {
			m, fake := vultrFixture(t, backend, "lost")
			connectVultr(t, m)
			a := lostAtVultr(t, m)
			resolve, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID, DeleteIds: []string{vid(501)}}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.failure = "delete-refused"
			fake.mu.Unlock()
			if err := m.Engine.Apply(t.Context(), resolve.Change); !errors.Is(err, revision.ErrCloudCleanup) {
				t.Fatal(err)
			}
			fake.mu.Lock()
			fake.failure = ""
			fake.mu.Unlock()
			retire, err := m.PlanCloudProject(t.Context(), &api.PlanCloudProjectRequest{Provider: Vultr, RetireOpen: true}, byAdmin)
			if err != nil {
				t.Fatal(err)
			}
			return m, fake, retire
		}
		// across runs the hourly retry, holds it at the call held, retires the
		// receipt meanwhile, and lets the call go on.
		across := func(t *testing.T, m *Manager, fake *fakeDO, retire *revision.Plan, held *chan struct{}) {
			fake.mu.Lock()
			*held, fake.reached = make(chan struct{}), make(chan struct{}, 1)
			fake.mu.Unlock()
			done := make(chan struct{})
			go func() {
				defer close(done)
				m.reconcile(context.WithoutCancel(t.Context()), time.Now())
			}()
			<-fake.reached
			if err := m.Engine.Apply(t.Context(), retire.Change); err != nil {
				t.Error(err)
			}
			fake.mu.Lock()
			hold := *held
			*held = nil
			fake.mu.Unlock()
			close(hold)
			<-done
		}
		t.Run("retired as the retry read the server", func(t *testing.T) {
			m, fake, retire := deleting(t)
			before := len(fake.saw("DELETE"))
			across(t, m, fake, retire, &fake.readHold)
			if after := len(fake.saw("DELETE")); after != before {
				t.Fatal("a retired receipt's server was deleted at Vultr")
			}
			if left := onlyVultr(t, m); left.State != stateRetired {
				t.Fatalf("receipt = %+v", left)
			}
		})
		t.Run("retired as the delete was sent", func(t *testing.T) {
			m, fake, retire := deleting(t)
			across(t, m, fake, retire, &fake.deleteHold)
			if left := onlyVultr(t, m); left.State != stateClosed || left.PendingDelete != "" {
				t.Fatalf("after its delete landed, the retired receipt is %+v", left)
			}
		})
	})
}

// 4: a retired server is counted and listed, connected or not, until a key
// of its own account answers that it's gone; a key nothing proves is of that
// account never closes it.
func TestARetiredServerStaysInViewUntilItsAccountSaysItsGone(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		t.Run("disconnected, then another key", func(t *testing.T) {
			m, fake := vultrFixture(t, backend, "")
			connectVultr(t, m)
			retiredByHand(t, m, fake, "")
			if err := applyProject(t, m, &api.PlanCloudProjectRequest{Provider: Vultr, Disconnect: true}); err != nil {
				t.Fatal(err)
			}
			summary, err := m.Accounts(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if vultr := summary.GetProviders()[2]; vultr.GetConnected() || vultr.GetRetired() != 1 || vultr.GetNeedsReview() != 0 {
				t.Fatalf("summary = %v", vultr)
			}
			review, err := m.Review(t.Context(), Vultr)
			if err != nil || len(review.GetServers()) != 1 || !review.GetServers()[0].GetRetired() {
				t.Fatalf("review = %v, %v", review, err)
			}
			if err := applyProject(t, m, &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-other"}); err != nil {
				t.Fatal(err)
			}
			m.reconcile(t.Context(), time.Now())
			if left := onlyVultr(t, m); left.State != stateRetired {
				t.Fatalf("another account's 404 closed it: %+v", left)
			}
		})
		t.Run("gone, by a key its account's server binds", func(t *testing.T) {
			m, fake := vultrFixture(t, backend, "")
			connectVultr(t, m)
			a := retiredByHand(t, m, fake, "")
			// Another server Dockwell made there, which a new key must read.
			fake.mu.Lock()
			fake.droplets[600] = &fakeDroplet{id: 600, name: "web-6", status: "active", v4: "198.51.100.60", created: time.Now()}
			fake.mu.Unlock()
			if err := m.record(t.Context(), store.CloudAsset{
				ResourceID: "csv_bind", ChangeID: "chg_bind", Marker: "dw-bind", Kind: "cloud.server", Name: "web-6", Location: "fra",
				Provider: Vultr, ProviderKey: vid(600), ProviderClaim: vid(600), State: stateReady,
			}); err != nil {
				t.Fatal(err)
			}
			m.reconcile(t.Context(), time.Now())
			if left, _ := m.asset(t.Context(), a.ResourceID); left.State != stateRetired {
				t.Fatalf("the revoked key closed it: %+v", left)
			}
			if err := applyProject(t, m, &api.PlanCloudProjectRequest{Provider: Vultr, ApiToken: vultrKey + "-rotated"}); err != nil {
				t.Fatal(err)
			}
			m.reconcile(t.Context(), time.Now())
			if left, _ := m.asset(t.Context(), a.ResourceID); left.State != stateClosed {
				t.Fatalf("a 404 from its own account left it %+v", left)
			}
		})
	})
}

// 5: a resolution that deletes nothing closes while a restored plane is held.
func TestACloseOnlyResolutionClosesWhileHeld(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		m, fake := vultrFixture(t, backend, "lost")
		connectVultr(t, m)
		fake.mu.Lock()
		fake.hide = 1 << 20
		fake.mu.Unlock()
		a := lostAtVultr(t, m)
		closing, err := m.PlanResolve(t.Context(), &api.PlanResolveCloudCreateRequest{Provider: Vultr, Receipt: a.ResourceID}, byAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if err := m.DB.Update(t.Context(), func(tx *store.Tx) error {
			return tx.PutSetting(t.Context(), "dns_guarded_held", []byte("1"))
		}); err != nil {
			t.Fatal(err)
		}
		if err := m.Engine.Apply(t.Context(), closing.Change); err != nil {
			t.Fatalf("a close-only resolution while held = %v", err)
		}
		if left := onlyVultr(t, m); left.State != stateClosed {
			t.Fatalf("receipt = %+v", left)
		}
	})
}
