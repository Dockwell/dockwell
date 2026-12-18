// SPDX-License-Identifier: AGPL-3.0-only

package health

import (
	"testing"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// A drain's metrics read the states by container ID, and reading them leaves
// the stream's next report due as it was (ADR 0141 slice 2, review H5).
func TestStatesChangeNothing(t *testing.T) {
	m := &Monitor{}
	m.init()
	m.scannedAt = time.Now()
	m.watched = map[string]*watched{"c1": {state: dockwellv1.HealthState_HEALTH_STATE_HEALTHY, project: "env_shop", service: "web", number: 1}}
	m.dirty, m.said = true, time.Time{}
	for range 10 {
		if got, ok := m.State("c1"); got != dockwellv1.HealthState_HEALTH_STATE_HEALTHY || !ok {
			t.Fatal(got)
		}
		if _, ok := m.State("c2"); ok {
			t.Fatal("a container the monitor doesn't watch has a state")
		}
	}
	if !m.dirty || !m.said.IsZero() {
		t.Fatal("reading states reset the stream's report")
	}
	// Report, by contrast, is the stream's: it marks the report said.
	m.Report()
	if m.dirty || m.said.IsZero() {
		t.Fatal("Report didn't mark the report said")
	}
}
