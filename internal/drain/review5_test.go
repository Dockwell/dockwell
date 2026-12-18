// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"testing"
	"time"
)

// A sample that leaves health out as a binding moved isn't a loss while the
// minute's other samples bring it; a minute none of whose samples did is
// short, so it never reads as clean and complete.
func TestMinuteWithoutHealthFromAnySampleIsShort(t *testing.T) {
	api := &Service{ID: "svc_api", Name: "api"}
	minute := func(withHealth func(i int) bool) *Minute {
		f := &Folder{Budget: &Allowance{Cap: Share([]Shape{{Metrics: true}})}}
		var got *Minute
		for i := range 13 {
			s := Sample{Wall: time.Unix(1800000000+int64(i)*10, 0), Mono: time.Duration(i) * 10 * time.Second, Every: 10 * time.Second, Host: hostStats(time.Hour, 1, 1, 1, 1), Own: []Own{{Source: SourceContainerMetrics}}}
			if withHealth(i) {
				s.Health = []Health{{Service: api, Healthy: 1}}
			} else {
				s.NoHealth = true
			}
			if m := f.Add(s); m != nil && got == nil {
				got = m
			}
		}
		if got == nil {
			t.Fatal("no minute closed")
		}
		return got
	}
	if m := minute(func(int) bool { return false }); !m.Short {
		t.Error("a minute with no sample's health reads as complete")
	}
	if m := minute(func(i int) bool { return i%6 == 3 }); m.Short {
		t.Error("a minute with health from one of its samples reads as short")
	}
}
