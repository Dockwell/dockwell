// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
)

type shadowAgentReady struct {
	Port, Thread, FD int
}

// TestShadowAgentProcess stands in for an agent: it opens a shadow and holds
// the only descriptor to its namespace until it is killed. One byte on stdin
// makes it start a child the ordinary Go way, without ExtraFiles.
func TestShadowAgentProcess(t *testing.T) {
	raw := os.Getenv("DOCKWELL_TEST_SHADOW_AGENT")
	if raw == "" {
		t.Skip("started by TestShadowTunnelLeavesHostUntouchedOnRealKernel")
	}
	address, err := netip.ParseAddr(raw)
	if err != nil {
		t.Fatal(err)
	}
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	tunnel, err := openShadow(address, shadowTestMTU, &key)
	clear(key[:])
	if err != nil {
		t.Fatal(err)
	}
	defer tunnel.Close()
	fd := int(tunnel.namespace.Fd())
	flags, err := unix.FcntlInt(tunnel.namespace.Fd(), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("the shadow namespace's fd %d is not close-on-exec: flags %#x, error %v", fd, flags, err)
	}

	// The tracer seizes this exact thread, which is the one that forks.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// The first StartProcess also makes a throwaway vfork to check pidfd
	// support. Use it up now, so the only vfork the tracer sees is the real one.
	if err := exec.Command("/bin/sleep", "0").Run(); err != nil {
		t.Fatal(err)
	}
	ready := shadowAgentReady{Port: tunnel.ListenPort(), Thread: unix.Gettid(), FD: fd}
	if err := json.NewEncoder(os.Stdout).Encode(ready); err != nil {
		t.Fatal(err)
	}
	var trigger [1]byte
	if _, err := io.ReadFull(os.Stdin, trigger[:]); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("/bin/sleep", "30").Run(); err != nil {
		t.Fatal(err)
	}
}

type shadowAgentProcess struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	port  int
	tid   int
	fd    int
}

func (h shadowTestHost) startAgent(ctx context.Context, t *testing.T) *shadowAgentProcess {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// ip netns exec execs in place, so the PID is the helper's.
	cmd := exec.CommandContext(ctx, "ip", "netns", "exec", h.name, exe, "-test.run", "^TestShadowAgentProcess$")
	cmd.Env = append(os.Environ(), "DOCKWELL_TEST_SHADOW_AGENT="+h.address.String())
	cmd.Dir = h.dataDir
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	})
	var ready shadowAgentReady
	if err := json.NewDecoder(out).Decode(&ready); err != nil {
		t.Fatalf("the helper agent in %s did not report its port and namespace: %v", h.name, err)
	}
	if ready.Port <= 0 || ready.Thread <= 0 || ready.FD <= 2 {
		t.Fatalf("the helper agent in %s reported %+v", h.name, ready)
	}
	return &shadowAgentProcess{cmd: cmd, stdin: in, port: ready.Port, tid: ready.Thread, fd: ready.FD}
}

// kill sends SIGKILL, waits for the exit and returns when it was sent.
func (p *shadowAgentProcess) kill(t *testing.T) time.Time {
	t.Helper()
	sent := time.Now()
	if err := p.cmd.Process.Kill(); err != nil {
		t.Fatalf("SIGKILL the helper agent: %v", err)
	}
	err := p.cmd.Wait()
	if state := p.cmd.ProcessState; state == nil || state.Sys().(syscall.WaitStatus).Signal() != unix.SIGKILL {
		t.Fatalf("the helper agent did not die from SIGKILL: %v (%v)", err, p.cmd.ProcessState)
	}
	return sent
}

// checkPreExecChild kills the agent while a child it forked is stopped
// between fork and exec, and shows what that child holds.
func (h shadowTestHost) checkPreExecChild(ctx context.Context, t *testing.T) {
	t.Helper()
	proc := h.startAgent(ctx, t)
	h.checkListener(ctx, t, proc.port, proc.cmd.Process.Pid, proc.fd)
	ns, err := os.Readlink(shadowProcFD(proc.cmd.Process.Pid, proc.fd))
	if err != nil {
		t.Fatal(err)
	}

	// ptrace requests have to come from the tracing thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	// Go forks with CLONE_VFORK, so TRACEVFORK catches it. The child is
	// attached on creation and stops before it runs a single instruction.
	const options = unix.PTRACE_O_TRACEVFORK | unix.PTRACE_O_TRACEEXEC | unix.PTRACE_O_EXITKILL
	if _, _, errno := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_SEIZE, uintptr(proc.tid), 0, options, 0, 0); errno != 0 {
		t.Fatalf("trace the helper agent's thread %d: %v", proc.tid, errno)
	}
	if _, err := proc.stdin.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	waitShadowTrace(ctx, t, proc.tid, unix.PTRACE_EVENT_VFORK)
	childID, err := unix.PtraceGetEventMsg(proc.tid)
	if err != nil || childID == 0 {
		t.Fatalf("read the forked child's PID: %d, %v", childID, err)
	}
	child := int(childID)
	defer func() {
		if err := unix.Kill(child, unix.SIGKILL); err != nil && !errors.Is(err, unix.ESRCH) {
			t.Errorf("kill the traced child %d: %v", child, err)
		}
		for {
			if _, err := unix.Wait4(child, nil, unix.WALL, nil); !errors.Is(err, unix.EINTR) {
				return
			}
		}
	}()
	// Let the agent go. A traced thread that exits stays a zombie until its
	// tracer reaps it, which would hold up the agent's exit.
	if err := unix.PtraceDetach(proc.tid); err != nil {
		t.Fatalf("detach from the helper agent: %v", err)
	}
	waitShadowTrace(ctx, t, child, unix.PTRACE_EVENT_STOP)
	path := shadowProcFD(child, proc.fd)
	inherited, err := os.Readlink(path)
	if err != nil || inherited != ns {
		t.Fatalf("child %d did not inherit fd %d (%s) at fork: %q, %v", child, proc.fd, ns, inherited, err)
	}
	t.Logf("child %d, stopped between fork and exec, holds fd %d: %s", child, proc.fd, inherited)
	h.checkDataFiles(t, child)

	killed := proc.kill(t)
	if took, gone := h.waitPortGone(ctx, t, proc.port, killed); gone {
		t.Fatalf("UDP %d closed after %s although child %d still holds %s", proc.port, took, child, ns)
	}
	t.Logf("the agent is gone but UDP %d stays open more than a second while child %d holds %s", proc.port, child, ns)

	released := time.Now()
	if err := unix.PtraceCont(child, 0); err != nil {
		t.Fatalf("let child %d run to exec: %v", child, err)
	}
	waitShadowTrace(ctx, t, child, unix.PTRACE_EVENT_EXEC)
	if target, err := os.Readlink(path); err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("child %d still has fd %d after exec: %q, %v", child, proc.fd, target, err)
	}
	h.requirePortGone(ctx, t, proc.port, released)
}

func shadowProcFD(pid, fd int) string {
	return fmt.Sprintf("/proc/%d/fd/%d", pid, fd)
}

func waitShadowTrace(ctx context.Context, t *testing.T, pid, event int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var status unix.WaitStatus
		which, err := unix.Wait4(pid, &status, unix.WALL|unix.WNOHANG, nil)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			t.Fatalf("wait for ptrace event %d from %d: %v", event, pid, err)
		}
		if which == pid {
			switch {
			case status.Stopped() && status.StopSignal() == unix.SIGTRAP && status.TrapCause() == event:
				return
			case status.Stopped() && (status.StopSignal() != unix.SIGTRAP || status.TrapCause() == 0):
				// A signal reached the traced thread, such as the Go
				// runtime's SIGURG. Deliver it and keep waiting.
				if err := unix.PtraceCont(pid, int(status.StopSignal())); err != nil {
					t.Fatalf("pass signal %v on to %d: %v", status.StopSignal(), pid, err)
				}
				continue
			}
			t.Fatalf("wait for ptrace event %d from %d: got status %#x", event, pid, uint32(status))
		}
		if ctx.Err() != nil || time.Now().After(deadline) {
			t.Fatalf("no ptrace event %d from %d within 5s", event, pid)
		}
		time.Sleep(time.Millisecond)
	}
}
