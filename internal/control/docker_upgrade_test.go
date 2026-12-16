// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"testing"

	"connectrpc.com/connect"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

func TestDockerUpgradeRequiresSessionAndReviewedProof(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	ctx := t.Context()
	b := signedIn(t, f)
	client := changeClient(b, b.origin)
	id := f.addNamedServer(t, "upgrade", true).id.ServerID
	token := createToken(t, b, v1.TokenScope_TOKEN_SCOPE_READ_WRITE)
	withToken := changeClient(bearer{token: token, rt: b.client.Transport}, b.origin)
	if _, err := withToken.PlanDockerUpgrade(ctx, connect.NewRequest(&v1.PlanDockerUpgradeRequest{ServerIds: []string{id}})); reasonOf(err) != authapi.ReasonNeedsSession {
		t.Fatalf("token plan: %v", err)
	}
	// Supply the same reviewed host step as an apt-capable agent would.
	u := &v1.HostDockerUpgrade{Control: id == f.engine.ControlServer(), From: "27.5.0", To: "27.5.1", Transaction: &v1.PackageInstall{DockerRestarts: true, Packages: []*v1.PackageUpdate{{Name: "docker-ce", Installed: "27.5.0", Available: "27.5.1"}}}}
	p, err := f.engine.Propose(ctx, revision.Proposal{Summary: "Upgrade Docker", Actor: revision.SystemActor, Edits: []revision.Edit{{Ref: resource.Ref{Kind: host.Kind, Scope: id, Name: host.Name}, DockerUpgrade: u}}})
	if err != nil {
		t.Fatal(err)
	}
	req := &v1.ApplyChangeRequest{Id: p.Change}
	if _, err := client.ApplyChange(ctx, connect.NewRequest(req)); reasonOf(err) != "needs_confirmation" {
		t.Fatalf("missing confirmation: %v", err)
	}
	req.Fingerprint = p.Fingerprint
	if _, err := withToken.ApplyChange(ctx, connect.NewRequest(req)); reasonOf(err) != authapi.ReasonNeedsSession {
		t.Fatalf("token apply: %v", err)
	}
	const action = v1.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE
	_, err = client.ApplyChange(ctx, connect.NewRequest(req))
	if asked := stepUpAsked(err); asked.GetAction() != action || asked.GetTarget() != p.Change+":"+p.Fingerprint {
		t.Fatalf("wrong passkey target: %v", err)
	}
	req.Proof = stepUpFor(t, b, v1.StepUpAction_STEP_UP_ACTION_APPLY_ROOT_CHANGE, p.Change)
	if _, err = client.ApplyChange(ctx, connect.NewRequest(req)); err == nil {
		t.Fatal("accepted a proof bound only to the change ID")
	}
}
