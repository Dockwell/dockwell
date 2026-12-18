// SPDX-License-Identifier: AGPL-3.0-only

package hosttool

import (
	"strings"
	"testing"
)

// StreamInto reads lines into the caller's buffer: one longer than it comes as
// nil, in its place, and is counted, and the lines around it come whole.
func TestReadIntoBoundsEachLine(t *testing.T) {
	long := strings.Repeat("x", 40)
	in := "first\n" + long + "\nthird\r\n" + long + long + "\nlast"
	buf := make([]byte, 16)
	var got []string
	skipped := readInto(strings.NewReader(in), buf, func(line []byte) bool {
		if line == nil {
			got = append(got, "<cut>")
		} else {
			got = append(got, string(line))
		}
		return true
	})
	want := []string{"first", "<cut>", "third", "<cut>", "last"}
	if strings.Join(got, ",") != strings.Join(want, ",") || skipped != 2 {
		t.Fatalf("got %q, %d skipped", got, skipped)
	}
	// It stops when told.
	n := 0
	readInto(strings.NewReader("a\nb\nc\n"), buf, func([]byte) bool { n++; return n < 2 })
	if n != 2 {
		t.Fatalf("read %d after stopping", n)
	}
}
