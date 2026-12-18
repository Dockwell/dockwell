// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

var mobyNames = []string{"moby-engine", "docker-cli", "moby-cli", "containerd", "runc", "docker-buildx", "docker-compose", "tini"}

// Limit both the resolver and the command to the repositories reviewed.
// An RPM epoch belongs to the individual package, even for CE and its CLI.
type rpmPackage struct {
	installed, arch, from string
	versions              []*v1.PackageUpdate
}

var (
	rpmEVR = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^(\d+:)?[a-zA-Z0-9._+~^]+-[a-zA-Z0-9._+~^]+$`) })
	rpmID  = sync.OnceValue(func() *regexp.Regexp { return regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]*$`) })
)

func dockerDNF(osInfo map[string]string) bool {
	major, _, _ := strings.Cut(osInfo["VERSION_ID"], ".")
	switch osInfo["ID"] {
	case "almalinux", "rocky", "rhel":
		return major == "9"
	case "fedora":
		return true
	}
	return false
}

func rpmOrigin(osID, kind, from, repo string) bool {
	if !rpmID().MatchString(repo) {
		return false
	}
	if kind == "docker-ce" {
		if from == "" || from == "System" || from == "commandline" {
			return repo == "docker-ce-stable"
		}
		return repo == from
	}
	switch osID {
	case "fedora":
		return repo == "fedora" || repo == "updates"
	case "rhel":
		return repo == "epel" || strings.HasPrefix(repo, "rhel-9-for-") && (strings.HasSuffix(repo, "-baseos-rpms") || strings.HasSuffix(repo, "-appstream-rpms"))
	default:
		return repo == "epel" || repo == "baseos" || repo == "appstream"
	}
}

func parseDNF4List(out string, names []string) ([]*v1.PackageUpdate, error) {
	var result []*v1.PackageUpdate
	installed := false
	// dnf 4 wraps a long package name onto a line of its own.
	var partial string
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		switch strings.ToLower(line) {
		case "installed packages":
			installed = true
			continue
		case "available packages":
			installed = false
			continue
		}
		if line == "" {
			continue
		}
		f := strings.Fields(partial + line)
		partial = ""
		if len(f) == 1 && strings.Contains(f[0], ".") {
			partial = line + " "
			continue
		}
		dot := strings.LastIndexByte(f[0], '.')
		if dot < 1 || !slices.Contains(names, f[0][:dot]) {
			continue
		}
		name, arch := f[0][:dot], f[0][dot+1:]
		if len(f) != 3 || !rpmEVR().MatchString(f[1]) || !rpmID().MatchString(arch) {
			return nil, fmt.Errorf("dnf returned an unreadable version for %s. Check the package list", name)
		}
		row := &v1.PackageUpdate{Name: name, Architecture: arch, Origin: strings.TrimPrefix(f[2], "@")}
		version := strings.TrimPrefix(f[1], "0:")
		if installed || strings.HasPrefix(f[2], "@") {
			row.Installed = version
		} else {
			row.Available = version
		}
		result = append(result, row)
	}
	return result, nil
}

func (r *Reader) dockerRPMList(ctx context.Context, names []string, five, unfiltered bool) (map[string]*rpmPackage, error) {
	args := []string{"-q"}
	if unfiltered {
		args = append(args, "--cacheonly")
		if five {
			args = append(args, "--setopt=disable_excludes=*")
		} else {
			args = append(args, "--disableexcludes=all", "--disableplugin=versionlock")
		}
	}
	if five {
		args = append(args, "repoquery", "--installed", "--available", "--queryformat", dnf5Format)
	} else {
		args = append(args, "list", "--showduplicates")
	}
	out, err := r.dockerTool(ctx, dnfPath, append(args, names...)...)
	if err != nil {
		return nil, err
	}
	var rows []*v1.PackageUpdate
	if five {
		rows, err = parseDNF5Query(out)
	} else {
		rows, err = parseDNF4List(out, names)
	}
	if err != nil {
		return nil, err
	}
	pkgs := map[string]*rpmPackage{}
	for _, row := range rows {
		if !slices.Contains(names, row.Name) {
			continue
		}
		pkg := pkgs[row.Name]
		if pkg == nil {
			pkg = &rpmPackage{}
			pkgs[row.Name] = pkg
		}
		if row.Installed == "" {
			pkg.versions = append(pkg.versions, row)
			continue
		}
		if pkg.installed != "" {
			return nil, fmt.Errorf("multiple installations of %s were found. Check the RPM database", row.Name)
		}
		pkg.installed, pkg.arch, pkg.from = row.Installed, row.Architecture, row.Origin
	}
	return pkgs, nil
}

func (r *Reader) dnfCatalog(ctx context.Context, path, current, osID string) (*dockerCatalog, error) {
	version := r.dnfVersion()
	if version == dnfUnknown {
		return nil, errUnknownDNF
	}
	five := version == dnf5
	owner, err := r.dockerTool(ctx, rpmPath, "-qf", "--qf", "%{NAME}", path)
	kind := strings.TrimSpace(owner)
	if err != nil || (kind != "docker-ce" && kind != "moby-engine") {
		return nil, errors.New("the Docker engine is static or not owned by a supported RPM. Install Docker CE or moby-engine and plan again")
	}
	names := ceNames
	if kind == "moby-engine" {
		names = mobyNames
	}
	pkgs, err := r.dockerRPMList(ctx, names, five, false)
	if err != nil {
		return nil, err
	}
	engine := pkgs[kind]
	// dnf 5 excludes can hide even the installed row from repoquery.
	if (engine == nil || engine.installed == "") && five {
		all, err := r.dockerRPMList(ctx, []string{kind}, five, true)
		if err == nil && all[kind] != nil && all[kind].installed != "" {
			return nil, errDNFFiltered
		}
	}
	if engine == nil || release(current) == "" || release(engine.installed) != release(current) {
		return nil, errors.New("the running engine differs from its RPM. Restart Docker and plan again")
	}
	if kind == "moby-engine" && engine.from != "" && engine.from != "System" && !rpmOrigin(osID, kind, "", engine.from) {
		return nil, errors.New("the installed moby-engine does not come from a recognized distribution repository. Check its origin")
	}
	c := &dockerCatalog{names: names, rpms: pkgs, install: &v1.DockerInstall{Kind: kind, Version: release(current), NewestTested: docker.NewestTested}}
	for _, pkg := range pkgs {
		pkg.versions = slices.DeleteFunc(pkg.versions, func(v *v1.PackageUpdate) bool {
			return v.Architecture != pkg.arch || !rpmOrigin(osID, kind, engine.from, v.Origin)
		})
		// Compare epochs separately. An absent epoch is zero, not the
		// leading component of the package version.
		slices.SortStableFunc(pkg.versions, func(a, b *v1.PackageUpdate) int {
			return compareVersions(rpmEpoch(b.Available), rpmEpoch(a.Available))
		})
	}
	for _, v := range engine.versions {
		if ver := release(v.Available); ver != "" && !slices.Contains(c.install.Versions, ver) {
			if c.install.Repository == "" {
				c.install.Repository = v.Origin
			}
			c.install.Versions = append(c.install.Versions, ver)
			if kind == "moby-engine" {
				break
			}
		}
	}
	if len(c.install.Versions) == 0 || kind == "docker-ce" && len(c.install.Versions) < 2 {
		// Diagnose filtering against the same metadata. Never simulate or
		// install with version locks or exclusions disabled.
		unfiltered, err := r.dockerRPMList(ctx, []string{kind}, five, true)
		if err == nil && unfiltered[kind] != nil {
			for _, v := range unfiltered[kind].versions {
				if v.Architecture == engine.arch && rpmOrigin(osID, kind, engine.from, v.Origin) && !slices.Contains(c.install.Versions, release(v.Available)) {
					return nil, errDNFFiltered
				}
			}
		}
		return nil, errors.New("dnf cannot see enough Docker releases. Check versionlock, package excludes and the installed repository's metadata")
	}
	return c, nil
}

var errDNFFiltered = errors.New("dnf filtered Docker packages. Check versionlock and package excludes, then plan again")

func rpmEpoch(evr string) string {
	if strings.Contains(evr, ":") {
		return evr
	}
	return "0:" + evr
}

func dnfDockerArgs(ps []*v1.PackageUpdate) []string {
	args := []string{"--setopt=install_weak_deps=False"}
	for _, p := range ps {
		repo := "--repo=" + p.Origin
		if !slices.Contains(args, repo) {
			args = append(args, repo)
		}
	}
	args = append(args, "upgrade")
	for _, p := range ps {
		args = append(args, p.Name+"-"+p.Available+"."+p.Architecture)
	}
	return args
}

func (r *Reader) planDockerRPM(ctx context.Context, c *dockerCatalog, u *v1.HostDockerUpgrade) (*v1.HostDockerUpgrade, error) {
	ce := c.install.Kind == "docker-ce"
	for i, name := range c.names {
		pkg := c.rpms[name]
		if pkg == nil || pkg.installed == "" {
			if i == 0 || ce && i < 3 {
				return nil, fmt.Errorf("%s is missing. Repair Docker and plan again", name)
			}
			continue
		}
		u.PermittedPackages = append(u.PermittedPackages, name)
		idx := slices.IndexFunc(pkg.versions, func(p *v1.PackageUpdate) bool { return i != 0 && (!ce || i != 1) || release(p.Available) == u.To })
		if idx < 0 {
			return nil, fmt.Errorf("%s has no matching RPM. Check its repository and plan again", name)
		}
		next := pkg.versions[idx]
		if next.Available == pkg.installed {
			continue
		}
		// dnf upgrade also checks the RPM ordering and the simulated
		// transaction must include this exact package as an upgrade.
		if compareVersions(rpmEpoch(next.Available), rpmEpoch(pkg.installed)) <= 0 {
			return nil, fmt.Errorf("%s would go backwards. Check the repository and choose a newer release", name)
		}
		next.Installed = pkg.installed
		u.Transaction.Packages = append(u.Transaction.Packages, next)
		if name == "containerd.io" || name == "containerd" || name == "runc" {
			u.Transaction.KeepsRunning = false
		}
	}
	pins := u.Transaction.Packages
	if len(pins) == 0 || pins[0].Name != c.install.Kind {
		return nil, errors.New("dnf has no engine upgrade. Refresh the package lists")
	}
	if err := r.simulateDockerRPMs(ctx, pins, "--assumeno"); err != nil {
		return nil, err
	}
	return u, nil
}

// StageDockerRPMs fills the cache without installing anything. dnf --cacheonly
// needs the RPMs too, not just metadata. Recheck that exact cached transaction
// so a refresh during the download cannot introduce a new dependency.
func (r *Reader) StageDockerRPMs(ctx context.Context, pins []*v1.PackageUpdate) error {
	if len(pins) == 0 {
		return errors.New("no Docker RPMs were pinned. Plan again")
	}
	version := r.dnfVersion()
	if version == dnfUnknown {
		return errUnknownDNF
	}
	// dnf 5 accepts --downloadonly only after the upgrade command.
	args := dnfDockerArgs(pins)
	if version == dnf5 {
		args = append(args, "--downloadonly")
	} else {
		args = append([]string{"--downloadonly"}, args...)
	}
	args = append([]string{"-y"}, args...)
	res, err := r.run(ctx, "Downloading Docker RPMs", dnfPath, DownloadTimeout, args...)
	if err != nil {
		return err
	}
	if res.code != 0 {
		return fail("Downloading Docker RPMs", res)
	}
	return r.simulateDockerRPMs(ctx, pins, "--assumeno", "--cacheonly")
}

func (r *Reader) simulateDockerRPMs(ctx context.Context, pins []*v1.PackageUpdate, args ...string) error {
	version := r.dnfVersion()
	if version == dnfUnknown {
		return errUnknownDNF
	}
	args = append(args, dnfDockerArgs(pins)...)
	res, err := r.runWithEnv(ctx, "Checking Docker RPMs", dnfPath, ReadTimeout, []string{"COLUMNS=4096"}, args...)
	if err != nil {
		return err
	}
	// Declining the transaction is exit 1. A resolver error can also be
	// exit 1, so require the complete table and the explicit cancellation.
	output := string(res.out) + res.errs
	declined := strings.Contains(output, "Operation aborted.") || strings.Contains(output, "Operation aborted by the user.")
	if res.code == 0 && strings.Contains(output, "Nothing to do.") {
		return errors.New("dnf has no Docker RPMs to upgrade. Refresh the package lists and plan again")
	}
	if res.code != 1 || !declined {
		reason := strings.ToLower(output)
		if strings.Contains(reason, "versionlock") || strings.Contains(reason, "exclude filtering") || strings.Contains(reason, "excludepkgs") || strings.Contains(reason, "only excluded packages") {
			return errDNFFiltered
		}
		return fail("Checking Docker RPMs", res)
	}
	return checkDNFTransaction(string(res.out), pins, version == dnf5)
}

// Only an upgrade of every pin is allowed. In dnf 5 each upgrade also
// lists the outgoing NEVRA. An obsolete or an unrelated replacement fails.
func checkDNFTransaction(out string, pins []*v1.PackageUpdate, five bool) error {
	seen := map[string]bool{}
	replaced := map[string]bool{}
	inTable, summary, counted := false, false, false
	replacements := false
	var section, partial string
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" || strings.Trim(line, "=- ") == "" {
			continue
		}
		if strings.TrimSuffix(line, ":") == "Transaction Summary" {
			summary = true
			continue
		}
		if summary {
			f := strings.Fields(line)
			if len(f) >= 3 && strings.HasPrefix(strings.ToLower(f[2]), "package") {
				n, err := strconv.Atoi(f[1])
				switch strings.TrimSuffix(f[0], ":") {
				case "Upgrade", "Upgrading":
					counted = err == nil && n == len(pins)
				case "Replacing":
					replacements = true
					if err != nil || n != len(replaced) {
						return errors.New("dnf would replace other packages. Check the transaction")
					}
				default:
					return fmt.Errorf("unexpected dnf action %s. Check the transaction", line)
				}
			}
			continue
		}
		if strings.HasPrefix(line, "Package ") && strings.Contains(line, "Arch") {
			inTable = true
			continue
		}
		if strings.HasSuffix(line, ":") && (inTable || line == "Upgrading:") {
			if partial != "" {
				return fmt.Errorf("dnf returned an incomplete row for %s. Check the transaction", strings.TrimSpace(partial))
			}
			inTable = true
			section = line
			continue
		}
		if !inTable {
			continue
		}
		f := strings.Fields(partial + line)
		partial = ""
		if len(f) == 1 {
			partial = line + " "
			continue
		}
		unexpected := fmt.Errorf("dnf would change an unreviewed package (%s). Resolve its dependencies and plan again", line)
		if section != "Upgrading:" || len(f) < 4 {
			return unexpected
		}
		old := f[0] == "replacing"
		if old {
			f = f[1:]
		}
		i := slices.IndexFunc(pins, func(p *v1.PackageUpdate) bool { return f[0] == p.Name && f[1] == p.Architecture })
		if i < 0 {
			return unexpected
		}
		p := pins[i]
		version := strings.TrimPrefix(f[2], "0:")
		if old {
			if !seen[p.Name] || replaced[p.Name] || version != p.Installed {
				return unexpected
			}
			replaced[p.Name] = true
		} else {
			if seen[p.Name] || version != p.Available || f[3] != p.Origin {
				return unexpected
			}
			seen[p.Name] = true
		}
	}
	if partial != "" || !counted || len(seen) != len(pins) || five && (!replacements || len(replaced) != len(pins)) {
		return errors.New("dnf did not confirm every Docker RPM. Check the repositories and plan again")
	}
	return nil
}

// DockerRecovery returns a manual command only for the history entry
// carrying this unit's unique comment. Never guess an undo ID from recency.
func (r *Reader) DockerRecovery(ctx context.Context, unit string) string {
	version := r.dnfVersion()
	if version == dnfUnknown {
		return "dnf history list"
	}
	out, err := r.dockerTool(ctx, dnfPath, "history", "info", "last")
	if err == nil {
		var id, comment, status string
		var upgraded, replaced int
		for line := range strings.Lines(out) {
			if strings.HasPrefix(strings.TrimSpace(line), "Upgrade ") {
				upgraded++
			}
			if strings.HasPrefix(strings.TrimSpace(line), "Replaced ") {
				replaced++
			}
			k, v, _ := strings.Cut(line, ":")
			switch strings.TrimSpace(k) {
			case "Transaction ID":
				if id != "" {
					return "dnf history list"
				}
				id = strings.TrimSpace(v)
			case "Status":
				status = strings.TrimSpace(v)
			case "Comment":
				comment = strings.TrimSpace(v)
			}
		}
		if version == dnf5 && (status != "Ok" || upgraded == 0 || upgraded != replaced) {
			return "dnf history list"
		}
		if n, err := strconv.ParseUint(id, 10, 64); err == nil && n > 0 && unit != "" && comment == unit {
			return "dnf history undo " + id
		}
	}
	return "dnf history list"
}

// UsesDockerDNF reports whether Docker upgrades use dnf on this host.
func (r *Reader) UsesDockerDNF() bool { return r != nil && dockerDNF(r.osRelease()) }
