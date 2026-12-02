// SPDX-License-Identifier: AGPL-3.0-only

package fleet

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/store"
)

// ActionRename is the audit log's action for a person renaming a server.
const ActionRename = store.ActionServerRename

// ErrNameTaken is a name another server in the fleet has.
var ErrNameTaken = errors.New("another server has that name")

// Renaming is what the audit log keeps of a server's rename (ADR 0128).
type Renaming = store.ServerRenaming

// ReadRenaming reads a rename's detail, as the audit log keeps it.
func ReadRenaming(detail string) (Renaming, bool) {
	var r Renaming
	if err := json.Unmarshal([]byte(detail), &r); err != nil || r.Name == "" {
		return Renaming{}, false
	}
	return r, true
}

// Rename gives server name, which CheckServerName passed, and puts it on record
// with the name it had. Every watch hears of it at once. A name the server has
// already changes nothing. It returns the server and the name it had.
func (h *Hub) Rename(ctx context.Context, server, name string, by Setting) (*dockwellv1.Server, string, error) {
	h.mu.Lock()
	_, known := h.servers[server]
	h.mu.Unlock()
	if !known {
		return nil, "", fmt.Errorf("server %s: %w", server, ErrNotFound)
	}
	var was string
	err := h.db.Update(ctx, func(tx *store.Tx) error {
		all, err := tx.ListServers(ctx)
		if err != nil {
			return err
		}
		for i := range all {
			s := &all[i]
			switch {
			case s.RevokedAt != nil:
			case s.ID == server:
				was = s.Name
			case s.Name == name:
				return fmt.Errorf("%w: %s", ErrNameTaken, name)
			}
		}
		if was == "" {
			return fmt.Errorf("server %s: %w", server, ErrNotFound)
		}
		if was == name {
			return nil
		}
		if err := tx.RenameServer(ctx, server, name); err != nil {
			if errors.Is(err, store.ErrConflict) {
				return fmt.Errorf("%w: %s", ErrNameTaken, name)
			}
			return err
		}
		detail, err := json.Marshal(Renaming{Name: name, Previous: was})
		if err != nil {
			return err
		}
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: h.now(), Actor: by.Actor, Action: ActionRename, Subject: server, Target: server, Surface: by.Surface, Detail: string(detail),
		})
	})
	if errors.Is(err, store.ErrNotFound) {
		return nil, "", fmt.Errorf("server %s: %w", server, ErrNotFound)
	}
	if err != nil {
		return nil, "", err
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	l, ok := h.servers[server]
	if !ok {
		return nil, "", fmt.Errorf("server %s: %w", server, ErrNotFound)
	}
	if l.srv.Name != name {
		l.srv.Name = name
		h.notifyLocked(server, false)
	}
	return h.toProtoLocked(server, l, false), was, nil
}
