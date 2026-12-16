// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/volume"
)

func TestOlderAgentWithoutPreviewStorageIsRefused(t *testing.T) {
	volRef := resource.Ref{Kind: volume.Kind, Scope: "env_prv1", Name: "db-data"}
	id := "env_prv1:1:vol_1"
	volSpec := &resourcev1.Volume{StorageIdentity: id}
	errSent := errors.New("test sentinel: request reached wire")

	open := func(previewStorage bool, sent *int) *Session {
		a := NewAgents(resource.NewRegistry(&volume.Driver{}), slog.New(slog.DiscardHandler))
		return a.open("srv_1", "hz-1", &agentv1.Hello{
			Kinds:                []string{string(volume.Kind)},
			WritesReferences:     true,
			ReadsTakenReferences: true,
			PreviewStorage:       previewStorage,
		}, func(*agentv1.ConnectResponse) error {
			if sent != nil {
				*sent++
			}
			return errSent
		})
	}

	t.Run("old agent refused on plan create", func(t *testing.T) {
		sent := 0
		s := open(false, &sent)
		if s.PreviewStorage() {
			t.Fatal("PreviewStorage() = true on old agent")
		}
		_, err := s.Plan(t.Context(), []resource.Desired{{Ref: volRef, Spec: volSpec, StorageIdentity: id}})
		if !errors.Is(err, ErrOlderAgent) || !strings.Contains(err.Error(), "preview storage isolation") || !strings.Contains(err.Error(), "Update the agent") || sent != 0 {
			t.Fatalf("Plan on old agent = %v (sent=%d), want ErrOlderAgent with update fix", err, sent)
		}
	})

	t.Run("old agent refused on plan delete with storage identity", func(t *testing.T) {
		sent := 0
		s := open(false, &sent)
		_, err := s.Plan(t.Context(), []resource.Desired{{Ref: volRef, StorageIdentity: id}})
		if !errors.Is(err, ErrOlderAgent) || sent != 0 {
			t.Fatalf("Plan delete on old agent = %v (sent=%d), want ErrOlderAgent", err, sent)
		}
	})

	t.Run("old agent refused on apply", func(t *testing.T) {
		sent := 0
		s := open(false, &sent)
		err := s.Apply(t.Context(), resource.Step{Ref: volRef, Decision: resource.Decision{Action: resource.ActionDelete, StorageIdentity: id}}, nil)
		if !errors.Is(err, ErrOlderAgent) || sent != 0 {
			t.Fatalf("Apply on old agent = %v (sent=%d), want ErrOlderAgent", err, sent)
		}
	})

	t.Run("new agent with preview_storage reaches wire", func(t *testing.T) {
		sent := 0
		s := open(true, &sent)
		if !s.PreviewStorage() {
			t.Fatal("PreviewStorage() = false on capable agent")
		}
		_, err := s.Plan(t.Context(), []resource.Desired{{Ref: volRef, Spec: volSpec, StorageIdentity: id}})
		if errors.Is(err, ErrOlderAgent) || sent != 1 {
			t.Fatalf("Plan on capable agent = %v (sent=%d), want call sent to wire", err, sent)
		}
		err = s.Apply(t.Context(), resource.Step{Ref: volRef, Decision: resource.Decision{Action: resource.ActionDelete, StorageIdentity: id}}, nil)
		if errors.Is(err, ErrOlderAgent) || sent != 2 {
			t.Fatalf("Apply on capable agent = %v (sent=%d), want call sent to wire", err, sent)
		}
	})
}

func TestPreviewStorageAloneNeverDispatchesSeed(t *testing.T) {
	sent := 0
	a := NewAgents(resource.NewRegistry(&volume.Driver{}), slog.New(slog.DiscardHandler))
	s := a.open("srv_1", "hz", &agentv1.Hello{PreviewStorage: true}, func(*agentv1.ConnectResponse) error { sent++; return errors.New("unexpected dispatch") })
	d := &agentv1.DesiredResource{Restore: &agentv1.RestoreSource{PreviewSeed: &agentv1.PreviewSeedSource{}}}
	for _, c := range []*agentv1.Call{
		{Call: &agentv1.Call_Plan{Plan: &agentv1.PlanCall{Desired: []*agentv1.DesiredResource{d}}}},
		{Call: &agentv1.Call_Apply{Apply: &agentv1.ApplyCall{Desired: d}}},
	} {
		if _, err := s.call(t.Context(), c, 1, nil); !errors.Is(err, ErrOlderAgent) || sent != 0 {
			t.Fatalf("old agent: %d calls, %v", sent, err)
		}
	}
}

func TestPreviewSeedDowngradeStartsEmpty(t *testing.T) {
	a := NewAgents(resource.NewRegistry(&volume.Driver{}), slog.New(slog.DiscardHandler))
	var s *Session
	sent := 0
	s = a.open("srv_1", "hz", &agentv1.Hello{PreviewStorage: true}, func(msg *agentv1.ConnectResponse) error {
		c := msg.GetCall()
		sent++
		if needsPreviewSeed(c) || c.GetApply().GetStep().GetRestore() != nil || c.GetApply().GetDesired().GetRestore() != nil {
			t.Error("restore sent to downgraded agent")
		}
		s.deliver(&agentv1.CallResult{Id: c.GetId()})
		return nil
	})
	newDesired := func() *agentv1.DesiredResource {
		return &agentv1.DesiredResource{Resource: &dockwellv1.ResourceRef{Kind: "service"}, Restore: &agentv1.RestoreSource{PreviewSeed: &agentv1.PreviewSeedSource{}}}
	}
	newApply := func() *agentv1.Call {
		return &agentv1.Call{Call: &agentv1.Call_Apply{Apply: &agentv1.ApplyCall{Desired: newDesired(), Step: &dockwellv1.PlanStep{Action: dockwellv1.PlanAction_PLAN_ACTION_CREATE, Restore: &dockwellv1.RestorePlan{IntoNew: true}}}}}
	}
	result := ""
	ctx := resource.WithOutcome(t.Context(), func(o resource.Outcome) { result = o.PreviewSeedResult })
	plan := &agentv1.Call{Call: &agentv1.Call_Plan{Plan: &agentv1.PlanCall{Desired: []*agentv1.DesiredResource{newDesired()}}}}
	if _, err := s.call(ctx, plan, time.Second, nil); err != nil || plan.GetPlan().GetDesired()[0].GetRestore() != nil {
		t.Fatalf("plan: %v", err)
	}
	if _, err := s.call(ctx, newApply(), time.Second, nil); err != nil || sent != 2 || result != "update_agent" {
		t.Fatalf("apply: sent %d, %q, %v", sent, result, err)
	}
	ctx = resource.WithRestore(ctx, resource.RestoreSource{PreviewSeedRetry: true})
	if _, err := s.call(ctx, newApply(), time.Second, nil); !errors.Is(err, ErrOlderAgent) || sent != 2 {
		t.Fatalf("previously interrupted loader bypassed: %v", err)
	}
}
