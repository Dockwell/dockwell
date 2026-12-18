// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

// The dnf 4 list and history excerpts use an isolated EL9 install root.
const rpmSimulation = `Dependencies resolved.
================================================================================
 Package            Arch        Version             Repository             Size
================================================================================
Upgrading:
 docker-ce          x86_64      3:27.5.1-1.el9      docker-ce-stable       27 M
 docker-ce-cli      x86_64      1:27.5.1-1.el9      docker-ce-stable      8.1 M

Transaction Summary
================================================================================
Upgrade  2 Packages

Total size: 35 M
Operation aborted.`

func TestDockerRPMs(t *testing.T) {
	for _, osID := range []string{"almalinux", "rocky", "rhel"} {
		t.Run(osID, func(t *testing.T) {
			ctx := t.Context()
			s := newStand(t, "ID="+osID+"\nVERSION_ID=9.5")
			write(t, s.root, "run/systemd/system/marker", "", 0o600)
			s.tool(rpmPath, `case "$1" in
 -qf) echo docker-ce;;
 -q) printf 'docker-ce.x86_64\t3:27.5.1-1.el9\tEngine\ndocker-ce-cli.x86_64\t1:27.5.1-1.el9\tCLI\n';;
 *) exit 9;;
 esac`)
			s.dnf4Tool(`case "$*" in
 "-q list --showduplicates "*) cat "$FIX/docker-list-alma9.txt";;
 "history info last") cat "$FIX/docker-history-alma9.txt";;
 "-y --downloadonly --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:27.5.1-1.el9.x86_64 docker-ce-cli-1:27.5.1-1.el9.x86_64") touch "$ROOT/staged";;
 "--assumeno --cacheonly "*) test -f "$ROOT/staged" || exit 9; echo '` + rpmSimulation + `'; exit 1;;
 "--assumeno --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:27.5.1-1.el9.x86_64 docker-ce-cli-1:27.5.1-1.el9.x86_64") echo '` + rpmSimulation + `'; exit 1;;
 *) exit 9;;
 esac`)
			r := New(Options{Root: s.root})
			i := r.DockerInstall(ctx, "27.5.0")
			if i.Repository != "docker-ce-stable" || !slices.Equal(i.Versions, []string{"27.5.1", "27.5.0"}) {
				t.Fatal(i)
			}
			if got := r.DockerRecovery(ctx, "engine-fixture"); got != "dnf history undo 1" {
				t.Fatal(got)
			}
			if got := r.DockerRecovery(ctx, "different"); got != "dnf history list" {
				t.Fatal(got)
			}
			if s.called("dnf_history_undo") != 0 {
				t.Fatal("executed recovery")
			}
			u, err := r.PlanDockerUpgrade(ctx, "27.5.0", "", 0, &docker.Info{Driver: "overlay2", LiveRestoreEnabled: true})
			if err != nil {
				t.Fatal(err)
			}
			if !u.Transaction.KeepsRunning || !slices.Equal(u.PermittedPackages, ceNames[:3]) || len(u.Transaction.Packages) != 2 {
				t.Fatal(u)
			}
			if r.exists("staged") {
				t.Fatal("downloaded RPMs during review")
			}
			if err := r.StageDockerRPMs(ctx, u.Transaction.Packages); err != nil {
				t.Fatal(err)
			}
			if err := r.CheckDockerPins(ctx, u.Transaction.Packages); err != nil {
				t.Fatal(err)
			}
			s.tool(systemdRun, `case "$*" in
 *"/usr/bin/dnf -y --cacheonly --comment=engine-fixture --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:27.5.1-1.el9.x86_64 docker-ce-cli-1:27.5.1-1.el9.x86_64") exit 0;;
 *) exit 8;;
 esac`)
			if err := r.StartDockerUnit(ctx, "engine-fixture", s.root, u.Transaction.Packages); err != nil {
				t.Fatal(err)
			}
			u.Transaction.Packages[0].Available = "3:27.5.2-1.el9"
			if err := r.CheckDockerPins(ctx, u.Transaction.Packages); err == nil {
				t.Fatal("accepted wrong installed version")
			}
		})
	}
}

func TestDockerDNFRejectsUnreviewedTransactions(t *testing.T) {
	pins := []*v1.PackageUpdate{{Name: "docker-ce", Architecture: "x86_64", Available: "3:27.5.1-1.el9", Origin: "docker-ce-stable"}, {Name: "docker-ce-cli", Architecture: "x86_64", Available: "1:27.5.1-1.el9", Origin: "docker-ce-stable"}}
	s := newStand(t, "ID=almalinux\nVERSION_ID=9")
	s.dnf4Tool(`case "$*" in
 "-y --downloadonly "*) exit 0;;
 "--assumeno --cacheonly "*) echo '` + strings.Replace(rpmSimulation, "docker-ce-cli", "curl", 1) + `'; exit 1;;
 *) exit 9;;
 esac`)
	if err := New(Options{Root: s.root}).StageDockerRPMs(t.Context(), pins); err == nil || !strings.Contains(err.Error(), "unreviewed package") {
		t.Fatalf("changed cache after download: %v", err)
	}
	for _, change := range [][2]string{
		{"docker-ce-cli", "curl"},
		{"1:27.5.1", "2:27.5.1"},
		{"Upgrading:", "Downgrading:"},
		{"docker-ce-stable", "third-party"},
		{"2 Packages", "1 Package"},
		{"Upgrade  2 Packages", "Upgrade  2 Packages\nRemove 1 Package"},
		{"Transaction Summary", "Installing dependencies:\n curl x86_64 8.0-1.el9 baseos 1 M\nTransaction Summary"},
		{"Transaction Summary", "Removing:\n runc x86_64 1.0-1.el9 @baseos 1 M\nTransaction Summary"},
	} {
		if err := checkDNFTransaction(strings.Replace(rpmSimulation, change[0], change[1], 1), pins, false); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
}

func TestDockerMobyEngine(t *testing.T) {
	ctx := t.Context()
	s := newStand(t, "ID=fedora\nVERSION_ID=41")
	write(t, s.root, "run/systemd/system/marker", "", 0o600)
	s.tool(rpmPath, "echo moby-engine")
	const list = `Installed packages
moby-engine.x86_64 26.1.5-1.fc41 fedora
containerd.x86_64 1.7.21-1.fc41 fedora
Available packages
moby-engine.x86_64 28.1.1-1.fc41 other
moby-engine.x86_64 27.5.1-1.fc41 updates
containerd.x86_64 1.7.25-1.fc41 updates`
	const sim = `Package Arch Version Repository Size
Upgrading:
 moby-engine x86_64 0:27.5.1-1.fc41 updates 45 MiB
   replacing moby-engine x86_64 0:26.1.5-1.fc41 fedora 43 MiB
 containerd x86_64 0:1.7.25-1.fc41 updates 32 MiB
   replacing containerd x86_64 0:1.7.21-1.fc41 fedora 31 MiB
Transaction Summary:
 Upgrading: 2 packages
 Replacing: 2 packages
Operation aborted by the user.`
	s.dnf4Tool(`case "$1" in
 -q) echo '` + list + `';;
 --assumeno) echo '` + sim + `'; exit 1;;
 *) exit 9;;
 esac`)
	r := New(Options{Root: s.root})
	info := &docker.Info{Driver: "overlay2", LiveRestoreEnabled: true}
	u, err := r.PlanDockerUpgrade(ctx, "26.1.5", "", 0, info)
	if err != nil {
		t.Fatal(err)
	}
	if u.To != "27.5.1" || u.Transaction.KeepsRunning || !slices.Equal(u.PermittedPackages, []string{"moby-engine", "containerd"}) {
		t.Fatal(u)
	}
	if err := checkDNFTransaction(strings.Replace(sim, "replacing containerd", "replacing curl", 1), u.Transaction.Packages, true); err == nil {
		t.Fatal("unrelated replacement")
	}
	if _, err := r.PlanDockerUpgrade(ctx, "26.1.5", "27.5.1", 0, info); err == nil {
		t.Fatal("version choice for distribution RPM")
	}
	s.dnf4Tool("echo '" + strings.ReplaceAll(list, "26.1.5", "24.0.1") + "'")
	if _, err := r.PlanDockerUpgrade(ctx, "24.0.1", "", 0, &docker.Info{Driver: "devicemapper"}); err == nil || !strings.Contains(err.Error(), "storage driver") {
		t.Fatal(err)
	}
	for _, id := range []string{"alpine", "rocky", "rhel", "almalinux"} {
		root := newStand(t, "ID="+id+"\nVERSION_ID=8").root
		if New(Options{Root: root}).DockerInstall(ctx, "27.5.0").Refusal == "" {
			t.Fatal(id)
		}
	}
}

func TestDockerRejectsUnknownDNF(t *testing.T) {
	s := newStand(t, "ID=fedora\nVERSION_ID=41")
	write(t, s.root, "run/systemd/system/marker", "", 0o600)
	s.tool(rpmPath, "echo docker-ce")
	s.tool(dnfPath, "exit 9")
	r := New(Options{Root: s.root})
	ctx := t.Context()
	pins := []*v1.PackageUpdate{{Name: "docker-ce"}}
	if got := r.DockerInstall(ctx, "27.5.0").GetRefusal(); got != errUnknownDNF.Error() {
		t.Errorf("Docker install: %q", got)
	}
	if err := r.StageDockerRPMs(ctx, pins); !errors.Is(err, errUnknownDNF) {
		t.Errorf("stage Docker RPMs: %v", err)
	}
	if err := r.StartDockerUnit(ctx, "engine-fixture", s.root, pins); !errors.Is(err, errUnknownDNF) {
		t.Errorf("start Docker unit: %v", err)
	}
	if got := r.DockerRecovery(ctx, "engine-fixture"); got != "dnf history list" {
		t.Errorf("Docker recovery: %q", got)
	}
	if s.called("dnf_") != 0 {
		t.Fatalf("ran unknown dnf: %v", s.calls())
	}
}

func TestDockerDNFFiltering(t *testing.T) {
	s := newStand(t, "ID=almalinux\nVERSION_ID=9")
	write(t, s.root, "run/systemd/system/marker", "", 0o600)
	s.tool(rpmPath, "echo docker-ce")
	r := New(Options{Root: s.root})
	s.dnf4Tool(`case "$*" in
 "-q list --showduplicates "*) sed '/27.5.1/d' "$FIX/docker-list-alma9.txt";;
 "-q --cacheonly --disableexcludes=all --disableplugin=versionlock list --showduplicates docker-ce") cat "$FIX/docker-list-alma9.txt";;
 *) exit 9;;
 esac`)
	if got := r.DockerInstall(t.Context(), "27.5.0").Refusal; got != errDNFFiltered.Error() {
		t.Fatal(got)
	}
	for _, reason := range []string{"filtered out by exclude filtering", "filtered by versionlock"} {
		s.dnf4Tool(`case "$*" in
 "-q list --showduplicates "*) cat "$FIX/docker-list-alma9.txt";;
 "--assumeno "*) echo '` + reason + `' >&2; exit 1;;
 *) exit 9;;
 esac`)
		_, err := r.PlanDockerUpgrade(t.Context(), "27.5.0", "", 0, &docker.Info{Driver: "overlay2"})
		if !errors.Is(err, errDNFFiltered) {
			t.Fatalf("%s: %v", reason, err)
		}
	}
}

// Recorded with LC_ALL=C in TestDNF5DockerUpgradeOnRealDocker, run
// https://github.com/Dockwell/dockwell/actions/runs/50035104855.
// The security advisory comes from Fedora 41's archived updates in that run.
func fedoraStand(t *testing.T) *stand {
	t.Helper()
	s := newStand(t, "ID=fedora\nVERSION_ID=41")
	write(t, s.root, "run/systemd/system/marker", "", 0o600)
	s.tool(rpmPath, `case "$1" in
 -qf) echo docker-ce;;
 -q) cat "$FIX/docker-installed-fedora41.txt";;
 *) exit 9;;
 esac`)
	s.tool("/usr/bin/dnf5", `simulate() {
 cat "$FIX/docker-transaction-fedora41.txt"
 cat "$FIX/docker-transaction-stderr-fedora41.txt" >&2
 exit 1
}
case "$*" in
 "-q repoquery --installed --available --queryformat `+dnf5Format+` "*) cat "$FIX/docker-list-fedora41.txt";;
 "-q --cacheonly repoquery --upgrades --latest-limit=1 --queryformat `+dnf5Format+`") cat "$FIX/docker-updates-fedora41.txt";;
 "-q --cacheonly advisory list --security --json") cat "$FIX/docker-advisories-fedora41.txt";;
 "history info last") cat "$FIX/docker-history-fedora41.txt";;
 "-y --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:28.5.2-1.fc41.x86_64 docker-ce-cli-1:28.5.2-1.fc41.x86_64 --downloadonly") touch "$ROOT/staged";;
 "--assumeno --cacheonly "*) test -f "$ROOT/staged" || exit 9; simulate;;
 "--assumeno --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:28.5.2-1.fc41.x86_64 docker-ce-cli-1:28.5.2-1.fc41.x86_64") simulate;;
 *) exit 9;;
 esac`)
	if err := os.Symlink("dnf5", filepath.Join(s.root, "usr", "bin", "dnf")); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestDNF5UpdateRead(t *testing.T) {
	s := fedoraStand(t)
	write(t, s.root, "var/cache/libdnf5/docker-ce-stable/repodata/repomd.xml", "", 0o600)
	got, err := New(Options{Root: s.root}).Read(t.Context(), true, false)
	if err != nil || got.GetListsTime() == nil || !got.GetMarksSecurity() || len(got.GetPackages()) != 2 || got.RefreshError != "" {
		t.Fatalf("updates: %v, %v", got, err)
	}
	p := byName(got.Packages, "docker-ce")
	if p.GetAvailable() != "3:28.5.2-1.fc41" || p.GetInstalled() != "3:28.5.1-1.fc41" || p.GetOrigin() != "docker-ce-stable" || p.GetArchitecture() != "x86_64" || p.GetSecurity() {
		t.Fatal(p)
	}
	advisories := fixture(t, "dnf-security-fedora41.txt")
	found, err := parseDNF5Advisories(advisories)
	if err != nil || found["openssl-libs.x86_64"] != (advisory{"FEDORA-2025-e6f76d56fc", "Moderate"}) {
		t.Fatalf("advisories: %v, %v", found, err)
	}
	if _, err := parseDNF5Advisories(advisories[:len(advisories)/2]); err == nil {
		t.Fatal("accepted truncated advisories")
	}
}

func TestDockerDNF5(t *testing.T) {
	s := fedoraStand(t)
	r := New(Options{Root: s.root})
	ctx := t.Context()
	u, err := r.PlanDockerUpgrade(ctx, "28.5.1", "28.5.2", 0, &docker.Info{Driver: "overlay2", LiveRestoreEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if u.Install.Repository != "docker-ce-stable" || !slices.Equal(u.Install.Versions, []string{"28.5.2", "28.5.1"}) || !u.Transaction.KeepsRunning || !slices.Equal(u.PermittedPackages, ceNames[:3]) || len(u.Transaction.Packages) != 2 || r.exists("staged") {
		t.Fatal(u)
	}
	if err := r.StageDockerRPMs(ctx, u.Transaction.Packages); err != nil {
		t.Fatal(err)
	}
	if err := r.CheckDockerPins(ctx, u.Transaction.Packages); err == nil {
		t.Fatal("accepted old installed versions")
	}
	if _, err := r.PlanDockerUpgrade(ctx, "28.5.1", "28.5.3", 0, &docker.Info{Driver: "overlay2"}); err == nil {
		t.Fatal("accepted unavailable version")
	}
	table := string(fixture(t, "docker-transaction-fedora41.txt"))
	for _, bad := range []string{
		strings.Replace(table, "replacing docker-ce ", "replacing curl ", 1),
		strings.Replace(table, "3:28.5.1", "3:28.5.0", 1),
		strings.Replace(table, "Replacing:", "Removing:", 1),
		strings.Split(table, "Replacing:")[0],
	} {
		if err := checkDNFTransaction(bad, u.Transaction.Packages, true); err == nil {
			t.Fatalf("accepted transaction: %s", bad)
		}
	}
	for _, test := range []struct {
		name string
		code int
		want string
	}{
		{"nothing", 0, "no Docker RPMs to upgrade"},
		{"missing", 1, "No match for argument"},
		{"held", 1, errDNFFiltered.Error()},
	} {
		t.Run(test.name, func(t *testing.T) {
			stream := 2
			if test.code == 0 {
				stream = 1
			}
			s.tool("/usr/bin/dnf5", fmt.Sprintf(`cat "$FIX/docker-%s-fedora41.txt" >&%d; exit %d`, test.name, stream, test.code))
			err := r.simulateDockerRPMs(t.Context(), u.Transaction.Packages, "--assumeno")
			if err == nil || !strings.Contains(err.Error(), test.want) {
				t.Fatal(err)
			}
		})
	}
}

func TestDNF5FilteredAndIncompleteCatalog(t *testing.T) {
	s := fedoraStand(t)
	r := New(Options{Root: s.root})
	s.tool("/usr/bin/dnf5", `case "$*" in
 "-q repoquery "*) grep -v '^docker-ce|' "$FIX/docker-list-fedora41.txt";;
 "-q --cacheonly --setopt=disable_excludes=* repoquery "*) cat "$FIX/docker-list-fedora41.txt";;
 *) exit 9;;
 esac`)
	if got := r.DockerInstall(t.Context(), "28.5.1").Refusal; got != errDNFFiltered.Error() {
		t.Fatal(got)
	}
	for _, cmd := range []string{
		`cut -d'|' -f1-4 "$FIX/docker-list-fedora41.txt"`,
		`cat "$FIX/docker-list-fedora41.txt" "$FIX/docker-list-fedora41.txt"`,
	} {
		s.tool("/usr/bin/dnf5", cmd)
		if got := r.DockerInstall(t.Context(), "28.5.1"); got.Refusal == "" {
			t.Fatal(got)
		}
	}
}

func TestDNF5HistoryNeedsCompletedUpgrade(t *testing.T) {
	s := fedoraStand(t)
	r := New(Options{Root: s.root})
	const unit = "engine-f05a28cd91d82c9dc47171dc9e02779311d1f6d363bfcc97b173d10b9e8beb1e"
	if got := r.DockerRecovery(t.Context(), unit); got != "dnf history undo 4" {
		t.Fatal(got)
	}
	if got := r.DockerRecovery(t.Context(), "unrelated"); got != "dnf history list" {
		t.Fatal(got)
	}
	for _, edit := range []string{"/Status/d", "/Comment/d", "/Replaced/,$d", "/Transaction ID/d"} {
		s.tool("/usr/bin/dnf5", `sed '`+edit+`' "$FIX/docker-history-fedora41.txt"`)
		if got := r.DockerRecovery(t.Context(), unit); got != "dnf history list" {
			t.Fatalf("%s: %s", edit, got)
		}
	}
}

// Two repositories offering the same newest version list the package once, as
// check-update did.
func TestDNF5UpdatesOncePerPackage(t *testing.T) {
	rows, err := parseDNF5Query("docker-ce|x86_64|3:28.5.2-1.fc41|docker-ce-stable|\ndocker-ce|x86_64|3:28.5.2-1.fc41|docker-ce-mirror|\nopenssl-libs|x86_64|1:3.2.6-1.fc41|updates|\n")
	if err != nil {
		t.Fatal(err)
	}
	got := oncePerPackage(rows)
	if len(got) != 2 || got[0].GetOrigin() != "docker-ce-stable" || got[1].GetName() != "openssl-libs" {
		t.Fatalf("listed %v", got)
	}
}
