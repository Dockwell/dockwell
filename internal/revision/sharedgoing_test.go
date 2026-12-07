// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"strings"
	"testing"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// A server kept in a project of its own takes the first free name after its own,
// cut short before its number when that would pass the 63 characters a project's
// name may have, and never ending in a dash.
func TestAKeptServersProjectNameStaysAName(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("a", 63)
	dashed := strings.Repeat("a", 60) + "-bb"
	for _, c := range []struct {
		name  string
		taken []string
		want  string
	}{
		{"db", nil, "db"},
		{"db", []string{"db"}, "db-2"},
		{"db", []string{"db", "db-2"}, "db-3"},
		{"db-2", []string{"db-2"}, "db-2-2"},
		{long, []string{long}, strings.Repeat("a", 61) + "-2"},
		{long[:62], []string{long[:62]}, strings.Repeat("a", 61) + "-2"},
		{dashed, []string{dashed}, strings.Repeat("a", 60) + "-2"},
	} {
		g := &going{projects: map[string]bool{}}
		for _, p := range c.taken {
			g.projects[p] = true
		}
		got := g.freeProject(c.name)
		if got != c.want || resource.CheckLabel("project", got, "shop") != nil {
			t.Errorf("freeProject(%q) with %v taken = %q, want %q", c.name, c.taken, got, c.want)
		}
		if !g.projects[got] {
			t.Errorf("freeProject(%q) didn't take %q", c.name, got)
		}
	}
}

// A kept server's move never changes what the same change deletes: that's refused,
// in words a person reads, with no IDs; a move onto what's only changed goes ahead.
func TestAMoveNeverUndoesADeletion(t *testing.T) {
	t.Parallel()
	project := resource.Ref{Kind: "project", Scope: "org_01EXAMPLE", Name: "blog"}
	server := resource.Ref{Kind: serviceKind, Scope: "env_01EXAMPLE", Name: "db"}
	link := resource.Ref{Kind: linkKind, Scope: "env_01EXAMPLE", Name: "db"}
	changed := Edit{Ref: link, Spec: &resourcev1.Link{Service: "db"}}

	err := undoesDeletion(project, server, Edit{Ref: link}, changed)
	if err == nil {
		t.Fatal("a move that changes what's deleted went ahead")
	}
	if msg := err.Error(); strings.Contains(msg, "org_") || strings.Contains(msg, "env_") ||
		!strings.Contains(msg, "project blog can't keep db") || !strings.Contains(msg, "changes link db, which this change deletes") {
		t.Errorf("the refusal reads %q", msg)
	}
	if err := undoesDeletion(project, server, changed, changed); err != nil {
		t.Errorf("a move onto what's only changed = %v", err)
	}
	if err := undoesDeletion(project, server, Edit{Ref: link}, Edit{Ref: link}); err != nil {
		t.Errorf("a move that deletes what's deleted = %v", err)
	}
}
