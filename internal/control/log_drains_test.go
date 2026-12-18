// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"fmt"
	"strings"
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

// M6: a token reads drains with either export grant, the logs grant alone
// doesn't plan a metrics export, the metrics grant does, and a check form
// can't get host series a plan of it would refuse.
func TestDrainMetricsGrantAndOneRule(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addDockerServer(t)
	c := changeClient(b, b.origin)
	apply(t, c, propose(t, c, "Run web", runImage("ghcr.io/acme/shop:1.4")))
	svc := onlyService(t, dockwellv1connect.NewServiceServiceClient(b, b.origin))
	conn := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_OTLP, Reach: r.ConnectionReach_CONNECTION_REACH_EVERY, Otlp: &r.ConnectionOtlp{Url: "https://otel.example.com/v1/logs", Headers: []*r.DrainHeader{{Name: "Authorization", Value: "Bearer ingest-only-fixture"}}}}
	apply(t, c, propose(t, c, "Add receiver", &v.Edit{Resource: &v.ResourceRef{Name: "otel"}, Spec: &r.Spec{Kind: &r.Spec_Connection{Connection: conn}}}))
	allow := []*r.DrainAllow{{Service: svc.GetId(), Environment: svc.GetResource().GetScope()}}
	drains := dockwellv1connect.NewDrainServiceClient(b, b.origin)
	_, err := drains.CheckDrain(t.Context(), connect.NewRequest(&v.CheckDrainRequest{Connection: "otel", Allow: allow, Sources: []string{"host-metrics"}}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "install authority") {
		t.Fatalf("a project's check form got host series: %v", err)
	}
	// The same services in a drain of every project, as the plan makes it,
	// may send host series.
	var org string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		o, err := tx.Organization(t.Context())
		org = o.ID
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = drains.CheckDrain(t.Context(), connect.NewRequest(&v.CheckDrainRequest{Connection: "otel", Allow: allow, Sources: []string{"host-metrics"}, Scope: org}))
	if err != nil && strings.Contains(err.Error(), "install authority") {
		t.Fatalf("a drain of every project was held to a project's rule: %v", err)
	}
	token := func(grants ...v.TokenGrant) v1connectChange {
		res, err := dockwellv1connect.NewTokenServiceClient(b, b.origin, connect.WithProtoJSON()).CreateToken(t.Context(),
			connect.NewRequest(&v.CreateTokenRequest{
				Name: "CI " + fmt.Sprint(grants), Scope: v.TokenScope_TOKEN_SCOPE_READ_WRITE, Grants: grants,
				Proof: stepUpFor(t, b, v.StepUpAction_STEP_UP_ACTION_CREATE_TOKEN, ""),
			}))
		if err != nil {
			t.Fatal(err)
		}
		rt := bearer{token: res.Msg.GetSecret(), rt: h2cTransport(t, f.api)}
		return v1connectChange{changes: changeClient(rt, "http://"+f.api), drains: dockwellv1connect.NewDrainServiceClient(rt, "http://"+f.api)}
	}
	metricsOnly := &r.DrainSpec{Connection: "otel", Paused: true, Sources: []string{"container-metrics"}, Allow: allow}
	edit := &v.Edit{Resource: &v.ResourceRef{Name: "metrics"}, Spec: &r.Spec{Kind: &r.Spec_Drain{Drain: metricsOnly}}}
	for _, tc := range []struct {
		name   string
		grants []v.TokenGrant
		plans  bool
		reads  bool
	}{
		{"no grant", nil, false, false},
		{"logs", []v.TokenGrant{v.TokenGrant_TOKEN_GRANT_LOGS}, false, true},
		{"metrics", []v.TokenGrant{v.TokenGrant_TOKEN_GRANT_METRICS}, true, true},
	} {
		api := token(tc.grants...)
		_, err := api.drains.ListDrains(t.Context(), connect.NewRequest(&v.ListDrainsRequest{}))
		if (err == nil) != tc.reads {
			t.Errorf("%s reads drains: %v", tc.name, err)
		}
		// Production is protected, so even a token with the grant waits for a
		// passkey: what matters here is whether the grant was the refusal.
		_, err = api.changes.ProposeChange(t.Context(), connect.NewRequest(&v.ProposeChangeRequest{Summary: "Export metrics", Edits: []*v.Edit{edit}}))
		if refused := err != nil && strings.Contains(err.Error(), "grant"); refused == tc.plans {
			t.Errorf("%s plans a metrics export: %v", tc.name, err)
		}
	}
}

type v1connectChange struct {
	changes dockwellv1connect.ChangeServiceClient
	drains  dockwellv1connect.DrainServiceClient
}

// Round 3: a form check of a saved drain that lists its servers, with neither
// servers nor a selector, would read every server: it's refused. Named, the
// servers are checked as the form says.
func TestDrainFormCheckKeepsAListedDrainsServers(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addDockerServer(t)
	c := changeClient(b, b.origin)
	var server, org string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		o, err := tx.Organization(t.Context())
		if err != nil {
			return err
		}
		org = o.ID
		all, err := tx.ListServers(t.Context())
		if err == nil && len(all) > 0 {
			server = all[0].ID
		}
		return err
	}); err != nil || server == "" {
		t.Fatal("no server", err)
	}
	conn := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_LOKI, Reach: r.ConnectionReach_CONNECTION_REACH_EVERY, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/loki/api/v1/push", Password: "ingest-only-fixture"}}
	apply(t, c, propose(t, c, "Add receiver", &v.Edit{Resource: &v.ResourceRef{Name: "receiver"}, Spec: &r.Spec{Kind: &r.Spec_Connection{Connection: conn}}}))
	d := &r.DrainSpec{Connection: "receiver", Paused: true, Sources: []string{"access-logs"}, Servers: []*r.DrainServer{{Server: server}}}
	apply(t, c, propose(t, c, "Send access logs", &v.Edit{Resource: &v.ResourceRef{Name: "access", Scope: org}, Spec: &r.Spec{Kind: &r.Spec_Drain{Drain: d}}}))
	drains := dockwellv1connect.NewDrainServiceClient(b, b.origin)
	list, err := drains.ListDrains(t.Context(), connect.NewRequest(&v.ListDrainsRequest{}))
	if err != nil || len(list.Msg.GetDrains()) != 1 || len(list.Msg.GetDrains()[0].GetSpec().GetServers()) != 1 {
		t.Fatalf("the drain: %v, %v", list, err)
	}
	id := list.Msg.GetDrains()[0].GetId()
	form := &v.CheckDrainRequest{Id: id, Connection: "receiver", Sources: []string{"access-logs"}}
	if _, err := drains.CheckDrain(t.Context(), connect.NewRequest(form)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a form check with no servers for a listed drain: %v", err)
	}
	form.Servers = []string{server}
	if _, err := drains.CheckDrain(t.Context(), connect.NewRequest(form)); connect.CodeOf(err) == connect.CodeInvalidArgument {
		t.Fatalf("a form check naming the drain's servers was refused: %v", err)
	}
}

// Round 4, medium 6: a selector of blanks names no label. It doesn't get past
// a listed drain's guard as a selector, and no plan reads it as every server.
func TestDrainBlankSelectorIsRefused(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	f.addDockerServer(t)
	c := changeClient(b, b.origin)
	var server, org string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		o, err := tx.Organization(t.Context())
		if err != nil {
			return err
		}
		org = o.ID
		all, err := tx.ListServers(t.Context())
		if err == nil && len(all) > 0 {
			server = all[0].ID
		}
		return err
	}); err != nil || server == "" {
		t.Fatal("no server", err)
	}
	conn := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_LOKI, Reach: r.ConnectionReach_CONNECTION_REACH_EVERY, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/loki/api/v1/push", Password: "ingest-only-fixture"}}
	apply(t, c, propose(t, c, "Add receiver", &v.Edit{Resource: &v.ResourceRef{Name: "receiver"}, Spec: &r.Spec{Kind: &r.Spec_Connection{Connection: conn}}}))
	d := &r.DrainSpec{Connection: "receiver", Paused: true, Sources: []string{"access-logs"}, Servers: []*r.DrainServer{{Server: server}}}
	apply(t, c, propose(t, c, "Send access logs", &v.Edit{Resource: &v.ResourceRef{Name: "access", Scope: org}, Spec: &r.Spec{Kind: &r.Spec_Drain{Drain: d}}}))
	drains := dockwellv1connect.NewDrainServiceClient(b, b.origin)
	list, err := drains.ListDrains(t.Context(), connect.NewRequest(&v.ListDrainsRequest{}))
	if err != nil || len(list.Msg.GetDrains()) != 1 {
		t.Fatalf("the drain: %v, %v", list, err)
	}
	form := &v.CheckDrainRequest{Id: list.Msg.GetDrains()[0].GetId(), Connection: "receiver", Sources: []string{"access-logs"}, ServerSelector: "   "}
	if _, err := drains.CheckDrain(t.Context(), connect.NewRequest(form)); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a form check with a blank selector for a listed drain: %v", err)
	}
	blank := &r.DrainSpec{Connection: "receiver", Paused: true, Sources: []string{"access-logs"}, ServerSelector: " \t "}
	if _, err := c.ProposeChange(t.Context(), connect.NewRequest(&v.ProposeChangeRequest{Summary: "Every server?", Edits: []*v.Edit{{Resource: &v.ResourceRef{Name: "blank", Scope: org}, Spec: &r.Spec{Kind: &r.Spec_Drain{Drain: blank}}}}})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("a plan with a blank selector: %v", err)
	}
}

// Exercise the public proposal and apply paths, including the owner changing
// role between calls and the strictest source on a shared connection.
func TestControlDrainAuthority(t *testing.T) {
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	ctx := t.Context()
	c := changeClient(b, b.origin)
	var org string
	if err := f.store.View(ctx, func(tx *store.Tx) error { o, err := tx.Organization(ctx); org = o.ID; return err }); err != nil {
		t.Fatal(err)
	}
	conn := &r.ConnectionSpec{Kind: r.LinkKind_LINK_KIND_LOKI, Reach: r.ConnectionReach_CONNECTION_REACH_EVERY, Loki: &r.ConnectionLoki{Url: "https://logs.example.com/loki/api/v1/push", Password: "ingest-only-fixture"}}
	connectionEdit := &v.Edit{Resource: &v.ResourceRef{Name: "receiver"}, Spec: &r.Spec{Kind: &r.Spec_Connection{Connection: conn}}}
	apply(t, c, propose(t, c, "Add receiver", connectionEdit))
	edit := func(name, source string) *v.Edit {
		spec := &r.DrainSpec{Connection: "receiver", Paused: true, Sources: []string{source}}
		return &v.Edit{Resource: &v.ResourceRef{Name: name, Scope: org}, Spec: &r.Spec{Kind: &r.Spec_Drain{Drain: spec}}}
	}
	audit := edit("history", "audit-log")
	for _, grants := range [][]v.TokenGrant{nil, {v.TokenGrant_TOKEN_GRANT_LOGS}, {v.TokenGrant_TOKEN_GRANT_METRICS}, {v.TokenGrant_TOKEN_GRANT_LOGS, v.TokenGrant_TOKEN_GRANT_METRICS}} {
		res, err := dockwellv1connect.NewTokenServiceClient(b, b.origin, connect.WithProtoJSON()).CreateToken(ctx, connect.NewRequest(&v.CreateTokenRequest{Name: "Audit " + fmt.Sprint(grants), Scope: v.TokenScope_TOKEN_SCOPE_READ_WRITE, Grants: grants, Proof: stepUpFor(t, b, v.StepUpAction_STEP_UP_ACTION_CREATE_TOKEN, "")}))
		if err != nil {
			t.Fatal(err)
		}
		api := changeClient(bearer{token: res.Msg.GetSecret(), rt: h2cTransport(t, f.api)}, "http://"+f.api)
		_, err = api.ProposeChange(ctx, connect.NewRequest(&v.ProposeChangeRequest{Summary: "Export audit", Edits: []*v.Edit{audit}}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("token %v: %v", grants, err)
		}
	}
	ch := propose(t, c, "Send audit", audit)
	req := &v.ApplyChangeRequest{Id: ch.GetId(), Fingerprint: ch.GetPlan().GetFingerprint()}
	if _, err := c.ApplyChange(ctx, connect.NewRequest(req)); reasonOf(err) != authapi.ReasonNeedsStepUp {
		t.Fatalf("no step-up: %v", err)
	}
	req.Proof = stepUpFor(t, b, v.StepUpAction_STEP_UP_ACTION_APPROVE_CHANGE, req.Id+":"+req.Fingerprint)
	if _, err := c.ApplyChange(ctx, connect.NewRequest(req)); err != nil {
		t.Fatal(err)
	}
	later := propose(t, c, "Another export", edit("later", "audit-log"))
	hold := aMember(t, f)
	hold(onInstall(store.RoleAdmin))
	if _, err := c.ApplyChange(ctx, connect.NewRequest(&v.ApplyChangeRequest{Id: later.GetId(), Fingerprint: later.GetPlan().GetFingerprint()})); connect.CodeOf(err) != connect.CodePermissionDenied || reasonOf(err) == authapi.ReasonNeedsStepUp {
		t.Fatalf("former owner applying: %v", err)
	}
	deny := func(ed *v.Edit) {
		t.Helper()
		_, err := c.ProposeChange(ctx, connect.NewRequest(&v.ProposeChangeRequest{Summary: "Export", Edits: []*v.Edit{ed}}))
		if connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("allowed %s: %v", ed.GetResource().GetName(), err)
		}
	}
	deny(edit("another", "audit-log"))
	remove := edit("history", "activity")
	remove.BaseRevision = 1
	deny(remove)
	connectionEdit.BaseRevision = 1
	conn.Loki.Password = "another-ingest-key"
	deny(connectionEdit)
	api := dockwellv1connect.NewDrainServiceClient(b, b.origin)
	if list, err := api.ListDrains(ctx, connect.NewRequest(&v.ListDrainsRequest{})); err != nil || len(list.Msg.GetDrains()) != 0 {
		t.Fatalf("admin sees audit drain: %v %v", list, err)
	}
	apply(t, c, propose(t, c, "Activity", edit("timeline", "activity")))
	listed, err := api.ListDrains(ctx, connect.NewRequest(&v.ListDrainsRequest{}))
	if err != nil || len(listed.Msg.GetDrains()) != 1 {
		t.Fatalf("admin should see just Activity: %v %v", listed, err)
	}
	timeline := listed.Msg.GetDrains()[0].GetSpec()
	if !timeline.GetInstall() || len(timeline.GetAllow()) != 0 || len(timeline.GetServers()) != 0 || timeline.GetServerSelector() != "" {
		t.Fatalf("Activity received a placement: %v", timeline)
	}
	hold(onInstall(store.RoleDeveloper))
	deny(edit("mine", "activity"))
}
