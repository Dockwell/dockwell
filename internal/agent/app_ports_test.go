// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

const containerIP = "172.18.0.5"

// serve listens on loopback and answers each connection with answer, returning its port.
func serve(t *testing.T, answer func(net.Conn)) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				answer(c)
			}()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

// closedPort is a loopback port nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	return closedPortOn(t, "127.0.0.1")
}

// closedPortOn is a port on host nothing listens on, kept so until the test ends: a
// socket bound to it, never listening, without SO_REUSEADDR, so no test running
// beside this one can listen on it, on host or on every address, as one could on a
// port a listener had just let go of (#573's CI run of TestAPortProbeNeverLeavesTheContainer).
func closedPortOn(t *testing.T, host string) int {
	t.Helper()
	addr := netip.MustParseAddr(host)
	family, sa := syscall.AF_INET, syscall.Sockaddr(&syscall.SockaddrInet4{Addr: addr.Unmap().As4()})
	if addr.Unmap().Is6() {
		family, sa = syscall.AF_INET6, &syscall.SockaddrInet6{Addr: addr.As16()}
	}
	fd, err := syscall.Socket(family, syscall.SOCK_STREAM|syscall.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Close(fd) })
	if err := syscall.Bind(fd, sa); err != nil {
		t.Fatal(err)
	}
	got, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	switch a := got.(type) {
	case *syscall.SockaddrInet4:
		return a.Port
	case *syscall.SockaddrInet6:
		return a.Port
	}
	t.Fatalf("a socket bound to %s has no port", host)
	return 0
}

// procWith writes a /proc whose process pid listens as lines say, in /proc/net/tcp's form.
func procWith(t *testing.T, pid int, lines ...string) string {
	t.Helper()
	dir := t.TempDir()
	folder := filepath.Join(dir, strconv.Itoa(pid), "net")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	var body strings.Builder
	body.WriteString("  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n")
	for i, l := range lines {
		fmt.Fprintf(&body, "   %d: %s 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 1 1 0\n", i, l)
	}
	if err := os.WriteFile(filepath.Join(folder, "tcp"), []byte(body.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// listen is /proc/net/tcp's local address for 0.0.0.0, or 127.0.0.1, at port.
func listen(port int, loopback bool) string {
	addr := "00000000"
	if loopback {
		addr = "0100007F"
	}
	return fmt.Sprintf("%s:%04X", addr, port)
}

// webApp adds a running container of the service shop/web, Dockwell's own, and one
// only labeled as it, which is never read.
func webApp(t *testing.T, edit func(*docker.Container)) *dockertest.Engine {
	t.Helper()
	e := dockertest.New(t)
	labels := map[string]string{docker.LabelProject: docker.Project("env_shop"), docker.LabelService: "web"}
	other := e.AddContainer(docker.Container{ID: "aa-other", Name: "/aa-other", Config: docker.Config{Image: "acme/other:1", Labels: labels, ExposedPorts: map[string]struct{}{"8080/tcp": {}}}})
	other.State.Running, other.State.Status = true, "running"
	ours := map[string]string{docker.LabelRevision: "1"}
	for k, v := range labels {
		ours[k] = v
	}
	c := docker.Container{ID: "web-1", Name: "/web-1", Config: docker.Config{Image: "acme/app:1", Labels: ours}}
	c.NetworkSettings.Networks = map[string]*docker.EndpointSettings{"dockwell": {IPAddress: containerIP}}
	c.State.Running, c.State.Status, c.State.Pid = true, "running", 4242
	edit(&c)
	e.AddContainer(c)
	return e
}

// toLoopback dials what a probe asks of the container at a loopback port, as ports
// says, and records each address asked.
func toLoopback(ports map[uint32]int, asked *[]string, mu *sync.Mutex) func(context.Context, string) (net.Conn, error) {
	return func(ctx context.Context, address string) (net.Conn, error) {
		mu.Lock()
		*asked = append(*asked, address)
		mu.Unlock()
		host, port, _ := net.SplitHostPort(address)
		if host != containerIP {
			return nil, fmt.Errorf("asked %s, not the container", address)
		}
		p, _ := strconv.Atoi(port)
		var d net.Dialer
		return d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(ports[uint32(p)])))
	}
}

// inside is a container's network as a test has it: its own addresses, and dials
// to them carried to loopback listeners by port.
func inside(own []string, ports map[uint32]int, asked *[]string, mu *sync.Mutex) func(int) (*netns, error) {
	return func(int) (*netns, error) {
		return &netns{
			owns: func(address string) error {
				if host, _, _ := net.SplitHostPort(address); slices.Contains(own, host) {
					return nil
				}
				return errNotAContainer
			},
			dial:  toLoopback(ports, asked, mu),
			close: func() {},
		}, nil
	}
}

// portLine is a port as a test compares it.
func portLine(p *dockwellv1.ServicePortCheck) string {
	return fmt.Sprintf("%d exposed=%t listening=%t server=%d %s %s", p.GetPort(), p.GetExposed(), p.GetListening(), p.GetServerPort(), p.GetAnswer(), p.GetSaid())
}

// A service's ports are what its container exposes, publishes and listens on beyond
// loopback, each asked at the container's own address from inside its network: an
// HTTP status line, SSH's banner, or nothing. A container only labeled as the
// service isn't read (#791).
func TestAppPortsSayWhatEachIsAndWhatAnswers(t *testing.T) {
	t.Parallel()
	web := serve(t, func(c net.Conn) {
		buf := make([]byte, 512)
		_, _ = c.Read(buf)
		_, _ = io.WriteString(c, "HTTP/1.1 302 Found\r\nLocation: /user/login\r\n\r\n")
	})
	ssh := serve(t, func(c net.Conn) { _, _ = io.WriteString(c, "SSH-2.0-OpenSSH_9.6\r\n") })
	e := webApp(t, func(c *docker.Container) {
		c.Config.ExposedPorts = map[string]struct{}{"3000/tcp": {}, "22/tcp": {}, "53/udp": {}}
		c.HostConfig.PortBindings = map[string][]docker.PortBinding{"22/tcp": {{HostIP: "", HostPort: "2222"}}}
	})
	proc := procWith(t, 4242, listen(3000, false), listen(22, false), listen(9000, true), listen(9100, false))
	var asked []string
	var mu sync.Mutex
	r := portReader{docker: e.Client(), proc: proc, enter: inside([]string{containerIP}, map[uint32]int{3000: web, 22: ssh, 9100: closedPort(t)}, &asked, &mu)}
	got, err := r.read(t.Context(), "env_shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"22 exposed=true listening=true server=2222 PORT_ANSWER_OTHER SSH",
		"3000 exposed=true listening=true server=0 PORT_ANSWER_HTTP 302 Found",
		"9100 exposed=false listening=true server=0 PORT_ANSWER_NOTHING nothing listens",
	}
	var said []string
	for _, p := range got.GetPorts() {
		said = append(said, portLine(p))
	}
	if strings.Join(said, "\n") != strings.Join(want, "\n") || got.GetUnread() != "" || got.GetCut() {
		t.Fatalf("ports:\n%s\nwant:\n%s\nunread %q, cut %t", strings.Join(said, "\n"), strings.Join(want, "\n"), got.GetUnread(), got.GetCut())
	}
	for _, a := range asked {
		if host, _, _ := net.SplitHostPort(a); host != containerIP {
			t.Errorf("asked %s", a)
		}
	}
}

// localAddresses are the test machine's own addresses, beyond loopback.
func localAddresses(t *testing.T) []string {
	t.Helper()
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, a := range addrs {
		if p, err := netip.ParsePrefix(a.String()); err == nil && !p.Addr().IsLoopback() && !p.Addr().IsLinkLocalUnicast() {
			out = append(out, p.Addr().Unmap().String())
		}
	}
	return out
}

// The review's H1: a developer's network may have any subnet, so a container's
// endpoint may say a LAN or internet address with no bridge of this server behind
// it. From inside the container's network, an address that isn't one of its own is
// refused before any dial, and a dial is bound to its loopback device, so it's
// delivered locally or not at all. Run here in the test's own network, as the
// agent runs it in the container's: whatever isn't local is listed and never asked.
func TestAPortProbeNeverLeavesTheContainer(t *testing.T) {
	t.Parallel()
	local := localAddresses(t)
	for _, a := range []string{"127.0.0.1", "::1", "169.254.169.254", "fe80::1", "0.0.0.0", "::", "224.0.0.1", "192.168.1.2", "10.0.0.6", "203.0.113.6", "100.101.102.102", "8.8.8.8", "::ffff:10.1.2.3"} {
		if slices.Contains(local, strings.TrimPrefix(a, "::ffff:")) {
			continue
		}
		if ownAddress(net.JoinHostPort(a, "22")) == nil {
			t.Errorf("%s may be asked", a)
		}
		// What askable lets through can't be the source of a socket here, so it's
		// refused before any packet; where a machine lets one bind to an address it
		// doesn't have, lo still keeps it from going anywhere.
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		c, err := dialLocal(ctx, net.JoinHostPort(a, "22"))
		cancel()
		switch {
		case err == nil:
			_ = c.Close()
			t.Errorf("dialed %s", a)
		case passes(a) && nonlocalBind(t, a) == "0" && !errors.Is(err, syscall.EADDRNOTAVAIL):
			t.Errorf("%s wasn't refused as no address of this machine's: %v", a, err)
		}
	}
	if _, err := dialLocal(t.Context(), "169.254.169.254:80"); !errors.Is(err, errLinkLocal) {
		t.Errorf("the metadata address said %v", err)
	}
	// One of the network's own addresses is dialed through its loopback device.
	if len(local) > 0 {
		l, err := net.Listen("tcp", net.JoinHostPort(local[0], "0"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = l.Close() })
		from := make(chan string, 1)
		go func() {
			if c, err := l.Accept(); err == nil {
				host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
				from <- host
				_ = c.Close()
			}
		}()
		c, err := dialLocal(t.Context(), l.Addr().String())
		if err != nil {
			t.Fatalf("its own address %s wasn't dialed: %v", l.Addr(), err)
		}
		// Its source is the address itself, never lo's 127.0.0.1, which the kernel drops
		// on its way to another interface's address where route_localnet is 0 (CI's
		// failure on #872).
		if host, _, _ := net.SplitHostPort(c.LocalAddr().String()); host != local[0] {
			t.Errorf("dialed %s from %s", l.Addr(), c.LocalAddr())
		}
		_ = c.Close()
		if got := <-from; got != local[0] {
			t.Errorf("the listener saw the dial from %s", got)
		}
		// A closed port on its own address is refused at once, so it reads as nothing
		// listening, not as no answer in 2 s.
		start := time.Now()
		if _, err := dialLocal(t.Context(), net.JoinHostPort(local[0], strconv.Itoa(closedPortOn(t, local[0])))); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Errorf("a closed port on its own address said %v", err)
		} else if took := time.Since(start); took > time.Second {
			t.Errorf("a closed port on its own address took %s", took)
		}
	}

	for _, endpoint := range []string{"192.168.1.2", "203.0.113.6"} {
		if slices.Contains(local, endpoint) {
			continue
		}
		e := webApp(t, func(c *docker.Container) {
			c.Config.ExposedPorts = map[string]struct{}{"22/tcp": {}, "445/tcp": {}, "5432/tcp": {}}
			c.NetworkSettings.Networks = map[string]*docker.EndpointSettings{"lan": {IPAddress: endpoint}}
		})
		var dialed []string
		var mu sync.Mutex
		enter := func(int) (*netns, error) {
			return &netns{owns: ownAddress, close: func() {}, dial: func(ctx context.Context, address string) (net.Conn, error) {
				mu.Lock()
				dialed = append(dialed, address)
				mu.Unlock()
				return dialLocal(ctx, address)
			}}, nil
		}
		got, err := portReader{docker: e.Client(), proc: t.TempDir(), enter: enter}.read(t.Context(), "env_shop", "web")
		if err != nil {
			t.Fatal(err)
		}
		if len(dialed) != 0 || len(got.GetPorts()) != 3 || got.GetUnread() != unreadNoAddr {
			t.Errorf("an endpoint at %s: dialed %v, got %v", endpoint, dialed, got)
		}
		for _, p := range got.GetPorts() {
			if p.GetAnswer() != dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED {
				t.Errorf("an endpoint at %s: %s", endpoint, portLine(p))
			}
		}
	}
}

// On rootless Docker the ports are listed and none asked, with why; on the server's
// own network nothing is.
func TestAppPortsAskNothingOnRootlessDockerOrTheServersNetwork(t *testing.T) {
	t.Parallel()
	e := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	e.Rootless = true
	var asked []string
	var mu sync.Mutex
	r := portReader{docker: e.Client(), proc: t.TempDir(), enter: inside([]string{containerIP}, nil, &asked, &mu)}
	got, err := r.read(t.Context(), "env_shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	if len(asked) != 0 || got.GetUnread() != unreadRootless || len(got.GetPorts()) != 1 || got.GetPorts()[0].GetAnswer() != dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED {
		t.Errorf("rootless: asked %v, got %v", asked, got)
	}
	own := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	// A network that lets a socket take any source address, as a container with
	// NET_ADMIN could set, is asked nothing: its source no longer proves the
	// destination is its own.
	loose := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	dialed := 0
	got, err = portReader{docker: loose.Client(), proc: t.TempDir(), enter: func(int) (*netns, error) {
		return &netns{
			owns:  func(string) error { return errBindsAnything },
			close: func() {},
			dial:  func(context.Context, string) (net.Conn, error) { dialed++; return nil, errors.New("no") },
		}, nil
	}}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != unreadBinds || dialed != 0 {
		t.Errorf("a network that binds anything: dialed %d, %v, %v", dialed, got, err)
	}

	// What listens in a network that's the server's own is the server's, so it isn't read.
	proc := procWith(t, 4242, listen(9100, false))
	got, err = portReader{docker: own.Client(), proc: proc, enter: func(int) (*netns, error) { return nil, errOwnNetwork }}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != unreadOwnNet || len(got.GetPorts()) != 1 || got.GetPorts()[0].GetPort() != 80 || got.GetPorts()[0].GetAnswer() != dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED {
		t.Errorf("the server's network: %v, %v", got, err)
	}
}

// The review's M1: every port is listed, up to mostListed, and the first mostAsked
// asked; the rest say they weren't, and a list cut short, or of more containers than
// are read, says so.
func TestAppPortsListMoreThanTheyAsk(t *testing.T) {
	t.Parallel()
	exposed := map[string]struct{}{}
	for p := 8000; p < 8200; p++ {
		exposed[strconv.Itoa(p)+"/tcp"] = struct{}{}
	}
	e := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = exposed })
	var asked []string
	var mu sync.Mutex
	r := portReader{docker: e.Client(), proc: t.TempDir(), enter: inside([]string{containerIP}, nil, &asked, &mu)}
	got, err := r.read(t.Context(), "env_shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	ports := got.GetPorts()
	if len(ports) != mostListed || !got.GetCut() || ports[0].GetPort() != 8000 || len(asked) != mostAsked {
		t.Fatalf("%d ports, cut %t, first %d, asked %d", len(ports), got.GetCut(), ports[0].GetPort(), len(asked))
	}
	for i, p := range ports {
		unasked := p.GetAnswer() == dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED
		if unasked != (i >= mostAsked) {
			t.Errorf("port %d of %d: %s", i, len(ports), portLine(p))
		}
	}

	// A fifth replica isn't read, so what only it listens on may be missing.
	five := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	for i := 2; i <= 5; i++ {
		c := docker.Container{ID: fmt.Sprintf("web-%d", i), Name: fmt.Sprintf("/web-%d", i), Config: docker.Config{Image: "acme/app:1", Labels: map[string]string{docker.LabelProject: docker.Project("env_shop"), docker.LabelService: "web", docker.LabelRevision: "1"}}}
		c.State.Running, c.State.Status, c.State.Pid = true, "running", 5000+i
		five.AddContainer(c)
	}
	got, err = portReader{docker: five.Client(), proc: t.TempDir(), enter: inside([]string{containerIP}, nil, &asked, &mu)}.read(t.Context(), "env_shop", "web")
	if err != nil || !got.GetCut() {
		t.Errorf("five replicas: %v, %v", got, err)
	}
}

// The review's L1 and L2: what listens counts only if the container is the same
// process after it's read, and each port is asked only while it's the same one at
// the same address; once it isn't, nothing asked counts.
func TestAppPortsCountOnlyWhatTheSameContainerSaid(t *testing.T) {
	t.Parallel()
	proc := procWith(t, 4242, listen(9100, false))
	e := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	var asked []string
	var mu sync.Mutex
	fake := inside([]string{containerIP}, nil, &asked, &mu)
	restarts := func(pid int) (*netns, error) {
		e.Edit("web-1", func(c *docker.Container) { c.State.Pid = 5555 })
		return fake(pid)
	}
	got, err := portReader{docker: e.Client(), proc: proc, enter: restarts}.read(t.Context(), "env_shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range got.GetPorts() {
		if p.GetPort() == 9100 || p.GetListening() || p.GetAnswer() != dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED {
			t.Errorf("after a restart between reads: %s", portLine(p))
		}
	}
	if got.GetUnread() != unreadNoAddr || len(asked) != 0 || !got.GetCut() {
		t.Errorf("after a restart between reads: unread %q, asked %v, cut %t", got.GetUnread(), asked, got.GetCut())
	}

	// A process ID on the server's own network that turns out to have restarted is a
	// restart, not the server's network, and the list is cut short either way (the
	// re-check's N2 and its nit).
	reused := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	got, err = portReader{docker: reused.Client(), proc: proc, enter: func(int) (*netns, error) {
		reused.Edit("web-1", func(c *docker.Container) { c.State.Pid = 5556 })
		return nil, errOwnNetwork
	}}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != unreadNoAddr || !got.GetCut() {
		t.Errorf("a reused process ID: %v, %v", got, err)
	}
	same := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}} })
	got, err = portReader{docker: same.Client(), proc: proc, enter: func(int) (*netns, error) { return nil, errOwnNetwork }}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != unreadOwnNet || !got.GetCut() {
		t.Errorf("the server's own network: %v, %v", got, err)
	}

	exposed := map[string]struct{}{}
	for p := 8000; p < 8010; p++ {
		exposed[strconv.Itoa(p)+"/tcp"] = struct{}{}
	}
	moved := webApp(t, func(c *docker.Container) { c.Config.ExposedPorts = exposed })
	var once sync.Once
	n := 0
	enter := func(int) (*netns, error) {
		return &netns{
			owns:  func(string) error { return nil },
			close: func() {},
			dial: func(context.Context, string) (net.Conn, error) {
				mu.Lock()
				n++
				mu.Unlock()
				once.Do(func() {
					moved.Edit("web-1", func(c *docker.Container) {
						c.NetworkSettings.Networks = map[string]*docker.EndpointSettings{"dockwell": {IPAddress: "172.18.0.9"}}
					})
				})
				return nil, &net.OpError{Op: "dial", Err: errors.New("refused")}
			},
		}, nil
	}
	got, err = portReader{docker: moved.Client(), proc: t.TempDir(), enter: enter}.read(t.Context(), "env_shop", "web")
	if err != nil {
		t.Fatal(err)
	}
	if got.GetUnread() != unreadChanged || n >= len(exposed) {
		t.Errorf("an address that moved mid-call: unread %q, dialed %d", got.GetUnread(), n)
	}
	for _, p := range got.GetPorts() {
		if p.GetAnswer() != dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED {
			t.Errorf("an address that moved mid-call: %s", portLine(p))
		}
	}
}

// What a call reads is bounded: an answer's bytes and a probe's time.
func TestAPortAnswerIsBounded(t *testing.T) {
	t.Parallel()
	long := serve(t, func(c net.Conn) {
		_, _ = c.Read(make([]byte, 512))
		_, _ = io.WriteString(c, "HTTP/1.1 200 "+strings.Repeat("O", 10_000)+"\r\n")
	})
	quiet := serve(t, func(c net.Conn) { time.Sleep(4 * portWait) })
	var d net.Dialer
	dialTo := func(port int) func(context.Context, string) (net.Conn, error) {
		return func(ctx context.Context, _ string) (net.Conn, error) {
			return d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		}
	}
	answer, said := askPort(t.Context(), dialTo(long), containerIP+":80")
	if answer != dockwellv1.PortAnswer_PORT_ANSWER_HTTP || len(said) > portSaid || !strings.HasPrefix(said, "200 OOO") {
		t.Errorf("a long status line said %s %q", answer, said)
	}
	start := time.Now()
	answer, said = askPort(t.Context(), dialTo(quiet), containerIP+":80")
	if took := time.Since(start); took > portWait+time.Second {
		t.Errorf("a quiet port took %s", took)
	}
	if answer != dockwellv1.PortAnswer_PORT_ANSWER_OTHER {
		t.Errorf("a quiet port said %s %q", answer, said)
	}
}

// A service with no container running, on the server's own network, or with no
// TCP port says why nothing was read, and an agent without Docker refuses the call.
func TestAppPortsSayWhyNothingWasRead(t *testing.T) {
	t.Parallel()
	e := dockertest.New(t)
	got, err := portReader{docker: e.Client()}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != "no container of it runs" {
		t.Errorf("none running: %v, %v", got, err)
	}
	host := webApp(t, func(c *docker.Container) { c.HostConfig.NetworkMode = "host" })
	got, err = portReader{docker: host.Client()}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != unreadOwnNet || len(got.GetPorts()) != 0 {
		t.Errorf("host network: %v, %v", got, err)
	}
	var asked []string
	var mu sync.Mutex
	bare := webApp(t, func(*docker.Container) {})
	got, err = portReader{docker: bare.Client(), proc: t.TempDir(), enter: inside(nil, nil, &asked, &mu)}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != "it exposes, publishes and listens on no TCP port" {
		t.Errorf("no ports: %v, %v", got, err)
	}
	if _, err := (&calls{}).appPorts(t.Context(), &agentv1.AppPortsCall{Environment: "env_shop", Service: "web"}); err == nil {
		t.Error("an agent without Docker read ports")
	}
}

// The agent's own network is never entered as a container's, and a network that
// can't be entered says so and leaves the thread as it was.
func TestEnteringANetworkRefusesTheAgentsOwn(t *testing.T) {
	t.Parallel()
	if _, err := enterNetwork("/proc")(os.Getpid()); !errors.Is(err, errOwnNetwork) {
		t.Errorf("entering the agent's own network said %v", err)
	}
	if _, err := enterNetwork(t.TempDir())(4242); err == nil {
		t.Error("a process with no network was entered")
	}
}

// insideAddress is the address the namespace test's helper holds inside its own
// network, from a documentation range, so it's on no machine's interface.
const insideAddress = "192.0.2.5:18081"

// TestPortsNamespaceHelper is the namespace test's helper, run by it inside a
// network of its own: it brings up lo and a dummy interface holding insideAddress,
// listens there, says "ready", and answers each connection "inside". Run any other
// way, it does nothing.
func TestPortsNamespaceHelper(t *testing.T) {
	if os.Getenv("DOCKWELL_PORTS_HELPER") != "1" {
		return
	}
	host, _, _ := net.SplitHostPort(insideAddress)
	for _, words := range [][]string{
		{"link", "set", "lo", "up"},
		{"link", "add", "d0", "type", "dummy"},
		{"addr", "add", host + "/32", "dev", "d0"},
		{"link", "set", "d0", "up"},
	} {
		if out, err := exec.Command("ip", words...).CombinedOutput(); err != nil {
			fmt.Printf("ip %s: %v %s\n", strings.Join(words, " "), err, out)
			return
		}
	}
	l, err := net.Listen("tcp", insideAddress)
	if err != nil {
		fmt.Printf("listen: %v\n", err)
		return
	}
	fmt.Println("ready")
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin) // the test ends it by closing stdin
		_ = l.Close()
	}()
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		_, _ = io.WriteString(c, "inside\n")
		_ = c.Close()
	}
}

// The re-check's N4: inside a network of its own, a socket is made in that network
// and a dial to one of its own addresses answers there, through lo, while the
// machine's own address isn't the network's and a listener on it isn't reached. It
// needs a network namespace to make and to enter, which takes root, or a kernel
// that lets an ordinary user make one and enter it; elsewhere it skips, saying why.
func TestAddressesAreCheckedInsideTheNetworkEntered(t *testing.T) {
	t.Parallel()
	local := localAddresses(t)
	if len(local) == 0 {
		t.Skip("the test machine has no address beyond loopback to compare")
	}
	if _, err := exec.LookPath("ip"); err != nil {
		t.Skip("there's no ip command here to set up a network namespace")
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	child := exec.CommandContext(ctx, "unshare", "--user", "--map-root-user", "--net", os.Args[0], "-test.run=^TestPortsNamespaceHelper$")
	child.Env = append(os.Environ(), "DOCKWELL_PORTS_HELPER=1")
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	// What it prints and what unshare says if it can't go both to one pipe.
	stdout, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	child.Stdout, child.Stderr = w, w
	if err := child.Start(); err != nil {
		_ = w.Close()
		_ = stdout.Close()
		t.Skipf("can't make a network namespace here: %v", err)
	}
	_ = w.Close()
	defer func() { _ = stdout.Close() }()
	t.Cleanup(func() { _ = stdin.Close(); cancel(); _ = child.Wait() })
	ready := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		var said strings.Builder
		for sc.Scan() {
			if sc.Text() == "ready" {
				ready <- ""
				_, _ = io.Copy(io.Discard, stdout)
				return
			}
			said.WriteString(sc.Text() + " ")
		}
		ready <- "the helper ended: " + said.String()
	}()
	select {
	case why := <-ready:
		if why != "" {
			t.Skipf("can't set up a network namespace here: %s", why)
		}
	case <-time.After(10 * time.Second):
		t.Skip("the helper's network namespace wasn't ready in 10 s")
	}
	n, err := enterNetwork("/proc")(child.Process.Pid)
	if err != nil {
		t.Skipf("can't open the helper's network: %v", err)
	}
	defer n.close()

	// Its own address is its own inside, and no one's outside.
	if err := n.owns(insideAddress); err != nil {
		if strings.Contains(err.Error(), "enter the container's network") {
			t.Skipf("can't enter a network namespace here: %v", err)
		}
		t.Fatalf("inside, %s isn't the network's own: %v", insideAddress, err)
	}
	if ownAddress(insideAddress) == nil {
		t.Fatalf("outside, %s is the machine's own, so this proves nothing", insideAddress)
	}
	// A socket made inside reaches the listener there, through lo, from that address.
	c, err := n.dial(t.Context(), insideAddress)
	if err != nil {
		t.Fatalf("dialing %s inside: %v", insideAddress, err)
	}
	if host, _, _ := net.SplitHostPort(c.LocalAddr().String()); host+":18081" != insideAddress {
		t.Errorf("dialed %s inside from %s", insideAddress, c.LocalAddr())
	}
	said, _ := bufio.NewReader(c).ReadString('\n')
	_ = c.Close()
	if said != "inside\n" {
		t.Errorf("%s inside said %q", insideAddress, said)
	}

	// The machine's own address, with a listener on it outside, isn't the network's,
	// and a dial to it from inside reaches nothing.
	outside, err := net.Listen("tcp", net.JoinHostPort(local[0], "0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = outside.Close() }()
	reached := make(chan struct{}, 1)
	go func() {
		if c, err := outside.Accept(); err == nil {
			reached <- struct{}{}
			_ = c.Close()
		}
	}()
	if err := n.owns(outside.Addr().String()); err == nil {
		t.Errorf("inside, the machine's %s counts as the network's own", outside.Addr())
	}
	dctx, dcancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
	defer dcancel()
	if c, err := n.dial(dctx, outside.Addr().String()); err == nil {
		_ = c.Close()
		t.Errorf("from inside, the machine's %s was dialed", outside.Addr())
	}
	select {
	case <-reached:
		t.Error("the listener outside was reached from inside")
	case <-time.After(100 * time.Millisecond):
	}
}

// nonlocalBind is whether this machine lets a socket bind to an address it doesn't
// have, for address's family, as its sysctl says: "1" lets it, "0" refuses.
func nonlocalBind(t *testing.T, address string) string {
	t.Helper()
	file := "/proc/sys/net/ipv4/ip_nonlocal_bind"
	if a, err := netip.ParseAddr(address); err == nil && a.Is6() && !a.Is4In6() {
		file = "/proc/sys/net/ipv6/ip_nonlocal_bind"
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(b))
}

// passes reports an address askable lets through to a dial.
func passes(address string) bool {
	_, err := askable(net.JoinHostPort(address, "22"))
	return err == nil
}

// The second re-check's N1: a container that can change its own network can route
// even its own address out, so it's listed and never asked; one with no such power
// is asked as ever.
func TestAppPortsAskNothingOfAContainerThatCanChangeItsNetwork(t *testing.T) {
	t.Parallel()
	for name, edit := range map[string]func(*docker.Container){
		"privileged":         func(c *docker.Container) { c.HostConfig.Privileged = true },
		"NET_ADMIN":          func(c *docker.Container) { c.HostConfig.CapAdd = []string{"NET_ADMIN"} },
		"CAP_SYS_ADMIN":      func(c *docker.Container) { c.HostConfig.CapAdd = []string{"CHOWN", "CAP_SYS_ADMIN"} },
		"ALL":                func(c *docker.Container) { c.HostConfig.CapAdd = []string{"all"} },
		"ip_nonlocal_bind":   func(c *docker.Container) { c.HostConfig.Sysctls = map[string]string{"net.ipv4.ip_nonlocal_bind": "1"} },
		"ipv6 nonlocal bind": func(c *docker.Container) { c.HostConfig.Sysctls = map[string]string{"net/ipv6/ip_nonlocal_bind": "1"} },
	} {
		t.Run(name, func(t *testing.T) {
			e := webApp(t, func(c *docker.Container) {
				c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}}
				edit(c)
			})
			var asked []string
			var mu sync.Mutex
			got, err := portReader{docker: e.Client(), proc: t.TempDir(), enter: inside([]string{containerIP}, nil, &asked, &mu)}.read(t.Context(), "env_shop", "web")
			if err != nil {
				t.Fatal(err)
			}
			if got.GetUnread() != unreadPowers || len(asked) != 0 || len(got.GetPorts()) != 1 || got.GetPorts()[0].GetAnswer() != dockwellv1.PortAnswer_PORT_ANSWER_UNSPECIFIED {
				t.Errorf("asked %v, got %v", asked, got)
			}
		})
	}
	// NET_RAW, and a sysctl set back to 0, give no such power.
	e := webApp(t, func(c *docker.Container) {
		c.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}}
		c.HostConfig.CapAdd = []string{"NET_RAW"}
		c.HostConfig.Sysctls = map[string]string{"net.ipv4.ip_nonlocal_bind": "0", "net.core.somaxconn": "1024"}
	})
	var asked []string
	var mu sync.Mutex
	got, err := portReader{docker: e.Client(), proc: t.TempDir(), enter: inside([]string{containerIP}, map[uint32]int{80: closedPort(t)}, &asked, &mu)}.read(t.Context(), "env_shop", "web")
	if err != nil || got.GetUnread() != "" || len(asked) != 1 {
		t.Errorf("a container with no network power: asked %v, got %v, %v", asked, got, err)
	}
}
