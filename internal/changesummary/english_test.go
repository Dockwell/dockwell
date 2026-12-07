// SPDX-License-Identifier: AGPL-3.0-only

package changesummary

import (
	"encoding/json"
	"os"
	"testing"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestEnglishMatchesPanelFixtures(t *testing.T) {
	t.Parallel()
	raw, err := os.ReadFile("testdata/english.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixtures []struct {
		Message *v1.ChangeSummary
		English string
	}
	if err := json.Unmarshal(raw, &fixtures); err != nil {
		t.Fatal(err)
	}
	seen := make(map[v1.ChangeSummaryKind]bool)
	for _, fixture := range fixtures {
		seen[fixture.Message.GetKind()] = true
		if got := English(fixture.Message); got != fixture.English {
			t.Errorf("%v renders %q, want %q", fixture.Message, got, fixture.English)
		}
	}
	for kind := range v1.ChangeSummaryKind_name {
		if kind != 0 && !seen[v1.ChangeSummaryKind(kind)] {
			t.Errorf("kind %d has no shared English fixture", kind)
		}
	}
}
