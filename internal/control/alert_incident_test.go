// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestAlertIncidentPermissionsAndLogs(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFreshFullConfig(t, backend, func(c *Config) { c.ManualAlerts = true })
		b := signedIn(t, f)
		engine := f.addDockerServer(t)
		pullsAnything(engine)
		changes := changeClient(b, b.origin)
		deploy := apply(t, changes, propose(t, changes, "Run web for the incident", runImage("example.com/web:1")))
		service := resourceIn(t, deploy, "service")
		env := deploy.GetPlan().GetResources()[0].GetResource().GetScope()
		container := docker.ContainerName(docker.Project(env), "web")
		fired := time.Now().Add(time.Second).Truncate(time.Millisecond)
		engine.PrintAt(container, fired.Add(-6*time.Minute), docker.Stdout, "outside the window")
		for i := -200; i <= 200; i++ {
			if i == -1 {
				engine.PrintAt(container, fired.Add(-time.Second), docker.Stderr, "ERROR can't reach the database")
				continue
			}
			engine.PrintAt(container, fired.Add(time.Duration(i)*time.Second), docker.Stdout, fmt.Sprintf("line %+d", i))
		}

		ctx := t.Context()
		alertID := id.New(id.Alert)
		if err := f.store.Update(ctx, func(tx *store.Tx) error {
			servers, err := tx.ListServers(ctx)
			if err != nil {
				return err
			}
			return tx.OpenAlert(ctx, store.Alert{
				ID: alertID, RuleID: "alr_example", RuleName: "example", Thing: "svc:" + service, ServerID: servers[0].ID,
				SubjectID: service, SubjectName: "web", Condition: int32(resourcev1.AlertRule_CONDITION_SERVICE_DOWN),
				Title: "web fails its health check", OpenedAt: fired,
			})
		}); err != nil {
			t.Fatal(err)
		}
		read := func(client connect.HTTPClient) (*dockwellv1.GetAlertIncidentResponse, error) {
			res, err := dockwellv1connect.NewAlertServiceClient(client, b.origin, connect.WithProtoJSON()).GetAlertIncident(ctx,
				connect.NewRequest(&dockwellv1.GetAlertIncidentRequest{Id: alertID}))
			if err != nil {
				return nil, err
			}
			return res.Msg, nil
		}
		owner, err := read(b)
		if err != nil || owner.GetServiceId() != service || owner.GetSuspect().GetChange().GetChangeId() != deploy.GetId() {
			t.Fatalf("owner's incident = %v, %v", owner, err)
		}
		if got := owner.GetLogs(); len(got) != 40 || got[0].GetLine().GetText() != "line -19" ||
			got[18].GetLine().GetText() != "ERROR can't reach the database" ||
			got[19].GetLine().GetText() != "line +0" || got[20].GetLine().GetText() != "line +1" ||
			got[39].GetLine().GetText() != "line +20" {
			t.Fatalf("owner's incident logs = %v (state %v)", got, owner.GetLogState())
		}
		rt := b.client.Transport
		noGrant := createToken(t, b, dockwellv1.TokenScope_TOKEN_SCOPE_READ_ONLY)
		without, err := read(bearer{token: noGrant, rt: rt})
		if err != nil || len(without.GetChanges()) == 0 || len(without.GetLogs()) != 0 ||
			without.GetLogState() != dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_PERMISSION_REQUIRED {
			t.Errorf("token without the logs grant = %v, %v", without, err)
		}
		granted, _ := narrowedToken(t, b, &dockwellv1.CreateTokenRequest{
			Scope: dockwellv1.TokenScope_TOKEN_SCOPE_READ_ONLY, Grants: []dockwellv1.TokenGrant{dockwellv1.TokenGrant_TOKEN_GRANT_LOGS},
		})
		if with, err := read(bearer{token: granted, rt: rt}); err != nil || len(with.GetLogs()) != 40 {
			t.Errorf("token with the logs grant = %v, %v", with, err)
		}
		project := envProject(t, f, env)
		scoped, _ := narrowedToken(t, b, &dockwellv1.CreateTokenRequest{Projects: []string{project}})
		if _, err := read(bearer{token: scoped, rt: rt}); connect.CodeOf(err) != connect.CodePermissionDenied {
			t.Errorf("project token = %v, want permission denied", err)
		}
		if _, err := read(&http.Client{Transport: rt}); connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Errorf("unsigned request = %v, want unauthenticated", err)
		}
		// An older agent serves the lines before firing alone, and the incident says
		// the rest needs it upgraded rather than that logs can't be read (#979).
		agent := f.lastDocker
		agent.stop()
		waitConnected(t, f, agent.id.ServerID, false)
		agent.hello = func(h *agentv1.Hello) { h.ReadsLogWindows = false }
		agent.connect(t, f)
		older, err := read(b)
		if err != nil || older.GetLogState() != dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_AVAILABLE ||
			!older.GetLogsAfterNeedAgentUpdate() || older.GetServerId() != agent.id.ServerID || older.GetServerName() != "hz-1" {
			t.Fatalf("older agent's incident = state %v, after needs update %t, server %q %q, %v",
				older.GetLogState(), older.GetLogsAfterNeedAgentUpdate(), older.GetServerId(), older.GetServerName(), err)
		}
		if got := older.GetLogs(); len(got) != 20 || got[19].GetLine().GetText() != "line +0" {
			t.Fatalf("older agent's lines = %v", got)
		}
		agent.stop()
		waitConnected(t, f, agent.id.ServerID, false)
		agent.hello = nil
		agent.connect(t, f)
		if current, err := read(b); err != nil || current.GetLogsAfterNeedAgentUpdate() || len(current.GetLogs()) != 40 {
			t.Fatalf("upgraded agent's incident = after needs update %t, %d lines, %v", current.GetLogsAfterNeedAgentUpdate(), len(current.GetLogs()), err)
		}

		hold := aMember(t, f)
		for _, role := range []string{store.RoleDeveloper, store.RoleViewer} {
			hold(in(project, role))
			if _, err := read(b); connect.CodeOf(err) != connect.CodePermissionDenied {
				t.Errorf("project %s = %v, want permission denied", role, err)
			}
		}
	})
}
