// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"strings"
	"testing"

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
