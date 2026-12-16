// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"strings"
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// H1 end-to-end:
//  1. A developer cannot Propose or Apply a PreviewPolicy edit (envSpot refuses
//     and confirms nothing in certificates.confirmed).
//  2. On the admin path, PlanPreviewPolicy pairs the certificate that
//     certificate.Serving picks for the preview zone, carries (server, cert) in
//     Plan.KeyPairs (SendsKeys=true), requires the APPLY_ROOT_CHANGE passkey
//     step-up on ApplyChange, and confirms it once applied with a passkey.
//  3. Another project's policy naming the same zone is refused.
//  4. Disabling the policy or moving it to another server forgets the old
//     (server, cert) confirmation from certificates.confirmed when no ordinary
//     route on that server still uses it.
func TestPreviewPolicyWildcardKeyRequiresAdminPasskeyAndForgetsOnMoveOrDisable(t *testing.T) {
	t.Parallel()
	s := newDNSStand(t)
	ctx := t.Context()

	// Add a second server so we can test moving the policy between servers.
	f2 := s.f
	f2.addServerWith(t, func() []resource.Type { return []resource.Type{&route.Driver{Ingress: s.ing}} })
	var srvB string
	if err := s.f.store.View(ctx, func(tx *store.Tx) error {
		servers, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		for _, srv := range servers {
			if srv.ID != s.server {
				srvB = srv.ID
				break
			}
		}
		return nil
	}); err != nil || srvB == "" {
		t.Fatalf("second server: %v, %q", err, srvB)
	}

	// Create a Cloudflare DNS provider covering example.com for every project,
	// a second project + open environment, and a multi-domain cert that covers
	// *.preview.example.com alongside apex example.com (which certificate.Serving
	// picks for p.preview.example.com).
	apply(t, s.person, propose(t, s.person, "Cloudflare",
		dnsEdit("cloudflare", &resourcev1.DnsProvider{
			Provider:     "cloudflare",
			Zones:        []string{"example.com"},
			ApiToken:     dnsToken,
			EveryProject: true,
		}),
	))
	apply(t, s.person, propose(t, s.person, "Broader multi-domain cert",
		&dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: "certificate", Name: "broad-wild"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Certificate{Certificate: &resourcev1.DnsCertificate{
				Domains:     []string{"*.preview.example.com", "example.com"},
				DnsProvider: "cloudflare",
				Projects:    []string{s.project},
			}}},
		},
	))
	apply(t, s.person, propose(t, s.person, "Staging env",
		&dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.EnvironmentKind), Scope: s.project, Name: "staging"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{}}},
		},
	))
	apply(t, s.person, propose(t, s.person, "Second project",
		&dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.ProjectKind), Name: "otherproj"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Project{Project: &resourcev1.Project{}}},
		},
	))
	var otherProjID string
	if err := s.f.store.View(ctx, func(tx *store.Tx) error {
		tr, err := scope.Load(ctx, tx)
		if err != nil {
			return err
		}
		p, err := tr.Project("otherproj")
		if err != nil {
			return err
		}
		otherProjID = p.ID
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	apply(t, s.person, propose(t, s.person, "Other staging env",
		&dockwellv1.Edit{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.EnvironmentKind), Scope: otherProjID, Name: "staging"},
			Spec:     &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{}}},
		},
	))

	// 1. Admin plans enabling preview policy on staging (server s.server, zone preview.example.com).
	previewsClient := dockwellv1connect.NewPreviewServiceClient(s.b, s.b.origin, connect.WithProtoJSON())
	polRes, err := previewsClient.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id:          "staging",
		Project:     s.project,
		Enabled:     true,
		Server:      s.server,
		Zone:        "preview.example.com",
		DnsProvider: "cloudflare",
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy: %v", err)
	}
	polCh := polRes.Msg.GetChange()
	rec, err := s.f.engine.Change(ctx, polCh.GetId())
	if err != nil {
		t.Fatalf("read policy change: %v", err)
	}
	if !rec.Plan.SendsKeys() {
		t.Fatalf("expected policy plan SendsKeys()=true, got KeyPairs=%v", rec.Plan.KeyPairs())
	}
	pairs := rec.Plan.KeyPairs()
	if len(pairs[s.server]) != 1 {
		t.Fatalf("expected 1 wildcard cert key pair for %s, got %v", s.server, pairs)
	}
	servingCertID := pairs[s.server][0]

	// Verify it paired the certificate certificate.Serving picks for p.preview.example.com (broad-wild).
	if err := s.f.store.View(ctx, func(tx *store.Tx) error {
		certs, err := tx.ListKind(ctx, "certificate")
		if err != nil {
			return err
		}
		var broadID string
		for _, c := range certs {
			if c.Name == "broad-wild" {
				broadID = c.ID
			}
		}
		if broadID == "" || servingCertID != broadID {
			t.Fatalf("policy paired %q, want broad-wild %q (picked by certificate.Serving)", servingCertID, broadID)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Applying as admin WITHOUT passkey MUST require APPLY_ROOT_CHANGE step-up
	// and confirm nothing in certificates.confirmed.
	if _, err := s.person.ApplyChange(ctx, connect.NewRequest(&dockwellv1.ApplyChangeRequest{
		Id:          polCh.GetId(),
		Fingerprint: polCh.GetPlan().GetFingerprint(),
	})); connect.CodeOf(err) != connect.CodePermissionDenied || !strings.Contains(err.Error(), "passkey") {
		t.Fatalf("ApplyChange without passkey = %v, want PermissionDenied asking for passkey", err)
	}
	if c := s.confirmed(t); len(c) != 0 {
		t.Fatalf("unconfirmed policy apply wrote certificates.confirmed: %v", c)
	}

	// Applying with admin passkey (APPLY_ROOT_CHANGE) succeeds and confirms (s.server, servingCertID).
	w := watch(t, s.person, polCh.GetId())
	if err := s.applyWithPasskey(t, polCh); err != nil {
		t.Fatalf("applyWithPasskey: %v", err)
	}
	if got := waitWatch(t, w).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("policy change state = %v", got)
	}
	if c := s.confirmed(t); !c[s.server][servingCertID] {
		t.Fatalf("expected (%s, %s) confirmed after admin passkey apply, got %v", s.server, servingCertID, c)
	}

	// 2. Another project naming the exact same zone MUST be refused.
	if _, err := previewsClient.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id:          "staging",
		Project:     otherProjID,
		Enabled:     true,
		Server:      srvB,
		Zone:        "preview.example.com",
		DnsProvider: "cloudflare",
	})); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "already used by another project") {
		t.Fatalf("cross-project duplicate zone = %v, want InvalidArgument", err)
	}

	// 3. Moving the policy to srvB forgets (s.server, servingCertID) when no ordinary route uses it
	// and requires passkey for (srvB, servingCertID).
	moveRes, err := previewsClient.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id:          "staging",
		Project:     s.project,
		Enabled:     true,
		Server:      srvB,
		Zone:        "preview.example.com",
		DnsProvider: "cloudflare",
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy move: %v", err)
	}
	moveCh := moveRes.Msg.GetChange()
	moveRec, err := s.f.engine.Change(ctx, moveCh.GetId())
	if err != nil {
		t.Fatal(err)
	}
	if !moveRec.Plan.SendsKeys() || len(moveRec.Plan.KeyPairs()[srvB]) != 1 || moveRec.Plan.KeyPairs()[srvB][0] != servingCertID {
		t.Fatalf("move plan KeyPairs = %v, want {%s: [%s]}", moveRec.Plan.KeyPairs(), srvB, servingCertID)
	}
	wMove := watch(t, s.person, moveCh.GetId())
	if err := s.applyWithPasskey(t, moveCh); err != nil {
		t.Fatalf("applyWithPasskey move: %v", err)
	}
	if got := waitWatch(t, wMove).last(); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("move change state = %v", got)
	}
	if c := s.confirmed(t); c[s.server][servingCertID] || !c[srvB][servingCertID] {
		t.Fatalf("after server move confirmed = %v, want %s forgotten and %s confirmed", c, s.server, srvB)
	}

	// 4. Disabling the policy forgets (srvB, servingCertID) too when no ordinary route uses it.
	disRes, err := previewsClient.PlanPreviewPolicy(ctx, connect.NewRequest(&dockwellv1.PlanPreviewPolicyRequest{
		Id:      "staging",
		Project: s.project,
		Enabled: false,
	}))
	if err != nil {
		t.Fatalf("PlanPreviewPolicy disable: %v", err)
	}
	if got := apply(t, s.person, disRes.Msg.GetChange()); got.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("disable change state = %v", got)
	}
	if c := s.confirmed(t); c[srvB][servingCertID] {
		t.Fatalf("after disable confirmed still has (%s, %s): %v", srvB, servingCertID, c)
	}

	// 5. Downgrade the caller to a project developer and verify ProposeChange
	// touching Environment.previews is refused and confirms nothing.
	hold := aMember(t, s.f)
	hold(store.Grant{ProjectID: s.project, Role: store.RoleDeveloper})
	_, err = s.person.ProposeChange(ctx, connect.NewRequest(&dockwellv1.ProposeChangeRequest{
		Summary: "Developer tries to set preview policy",
		Edits: []*dockwellv1.Edit{{
			Resource: &dockwellv1.ResourceRef{Kind: string(scope.EnvironmentKind), Scope: s.project, Name: "staging"},
			Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Environment{Environment: &resourcev1.Environment{
				Previews: &resourcev1.PreviewPolicy{
					Enabled:     true,
					Server:      srvB,
					Zone:        "preview.example.com",
					DnsProvider: "cloudflare",
				},
			}}},
		}},
	}))
	if connect.CodeOf(err) != connect.CodePermissionDenied {
		t.Fatalf("developer ProposeChange on Environment.previews = %v, want PermissionDenied", err)
	}
	if c := s.confirmed(t); len(c) != 0 {
		t.Fatalf("developer attempt confirmed keys: %v", c)
	}
}
