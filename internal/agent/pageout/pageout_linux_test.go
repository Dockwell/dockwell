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
// and only the last release settles, once (#996).
func TestHeldTransfersDeferPageout(t *testing.T) {
	var r reclaimer
	r.enabled.Store(true)
	at := time.Unix(1, 0)
	advised, settled := 0, 0
	mappings := func() []mapping { return []mapping{{0x400000, 0x401000}} }
	advise := func(mapping) error { advised++; return nil }
	pull := r.hold(func() { settled++ })
	copying := r.hold(func() { settled++ })
	r.reclaim(at, mappings, advise)
	pull()
	pull()
	r.reclaim(at.Add(interval), mappings, advise)
	if advised != 0 || settled != 0 {
		t.Fatalf("with a transfer held, got %d advice calls and %d settles, want none", advised, settled)
	}
	copying()
	if settled != 1 {
		t.Fatalf("after the last release, settled %d times, want once", settled)
	}
	r.reclaim(at.Add(2*interval), mappings, advise)
	if advised != 1 {
		t.Errorf("once nothing is held, advice called %d times, want 1", advised)
	}
}
