// SPDX-License-Identifier: AGPL-3.0-only

package changes

import (
	"fmt"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// A fleet action over 200 servers, as a list of them sends it, holds its waves by
// name, one resource with its host step and how it went in brief: a small part of
// the change in full, with no step and no server's steps (the re-check's M4).
func TestAFleetActionRowIsSmallForALargeFleet(t *testing.T) {
	const servers = 200
	c := &dockwellv1.Change{Id: "chg_1", Summary: "Reboot the fleet", Plan: &dockwellv1.Plan{Rollout: &dockwellv1.PlanRollout{}}}
	var wave *dockwellv1.RolloutWave
	for i := range servers {
		id, name := fmt.Sprintf("srv_%03d", i), fmt.Sprintf("web-%03d", i)
		if i%25 == 0 {
			wave = &dockwellv1.RolloutWave{}
			c.Plan.Rollout.Waves = append(c.Plan.Rollout.Waves, wave)
		}
		wave.ServerIds, wave.ServerNames = append(wave.ServerIds, id), append(wave.ServerNames, name)
		ref := &dockwellv1.ResourceRef{Kind: "server.host", Scope: id, Name: "host"}
		c.Plan.Resources = append(c.Plan.Resources, &dockwellv1.PlannedResource{
			Id: "res_" + id, Resource: ref, Action: dockwellv1.PlanAction_PLAN_ACTION_UPDATE, Servers: []string{id},
			Reboot: &dockwellv1.HostReboot{}, Changes: []*dockwellv1.FieldChange{{Path: "boot", From: "a", To: "b"}},
		})
		c.Plan.Servers = append(c.Plan.Servers, &dockwellv1.ServerPlan{
			ServerId: id, ServerName: name,
			Steps: []*dockwellv1.PlanStep{{ResourceId: "res_" + id, Resource: ref, Action: dockwellv1.PlanAction_PLAN_ACTION_UPDATE}},
		})
		state := dockwellv1.StepState_STEP_STATE_DONE
		if i == 7 {
			state = dockwellv1.StepState_STEP_STATE_FAILED
		} else if i > 100 {
			state = dockwellv1.StepState_STEP_STATE_SKIPPED
		}
		c.Steps = append(c.Steps, &dockwellv1.StepProgress{
			ServerId: id, ResourceId: "res_" + id, Resource: ref, State: state,
			Message: "Rebooting " + name + " and waiting for it to connect from another boot", Detail: "the agent said what it did",
		})
	}
	full := proto.Size(c)
	FleetActionRow(c)
	row := proto.Size(c)
	t.Logf("a fleet action over %d servers: %d bytes in full, %d as a row", servers, full, row)
	if row*5 > full || row > 12<<10 {
		t.Errorf("a row is %d bytes of the change's %d, want under a fifth and under 12 KiB", row, full)
	}
	if len(c.GetSteps()) != 0 || len(c.GetPlan().GetServers()) != 0 || len(c.GetPlan().GetResources()) != 1 {
		t.Errorf("a row holds %d steps, %d servers' plans and %d resources, want none, none and one",
			len(c.GetSteps()), len(c.GetPlan().GetServers()), len(c.GetPlan().GetResources()))
	}
	if r := c.GetPlan().GetResources()[0]; r.GetReboot() == nil || len(r.GetChanges()) != 0 {
		t.Errorf("the row's resource: %v, want its reboot alone", r)
	}
	if n := len(c.GetPlan().GetRollout().GetWaves()); n != 8 || c.GetPlan().GetRollout().GetWaves()[0].GetServerNames()[0] != "web-000" {
		t.Errorf("the row's waves: %d, want 8 with each server by name", n)
	}
	went := c.GetFleetAction()
	if went.GetSteps() != servers || went.GetStepsDone() != 100 || !slices.Equal(went.GetFailedServers(), []string{"web-007"}) {
		t.Errorf("how it went: %v, want 200 steps, 100 done, web-007 failed", went)
	}

	// With no waves, its servers by name stay, without their steps.
	one := &dockwellv1.Change{Plan: &dockwellv1.Plan{Servers: []*dockwellv1.ServerPlan{{ServerId: "srv_1", ServerName: "web-1", Steps: []*dockwellv1.PlanStep{{}}}}}}
	FleetActionRow(one)
	if s := one.GetPlan().GetServers(); len(s) != 1 || s[0].GetServerName() != "web-1" || len(s[0].GetSteps()) != 0 {
		t.Errorf("a set of one's servers: %v", s)
	}
}
