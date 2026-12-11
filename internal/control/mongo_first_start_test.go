// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"strings"
	"testing"

	"connectrpc.com/connect"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// When a MongoDB service's first start exits with code 48 on an agent, the
// agent starts it again, the change succeeds, and the retry is recorded as an
// event in the app's history in plain words (#1161).
func TestMongoDBFirstStartExit48RecordsEventInAppHistory(t *testing.T) {
	t.Parallel()
	f := startFull(t, store.SQLite, nil)
	b := signedIn(t, f)
	e := f.addDockerServer(t)
	e.Registry["mongo:8.0"] = dockertest.Image{
		Config:    docker.Config{Entrypoint: []string{"docker-entrypoint.sh"}, Cmd: []string{"mongod"}},
		ExitCodes: []int{48},
	}
	c := changeClient(b, b.origin)
	ev := eventClient(b, b.origin)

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

	got, err := ev.ListEvents(t.Context(), connect.NewRequest(&dockwellv1.ListEventsRequest{ResourceId: dbID}))
	if err != nil {
		t.Fatal(err)
	}
	var found *dockwellv1.Event
	for _, item := range got.Msg.GetEvents() {
		if item.GetAction() == revision.ActionFirstStartRetried {
			found = item
			break
		}
	}
	if found == nil {
		t.Fatalf("app history for %s has no %s event: %v", dbID, revision.ActionFirstStartRetried, got.Msg.GetEvents())
	}
	if found.GetKind() != dockwellv1.EventKind_EVENT_KIND_CHANGE {
		t.Errorf("event kind = %v, want CHANGE", found.GetKind())
	}
	if s := found.GetSubject(); s == nil || s.GetId() != dbID || s.GetName() != "db" {
		t.Errorf("event subject = %+v, want id=%s name=db", s, dbID)
	}

	var detail string
	if err := f.store.View(t.Context(), func(tx *store.Tx) error {
		rows, err := tx.ListEvents(t.Context(), 50)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if row.ID == found.GetId() {
				detail = row.Detail
				break
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "code 48") || !strings.Contains(detail, "started it again") {
		t.Errorf("audit detail = %q, want plain words explaining code 48 retry", detail)
	}
}
