// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"testing"

	"connectrpc.com/connect"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/store"
)

// Even a paused export of production must be reviewed. The proposer is the
// owner and the paused plan requires no live external service.
func TestDrainOwnersOwnPlanNeedsPasskey(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addDockerServer(t)
	c := changeClient(b, b.origin)
	apply(t, c, propose(t, c, "Run web", runImage("ghcr.io/acme/shop:1.4")))
	svc := onlyService(t, dockwellv1connect.NewServiceServiceClient(b, b.origin))
	conn := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_LOKI, Reach: r.ConnectionReach_CONNECTION_REACH_EVERY, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/loki/api/v1/push", Password: "ingest-only-fixture"}}
	apply(t, c, propose(t, c, "Add receiver", &v.Edit{Resource: &v.ResourceRef{Name: "receiver"}, Spec: &r.Spec{Kind: &r.Spec_Connection{Connection: conn}}}))
	d := &r.DrainSpec{Connection: "receiver", Paused: true, Allow: []*r.DrainAllow{{Service: svc.GetId(), Environment: svc.GetResource().GetScope()}}}
	edit := &v.Edit{Resource: &v.ResourceRef{Name: "export"}, Spec: &r.Spec{Kind: &r.Spec_Drain{Drain: d}}}
	for _, scope := range []v.TokenScope{v.TokenScope_TOKEN_SCOPE_READ_ONLY, v.TokenScope_TOKEN_SCOPE_READ_WRITE} {
		token := createToken(t, b, scope)
		api := changeClient(bearer{token: token, rt: h2cTransport(t, f.api)}, "http://"+f.api)
		if _, err := api.ProposeChange(t.Context(), connect.NewRequest(&v.ProposeChangeRequest{Summary: "Export logs", Edits: []*v.Edit{edit}})); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Fatalf("token %v could plan: %v", scope, err)
		}
	}
	ch := propose(t, c, "Export production logs", edit)
	req := &v.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()}
	if _, err := c.ApplyChange(t.Context(), connect.NewRequest(req)); reasonOf(err) != authapi.ReasonNeedsStepUp {
		t.Fatalf("owner without proof: %v", err)
	}
	req.Proof = stepUpFor(t, b, v.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, req.Id+":"+req.Fingerprint)
	if _, err := c.ApplyChange(t.Context(), connect.NewRequest(req)); err != nil {
		t.Fatal(err)
	}
}
