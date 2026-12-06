// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"log/slog"
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

func TestToolboxPlanCannotChangeSecretBinding(t *testing.T) {
	ref := resource.Ref{Kind: "server.host", Scope: "srv_server", Name: "host"}
	op := &v1.HostToolboxOperation{Operation: &v1.HostToolboxOperation_Service{Service: &v1.ToolboxService{
		Environment: []*v1.ToolboxBinding{{Name: "KEY", EnvironmentId: "env_1", Source: "worker", Secret: true, Revision: 1}},
	}}}
	ask := &v1.HostToolboxPlan{Operation: op, ChangeId: "chg_change"}
	want := resource.Desired{Ref: ref, Toolbox: ask}
	plan := proto.CloneOf(ask)
	plan.Evidence = strings.Repeat("a", 64)
	got := resource.Step{Ref: ref, Decision: resource.Decision{Action: resource.ActionUpdate, Toolbox: (*resource.ToolboxPlan)(plan)}}
	if err := checkToolboxPlan(want, got); err != nil {
		t.Fatal(err)
	}
	plan.GetOperation().GetService().GetEnvironment()[0].EnvironmentId = "env_2"
	if err := checkToolboxPlan(want, got); err == nil {
		t.Fatal("an agent may not pick a different environment's secrets")
	}
	if err := checkToolboxPlan(resource.Desired{Ref: ref}, got); err == nil {
		t.Fatal("an agent may not turn an unrelated plan into a toolbox operation")
	}
}

// Applying a host toolbox time zone change expires the server's cached updates
// read so GetServerUpdates picks up the new server_time_zone immediately (#1073 N2).
func TestApplyingHostToolboxTimeZoneExpiresUpdatesCache(t *testing.T) {
	a := NewAgents(resource.NewRegistry(), slog.New(slog.DiscardHandler))
	var session *Session
	session = a.open("srv_1", "hz-1", &agentv1.Hello{HostToolbox: true}, func(msg *agentv1.ConnectResponse) error {
		call := msg.GetCall()
		go session.deliver(&agentv1.CallResult{Id: call.GetId(), Result: &agentv1.CallResult_Apply{Apply: &agentv1.ApplyResult{}}})
		return nil
	})
	ref := resource.Ref{Kind: "server.host", Scope: "srv_1", Name: "host"}

	_, before := a.Installing("srv_1")

	// A non-timeZone toolbox operation leaves the updates cache version unchanged.
	swapStep := resource.Step{
		Ref: ref,
		Decision: resource.Decision{
			Action: resource.ActionUpdate,
			Toolbox: (*resource.ToolboxPlan)(&v1.HostToolboxPlan{
				ChangeId:  "chg_swap",
				Operation: &v1.HostToolboxOperation{Operation: &v1.HostToolboxOperation_Swappiness{Swappiness: 30}},
			}),
		},
	}
	if err := session.applyHostToolbox(t.Context(), swapStep); err != nil {
		t.Fatalf("apply swappiness: %v", err)
	}
	if _, afterSwap := a.Installing("srv_1"); afterSwap != before {
		t.Fatalf("swappiness changed updates cache version from %d to %d", before, afterSwap)
	}

	// A timeZone operation bumps the updates cache version.
	tzStep := resource.Step{
		Ref: ref,
		Decision: resource.Decision{
			Action: resource.ActionUpdate,
			Toolbox: (*resource.ToolboxPlan)(&v1.HostToolboxPlan{
				ChangeId:  "chg_tz",
				Operation: &v1.HostToolboxOperation{Operation: &v1.HostToolboxOperation_TimeZone{TimeZone: "Asia/Shanghai"}},
			}),
		},
	}
	if err := session.applyHostToolbox(t.Context(), tzStep); err != nil {
		t.Fatalf("apply time zone: %v", err)
	}
	if _, afterTZ := a.Installing("srv_1"); afterTZ != before+1 {
		t.Fatalf("time zone change updates cache version = %d, want %d", afterTZ, before+1)
	}
}
