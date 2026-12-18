// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"google.golang.org/protobuf/proto"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

var engineRelease = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(?:\d+:)?(\d+\.\d+\.\d+)(?:[-+~].*)?$`) })

func release(v string) string {
	m := engineRelease().FindStringSubmatch(v)
	if m == nil {
		return ""
	}
	return m[1]
}

type aptVersion struct{ version, host, suite, source string }

// Match the exact package index to the Origin in apt's Release metadata.
// A third-party repository can use the distribution's suite name too.
func distributionIndexes(policy, osID string) map[string]bool {
	allowed := map[string]bool{}
	var index string
	for line := range strings.Lines(policy) {
		f := strings.Fields(line)
		if len(f) >= 4 && f[len(f)-1] == "Packages" {
			index = strings.Join(f[1:], " ")
			continue
		}
		if index != "" && len(f) > 1 && f[0] == "release" {
			for _, entry := range strings.Split(f[1], ",") {
				if strings.EqualFold(entry, "o="+osID) {
					allowed[index] = true
				}
			}
			index = ""
		}
	}
	return allowed
}

type aptPackage struct {
	installed, candidate string
	versions             []aptVersion
}

// policy gives the pinned candidate (including a backport only when selected).
// Madison lists newest first and names the source for each exact pin.
func dockerPackages(policy, madison string) map[string]*aptPackage {
	out := map[string]*aptPackage{}
	var p *aptPackage
	for line := range strings.Lines(policy) {
		s := strings.TrimSpace(line)
		if strings.HasSuffix(s, ":") && !strings.HasPrefix(line, " ") {
			p = &aptPackage{}
			out[strings.TrimSuffix(s, ":")] = p
		} else if p != nil {
			k, v, _ := strings.Cut(s, ": ")
			if v == "(none)" {
				continue
			}
			switch k {
			case "Installed":
				p.installed = v
			case "Candidate":
				p.candidate = v
			}
		}
	}
	for line := range strings.Lines(madison) {
		a := strings.Split(line, "|")
		if len(a) != 3 {
			continue
		}
		p = out[strings.TrimSpace(a[0])]
		f := strings.Fields(a[2])
		if p == nil || len(f) < 2 || f[len(f)-1] != "Packages" {
			continue
		}
		u, err := url.Parse(f[0])
		if err != nil || u.Host == "" {
			continue
		}
		suite, _, _ := strings.Cut(f[1], "/")
		p.versions = append(p.versions, aptVersion{strings.TrimSpace(a[1]), u.Host, suite, strings.Join(f, " ")})
	}
	return out
}

func (r *Reader) dockerTool(ctx context.Context, cmd string, args ...string) (string, error) {
	if r == nil || r.unavailable != "" {
		return "", errors.New("the package manager is unavailable. Check the package manager and plan again")
	}
	res, err := r.run(ctx, "Checking Docker packages", cmd, ReadTimeout, args...)
	if err != nil {
		return "", err
	}
	if res.code != 0 {
		return "", fail("Checking Docker packages", res)
	}
	return string(res.out), nil
}

var (
	ceNames     = []string{"docker-ce", "docker-ce-cli", "containerd.io", "docker-buildx-plugin", "docker-compose-plugin", "docker-ce-rootless-extras"}
	distroNames = []string{"docker.io", "docker-cli", "containerd", "runc", "docker-buildx", "docker-compose-v2", "tini"}
)

type dockerCatalog struct {
	install           *v1.DockerInstall
	names             []string
	packages          map[string]*aptPackage
	rpms              map[string]*rpmPackage
	suite, repository string
	indexes           map[string]bool
}

func (r *Reader) packagesFor(ctx context.Context, names []string) (map[string]*aptPackage, error) {
	policy, err := r.dockerTool(ctx, aptCache, append([]string{"policy", "--"}, names...)...)
	if err != nil {
		return nil, err
	}
	madison, err := r.dockerTool(ctx, aptCache, append([]string{"madison", "--"}, names...)...)
	if err != nil {
		return nil, err
	}
	return dockerPackages(policy, madison), nil
}

func (r *Reader) dockerCatalog(ctx context.Context, current string) (*dockerCatalog, error) {
	if r == nil || r.unavailable != "" {
		return nil, errors.New("the server cannot read package metadata. Upgrade Docker by hand")
	}
	osInfo := r.osRelease()
	if osInfo["ID"] != "debian" && osInfo["ID"] != "ubuntu" && !dockerDNF(osInfo) {
		return nil, errors.New("this change needs Debian or Ubuntu with apt, or AlmaLinux 9, Rocky 9, RHEL 9 or Fedora with dnf. Upgrade Docker with the server's package manager")
	}
	path := "/usr/bin/dockerd"
	if r.root == "/" {
		pid, err := os.ReadFile("/run/docker.pid")
		if err != nil {
			return nil, errors.New("this build of Dockwell cannot identify the running Docker daemon. Check /run/docker.pid and plan again")
		}
		path, err = os.Readlink(filepath.Join(r.path("/proc"), strings.TrimSpace(string(pid)), "exe"))
		if err != nil {
			return nil, errors.New("this build of Dockwell cannot locate the running Docker daemon. Check its process and plan again")
		}
	}
	if strings.HasPrefix(path, "/snap/") || r.exists("snap/docker/current/bin/dockerd") {
		return nil, errors.New("snapd manages this Docker installation. Use snap refresh docker instead")
	}
	if dockerDNF(osInfo) {
		return r.dnfCatalog(ctx, path, current, osInfo["ID"])
	}
	owner, err := r.dockerTool(ctx, dpkgQuery, "-S", path)
	kind, _, _ := strings.Cut(owner, ":")
	if err != nil || (kind != "docker-ce" && kind != "docker.io") {
		return nil, errors.New("the Docker engine is static or not owned by a supported package. Install Docker from an apt repository and plan again")
	}
	c := &dockerCatalog{names: ceNames, suite: osInfo["VERSION_CODENAME"], install: &v1.DockerInstall{Kind: kind, Version: release(current), NewestTested: docker.NewestTested}}
	if kind == "docker.io" {
		c.names = distroNames
		policy, err := r.dockerTool(ctx, aptCache, "policy")
		if err != nil {
			return nil, err
		}
		c.indexes = distributionIndexes(policy, osInfo["ID"])
	}
	c.packages, err = r.packagesFor(ctx, c.names)
	if err != nil {
		return nil, err
	}
	p := c.packages[kind]
	if p == nil || release(p.installed) != c.install.Version || c.install.Version == "" {
		return nil, errors.New("the running engine differs from its package. Restart Docker and plan again")
	}
	for _, v := range p.versions {
		if kind == "docker.io" && v.version != p.candidate {
			continue
		}
		if !c.allows(p, v) {
			continue
		}
		if c.install.Repository == "" {
			c.install.Repository = v.host
			c.repository = v.source
		}
		if ver := release(v.version); ver != "" && !slices.Contains(c.install.Versions, ver) {
			c.install.Versions = append(c.install.Versions, ver)
		}
	}
	if len(c.install.Versions) == 0 || kind == "docker-ce" && len(c.install.Versions) < 2 {
		return nil, errors.New("the repository lacks Docker releases. Refresh apt or check the configured repository and plan again")
	}
	return c, nil
}

func (c *dockerCatalog) allows(p *aptPackage, v aptVersion) bool {
	if c.install.Kind == "docker-ce" {
		return c.repository == "" || v.source == c.repository
	}
	return c.indexes[v.source] && c.suite != "" && (v.suite == c.suite || v.suite == c.suite+"-updates" || v.suite == c.suite+"-security" || v.suite == c.suite+"-backports" && p.candidate == v.version)
}

// DockerInstall reports the versions a server can offer in the fleet picker.
func (r *Reader) DockerInstall(ctx context.Context, current string) *v1.DockerInstall {
	c, err := r.dockerCatalog(ctx, current)
	if err != nil {
		return &v1.DockerInstall{Refusal: err.Error()}
	}
	return c.install
}

func (c *dockerCatalog) choose(exact string, major uint32) (string, error) {
	current := c.install.Version
	if c.install.Kind != "docker-ce" && (exact != "" || major != 0) {
		return "", fmt.Errorf("%s follows the distribution. Choose the default version to upgrade this server", c.install.Kind)
	}
	for _, v := range c.install.Versions {
		if exact != "" && v != exact || exact == "" && c.install.Kind == "docker-ce" && docker.Major(v) != cmp.Or(int(major), docker.Major(current)) {
			continue
		}
		if docker.Major(v) > docker.NewestTested {
			return "", fmt.Errorf("this build of Dockwell has not tested Docker %d yet. Choose an earlier major", docker.Major(v))
		}
		if compareVersions(v, current) <= 0 {
			return "", fmt.Errorf("version %s of Docker is already installed or newer. Choose a newer version", current)
		}
		return v, nil
	}
	return "", errors.New("this repository lacks the requested Docker release. Choose an available version")
}

func dockerArgs(pins []string) []string {
	return append([]string{"-y", "--no-install-recommends", "--no-remove", "-o", "Dpkg::Options::=--force-confold", "-o", "Dpkg::Options::=--force-confdef", "install", "--"}, pins...)
}

// PlanDockerUpgrade pins every member, including new distribution splits, and
// simulates the resulting command again. No user string becomes an apt argument.
func (r *Reader) PlanDockerUpgrade(ctx context.Context, current, exact string, major uint32, info *docker.Info) (*v1.HostDockerUpgrade, error) {
	c, err := r.dockerCatalog(ctx, current)
	if err != nil {
		return nil, err
	}
	to, err := c.choose(exact, major)
	if err != nil {
		return nil, err
	}
	if !(Systemd{Reader: r}).Has() {
		return nil, errors.New("this server lacks systemd for an independent upgrade. Upgrade Docker by hand")
	}
	if err := info.CheckStorage(c.install.Version, to); err != nil {
		return nil, err
	}
	u := &v1.HostDockerUpgrade{Install: c.install, From: c.install.Version, To: to, Driver: info.Driver, Snapshotter: info.Snapshotter(), Transaction: &v1.PackageInstall{DockerRestarts: true, KeepsRunning: info.LiveRestoreEnabled && samePatchLine(current, to)}}
	if c.rpms != nil {
		return r.planDockerRPM(ctx, c, u)
	}
	var pins []string
	for i, n := range c.names {
		p := c.packages[n]
		if p == nil || p.installed == "" {
			if i == 0 || c.install.Kind == "docker-ce" && i < 3 {
				return nil, fmt.Errorf("%s is missing. Repair the Docker installation and plan again", n)
			}
			continue
		}
		var target string
		for _, v := range p.versions {
			if !c.allows(p, v) {
				continue
			}
			if c.install.Kind == "docker.io" && v.version != p.candidate || i < 2 && c.install.Kind == "docker-ce" && release(v.version) != to {
				continue
			}
			target = v.version
			break
		}
		if target == "" {
			return nil, fmt.Errorf("%s has no matching release. Check its repository and plan again", n)
		}
		if !packageVersion().MatchString(target) || !packageVersion().MatchString(p.installed) || slices.ContainsFunc(p.versions, func(v aptVersion) bool { return v.version == target && !c.allows(p, v) }) {
			return nil, fmt.Errorf("%s has an ambiguous version or origin. Check the apt sources and plan again", n)
		}
		if p.installed != target {
			if _, err := r.dockerTool(ctx, dpkg, "--compare-versions", target, "gt", p.installed); err != nil {
				return nil, fmt.Errorf("%s would go backwards. Choose a newer release", n)
			}
			pins = append(pins, n+"="+target)
		}
		u.PermittedPackages = append(u.PermittedPackages, n)
	}
	ps, err := r.simulateDocker(ctx, pins)
	if err != nil {
		return nil, err
	}
	if err := r.checkDockerSet(ctx, c, u, ps, pins); err != nil {
		return nil, err
	}
	u.Transaction.Packages = ps
	again, err := r.simulateDocker(ctx, pinned(ps))
	if err != nil {
		return nil, err
	}
	if !slices.EqualFunc(ps, again, func(a, b *v1.PackageUpdate) bool { return proto.Equal(a, b) }) {
		return nil, errors.New("pinning the dependencies changed apt's plan. Check the package lists and plan again")
	}
	return u, nil
}

func (r *Reader) simulateDocker(ctx context.Context, pins []string) ([]*v1.PackageUpdate, error) {
	out, err := r.dockerTool(ctx, aptGet, append([]string{"--simulate"}, dockerArgs(pins)...)...)
	if err != nil {
		return nil, err
	}
	ps, _ := parseAptSimulation([]byte(out))
	count := 0
	for line := range strings.Lines(out) {
		if strings.HasPrefix(line, "Inst ") {
			count++
		}
		if strings.HasPrefix(line, "Conf ") {
			fields := strings.Fields(line)
			if len(fields) < 2 || !slices.ContainsFunc(ps, func(p *v1.PackageUpdate) bool { return p.Name == fields[1] }) {
				return nil, fmt.Errorf("apt would configure an unreviewed package (%s). Finish pending upgrades first", strings.TrimSpace(line))
			}
		}
		if strings.HasPrefix(line, "Remv ") || strings.HasPrefix(line, "Purg ") {
			return nil, fmt.Errorf("apt would remove %s. Repair the package set and plan again", strings.TrimSpace(line))
		}
	}
	if count != len(ps) || count == 0 {
		return nil, errors.New("the apt transaction is empty or unreadable. Refresh apt and plan again")
	}
	slices.SortFunc(ps, func(a, b *v1.PackageUpdate) int { return strings.Compare(a.GetName(), b.GetName()) })
	return ps, nil
}

func (r *Reader) checkDockerSet(ctx context.Context, c *dockerCatalog, u *v1.HostDockerUpgrade, ps []*v1.PackageUpdate, pins []string) error {
	got := pinned(ps)
	for _, pin := range pins {
		if !slices.Contains(got, pin) {
			return fmt.Errorf("apt omitted %s. Refresh apt and plan again", pin)
		}
	}
	for _, p := range ps {
		n := p.GetName()
		if !packageName().MatchString(n) || !packageVersion().MatchString(p.GetAvailable()) {
			return fmt.Errorf("apt returned an invalid pin for %q. Check the configured sources", n)
		}
		if slices.Contains([]string{"containerd.io", "containerd", "runc"}, n) {
			u.Transaction.KeepsRunning = false
		}
		if slices.Contains(pins, n+"="+p.GetAvailable()) && p.GetInstalled() == c.packages[n].installed {
			continue
		}
		unexpected := fmt.Errorf("apt would change %s outside the reviewed Docker packages. Resolve its dependencies and plan again", n)
		if c.install.Kind != "docker.io" || p.GetInstalled() != "" {
			return unexpected
		}
		deps, err := r.dockerTool(ctx, aptCache, append([]string{"depends", "--important", "--"}, pins...)...)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(strings.Split(deps, "\n"), func(line string) bool { return strings.TrimSpace(line) == "Depends: "+n }) {
			return unexpected
		}
		pkgs, err := r.packagesFor(ctx, []string{n})
		if err != nil {
			return err
		}
		pkg := pkgs[n]
		if pkg == nil || pkg.installed != "" || slices.ContainsFunc(pkg.versions, func(v aptVersion) bool { return v.version == p.GetAvailable() && !c.allows(pkg, v) }) || !slices.ContainsFunc(pkg.versions, func(v aptVersion) bool { return v.version == p.GetAvailable() && c.allows(pkg, v) }) {
			return unexpected
		}
		u.PermittedPackages = append(u.PermittedPackages, n)
	}
	return nil
}

// StartDockerUnit runs the package manager independently of the agent and stream. The shell
// writes the exit status before systemd collects the transient unit. Pins are
// separate argv entries, never interpolated in the script.
func (r *Reader) StartDockerUnit(ctx context.Context, name, dir string, ps []*v1.PackageUpdate) error {
	if !(Systemd{Reader: r}).Has() {
		return ErrNoUnits
	}
	tool, log, install := aptGet, "apt.log", dockerArgs(pinned(ps))
	if dockerDNF(r.osRelease()) {
		if r.dnfVersion() == dnfUnknown {
			return errUnknownDNF
		}
		tool, log = dnfPath, "dnf.log"
		install = append([]string{"-y", "--cacheonly", "--comment=" + name}, dnfDockerArgs(ps)...)
	}
	args := []string{"--unit=" + name, "--collect", "--service-type=exec", "--quiet", "--property=StandardOutput=append:" + filepath.Join(dir, log), "--property=StandardError=inherit", "--setenv=DEBIAN_FRONTEND=noninteractive", "--setenv=NEEDRESTART_MODE=l", "--", "/bin/sh", "-c", `file=$1; shift; "$@"; result=$?; printf '%s\n' "$result" > "$file.tmp" && mv "$file.tmp" "$file"; exit "$result"`, "dockwell", filepath.Join(dir, "exit"), r.path(tool)}
	_, err := r.dockerTool(ctx, systemdRun, append(args, install...)...)
	return err
}

// EngineLog returns recent daemon diagnostics for manual recovery.
func (r *Reader) EngineLog(ctx context.Context) string {
	text, _ := r.dockerTool(ctx, "/usr/bin/journalctl", "-u", "docker", "-n", "10", "--no-pager")
	return lastLines(text)
}

// CheckDockerPins verifies an interrupted unit against the installed and
// configured state. Never retry the transaction when its exit file is lost.
func (r *Reader) CheckDockerPins(ctx context.Context, pins []*v1.PackageUpdate) error {
	if len(pins) == 0 {
		return errors.New("the Docker receipt has no package pins")
	}
	if dockerDNF(r.osRelease()) {
		actual := make([]*v1.PackageUpdate, len(pins))
		for i, p := range pins {
			actual[i] = &v1.PackageUpdate{Name: p.Name, Architecture: p.Architecture}
		}
		if err := rpmInstalled(ctx, r, actual); err != nil {
			return err
		}
		for i, p := range pins {
			if strings.TrimPrefix(actual[i].Installed, "0:") != p.Available {
				return fmt.Errorf("rpm has not installed %s at %s", p.Name, p.Available)
			}
		}
		return nil
	}
	left, err := (&Installer{Reader: r}).left(ctx, pins)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("dpkg has not configured %s at %s", left[0].Name, left[0].Available)
	}
	return nil
}
