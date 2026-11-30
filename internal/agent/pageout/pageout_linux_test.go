// SPDX-License-Identifier: AGPL-3.0-only

package pageout

import (
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestExecutableMappings(t *testing.T) {
	const maps = `00400000-00401000 r-xp 00000000 08:02 42 /path/to/dockwell
00401000-00402000 r--p 00001000 08:02 42 /path/to/dockwell (deleted)
00402000-00403000 rw-p 00002000 08:02 42 /path/to/dockwell
00403000-00404000 r-xs 00003000 08:02 42 /path/to/dockwell
00404000-00405000 r--p 00000000 08:02 43 /path/to/dockwell
00405000-00406000 r--p 00000000 09:02 42 /path/to/dockwell
00406000-00407000 r--p 00000000 00:00 0
00408000-00407000 r-xp 00000000 08:02 42 /path/to/dockwell
00408000-00409000 ---p 00000000 08:02 42 /path/to/dockwell
`
	got := executableMappings(strings.NewReader(maps), unix.Mkdev(8, 2), 42)
	want := []mapping{{0x400000, 0x401000}, {0x401000, 0x402000}}
	if !slices.Equal(got, want) {
		t.Errorf("executable mappings = %#v, want %#v", got, want)
	}
}

// Dirty page-cache pages don't keep a mapping resident: every install and
// upgrade starts on a freshly written binary, and skipping them kept about
// 23 MB of the agent's code in memory (#985). Only anonymous pages, a private
// copy-on-write range, keep a mapping out.
func TestFileBackedExecutableMappings(t *testing.T) {
	const smaps = `00400000-00401000 r-xp 00000000 08:02 42 /path/to/dockwell
Shared_Dirty:          0 kB
Private_Dirty:         0 kB
Anonymous:             0 kB
00401000-00402000 r--p 00001000 08:02 42 /path/to/dockwell
Shared_Dirty:          0 kB
Private_Dirty:         4 kB
Anonymous:             0 kB
00402000-00403000 r--p 00002000 08:02 42 /path/to/dockwell
Shared_Dirty:          0 kB
Private_Dirty:         0 kB
Anonymous:             4 kB
00403000-00404000 r--p 00003000 08:02 42 /path/to/dockwell
Shared_Dirty:          4 kB
Private_Dirty:         0 kB
Anonymous:             0 kB
00404000-00405000 r--p 00004000 08:02 42 /path/to/dockwell
Shared_Dirty:          0 kB
Private_Dirty:         0 kB
`
	candidates := []mapping{
		{0x400000, 0x401000},
		{0x401000, 0x402000},
		{0x402000, 0x403000},
		{0x403000, 0x404000},
		{0x404000, 0x405000},
	}
	got := fileBackedMappings(strings.NewReader(smaps), candidates)
	want := []mapping{candidates[0], candidates[1], candidates[3]}
	if !slices.Equal(got, want) {
		t.Errorf("file-backed executable mappings = %#v, want %#v", got, want)
	}
}

func TestPageoutRequiresEnable(t *testing.T) {
	var r reclaimer
	at := time.Unix(1, 0)
	advised, lookedUp := 0, 0
	mappings := func() []mapping {
		lookedUp++
		return []mapping{{0x400000, 0x401000}}
	}
	advise := func(mapping) error {
		advised++
		return nil
	}
	r.reclaim(at, mappings, advise)
	if advised != 0 || lookedUp != 0 {
		t.Fatalf("before enable, got %d advice calls and %d lookups, want zero", advised, lookedUp)
	}
	r.enabled.Store(true)
	r.reclaim(at, mappings, advise)
	if advised != 1 || lookedUp != 1 {
		t.Errorf("after enable, got %d advice calls and %d lookups, want 1 of each", advised, lookedUp)
	}
}

func TestUnsupportedPageoutSkipsFurtherCalls(t *testing.T) {
	var r reclaimer
	r.enabled.Store(true)
	at := time.Unix(1, 0)
	advised, lookedUp := 0, 0
	mappings := func() []mapping {
		lookedUp++
		return []mapping{{0x400000, 0x401000}, {0x401000, 0x402000}}
	}
	advise := func(mapping) error {
		advised++
		return unix.EINVAL
	}
	r.reclaim(at, mappings, advise)
	r.reclaim(at.Add(interval), mappings, advise)
	if advised != 1 || lookedUp != 1 {
		t.Errorf("unsupported advice called %d times after %d lookups, want 1 of each", advised, lookedUp)
	}
}

func TestRateLimitsPageout(t *testing.T) {
	var r reclaimer
	r.enabled.Store(true)
	at := time.Unix(1, 0)
	advised := 0
	mappings := func() []mapping { return []mapping{{0x400000, 0x401000}} }
	advise := func(mapping) error { advised++; return nil }
	r.reclaim(at, mappings, advise)
	r.reclaim(at.Add(time.Second), mappings, advise)
	r.reclaim(at.Add(interval), mappings, advise)
	if advised != 2 {
		t.Errorf("advice called %d times, want 2", advised)
	}
}

// A fleet move runs several transfers a few seconds apart, and an image pull
// can end while a volume copy still runs. Nothing pages out while any is held,
// and only the newest end of the last hold pages out, once (#996).
func TestHeldTransfersDeferPageout(t *testing.T) {
	var r reclaimer
	r.enabled.Store(true)
	at := time.Unix(1, 0)
	advised, pagedOut := 0, 0
	mappings := func() []mapping { return []mapping{{0x400000, 0x401000}} }
	advise := func(mapping) error { advised++; return nil }
	var waits []func()
	later := func(settled func()) { waits = append(waits, settled) }
	pageout := func() { pagedOut++ }

	pull := r.hold(later, pageout)
	copying := r.hold(later, pageout)
	r.reclaim(at, mappings, advise)
	pull()
	pull()
	r.reclaim(at.Add(interval), mappings, advise)
	if advised != 0 || len(waits) != 0 {
		t.Fatalf("with a transfer held, got %d advice calls and %d waits, want none", advised, len(waits))
	}
	copying()
	if len(waits) != 1 {
		t.Fatalf("after the last release, %d waits started, want 1", len(waits))
	}
	// The next step of the move starts and ends before the first wait is up.
	r.hold(later, pageout)()
	waits[0]()
	if pagedOut != 0 {
		t.Fatal("an older wait paged out between two steps of a move")
	}
	waits[1]()
	if pagedOut != 1 {
		t.Fatalf("the newest wait paged out %d times, want once", pagedOut)
	}
	r.reclaim(at.Add(2*interval), mappings, advise)
	if advised != 1 {
		t.Errorf("once nothing is held, advice called %d times, want 1", advised)
	}
}
