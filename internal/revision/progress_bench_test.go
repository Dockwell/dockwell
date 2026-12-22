// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/store"
)

// BenchmarkApplyFirewall times Apply alone on a fresh store and one fake server.
// Run with -benchtime=1x to compare the cost per step across change sizes.
func BenchmarkApplyFirewall(b *testing.B) {
	for _, n := range []int{50, 200, 400, 800} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			b.StopTimer()
			edits := make([]Edit, n)
			for i := range edits {
				edits[i] = rule("srv_A", fmt.Sprintf("rule-%d", i), uint32(10000+i))
			}
			for range b.N {
				e, _, db := setup(b, store.SQLite, "srv_A")
				p := propose(b, e, "Allow ports", edits...)
				if got := len(p.Steps()); got != n {
					b.Fatalf("got %d steps, want %d", got, n)
				}
				b.StartTimer()
				apply(b, e, p)
				b.StopTimer()
				if err := db.Close(); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed())/float64(time.Millisecond)/float64(n*b.N), "ms/item")
		})
	}
}
