// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"google.golang.org/protobuf/encoding/protojson"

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

// Below an install admin, a cloud provider is a summary: connected or not, and
// counts. A lost create's candidates, their addresses and tags, and what servers
// cost are an admin's, and so are the catalog and every plan (ADR 0146).
func TestAViewerSeesACloudSummaryAndNothingAnAdminReviews(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		ctx := t.Context()
		changes := changeClient(b, b.origin)
		servers := dockwellv1connect.NewServerServiceClient(b, b.origin)
		attempted := time.Now().Add(-2 * time.Hour)
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			for _, a := range []store.CloudAsset{
				{
					ResourceID: "fen_hidden", Kind: "fleet.entry", Provider: provision.DigitalOcean, Name: "private.example.com", Location: "nyc3", ProviderKey: "203.0.113.10", ProviderClaim: "203.0.113.10", State: "ready",
				},
				{
					ResourceID: "csv_ready", ChangeID: "chg_1", Marker: "dw-ready", Kind: "cloud.server", Name: "web-3", Location: "fra1",
					Provider: provision.DigitalOcean, ProviderKey: "501", ProviderClaim: "501", IPv4: "198.51.100.21", State: "ready",
				},
				{
					ResourceID: "csv_lost", ChangeID: "chg_2", Marker: "dw-lost", Kind: "cloud.server", Name: "web-4", Location: "fra1",
					Provider: provision.DigitalOcean, Configured: "502,503", AttemptedAt: attempted, State: "unsure",
				},
			} {
				if err := tx.PutCloudAsset(ctx, a); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		setGrants := aMember(t, f)
		setGrants(onInstall(store.RoleViewer))
		summary, err := servers.ListCloudAccounts(ctx, connect.NewRequest(&api.ListCloudAccountsRequest{}))
		if err != nil {
			t.Fatal(err)
		}
		var do *api.CloudProviderSummary
		for _, p := range summary.Msg.GetProviders() {
			if p.GetProvider() == provision.DigitalOcean {
				do = p
			}
		}
		if do.GetServers() != 1 || do.GetNeedsReview() != 1 || do.GetConnected() {
			t.Fatalf("a viewer's summary = %v", do)
		}
		raw, err := protojson.Marshal(summary.Msg)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{"502", "503", "198.51.100.21", "dw-lost", "web-4", "USD", "private.example.com", "203.0.113.10"} {
			if strings.Contains(string(raw), secret) {
				t.Errorf("a viewer's summary holds %q: %s", secret, raw)
			}
		}
		_, err = servers.ListCloudReview(ctx, connect.NewRequest(&api.ListCloudReviewRequest{Provider: provision.DigitalOcean}))
		needsRole(t, "a viewer reviewing lost creates", err)
		setGrants(store.Grant{ProjectID: "prj_elsewhere", Role: store.RoleDeveloper})
		hidden, err := servers.ListCloudReview(ctx, connect.NewRequest(&api.ListCloudReviewRequest{Provider: provision.DigitalOcean}))
		needsRole(t, "a member of another project reviewing a private domain", err)
		if hidden != nil && len(hidden.Msg.GetEntries()) != 0 {
			t.Fatal("another project saw the private entry")
		}
		setGrants(onInstall(store.RoleViewer))
		_, err = servers.ListCloudCatalog(ctx, connect.NewRequest(&api.ListCloudCatalogRequest{Provider: provision.DigitalOcean}))
		needsRole(t, "a viewer reading a provider's catalog", err)
		_, err = changes.PlanCloudProject(ctx, connect.NewRequest(&api.PlanCloudProjectRequest{Provider: provision.DigitalOcean, Disconnect: true}))
		needsRole(t, "a viewer disconnecting DigitalOcean", err)
		_, err = changes.PlanResolveCloudCreate(ctx, connect.NewRequest(&api.PlanResolveCloudCreateRequest{Provider: provision.DigitalOcean, Receipt: "csv_lost"}))
		needsRole(t, "a viewer resolving a lost create", err)
		setGrants(onInstall(store.RoleAdmin))
		review, err := servers.ListCloudReview(ctx, connect.NewRequest(&api.ListCloudReviewRequest{Provider: provision.DigitalOcean}))
		if err != nil {
			t.Fatal(err)
		}
		if entries := review.Msg.GetEntries(); len(entries) != 1 || entries[0].GetName() != "private.example.com" {
			t.Fatalf("admin entry review: %v", entries)
		}
		if u := review.Msg.GetUnresolved(); len(u) != 1 || len(u[0].GetCandidates()) != 2 {
			t.Fatalf("an admin's review = %v", review.Msg)
		}
	})
}
