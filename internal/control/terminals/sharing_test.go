// SPDX-License-Identifier: AGPL-3.0-only

package terminals

import (
	"context"
	"testing"
	"time"

	"connectrpc.com/connect"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/store"
)

func TestTerminalInvitationCannotBeAcceptedAfterExpiry(t *testing.T) {
	now := time.Now()
	term := &entry{id: "trm_test", shares: map[string]*share{
		"usr_viewer": {id: "invite", access: context.Background(), expires: now.Add(-time.Second)},
	}}
	handler := &Handler{terms: map[string]*entry{term.id: term}, now: func() time.Time { return now }}
	ctx := authapi.As(t.Context(), auth.Client{}, auth.Principal{
		User: store.User{ID: "usr_viewer"}, Session: store.Session{ID: "ses_test"},
	})
	_, err := handler.AcceptTerminal(ctx, connect.NewRequest(&dockwellv1.AcceptTerminalRequest{
		TerminalId: term.id, InvitationId: "invite",
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("accepting an expired invitation: %v", err)
	}
}
