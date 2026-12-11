// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// When a MongoDB service's first start exits with code 48 on an agent after
// finishing initialization, the agent starts it again, the change succeeds,
// the retry is persisted on both the change step (visible on app Deployments)
// and the app's Activity history inside the revision transaction (#1161).
func TestMongoDBFirstStartExit48RecordsEventInAppHistory(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	e := f.addDockerServer(t)
	e.Registry["mongo:8.0"] = dockertest.Image{
		Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes: []int{48},
		PrintsByStart: [][]string{{
			"MongoDB init process complete; ready for start up.",
			`{"t":{"$date":"2026-12-10T23:03:26.007+00:00"},"s":"E","c":"CONTROL","id":20568,"ctx":"initandlisten","msg":"Error setting up listener","attr":{"error":{"code":9001,"codeName":"SocketException","errmsg":"0.0.0.0:27017 :: caused by :: setup bind :: caused by :: Address already in use"}}}`,
			`{"t":{"$date":"2026-12-10T23:03:26.009+00:00"},"s":"I","c":"CONTROL","id":23138,"ctx":"initandlisten","msg":"Shutting down","attr":{"exitCode":48}}`,
		}},
	}
	c := changeClient(b, b.origin)
	ev := eventClient(b, b.origin)
	svc := dockwellv1connect.NewServiceServiceClient(b, b.origin, connect.WithProtoJSON())

	planned := propose(t, c, "Run MongoDB", &dockwellv1.Edit{
		Resource: &dockwellv1.ResourceRef{Name: "db"},
		Spec: &resourcev1.Spec{Kind: &resourcev1.Spec_Service{Service: &resourcev1.Service{
			Runs: &resourcev1.Service_App{App: &resourcev1.Container{
				Image:   "mongo:8.0",
				Restart: resourcev1.RestartPolicy_RESTART_POLICY_NO,
			}},
		}}},
	})
	applied := apply(t, c, planned)
	if applied.GetState() != dockwellv1.ChangeState_CHANGE_STATE_APPLIED {
		t.Fatalf("change ended %s: %s", applied.GetState(), applied.GetError())
	}
	var dbID string
	for _, r := range applied.GetPlan().GetResources() {
		if r.GetResource().GetKind() == "service" && r.GetResource().GetName() == "db" {
			dbID = r.GetId()
			break
		}
	}
	if dbID == "" {
		t.Fatal("applied plan has no db service ID")
	}

	// Verify the step progress on the service's Deployments history carries
	// the structured retry record.
	revs, err := svc.ListServiceRevisions(t.Context(), connect.NewRequest(&dockwellv1.ListServiceRevisionsRequest{Id: dbID}))
	if err != nil {
		t.Fatal(err)
	}
	var stepRetries []*dockwellv1.FirstStartRetry
	for _, rev := range revs.Msg.GetRevisions() {
		for _, step := range rev.GetChange().GetSteps() {
			if step.GetResourceId() == dbID {
				stepRetries = append(stepRetries, step.GetFirstStartRetries()...)
			}
		}
	}
	if len(stepRetries) != 1 || stepRetries[0].GetExitCode() != 48 || stepRetries[0].GetAttempt() != 1 {
		t.Fatalf("service revision step first_start_retries = %+v, want one retry with exit_code=48 attempt=1", stepRetries)
	}

	// Verify Activity history has exactly one structured retry event linked to
	// the originating change and server.
	got, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{ResourceId: dbID}))
	if err != nil {
		t.Fatal(err)
	}
	var matches []*dockwellv1.Event
	for _, item := range got.Msg.GetEvents() {
		if item.GetAction() == revision.ActionFirstStartRetried {
			matches = append(matches, item)
		}
	}
	if len(matches) != 1 {
		t.Fatalf("app history for %s has %d %s events, want 1: %v", dbID, len(matches), revision.ActionFirstStartRetried, got.Msg.GetEvents())
	}
	found := matches[0]
	if found.GetKind() != dockwellv1.EventKind_EVENT_KIND_CHANGE {
		t.Errorf("event kind = %v, want CHANGE", found.GetKind())
	}
	if s := found.GetSubject(); s == nil || s.GetId() != dbID || s.GetName() != "db" {
		t.Errorf("event subject = %+v, want id=%s name=db", s, dbID)
	}
	retry := found.GetFirstStartRetry()
	if retry == nil {
		t.Fatal("event missing structured first_start_retry payload")
	}
	if retry.GetChangeId() != applied.GetId() || retry.GetExitCode() != 48 || retry.GetAttempt() != 1 {
		t.Errorf("event first_start_retry = %+v, want change_id=%s exit_code=48 attempt=1", retry, applied.GetId())
	}
	if retry.GetServerId() == "" || retry.GetServerName() == "" {
		t.Errorf("event first_start_retry missing server identity: %+v", retry)
	}

	var stored store.Event
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.ListEvents(t.Context(), 50)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID == found.GetId() {
				stored = row
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	parsed, ok := revision.ReadFirstStartRetry(stored.Detail)
	if !ok {
		t.Fatalf("stored audit detail %q did not parse as structured FirstStartRetryEvent", stored.Detail)
	}
	if parsed.ChangeID != applied.GetId() || parsed.ExitCode != 48 || parsed.Attempt != 1 {
		t.Errorf("parsed audit detail = %+v, want change_id=%s exit_code=48 attempt=1", parsed, applied.GetId())
	}
}
