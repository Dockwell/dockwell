// SPDX-License-Identifier: AGPL-3.0-only

package updates

import (
	"fmt"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/docker"
)

// apt-cache and apt-get excerpts, limited to the lines the transaction reads.
const cePolicy = `docker-ce:
  Installed: 5:27.3.1-1~debian.12~bookworm
  Candidate: 5:28.0.0-1~debian.12~bookworm
  Version table:
     5:28.0.0-1~debian.12~bookworm 500
        500 https://download.docker.com/linux/debian bookworm/stable amd64 Packages
docker-ce-cli:
  Installed: 5:27.3.1-1~debian.12~bookworm
  Candidate: 5:28.0.0-1~debian.12~bookworm
containerd.io:
  Installed: 1.7.22-1
  Candidate: 1.7.22-1
`

const ceMadison = `
 docker-ce | 5:30.0.0-1~debian.12~bookworm | https://download.docker.com/linux/debian bookworm/stable amd64 Packages
 docker-ce | 5:28.0.0-1~debian.12~bookworm | https://download.docker.com/linux/debian bookworm/stable amd64 Packages
 docker-ce | 5:27.3.2-1~debian.12~bookworm | https://download.docker.com/linux/debian bookworm/stable amd64 Packages
 docker-ce | 5:27.3.1-1~debian.12~bookworm | https://download.docker.com/linux/debian bookworm/stable amd64 Packages
docker-ce-cli | 5:27.3.2-1~debian.12~bookworm | https://download.docker.com/linux/debian bookworm/stable amd64 Packages
containerd.io | 1.7.22-1 | https://download.docker.com/linux/debian bookworm/stable amd64 Packages
`

const ceSimulation = `Inst docker-ce-cli [5:27.3.1-1~debian.12~bookworm] (5:27.3.2-1~debian.12~bookworm Docker CE:bookworm [amd64])
Inst docker-ce [5:27.3.1-1~debian.12~bookworm] (5:27.3.2-1~debian.12~bookworm Docker CE:bookworm [amd64])
`

func dockerStand(t *testing.T, distro, kind, policy, madison, simulation string) *Reader {
	t.Helper()
	s := newStand(t, distro)
	write(t, s.root, "run/systemd/system/marker", "", 0o600)
	s.tool(dpkgQuery, "echo '"+kind+": /usr/bin/dockerd'")
	s.tool(dpkg, `test "$1" = --compare-versions && test "$3" = gt`)
	s.tool(aptCache, fmt.Sprintf(`case "$1" in
policy) echo '%s';;
madison) echo '%s';;
depends) echo '  Depends: docker-cli';;
esac`, policy, madison))
	s.tool(aptGet, `test "$1" = --simulate || exit 9
case "$*" in *--no-install-recommends*--no-remove*) ;; *) exit 8;; esac
echo '`+simulation+"'")
	return New(Options{Root: s.root})
}

func TestDockerCEVersionsAndPins(t *testing.T) {
	const osRelease = "ID=debian\nVERSION_CODENAME=bookworm"
	r := dockerStand(t, osRelease, "docker-ce", cePolicy, ceMadison, ceSimulation)
	info := &docker.Info{Driver: "overlay2", LiveRestoreEnabled: true}
	p, err := r.PlanDockerUpgrade(t.Context(), "27.3.1", "", 0, info)
	if err != nil {
		t.Fatal(err)
	}
	if p.To != "27.3.2" || !p.Transaction.KeepsRunning || len(p.Transaction.Packages) != 2 || p.Install.Repository != "download.docker.com" {
		t.Fatal(p)
	}
	c, err := r.dockerCatalog(t.Context(), "27.3.1")
	if err != nil {
		t.Fatal(err)
	}
	if v, err := c.choose("", 28); err != nil || v != "28.0.0" {
		t.Fatal(v, err)
	}
	for _, exact := range []string{"27.3.1", "27.2.1", "30.0.0", "29.8.1"} {
		if _, err := c.choose(exact, 0); err == nil {
			t.Fatal("accepted", exact)
		}
	}
	for _, extra := range []string{"Inst curl (8.0 Debian:12 [amd64])", "Remv docker-ce", "Conf other (1.0 Debian:12 [amd64])"} {
		r := dockerStand(t, osRelease, "docker-ce", cePolicy, ceMadison, ceSimulation+extra)
		if _, err := r.PlanDockerUpgrade(t.Context(), "27.3.1", "", 0, info); err == nil {
			t.Fatal("accepted", extra)
		}
	}
}

func TestDockerDistributionSplit(t *testing.T) {
	const policy = ` 500 http://archive.ubuntu.com/ubuntu noble-updates/universe amd64 Packages
     release v=24.04,o=Ubuntu,a=noble-updates,n=noble,l=Ubuntu,c=universe,b=amd64
docker.io:
  Installed: 26.1.3-0ubuntu1~24.04.1
  Candidate: 27.5.1-0ubuntu3~24.04.2
docker-cli:
  Installed: (none)
  Candidate: 27.5.1-0ubuntu3~24.04.2
`
	const madison = ` docker.io | 27.5.1-0ubuntu3~24.04.2 | http://archive.ubuntu.com/ubuntu noble-updates/universe amd64 Packages
docker-cli | 27.5.1-0ubuntu3~24.04.2 | http://archive.ubuntu.com/ubuntu noble-updates/universe amd64 Packages
`
	const simulation = `Inst docker.io [26.1.3-0ubuntu1~24.04.1] (27.5.1-0ubuntu3~24.04.2 Ubuntu:24.04/noble-updates [amd64])
Inst docker-cli (27.5.1-0ubuntu3~24.04.2 Ubuntu:24.04/noble-updates [amd64])`
	for _, tc := range []struct {
		policy, simulation string
		allowed            bool
	}{
		{policy, simulation, true},
		{strings.ReplaceAll(policy, "o=Ubuntu", "o=Unknown"), simulation, false},
		{policy, simulation + "\nInst unknown (1 Ubuntu:24.04/noble-updates [amd64])", false},
	} {
		r := dockerStand(t, "ID=ubuntu\nVERSION_CODENAME=noble", "docker.io", tc.policy, madison, tc.simulation)
		p, err := r.PlanDockerUpgrade(t.Context(), "26.1.3", "", 0, &docker.Info{Driver: "overlay2", LiveRestoreEnabled: true})
		if (err == nil) != tc.allowed {
			t.Fatalf("allow %t: %v, %v", tc.allowed, p, err)
		}
		if err == nil && (len(p.Transaction.Packages) != 2 || p.Transaction.KeepsRunning || p.Transaction.Packages[0].Installed != "") {
			t.Fatal(p)
		}
	}
}

func TestDockerDistributionCandidate(t *testing.T) {
	const policy = ` 500 http://deb.debian.org/debian bookworm/main amd64 Packages
     release v=12,o=Debian,a=oldstable,n=bookworm,l=Debian,c=main,b=amd64
 100 http://deb.debian.org/debian bookworm-backports/main amd64 Packages
     release o=Debian Backports,a=bookworm-backports,n=bookworm-backports,l=Debian Backports,c=main,b=amd64
docker.io:
  Installed: 20.10.23+dfsg1-1
  Candidate: 20.10.24+dfsg1-1+deb12u1
`
	const madison = `docker.io | 26.1.5+dfsg1-1~bpo12+1 | http://deb.debian.org/debian bookworm-backports/main amd64 Packages
docker.io | 20.10.24+dfsg1-1+deb12u1 | http://deb.debian.org/debian bookworm/main amd64 Packages`
	const inst = "Inst docker.io [20.10.23+dfsg1-1] (20.10.24+dfsg1-1+deb12u1 Debian:12/oldstable [amd64])"
	r := dockerStand(t, "ID=debian\nVERSION_CODENAME=bookworm", "docker.io", policy, madison, inst)
	p, err := r.PlanDockerUpgrade(t.Context(), "20.10.23+dfsg1", "", 0, &docker.Info{Driver: "overlay2"})
	if err != nil || p.GetTo() != "20.10.24" {
		t.Fatal(p, err)
	}
	if _, err := r.PlanDockerUpgrade(t.Context(), "20.10.23", "26.1.5", 0, &docker.Info{Driver: "overlay2"}); err == nil {
		t.Fatal("accepted a version override for docker.io")
	}
}

func TestDockerCEUbuntuMirror(t *testing.T) {
	ubuntu := strings.NewReplacer("debian.12", "ubuntu.24.04", "bookworm", "noble", "download.docker.com/linux/debian", "mirror.example.com/linux/ubuntu")
	r := dockerStand(t, "ID=ubuntu\nVERSION_CODENAME=noble", "docker-ce", ubuntu.Replace(cePolicy), ubuntu.Replace(ceMadison), ubuntu.Replace(ceSimulation))
	p, err := r.PlanDockerUpgrade(t.Context(), "27.3.1", "27.3.2", 0, &docker.Info{Driver: "overlay2", LiveRestoreEnabled: true})
	if err != nil || p.GetInstall().GetRepository() != "mirror.example.com" || !p.Transaction.KeepsRunning {
		t.Fatal(p, err)
	}
}
