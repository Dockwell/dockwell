// SPDX-License-Identifier: AGPL-3.0-only

package connections

import (
	"context"
	"fmt"
	"sync"
)

// PreviewCredential describes one per-preview credential issued through an
// integration (ADR 0099, ADR 0139). Its Ref is recorded on preview_resources
// provenance and revoked automatically when the preview tears down.
type PreviewCredential struct {
	Ref   string
	Parts map[string]string
}

// PreviewCredentialProvider issues and revokes scoped credentials for one
// integration kind or connection.
type PreviewCredentialProvider interface {
	IssuePreviewCredential(ctx context.Context, connectionName, previewEnvID string, generation uint32) (PreviewCredential, error)
	RevokePreviewCredential(ctx context.Context, credentialRef string) error
}

// PreviewCredentials manages per-preview integration credentials across
// registered integration providers and routes teardown revocation calls
// verified against engine-written provenance (ADR 0099, ADR 0139).
type PreviewCredentials struct {
	mu        sync.RWMutex
	providers map[string]PreviewCredentialProvider
}

// NewPreviewCredentials returns an empty per-preview credential registry.
func NewPreviewCredentials() *PreviewCredentials {
	return &PreviewCredentials{providers: map[string]PreviewCredentialProvider{}}
}

// Register binds a provider for connectionName (or "*" for a default provider).
func (m *PreviewCredentials) Register(connectionName string, p PreviewCredentialProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.providers == nil {
		m.providers = map[string]PreviewCredentialProvider{}
	}
	m.providers[connectionName] = p
}

// Issue mints a scoped per-preview integration credential for connectionName if
// a provider is registered. Returns ok=false when the connection is pasted and
// uses its shared credentials directly.
func (m *PreviewCredentials) Issue(ctx context.Context, connectionName, previewEnvID string, generation uint32) (string, bool, error) {
	if m == nil {
		return "", false, nil
	}
	m.mu.RLock()
	p := m.providers[connectionName]
	if p == nil {
		p = m.providers["*"]
	}
	m.mu.RUnlock()
	if p == nil {
		return "", false, nil
	}
	cred, err := p.IssuePreviewCredential(ctx, connectionName, previewEnvID, generation)
	if err != nil {
		return "", false, fmt.Errorf("can't issue preview credential for %s: %w", connectionName, err)
	}
	return cred.Ref, true, nil
}

// Revoke revokes one per-preview integration credential identified by its
// provenance credentialRef during preview teardown.
func (m *PreviewCredentials) Revoke(ctx context.Context, connectionName, credentialRef string) error {
	if m == nil || credentialRef == "" {
		return nil
	}
	m.mu.RLock()
	p := m.providers[connectionName]
	if p == nil {
		p = m.providers["*"]
	}
	m.mu.RUnlock()
	if p == nil {
		return fmt.Errorf("no integration provider registered to revoke preview credential %s for %s", credentialRef, connectionName)
	}
	if err := p.RevokePreviewCredential(ctx, credentialRef); err != nil {
		return fmt.Errorf("can't revoke preview credential %s for %s: %w", credentialRef, connectionName, err)
	}
	return nil
}
