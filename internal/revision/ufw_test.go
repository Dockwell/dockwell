// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"slices"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/firewall"
)

func TestUFWPlanSwitchesAfterInstallingAndBeforeRemovingRules(t *testing.T) {
	policy := resource.Ref{Kind: firewall.PolicyKind, Scope: "srv_test", Name: firewall.PolicyName}
	rule := resource.Ref{Kind: firewall.Kind, Scope: policy.Scope, Name: "ufw-001"}
	spec := &resourcev1.FirewallPolicy{DenyEverythingElse: true, UfwEvidence: "reviewed"}
	allow := &resourcev1.FirewallRule{Port: 2222}
	for _, undo := range []bool{false, true} {
		initial := []item{{ref: policy, spec: spec}, {ref: rule, spec: allow}}
		if undo {
			for i := range initial {
				initial[i].current, initial[i].spec = initial[i].spec, nil
			}
		}
		notes, err := reviewUFW(initial, undo)
		if err != nil || len(notes) != 1 {
			t.Fatalf("undo %v: notes %v, error %v", undo, notes, err)
		}
		reason := "ufw_takeover"
		if undo {
			reason = "ufw_restore"
		}
		if got := notes[0]; got.Reason != reason || got.Ref != policy || !got.Named || got.Message == "" {
			t.Fatalf("undo %v: want structured %q with text for API clients, got %+v", undo, reason, got)
		}
		want := []resource.Ref{rule, policy}
		if undo {
			slices.Reverse(want)
		}
		steps := []resource.Step{{Ref: want[1]}, {Ref: want[0]}}
		orderUFWSteps(steps, []*item{&initial[0], &initial[1]})
		if steps[0].Ref != want[0] || steps[1].Ref != want[1] {
			t.Fatalf("undo %v: got steps %v, want %v", undo, steps, want)
		}
	}
	if _, err := reviewUFW([]item{{ref: policy, current: spec}}, false); err == nil {
		t.Fatal("ordinary policy removal can unexpectedly change ufw ownership")
	}
	if _, err := reviewUFW([]item{{ref: policy, spec: spec}, {ref: resource.Ref{Kind: "server.host", Scope: policy.Scope}}}, false); err == nil {
		t.Fatal("allowed the ufw switch to be bundled with an unrelated change")
	}
}
