// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"slices"
	"testing"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestSources(t *testing.T) {
	d := &r.DrainSpec{Connection: "otel"}
	if err := (Type{}).Validate(d); err != nil || !slices.Equal(d.GetSources(), []string{"container-logs"}) {
		t.Fatal(d.GetSources(), err)
	}
	d.Sources = []string{"host-metrics", "container-logs", "container-metrics"}
	if err := (Type{}).Validate(d); err != nil || !slices.Equal(d.GetSources(), []string{"container-logs", "container-metrics", "host-metrics"}) {
		t.Fatal(d.GetSources(), err)
	}
	d.Sources = []string{"container-metrics"}
	if err := (Type{}).Validate(d); err != nil {
		t.Fatal("metrics alone", err)
	}
	for _, bad := range [][]string{{"traces"}, {"container-logs", "journal"}} {
		d.Sources = bad
		if (Type{}).Validate(d) == nil {
			t.Fatal(bad)
		}
	}
}
