// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

// nftCgroupRoot is where nftables resolves a `socket cgroupv2` path from.
const nftCgroupRoot = "/sys/fs/cgroup"

// mountInfo is this process's mount table, a variable for tests.
var mountInfo = "/proc/self/mountinfo"

// cgroupRef is one cgroup a fleet ingress path admits sockets from (ADR 0120): its
// path as nftables takes it, below /sys/fs/cgroup, and its ID, the inode the rules
// resolve it to as they load. A cgroup made again under the same path has another
// ID, which the rules have to be loaded again for.
type cgroupRef struct {
	path string
	// level is the cgroup's depth in the cgroup v2 tree, which on a hybrid host is
	// one less than its path's: nft takes the path below /sys/fs/cgroup/unified.
	level int
	inode uint64
	// dir is where the cgroup is on this server, to look at its ID again.
	dir string
}

// known says the cgroup was found.
func (c cgroupRef) known() bool { return c.path != "" && c.level > 0 && c.inode != 0 }

// match is nft's expression for the cgroup, at its own level.
func (c cgroupRef) match() string {
	if !c.known() || strings.ContainsAny(c.path, "\"\n\\") {
		return ""
	}
	return "socket cgroupv2 level " + strconv.Itoa(c.level) + " " + strconv.Quote(c.path)
}

// current says the cgroup is still the one the rules resolved: its path names a
// cgroup with the same ID.
func (c cgroupRef) current() bool {
	var st syscall.Stat_t
	return c.known() && syscall.Stat(c.dir, &st) == nil && st.Ino == c.inode
}

// cgroupMount is where cgroup v2 is mounted, from mountinfo: /sys/fs/cgroup on a
// unified host, /sys/fs/cgroup/unified on a hybrid one. Empty where it isn't.
func cgroupMount(mountinfo string) string {
	f, err := os.Open(mountinfo) //nolint:gosec // the kernel's own table, or a test's
	if err != nil {
		return ""
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		// "36 25 0:31 / /sys/fs/cgroup rw,... - cgroup2 cgroup2 rw"
		pre, post, ok := strings.Cut(scan.Text(), " - ")
		if !ok || !strings.HasPrefix(post, "cgroup2 ") {
			continue
		}
		if fields := strings.Fields(pre); len(fields) >= 5 {
			return fields[4]
		}
	}
	return ""
}

// resolveCgroup turns a cgroup v2 path as /proc says it, relative to the cgroup2
// mount, into what nftables takes, relative to root (/sys/fs/cgroup), with its ID.
// A path that's the root, or a mount outside root, isn't one a rule can name.
func resolveCgroup(root, mount, path string) cgroupRef {
	path = strings.Trim(path, "/")
	if mount == "" || path == "" || strings.Contains("/"+path+"/", "/../") {
		return cgroupRef{}
	}
	if mount != root && !strings.HasPrefix(mount, root+"/") {
		return cgroupRef{}
	}
	dir := filepath.Join(mount, path)
	var st syscall.Stat_t
	if err := syscall.Stat(dir, &st); err != nil {
		return cgroupRef{}
	}
	rel := strings.Trim(strings.TrimPrefix(mount, root), "/")
	return cgroupRef{path: strings.Trim(rel+"/"+path, "/"), level: strings.Count(path, "/") + 1, inode: st.Ino, dir: dir}
}

// cgroupOfSelf is this process's cgroup v2 path, as /proc says it.
func cgroupOfSelf(proc string) string {
	b, err := os.ReadFile(filepath.Join(proc, "self", "cgroup")) //nolint:gosec // the kernel's own table, or a test's
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok {
			return path
		}
	}
	return ""
}
