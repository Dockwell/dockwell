// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import "testing"

// Where a need met new runs beside an app on several servers, and why, as the plan
// says it: with no load known, the scheduler took the server running the fewest
// services, or the first by name where they run as many (the review's N4).
func TestTheNoteSaysWhyANewDatabaseRunsWhereItDoes(t *testing.T) {
	for _, c := range []struct {
		why  string
		args []string
		want string
	}{
		{"picked", nil, "db runs on vps-2 alone, as picked. Blog on web-1 reaches it by its private name"},
		{"load", []string{"3221225472", "41", "80"}, "db runs on vps-2 alone: the most free memory of Blog's servers, 3.0 GB (41%), and 80% CPU free. Blog on web-1 reaches it by its private name"},
		{"unknown", []string{"fewest"}, "db runs on vps-2 alone: no server of Blog's has said its load yet, so it takes the one running the fewest services. Blog on web-1 reaches it by its private name"},
		{"unknown", []string{"name"}, "db runs on vps-2 alone: no server of Blog's has said its load yet, so it takes the first by name. Blog on web-1 reaches it by its private name"},
	} {
		if got := needServerWords("db", "vps-2", "Blog", "web-1", c.why, c.args); got != c.want {
			t.Errorf("%s %v:\n got %q\nwant %q", c.why, c.args, got, c.want)
		}
	}
}
