// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"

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
