// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

type dockerPlanner struct {
	resource.Agent
	calls *int
}

func (p dockerPlanner) DockerUpgrade(_ context.Context, _ resource.Ref, q *agentv1.UpgradeDocker) (*v1.HostDockerUpgrade, error) {
	*p.calls++
	return &v1.HostDockerUpgrade{Control: q.Control, To: "27.5.1", Transaction: &v1.PackageInstall{Packages: []*v1.PackageUpdate{{Name: "docker-ce", Available: "27.5.1"}}}}, nil
}

func TestDockerDrainUnavailable(t *testing.T) {
	h, _, f, _ := engineWith(t, store.SQLite, 2)
	var calls int
	for _, s := range f {
		s.agent = dockerPlanner{s.agent, &calls}
	}
	ctx := AsDockwell(t.Context())
	req := connect.NewRequest(&v1.PlanDockerUpgradeRequest{ServerIds: []string{"srv_1", "srv_2"}, CheckDrain: true})
	r, err := h.PlanDockerUpgrade(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 0 {
		t.Fatalf("check_drain simulated %d package transactions", calls)
	}
	if r.Msg.CanDrain || r.Msg.Change != nil {
		t.Fatalf("unexpected preview: %v", r.Msg)
	}
	req.Msg.CheckDrain = false
	req.Msg.Drain = true
	if _, err := h.PlanDockerUpgrade(ctx, req); connect.CodeOf(err) != connect.CodeFailedPrecondition || !strings.Contains(err.Error(), "outside this upgrade") {
		t.Fatalf("drain without another server: %v", err)
	}
	req.Msg.Rollout = &v1.FleetRollout{PerPool: proto.Uint32(0)}
	if _, err := h.PlanDockerUpgrade(ctx, req); connect.CodeOf(err) != connect.CodeInvalidArgument || !strings.Contains(err.Error(), "per pool") {
		t.Fatalf("zero limit: %v", err)
	}
}

func TestRebootAvailabilityOnOneServer(t *testing.T) {
	h, _, _, db := engineWith(t, store.SQLite, 1)
	ctx := t.Context()
	const domain = "shop.example.com"
	if err := db.View(ctx, func(tx *store.Tx) error {
		set, err := h.targetsOf(ctx, tx, []string{"srv_1"}, "", &v1.FleetRollout{AcceptDowntime: []string{domain}}, "reboot")
		if err != nil {
			return err
		}
		if set.rollout == nil || len(set.rollout.AcceptDowntime) != 1 || set.rollout.AcceptDowntime[0] != domain {
			t.Fatalf("lost downtime choice: %+v", set.rollout)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	note := &v1.PlanNote{Reason: "docker_ingress_accepted", Names: []string{domain}}
	p := planProto(&revision.Record{Plan: &revision.Plan{Servers: []revision.ServerPlan{{
		Server: "srv_1", Availability: []*v1.PlanNote{note}, Steps: []resource.Step{
			{Ref: resource.Ref{Kind: "service", Name: "web"}},
			{Ref: resource.Ref{Kind: "server.host", Name: "host"}, Decision: resource.Decision{Reboot: &resource.Reboot{}}},
		},
	}}}})
	steps := p.Servers[0].Steps
	if len(steps[0].Availability) != 0 || len(steps[1].Availability) != 1 || !proto.Equal(steps[1].Availability[0], note) {
		t.Fatal(steps)
	}
}

func TestStopAuditsDecision(t *testing.T) {
	h, _, _, db := engineWith(t, store.SQLite, 1)
	ctx := AsDockwell(t.Context())
	const id = "chg_gated"
	plan, err := json.Marshal(revision.Plan{WaveRules: 2})
	if err != nil {
		t.Fatal(err)
	}
	progress, err := json.Marshal(revision.Progress{Steps: []revision.StepProgress{{
		Server: "srv_1", Ref: resource.Ref{Kind: host.Kind, Scope: "srv_1", Name: host.Name},
		State: revision.StepWaiting, DockerUpgrade: &v1.DockerUpgradeProgress{Phase: "gate"},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.CreateChange(ctx, store.Change{ID: id, Plan: plan, State: store.ChangeApplying, CreatedAt: time.Now(), Summary: "Reboot", Actor: revision.SystemActor}); err != nil {
			return err
		}
		return tx.SetChangeProgress(ctx, id, progress)
	}); err != nil {
		t.Fatal(err)
	}
	r, err := h.ManageDockerUpgrade(ctx, connect.NewRequest(&v1.ManageDockerUpgradeRequest{Id: id, ServerId: "srv_1", Action: "stop"}))
	if err != nil || r.Msg.Change.State != v1.ChangeState_CHANGE_STATE_FAILED {
		t.Fatalf("stop: %v %v", r, err)
	}
	if err := db.View(ctx, func(tx *store.Tx) error {
		events, err := tx.ListEvents(ctx, 10)
		if !slices.ContainsFunc(events, func(e store.Event) bool {
			return e.Subject == id && e.Action == "docker_upgrade.manage" && e.Target == "srv_1" && e.Detail == "stop"
		}) {
			t.Errorf("missing stop event: %v", events)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
