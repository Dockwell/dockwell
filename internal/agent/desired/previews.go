// SPDX-License-Identifier: AGPL-3.0-only

package desired

import (
	"errors"
	"io/fs"
	"path/filepath"

	"github.com/dockwell/dockwell/internal/resource"
)

// The authority to start a stopped container must be bound to this server
// and protected against edits just like a kept service.
var previewsRef = resource.Ref{Kind: "preview.sleep", Name: "previews"}

// KeepPreviews seals and durably replaces this server’s preview state.
func (s *Store) KeepPreviews(data []byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, err := s.seal(previewsRef, sealed{Spec: data})
	if err != nil {
		return err
	}
	return writeDurably(filepath.Join(s.dir, "previews.sealed"), b)
}

// KeptPreviews distinguishes a damaged record from a server that never
// had previews. Only the former needs to reconstruct sleeping routes.
func (s *Store) KeptPreviews() (data []byte, damaged bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.dir, "previews.sealed")
	r, _, err := s.read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, false, nil
	}
	if errors.Is(err, errDamaged) || err == nil && (r.Ref != previewsRef || len(r.Spec) == 0) {
		s.putAside(path, errDamaged)
		return nil, true, nil
	}
	return r.Spec, false, err
}

// DiscardPreviews quarantines authenticated state that cannot be decoded.
func (s *Store) DiscardPreviews(why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.putAside(filepath.Join(s.dir, "previews.sealed"), why)
}
