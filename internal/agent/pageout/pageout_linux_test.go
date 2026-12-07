// SPDX-License-Identifier: AGPL-3.0-only

package pageout

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

func TestPageoutReadahead(t *testing.T) {
	t.Run("data", func(t *testing.T) { checkReadahead(t, false) })
	t.Run("instructions", func(t *testing.T) { checkReadahead(t, true) })
}

func checkReadahead(t *testing.T, executable bool) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "binary-page")
	contents := make([]byte, os.Getpagesize())
	contents[0] = 42
	if err := os.WriteFile(path, contents, 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	page, err := unix.Mmap(int(f.Fd()), 0, len(contents), unix.PROT_READ, unix.MAP_PRIVATE)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := unix.Munmap(page); err != nil {
			t.Error(err)
		}
	}()
	if page[0] != contents[0] {
		t.Fatal("mapped page does not contain the file's bytes")
	}
	start := uintptr(unsafe.Pointer(unsafe.SliceData(page)))
	// The readahead advice is independent of kernel support for MADV_PAGEOUT.
	_ = advise(mapping{start: start, end: start + uintptr(len(page)), executable: executable})
	if page[0] != contents[0] {
		t.Error("mapped page changed after advice")
	}
	smaps, err := os.Open("/proc/self/smaps")
	if err != nil {
		t.Skipf("cannot read mapping flags: %v", err)
	}
	defer smaps.Close()
	lines := bufio.NewScanner(smaps)
	var found bool
	for lines.Scan() {
		line := lines.Text()
		key, _, _ := strings.Cut(line, " ")
		if m, ok := addressRange(key); ok {
			found = m.start == start
		}
		if found && strings.HasPrefix(line, "VmFlags:") {
			if random := slices.Contains(strings.Fields(line), "rr"); random != !executable {
				t.Errorf("random-read flag = %t, want %t (%s)", random, !executable, line)
			}
			return
		}
	}
	if err := lines.Err(); err != nil {
		t.Fatal(err)
	}
	t.Fatal("mapping flags missing from smaps")
}

// A kernel or filter can allow MADV_RANDOM and refuse MADV_PAGEOUT. Then
// nothing was reclaimed, and the data mapping goes back to normal readahead.
func TestRefusedPageoutKeepsNormalReadahead(t *testing.T) {
	kernel := madvise
	t.Cleanup(func() { madvise = kernel })
	for _, executable := range []bool{false, true} {
		var calls []uintptr
		madvise = func(_ mapping, advice uintptr) error {
			calls = append(calls, advice)
			if advice == unix.MADV_PAGEOUT {
				return unix.EPERM
			}
			return nil
		}
		err := advise(mapping{start: 0x1000, end: 0x2000, executable: executable})
		if !errors.Is(err, unix.EPERM) {
			t.Fatalf("executable %v: advise = %v, want EPERM", executable, err)
		}
		want := []uintptr{unix.MADV_RANDOM, unix.MADV_PAGEOUT, unix.MADV_NORMAL}
		if executable {
			want = []uintptr{unix.MADV_PAGEOUT}
		}
		if !slices.Equal(calls, want) {
			t.Errorf("executable %v: advice %v, want %v", executable, calls, want)
		}
	}
}

func TestStartupRestoresInstructionReadahead(t *testing.T) {
	kernel := madvise
	t.Cleanup(func() { madvise = kernel })
	type call struct {
		text   bool
		advice uintptr
	}
	var calls []call
	madvise = func(m mapping, advice uintptr) error {
		calls = append(calls, call{m.executable, advice})
		return nil
	}
	mappings := func() []mapping {
		return []mapping{
			{start: 0x1000, end: 0x2000, executable: true},
			{start: 0x2000, end: 0x3000},
		}
	}
	var r reclaimer
	released := 0
	restore := r.startup(time.Unix(1, 0), mappings, func() { released = len(calls) })
	want := []call{
		{true, unix.MADV_RANDOM},
		{true, unix.MADV_PAGEOUT},
		{false, unix.MADV_RANDOM},
		{false, unix.MADV_PAGEOUT},
	}
	if !slices.Equal(calls, want) || released != len(want) {
		t.Fatalf("startup advice %v, release after %d calls, want %v followed by cache release", calls, released, want)
	}
	restore()
	restore()
	want = append(want, call{true, unix.MADV_NORMAL})
	if !slices.Equal(calls, want) {
		t.Errorf("restored advice %v, want %v", calls, want)
	}
}

func TestStartupKeepsCacheIfInstructionReadaheadCannotBeLimited(t *testing.T) {
	kernel := madvise
	t.Cleanup(func() { madvise = kernel })
	for _, refused := range []uintptr{unix.MADV_PAGEOUT, unix.MADV_RANDOM} {
		var calls []uintptr
		madvise = func(_ mapping, advice uintptr) error {
			calls = append(calls, advice)
			if advice == refused {
				return unix.EPERM
			}
			return nil
		}
		var r reclaimer
		restore := r.startup(time.Unix(1, 0), func() []mapping {
			return []mapping{{start: 0x1000, end: 0x2000, executable: true}}
		}, func() {
			t.Errorf("startup released the file cache with advice %d refused", refused)
		})
		restore()
		want := []uintptr{unix.MADV_RANDOM, unix.MADV_PAGEOUT}
		if refused == unix.MADV_PAGEOUT {
			want = append(want, unix.MADV_NORMAL)
		}
		if !slices.Equal(calls, want) {
			t.Errorf("startup with advice %d refused called %v, want %v", refused, calls, want)
		}
	}
}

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
	want := []mapping{{start: 0x400000, end: 0x401000, executable: true}, {start: 0x401000, end: 0x402000}}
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
		{start: 0x400000, end: 0x401000, executable: true},
		{start: 0x401000, end: 0x402000},
		{start: 0x402000, end: 0x403000},
		{start: 0x403000, end: 0x404000},
		{start: 0x404000, end: 0x405000},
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
		return []mapping{{start: 0x400000, end: 0x401000}}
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
		return []mapping{{start: 0x400000, end: 0x401000}, {start: 0x401000, end: 0x402000}}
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
	mappings := func() []mapping { return []mapping{{start: 0x400000, end: 0x401000}} }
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
	mappings := func() []mapping { return []mapping{{start: 0x400000, end: 0x401000}} }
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
