// SPDX-License-Identifier: AGPL-3.0-only

// Package collect reads what a Linux server is and how busy it is, from
// /proc, /etc/os-release, statfs and the Docker Engine socket. It reads
// files directly rather than through a metrics library, which keeps the
// agent small (its budget is 40 MB of memory at idle).
package collect

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net"
	"net/http"
	"os"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/mounts"
	"github.com/dockwell/dockwell/internal/netif"
)

// Collector samples one server. Stats is not safe for concurrent use, as it
// keeps the previous sample to compute rates. DiskOf keeps nothing, so it's safe
// beside it, as a disk use call runs beside the stream's samples.
type Collector struct {
	// Root reads files such as "proc/stat". Defaults to the real root.
	Root fs.FS
	// Statfs reports a filesystem's size and use. Defaults to syscall.Statfs.
	Statfs func(path string) (size, used uint64, err error)
	// DockerSocket is where the Docker Engine listens.
	DockerSocket string
	// Hostname defaults to the real one.
	Hostname func() (string, error)
	// Addresses, for a test, lists the server's addresses, which then says
	// nothing of which interfaces they're on. Nil reads the interfaces, and keeps
	// the physical ones' addresses, as Sys says which those are.
	Addresses func() ([]net.Addr, error)
	// Interfaces lists the interfaces, with their addresses, for a test. Nil asks
	// the kernel.
	Interfaces func() ([]Interface, error)
	// Sys is /sys/class/net, for a test. Nil reads the real one.
	Sys fs.FS
	// Outbound is the address this server's route to the internet leaves from.
	// Nil says nothing of it.
	Outbound func(ctx context.Context) string
	// Metadata is where cloud providers' metadata services answer, for a test.
	// Empty means where they do.
	Metadata string
	// STUN are the servers a lookup asks, for a test. Nil means stunServers.
	STUN []string
	// Containers lists the IDs of the containers whose figures each sample
	// carries: those the health monitor's latest list has running (#797). Nil
	// reads none.
	Containers func() []string
	// Cgroups is the cgroup tree, for a test. Nil reads sys/fs/cgroup under Root.
	Cgroups fs.FS
	// ContainerPID is a running container's first process's ID on the server, as
	// Docker's inspect says it, for finding the cgroup of a container in neither
	// of Docker's usual places (#852). Nil reads those places alone.
	ContainerPID func(ctx context.Context, id string) (int, error)
	// DaemonUID is the user the Docker daemon runs as, for a test. Nil reads the
	// owner of DockerSocket.
	DaemonUID func() (uint32, bool)

	prev    *sample
	devices map[string]string
	prevCPU map[string]CPUReading
	// What's known of the process of each container in neither of Docker's usual places (#852).
	byPID map[string]pidCgroup
}

type sample struct {
	at       time.Time
	cpuBusy  uint64
	cpuTotal uint64
	rx, tx   uint64
	haveNet  bool
	haveCPU  bool
}

// New returns a collector for this server.
func New() *Collector {
	return &Collector{
		Root:         os.DirFS("/"),
		Statfs:       statfs,
		DockerSocket: "/var/run/docker.sock",
		Hostname:     os.Hostname,
		Outbound:     OutboundAddress,
	}
}

// OutboundAddress is the address this server's route to the internet leaves from,
// or empty with no such route. A UDP "connection" sends nothing: it only picks the
// route, to an address reserved for documentation.
func OutboundAddress(ctx context.Context) string {
	var d net.Dialer
	conn, err := d.DialContext(ctx, "udp", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer conn.Close()
	if udp, ok := conn.LocalAddr().(*net.UDPAddr); ok {
		return udp.IP.String()
	}
	return ""
}

// Inventory reports what the server is.
func (c *Collector) Inventory(ctx context.Context) *dockwellv1.ServerInventory {
	inv := &dockwellv1.ServerInventory{Architecture: runtime.GOARCH}
	inv.Hostname, _ = c.Hostname()
	release := parseKeyValues(c.read("etc/os-release"))
	if len(release) == 0 {
		release = parseKeyValues(c.read("usr/lib/os-release"))
	}
	inv.OsName = cmpOr(release["PRETTY_NAME"], release["NAME"])
	inv.OsId, inv.OsVersion = release["ID"], release["VERSION_ID"]
	inv.Kernel = strings.TrimSpace(string(c.read("proc/sys/kernel/osrelease")))
	inv.CpuModel, inv.CpuCount = cpuInfo(c.read("proc/cpuinfo"))
	if inv.CpuCount == 0 {
		inv.CpuCount = uint32(runtime.NumCPU()) //nolint:gosec // CPU counts fit in 32 bits
	}
	mem := parseMeminfo(c.read("proc/meminfo"))
	inv.MemoryBytes = mem["MemTotal"]
	for _, m := range c.mounts() {
		size, _, err := c.Statfs(m.point)
		if err != nil || size == 0 {
			continue
		}
		inv.Disks = append(inv.Disks, &dockwellv1.Disk{MountPoint: m.point, Device: m.device, Filesystem: m.fstype, SizeBytes: size})
	}
	slices.SortStableFunc(inv.Disks, func(a, b *dockwellv1.Disk) int {
		switch {
		case a.GetSizeBytes() > b.GetSizeBytes():
			return -1
		case a.GetSizeBytes() < b.GetSizeBytes():
			return 1
		}
		return 0
	})
	inv.DockerVersion = c.dockerVersion(ctx)
	inv.DockerLogDriver = c.dockerLogDriver(ctx)
	addrs, physical, err := c.addresses()
	if err == nil {
		inv.AddressesPhysical = physical
		for _, a := range addrs {
			if ipn, ok := a.(*net.IPNet); ok && !ipn.IP.IsLoopback() && !ipn.IP.IsLinkLocalUnicast() {
				inv.Addresses = append(inv.Addresses, ipn.IP.String())
			}
		}
	}
	if c.Outbound != nil {
		inv.OutboundAddress = c.Outbound(ctx)
	}
	inv.EphemeralPortsLow, inv.EphemeralPortsHigh = ephemeralPorts(c.read("proc/sys/net/ipv4/ip_local_port_range"))
	return inv
}

// ephemeralPorts reads ip_local_port_range, two ports apart by whitespace, such as
// "32768\t60999". Zeros where it can't be read.
func ephemeralPorts(b []byte) (low, high uint32) {
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return 0, 0
	}
	l, errL := strconv.ParseUint(f[0], 10, 16)
	h, errH := strconv.ParseUint(f[1], 10, 16)
	if errL != nil || errH != nil || l == 0 || h < l {
		return 0, 0
	}
	return uint32(l), uint32(h)
}

// Stats samples the server's resource use. Rates (CPU, network) cover the
// time since the previous call; the first call primes them and reports 0.
func (c *Collector) Stats(ctx context.Context, now time.Time) *dockwellv1.ServerStats {
	st := &dockwellv1.ServerStats{Time: timestamppb.New(now)}
	cur := &sample{at: now}

	if busy, total, ok := cpuTimes(c.read("proc/stat")); ok {
		cur.cpuBusy, cur.cpuTotal, cur.haveCPU = busy, total, true
		// The kernel's busy and idle counters can disagree between reads; a
		// busy count that went backwards reports 0, not a wrapped 100%.
		if p := c.prev; p != nil && p.haveCPU && total > p.cpuTotal && busy >= p.cpuBusy {
			st.CpuPercent = clamp(float64(busy-p.cpuBusy) / float64(total-p.cpuTotal) * 100)
		}
	}

	mem := parseMeminfo(c.read("proc/meminfo"))
	st.MemoryTotalBytes = mem["MemTotal"]
	if avail, ok := mem["MemAvailable"]; ok && avail <= st.MemoryTotalBytes {
		st.MemoryUsedBytes = st.MemoryTotalBytes - avail
	}
	st.SwapTotalBytes = mem["SwapTotal"]
	if free, ok := mem["SwapFree"]; ok && free <= st.SwapTotalBytes {
		st.SwapUsedBytes = st.SwapTotalBytes - free
	}
	// The agent's own resident set, as /proc/self/status says it in kB.
	st.AgentMemoryBytes = parseMeminfo(c.read("proc/self/status"))["VmRSS"]

	if f := strings.Fields(string(c.read("proc/loadavg"))); len(f) >= 3 {
		st.Load1, _ = strconv.ParseFloat(f[0], 64)
		st.Load5, _ = strconv.ParseFloat(f[1], 64)
		st.Load15, _ = strconv.ParseFloat(f[2], 64)
	}
	if f := strings.Fields(string(c.read("proc/uptime"))); len(f) >= 1 {
		if secs, err := strconv.ParseFloat(f[0], 64); err == nil {
			st.Uptime = durationpb.New(time.Duration(secs * float64(time.Second)))
		}
	}

	if rx, tx, ifaces, ok := netStats(c.read("proc/net/dev")); ok {
		cur.rx, cur.tx, cur.haveNet = rx, tx, true
		st.NetworkRxBytes, st.NetworkTxBytes = rx, tx
		st.NetworkIo = ifaces
		if p := c.prev; p != nil && p.haveNet {
			if secs := now.Sub(p.at).Seconds(); secs > 0 && rx >= p.rx && tx >= p.tx {
				st.NetworkRxBytesPerSecond = uint64(float64(rx-p.rx) / secs)
				st.NetworkTxBytesPerSecond = uint64(float64(tx-p.tx) / secs)
			}
		}
	}

	c.devices = map[string]string{}
	for _, m := range c.mounts() {
		size, used, err := c.Statfs(m.point)
		if err != nil || size == 0 {
			continue
		}
		st.Disks = append(st.Disks, &dockwellv1.DiskUsage{MountPoint: m.point, UsedBytes: used, SizeBytes: size})
		c.devices[m.point] = m.device
	}
	st.DiskReadBytes, st.DiskWrittenBytes, st.DiskIo = c.diskStats()
	st.Containers, st.ContainersOmitted, st.ContainersUnread = c.containerUsage(ctx, now)

	c.prev = cur
	return st
}

// Devices names the device of each filesystem the last Stats read, by its
// mount point. Stats makes a new map each time, so a sample may keep it.
func (c *Collector) Devices() map[string]string { return c.devices }

// DiskOf finds the data disk that holds path: the one mounted at the longest
// prefix of it. ok is false when no data disk holds it, or its size can't be
// read.
func (c *Collector) DiskOf(path string) (mountPoint string, size, used uint64, ok bool) {
	for _, m := range c.mounts() {
		if !within(path, m.point) || (ok && len(m.point) <= len(mountPoint)) {
			continue
		}
		s, u, err := c.Statfs(m.point)
		if err != nil || s == 0 {
			continue
		}
		mountPoint, size, used, ok = m.point, s, u, true
	}
	return mountPoint, size, used, ok
}

// within reports whether path is dir or below it.
func within(path, dir string) bool {
	if dir == "/" || path == dir {
		return strings.HasPrefix(path, "/")
	}
	return strings.HasPrefix(path, dir+"/")
}

func (c *Collector) read(name string) []byte {
	b, err := fs.ReadFile(c.Root, name)
	if err != nil {
		return nil
	}
	return b
}

// dataFilesystems are the filesystem types that hold a server's data.
// Everything else (proc, tmpfs, overlay, squashfs and friends) is plumbing.
var dataFilesystems = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "jfs": true, "reiserfs": true, "bcachefs": true,
}

type mount struct{ device, point, fstype string }

// mounts lists data filesystems, one per device: the shortest mount point
// wins, so bind mounts and Docker's view of the same disk don't repeat.
func (c *Collector) mounts() []mount {
	byDevice := map[string]mount{}
	sc := bufio.NewScanner(bytes.NewReader(c.read("proc/self/mounts")))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 3 || !dataFilesystems[f[2]] {
			continue
		}
		m := mount{device: f[0], point: mounts.Unescape(f[1]), fstype: f[2]}
		if have, ok := byDevice[m.device]; !ok || len(m.point) < len(have.point) {
			byDevice[m.device] = m
		}
	}
	out := make([]mount, 0, len(byDevice))
	for _, m := range byDevice {
		out = append(out, m)
	}
	slices.SortFunc(out, func(a, b mount) int { return strings.Compare(a.point, b.point) })
	return out
}

// cpuTimes reads the aggregate "cpu" line of /proc/stat: busy is total
// minus idle and iowait.
func cpuTimes(stat []byte) (busy, total uint64, ok bool) {
	sc := bufio.NewScanner(bytes.NewReader(stat))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 5 || f[0] != "cpu" {
			continue
		}
		var vals []uint64
		for _, s := range f[1:] {
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return 0, 0, false
			}
			vals = append(vals, v)
		}
		// guest and guest_nice (fields 9 and 10) are already counted in user and nice.
		for i, v := range vals {
			if i < 8 {
				total += v
			}
		}
		idle := vals[3]
		if len(vals) > 4 {
			idle += vals[4]
		}
		return total - idle, total, true
	}
	return 0, 0, false
}

// parseMeminfo reads /proc/meminfo into bytes.
func parseMeminfo(b []byte) map[string]uint64 {
	out := map[string]uint64{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		key, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			continue
		}
		v, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			continue
		}
		if len(f) > 1 && f[1] == "kB" {
			v *= 1024
		}
		out[key] = v
	}
	return out
}

// Interface is a network interface and its addresses.
type Interface struct {
	Name  string
	Addrs []net.Addr
}

// addresses lists the server's addresses, and whether they're its physical
// interfaces' alone, as sysfs says (internal/netif): never a Docker or Podman
// bridge's, a VPN's or a TUN's, whatever they're called. Where sysfs can't say,
// as in a container, it leaves out what virtual interfaces are called by default,
// and says they may not be physical.
func (c *Collector) addresses() ([]net.Addr, bool, error) {
	if c.Addresses != nil {
		addrs, err := c.Addresses()
		return addrs, false, err
	}
	list := c.Interfaces
	if list == nil {
		list = kernelInterfaces
	}
	ifaces, err := list()
	if err != nil {
		return nil, false, err
	}
	sys := c.Sys
	if sys == nil {
		sys = netif.Sys
	}
	names := make([]string, 0, len(ifaces))
	for _, i := range ifaces {
		names = append(names, i.Name)
	}
	physical, known := netif.Physicals(sys, names)
	var out []net.Addr
	for _, i := range ifaces {
		if (known && physical[i.Name]) || (!known && !netif.Virtual(i.Name)) {
			out = append(out, i.Addrs...)
		}
	}
	return out, known, nil
}

// kernelInterfaces lists the kernel's interfaces and their addresses.
func kernelInterfaces() ([]Interface, error) {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	out := make([]Interface, 0, len(ifaces))
	for _, i := range ifaces {
		addrs, err := i.Addrs()
		if err != nil {
			continue
		}
		out = append(out, Interface{Name: i.Name, Addrs: addrs})
	}
	return out, nil
}

const (
	// maxDiskIO and maxNetIO cap per-device and per-interface breakdowns in one sample.
	maxDiskIO = 16
	maxNetIO  = 16
)

// netStats sums received and sent bytes over physical interfaces and also
// returns per-interface counters, sorted by interface name.
func netStats(dev []byte) (rx, tx uint64, per []*dockwellv1.NetworkIOStats, ok bool) {
	sc := bufio.NewScanner(bytes.NewReader(dev))
	for sc.Scan() {
		name, rest, found := strings.Cut(sc.Text(), ":")
		if !found {
			continue
		}
		name = strings.TrimSpace(name)
		if netif.Virtual(name) {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 9 {
			continue
		}
		r, err1 := strconv.ParseUint(f[0], 10, 64)
		t, err2 := strconv.ParseUint(f[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		rx, tx, ok = rx+r, tx+t, true
		per = append(per, &dockwellv1.NetworkIOStats{Interface: name, RxBytes: r, TxBytes: t})
	}
	slices.SortFunc(per, func(a, b *dockwellv1.NetworkIOStats) int { return strings.Compare(a.GetInterface(), b.GetInterface()) })
	if len(per) > maxNetIO {
		per = per[:maxNetIO]
	}
	return rx, tx, per, ok
}

// diskStats is what the server's whole disks have read and written since it
// booted, from /proc/diskstats, both totaled and per whole disk (bytes and IOs).
// A disk is a device in /sys/block with a device link, so its partitions, which
// have none, and the device-mapper, md, loop, ram and zram devices on top of
// disks, which would count the same bytes again, are left out. Sectors there
// are 512 bytes, whatever the disk's own are.
func (c *Collector) diskStats() (read, written uint64, per []*dockwellv1.DiskIOStats) {
	sc := bufio.NewScanner(bytes.NewReader(c.read("proc/diskstats")))
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 || !c.wholeDisk(f[2]) {
			continue
		}
		rOps, err0 := strconv.ParseUint(f[3], 10, 64)
		rSec, err1 := strconv.ParseUint(f[5], 10, 64)
		wOps, err2 := strconv.ParseUint(f[7], 10, 64)
		wSec, err3 := strconv.ParseUint(f[9], 10, 64)
		if err0 != nil || err1 != nil || err2 != nil || err3 != nil {
			continue
		}
		rb, wb := rSec*512, wSec*512
		read, written = read+rb, written+wb
		per = append(per, &dockwellv1.DiskIOStats{
			Device:       f[2],
			ReadBytes:    rb,
			WrittenBytes: wb,
			ReadOps:      rOps,
			WriteOps:     wOps,
		})
	}
	slices.SortFunc(per, func(a, b *dockwellv1.DiskIOStats) int { return strings.Compare(a.GetDevice(), b.GetDevice()) })
	if len(per) > maxDiskIO {
		per = per[:maxDiskIO]
	}
	return read, written, per
}

// wholeDisk reports whether a block device is a disk of its own, not a part or
// a layer of one.
func (c *Collector) wholeDisk(name string) bool {
	for _, p := range []string{"loop", "ram", "zram", "dm-", "md"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	// /sys/block spells a slash in a device's name as "!", as for cciss/c0d0.
	_, err := fs.Stat(c.Root, "sys/block/"+strings.ReplaceAll(name, "/", "!")+"/device")
	return err == nil
}

// cpuInfo returns the first CPU model and the count of logical CPUs.
func cpuInfo(b []byte) (model string, count uint32) {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		key, val, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "processor":
			count++
		case "model name", "Model", "cpu model":
			if model == "" {
				model = strings.TrimSpace(val)
			}
		}
	}
	return model, count
}

// parseKeyValues reads os-release style KEY=value lines.
func parseKeyValues(b []byte) map[string]string {
	out := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		key, val, ok := strings.Cut(line, "=")
		if !ok || strings.HasPrefix(line, "#") {
			continue
		}
		if unq, err := strconv.Unquote(val); err == nil {
			val = unq
		} else {
			val = strings.Trim(val, `"'`)
		}
		out[key] = val
	}
	return out
}

// dockerVersion asks the Docker Engine for its version over its socket. It
// returns "" when Docker isn't installed or doesn't answer within 2 s.
func (c *Collector) dockerVersion(ctx context.Context) string {
	var v struct{ Version string }
	c.askDocker(ctx, "/version", &v)
	return v.Version
}

// dockerLogDriver asks the Docker Engine which logging driver it uses by default,
// and returns "" as dockerVersion does.
func (c *Collector) dockerLogDriver(ctx context.Context) string {
	var v struct{ LoggingDriver string }
	c.askDocker(ctx, "/info", &v)
	return v.LoggingDriver
}

// askDocker reads a path of the Docker Engine's API into out, leaving it as it was
// when it can't.
func (c *Collector) askDocker(ctx context.Context, path string, out any) {
	if c.DockerSocket == "" {
		return
	}
	if _, err := os.Stat(c.DockerSocket); err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	client := &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", c.DockerSocket)
		},
	}}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, http.NoBody)
	if err != nil {
		return
	}
	res, err := client.Do(req)
	if err != nil {
		return
	}
	defer res.Body.Close()
	if res.StatusCode == http.StatusOK {
		_ = json.NewDecoder(res.Body).Decode(out)
	}
}

func statfs(path string) (size, used uint64, err error) {
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, 0, err
	}
	bsize := uint64(st.Bsize) //nolint:gosec // block sizes are positive
	size = st.Blocks * bsize
	// Used as df counts it: blocks not free to anyone.
	used = (st.Blocks - st.Bfree) * bsize
	return size, used, nil
}

func clamp(p float64) float64 { return max(0, min(100, p)) }

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
