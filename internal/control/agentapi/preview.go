// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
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
