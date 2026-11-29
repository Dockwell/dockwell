// SPDX-License-Identifier: AGPL-3.0-only

package netif

import (
	"fmt"
	"io"
	"runtime"

	"golang.org/x/sys/unix"
)

// InNetwork runs fn on a thread of its own inside the network namespace fd, then
// takes the thread back to the agent's network. A thread that can't go back is
// never used again: it ends locked, with its goroutine. A socket fn makes stays in
// the namespace it was made in, wherever it's used after.
func InNetwork[T any](fd int, fn func() (T, error)) (T, error) {
	type done struct {
		v   T
		err error
	}
	ch := make(chan done, 1)
	go func() {
		runtime.LockOSThread()
		var zero T
		own, err := unix.Open("/proc/thread-self/ns/net", unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			runtime.UnlockOSThread()
			ch <- done{zero, err}
			return
		}
		defer func() { _ = unix.Close(own) }()
		if err := unix.Setns(fd, unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			ch <- done{zero, fmt.Errorf("enter the container's network: %w", err)}
			return
		}
		v, ferr := fn()
		if err := unix.Setns(own, unix.CLONE_NEWNET); err != nil {
			if c, ok := any(v).(io.Closer); ok && c != nil {
				_ = c.Close()
			}
			ch <- done{zero, fmt.Errorf("leave the container's network: %w", err)}
			return
		}
		runtime.UnlockOSThread()
		ch <- done{v, ferr}
	}()
	d := <-ch
	return d.v, d.err
}
