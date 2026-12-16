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

// KeptPreviews reads the last authenticated preview state for this server.
func (s *Store) KeptPreviews() ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	path := filepath.Join(s.dir, "previews.sealed")
	r, _, err := s.read(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if errors.Is(err, errDamaged) || err == nil && r.Ref != previewsRef {
		s.putAside(path, errDamaged)
		return nil, nil
	}
	return r.Spec, err
}
