// SPDX-License-Identifier: AGPL-3.0-only

package control

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	agentupdates "github.com/dockwell/dockwell/internal/agent/updates"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

type schedulePlanAgent struct {
	agentupdates.ScheduleDriver
	evidence atomic.Value
}

// Transition simulates the live agent evidence behind the schedule's plan.
func (a *schedulePlanAgent) Transition(_ context.Context, ref resource.Ref, _ proto.Message) (resource.Step, error) {
	step := resource.Step{Ref: ref, Changes: []resource.Change{
		{Path: "update_time", Op: resource.OpModified, From: "06:00", To: "03:00"},
	}}
	step.Action = resource.ActionCreate
	step.UpdateScheduleEvidence, _ = a.evidence.Load().(string)
	step.UpdateSchedule = &v1.UpdateScheduleReview{ServerTimeZone: "UTC"}
	return step, nil
}

func TestSchedulePlanNeedsAPasskeyAndBindsTheAgentEvidence(t *testing.T) {
	t.Parallel()
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		f := startFull(t, backend, nil)
		b := signedIn(t, f)
		driver := &schedulePlanAgent{}
		driver.evidence.Store("before")
		server := f.addNamedServerWith(t, "utc-host", driver)
		client := changeClient(b, b.origin)
		body := &v1.ProposeChangeRequest{
			Edits: []*v1.Edit{{
				Resource: &v1.ResourceRef{Kind: "updates.schedule", Name: "default", Scope: server.id.ServerID},
				Spec: &spec.Spec{Kind: &spec.Spec_AutomaticUpdateSchedule{AutomaticUpdateSchedule: &spec.AutomaticUpdateSchedule{
					UpdateTime: "03:00",
				}}},
			}},
		}
		wrongKind := proto.CloneOf(body)
		wrongKind.Edits[0].Resource.Kind = "server.host"
		wrongSpec := proto.CloneOf(body)
		wrongSpec.Edits[0].Spec = nil
		for _, invalid := range []*v1.ProposeChangeRequest{wrongKind, wrongSpec} {
			if _, err := client.ProposeChange(t.Context(), connect.NewRequest(invalid)); err == nil || !strings.Contains(err.Error(), "needs a summary") {
				t.Fatalf("a mismatched schedule edit bypassed the summary requirement: %v", err)
			}
		}
		proposal, err := client.ProposeChange(t.Context(), connect.NewRequest(body))
		if err != nil {
			t.Fatal(err)
		}
		change := proposal.Msg.GetChange()
		plan := change.GetPlan()
		if !plan.GetHostAccess() || change.GetSummary() != "Change automatic updates on utc-host" {
			t.Fatalf("schedule plan = %v", change)
		}
		if got := plan.GetResources()[0].GetChanges(); len(got) != 1 || got[0].GetFrom() != "06:00" {
			t.Fatalf("plan lost the native time: %v", got)
		}
		if len(plan.GetNotes()) != 0 {
			t.Fatalf("update-only schedule claims a reboot change: %v", plan.GetNotes())
		}
		fingerprint := plan.GetFingerprint()
		if got := reasonOf(askedBy(t, client, change, fingerprint)); got != "needs_step_up" {
			t.Fatalf("without a passkey: %s", got)
		}
		token := createToken(t, b, v1.TokenScope_TOKEN_SCOPE_READ_WRITE)
		script := changeClient(bearer{token: token, rt: b.client.Transport}, b.origin)
		if got := reasonOf(askedBy(t, script, change, fingerprint)); got != "needs_session" {
			t.Fatalf("apply by token: %s", got)
		}
		driver.evidence.Store("after")
		proof := stepUpFor(t, b, v1.StepUpAction_STEP_UP_ACTION_APPLY_ROOT_CHANGE, change.GetId())
		_, err = client.ApplyChange(t.Context(), connect.NewRequest(&v1.ApplyChangeRequest{
			Id: change.GetId(), Fingerprint: fingerprint, Proof: proof,
		}))
		if got := reasonOf(err); got != "plan_changed" {
			t.Fatalf("after the agent's evidence changed: %v", err)
		}
	})
}
