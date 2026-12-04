// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"errors"
	"fmt"
	"io/fs"
	"testing"

	"golang.org/x/sys/unix"
)

// A BTF failure is kept only when it's the kernel's answer; one read that
// failed for a moment is asked again (#978's re-check, N4).
func TestMeshBTFErrorStable(t *testing.T) {
	for _, tc := range []struct {
		err    error
		stable bool
	}{
		{&fs.PathError{Op: "open", Path: guardBTFPath, Err: fs.ErrNotExist}, true},
		{errNoNetfilterBTF, true},
		{fmt.Errorf("type section: %w", errors.New("record of unknown kind 31")), true},
		{&fs.PathError{Op: "read", Path: guardBTFPath, Err: unix.EIO}, false},
		{&fs.PathError{Op: "open", Path: guardBTFPath, Err: unix.EMFILE}, false},
		{guardProblem(guardBTFUnavailable, &fs.PathError{Op: "read", Path: guardBTFPath, Err: unix.EINTR}), false},
	} {
		if got := btfErrorStable(tc.err); got != tc.stable {
			t.Errorf("btfErrorStable(%v) = %v, want %v", tc.err, got, tc.stable)
		}
	}
}
