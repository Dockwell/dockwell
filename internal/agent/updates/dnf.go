// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"time"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// dnf's programs.
const (
	dnfPath = "/usr/bin/dnf"
	rpmPath = "/usr/bin/rpm"
)

// errUnknownDNF is why Dockwell leaves a dnf it doesn't know alone: guessing
// dnf 4 would skip dnf 5's transaction checks.
var errUnknownDNF = errors.New("dnf on this server is neither dnf 4 nor dnf 5, so Dockwell can't read its updates or upgrade Docker. Reinstall the package that owns /usr/bin/dnf: dnf, or dnf5 on Fedora 41 and later")

// dnf reads updates on AlmaLinux, Rocky Linux, RHEL and Fedora.
type dnf struct{}

func (dnf) kind() dockwellv1.PackageManager { return dockwellv1.PackageManager_PACKAGE_MANAGER_DNF }

// listsTime is when dnf last fetched a repository's metadata, or the agent last
// had it do so.
func (dnf) listsTime(r *Reader) time.Time {
	cache := "var/cache/dnf"
	if r.dnfVersion() == dnf5 {
		cache = "var/cache/libdnf5"
	}
	t := r.newestModTime(cache + "/*/repodata/repomd.xml")
	if r.refreshed.After(t) {
		t = r.refreshed
	}
	return t
}

func (dnf) refresh(ctx context.Context, r *Reader) error {
	args := []string{"-q", "-y", "--refresh", "makecache"}
	res, err := r.run(ctx, "Refreshing dnf's metadata", dnfPath, RefreshTimeout, args...)
	if err != nil {
		return err
	}
	if res.code != 0 {
		return fail("Refreshing dnf's metadata", res)
	}
	return nil
}

func (dnf) list(ctx context.Context, r *Reader) ([]*dockwellv1.PackageUpdate, []string, bool, error) {
	five := r.dnfVersion() == dnf5
	args := []string{"-q", "--cacheonly", "check-update"}
	if five {
		args = []string{"-q", "--cacheonly", "repoquery", "--upgrades", "--latest-limit=1", "--queryformat", dnf5Format}
	}
	res, err := r.run(ctx, "Reading what dnf would upgrade", dnfPath, ReadTimeout, args...)
	if err != nil {
		return nil, nil, false, err
	}
	// check-update reports pending updates with status 100. repoquery
	// exits successfully whether or not it finds any.
	if res.code != 0 && (five || res.code != 100) {
		return nil, nil, false, fail("Reading what dnf would upgrade", res)
	}
	var waiting []*dockwellv1.PackageUpdate
	if five {
		waiting, err = parseDNF5Query(string(res.out))
		if err != nil {
			return nil, nil, false, err
		}
		waiting = oncePerPackage(waiting)
	} else {
		waiting = parseDnfCheckUpdate(res.out)
	}
	if len(waiting) == 0 {
		return nil, nil, true, nil
	}
	marks := true
	args = []string{"-q", "--cacheonly", "updateinfo", "list", "--security"}
	if five {
		args = []string{"-q", "--cacheonly", "advisory", "list", "--security", "--json"}
	}
	res, err = r.run(ctx, "Reading dnf's security advisories", dnfPath, ReadTimeout, args...)
	switch {
	case err != nil:
		return nil, nil, false, err
	case res.code != 0:
		// A repository with no advisories leaves what's a security fix unknown.
		r.logger.Warn("couldn't read which updates are security fixes", slog.Any("error", fail("Reading dnf's security advisories", res)))
		marks = false
	default:
		var advisories map[string]advisory
		if five {
			advisories, err = parseDNF5Advisories(res.out)
			if err != nil {
				r.logger.Warn("couldn't read dnf's security advisories", slog.Any("error", err))
				marks = false
			}
		} else {
			advisories = parseDnfUpdateinfo(res.out)
		}
		for _, p := range waiting {
			if a, ok := advisories[p.GetName()+"."+p.GetArchitecture()]; ok {
				p.Security, p.Advisory, p.Severity = true, a.id, a.severity
			}
		}
	}
	if err := rpmInstalled(ctx, r, waiting); err != nil {
		return nil, nil, false, err
	}
	return waiting, nil, marks, nil
}

// oncePerPackage keeps the first row for each package and architecture: repoquery
// prints the newest version once for each repository that offers it, where
// check-update printed it once.
func oncePerPackage(rows []*dockwellv1.PackageUpdate) []*dockwellv1.PackageUpdate {
	seen := map[string]bool{}
	out := rows[:0]
	for _, p := range rows {
		key := p.GetName() + "." + p.GetArchitecture()
		if !seen[key] {
			seen[key] = true
			out = append(out, p)
		}
	}
	return out
}

// An installed RPM lives in @System. Its original repository is a
// separate field, which is empty for available packages.
const dnf5Format = `%{name}|%{arch}|%{evr}|%{repoid}|%{from_repo}\n`

func parseDNF5Query(out string) ([]*dockwellv1.PackageUpdate, error) {
	var packages []*dockwellv1.PackageUpdate
	for line := range strings.Lines(out) {
		f := strings.Split(strings.TrimSuffix(line, "\n"), "|")
		if len(f) != 5 || f[0] == "" || !rpmID().MatchString(f[1]) || !rpmEVR().MatchString(f[2]) || f[3] == "" {
			return nil, errors.New("dnf returned an unreadable package. Check the repository metadata")
		}
		p := &dockwellv1.PackageUpdate{Name: f[0], Architecture: f[1]}
		version := strings.TrimPrefix(f[2], "0:")
		if f[3] == "@System" {
			p.Installed, p.Origin = version, f[4]
		} else {
			p.Available, p.Origin = version, f[3]
		}
		packages = append(packages, p)
	}
	return packages, nil
}

func parseDNF5Advisories(out []byte) (map[string]advisory, error) {
	var rows []struct{ Name, Severity, NEVRA string }
	if err := json.Unmarshal(out, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("dnf returned no advisory list")
	}
	found := map[string]advisory{}
	for _, row := range rows {
		name, arch, ok := splitNEVRA(row.NEVRA)
		if !ok || row.Name == "" {
			return nil, errors.New("dnf returned an incomplete security advisory")
		}
		recordAdvisory(found, name+"."+arch, row.Name, row.Severity)
	}
	return found, nil
}

// parseDnfCheckUpdate reads dnf check-update, a line at a time: a package, its new
// version and its repository. dnf puts what follows a long name on the next line,
// so a line of the name alone is joined to the next of two. Any other line, such as
// a note, is passed over without moving what follows. What it lists after
// "Obsoleting Packages" are the packages those replace.
func parseDnfCheckUpdate(out []byte) []*dockwellv1.PackageUpdate {
	var found []*dockwellv1.PackageUpdate
	var name string // a long name, waiting for its version and repository
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 64<<10), maxOutput)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "Obsoleting Packages") {
			break
		}
		f := strings.Fields(line)
		switch {
		case len(f) == 1 && strings.Contains(f[0], ".") && !strings.HasSuffix(f[0], ":"):
			name = f[0]
			continue
		case len(f) == 2 && name != "":
			f = []string{name, f[0], f[1]}
		case len(f) != 3:
			name = ""
			continue
		}
		name = ""
		dot := strings.LastIndexByte(f[0], '.')
		if dot <= 0 || !strings.ContainsAny(f[1], "0123456789") {
			continue
		}
		found = append(found, &dockwellv1.PackageUpdate{
			Name: f[0][:dot], Architecture: f[0][dot+1:], Available: f[1], Origin: f[2],
		})
	}
	return found
}

// advisory is a security advisory that names a package.
type advisory struct{ id, severity string }

// parseDnfUpdateinfo reads dnf updateinfo list: an advisory, its severity and
// kind, as "Important/Sec.", and a package it fixes, by name, epoch, version,
// release and architecture. It returns the advisory of each package by its name
// and architecture, the most severe where several name it.
func parseDnfUpdateinfo(out []byte) map[string]advisory {
	found := map[string]advisory{}
	for line := range strings.Lines(string(out)) {
		f := strings.Fields(line)
		if len(f) < 3 || !strings.Contains(f[1], "Sec") {
			continue
		}
		name, arch, ok := splitNEVRA(f[2])
		if !ok {
			continue
		}
		severity, _, _ := strings.Cut(f[1], "/")
		recordAdvisory(found, name+"."+arch, f[0], severity)
	}
	return found
}

func recordAdvisory(found map[string]advisory, key, id, severity string) {
	if was, ok := found[key]; !ok || severityRank(was.severity) < severityRank(severity) {
		found[key] = advisory{id: id, severity: severity}
	}
}

// severityRank orders advisories' severities, so the worst is the one shown.
func severityRank(s string) int {
	switch s {
	case "Critical":
		return 4
	case "Important":
		return 3
	case "Moderate":
		return 2
	case "Low":
		return 1
	}
	return 0
}

// splitNEVRA reads "openssl-libs-1:3.0.7-28.el9_4.x86_64" as its name and
// architecture: the version and release are the last two parts with a "-".
func splitNEVRA(nevra string) (name, arch string, ok bool) {
	dot := strings.LastIndexByte(nevra, '.')
	if dot <= 0 {
		return "", "", false
	}
	nevr, arch := nevra[:dot], nevra[dot+1:]
	release := strings.LastIndexByte(nevr, '-')
	if release <= 0 {
		return "", "", false
	}
	version := strings.LastIndexByte(nevr[:release], '-')
	if version <= 0 {
		return "", "", false
	}
	return nevr[:version], arch, true
}

// rpmInstalled fills in each package's installed version and description, from
// rpm. A kernel has several installed; the newest is the one it updates from.
func rpmInstalled(ctx context.Context, r *Reader, ps []*dockwellv1.PackageUpdate) error {
	args := []string{"-q", "--qf", `%{NAME}.%{ARCH}\t%|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\t%{SUMMARY}\n`, "--"}
	for _, p := range ps {
		args = append(args, p.GetName()+"."+p.GetArchitecture())
	}
	res, err := r.run(ctx, "Reading installed versions", rpmPath, ReadTimeout, args...)
	if err != nil {
		return err
	}
	// 1 is a package that isn't installed, as one an update brings in new.
	if res.code != 0 && res.code != 1 {
		return fail("Reading installed versions", res)
	}
	type found struct{ version, summary string }
	have := map[string]found{}
	for line := range strings.Lines(string(res.out)) {
		parts := strings.SplitN(strings.TrimRight(line, "\n"), "\t", 3)
		if len(parts) != 3 {
			continue
		}
		if was, ok := have[parts[0]]; !ok || compareVersions(parts[1], was.version) > 0 {
			have[parts[0]] = found{version: parts[1], summary: parts[2]}
		}
	}
	for _, p := range ps {
		if f, ok := have[p.GetName()+"."+p.GetArchitecture()]; ok {
			p.Installed, p.Summary = f.version, f.summary
		}
	}
	return nil
}

// reboot asks dnf's needs-restarting, where dnf-plugins-core has it, which says
// whether a core package was updated since the server started, and which.
func (dnf) reboot(ctx context.Context, r *Reader) (bool, []string, bool) {
	res, err := r.run(ctx, "Asking dnf whether a reboot is needed", dnfPath, ReadTimeout, "-q", "--cacheonly", "needs-restarting", "-r")
	if err != nil {
		return false, nil, false
	}
	out := string(res.out)
	switch {
	case strings.Contains(out, "Reboot is required"):
		var pkgs []string
		for line := range strings.Lines(out) {
			if name, ok := strings.CutPrefix(strings.TrimSpace(line), "* "); ok {
				pkgs = append(pkgs, name)
			}
		}
		return true, pkgs, true
	case strings.Contains(out, "Reboot should not be necessary"):
		return false, nil, true
	}
	return false, nil, false
}

// automatic says whether dnf-automatic installs updates: its install timer, or
// its plain one with apply_updates on.
func (dnf) automatic(r *Reader) *dockwellv1.AutomaticUpdates {
	if r.dnfVersion() == dnf5 {
		return dnf5Automatic(r)
	}
	if !r.exists("usr/bin/dnf-automatic") {
		return &dockwellv1.AutomaticUpdates{}
	}
	wants := "etc/systemd/system/timers.target.wants/"
	on := r.exists(wants + "dnf-automatic-install.timer")
	if !on && r.exists(wants+"dnf-automatic.timer") {
		b, _ := os.ReadFile(r.path("etc/dnf/automatic.conf"))
		for line := range strings.Lines(string(b)) {
			key, val, ok := strings.Cut(line, "=")
			if ok && strings.TrimSpace(key) == "apply_updates" {
				on = dnfApplyUpdates(val)
			}
		}
	}
	return &dockwellv1.AutomaticUpdates{Tool: "dnf-automatic", On: on}
}

// dnf5Automatic reads the automatic plugin's timer and configuration.
func dnf5Automatic(r *Reader) *dockwellv1.AutomaticUpdates {
	const timer = "dnf5-automatic.timer"
	if !r.exists("usr/lib/systemd/system/" + timer) {
		return &dockwellv1.AutomaticUpdates{}
	}
	out := &dockwellv1.AutomaticUpdates{Tool: "dnf5-automatic"}
	// dnf-automatic.timer is the unit's alias, so a link enabled under dnf 4
	// before the move to dnf 5 still runs it. A masked unit runs neither way.
	wants := "etc/systemd/system/timers.target.wants/"
	if !r.linked(wants+timer) && !r.linked(wants+"dnf-automatic.timer") || r.masked(timer) {
		return out
	}
	// The host configuration overrides the deprecated location and the shipped defaults.
	for _, path := range []string{
		"usr/share/dnf5/dnf5-plugins/automatic.conf",
		"etc/dnf/dnf5-plugins/automatic.conf",
		"etc/dnf/automatic.conf",
	} {
		b, _ := os.ReadFile(r.path(path))
		inCommands := false
		for line := range strings.Lines(string(b)) {
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "[") {
				inCommands = line == "[commands]"
				continue
			}
			key, val, ok := strings.Cut(line, "=")
			if inCommands && ok && strings.TrimSpace(key) == "apply_updates" {
				out.On = dnfApplyUpdates(val)
			}
		}
	}
	return out
}

func dnfApplyUpdates(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "yes", "true", "1", "on":
		return true
	default:
		return false
	}
}

// linked says a link or file is at p, under the root, without following it:
// an enablement link names its unit by an absolute path, which only the
// server's own root resolves.
func (r *Reader) linked(p string) bool {
	_, err := os.Lstat(r.path(p))
	return err == nil
}

// masked says systemd's unit is masked: linked to /dev/null in /etc.
func (r *Reader) masked(unit string) bool {
	to, err := os.Readlink(r.path("etc/systemd/system/" + unit))
	return err == nil && to == "/dev/null"
}
