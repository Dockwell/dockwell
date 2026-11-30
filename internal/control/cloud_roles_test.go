// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"testing"

	"connectrpc.com/connect"

	api "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestCloudPlansAndCatalogRequireAnInstallAdmin(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		changes := changeClient(b, b.origin)
		servers := dockwellv1connect.NewServerServiceClient(b, b.origin)
		ctx := t.Context()
		setGrants := aMember(t, f)
		setGrants(onInstall(store.RoleDeveloper))
		_, err := servers.ListHetznerOptions(ctx, connect.NewRequest(&api.ListHetznerOptionsRequest{Catalog: true}))
		needsRole(t, "a developer reading the provider catalog", err)
		_, err = changes.PlanHetznerProject(ctx, connect.NewRequest(&api.PlanHetznerProjectRequest{Disconnect: true}))
		needsRole(t, "a developer disconnecting the project", err)
		_, err = changes.PlanProvisionServer(ctx, connect.NewRequest(&api.PlanProvisionServerRequest{Name: "edge-1"}))
		needsRole(t, "a developer provisioning a server", err)
		_, err = changes.PlanDeleteCloudServer(ctx, connect.NewRequest(&api.PlanDeleteCloudServerRequest{Name: "edge-1"}))
		needsRole(t, "a developer deleting a provider server", err)
		_, err = changes.PlanFleetEntry(ctx, connect.NewRequest(&api.PlanFleetEntryRequest{Domain: "app.example.com"}))
		needsRole(t, "a developer planning a provider entry", err)
	})
}

type readableHetznerProject struct{ provision.Provider }

func (readableHetznerProject) Check(context.Context) error { return nil }

func TestApplyingACloudPlanNeedsItsOwnPasskey(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFreshFullConfig(t, backend, func(cfg *Config) {
			cfg.HetznerAPI = func(string) provision.Provider { return readableHetznerProject{} }
		})
		b := signedIn(t, f)
		ctx := t.Context()
		changes := changeClient(b, b.origin)
		token := createToken(t, b, api.TokenScope_TOKEN_SCOPE_READ_WRITE)
		script := changeClient(bearer{token: token, rt: b.client.Transport}, b.origin)
		plan, err := changes.PlanHetznerProject(ctx, connect.NewRequest(&api.PlanHetznerProjectRequest{ApiToken: "synthetic-project-credential-for-tests-only"}))
		if err != nil {
			t.Fatal(err)
		}
		c := plan.Msg.GetChange()
		request := func(proof string) *connect.Request[api.ApplyChangeRequest] {
			return connect.NewRequest(&api.ApplyChangeRequest{Id: c.GetId(), Fingerprint: c.GetPlan().GetFingerprint(), Proof: proof})
		}
		if _, err := changes.ApplyChange(ctx, request("")); reasonOf(err) != authapi.ReasonNeedsStepUp {
			t.Fatalf("applying without a fresh passkey = %v", err)
		}
		action := api.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE
		target := c.GetId() + ":" + c.GetPlan().GetFingerprint()
		wrong := stepUpFor(t, b, action, target+"-different")
		if _, err := changes.ApplyChange(ctx, request(wrong)); reasonOf(err) != authapi.ReasonNeedsStepUp {
			t.Fatalf("applying with a proof for a different plan = %v", err)
		}
		proof := stepUpFor(t, b, action, target)
		if _, err := script.ApplyChange(ctx, request(proof)); reasonOf(err) != authapi.ReasonNeedsSession {
			t.Fatalf("applying by token with a session's passkey proof = %v", err)
		}
		watch := watch(t, changes, c.GetId())
		if _, err := changes.ApplyChange(ctx, request(proof)); err != nil {
			t.Fatal(err)
		}
		if got := waitWatch(t, watch).last(); got.GetState() != api.ChangeState_CHANGE_STATE_APPLIED {
			t.Fatalf("the reviewed plan did not apply: %s", got.GetError())
		}
	})
}
