// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource"
)

// PreviewStorage reports whether the agent supports preview storage identity,
// verified immediate removal, and exact preview container mounts (ADR 0139).
func (s *Session) PreviewStorage() bool { return s.previewStorage }

// PreviewStorage reports whether server's currently connected agent advertises
// Hello.preview_storage (ADR 0139).
func (a *Agents) PreviewStorage(server string) bool {
	s, ok := a.Session(server)
	return ok && s.PreviewStorage()
}

func needsPreviewStorage(storageIdentity string, spec proto.Message) bool {
	if storageIdentity != "" {
		return true
	}
	switch s := spec.(type) {
	case *resourcev1.Volume:
		return s.GetStorageIdentity() != ""
	case *resourcev1.Service:
		return s.GetPreview()
	case *resourcev1.Route:
		return s.GetPreview()
	}
	return false
}

// PreviewSanitizedSeed is separate from storage isolation: earlier agents
// restore catalog dumps with their original accounts intact.
func (a *Agents) PreviewSanitizedSeed(server string) bool {
	s, ok := a.Session(server)
	return ok && s.previewSanitizedSeed
}

func needsPreviewSeed(c *agentv1.Call) bool {
	for _, d := range c.GetPlan().GetDesired() {
		if d.GetRestore().GetPreviewSeed() != nil {
			return true
		}
	}
	return c.GetApply().GetDesired().GetRestore().GetPreviewSeed() != nil
}

// planOrStartEmpty handles an agent downgrade after approval, including a
// session move. Remove both halves of the restore before the call can go on
// the wire. A possibly interrupted load needs the sanitizer, even on retry.
func (s *Session) planOrStartEmpty(ctx context.Context, call *agentv1.Call) bool {
	if !s.previewStorage {
		return false
	}
	if plan := call.GetPlan(); plan != nil {
		for _, d := range plan.GetDesired() {
			if d.GetRestore().GetPreviewSeed() != nil {
				if d.GetResource().GetKind() != "service" {
					return false
				}
				d.Restore = nil
			}
		}
		return true
	}
	a := call.GetApply()
	src, _ := resource.RestoreOf(ctx)
	if src.PreviewSeedRetry || a.GetDesired().GetResource().GetKind() != "service" || a.GetStep().GetAction() != dockwellv1.PlanAction_PLAN_ACTION_CREATE || !a.GetStep().GetRestore().GetIntoNew() {
		return false
	}
	a.Desired.Restore = nil
	a.Step.Restore = nil
	resource.Report(ctx, resource.Outcome{PreviewSeedResult: "update_agent"})
	return true
}

// OnPreviewSleep receives full snapshots on hello and on runtime changes.
func (a *Agents) OnPreviewSleep(fn func(*Session, *agentv1.PreviewSleep)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.previewReport = fn
}

func (a *Agents) reportPreviews(s *Session, r *agentv1.PreviewSleep) {
	a.mu.Lock()
	fn := a.previewReport
	a.mu.Unlock()
	if fn != nil && r != nil && s.previewSleep {
		fn(s, r)
	}
}

// PreviewServer identifies the authenticated reporting server.
func (s *Session) PreviewServer() string { return s.server }

// SupportsPreviewSleep reports whether the agent can wake previews locally.
func (s *Session) SupportsPreviewSleep() bool { return s.previewSleep }

// AllocatePreviews replaces the budgets the server uses for wake admission.
func (s *Session) AllocatePreviews(ctx context.Context, a *agentv1.PreviewAllocations) (*agentv1.PreviewSleep, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_PreviewAllocations{PreviewAllocations: a}}, 30*time.Second, nil)
	if err == nil {
		s.mu.Lock()
		s.hasPreviews = len(r.GetPreviewSleep().GetPreviews()) > 0
		s.mu.Unlock()
	}
	return r.GetPreviewSleep(), err
}

// PreviewPower requests a manual sleep or wake and returns the resulting snapshot.
func (s *Session) PreviewPower(ctx context.Context, env string, asleep, startStopped bool) (*agentv1.PreviewSleep, error) {
	cmd := &agentv1.PreviewPowerCall{EnvironmentId: env, Asleep: asleep, StartStopped: startStopped}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_PreviewPower{PreviewPower: cmd}}, 2*time.Minute, nil)
	return r.GetPreviewSleep(), err
}

// HasPreviews reports whether the last sync left previews on this server.
func (s *Session) HasPreviews() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hasPreviews
}

// PreviewSequence returns the latest report applied on this stream.
func (s *Session) PreviewSequence() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.previewSequence
}

// SawPreviewSequence records a committed snapshot on this stream.
func (s *Session) SawPreviewSequence(n uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.previewSequence = n
}
