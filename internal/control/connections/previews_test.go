// SPDX-License-Identifier: AGPL-3.0-only

package connections

import (
	"context"
	"testing"
)

type stubCredProvider struct {
	revoked []string
}

func (s *stubCredProvider) IssuePreviewCredential(_ context.Context, connName, previewEnvID string, _ uint32) (PreviewCredential, error) {
	return PreviewCredential{Ref: "pcred_" + connName + "_" + previewEnvID}, nil
}

func (s *stubCredProvider) RevokePreviewCredential(_ context.Context, ref string) error {
	s.revoked = append(s.revoked, ref)
	return nil
}

func TestPreviewCredentialsIssueAndRevoke(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	mgr := NewPreviewCredentials()

	// Unregistered connection (pasted credentials) returns ok=false cleanly.
	if ref, ok, err := mgr.Issue(ctx, "pasted", "env_1", 1); err != nil || ok || ref != "" {
		t.Fatalf("unregistered Issue = (%q, %v, %v), want empty/false/nil", ref, ok, err)
	}

	stub := &stubCredProvider{}
	mgr.Register("assets", stub)
	ref, ok, err := mgr.Issue(ctx, "assets", "env_1", 1)
	if err != nil || !ok || ref != "pcred_assets_env_1" {
		t.Fatalf("registered Issue = (%q, %v, %v)", ref, ok, err)
	}
	if err := mgr.Revoke(ctx, "assets", ref); err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if len(stub.revoked) != 1 || stub.revoked[0] != ref {
		t.Fatalf("revoked = %v, want [%s]", stub.revoked, ref)
	}
}
