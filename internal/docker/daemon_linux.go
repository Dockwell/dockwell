// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// Linux exposes process start times in /proc in 100 ticks per second on the
// architectures we support. The same clock dates an observation of a running
// container, without using the wall clock or the container's timestamps.
const bootTicksPerSecond = 100

// BootTicks returns the kernel's current boot time in /proc ticks.
func BootTicks() uint64 {
	var ts unix.Timespec
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts) != nil || ts.Sec < 0 {
		return 0
	}
	return uint64(ts.Sec)*bootTicksPerSecond + uint64(ts.Nsec)/(1e9/bootTicksPerSecond) //nolint:gosec // CLOCK_BOOTTIME is nonnegative
}

// DaemonStartTick is the kernel's start of the dockerd that owns this Unix
// listener, or zero if the agent can't identify it. A systemd-activated socket
// reports PID 1. For the default socket, verify that Docker's root-owned pidfile
// names the listener's other owner or the process in systemd's docker.service.
func (c *Client) DaemonStartTick(ctx context.Context) uint64 {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "unix", c.socket)
	if err != nil {
		return 0
	}
	defer conn.Close()
	raw, err := conn.(*net.UnixConn).SyscallConn()
	if err != nil {
		return 0
	}
	var cred *unix.Ucred
	if err := raw.Control(func(fd uintptr) {
		cred, _ = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil || cred == nil || cred.Pid <= 0 {
		return 0
	}
	return daemonStartTick("/proc", c.socket, cred.Pid, readDefaultDockerPID)
}

func daemonStartTick(proc, socket string, peer int32, defaultPID func() uint64) uint64 {
	if tick := dockerdStartTick(proc, strconv.FormatInt(int64(peer), 10)); tick != 0 || peer != 1 {
		return tick
	}
	if socket != DefaultSocket && socket != "/run/docker.sock" {
		return 0
	}
	pid := defaultPID()
	if pid <= 1 || !ownsDefaultSocket(proc, pid) && !inDockerService(proc, strconv.FormatUint(pid, 10)) {
		return 0
	}
	return dockerdStartTick(proc, strconv.FormatUint(pid, 10))
}

func readDefaultDockerPID() uint64 {
	file, err := os.Open("/run/docker.pid")
	if err != nil {
		return 0
	}
	defer file.Close()
	var stat unix.Stat_t
	if unix.Fstat(int(file.Fd()), &stat) != nil || stat.Uid != 0 || stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0o022 != 0 {
		return 0
	}
	data, err := io.ReadAll(io.LimitReader(file, 32))
	if err != nil {
		return 0
	}
	return parseDockerPID(data)
}

func parseDockerPID(data []byte) uint64 {
	pid, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 31)
	if err != nil {
		return 0
	}
	return pid
}

// Only the default system service qualifies when the agent can use Docker's
// socket but lacks permission to read the root daemon's file descriptors.
func inDockerService(proc, pid string) bool {
	init, err := os.ReadFile(filepath.Join(proc, "1", "comm")) //nolint:gosec // proc is the local proc filesystem
	if err != nil || strings.TrimSpace(string(init)) != "systemd" {
		return false
	}
	groups, err := os.ReadFile(filepath.Join(proc, pid, "cgroup")) //nolint:gosec // pid is from the parsed pidfile
	if err != nil {
		return false
	}
	for line := range strings.SplitSeq(string(groups), "\n") {
		_, rest, _ := strings.Cut(line, ":")
		if rest == ":/system.slice/docker.service" || rest == "name=systemd:/system.slice/docker.service" {
			return true
		}
	}
	return false
}

func dockerdStartTick(proc, pid string) uint64 {
	stat, err := os.ReadFile(filepath.Join(proc, pid, "stat")) //nolint:gosec // PID comes from the kernel or the parsed pidfile
	if err != nil {
		return 0
	}
	name, tick := procStartTick(stat)
	if name != "dockerd" {
		return 0
	}
	return tick
}

func procStartTick(stat []byte) (string, uint64) {
	_, commAndFields, found := strings.Cut(string(stat), " (")
	end := strings.LastIndexByte(commAndFields, ')')
	if !found || end < 0 {
		return "", 0
	}
	name := commAndFields[:end]
	f := strings.Fields(commAndFields[end+1:])
	if len(f) < 20 || f[0] == "Z" || f[0] == "X" {
		return name, 0
	}
	tick, err := strconv.ParseUint(f[19], 10, 64)
	if err != nil {
		return name, 0
	}
	return name, tick
}

// OwnsDefaultSocket checks whether pid holds the listening socket at Docker's
// default path, which can be shared with systemd for a socket-activated engine.
func OwnsDefaultSocket(pid uint64) bool {
	return ownsDefaultSocket("/proc", pid)
}

func ownsDefaultSocket(proc string, pid uint64) bool {
	f, err := os.Open(filepath.Join(proc, "net", "unix")) //nolint:gosec // proc is the local proc filesystem
	if err != nil {
		return false
	}
	defer f.Close()
	fds := filepath.Join(proc, strconv.FormatUint(pid, 10), "fd")
	s := bufio.NewScanner(f)
	for s.Scan() {
		fields := strings.Fields(s.Text())
		if len(fields) != 8 || fields[3] != "00010000" || fields[7] != DefaultSocket && fields[7] != "/run/docker.sock" {
			continue
		}
		if hasSocketFD(fds, fields[6]) {
			return true
		}
	}
	return false
}

func hasSocketFD(path, inode string) bool {
	f, err := os.Open(path) //nolint:gosec // path is the inspected numeric PID's fd directory
	if err != nil {
		return false
	}
	defer f.Close()
	names, _ := f.Readdirnames(2048)
	for _, name := range names {
		if target, err := os.Readlink(filepath.Join(path, name)); err == nil && target == "socket:["+inode+"]" {
			return true
		}
	}
	return false
}
