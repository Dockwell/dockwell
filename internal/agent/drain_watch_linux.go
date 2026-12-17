// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// One watcher wakes all idle drains. It carries no records. A missed event,
// unavailable inotify or a 257th folder only delays a scan until the timer.
type drainWatch struct {
	mu      sync.Mutex
	workers sync.WaitGroup
	file    *os.File
	dirs    map[string]bool
	wake    chan struct{}
}

func (w *drainWatch) add(ctx context.Context, dir string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if ctx.Err() != nil || w.dirs[dir] || len(w.dirs) >= 256 {
		return
	}
	if w.file == nil {
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		if err != nil {
			return
		}
		w.file = os.NewFile(uintptr(fd), "log directories")
		w.dirs = map[string]bool{}
		w.wake = make(chan struct{})
		f := w.file
		w.workers.Go(func() { w.read(ctx, f) })
	}
	raw, err := w.file.SyscallConn()
	if err != nil {
		return
	}
	_ = raw.Control(func(fd uintptr) {
		if _, err := unix.InotifyAddWatch(int(fd), dir, unix.IN_MODIFY|unix.IN_MOVED_TO|unix.IN_CREATE); err == nil {
			w.dirs[dir] = true
		}
	})
}

// Join after stopping both producers. The event buffer belongs to the
// shared file reader and must be gone before its bytes can be reused.
func (w *drainWatch) join() { w.workers.Wait() }

func (w *drainWatch) read(ctx context.Context, f *os.File) {
	// Wake an idle reader at most once per 100 ms, even during a flood.
	stop := context.AfterFunc(ctx, func() { _ = f.Close() })
	defer stop()
	defer f.Close()
	defer func() {
		w.mu.Lock()
		defer w.mu.Unlock()
		if w.file == f {
			w.file = nil
			w.dirs = nil
			close(w.wake)
			w.wake = nil
		}
	}()
	var buf [16 << 10]byte
	for ctx.Err() == nil {
		if _, err := f.Read(buf[:]); err != nil {
			return
		}
		w.mu.Lock()
		close(w.wake)
		w.wake = make(chan struct{})
		w.mu.Unlock()
		if !sleep(ctx, 100*time.Millisecond) {
			return
		}
	}
}

func (w *drainWatch) wait(ctx context.Context) bool {
	w.mu.Lock()
	wake := w.wake
	w.mu.Unlock()
	select {
	case <-ctx.Done():
		return false
	case <-wake:
		return true
	case <-time.After(time.Second):
		return true
	}
}
