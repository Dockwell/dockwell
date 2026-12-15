// SPDX-License-Identifier: AGPL-3.0-only

// Package pageout reclaims file-backed executable pages of the standalone agent.
package pageout

import (
	"bufio"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

const interval = 5 * time.Second

// settle is how long the last transfer's release waits before paging out, so
// the steps of one fleet move, a few seconds apart, don't each page out.
const settle = 3 * time.Second

var executable reclaimer

// Enable allows executable pageout for this standalone agent process.
func Enable() {
	executable.enabled.Store(true)
}

// Executable asks Linux to reclaim read-only pages mapped from this
// process's executable. Faults bring those pages back as they are used.
func Executable() {
	TryExecutable()
}

// TryExecutable reclaims like Executable and reports how long to wait if the
// previous pass was too recent. A held transfer schedules its own pass.
func TryExecutable() time.Duration {
	return executable.reclaim(time.Now(), ownMappings, advise)
}

// Hold marks a transfer that runs code an idle agent doesn't, such as a fleet
// image or volume transfer. Executable does nothing while one is held: paging
// out code a transfer is still running only faults it straight back in. The
// returned release ends the hold, and once none is held a few seconds later
// the agent pages out what they ran. Release may be called more than once.
func Hold() (release func()) {
	return executable.hold(func(settled func()) { time.AfterFunc(settle, settled) }, Executable)
}

type reclaimer struct {
	enabled  atomic.Bool
	held     atomic.Int64
	settles  atomic.Uint64 // counts the times the last hold ended
	mu       sync.Mutex
	last     time.Time
	disabled bool
}

// hold counts a transfer. When the last one held ends, it hands later a
// function that calls pageout, unless a transfer has ended since: only the
// newest end's wait counts, so one move's steps don't page out between them.
// One that has started since and still runs makes pageout do nothing.
func (r *reclaimer) hold(later func(settled func()), pageout func()) func() {
	r.held.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			if r.held.Add(-1) != 0 || !r.enabled.Load() {
				return
			}
			n := r.settles.Add(1)
			later(func() {
				if r.settles.Load() == n {
					pageout()
				}
			})
		})
	}
}

func (r *reclaimer) reclaim(now time.Time, mappings func() []mapping, advise func(mapping) error) time.Duration {
	if !r.enabled.Load() || r.held.Load() > 0 {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disabled {
		return 0
	}
	if wait := interval - now.Sub(r.last); wait > 0 {
		return wait
	}
	r.last = now
	for _, m := range mappings() {
		switch advise(m) {
		case unix.EINVAL, unix.ENOSYS, unix.EOPNOTSUPP, unix.EPERM: //nolint:errorlint // advise returns the kernel errno directly
			// Older kernels or a syscall filter may refuse MADV_PAGEOUT.
			r.disabled = true
			return 0
		}
	}
	return 0
}

type mapping struct {
	start, end uintptr
	executable bool
}

func ownMappings() []mapping {
	var exe unix.Stat_t
	if err := unix.Stat("/proc/self/exe", &exe); err != nil {
		return nil
	}
	maps, err := os.Open("/proc/self/maps")
	if err != nil {
		return nil
	}
	defer maps.Close()
	candidates := executableMappings(maps, exe.Dev, exe.Ino)
	if len(candidates) == 0 {
		return nil
	}
	smaps, err := os.Open("/proc/self/smaps")
	if err != nil {
		return nil
	}
	defer smaps.Close()
	return fileBackedMappings(smaps, candidates)
}

// Match device and inode so an upgrade or another name for the same executable
// does not affect which file we recognize.
func executableMappings(r io.Reader, dev, inode uint64) []mapping {
	var mappings []mapping
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		f := strings.Fields(lines.Text())
		if len(f) < 5 || (f[1] != "r-xp" && f[1] != "r--p") {
			continue
		}
		ino, err := strconv.ParseUint(f[4], 10, 64)
		if err != nil || ino == 0 || ino != inode {
			continue
		}
		major, minor, _ := strings.Cut(f[3], ":")
		ma, errMajor := strconv.ParseUint(major, 16, 32)
		mi, errMinor := strconv.ParseUint(minor, 16, 32)
		if errMajor != nil || errMinor != nil || ma != uint64(unix.Major(dev)) || mi != uint64(unix.Minor(dev)) {
			continue
		}
		if m, ok := addressRange(f[0]); ok {
			m.executable = f[1] == "r-xp"
			mappings = append(mappings, m)
		}
	}
	if lines.Err() != nil {
		return nil
	}
	return mappings
}

func addressRange(s string) (mapping, bool) {
	low, high, cut := strings.Cut(s, "-")
	if !cut {
		return mapping{}, false
	}
	start, errStart := strconv.ParseUint(low, 16, strconv.IntSize)
	end, errEnd := strconv.ParseUint(high, 16, strconv.IntSize)
	return mapping{start: uintptr(start), end: uintptr(end)}, errStart == nil && errEnd == nil && start < end
}

// A formerly writable range can still hold private copy-on-write pages after
// the loader makes it read-only. Skip ranges with anonymous pages. A freshly
// written binary can also have dirty pages in the file cache, which Linux can
// write back when paging out the file.
func fileBackedMappings(r io.Reader, candidates []mapping) []mapping {
	want := make(map[mapping]struct{}, len(candidates))
	for _, m := range candidates {
		want[m] = struct{}{}
	}
	var fileBacked []mapping
	var current mapping
	var eligible bool
	lines := bufio.NewScanner(r)
	for lines.Scan() {
		f := strings.Fields(lines.Text())
		if len(f) < 2 {
			continue
		}
		if m, header := addressRange(f[0]); header {
			m.executable = f[1] == "r-xp"
			current = m
			_, eligible = want[m]
			continue
		}
		if !eligible || f[0] != "Anonymous:" {
			continue
		}
		if f[1] == "0" {
			fileBacked = append(fileBacked, current)
		}
		eligible = false
	}
	if lines.Err() != nil {
		return nil
	}
	return fileBacked
}

func advise(m mapping) error {
	// After pageout, sparse reads of Go's data tables can refill the cache
	// with unused neighboring pages. Keep readahead for instructions, where
	// it lets a transfer fault in nearby code together.
	if m.executable {
		return pageoutMapping(m)
	}
	_ = madvise(m, unix.MADV_RANDOM)
	if err := pageoutMapping(m); err != nil {
		// Nothing was reclaimed, so nothing sparse follows: a kernel or
		// filter that refuses pageout keeps ordinary readahead.
		_ = madvise(m, unix.MADV_NORMAL)
		return err
	}
	return nil
}

func pageoutMapping(m mapping) error {
	observation := testObserver.Load()
	if observation == nil {
		return madvise(m, unix.MADV_PAGEOUT)
	}
	before := rssFileKiB()
	err := madvise(m, unix.MADV_PAGEOUT)
	after := rssFileKiB()
	result := "success"
	if err != nil {
		observation.failures.Add(1)
		result = err.Error()
		var errno unix.Errno
		if errors.As(err, &errno) {
			if name := unix.ErrnoName(errno); name != "" {
				result = name
			}
		}
	}
	observation.report(Attempt{Bytes: m.end - m.start, Result: result, RssFileBeforeKiB: before, RssFileAfterKiB: after})
	return err
}

func rssFileKiB() int64 {
	f, err := os.Open("/proc/self/status")
	if err != nil {
		return -1
	}
	defer f.Close()
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		if value, ok := strings.CutPrefix(lines.Text(), "RssFile:"); ok {
			fields := strings.Fields(value)
			if len(fields) == 2 && fields[1] == "kB" {
				if kib, err := strconv.ParseInt(fields[0], 10, 64); err == nil {
					return kib
				}
			}
			break
		}
	}
	return -1
}

// madvise is a variable so a test can refuse one piece of advice.
var madvise = func(m mapping, advice uintptr) error {
	_, _, errno := unix.Syscall(unix.SYS_MADVISE, m.start, m.end-m.start, advice)
	if errno != 0 {
		return errno
	}
	return nil
}
