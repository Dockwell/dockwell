// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"errors"
	"slices"
	"strings"
	"testing"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
)

// The list and history excerpts are from dnf with isolated EL9 and Fedora 41
// install roots, CE RPMs and a fixture transaction tagged through libdnf.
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
	for _, osID := range []string{"almalinux", "rocky", "rhel", "fedora"} {
		t.Run(osID, func(t *testing.T) {
			ctx := t.Context()
			version, fixture := "9.5", "alma9"
			if osID == "fedora" {
				version, fixture = "41", "fedora41"
			}
			s := newStand(t, "ID="+osID+"\nVERSION_ID="+version)
			write(t, s.root, "run/systemd/system/marker", "", 0o600)
			s.tool(rpmPath, `case "$1" in
 -qf) echo docker-ce;;
 -q) printf 'docker-ce.x86_64\t3:27.5.1-1.el9\tEngine\ndocker-ce-cli.x86_64\t1:27.5.1-1.el9\tCLI\n';;
 *) exit 9;;
 esac`)
			s.tool(dnfPath, `case "$*" in
 "-q list --showduplicates "*) cat "$FIX/docker-list-`+fixture+`.txt";;
 "history info last") cat "$FIX/docker-history-`+fixture+`.txt";;
 "-y --downloadonly --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:27.5.1-1.el9.x86_64 docker-ce-cli-1:27.5.1-1.el9.x86_64") touch "$ROOT/staged";;
 "--assumeno --cacheonly "*) test -f "$ROOT/staged" || exit 9; echo '`+rpmSimulation+`'; exit 1;;
 "--assumeno --setopt=install_weak_deps=False --repo=docker-ce-stable upgrade docker-ce-3:27.5.1-1.el9.x86_64 docker-ce-cli-1:27.5.1-1.el9.x86_64") echo '`+rpmSimulation+`'; exit 1;;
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
			if osID == "fedora" {
				return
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
	s.tool(dnfPath, `case "$*" in
 "-y --downloadonly "*) exit 0;;
 "--assumeno --cacheonly "*) echo '`+strings.Replace(rpmSimulation, "docker-ce-cli", "curl", 1)+`'; exit 1;;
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
		if err := checkDNFTransaction(strings.Replace(rpmSimulation, change[0], change[1], 1), pins); err == nil {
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
	s.tool(dnfPath, `case "$1" in
 -q) echo '`+list+`';;
 --assumeno) echo '`+sim+`'; exit 1;;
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
	if err := checkDNFTransaction(strings.Replace(sim, "replacing containerd", "replacing curl", 1), u.Transaction.Packages); err == nil {
		t.Fatal("unrelated replacement")
	}
	if _, err := r.PlanDockerUpgrade(ctx, "26.1.5", "27.5.1", 0, info); err == nil {
		t.Fatal("version choice for distribution RPM")
	}
	s.tool(dnfPath, "echo '"+strings.ReplaceAll(list, "26.1.5", "24.0.1")+"'")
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

func TestDockerDNFFiltering(t *testing.T) {
	s := newStand(t, "ID=almalinux\nVERSION_ID=9")
	write(t, s.root, "run/systemd/system/marker", "", 0o600)
	s.tool(rpmPath, "echo docker-ce")
	r := New(Options{Root: s.root})
	s.tool(dnfPath, `case "$*" in
 "-q list --showduplicates "*) sed '/27.5.1/d' "$FIX/docker-list-alma9.txt";;
 "-q --cacheonly --disableexcludes=all --disableplugin=versionlock list --showduplicates docker-ce") cat "$FIX/docker-list-alma9.txt";;
 *) exit 9;;
 esac`)
	if got := r.DockerInstall(t.Context(), "27.5.0").Refusal; got != errDNFFiltered.Error() {
		t.Fatal(got)
	}
	for _, reason := range []string{"filtered out by exclude filtering", "filtered by versionlock"} {
		s.tool(dnfPath, `case "$*" in
 "-q list --showduplicates "*) cat "$FIX/docker-list-alma9.txt";;
 "--assumeno "*) echo '`+reason+`' >&2; exit 1;;
 *) exit 9;;
 esac`)
		_, err := r.PlanDockerUpgrade(t.Context(), "27.5.0", "", 0, &docker.Info{Driver: "overlay2"})
		if !errors.Is(err, errDNFFiltered) {
			t.Fatalf("%s: %v", reason, err)
		}
	}
}
