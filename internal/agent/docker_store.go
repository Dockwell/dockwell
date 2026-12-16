// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/dockwell/dockwell/internal/agent/collect"
	"github.com/dockwell/dockwell/internal/docker"
)

var errDependentStore = errors.New("the control store may run in this server's Docker. A restart could stop the change. Move the store off Docker or upgrade by hand")

// Never send a DSN to another agent or put it in a plan or error.
func (cfg *Config) checkControlStore(ctx context.Context) error {
	return cfg.checkControlStoreAt(ctx, "/proc")
}

func (cfg *Config) checkControlStoreAt(ctx context.Context, proc string) error {
	if cfg.ControlStore == "sqlite" {
		return nil
	}
	u, err := url.Parse(cfg.ControlStore)
	if err != nil || u.Scheme != "postgres" && u.Scheme != "postgresql" {
		return errDependentStore
	}
	host, port := u.Hostname(), u.Port()
	q := u.Query()
	if q.Has("hostaddr") || q.Has("service") || len(q["host"]) > 1 || len(q["port"]) > 1 {
		return errDependentStore
	}
	if q.Has("host") {
		host = q.Get("host")
	}
	if q.Has("port") {
		port = q.Get("port")
	}
	if port == "" {
		port = "5432"
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || host == "" || strings.Contains(host, ",") {
		return errDependentStore
	}
	if strings.HasPrefix(host, "/") {
		if hostPostgres(proc, filepath.Join(host, ".s.PGSQL."+port), netip.Addr{}, 0) {
			return nil
		}
		return errDependentStore
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) != 1 {
		return errDependentStore
	}
	ip := addrs[0].Unmap()
	if ip.IsUnspecified() || ip.IsMulticast() || ip.Zone() != "" || cfg.Docker == nil {
		return errDependentStore
	}
	nets, err := cfg.Docker.ListNetworks(ctx)
	if err != nil {
		return errDependentStore
	}
	interfaces, err := net.InterfaceAddrs()
	if err != nil {
		return errDependentStore
	}
	local := ip.IsLoopback()
	for _, addr := range interfaces {
		p, err := netip.ParsePrefix(addr.String())
		if err != nil {
			return errDependentStore
		}
		local = local || p.Addr().Unmap() == ip
	}
	if !outsideDocker(ip, nets) {
		return errDependentStore
	}
	if !local {
		return nil
	}
	containers, err := cfg.Docker.ListContainers(ctx, nil)
	if err != nil {
		return errDependentStore
	}
	for i := range containers {
		for _, p := range containers[i].Ports {
			if uint64(p.PublicPort) == n {
				return errDependentStore
			}
		}
	}
	if !hostPostgres(proc, "", ip, uint32(n)) {
		return errDependentStore
	}
	return nil
}

func outsideDocker(ip netip.Addr, nets []docker.Network) bool {
	for i := range nets {
		for _, subnet := range nets[i].IPAM.Config {
			p, err := netip.ParsePrefix(subnet.Subnet)
			if err != nil || p.Contains(ip) {
				return false
			}
		}
	}
	return true
}

// A local proxy cannot establish independence. All matching listeners (including both
// wildcards) must belong to the same PostgreSQL process on the host.
func hostPostgres(proc, socket string, ip netip.Addr, port uint32) bool {
	files := []string{"tcp", "tcp6"}
	if socket != "" {
		files = []string{"unix"}
	}
	sockets := map[string]bool{}
	for _, file := range files {
		b, err := os.ReadFile(filepath.Join(proc, "net", file)) //nolint:gosec // Only the fixed kernel socket tables above.
		if err != nil {
			return false
		}
		for line := range strings.Lines(string(b)) {
			f := strings.Fields(line)
			found := ""
			if file == "unix" {
				if len(f) == 8 && f[7] == socket && f[3] == "00010000" {
					found = f[6]
				}
			} else if len(f) >= 10 && f[3] == "0A" {
				addr, p, ok := collect.ProcEndpoint(f[1])
				a, err := netip.ParseAddr(addr)
				if !ok || err != nil {
					return false
				}
				if p == port && (a.Unmap() == ip || a.IsUnspecified()) {
					found = f[9]
				}
			}
			if found != "" {
				if found == "0" {
					return false
				}
				sockets["socket:["+found+"]"] = true
			}
		}
	}
	if len(sockets) == 0 {
		return false
	}
	namespace, err := os.Readlink(filepath.Join(proc, "1", "ns", "mnt"))
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(proc)
	if err != nil {
		return false
	}
	for _, e := range entries {
		if _, err := strconv.Atoi(e.Name()); err != nil {
			continue
		}
		dir := filepath.Join(proc, e.Name())
		fds, err := os.ReadDir(filepath.Join(dir, "fd"))
		if err != nil {
			continue
		}
		owned := map[string]bool{}
		for _, fd := range fds {
			link, _ := os.Readlink(filepath.Join(dir, "fd", fd.Name()))
			if !sockets[link] {
				continue
			}
			owned[link] = true
		}
		if len(owned) == 0 {
			continue
		}
		if len(owned) != len(sockets) {
			return false
		}
		exe, _ := os.Readlink(filepath.Join(dir, "exe"))
		ns, _ := os.Readlink(filepath.Join(dir, "ns", "mnt"))
		group, err := os.ReadFile(filepath.Join(dir, "cgroup")) //nolint:gosec // Numeric pid under proc.
		if err != nil || ns != namespace || filepath.Base(exe) != "postgres" || len(group) == 0 {
			return false
		}
		for _, part := range []string{"docker", "kubepods", "libpod", "containerd", "lxc"} {
			if strings.Contains(string(group), part) {
				return false
			}
		}
		return true
	}
	return false
}
