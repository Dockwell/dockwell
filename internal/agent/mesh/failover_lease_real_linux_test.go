// SPDX-License-Identifier: AGPL-3.0-only

//go:build linux

package mesh

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
)

func TestDatabaseFailoverLeaseGuardOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") == "" && os.Getenv("DOCKWELL_TEST_NFT") == "" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 or DOCKWELL_TEST_NFT to run the real-kernel nftables failover lease test")
	}
	if _, err := exec.LookPath("nft"); err != nil {
		t.Skip("nft binary not found")
	}

	// Isolate inside a scratch network namespace so the host firewall is never touched.
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			done <- err
			return
		}
		ctx := t.Context()
		tools := &hosttool.Runner{}
		guard := &KernelLeaseGuard{Tools: tools}
		if err := guard.Probe(ctx); err != nil {
			done <- err
			return
		}
		if err := guard.Guard(ctx, "10.112.1.10", 5432, 2*time.Second); err != nil {
			done <- err
			return
		}
		listTable := func(family string) (string, error) {
			res, err := tools.Run(ctx, nftables.Tool, 5*time.Second, nil, "list", "table", family, "dockwell_db_lease")
			if err != nil {
				return "", err
			}
			if res.Code != 0 {
				return "", hosttool.Fail("nft", res)
			}
			return string(res.Out), nil
		}
		for _, fam := range []string{"inet", "bridge"} {
			out, err := listTable(fam)
			if err != nil {
				done <- err
				return
			}
			if !strings.Contains(out, "10.112.1.10 . 5432") {
				done <- &exec.Error{Name: fam, Err: os.ErrNotExist}
				return
			}
		}
		// Refresh resets the kernel timeout cleanly without ENOENT.
		if err := guard.Refresh(ctx, "10.112.1.10", 5432, 1500*time.Millisecond); err != nil {
			done <- err
			return
		}
		// Wait past 1.5 s without refreshing (simulates SIGKILLed agent): kernel
		// expires @active automatically while keeping @guarded in place.
		time.Sleep(2200 * time.Millisecond)
		for _, fam := range []string{"inet", "bridge"} {
			out, err := listTable(fam)
			if err != nil {
				done <- err
				return
			}
			activeIdx := strings.Index(out, "set active {")
			if activeIdx < 0 {
				done <- os.ErrNotExist
				return
			}
			activeBlock := out[activeIdx:]
			if end := strings.Index(activeBlock, "}"); end > 0 {
				activeBlock = activeBlock[:end]
			}
			if strings.Contains(activeBlock, "10.112.1.10 . 5432") {
				done <- os.ErrExist
				return
			}
		}
		if err := guard.Unguard(ctx, "10.112.1.10", 5432); err != nil {
			done <- err
			return
		}
		done <- nil
	}()
	if err := <-done; err != nil {
		t.Fatalf("real-kernel failover lease guard test failed: %v", err)
	}
}
