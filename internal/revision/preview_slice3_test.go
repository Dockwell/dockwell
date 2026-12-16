// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

type fakePreviewCredMgr struct {
	mu           sync.Mutex
	issued       []string
	revoked      []string
	revokeErr    error
	beforeRevoke func()
}

func (f *fakePreviewCredMgr) Issue(_ context.Context, connName, previewEnvID string, gen uint32) (string, bool, error) {
	ref := "cred_" + connName + "_" + previewEnvID
	f.mu.Lock()
	f.issued = append(f.issued, ref)
	f.mu.Unlock()
	return ref, true, nil
}

func (f *fakePreviewCredMgr) Revoke(_ context.Context, connName, credRef string) error {
	f.mu.Lock()
	before := f.beforeRevoke
	f.beforeRevoke = nil
	f.mu.Unlock()
	if before != nil {
		before()
	}
	f.mu.Lock()
	err := f.revokeErr
	if err == nil {
		f.revoked = append(f.revoked, connName+":"+credRef)
	}
	f.mu.Unlock()
	return err
}

func TestPreviewSharedValuesLifecycleAndForkRefusal(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t)
	creds := &fakePreviewCredMgr{}
	f.e.SetPreviewCredentials(creds)

	var orgID string
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		o, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		orgID = o.ID
		return nil
	})

	// Seed source environment with: shared secret, unshared secret, shared env var,
	// hidden inline env var, shared connection + link, and app using them.
	apply(t, f.e, propose(t, f.e, "Add source values and connection",
		Edit{
			Ref:  resource.Ref{Kind: variable.SecretKind, Scope: f.staging, Name: "API_SECRET"},
			Spec: &resourcev1.Secret{Value: "super-secret-value"},
		},
		Edit{
			Ref:  resource.Ref{Kind: variable.SecretKind, Scope: f.staging, Name: "PRIVATE_SECRET"},
			Spec: &resourcev1.Secret{Value: "never-shared-secret"},
		},
		Edit{
			Ref:  resource.Ref{Kind: variable.VariableKind, Scope: f.staging, Name: "PUBLIC_FLAG"},
			Spec: &resourcev1.Variable{Value: "on"},
		},
		Edit{
			Ref: resource.Ref{Kind: variable.ConnectionKind, Scope: orgID, Name: "assets"},
			Spec: &resourcev1.ConnectionSpec{
				Kind:        resourcev1.LinkKind_LINK_KIND_S3,
				DisplayName: "Assets",
				Reach:       resourcev1.ConnectionReach_CONNECTION_REACH_EVERY,
				S3: &resourcev1.ConnectionS3{
					Endpoint:    "https://s3.example.com",
					Region:      "us-east-1",
					Bucket:      "assets-bucket",
					AccessKeyId: "AKIAEXAMPLE",
					SecretKey:   "secret-key-example",
				},
			},
		},
		Edit{
			Ref: resource.Ref{Kind: link.Kind, Scope: f.staging, Name: "asset-link"},
			Spec: &resourcev1.Link{
				Label:      "Assets",
				Kind:       resourcev1.LinkKind_LINK_KIND_S3,
				Connection: "assets",
				Prefix:     "staging/",
				Sets: []*resourcev1.LinkSet{
					{Name: "ASSETS_BUCKET", Part: resourcev1.LinkPart_LINK_PART_BUCKET},
					{Name: "ASSETS_PREFIX", Part: resourcev1.LinkPart_LINK_PART_KEY_PREFIX},
				},
			},
		},
		Edit{
			Ref:  resource.Ref{Kind: variable.VariableKind, Scope: f.staging, Name: "ASSETS_BUCKET"},
			Spec: &resourcev1.Variable{From: &resourcev1.ValueFrom{Source: &resourcev1.ValueFrom_Connection{Connection: &resourcev1.ConnectionRef{Scope: orgID, Name: "assets", Part: resourcev1.LinkPart_LINK_PART_BUCKET, Link: "asset-link"}}}},
		},
		Edit{
			Ref:  resource.Ref{Kind: variable.VariableKind, Scope: f.staging, Name: "ASSETS_PREFIX"},
			Spec: &resourcev1.Variable{From: &resourcev1.ValueFrom{Source: &resourcev1.ValueFrom_Connection{Connection: &resourcev1.ConnectionRef{Scope: orgID, Name: "assets", Part: resourcev1.LinkPart_LINK_PART_KEY_PREFIX, Link: "asset-link"}}}},
		},
		Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Servers: []string{"srv_A"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "nginx:1.27",
					Env: map[string]string{
						"INLINE_TOKEN": "inline-secret-token",
					},
				}},
				Variables: map[string]string{"PUBLIC_FLAG": "PUBLIC_FLAG", "ASSETS_BUCKET": "ASSETS_BUCKET", "ASSETS_PREFIX": "ASSETS_PREFIX"},
				Secrets:   map[string]string{"API_SECRET": "API_SECRET", "PRIVATE_SECRET": "PRIVATE_SECRET"},
			},
		},
		Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "worker"},
			Servers: []string{"srv_A"},
			Spec: &resourcev1.Service{
				Runs: &resourcev1.Service_App{App: &resourcev1.Container{
					Image: "nginx:1.27",
					Env: map[string]string{
						"INLINE_TOKEN": "worker-only-secret-token",
					},
				}},
			},
		},
	))

	// Registry logins and deploy keys are NEVER shared.
	for _, badKind := range []string{"registry.login", "git.deploy_key", "deploy_key"} {
		if _, _, err := f.e.PlanPreviewShareValue(ctx, PreviewShareValueRequest{
			ProjectID: f.projID, SourceEnvironmentID: f.staging, Kind: badKind, Name: "x", Shared: true,
			By: By{Actor: "admin", Via: ViaPanel},
		}); !errors.Is(err, ErrInvalid) {
			t.Fatalf("PlanPreviewShareValue(%q) = %v, want ErrInvalid", badKind, err)
		}
	}

	// L2: bare inline variable name without service/ prefix is refused so one
	// service's hidden variable never matches another service's variable.
	if _, _, err := f.e.PlanPreviewShareValue(ctx, PreviewShareValueRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Kind: PreviewSharedVariable, Name: "INLINE_TOKEN", Shared: true,
		By: By{Actor: "admin", Via: ViaPanel},
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("bare inline var share = %v, want ErrNotFound", err)
	}

	// Mark API_SECRET, web/INLINE_TOKEN, and assets connection "Shared with previews".
	// L4: verify the audit event is NOT written at plan time, only once applied!
	for _, tc := range []struct{ kind, name string }{
		{PreviewSharedSecret, "API_SECRET"},
		{PreviewSharedVariable, "web/INLINE_TOKEN"},
		{PreviewSharedConnection, "assets"},
	} {
		plan, info, err := f.e.PlanPreviewShareValue(ctx, PreviewShareValueRequest{
			ProjectID: f.projID, SourceEnvironmentID: f.staging, Kind: tc.kind, Name: tc.name, Shared: true,
			By: By{Actor: "admin", Via: ViaPanel},
		})
		if err != nil {
			t.Fatalf("PlanPreviewShareValue(%s, %s): %v", tc.kind, tc.name, err)
		}
		if info == nil || !strings.HasPrefix(info.ID, "psv_") {
			t.Fatalf("expected opaque psv_ ID, got %+v", info)
		}
		var beforeEvents int
		_ = f.db.View(ctx, func(tx *store.Tx) error {
			evs, _ := tx.EventsOfAction(ctx, "preview.value_shared")
			beforeEvents = len(evs)
			return nil
		})
		apply(t, f.e, plan)
		var afterEvents int
		_ = f.db.View(ctx, func(tx *store.Tx) error {
			evs, _ := tx.EventsOfAction(ctx, "preview.value_shared")
			afterEvents = len(evs)
			return nil
		})
		if afterEvents != beforeEvents+1 {
			t.Fatalf("audit events for %s:%s before=%d after=%d, want +1 at apply time", tc.kind, tc.name, beforeEvents, afterEvents)
		}
	}

	// Verify Environment.previews holds ONLY opaque psv_ IDs (never value names/secrets).
	var envSpec resourcev1.Environment
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, f.staging)
		if err != nil {
			return err
		}
		return proto.Unmarshal(r.Spec, &envSpec)
	})
	if len(envSpec.GetPreviews().GetSharedValueIds()) != 3 {
		t.Fatalf("shared_value_ids = %v, want 3 opaque IDs", envSpec.GetPreviews().GetSharedValueIds())
	}
	for _, mid := range envSpec.GetPreviews().GetSharedValueIds() {
		if !strings.HasPrefix(mid, "psv_") || strings.Contains(mid, "API_SECRET") || strings.Contains(mid, "assets") {
			t.Fatalf("shared_value_id %q leaked non-opaque data", mid)
		}
	}

	// Forging shared_value_ids directly on Environment.previews is refused.
	forgedEnv := proto.CloneOf(&envSpec)
	forgedEnv.Previews.SharedValueIds = append(slices.Clone(forgedEnv.Previews.SharedValueIds), "psv_forged")
	if _, err := f.e.Propose(ctx, Proposal{
		Summary: "Forge shared value", Actor: "attacker",
		Edits: []Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"}, Spec: forgedEnv}},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("forging shared_value_ids = %v, want ErrInvalid", err)
	}

	// 1. Fork generation with shared-values is REFUSED at plan time.
	if _, _, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "fork-pr", PullRequest: 10, Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 999,
		Capabilities: []string{"deploy", "shared-values"},
		By:           By{Actor: "admin", Via: ViaPanel},
	}); !errors.Is(err, ErrInvalid) {
		t.Fatalf("fork with shared-values = %v, want ErrInvalid", err)
	}

	// 2. Same-repo generation with ONLY ["deploy"] gets NONE of the shared values.
	planNoShared, resNoShared, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "pr-no-shared", PullRequest: 11, Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 100,
		Capabilities: []string{"deploy"},
		By:           By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen deploy-only: %v", err)
	}
	apply(t, f.e, planNoShared)
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.GetResource(ctx, string(variable.SecretKind), resNoShared.EnvironmentID, "API_SECRET"); err == nil {
			t.Fatal("deploy-only preview received shared secret API_SECRET")
		}
		if _, err := tx.GetResource(ctx, string(link.Kind), resNoShared.EnvironmentID, "asset-link"); err == nil {
			t.Fatal("deploy-only preview received shared connection link assets")
		}
		return nil
	})

	// 3. Same-repo generation with ["deploy", "shared-values"] gets API_SECRET, web/INLINE_TOKEN
	//    (ONLY on web, NOT worker), assets link, and NEVER PRIVATE_SECRET.
	//    L3: credential MUST NOT be issued at plan time, only at apply!
	planShared, resShared, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "pr-shared", PullRequest: 12, Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 100,
		Capabilities: []string{"deploy", "shared-values"},
		By:           By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen shared-values: %v", err)
	}
	creds.mu.Lock()
	issuedAtPlan := len(creds.issued)
	creds.mu.Unlock()
	if issuedAtPlan != 0 {
		t.Fatalf("L3: issued %d credentials at plan time, want 0 (must issue at apply)", issuedAtPlan)
	}
	apply(t, f.e, planShared)

	var credRefFound string
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		if _, err := tx.GetResource(ctx, string(variable.SecretKind), resShared.EnvironmentID, "API_SECRET"); err != nil {
			t.Fatalf("shared-values preview missing API_SECRET: %v", err)
		}
		if _, err := tx.GetResource(ctx, string(variable.SecretKind), resShared.EnvironmentID, "PRIVATE_SECRET"); err == nil {
			t.Fatal("shared-values preview leaked unshared PRIVATE_SECRET")
		}
		if _, err := tx.GetResource(ctx, string(link.Kind), resShared.EnvironmentID, "asset-link"); err != nil {
			t.Fatalf("shared-values preview missing assets link: %v", err)
		}
		svcRec, err := tx.GetResource(ctx, string(service.Kind), resShared.EnvironmentID, "web")
		if err != nil {
			t.Fatalf("shared-values preview missing web service: %v", err)
		}
		dec, err := f.e.decode(ctx, tx, store.InRevision(svcRec.ID, svcRec.Kind, svcRec.Revision), svcRec.Spec)
		if err != nil {
			t.Fatal(err)
		}
		svc := dec.(*resourcev1.Service)
		if svc.GetApp().GetEnv()["INLINE_TOKEN"] != "inline-secret-token" {
			t.Fatalf("web INLINE_TOKEN = %q, want inline-secret-token", svc.GetApp().GetEnv()["INLINE_TOKEN"])
		}
		// L2: worker's hidden INLINE_TOKEN must NOT be copied when only web/INLINE_TOKEN was marked!
		workerRec, err := tx.GetResource(ctx, string(service.Kind), resShared.EnvironmentID, "worker")
		if err != nil {
			t.Fatalf("shared-values preview missing worker service: %v", err)
		}
		wDec, err := f.e.decode(ctx, tx, store.InRevision(workerRec.ID, workerRec.Kind, workerRec.Revision), workerRec.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if _, leaked := wDec.(*resourcev1.Service).GetApp().GetEnv()["INLINE_TOKEN"]; leaked {
			t.Fatal("L2: worker unexpectedly received INLINE_TOKEN when only web/INLINE_TOKEN was shared")
		}
		prov, err := tx.ListPreviewResources(ctx, resShared.EnvironmentID, 1)
		if err != nil {
			t.Fatal(err)
		}
		for i := range prov {
			pr := &prov[i]
			if pr.CredentialRef != "" {
				credRefFound = pr.CredentialRef
			}
		}
		return nil
	})
	if credRefFound == "" {
		t.Fatal("expected per-preview credential_ref recorded in preview_resources provenance at apply time")
	}

	for _, tc := range []struct {
		name string
		pr   uint32
		fail bool
	}{
		{"strip revokes before teardown", 13, false},
		{"failed strip revocation retries", 14, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			open, result, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
				ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "strip", PullRequest: tc.pr, Generation: 1,
				BaseRepositoryID: 100, HeadRepositoryID: 100, Capabilities: []string{"deploy", "shared-values"},
				By: By{Actor: "admin", Via: ViaPanel},
			})
			if err != nil {
				t.Fatal(err)
			}
			apply(t, f.e, open)
			legacyPreviewCredentials(t, f, result.EnvironmentID)
			before := len(creds.revoked)
			strip, err := f.e.PlanPreviewStripSharedValues(ctx, PreviewStripSharedValuesRequest{PreviewEnvID: result.EnvironmentID})
			if err != nil {
				t.Fatal(err)
			}
			if len(creds.revoked) != before {
				t.Fatal("revoked at plan time")
			}
			if tc.fail {
				creds.revokeErr = errors.New("provider unavailable")
			}
			apply(t, f.e, strip)
			if tc.fail {
				creds.revokeErr = nil
				if len(creds.revoked) != before {
					t.Fatal("failed revocation cleared too early")
				}
				if err := f.db.View(ctx, func(tx *store.Tx) error {
					rows, err := tx.ListPreviewResources(ctx, result.EnvironmentID, 1)
					if err != nil {
						return err
					}
					if !slices.ContainsFunc(rows, func(r store.PreviewResource) bool { return r.RevokePending && r.CredentialRef != "" }) {
						t.Fatal("strip lost the provider retry")
					}
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if left, err := f.e.RetryPreviewCredentialRevocations(ctx, result.EnvironmentID, 1); err != nil || left != 0 {
					t.Fatalf("retry left %d: %v", left, err)
				}
			}
			if !slices.Equal(creds.revoked[before:], []string{"assets:cred_assets_" + result.EnvironmentID}) {
				t.Fatalf("revocations after strip: %v", creds.revoked)
			}
			td, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{PreviewEnvID: result.EnvironmentID, Generation: 1, Reason: "closed"})
			if err != nil {
				t.Fatal(err)
			}
			if len(td.PreviewTeardownInfo.RevokeCredentials) != 0 {
				t.Fatal("teardown would revoke twice")
			}
		})
	}

	// 4. Tearing down the shared-values preview revokes its per-preview credential!
	//    L3: even when teardown is blocked (by an out-of-band resource) and a person applies it,
	//    RevokeCredentials MUST still be populated and revoked!
	apply(t, f.e, propose(t, f.e, "Add out-of-band variable to force blocked teardown",
		Edit{
			Ref:          resource.Ref{Kind: variable.VariableKind, Scope: resShared.EnvironmentID, Name: "MANUAL_EXTRA"},
			Spec:         &resourcev1.Variable{Value: "hand-added"},
			previewOwned: true,
		},
	))
	tdPlan, err := f.e.PlanPreviewTeardown(ctx, PreviewTeardownRequest{
		PreviewEnvID: resShared.EnvironmentID, Generation: 1, Reason: "closed",
		By: By{Actor: SystemActor, Via: ViaAutomatic},
	})
	if err != nil {
		t.Fatalf("PlanPreviewTeardown: %v", err)
	}
	if tdPlan.PreviewTeardown {
		t.Fatal("expected teardown with out-of-band resource to be blocked (PreviewTeardown=false)")
	}
	if tdPlan.PreviewTeardownInfo == nil || len(tdPlan.PreviewTeardownInfo.RevokeCredentials) != 1 {
		t.Fatalf("L3: blocked teardown plan missing RevokeCredentials, got %+v", tdPlan.PreviewTeardownInfo)
	}
	apply(t, f.e, tdPlan)
	creds.mu.Lock()
	revoked := slices.Clone(creds.revoked)
	creds.mu.Unlock()
	if !slices.Contains(revoked, "assets:"+credRefFound) {
		t.Fatalf("revoked credentials on blocked teardown = %v, want assets:%s", revoked, credRefFound)
	}

	// L1: unsharing the connection clears ConnectionSpec.shared_with_previews when no other env shares it.
	unsharePlan, _, err := f.e.PlanPreviewShareValue(ctx, PreviewShareValueRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Kind: PreviewSharedConnection, Name: "assets", Shared: false,
		By: By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatalf("PlanPreviewShareValue unshare connection: %v", err)
	}
	apply(t, f.e, unsharePlan)
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		cr, err := tx.GetResource(ctx, string(variable.ConnectionKind), orgID, "assets")
		if err != nil {
			t.Fatal(err)
		}
		dec, err := f.e.decode(ctx, tx, store.InRevision(cr.ID, cr.Kind, cr.Revision), cr.Spec)
		if err != nil {
			t.Fatal(err)
		}
		if dec.(*resourcev1.ConnectionSpec).GetSharedWithPreviews() {
			t.Fatal("L1: ConnectionSpec.shared_with_previews stayed true after unsharing from the only environment")
		}
		return nil
	})
}

func TestPreviewSourceProtectionRevokesOpenMarksAndStripsPreviews(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t)

	var protectedCalled []string
	f.e.SetOnSourceProtected(func(_ context.Context, envID string) {
		protectedCalled = append(protectedCalled, envID)
	})

	apply(t, f.e, propose(t, f.e, "Add secret and web",
		Edit{
			Ref:  resource.Ref{Kind: variable.SecretKind, Scope: f.staging, Name: "STRIPE_TEST"},
			Spec: &resourcev1.Secret{Value: "sk_test_123"},
		},
		Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Servers: []string{"srv_A"},
			Spec: &resourcev1.Service{
				Runs:    &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}},
				Secrets: map[string]string{"STRIPE_TEST": "STRIPE_TEST"},
			},
		},
	))

	sharePlan, _, err := f.e.PlanPreviewShareValue(ctx, PreviewShareValueRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Kind: PreviewSharedSecret, Name: "STRIPE_TEST", Shared: true,
		By: By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, sharePlan)

	openPlan, res, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "feat-prot", PullRequest: 20, Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 100,
		Capabilities: []string{"deploy", "shared-values"},
		By:           By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, openPlan)

	f.e.SetImageVolumes(func(_ context.Context, _ resource.Ref, _ []string, img string) ([]string, bool) {
		if strings.HasPrefix(img, "postgres:17") {
			return []string{"/var/lib/postgresql/data"}, true
		}
		return nil, true
	})
	// A new link reuses an already shared name on a later deploy. Its
	// presence alone must never turn the shared value into a local password.
	apply(t, f.e, propose(t, f.e, "Add a database link using STRIPE_TEST",
		Edit{
			Ref: resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "db"}, Servers: []string{"srv_A"},
			Spec: &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "postgres:17"}}},
		},
		Edit{
			Ref: resource.Ref{Kind: link.Kind, Scope: f.staging, Name: "db"},
			Spec: &resourcev1.Link{
				Label: "Database", Service: "db", Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
				Accepts: []*resourcev1.LinkAccept{{Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL}},
				Sets:    []*resourcev1.LinkSet{{Name: "STRIPE_TEST", Part: resourcev1.LinkPart_LINK_PART_PASSWORD}},
			},
		},
	))
	redeploy, _, err := f.e.PlanPreviewRedeploy(ctx, PreviewRedeployRequest{PreviewEnvID: res.EnvironmentID, By: By{Actor: "admin", Via: ViaPanel}})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, redeploy)

	// When the link is there at creation the planner really does generate
	// this password, despite the identical sharing mark on the source.
	fresh, local, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "local-password", PullRequest: 21, Generation: 1,
		BaseRepositoryID: 100, HeadRepositoryID: 100,
		Capabilities: []string{"deploy", "shared-values"},
		By:           By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatal(err)
	}
	apply(t, f.e, fresh)
	legacyPreviewCredentials(t, f, res.EnvironmentID)

	// Transition staging from open -> protected.
	var stagingSpec resourcev1.Environment
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		r, _ := tx.GetResourceByID(ctx, f.staging)
		return proto.Unmarshal(r.Spec, &stagingSpec)
	})
	nextSpec := proto.CloneOf(&stagingSpec)
	nextSpec.Protection = resourcev1.Protection_PROTECTION_PROTECTED
	protPlan, err := f.e.Propose(ctx, Proposal{
		Summary: "Protect staging", Actor: "admin",
		Edits: []Edit{{Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"}, Spec: nextSpec}},
	})
	if err != nil {
		t.Fatalf("Propose protect staging: %v", err)
	}
	if !slices.ContainsFunc(protPlan.Notes, func(n Note) bool { return n.Reason == "preview_shared_values_revoked" }) {
		t.Fatalf("expected preview_shared_values_revoked note, got %+v", protPlan.Notes)
	}
	apply(t, f.e, protPlan)

	// Open-made marks must be revoked and cleared from policy, and callback fired.
	if !slices.Equal(protectedCalled, []string{f.staging}) {
		t.Fatalf("onSourceProtected called with %v, want [%s]", protectedCalled, f.staging)
	}
	activeMarks, err := f.e.ListPreviewSharedValues(ctx, f.staging)
	if err != nil || len(activeMarks) != 0 {
		t.Fatalf("active marks after protection = %+v, err=%v; want 0", activeMarks, err)
	}

	stripPlans, err := f.e.PlanStripSharedValuesForSource(ctx, f.staging, By{Actor: SystemActor, Via: ViaAutomatic})
	if err != nil || len(stripPlans) != 2 {
		t.Fatalf("PlanStripSharedValuesForSource = %d plans, err=%v; want 2", len(stripPlans), err)
	}
	for _, plan := range stripPlans {
		apply(t, f.e, plan)
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		if r, err := tx.GetResource(ctx, string(variable.SecretKind), res.EnvironmentID, "STRIPE_TEST"); err == nil && r.Spec != nil {
			t.Fatal("STRIPE_TEST still exists in preview after source became protected")
		}
		r, err := tx.GetResource(ctx, string(variable.SecretKind), local.EnvironmentID, "STRIPE_TEST")
		if err != nil {
			return err
		}
		if r.Spec == nil {
			t.Fatal("generated link password was stripped")
		}
		secret, err := f.e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		if value := secret.(*resourcev1.Secret).GetValue(); value == "" || value == "sk_test_123" {
			t.Fatal("expected a fresh, local link password")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewWildcardCertAddedAfterRulesAndBroaderCertSpecificity(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t)

	var orgID string
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		o, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		orgID = o.ID
		return nil
	})

	// M3: add a broader cert covering preview.example.com and *.preview.example.com.
	// Because Serving keeps main's order, the broader cert is what Serving picks for
	// *.preview.example.com even if a narrower wildcard cert is added later; the
	// preview planner pairs whichever cert Serving actually picks!
	broadPlan := propose(t, f.e, "Add DNS provider and broader cert",
		Edit{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cf"},
			Spec: &resourcev1.DnsProvider{
				Provider: "cloudflare", Zones: []string{"example.com"}, ApiToken: "tok", EveryProject: true,
			},
		},
		Edit{
			Ref: resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: "a-broad"},
			Spec: &resourcev1.DnsCertificate{
				Domains:     []string{"preview.example.com", "*.preview.example.com"},
				DnsProvider: "cf",
				Projects:    []string{f.projID},
			},
		},
	)
	broadPairs := broadPlan.KeyPairs()
	if len(broadPairs["srv_A"]) != 1 {
		t.Fatalf("Deferred Item 2 & M3: expected post-policy broader cert (what Serving picks) to pair srv_A in ExtraKeyPairs, got %v", broadPairs)
	}
	broadCertID := broadPairs["srv_A"][0]
	apply(t, f.e, broadPlan)

	// Before confirming broadCertID, PreviewWildcardCertUnconfirmed is true.
	var stagingSpec resourcev1.Environment
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		r, _ := tx.GetResourceByID(ctx, f.staging)
		return proto.Unmarshal(r.Spec, &stagingSpec)
	})
	if !f.e.PreviewWildcardCertUnconfirmed(ctx, f.projID, stagingSpec.GetPreviews()) {
		t.Fatal("expected PreviewWildcardCertUnconfirmed=true before confirming serving cert")
	}

	// Confirm ONLY broadCertID (crt_a).
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return ConfirmKeys(ctx, tx, broadPairs)
	}); err != nil {
		t.Fatal(err)
	}

	// Add a narrower unconfirmed cert b-wildcard covering only *.preview.example.com.
	// M3 reviewer's exact case: with crt_a confirmed and crt_b unconfirmed,
	// Serving and preview planning MUST still pick crt_a so neither ordinary routes
	// nor previews lose TLS!
	apply(t, f.e, propose(t, f.e, "Add narrower wildcard cert",
		Edit{
			Ref: resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: "b-wildcard"},
			Spec: &resourcev1.DnsCertificate{
				Domains:     []string{"*.preview.example.com"},
				DnsProvider: "cf",
				Projects:    []string{f.projID},
			},
		},
	))

	if f.e.PreviewWildcardCertUnconfirmed(ctx, f.projID, stagingSpec.GetPreviews()) {
		t.Fatal("M3: PreviewWildcardCertUnconfirmed became true after adding unconfirmed narrower cert when confirmed crt_a serves")
	}

	// Verify certificate.Serving picks crt_a (same as main) and preview open succeeds!
	keys := f.e.keysWith(ctx, nil)
	gotCert, ok := certificate.Serving(keys.shared, "app.preview.example.com", f.projID, "srv_A", f.e.controlServer, keys.panels)
	if !ok || gotCert.ID != broadCertID {
		t.Fatalf("M3: Serving = (%q, %v), want confirmed crt_a (%q)", gotCert.ID, ok, broadCertID)
	}

	apply(t, f.e, propose(t, f.e, "Add web and route",
		Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Servers: []string{"srv_A"},
			Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
		},
		Edit{
			Ref:     resource.Ref{Kind: route.Kind, Scope: f.staging, Name: "web"},
			Servers: []string{"srv_A"},
			Spec:    &resourcev1.Route{Domain: "staging.example.com", Service: "web", Port: 80},
		},
	))
	openPlan, _, err := f.e.PlanPreviewOpen(ctx, PreviewOpenRequest{
		ProjectID: f.projID, SourceEnvironmentID: f.staging, Branch: "feat-cert", Generation: 1,
		By: By{Actor: "admin", Via: ViaPanel},
	})
	if err != nil {
		t.Fatalf("PlanPreviewOpen with confirmed crt_a + unconfirmed crt_b: %v", err)
	}
	apply(t, f.e, openPlan)
}

// TestDisablePreviewPolicyKeepsCertConfirmedForOrdinaryRoute verifies the round-2
// Medium fix: when a certificate covers both *.example.org and *.preview.example.org
// and is confirmed on the preview server for an ordinary route (app.example.org),
// disabling the preview policy MUST keep (server, cert) in KeysConfirmed, while a
// preview-only certificate covering only *.preview.example.org IS forgotten.
func TestDisablePreviewPolicyKeepsCertConfirmedForOrdinaryRoute(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t)
	var orgID string
	_ = f.db.View(ctx, func(tx *store.Tx) error { org, _ := tx.Organization(ctx); orgID = org.ID; return nil })

	// Create a DNS provider for example.org (distinct from panel.example.com),
	// a shared certificate covering both *.example.org and *.preview.example.org,
	// and a preview-only certificate covering only *.preview.example.org.
	apply(t, f.e, propose(t, f.e, "Add DNS provider and wildcard certs",
		Edit{
			Ref: resource.Ref{Kind: dnsprovider.Kind, Scope: orgID, Name: "cf"},
			Spec: &resourcev1.DnsProvider{
				Provider: "cloudflare", Zones: []string{"example.org"}, ApiToken: "tok", EveryProject: true,
			},
		},
		Edit{
			Ref: resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: "a-multi"},
			Spec: &resourcev1.DnsCertificate{
				Domains:     []string{"*.example.org", "*.preview.example.org"},
				DnsProvider: "cf",
				Projects:    []string{f.projID},
			},
		},
		Edit{
			Ref: resource.Ref{Kind: certificate.Kind, Scope: orgID, Name: "b-preview-only"},
			Spec: &resourcev1.DnsCertificate{
				Domains:     []string{"*.preview.example.org"},
				DnsProvider: "cf",
				Projects:    []string{f.projID},
			},
		},
	))
	var multiCertID, previewOnlyCertID string
	_ = f.db.View(ctx, func(tx *store.Tx) error {
		r1, _ := tx.GetResource(ctx, string(certificate.Kind), orgID, "a-multi")
		multiCertID = r1.ID
		r2, _ := tx.GetResource(ctx, string(certificate.Kind), orgID, "b-preview-only")
		previewOnlyCertID = r2.ID
		return nil
	})

	// Deploy an ordinary route app.example.org on srv_A and confirm both certs on srv_A.
	apply(t, f.e, propose(t, f.e, "Add ordinary app and route on srv_A",
		Edit{
			Ref:     resource.Ref{Kind: service.Kind, Scope: f.staging, Name: "web"},
			Servers: []string{"srv_A"},
			Spec:    &resourcev1.Service{Runs: &resourcev1.Service_App{App: &resourcev1.Container{Image: "nginx:1.27"}}},
		},
		Edit{
			Ref:     resource.Ref{Kind: route.Kind, Scope: f.staging, Name: "web"},
			Servers: []string{"srv_A"},
			Spec:    &resourcev1.Route{Domain: "app.example.org", Service: "web", Port: 80},
		},
	))
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return ConfirmKeys(ctx, tx, map[string][]string{"srv_A": {multiCertID, previewOnlyCertID}})
	}); err != nil {
		t.Fatal(err)
	}

	// Enable preview policy on staging using preview.example.org on srv_A.
	polPlan := propose(t, f.e, "Enable previews on preview.example.org",
		Edit{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{
				Previews: &resourcev1.PreviewPolicy{
					Enabled: true, Server: "srv_A", Zone: "preview.example.org",
					DnsProvider: "cf", MaxPreviews: 5, TtlDays: 7,
				},
			},
		},
	)
	apply(t, f.e, polPlan)

	// Disable the preview policy on staging.
	disablePlan := propose(t, f.e, "Disable previews on staging",
		Edit{
			Ref: resource.Ref{Kind: scope.EnvironmentKind, Scope: f.projID, Name: "staging"},
			Spec: &resourcev1.Environment{
				Previews: &resourcev1.PreviewPolicy{Enabled: false},
			},
		},
	)
	apply(t, f.e, disablePlan)

	// Assert (srv_A, multiCertID) is STILL confirmed because ordinary route app.example.org
	// on srv_A still gets multiCertID from certificate.Serving, while previewOnlyCertID is forgotten.
	var confirmed map[string]map[string]bool
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		var err error
		confirmed, err = KeysConfirmed(ctx, tx)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if !confirmed["srv_A"][multiCertID] {
		t.Fatalf("Medium: disabling preview policy dropped (%q, %q) still used by ordinary route app.example.org; confirmed=%v",
			"srv_A", multiCertID, confirmed)
	}
	if confirmed["srv_A"][previewOnlyCertID] {
		t.Fatalf("Medium: disabling preview policy left preview-only cert (%q, %q) confirmed; confirmed=%v",
			"srv_A", previewOnlyCertID, confirmed)
	}
}

func TestPreviewRevokeOverlapAndResume(t *testing.T) {
	ctx := t.Context()
	f := setupPreviewEngine(t)
	creds := &fakePreviewCredMgr{}
	f.e.SetPreviewCredentials(creds)
	row := store.PreviewResource{
		ResourceID: "lnk_1", EnvironmentID: "env_1", Generation: 1, Kind: "link",
		Name: "asset-link", ConnectionName: "assets", CredentialRef: "cred_1", RevokePending: true,
	}
	if err := f.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.RecordPreviewResource(ctx, row); err != nil {
			return err
		}
		other := row
		other.ResourceID, other.EnvironmentID, other.CredentialRef = "lnk_2", "env_2", "cred_2"
		return tx.RecordPreviewResource(ctx, other)
	}); err != nil {
		t.Fatal(err)
	}
	rc := previewRevokeCredential{ResourceID: row.ResourceID, ConnectionName: row.ConnectionName, CredentialRef: row.CredentialRef}
	// A teardown lists the same credential while the retry is inside the provider.
	entered, release := make(chan struct{}), make(chan struct{})
	creds.beforeRevoke = func() { close(entered); <-release }
	done := make(chan error, 1)
	go func() {
		_, err := f.e.RetryPreviewCredentialRevocations(ctx, row.EnvironmentID, 1)
		done <- err
	}()
	select {
	case <-entered:
	case err := <-done:
		t.Fatalf("retry never called provider: %v", err)
	}
	teardown := make(chan error, 1)
	go func() { teardown <- f.e.revokePreviewCredential(ctx, rc) }()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-teardown; err != nil {
		t.Fatal(err)
	}
	if err := f.e.revokePreviewCredential(ctx, rc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(creds.revoked, []string{"assets:cred_1"}) {
		t.Fatalf("overlap or resume repeated revocation: %v", creds.revoked)
	}

	// The process can also stop after provider success but before the database write.
	creds.revokeErr = fmt.Errorf("provider: %w", ErrPreviewCredentialAlreadyRevoked)
	if left, err := f.e.RetryPreviewCredentialRevocations(ctx, "env_2", 1); err != nil || left != 0 {
		t.Fatalf("provider already revoked: left=%d err=%v", left, err)
	}
	if err := f.db.View(ctx, func(tx *store.Tx) error {
		got, err := tx.GetPreviewResource(ctx, "lnk_2")
		if got.RevokePending || got.CredentialRef != "" {
			t.Error("already-revoked credential left pending")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
