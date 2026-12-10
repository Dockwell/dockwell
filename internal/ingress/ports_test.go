// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"context"
	"encoding/binary"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

// proc is a /proc to test with.
type proc struct {
	t    *testing.T
	root string
}

func newProc(t *testing.T) *proc {
	t.Helper()
	p := &proc{t: t, root: t.TempDir()}
	if err := os.MkdirAll(filepath.Join(p.root, "net"), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

const procHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n"

// listen adds a socket on a port to the kernel's table.
func (p *proc) listen(table string, port int, state, inode string) {
	p.t.Helper()
	path := filepath.Join(p.root, "net", table)
	b, err := os.ReadFile(path)
	if err != nil {
		b = []byte(procHeader)
	}
	line := fmt.Sprintf("   0: 00000000:%04X 00000000:0000 %s 00000000:00000000 00:00000000 00000000     0        0 %s 1 0000000000000000 100 0 0 10 0\n", port, state, inode)
	if err := os.WriteFile(path, append(b, line...), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// process adds a process that holds sockets.
func (p *proc) process(pid int, comm, cgroup string, inodes ...string) {
	p.t.Helper()
	dir := filepath.Join(p.root, strconv.Itoa(pid))
	if err := os.MkdirAll(filepath.Join(dir, "fd"), 0o700); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "comm"), []byte(comm+"\n"), 0o600); err != nil {
		p.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "cgroup"), []byte(cgroup+"\n"), 0o600); err != nil {
		p.t.Fatal(err)
	}
	for i, inode := range inodes {
		if err := os.Symlink("socket:["+inode+"]", filepath.Join(dir, "fd", strconv.Itoa(i+3))); err != nil {
			p.t.Fatal(err)
		}
	}
}

func holdersOn(t *testing.T, e *dockertest.Engine, p *proc) *Holders {
	t.Helper()
	return &Holders{Client: e.Client(), Proc: p.root, PID: 99}
}

func TestFreePortsHaveNoHolders(t *testing.T) {
	p := newProc(t)
	p.listen("tcp", 22, "0A", "1")
	p.listen("tcp", 80, "01", "2") // an established connection, not a listener
	h := holdersOn(t, dockertest.New(t), p)
	got, err := h.Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Errorf("Of = %+v, want none", got)
	}
}

// The way this project's owner will first meet it: 1Panel's OpenResty on the
// server, as a container on the host network.
func TestAProxyInAContainerIsNamed(t *testing.T) {
	e := dockertest.New(t)
	c := e.AddContainer(docker.Container{Name: "/1Panel-openresty-abc12"})
	p := newProc(t)
	p.listen("tcp", 80, "0A", "11")
	p.listen("tcp6", 443, "0A", "12")
	p.listen("udp", 443, "07", "13")
	p.process(1234, "nginx", "0::/system.slice/docker-"+c.ID+".scope", "11", "12", "13")
	got, err := holdersOn(t, e, p).Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 {
		t.Fatalf("Of = %+v, want each port", got)
	}
	for _, h := range got {
		if !strings.Contains(h.Words, "nginx") || !strings.Contains(h.Words, "1Panel-openresty-abc12") {
			t.Errorf("%+v doesn't name the process and its container", h)
		}
	}
	err = portsTaken(got, "Caddy")
	for _, want := range []string{"Port 80 is held by nginx, in the container 1Panel-openresty-abc12", "Caddy can't start", "keeps running", "Stop that proxy, or publish the service's port and point that proxy at it"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal %q doesn't say %q", err, want)
		}
	}
}

func TestAProcessOnTheServerIsNamed(t *testing.T) {
	p := newProc(t)
	p.listen("tcp", 80, "0A", "21")
	p.process(50, "apache2", "0::/system.slice/apache2.service", "21")
	got, err := holdersOn(t, dockertest.New(t), p).Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Words != "apache2" || got[0].Port.Number != 80 {
		t.Errorf("Of = %+v", got)
	}
}

// With Docker's userland proxy off a published port has no listening socket,
// yet Docker's rules take its traffic, so a bind would succeed and serve none.
func TestAPublishedPortIsNamedThoughNothingListens(t *testing.T) {
	e := dockertest.New(t)
	e.AddContainer(docker.Container{
		Name: "/shop", State: docker.State{Running: true, Status: "running"},
		HostConfig: docker.HostConfig{PortBindings: map[string][]docker.PortBinding{"8443/tcp": {{HostPort: "443"}}}},
	})
	got, err := holdersOn(t, e, newProc(t)).Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Port != (Port{Number: 443}) || !strings.Contains(got[0].Words, "the container shop") {
		t.Errorf("Of = %+v", got)
	}
}

// An agent that isn't root can't read other users' processes, so it says which
// port, and how to find out.
func TestWhatTheAgentCantNameItSaysHowToFind(t *testing.T) {
	p := newProc(t)
	p.listen("tcp", 80, "0A", "31")
	got, err := holdersOn(t, dockertest.New(t), p).Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Unknown {
		t.Fatalf("Of = %+v", got)
	}
	if msg := portsTaken(got, "Caddy").Error(); !strings.Contains(msg, "ss -ltnp 'sport = :80'") {
		t.Errorf("%q doesn't say how to find what holds it", msg)
	}
}

func TestThisProcessIsThePanel(t *testing.T) {
	p := newProc(t)
	p.listen("tcp6", 443, "0A", "41")
	p.process(99, "dockwell", "0::/system.slice/dockwell.service", "41")
	got, err := holdersOn(t, dockertest.New(t), p).Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Self {
		t.Errorf("Of = %+v, want this process", got)
	}
}

func TestAContainerIDIsFoundInEitherCgroupForm(t *testing.T) {
	id := strings.Repeat("ab12", 16)
	for _, line := range []string{
		"0::/system.slice/docker-" + id + ".scope",
		"12:cpu:/docker/" + id,
		"0::/docker/" + id,
	} {
		m := containerID().FindStringSubmatch(line)
		if len(m) != 2 || m[1] != id {
			t.Errorf("%q gave %v", line, m)
		}
	}
	if containerID().MatchString("0::/user.slice/user-1000.slice") {
		t.Error("a user's cgroup read as a container's")
	}
}

func TestDNSSaysWhatItSees(t *testing.T) {
	addrs := func(list ...string) []netip.Addr {
		var out []netip.Addr
		for _, a := range list {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		found []netip.Addr
		err   error
		here  []netip.Addr
		want  resource.DomainState
	}{
		{"a record here", addrs("203.0.113.9"), nil, addrs("203.0.113.9", "10.0.0.5"), resource.DomainHere},
		{"one of two here", addrs("198.51.100.1", "2001:db8::9"), nil, addrs("2001:db8::9"), resource.DomainHere},
		{"an IPv4-mapped address here", addrs("::ffff:203.0.113.9"), nil, addrs("203.0.113.9"), resource.DomainHere},
		{"no record", nil, nil, addrs("203.0.113.9"), resource.DomainNoRecord},
		{"elsewhere", addrs("198.51.100.1"), nil, addrs("203.0.113.9"), resource.DomainElsewhere},
		{"behind NAT", addrs("198.51.100.1"), nil, addrs("10.0.0.5"), resource.DomainCantTell},
		{"behind carrier-grade NAT", addrs("198.51.100.1"), nil, addrs("100.64.0.5"), resource.DomainCantTell},
		{"behind NAT, with mihomo's TUN up", addrs("203.0.113.51"), nil, addrs("172.16.0.5", "198.18.0.1"), resource.DomainCantTell},
		{"a shared record is no public address", addrs("100.64.0.9"), nil, addrs("10.0.0.5"), resource.DomainElsewhere},
		{"a private record elsewhere", addrs("10.0.0.9"), nil, addrs("10.0.0.5"), resource.DomainElsewhere},
		{"DNS failing", nil, context.DeadlineExceeded, addrs("203.0.113.9"), resource.DomainUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &DNS{
				Lookup: func(context.Context, string) ([]netip.Addr, error) { return tc.found, tc.err },
				Addrs:  func() ([]netip.Addr, error) { return tc.here, nil },
			}
			got := d.Check(t.Context(), "app.example.com")
			if got.State != tc.want {
				t.Errorf("State = %d, want %d: %+v", got.State, tc.want, got)
			}
		})
	}
}

// Aliyun behind 1:1 NAT with mihomo's TUN up on its default, 198.18.0.1: DNS is
// right, and neither address here is one to point it at.
func TestATunsAddressIsNowhereToPointDNS(t *testing.T) {
	d := &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.51")}, nil
		},
		Addrs: func() ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("172.16.0.5"), netip.MustParseAddr("198.18.0.1")}, nil
		},
	}
	check := d.Check(t.Context(), "app.example.com")
	if check.State != resource.DomainCantTell {
		t.Errorf("state = %d, want it can't tell, as no address here is public", check.State)
	}
	msg := certMessage("app.example.com", CertState{Phase: CertFailed, Problem: ProblemDNS}, check)
	if strings.Contains(msg, "server, 198.18.0.1") {
		t.Errorf("it says to point DNS at the TUN's address: %q", msg)
	}
}

// A TUN device is a program's, by kind, whatever address it took, which the kernel
// tells from a file only such a device has. A PPPoE link is point-to-point too,
// and holds a server's real address, so that isn't how to tell.
func TestATunIsToldByKindNotByItsAddress(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"eth0", "ppp0", "wg0", "Meta"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(root, "Meta", "tun_flags"), []byte("0x1001\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	was := sysClassNet
	sysClassNet = root
	t.Cleanup(func() { sysClassNet = was })
	all := []ownInterface{
		{name: "eth0", addrs: []netip.Addr{netip.MustParseAddr("172.16.0.5")}},
		{name: "docker0", addrs: []netip.Addr{netip.MustParseAddr("172.17.0.1")}},
		{name: "Meta", addrs: []netip.Addr{netip.MustParseAddr("11.0.0.1")}},
		{name: "ppp0", addrs: []netip.Addr{netip.MustParseAddr("198.51.100.20")}},
	}
	if got, want := addrWords(serving(all)), []string{"172.16.0.5", "198.51.100.20"}; !slices.Equal(got, want) {
		t.Errorf("a domain could point at %v, want %v", got, want)
	}
	for _, tc := range []struct{ name, outbound, want string }{
		{"the route goes through the TUN", "11.0.0.1", "172.16.0.5"},
		{"the route goes through eth0", "172.16.0.5", "172.16.0.5"},
		{"the route goes through a bridge, which isn't a TUN", "172.17.0.1", "172.17.0.1"},
		{"the address is on no interface", "192.168.9.9", "192.168.9.9"},
		{"not an address", "127.0.0.1", "127.0.0.1"},
	} {
		if got := ownAddress(tc.outbound, all); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := ownAddress("11.0.0.1", all[2:3]); got != "11.0.0.1" {
		t.Errorf("with nothing else there, it went with %q", got)
	}
}

// A public address the control plane knows beyond the interfaces reads as this
// server, and only a way in makes a record that points anywhere else point elsewhere.
func TestDNSReadsAPublicAddressKnownBeyondTheInterfaces(t *testing.T) {
	addrs := func(list ...string) []netip.Addr {
		out := make([]netip.Addr, len(list))
		for i, s := range list {
			out[i] = netip.MustParseAddr(s)
		}
		return out
	}
	public := netip.MustParseAddr("203.0.113.50")
	for _, tc := range []struct {
		name  string
		found []netip.Addr
		wayIn bool
		want  resource.DomainState
	}{
		{"the record points at it", addrs("203.0.113.50"), true, resource.DomainHere},
		{"the record points at it, as a way out", addrs("203.0.113.50"), false, resource.DomainHere},
		{"another address, with a way in known", addrs("198.51.100.1"), true, resource.DomainElsewhere},
		{"another address, with only a way out known", addrs("198.51.100.1"), false, resource.DomainCantTell},
		{"no record yet", nil, true, resource.DomainNoRecord},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &DNS{
				Lookup: func(context.Context, string) ([]netip.Addr, error) { return tc.found, nil },
				Addrs:  func() ([]netip.Addr, error) { return addrs("10.0.0.25"), nil },
				Told:   []*agentv1.KnownAddress{{Address: public.String(), WayIn: tc.wayIn}},
			}
			got := d.Check(t.Context(), "app.example.com")
			if got.State != tc.want {
				t.Errorf("State = %d, want %d: %+v", got.State, tc.want, got)
			}
			if !slices.Contains(got.Public, public.String()) || !slices.Contains(got.Here, public.String()) {
				t.Errorf("it doesn't carry the address: %+v", got)
			}
		})
	}
}

// The words say what's known of the way in: none of a server behind NAT as it was,
// and the plain record once something proved it.
func TestTheWordsUseThePublicAddress(t *testing.T) {
	proved := &resource.DomainCheck{State: resource.DomainNoRecord, Public: []string{"203.0.113.50"}, Here: []string{"10.0.0.25", "203.0.113.50"}}
	router := &resource.DomainCheck{State: resource.DomainNoRecord, Public: []string{"203.0.113.7"}, Unproven: []string{"203.0.113.7"}, Here: []string{"192.168.1.20", "203.0.113.7"}}
	carrier := &resource.DomainCheck{State: resource.DomainNoRecord, Carrier: true, Here: []string{"100.72.1.2"}}
	pending := CertState{Phase: CertPending}
	for _, tc := range []struct {
		name  string
		check *resource.DomainCheck
		says  string
		never string
	}{
		{"known", proved, "Point an A record at this server, 203.0.113.50.", "10.0.0.25"},
		{"looked up, not on a cloud", router, "Point an A record at 203.0.113.7, which is how this server reaches the internet. If it's behind a router, that record won't reach it without a forwarded port, and a tunnel needs neither.", "192.168.1.20"},
		{"behind carrier NAT", carrier, "so a DNS record can't reach it, and neither can a forwarded port", "Point an A record"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := certMessage("app.example.com", pending, tc.check)
			if !strings.Contains(msg, tc.says) || strings.Contains(msg, tc.never) {
				t.Errorf("it says %q", msg)
			}
		})
	}
	msg := certMessage("app.example.com", CertState{Phase: CertFailed, Problem: ProblemConnection}, proved)
	if !strings.Contains(msg, "behind NAT") {
		t.Errorf("knowing its address doesn't put it on an interface: %q", msg)
	}
}

// As the control plane comes to know the address, a domain waiting on it reads
// again by it, with nobody waiting a minute to see.
func TestAPublicAddressArrivingChangesWhatADomainSays(t *testing.T) {
	s := newSetup(t)
	found := []netip.Addr{netip.MustParseAddr("203.0.113.50")}
	s.DNS = &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) { return found, nil },
		Addrs:  func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.25")}, nil },
	}
	s.apply(t, "www", spec("app.example.com", "", "web", 80))
	s.proxy.certs = map[string]CertState{"app.example.com": {Phase: CertPending}}
	s.watchOnce(t.Context())
	if got := s.Domains()[0].GetDns().GetState(); got != dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_CANT_TELL {
		t.Fatalf("behind NAT with nothing known, it reads %v", got)
	}
	s.SetPublicAddress(&agentv1.PublicAddress{Addresses: []*agentv1.KnownAddress{{Address: "203.0.113.50", WayIn: true}}})
	select {
	case <-s.watchWakes():
	default:
		t.Error("nothing woke the watch")
	}
	s.watchOnce(t.Context())
	if got := s.Domains()[0].GetDns(); got.GetState() != dockwellv1.DomainCheckState_DOMAIN_CHECK_STATE_POINTS_HERE || !slices.Contains(got.GetPublicAddresses(), "203.0.113.50") {
		t.Errorf("once known, it reads %v", got)
	}
	if s.proxy.retries != 1 {
		t.Errorf("tried again %d times, with DNS now reading as here", s.proxy.retries)
	}
}

func TestAFailureIsReadByItsProblemType(t *testing.T) {
	for _, tc := range []struct {
		text string
		want Problem
	}{
		{"HTTP 400 urn:ietf:params:acme:error:dns - DNS problem: NXDOMAIN looking up A for app.example.com", ProblemDNS},
		{"HTTP 400 urn:ietf:params:acme:error:connection - Timeout during connect (likely firewall problem)", ProblemConnection},
		{"HTTP 400 urn:ietf:params:acme:error:tls - remote error: tls: internal error", ProblemConnection},
		{"HTTP 403 urn:ietf:params:acme:error:unauthorized - Invalid response from http://app.example.com/.well-known", ProblemWrongServer},
		{"HTTP 429 urn:ietf:params:acme:error:rateLimited - too many certificates (5) already issued, retry after 2026-11-05", ProblemRateLimited},
		{"HTTP 403 urn:ietf:params:acme:error:caa - CAA record for app.example.com prevents issuance", ProblemCAA},
		{"HTTP 400 urn:ietf:params:acme:error:rejectedIdentifier - Invalid identifiers requested", ProblemRefused},
		{"HTTP 400 urn:ietf:params:acme:error:malformed - Could not resolve URL \"app.example.com\"", ProblemDNS},
		{"HTTP 500 urn:ietf:params:acme:error:serverInternal - the CA is having a bad day", ProblemOther},
		{"Get \"https://acme.example/dir\": dial tcp: connect: connection refused", ProblemCantReachCA},
	} {
		got, detail, failed := ClassifyFailure(tc.text)
		if !failed || got != tc.want {
			t.Errorf("ClassifyFailure(%q) = %d, %v, want %d", tc.text, got, failed, tc.want)
		}
		if detail == "" {
			t.Errorf("ClassifyFailure(%q) kept no detail", tc.text)
		}
	}
	if _, _, failed := ClassifyFailure("context canceled"); failed {
		t.Error("a try a reload cancelled reads as a failure")
	}
}

// A person must never be left wondering: each state says what is happening,
// and a failure says what to do.
func TestEachCertificateStateSaysWhatToDo(t *testing.T) {
	here := &resource.DomainCheck{State: resource.DomainElsewhere, Found: []string{"198.51.100.1"}, Here: []string{"203.0.113.9"}}
	for _, tc := range []struct {
		name  string
		st    CertState
		check *resource.DomainCheck
		says  []string
	}{
		{"on its way", CertState{Phase: CertPending}, nil, []string{"Getting a certificate", "over HTTPS"}},
		{"no record", CertState{Phase: CertPending}, &resource.DomainCheck{State: resource.DomainNoRecord, Here: []string{"203.0.113.9"}}, []string{"no DNS record", "Point an A record", "203.0.113.9"}},
		{"elsewhere", CertState{Phase: CertPending}, here, []string{"points at 198.51.100.1", "203.0.113.9"}},
		{"dns", CertState{Phase: CertFailed, Problem: ProblemDNS}, here, []string{"couldn't find", "Point an A record", "tries again"}},
		{"no record, behind NAT", CertState{Phase: CertPending}, &resource.DomainCheck{State: resource.DomainNoRecord, Here: []string{"10.0.0.25"}}, []string{"no DNS record", "this server's public address", "only sees 10.0.0.25 here, which is private"}},
		{"elsewhere, behind NAT", CertState{Phase: CertPending}, &resource.DomainCheck{State: resource.DomainElsewhere, Found: []string{"10.9.9.9"}, Here: []string{"10.0.0.25"}}, []string{"this server's public address", "only sees 10.0.0.25 here, which is private"}},
		{"a firewall", CertState{Phase: CertFailed, Problem: ProblemConnection}, nil, []string{"port 80 or 443", "firewall", "Open both", "tries again"}},
		{"a firewall, behind NAT", CertState{Phase: CertFailed, Problem: ProblemConnection}, &resource.DomainCheck{State: resource.DomainCantTell, Found: []string{"203.0.113.50"}, Here: []string{"10.0.0.25"}}, []string{"behind NAT", "the cloud provider's", "the machine's own", "ufw or iptables", "Open both ports in each", "Behind a home or office router, forward both to this machine's private address, 10.0.0.25", "tries again"}},
		{"behind a router, with a VPN beside it", CertState{Phase: CertFailed, Problem: ProblemConnection}, &resource.DomainCheck{State: resource.DomainCantTell, Here: []string{"192.168.1.20", "100.72.1.2"}}, []string{"forward both to this machine's private address, 192.168.1.20."}},
		{"a firewall, under carrier-grade NAT", CertState{Phase: CertFailed, Problem: ProblemConnection}, &resource.DomainCheck{State: resource.DomainCantTell, Here: []string{"100.72.1.2"}}, []string{"carrier-grade NAT", "no forwarded port can reach it", "a tunnel is the way"}},
		{"DNS on three addresses", CertState{Phase: CertPending}, &resource.DomainCheck{State: resource.DomainElsewhere, Found: []string{"198.51.100.1", "198.51.100.2", "198.51.100.3"}, Here: []string{"203.0.113.9"}}, []string{"points at 198.51.100.1, 198.51.100.2 and 198.51.100.3, not this server"}},
		{"another server", CertState{Phase: CertFailed, Problem: ProblemWrongServer}, here, []string{"something other than this server", "CDN"}},
		{"a rate limit", CertState{Phase: CertFailed, Problem: ProblemRateLimited, Detail: "retry after 2026-11-05"}, nil, []string{"rate limit", "retry after 2026-11-05", "Wait"}},
		{"CAA", CertState{Phase: CertFailed, Problem: ProblemCAA}, nil, []string{"CAA record", "letsencrypt.org"}},
		{"refused", CertState{Phase: CertFailed, Problem: ProblemRefused, Detail: "policy forbids it"}, nil, []string{"policy forbids it", "another name"}},
		{"anything else", CertState{Phase: CertFailed, Problem: ProblemOther, Detail: "bad day"}, nil, []string{"bad day", LogCommand}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			msg := certMessage("app.example.com", tc.st, tc.check)
			for _, want := range tc.says {
				if !strings.Contains(msg, want) {
					t.Errorf("%q doesn't say %q", msg, want)
				}
			}
		})
	}
	if msg := certMessage("app.example.com", CertState{Phase: CertIssued}, nil); msg != "" {
		t.Errorf("an issued certificate says %q", msg)
	}
}

// A control plane runs its agent in one process, so a panic here would take
// the control plane down with it.
func TestAnUnreadableProcNetIsAnErrorNotAPanic(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a file of any mode")
	}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "net"), 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "net", "tcp")
	if err := os.WriteFile(path, nil, 0o000); err != nil {
		t.Fatal(err)
	}
	h := &Holders{Proc: dir}
	_, err := h.sockets(map[Port]bool{{Number: 80}: true}, func(Port, netip.Addr) bool { return true })
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Errorf("sockets = %v, want an error naming %s", err, path)
	}
}

// The authority never answered, so nothing is known of the domain, and fixing
// its DNS is the wrong advice.
func TestAResolverFailureHereIsntBlamedOnTheDomain(t *testing.T) {
	for _, text := range []string{
		`making new ACME client: registering account [] with server: provisioning client: performing request: Get "https://acme-v02.api.letsencrypt.org/directory": dial tcp: lookup acme-v02.api.letsencrypt.org on 127.0.0.53:53: no such host`,
		`performing request: Get "https://acme-v02.api.letsencrypt.org/directory": dial tcp 172.65.32.248:443: i/o timeout`,
		`performing request: Get "https://acme-v02.api.letsencrypt.org/directory": tls: failed to verify certificate: x509: certificate signed by unknown authority`,
	} {
		problem, detail, failed := ClassifyFailure(text)
		if !failed || problem != ProblemCantReachCA {
			t.Errorf("ClassifyFailure(%q) = %v, %v, want that this server can't reach the authority", text, problem, failed)
		}
		msg := certMessage("app.example.com", CertState{Phase: CertFailed, Problem: problem, Detail: detail}, nil)
		if !strings.Contains(msg, "this server's own DNS resolver and outbound network") || strings.Contains(msg, "A or AAAA") {
			t.Errorf("for %q it says: %s", text, msg)
		}
	}
	// The authority's own words about the domain still read as DNS, even when
	// they say "no such host".
	problem, _, _ := ClassifyFailure(`urn:ietf:params:acme:error:dns - no valid A records found for app.example.com: no such host`)
	if problem != ProblemDNS {
		t.Errorf("the authority's own DNS failure reads as %v", problem)
	}
}

// The record may be there, and no A record fixes nameservers that don't answer.
func TestAFailedDNSLookupIsntNoRecord(t *testing.T) {
	for _, tc := range []struct{ name, text, want string }{
		{"CAA", `HTTP 400 urn:ietf:params:acme:error:dns - DNS problem: SERVFAIL looking up CAA for example.com - the domain's nameservers may be malfunctioning`, "SERVFAIL looking up CAA"},
		{"A", `HTTP 400 urn:ietf:params:acme:error:dns - DNS problem: SERVFAIL looking up A for app.example.com - the domain's nameservers may be malfunctioning`, "SERVFAIL looking up A"},
		{"timeout", `HTTP 400 urn:ietf:params:acme:error:dns - DNS problem: query timed out looking up CAA for example.com`, "looking up CAA"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problem, detail, _ := ClassifyFailure(tc.text)
			msg := certMessage("app.example.com", CertState{Phase: CertFailed, Problem: problem, Detail: detail}, nil)
			if !strings.Contains(msg, tc.want) || !strings.Contains(msg, "nameservers answer") || strings.Contains(msg, "A or AAAA") {
				t.Errorf("it says: %s", msg)
			}
		})
	}
	// With no record at all, an A record is the fix.
	problem, detail, _ := ClassifyFailure(`urn:ietf:params:acme:error:dns - DNS problem: NXDOMAIN looking up A for app.example.com`)
	if msg := certMessage("app.example.com", CertState{Phase: CertFailed, Problem: problem, Detail: detail}, nil); !strings.Contains(msg, "A or AAAA") {
		t.Errorf("for NXDOMAIN it says: %s", msg)
	}
}

// A failing renewal says what's wrong in a sentence of its own.
func TestARenewalThatFailsStartsItsSentence(t *testing.T) {
	msg := certMessage("app.example.com", CertState{Phase: CertIssued, Problem: ProblemConnection, NotAfter: time.Now().Add(59*24*time.Hour - time.Minute)}, nil)
	// How long it still serves, which reads the same in every time zone, as a date wouldn't.
	if !strings.Contains(msg, "still serves for 59 days. The certificate authority couldn't reach") {
		t.Errorf("it reads %q", msg)
	}
}

// Rule 5 of ADR 0034: a record can only be wrong against a way in of its own family, so
// an AAAA on an interface says nothing of an A record.
func TestARecordIsReadAgainstItsOwnFamily(t *testing.T) {
	addrs := func(list ...string) []netip.Addr {
		out := make([]netip.Addr, len(list))
		for i, s := range list {
			out[i] = netip.MustParseAddr(s)
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		found []netip.Addr
		want  resource.DomainState
	}{
		{"an A at the way out", addrs("203.0.113.7"), resource.DomainHere},
		{"an A at something else, with no way in for IPv4", addrs("198.51.100.1"), resource.DomainCantTell},
		{"an AAAA at something else, with a way in for IPv6", addrs("2001:db8::9"), resource.DomainElsewhere},
		{"an AAAA at the interface's", addrs("2001:db8::5"), resource.DomainHere},
		{"a private A", addrs("10.9.9.9"), resource.DomainElsewhere},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &DNS{
				Lookup: func(context.Context, string) ([]netip.Addr, error) { return tc.found, nil },
				Addrs:  func() ([]netip.Addr, error) { return addrs("10.0.0.5", "2001:db8::5"), nil },
				Told:   []*agentv1.KnownAddress{{Address: "203.0.113.7"}},
			}
			if got := d.Check(t.Context(), "app.example.com"); got.State != tc.want {
				t.Errorf("State = %d, want %d: %+v", got.State, tc.want, got)
			}
		})
	}
}

// An agent never takes a private address for its own public one, whatever it's told.
func TestAPrivateAddressToldIsDropped(t *testing.T) {
	d := &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) { return nil, nil },
		Addrs:  func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.25")}, nil },
		Told:   []*agentv1.KnownAddress{{Address: "10.0.0.9", WayIn: true}, {Address: "not an address"}},
	}
	got := d.Check(t.Context(), "app.example.com")
	if len(got.Public) != 0 || slices.Contains(got.Here, "10.0.0.9") {
		t.Errorf("it kept it: %+v", got)
	}
}

// Rule 4 of ADR 0034: a certificate proves where a server answered, so a record that
// moves after one comes has to be noticed, and what proves it has to say how old it is.
func TestAnIssuedDomainIsReadAgainWhenItsDue(t *testing.T) {
	s := newSetup(t)
	reads := 0
	found := "203.0.113.50"
	s.DNS = &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			reads++
			return []netip.Addr{netip.MustParseAddr(found)}, nil
		},
		Addrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.25")}, nil },
	}
	const domain = "app.example.com"
	issued := CertState{Phase: CertIssued}
	due := func() { s.status.checks[domain].ReadAt = time.Now().Add(-IssuedDNSEvery) }

	rereads := 2
	first, _ := s.domainCheck(t.Context(), domain, issued, &rereads)
	if reads != 1 || rereads != 2 {
		t.Fatalf("a first read made %d, leaving %d", reads, rereads)
	}
	if first.ReadAt.IsZero() {
		t.Error("it doesn't say when it read")
	}
	if got, _ := s.domainCheck(t.Context(), domain, issued, &rereads); got != first || reads != 1 {
		t.Errorf("it read again with nothing due: %d", reads)
	}

	due()
	found = "198.51.100.1"
	moved, _ := s.domainCheck(t.Context(), domain, issued, &rereads)
	if reads != 2 || !slices.Equal(moved.Found, []string{found}) || rereads != 1 {
		t.Errorf("with a read due, it made %d and found %v, leaving %d", reads, moved.Found, rereads)
	}
	if !moved.ReadAt.After(time.Now().Add(-time.Minute)) {
		t.Errorf("the new read says %v", moved.ReadAt)
	}

	// They run one after another, so a pass makes a few, and the rest come next.
	due()
	rereads = 0
	if got, _ := s.domainCheck(t.Context(), domain, issued, &rereads); got != moved || reads != 2 {
		t.Errorf("with this pass's reads spent, it made %d", reads)
	}
}

// Rule 4 of ADR 0034: being told something new has a domain with no certificate read
// again, as its record may now read as here. One with a certificate waits its turn.
func TestBeingToldAnAddressLeavesAnIssuedDomainToItsSchedule(t *testing.T) {
	s := newSetup(t)
	s.DNS = &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("198.51.100.4")}, nil
		},
		Addrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("192.168.1.20")}, nil },
	}
	s.apply(t, "www", spec("app.example.com", "", "web", 80))
	s.proxy.certs = map[string]CertState{"app.example.com": {Phase: CertIssued}}
	s.SetPublicAddress(&agentv1.PublicAddress{Addresses: []*agentv1.KnownAddress{{Address: "198.51.100.4", WayIn: true}}})
	s.watchOnce(t.Context())
	first := s.Domains()[0].GetDns()
	time.Sleep(20 * time.Millisecond)
	s.SetPublicAddress(&agentv1.PublicAddress{Addresses: []*agentv1.KnownAddress{{Address: "203.0.113.7"}}})
	s.watchOnce(t.Context())
	if second := s.Domains()[0].GetDns(); second.GetReadTime().AsTime().After(first.GetReadTime().AsTime()) {
		t.Errorf("it was read again at once, at %v after %v", second.GetReadTime().AsTime(), first.GetReadTime().AsTime())
	}
}

// What a proof goes by is the record as a new certificate came, so that's read then,
// with no regard for the last read's age.
func TestANewCertificateHasItsDomainReadAtOnce(t *testing.T) {
	s := newSetup(t)
	reads := 0
	s.DNS = &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			reads++
			return []netip.Addr{netip.MustParseAddr("203.0.113.50")}, nil
		},
		Addrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.25")}, nil },
	}
	const domain = "app.example.com"
	until := time.Now().Add(30 * 24 * time.Hour)
	rereads := 0
	s.domainCheck(t.Context(), domain, CertState{Phase: CertIssued, NotAfter: until}, &rereads)
	s.domainCheck(t.Context(), domain, CertState{Phase: CertIssued, NotAfter: until}, &rereads)
	if reads != 1 {
		t.Fatalf("the same certificate read %d times", reads)
	}
	s.domainCheck(t.Context(), domain, CertState{Phase: CertIssued, NotAfter: until.Add(60 * 24 * time.Hour)}, &rereads)
	if reads != 2 {
		t.Errorf("a renewal read %d times in all", reads)
	}
}

// Cloudflare's ranges are known, so a record that points there says so, and the
// words lead to what's wrong instead of to a record that's already made.
func TestARecordOnCloudflaresProxySaysSo(t *testing.T) {
	d := &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("104.16.0.1")}, nil
		},
		Addrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil },
	}
	check := d.Check(t.Context(), "app.example.com")
	if !check.Proxied {
		t.Fatalf("it reads %+v", check)
	}
	msg := routeCertMessage("app.example.com", CertState{Phase: CertPending}, check)
	for _, want := range []string{"Cloudflare's proxy", "can block the certificate authority's check", "DNS only", "set tls to off"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q doesn't say %q", msg, want)
		}
	}
	d.Lookup = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("203.0.113.9")}, nil
	}
	if check := d.Check(t.Context(), "app.example.com"); check.Proxied {
		t.Errorf("a record of its own reads as proxied: %+v", check)
	}
}

// A connection failing names what's likely in the way, by the provider where
// metadata told it, as Oracle's two firewalls catch most people out.
func TestAFailedConnectionNamesTheFirewalls(t *testing.T) {
	failed := CertState{Phase: CertFailed, Problem: ProblemConnection}
	oracle := &DNS{
		Lookup: func(context.Context, string) ([]netip.Addr, error) { return nil, nil },
		Addrs:  func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.25")}, nil },
	}
	oracle.Know(&agentv1.PublicAddress{Addresses: []*agentv1.KnownAddress{{Address: "203.0.113.50", WayIn: true}}, Provider: dockwellv1.CloudProvider_CLOUD_PROVIDER_ORACLE})
	msg := certMessage("app.example.com", failed, oracle.Check(t.Context(), "app.example.com"))
	for _, want := range []string{"two firewalls", "VCN's security list", "network security group in its place", "iptables -I", "firewall-cmd", "most people only open one"} {
		if !strings.Contains(msg, want) {
			t.Errorf("%q doesn't say %q", msg, want)
		}
	}
	for provider, want := range map[dockwellv1.CloudProvider]string{
		dockwellv1.CloudProvider_CLOUD_PROVIDER_AWS:          "security group",
		dockwellv1.CloudProvider_CLOUD_PROVIDER_GCP:          "Allow HTTP traffic and Allow HTTPS traffic",
		dockwellv1.CloudProvider_CLOUD_PROVIDER_AZURE:        "on the VM's network interface and in the one on its subnet",
		dockwellv1.CloudProvider_CLOUD_PROVIDER_DIGITALOCEAN: "Cloud Firewall",
		dockwellv1.CloudProvider_CLOUD_PROVIDER_HETZNER:      "Cloud Firewall",
	} {
		if !strings.Contains(firewallWords[provider], want) {
			t.Errorf("%v says %q", provider, firewallWords[provider])
		}
	}
}

// Which process holds a socket is kept for OwnersFor, as a form asks again each
// time typing pauses, and read again for a socket it doesn't name, or once it's old.
func TestSocketOwnersAreKeptAWhile(t *testing.T) {
	p := newProc(t)
	p.listen("tcp", 80, "0A", "21")
	p.process(50, "apache2", "0::/system.slice/apache2.service", "21")
	now := time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	h := holdersOn(t, dockertest.New(t), p)
	h.OwnersFor, h.Now = 3*time.Second, func() time.Time { return now }
	name := func(port int) string {
		t.Helper()
		got, err := h.Of(t.Context(), []Port{{Number: port}})
		if err != nil || len(got) != 1 {
			t.Fatalf("Of(%d) = %+v, %v", port, got, err)
		}
		return got[0].Words
	}
	if got := name(80); got != "apache2" {
		t.Fatalf("port 80 is held by %q", got)
	}
	// A socket the kept owners don't name is read afresh.
	p.listen("tcp", 8080, "0A", "22")
	p.process(51, "nginx", "0::/system.slice/nginx.service", "22")
	if got := name(8080); got != "nginx" {
		t.Errorf("a new socket within the time reads %q", got)
	}
	// Kept, the processes aren't walked again within the time: one that comes to
	// hold the socket too is seen only after it, as the last one listed.
	p.process(52, "caddy", "0::/system.slice/caddy.service", "21")
	if got := name(80); got != "apache2" {
		t.Errorf("within the time, port 80 reads %q", got)
	}
	now = now.Add(3 * time.Second)
	if got := name(80); got != "caddy" {
		t.Errorf("after the time, port 80 reads %q", got)
	}
}

// listenAddr writes a /proc/net row bound to a specific IPv4 or IPv6 address.
func (p *proc) listenAddr(table string, addr netip.Addr, port int, state, inode string) {
	p.t.Helper()
	var hexAddr string
	if addr.Is4() {
		b := addr.As4()
		hexAddr = fmt.Sprintf("%08X", binary.LittleEndian.Uint32(b[:]))
	} else {
		b := addr.As16()
		hexAddr = fmt.Sprintf("%08X%08X%08X%08X",
			binary.LittleEndian.Uint32(b[0:4]),
			binary.LittleEndian.Uint32(b[4:8]),
			binary.LittleEndian.Uint32(b[8:12]),
			binary.LittleEndian.Uint32(b[12:16]))
	}
	path := filepath.Join(p.root, "net", table)
	b, err := os.ReadFile(path)
	if err != nil {
		b = []byte(procHeader)
	}
	line := fmt.Sprintf("   0: %s:%04X %s:0000 %s 00000000:00000000 00:00000000 00000000     0        0 %s 1 0000000000000000 100 0 0 10 0\n",
		hexAddr, port, strings.Repeat("0", len(hexAddr)), state, inode)
	if err := os.WriteFile(path, append(b, line...), 0o600); err != nil {
		p.t.Fatal(err)
	}
}

// Connected UDP sockets (kernel state 01) still reserve the local port and block
// Caddy's HTTP/3 listener, so Holders must report them just like unconnected ones (H6).
func TestConnectedUDPHolderIsReported(t *testing.T) {
	conn, err := net.DialUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0}, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	local := conn.LocalAddr().(*net.UDPAddr)

	h := &Holders{PID: -1}
	got, err := h.Of(t.Context(), []Port{{Number: local.Port, UDP: true}})
	if err != nil {
		t.Fatalf("Of(UDP %d) = %v", local.Port, err)
	}
	if len(got) != 1 {
		t.Fatalf("Of(UDP %d) = %+v, want 1 connected UDP holder", local.Port, got)
	}
	if got[0].Port != (Port{Number: local.Port, UDP: true}) {
		t.Errorf("port = %+v, want UDP %d", got[0].Port, local.Port)
	}
	if !slices.Contains(got[0].Addresses, netip.MustParseAddr("127.0.0.1")) {
		t.Errorf("addresses = %v, want 127.0.0.1", got[0].Addresses)
	}
}

// Disjoint owners on the same port stay separate with their own addresses,
// wildcard addresses keep their family, unknown owners retain their address,
// and multiple Docker containers publishing the same port are all preserved (M1).
func TestDisjointOwnersAndAddressesStayPaired(t *testing.T) {
	p := newProc(t)
	// Two distinct processes on port 443: nginx on 127.0.0.1, envoy on 127.0.0.2.
	p.listenAddr("tcp", netip.MustParseAddr("127.0.0.1"), 443, "0A", "101")
	p.listenAddr("tcp", netip.MustParseAddr("127.0.0.2"), 443, "0A", "102")
	// Unreadable owner on UDP 443 at 127.0.0.2 (inode not in any PID fd).
	p.listenAddr("udp", netip.MustParseAddr("127.0.0.2"), 443, "01", "103")
	// Wildcard IPv4 and IPv6 on port 80 owned by apache2.
	p.listenAddr("tcp", netip.MustParseAddr("0.0.0.0"), 80, "0A", "104")
	p.listenAddr("tcp6", netip.MustParseAddr("::"), 80, "0A", "105")
	// Unrelated port 8080 must be filtered out before owner attribution.
	p.listenAddr("tcp", netip.MustParseAddr("0.0.0.0"), 8080, "0A", "106")
	p.process(201, "nginx", "0::/system.slice/nginx.service", "101")
	p.process(202, "envoy", "0::/system.slice/envoy.service", "102")
	p.process(203, "apache2", "0::/system.slice/apache2.service", "104", "105")

	h := holdersOn(t, dockertest.New(t), p)
	got, err := h.Of(t.Context(), DefaultPorts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 4 {
		t.Fatalf("Of = %+v, want 4 distinct holders (apache2:80, nginx:443, envoy:443, unknown:443/udp)", got)
	}
	// Wildcard family preserved for both 0.0.0.0 and ::.
	if got[0].Process != "apache2" || got[0].AddrWords() != "0.0.0.0, ::" {
		t.Errorf("port 80 holder = %+v (addrs %q), want apache2 on 0.0.0.0, ::", got[0], got[0].AddrWords())
	}
	// Two separate TCP 443 owners keep their respective addresses.
	var sawNginx, sawEnvoy bool
	for _, holder := range got[1:3] {
		switch holder.Process {
		case "nginx":
			sawNginx = holder.AddrWords() == "127.0.0.1"
		case "envoy":
			sawEnvoy = holder.AddrWords() == "127.0.0.2"
		}
	}
	if !sawNginx || !sawEnvoy {
		t.Errorf("TCP 443 holders = %+v, want separate nginx(127.0.0.1) and envoy(127.0.0.2)", got[1:3])
	}
	// Unknown owner keeps its address intact.
	unk := got[3]
	if !unk.Unknown || !unk.Port.UDP || unk.AddrWords() != "127.0.0.2" {
		t.Errorf("UDP 443 unknown holder = %+v, want unknown on 127.0.0.2", unk)
	}
	if desc := holderDesc(unk); desc != "a process the agent can't name on 127.0.0.2" {
		t.Errorf("holderDesc(unknown) = %q, want %q", desc, "a process the agent can't name on 127.0.0.2")
	}
}

// Two Docker containers publishing disjoint addresses on the same port are both
// kept with their own addresses (M1).
func TestMultiplePublishedContainersOnSamePortStaySeparate(t *testing.T) {
	e := dockertest.New(t)
	e.AddContainer(docker.Container{
		Name: "/proxy-a", State: docker.State{Running: true, Status: "running"},
		HostConfig: docker.HostConfig{
			PortBindings: map[string][]docker.PortBinding{"80/tcp": {{HostIP: "127.0.0.1", HostPort: "80"}}},
		},
	})
	e.AddContainer(docker.Container{
		Name: "/proxy-b", State: docker.State{Running: true, Status: "running"},
		HostConfig: docker.HostConfig{
			PortBindings: map[string][]docker.PortBinding{"80/tcp": {{HostIP: "192.0.2.10", HostPort: "80"}}},
		},
	})

	h := holdersOn(t, e, newProc(t))
	got, err := h.Of(t.Context(), []Port{{Number: 80}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("Of(80) = %+v, want 2 separate container holders", got)
	}
	if got[0].Container != "proxy-a" || got[0].AddrWords() != "127.0.0.1" {
		t.Errorf("first = %+v, want proxy-a on 127.0.0.1", got[0])
	}
	if got[1].Container != "proxy-b" || got[1].AddrWords() != "192.0.2.10" {
		t.Errorf("second = %+v, want proxy-b on 192.0.2.10", got[1])
	}
}

// Two distinct host processes bound to different addresses on the same port
// stay separate holders with their own addresses, and excluding Dockwell's own
// panel PID never discards another process's address (C5, M1).
func TestTwoProcessesOnSamePortKeepSeparateHolders(t *testing.T) {
	p := newProc(t)
	p.listenAddr("tcp", netip.MustParseAddr("127.0.0.1"), 443, "0A", "301")
	p.listenAddr("tcp", netip.MustParseAddr("127.0.0.2"), 443, "0A", "302")
	p.process(401, "nginx", "0::/system.slice/nginx.service", "301")
	p.process(402, "envoy", "0::/system.slice/envoy.service", "302")

	h := holdersOn(t, dockertest.New(t), p)
	got, err := h.Of(t.Context(), []Port{{Number: 443}})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("Of(443) = %+v, want 2 separate process holders", got)
	}
	byProc := map[string]Holder{}
	for _, holder := range got {
		byProc[holder.Process] = holder
	}
	if byProc["nginx"].AddrWords() != "127.0.0.1" {
		t.Errorf("nginx holder = %+v, want address 127.0.0.1 alone", byProc["nginx"])
	}
	if byProc["envoy"].AddrWords() != "127.0.0.2" {
		t.Errorf("envoy holder = %+v, want address 127.0.0.2 alone", byProc["envoy"])
	}

	// Now put Dockwell's own panel PID (99) on 127.0.0.1 and envoy on 127.0.0.2:
	// Manager.othersOn must drop self without discarding envoy or its address.
	p2 := newProc(t)
	p2.listenAddr("tcp", netip.MustParseAddr("127.0.0.1"), 443, "0A", "311")
	p2.listenAddr("tcp", netip.MustParseAddr("127.0.0.2"), 443, "0A", "312")
	p2.process(99, "dockwell", "0::/system.slice/dockwell.service", "311")
	p2.process(402, "envoy", "0::/system.slice/envoy.service", "312")

	m := &Manager{
		Holders: holdersOn(t, dockertest.New(t), p2),
		Panel:   &Panel{Domain: "panel.example.com", Release: func(context.Context) error { return nil }},
	}
	others, err := m.othersOn(t.Context(), []Port{{Number: 443}})
	if err != nil {
		t.Fatal(err)
	}
	if len(others) != 1 || others[0].Process != "envoy" || others[0].AddrWords() != "127.0.0.2" {
		t.Fatalf("othersOn(443) = %+v, want envoy on 127.0.0.2 alone", others)
	}
}
