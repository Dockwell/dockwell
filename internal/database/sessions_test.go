// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"strings"
	"testing"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// A user whose server of an app was marked compromised has its sessions ended with
// its new password, on PostgreSQL in this slice (ADR 0134).
func TestANewPasswordEndsTheUsersSessions(t *testing.T) {
	pg := Of(dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL)
	if got := pg.endSessions("blog"); !strings.Contains(got, "pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = 'blog'") {
		t.Fatalf("PostgreSQL: %q", got)
	}
	if got := Of(dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL).endSessions("blog"); got != "" {
		t.Fatalf("MySQL waits for its slice: %q", got)
	}
}
