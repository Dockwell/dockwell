// SPDX-License-Identifier: AGPL-3.0-only

package docker

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func procStat(name, state, tick string) string {
	return "42 (" + name + ") " + state + " " + strings.Repeat("0 ", 18) + tick + " 0\n"
}

func TestProcStartTick(t *testing.T) {
	for _, tt := range []struct {
		name, stat, comm string
		tick             uint64
	}{
		{"dockerd", procStat("dockerd", "S", "4521"), "dockerd", 4521},
		{"spaces and closing parentheses", procStat("a ) b) c", "R", "912"), "a ) b) c", 912},
		{"zombie", procStat("dockerd", "Z", "4521"), "dockerd", 0},
		{"short stat", "42 (dockerd) S 1", "dockerd", 0},
		{"invalid tick", procStat("dockerd", "S", "-42"), "dockerd", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if comm, tick := procStartTick([]byte(tt.stat)); comm != tt.comm || tick != tt.tick {
				t.Fatalf("got %q at tick %d, want %q at %d", comm, tick, tt.comm, tt.tick)
			}
		})
	}
}

func TestDaemonLookupReadsTheCurrentProcess(t *testing.T) {
	root := t.TempDir()
	write := func(rel, content string) {
		t.Helper()
		path := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("1/stat", procStat("systemd", "S", "1"))
	write("1/comm", "systemd\n")
	write("42/stat", procStat("dockerd", "S", "500"))
	write("42/cgroup", "0::/system.slice/docker.service\n")
	write("sys/kernel/random/boot_id", "first-boot\n")
	write("docker.pid", "42\n")
	pidfile := func() uint64 {
		data, err := os.ReadFile(filepath.Join(root, "docker.pid"))
		if err != nil {
			t.Fatal(err)
		}
		return parseDockerPID(data)
	}
	check := func(socket string, peer int32, want uint64) {
		t.Helper()
		if got := daemonStartTick(root, socket, peer, pidfile); got != want {
			t.Fatalf("daemon on %s with peer %d started at tick %d, want %d", socket, peer, got, want)
		}
	}
	check("/custom.sock", 42, 500)
	check("/custom.sock", 1, 0)
	check(DefaultSocket, 1, 500)

	// In the new boot, the same PID has a smaller start tick. Lookup never
	// carries a tick or ownership forward from the previous boot.
	write("sys/kernel/random/boot_id", "second-boot\n")
	write("42/stat", procStat("dockerd", "S", "25"))
	check(DefaultSocket, 1, 25)
	write("42/stat", procStat("unrelated", "S", "30"))
	check(DefaultSocket, 1, 0)
	check(DefaultSocket, 42, 0)

	// A stale pidfile pointing at another Docker process needs the default listener.
	write("42/stat", procStat("dockerd", "S", "40"))
	write("42/cgroup", "0::/system.slice/another.service\n")
	check(DefaultSocket, 1, 0)
	write("net/unix", "00000000: 00000002 00000000 00010000 0001 01 70 /run/docker.sock\n")
	fd := filepath.Join(root, "42", "fd", "3")
	if err := os.MkdirAll(filepath.Dir(fd), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("socket:[70]", fd); err != nil {
		t.Fatal(err)
	}
	check(DefaultSocket, 1, 40)
	write("docker.pid", "42oops\n")
	check(DefaultSocket, 1, 0)
}
