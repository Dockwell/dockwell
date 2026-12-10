// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"google.golang.org/protobuf/encoding/protojson"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/backup"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

// TestMeshPortPathKeepsToReadersOnRealKernel runs the agent's own port path at
// both ends (ADR 0134): its forward rules, its readers' set and binding, which
// it keeps from Docker's events and reads, and its resolver, on two servers in
// network namespaces, each agent with a Docker of its own that answers as the
// engine does. The guard the agent keeps beside its rules holds the path closed
// while they're flushed.

const (
	portAgentPrefix = "port-agent "
	ppReader2       = "10.112.0.13"
	ppReader2MAC    = "02:00:00:00:00:13"
	ppReader3       = "10.112.0.14"
	ppReader3MAC    = "02:00:00:00:00:14"
	ppHostPort      = 40013
	ppStalePort     = 40014
	ppPrivateName   = "shared-db.production.data.dockwell.internal"
)

// fakeEngine answers what the agent asks of Docker for port paths: networks,
// containers and the event stream.
type fakeEngine struct {
	t      *testing.T
	socket string
	mu     sync.Mutex
	nets   map[string]fakeNet
	cons   map[string]fakeCon
	subs   map[chan string]bool
	// slow holds a container's inspection that long, as a busy Docker does.
	slow map[string]time.Duration
}

type fakeNet struct{ id, name, scope, subnet string }

type fakeCon struct {
	id, project, service, sandbox string
	network, ip, mac, endpoint    string
}

func fakeID(seed string) string {
	return strings.Repeat(fmt.Sprintf("%x", seed), 64)[:64]
}

func newFakeEngine(t *testing.T, name string) *fakeEngine {
	t.Helper()
	dir, err := os.MkdirTemp("", "dw-pp-docker-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	e := &fakeEngine{t: t, socket: filepath.Join(dir, name+".sock"), nets: map[string]fakeNet{}, cons: map[string]fakeCon{}, subs: map[chan string]bool{}}
	l, err := net.Listen("unix", e.socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(e.serve), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	return e
}

var apiPrefix = regexp.MustCompile(`^/v[0-9.]+`)

func (e *fakeEngine) serve(w http.ResponseWriter, r *http.Request) {
	path := apiPrefix.ReplaceAllString(r.URL.Path, "")
	reply := func(v any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(v)
	}
	switch {
	case path == "/version" || path == "/_ping":
		reply(map[string]string{"Version": "28.2.2", "ApiVersion": "1.50", "MinAPIVersion": "1.24"})
	case path == "/networks":
		e.mu.Lock()
		var out []any
		for _, n := range e.nets {
			out = append(out, e.network(n))
		}
		e.mu.Unlock()
		reply(out)
	case strings.HasPrefix(path, "/networks/"):
		id := strings.TrimPrefix(path, "/networks/")
		e.mu.Lock()
		defer e.mu.Unlock()
		for _, n := range e.nets {
			if n.id == id || n.name == id {
				reply(e.network(n))
				return
			}
		}
		http.Error(w, `{"message":"network not found"}`, http.StatusNotFound)
	case strings.HasPrefix(path, "/containers/") && strings.HasSuffix(path, "/json"):
		id := strings.TrimSuffix(strings.TrimPrefix(path, "/containers/"), "/json")
		e.mu.Lock()
		c, ok := e.cons[id]
		n := e.nets[c.network]
		slow := e.slow[id]
		e.mu.Unlock()
		if slow > 0 {
			select {
			case <-time.After(slow):
			case <-r.Context().Done():
				return
			}
		}
		if !ok {
			http.Error(w, `{"message":"no such container"}`, http.StatusNotFound)
			return
		}
		reply(map[string]any{
			"Id": c.id, "Name": "/" + c.service, "State": map[string]any{"Running": true},
			"Config": map[string]any{"Labels": map[string]string{docker.LabelProject: c.project, docker.LabelService: c.service}},
			"NetworkSettings": map[string]any{"SandboxKey": c.sandbox, "Networks": map[string]any{
				n.name: map[string]string{"NetworkID": c.network, "IPAddress": c.ip, "MacAddress": c.mac, "EndpointID": c.endpoint},
			}},
		})
	case path == "/events":
		ch := make(chan string, 16)
		e.mu.Lock()
		e.subs[ch] = true
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			delete(e.subs, ch)
			e.mu.Unlock()
		}()
		w.WriteHeader(http.StatusOK)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		for {
			select {
			case <-r.Context().Done():
				return
			case line := <-ch:
				_, _ = fmt.Fprintln(w, line)
				if f, ok := w.(http.Flusher); ok {
					f.Flush()
				}
			}
		}
	default:
		http.Error(w, `{"message":"not here"}`, http.StatusNotFound)
	}
}

func (e *fakeEngine) network(n fakeNet) map[string]any {
	containers := map[string]any{}
	for id := range e.cons {
		if c := e.cons[id]; c.network == n.id {
			containers[c.id] = map[string]string{"Name": c.service, "EndpointID": c.endpoint, "MacAddress": c.mac, "IPv4Address": c.ip + "/26"}
		}
	}
	return map[string]any{
		"Id": n.id, "Name": n.name, "Driver": "bridge",
		"Labels":     map[string]string{labelScope: n.scope, labelSubnet: n.subnet},
		"IPAM":       map[string]any{"Config": []map[string]string{{"Subnet": n.subnet}}},
		"Containers": containers,
	}
}

func (e *fakeEngine) emit(event string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for ch := range e.subs {
		select {
		case ch <- event:
		default:
		}
	}
}

// join puts a container on its network, and says so as Docker does.
func (e *fakeEngine) join(c fakeCon) {
	e.mu.Lock()
	e.cons[c.id] = c
	e.mu.Unlock()
	e.emit(fmt.Sprintf(`{"Type":"network","Action":"connect","Actor":{"ID":%q,"Attributes":{"container":%q}}}`, c.network, c.id))
}

// setup changes what the engine holds under its lock, as its handlers read it
// under the lock: an agent from an earlier case may still be reading.
func (e *fakeEngine) setup(change func()) {
	e.mu.Lock()
	defer e.mu.Unlock()
	change()
}

// leave takes a container off its network and away.
func (e *fakeEngine) leave(id string) {
	e.mu.Lock()
	c := e.cons[id]
	delete(e.cons, id)
	e.mu.Unlock()
	e.emit(fmt.Sprintf(`{"Type":"network","Action":"disconnect","Actor":{"ID":%q,"Attributes":{"container":%q}}}`, c.network, id))
	e.emit(fmt.Sprintf(`{"Type":"container","Action":"destroy","Actor":{"ID":%q}}`, id))
}

// portAgentCase is what an agent in a server's namespace runs with.
type portAgentCase struct {
	Desired      *agentv1.MeshDesired
	Socket, Dir  string
	VolumeCgroup string
	// Whole runs the agent's mesh whole, as it runs on a server: its WireGuard,
	// rules and resolver from Apply, kept by Maintain, with Docker's events and
	// the checks it makes on its own.
	Whole bool
	// EventHold holds each reader's event that long between the port book taking
	// it and its set loading, so a reader's first lookup comes in between.
	EventHold time.Duration
}

// TestMeshPortPathAgentHelper is an agent's port paths in a server's namespace:
// its guard, its rules and resolver, its reads and Docker's events, and a
// command for each step the test asks of it on stdin.
func TestMeshPortPathAgentHelper(t *testing.T) {
	raw := os.Getenv("DOCKWELL_PORT_AGENT")
	if raw == "" {
		t.Skip("this helper runs inside the port path test's namespaces")
	}
	var c portAgentCase
	if err := json.Unmarshal([]byte(raw), &c); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if c.EventHold > 0 {
		portEventHold = func() { time.Sleep(c.EventHold) }
	}
	say := func(format string, args ...any) { fmt.Printf(portAgentPrefix+format+"\n", args...) }
	m := &Manager{Dir: c.Dir, Docker: docker.New(c.Socket), Tools: &hosttool.Runner{}, portKick: make(chan struct{}, 1)}
	var volumes *FleetVolumes
	if c.VolumeCgroup != "" {
		m.AgentCgroup = "/" + filepath.Base(c.VolumeCgroup)
		if err := os.WriteFile(filepath.Join(c.VolumeCgroup, "cgroup.procs"), []byte("0"), 0o600); err != nil {
			t.Fatal(err)
		}
		volumes = &FleetVolumes{
			Mesh: m, Dir: filepath.Join(c.Dir, "fleet-volumes"),
			Backup: &backup.Runner{Client: m.Docker, Binary: os.Getenv("DOCKWELL_TEST_VOLUME_HELPER")},
		}
	}
	none := []netip.AddrPort{}
	m.dns.upstreams.Store(&none)
	kick := m.portKick
	if c.Whole {
		if err := m.Apply(ctx, c.Desired); err != nil {
			t.Fatal(err)
		}
		m.mu.Lock()
		err := m.refreshDNS(ctx)
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		go m.Maintain(ctx)
		// Maintain takes the kicks.
		kick = nil
	} else {
		m.desired, m.running = c.Desired, true
		for _, rule := range meshGuardRules() {
			if err := m.setRule(ctx, iptablesLegacy, rule, true); err != nil {
				t.Fatal(err)
			}
		}
		m.mu.Lock()
		err := m.refreshDNS(ctx)
		m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		ask := m.askPorts
		m.dns.portRead.Store(&ask)
		go m.watchPorts(ctx)
	}
	say("ready")
	lines := make(chan string)
	go func() {
		scanner := bufio.NewScanner(os.Stdin)
		scanner.Buffer(make([]byte, 1<<16), 1<<20)
		for scanner.Scan() {
			lines <- scanner.Text()
		}
		close(lines)
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			m.readPorts(ctx, "")
			m.checkPorts(ctx)
		case line, ok := <-lines:
			switch {
			case !ok:
				return
			case strings.HasPrefix(line, "apply "):
				// A new policy, as the control plane sends one: a change that moves an
				// end of a link (ADR 0134, slice 4).
				next := &agentv1.MeshDesired{}
				err := protojson.Unmarshal([]byte(strings.TrimPrefix(line, "apply ")), next)
				if err == nil {
					err = m.Apply(ctx, next)
				}
				if err == nil {
					m.mu.Lock()
					err = m.refreshDNS(ctx)
					m.mu.Unlock()
				}
				say("applied %v", err)
			case line == "reload":
				m.mu.Lock()
				err := m.applyFirewall(ctx, m.lastLocal, true, m.dnsRules)
				m.mu.Unlock()
				say("done %v", err)
			case strings.HasPrefix(line, "dns "):
				// The resolver a container on this network is given.
				req := &docker.CreateRequest{HostConfig: docker.HostConfig{NetworkMode: strings.TrimPrefix(line, "dns ")}}
				err := m.ConfigureDNS(ctx, req)
				say("dns %s %v", strings.Join(req.HostConfig.DNS, ","), err)
			case strings.HasPrefix(line, "reach "):
				// The step's check from a reader just started (ADR 0134, step 5).
				fields := strings.Fields(line)
				within, err := time.ParseDuration(fields[len(fields)-1])
				if len(fields) < 3 || err != nil {
					say("reach %q %v", line, err)
					continue
				}
				container := fields[1]
				portPathReach = within
				keys := fields[2 : len(fields)-1]
				if len(keys) == 0 {
					keys = []string{"env_APP/db"}
				}
				say("reach %v", m.CheckPortPaths(ctx, keys, container))
			case strings.HasPrefix(line, "policy "):
				var policy agentv1.MeshDesired
				if err := protojson.Unmarshal([]byte(strings.TrimPrefix(line, "policy ")), &policy); err != nil {
					say("policy %v", err)
					continue
				}
				say("policy %v", m.Apply(ctx, &policy))
			case strings.HasPrefix(line, "volume "):
				var ask agentv1.FleetVolumeCall
				if err := protojson.Unmarshal([]byte(strings.TrimPrefix(line, "volume ")), &ask); err != nil {
					say("volume %v", err)
					continue
				}
				if volumes == nil {
					say("volume fleet volume transfer was not configured")
					continue
				}
				callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
				result, err := volumes.Call(callCtx, &ask)
				cancel()
				if err != nil {
					say("volume %v", err)
					continue
				}
				raw, err := protojson.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				say("volume %s", raw)
			case strings.HasPrefix(line, "cache "):
				var check portCacheCheck
				if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "cache ")), &check); err != nil {
					say("cache check request could not be read")
					continue
				}
				callCtx, cancel := context.WithTimeout(ctx, 25*time.Second)
				say("cache %v", m.CheckFleetCache(callCtx, &check.Request, check.Password))
				cancel()
			case line == "peers":
				// Whether each peer answers through the tunnel, by the probe this
				// agent reports its peers with.
				m.mu.Lock()
				desired := m.desired
				m.mu.Unlock()
				rows, err := readKernel(desired)
				if err != nil {
					say("peers error %v", err)
					continue
				}
				probePeers(desired, rows)
				body, _ := protojson.Marshal(&agentv1.MeshReport{Peers: rows})
				say("peers %s", body)
			case line == "check":
				m.checkPorts(ctx)
				m.mu.Lock()
				out := &agentv1.MeshReport{PortPaths: m.ports.portStates(m.portPaths)}
				m.mu.Unlock()
				body, _ := protojson.Marshal(out)
				say("states %s", body)
			}
		}
	}
}

type portCacheCheck struct {
	Request  agentv1.CheckFleetCacheCall
	Password string
}

// portAgent is a running agent helper, and how the test talks to it.
type portAgent struct {
	cmd   *exec.Cmd
	in    *bufio.Writer
	lines chan string
	stop  context.CancelFunc
	pipe  interface{ Close() error }
}

func (f *bindingFixture) startAgent(server string, c portAgentCase) *portAgent {
	f.t.Helper()
	return startPortAgent(f.t, server, []string{"ip", "netns", "exec", f.ns[server]}, f.exe, c)
}

// startPortAgent runs the agent helper through enter, a command that runs what
// follows it in a server's network namespace.
func startPortAgent(t *testing.T, server string, enter []string, exe string, c portAgentCase) *portAgent {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cmd := exec.CommandContext(ctx, enter[0], append(enter[1:], exe, "-test.run=^TestMeshPortPathAgentHelper$")...)
	cmd.Env = append(os.Environ(), "DOCKWELL_PORT_AGENT="+string(raw), "GORACE=atexit_sleep_ms=0")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	a := &portAgent{cmd: cmd, in: bufio.NewWriter(stdin), lines: make(chan string, 8), stop: cancel, pipe: stdin}
	go func() {
		scanner := bufio.NewScanner(stdout)
		scanner.Buffer(make([]byte, 1<<16), 1<<20)
		for scanner.Scan() {
			if line, ok := strings.CutPrefix(scanner.Text(), portAgentPrefix); ok {
				a.lines <- line
			}
		}
		close(a.lines)
	}()
	t.Cleanup(a.kill)
	if got := a.next(t); got != "ready" {
		t.Fatalf("the agent on %s said %q", server, got)
	}
	return a
}

func (a *portAgent) next(t *testing.T) string {
	t.Helper()
	select {
	case line, ok := <-a.lines:
		if !ok {
			t.Fatal("the agent stopped")
		}
		return line
	case <-time.After(30 * time.Second):
		t.Fatal("the agent didn't answer")
		return ""
	}
}

func (a *portAgent) ask(t *testing.T, command string) string {
	t.Helper()
	if _, err := a.in.WriteString(command + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := a.in.Flush(); err != nil {
		t.Fatal(err)
	}
	return a.next(t)
}

func (a *portAgent) states(t *testing.T) []*agentv1.MeshPortPathState {
	t.Helper()
	line := a.ask(t, "check")
	var r agentv1.MeshReport
	if err := protojson.Unmarshal([]byte(strings.TrimPrefix(line, "states ")), &r); err != nil {
		t.Fatalf("read the agent's states %q: %v", line, err)
	}
	return r.GetPortPaths()
}

// peers says which of its peers the agent's own probe finds answering through
// the tunnel now.
func (a *portAgent) peers(t *testing.T) map[string]bool {
	t.Helper()
	line := a.ask(t, "peers")
	body, ok := strings.CutPrefix(line, "peers ")
	if !ok || strings.HasPrefix(body, "error ") {
		t.Fatalf("the agent's probe of its peers said %q", line)
	}
	var r agentv1.MeshReport
	if err := protojson.Unmarshal([]byte(body), &r); err != nil {
		t.Fatalf("read the agent's peers %q: %v", line, err)
	}
	out := map[string]bool{}
	for _, p := range r.GetPeers() {
		out[p.GetServerId()] = p.GetProbePassed()
	}
	return out
}

func (a *portAgent) kill() {
	a.stop()
	_ = a.pipe.Close()
	_ = a.cmd.Wait()
}

// resolve asks the resolver for name from role, as the app's own resolver
// would: the answer's address, or "rcode N".
func (f *bindingFixture) resolve(role, server, name string) string {
	f.t.Helper()
	cmd := f.helper(f.t.Context(), role, portBindingCase{Mode: "resolve", Addr: server, Banner: name})
	out, _ := cmd.CombinedOutput()
	if m := regexp.MustCompile(bindHelperPrefix + `(answer \S+|rcode \S+)`).FindSubmatch(out); m != nil {
		return string(m[1])
	}
	return "no answer: " + string(out)
}

// resolveOnce sends one DNS query for c.Banner to c.Addr over UDP.
func resolveOnce(t *testing.T, c portBindingCase) string {
	t.Helper()
	q := dnsmessage.Message{Header: dnsmessage.Header{ID: 9, RecursionDesired: true}, Questions: []dnsmessage.Question{{
		Name: dnsmessage.MustNewName(c.Banner + "."), Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET,
	}}}
	raw, err := q.Pack()
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("udp4", c.Addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := conn.Write(raw); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 512)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatal(err)
	}
	var reply dnsmessage.Message
	if err := reply.Unpack(buf[:n]); err != nil {
		t.Fatal(err)
	}
	for i := range reply.Answers {
		if r, ok := reply.Answers[i].Body.(*dnsmessage.AResource); ok {
			return "answer " + netip.AddrFrom4(r.A).String()
		}
	}
	return "rcode " + strconv.Itoa(int(reply.RCode))
}

// addContainer makes another container's namespace on a server's bridge.
func (f *bindingFixture) addContainer(role, server, bridge, mac, address, gw string) {
	f.t.Helper()
	name := fmt.Sprintf("dw-pp-%s-%d", role, os.Getpid())
	f.run("ip", "netns", "add", name)
	f.t.Cleanup(func() { _ = exec.Command("ip", "netns", "delete", name).Run() })
	f.ns[role] = name
	f.ip(role, "link", "set", "lo", "up")
	f.run("ip", "link", "add", "eth0", "netns", name, "type", "veth", "peer", "name", "pbv-"+role, "netns", f.ns[server])
	f.ip(server, "link", "set", "pbv-"+role, "master", bridge, "up")
	f.ip(role, "link", "set", "eth0", "address", mac)
	f.ip(role, "addr", "add", address+"/26", "dev", "eth0")
	f.ip(role, "link", "set", "eth0", "up")
	f.ip(role, "route", "add", "default", "via", gw)
}

// removeContainer takes a container's namespace, and its port, away.
func (f *bindingFixture) removeContainer(role, server string) {
	f.t.Helper()
	f.ip(server, "link", "del", "pbv-"+role)
	f.run("ip", "netns", "delete", f.ns[role])
}

// The agent's own rules, as it ships and loads them, keep a port path to its
// readers, with br_netfilter sending bridged frames through the IP hooks and
// without (the review's M4).
func TestMeshPortPathKeepsToReadersOnRealKernel(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" || os.Geteuid() != 0 {
		t.Skip("creating network namespaces needs DOCKWELL_TEST_REAL_MESH=1 and root")
	}
	for _, mode := range bridgeNetfilterModes(t) {
		t.Run(mode.name, func(t *testing.T) { checkPortPathKeepsToReaders(t, mode.value) })
	}
}

func checkPortPathKeepsToReaders(t *testing.T, bridgeNF string) {
	appNet, otherNet, dataNet := fakeID("app"), fakeID("oth"), fakeID("dat")
	names := bindingBridges{"br-" + appNet[:12], "br-" + otherNet[:12], "br-" + dataNet[:12]}
	f := newBindingFixtureOf(t, bridgeNF, "pp", names)
	f.nft("b", fmt.Sprintf(`table inet port_path_count {
counter host {}
counter stale {}
chain count { type filter hook prerouting priority -400; policy accept;
iifname "dockwell-mesh" tcp sport %d counter name host
iifname "dockwell-mesh" ip saddr %s tcp sport %d counter name stale
}
}
`, ppHostPort, bindReader, ppStalePort))
	countIn := func(name string) int {
		t.Helper()
		out := f.run("ip", "netns", "exec", f.ns["b"], "nft", "list", "counter", "inet", "port_path_count", name)
		m := regexp.MustCompile(`packets (\d+)`).FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("read counter %s: %s", name, out)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}

	sandbox := func(role string) string { return "/var/run/netns/" + f.ns[role] }
	ea, eb := newFakeEngine(t, "a"), newFakeEngine(t, "b")
	ea.setup(func() {
		ea.nets[appNet] = fakeNet{appNet, "app_default", appScope, "10.112.0.0/26"}
		ea.nets[otherNet] = fakeNet{otherNet, "other_default", "env_OTHER", "10.112.0.64/26"}
	})
	eb.setup(func() { eb.nets[dataNet] = fakeNet{dataNet, "data_default", dataScope, "10.112.16.0/26"} })
	con := func(id, project, service, role, network, ip, mac string) fakeCon {
		return fakeCon{id: fakeID(id), project: project, service: service, sandbox: sandbox(role), network: network, ip: ip, mac: mac, endpoint: fakeID("ep-" + id)}
	}
	readerCon := con("rd1", "env_app", "blog", "reader", appNet, bindReader, bindReaderMAC)
	ea.setup(func() {
		ea.cons[readerCon.id] = readerCon
		ea.cons[fakeID("int")] = con("int", "env_app", "wiki", "intruder", appNet, bindIntruder, bindIntrMAC)
		ea.cons[fakeID("oth")] = con("oth", "env_other", "blog", "other", otherNet, bindOther, bindOtherMAC)
	})
	dbCon := con("db1", "env_data", "shared-db", "db", dataNet, bindDB, bindDBContMAC)
	eb.setup(func() {
		eb.cons[dbCon.id] = dbCon
		eb.cons[fakeID("sqt")] = con("sqt", "env_data", "cache", "squat", dataNet, bindSquat, bindSquatMAC)
	})

	path := &agentv1.MeshPortPath{
		Key: "env_APP/db", AppServer: "a", AppSubnet: "10.112.0.0/26", AppScope: appScope, Readers: []string{"blog"},
		DatabaseServer: "b", DatabaseAddress: bindDB, Port: bindPort, DatabaseScope: dataScope, DatabaseService: "shared-db", PrivateName: ppPrivateName,
	}
	desiredA := &agentv1.MeshDesired{
		Address: "10.111.255.1/32", ContainerBlock: "10.112.0.0/20", ListenPort: fleet.Port, PortPaths: []*agentv1.MeshPortPath{path},
		Peers: []*agentv1.MeshPeer{{ServerId: "b", Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20", Networks: []*agentv1.MeshNetwork{{Scope: dataScope, Subnet: "10.112.16.0/26"}}}},
	}
	desiredB := &agentv1.MeshDesired{
		Address: "10.111.255.2/32", ContainerBlock: "10.112.16.0/20", ListenPort: fleet.Port, PortPaths: []*agentv1.MeshPortPath{path},
		Peers: []*agentv1.MeshPeer{{ServerId: "a", Address: "10.111.255.1/32", ContainerBlock: "10.112.0.0/20", Networks: []*agentv1.MeshNetwork{{Scope: appScope, Subnet: "10.112.0.0/26"}}}},
	}
	caseA := portAgentCase{Desired: desiredA, Socket: ea.socket, Dir: t.TempDir()}
	agentA := f.startAgent("a", caseA)
	agentB := f.startAgent("b", portAgentCase{Desired: desiredB, Socket: eb.socket, Dir: t.TempDir()})
	db := bindDB + ":5432"
	resolver := fleet.DNSAddress(netip.MustParsePrefix("10.112.0.0/26"), 0).String() + ":53"
	connects := func(t *testing.T, role string, within time.Duration) {
		t.Helper()
		for until := time.Now().Add(within); ; {
			if got := f.dial(role, db, ""); got == "db" {
				return
			} else if time.Now().After(until) {
				t.Fatalf("%s read %q from the database", role, got)
			}
		}
	}
	refused := func(t *testing.T, role, addr, local string) {
		t.Helper()
		if got := f.dial(role, addr, local); got != "" {
			t.Fatalf("%s read %q from %s", role, got, addr)
		}
	}
	steps := []struct {
		name string
		fn   func(t *testing.T)
	}{
		{"a_reader_connects", func(t *testing.T) { connects(t, "reader", 15*time.Second) }},
		{"a_reader_resolves_the_name", func(t *testing.T) {
			if got := f.resolve("reader", resolver, ppPrivateName); got != "answer "+bindDB {
				t.Fatalf("the reader's resolver said %s", got)
			}
		}},
		{"the_checks_report_the_path", func(t *testing.T) {
			states := agentA.states(t)
			if len(states) != 1 || !states[0].GetOk() || states[0].GetRttMicros() == 0 || states[0].GetReaders() != 1 {
				t.Fatalf("the app's end reports %v", states)
			}
			states = agentB.states(t)
			if len(states) != 1 || !states[0].GetBound() {
				t.Fatalf("the database's end reports %v", states)
			}
		}},
		{"a_new_reader_reaches_the_database_before_its_step_ends", func(t *testing.T) {
			if got := agentA.ask(t, "reach "+readerCon.id+" 10s"); got != "reach <nil>" {
				t.Fatalf("the step's check from the reader: %s", got)
			}
			if got := agentA.ask(t, "reach "+fakeID("int")+" 2s"); !strings.Contains(got, "the agent didn't find it on its link db's network within 2 s") {
				t.Fatalf("the step's check from a container that doesn't read the link: %s", got)
			}
		}},
		{"a_non-reader_neither_resolves_nor_connects", func(t *testing.T) {
			if got := f.resolve("intruder", resolver, ppPrivateName); got != "rcode "+strconv.Itoa(int(dnsmessage.RCodeNameError)) {
				t.Fatalf("a container that doesn't read the link got %s", got)
			}
			refused(t, "intruder", db, "")
		}},
		{"another_environment_port_address_and_the_reverse_are_refused", func(t *testing.T) {
			refused(t, "other", db, "")
			refused(t, "reader", bindDB+":5433", "")
			refused(t, "reader", bindSquat+":5432", "")
			refused(t, "db", bindReader+":8080", "")
		}},
		{"a_forged_address_MAC_and_ARP_get_nothing", func(t *testing.T) {
			f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
			f.ip("intruder", "neigh", "replace", bindAppGW, "lladdr", bindAppMAC, "dev", "eth0", "nud", "permanent")
			f.dial("intruder", db, bindReader+":"+strconv.Itoa(bindForgedPort))
			f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
			f.setMAC(bindReaderMAC)
			f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
			refused(t, "intruder", db, bindReader+":"+strconv.Itoa(bindForgedMACPort))
			f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
			f.setMAC(bindIntrMAC)
			if n, m := f.counter("forged"), f.counter("forged_mac"); n != 0 || m != 0 {
				t.Fatalf("%d and %d packets as the reader reached the database's server", n, m)
			}
			f.send("intruder", portBindingCase{Mode: "arp", Iface: "eth0", Op: 1, SrcIP: bindReader, DstIP: bindAppGW})
			f.send("intruder", portBindingCase{Mode: "arp", Iface: "eth0", Op: 1, SrcIP: bindReader, DstIP: bindAppGW, VLAN: true})
			f.send("squat", portBindingCase{Mode: "arp", Iface: "eth0", Op: 1, SrcIP: bindDB, DstIP: bindDBGW})
			time.Sleep(200 * time.Millisecond)
			if mac := f.neighbor("a", names.app, bindReader); mac != bindReaderMAC {
				t.Fatalf("after a claim, the app's server holds %q for the reader", mac)
			}
			if mac := f.neighbor("b", names.db, bindDB); mac != bindDBContMAC {
				t.Fatalf("after a claim, the database's server holds %q for it", mac)
			}
			f.send("intruder", portBindingCase{
				Mode: "inject", Iface: "eth0", DstMAC: bindAppMAC, SrcIP: bindReader, DstIP: bindDB, SrcPort: bindHeldPort, DstPort: bindPort,
			})
			time.Sleep(200 * time.Millisecond)
			if n := f.counter("injected"); n != 0 {
				t.Fatalf("%d injected packets reached the database's server", n)
			}
			connects(t, "reader", 5*time.Second)
		}},
		{"replies_stay_on_the_readers_port", func(t *testing.T) {
			defer f.flood("a", "pbv-reader", bindReaderMAC)()
			wait := f.start("intruder", portBindingCase{Mode: "sniff", Iface: "eth0", SrcIP: bindDB, DstIP: bindReader, For: 3 * time.Second})
			connects(t, "reader", 5*time.Second)
			if got := wait(); got != "count 0" {
				t.Fatalf("the intruder saw the database's replies: %s", got)
			}
		}},
		{"the_server_itself_cannot_use_the_path", func(t *testing.T) {
			f.run("ip", "netns", "exec", f.ns["a"], "sysctl", "-qw", "net.ipv4.ip_nonlocal_bind=1")
			refused(t, "a", db, bindReader+":"+strconv.Itoa(ppHostPort))
			if n := countIn("host"); n != 0 {
				t.Fatalf("%d packets the app's server sent as the reader reached the database's server", n)
			}
		}},
		{"a_reader_remade_with_no_new_policy_connects", func(t *testing.T) {
			ea.leave(readerCon.id)
			f.removeContainer("reader", "a")
			f.addContainer("reader2", "a", names.app, ppReader2MAC, ppReader2, bindAppGW)
			ea.join(con("rd2", "env_app", "blog", "reader2", appNet, ppReader2, ppReader2MAC))
			connects(t, "reader2", 10*time.Second)
			if got := f.resolve("reader2", resolver, ppPrivateName); got != "answer "+bindDB {
				t.Fatalf("the remade reader's resolver said %s", got)
			}
			// The old reader's address admits nothing now.
			f.ip("intruder", "addr", "add", bindReader+"/32", "dev", "eth0")
			refused(t, "intruder", db, bindReader+":"+strconv.Itoa(ppStalePort))
			f.ip("intruder", "addr", "del", bindReader+"/32", "dev", "eth0")
			if n := countIn("stale"); n != 0 {
				t.Fatalf("%d packets from the old reader's address reached the database's server", n)
			}
		}},
		{"a_policy_reload_keeps_the_set", func(t *testing.T) {
			if got := agentA.ask(t, "reload"); got != "done <nil>" {
				t.Fatalf("reload: %s", got)
			}
			if got := f.dial("reader2", db, ""); got != "db" {
				t.Fatalf("right after a reload, the reader read %q", got)
			}
		}},
		{"a_flush_keeps_the_path_closed_and_a_load_puts_it_back", func(t *testing.T) {
			f.run("ip", "netns", "exec", f.ns["a"], "nft", "flush", "ruleset")
			refused(t, "reader2", db, "")
			refused(t, "intruder", db, "")
			if got := agentA.ask(t, "reload"); got != "done <nil>" {
				t.Fatalf("reload: %s", got)
			}
			connects(t, "reader2", 5*time.Second)
		}},
		{"an_agent_restart_puts_it_back", func(t *testing.T) {
			agentA.kill()
			// While the agent is stopped, the kernel keeps the set as it was: a
			// reader that comes back with another address waits for the agent.
			ea.leave(fakeID("rd2"))
			f.removeContainer("reader2", "a")
			f.addContainer("reader3", "a", names.app, ppReader3MAC, ppReader3, bindAppGW)
			ea.mu.Lock()
			r3 := con("rd3", "env_app", "blog", "reader3", appNet, ppReader3, ppReader3MAC)
			ea.cons[r3.id] = r3
			ea.mu.Unlock()
			refused(t, "reader3", db, "")
			agentA = f.startAgent("a", caseA)
			connects(t, "reader3", 15*time.Second)
			refused(t, "intruder", db, "")
		}},
		{"the_database_end_holds_only_the_database", func(t *testing.T) {
			// The container at the pinned address is no longer the database, by its
			// labels: the path admits nothing, and the end says ADDRESS_TAKEN.
			eb.leave(dbCon.id)
			other := dbCon
			other.id, other.service, other.endpoint = fakeID("db2"), "other", fakeID("ep-db2")
			eb.join(other)
			for until := time.Now().Add(10 * time.Second); ; {
				states := agentB.states(t)
				if len(states) == 1 && states[0].GetProblem() == agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_ADDRESS_TAKEN {
					break
				}
				if time.Now().After(until) {
					t.Fatalf("the database's end reports %v", states)
				}
				time.Sleep(200 * time.Millisecond)
			}
			refused(t, "reader3", db, "")
			// The reader's agent only sees a failed dial. The database's report
			// above supplies the cause separately to the control plane.
			if got := agentA.ask(t, "reach "+fakeID("rd3")+" 3s"); !strings.Contains(got, "shared-db didn't answer its link db on port 5432 within 3 s, so the change rolls back") {
				t.Fatalf("the step's check with the address taken: %s", got)
			}
			eb.leave(other.id)
			eb.join(dbCon)
			connects(t, "reader3", 10*time.Second)
		}},
	}
	for _, step := range steps {
		if !t.Run(step.name, step.fn) {
			return
		}
	}
}

// TestMeshDerivedPortPathsHelper applies, with two real agents, the policies the
// control plane derived for a link across servers, which
// TestDerivedPortPathsOnRealKernel in internal/control hands it in a file: the
// app's server's and the database's. It lays the two servers out at the
// addresses those policies name, with a reader of the link, a container beside
// it that doesn't read it, and one of another environment, and asks that the
// path admit the reader and nothing else.
func TestMeshDerivedPortPathsHelper(t *testing.T) {
	file := os.Getenv("DOCKWELL_DERIVED_PORT_PATHS")
	if file == "" {
		t.Skip("this helper runs in TestDerivedPortPathsOnRealKernel")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var derived struct{ App, Database json.RawMessage }
	if err := json.Unmarshal(raw, &derived); err != nil {
		t.Fatal(err)
	}
	desiredA, desiredB := &agentv1.MeshDesired{}, &agentv1.MeshDesired{}
	if err := protojson.Unmarshal(derived.App, desiredA); err != nil {
		t.Fatal(err)
	}
	if err := protojson.Unmarshal(derived.Database, desiredB); err != nil {
		t.Fatal(err)
	}
	if len(desiredA.GetPortPaths()) != 1 || len(desiredB.GetPortPaths()) != 1 {
		t.Fatalf("the derived policies carry %d and %d paths", len(desiredA.GetPortPaths()), len(desiredB.GetPortPaths()))
	}
	p := desiredA.GetPortPaths()[0]
	if p.GetAppSubnet() != bindAppSubnet || p.GetDatabaseAddress() != bindDB || p.GetPort() != bindPort || len(p.GetReaders()) != 1 ||
		desiredA.GetContainerBlock() != "10.112.0.0/20" || desiredB.GetContainerBlock() != "10.112.16.0/20" {
		t.Fatalf("the derived path isn't laid out as this fixture is: %v, blocks %s and %s", p, desiredA.GetContainerBlock(), desiredB.GetContainerBlock())
	}
	appNet, otherNet, dataNet := fakeID("app"), fakeID("oth"), fakeID("dat")
	names := bindingBridges{"br-" + appNet[:12], "br-" + otherNet[:12], "br-" + dataNet[:12]}
	f := newBindingFixtureOf(t, "", "dp", names)
	sandbox := func(role string) string { return "/var/run/netns/" + f.ns[role] }
	ea, eb := newFakeEngine(t, "a"), newFakeEngine(t, "b")
	ea.setup(func() {
		ea.nets[appNet] = fakeNet{appNet, "app_default", p.GetAppScope(), bindAppSubnet}
		ea.nets[otherNet] = fakeNet{otherNet, "other_default", "env_OTHER", "10.112.0.64/26"}
	})
	eb.setup(func() { eb.nets[dataNet] = fakeNet{dataNet, "data_default", p.GetDatabaseScope(), "10.112.16.0/26"} })
	con := func(id, project, service, role, network, ip, mac string) fakeCon {
		return fakeCon{id: fakeID(id), project: project, service: service, sandbox: sandbox(role), network: network, ip: ip, mac: mac, endpoint: fakeID("ep-" + id)}
	}
	app, data := docker.Project(p.GetAppScope()), docker.Project(p.GetDatabaseScope())
	for _, c := range []fakeCon{
		con("rd1", app, p.GetReaders()[0], "reader", appNet, bindReader, bindReaderMAC),
		con("int", app, "wiki", "intruder", appNet, bindIntruder, bindIntrMAC),
		con("oth", "env_other", p.GetReaders()[0], "other", otherNet, bindOther, bindOtherMAC),
	} {
		ea.setup(func() { ea.cons[c.id] = c })
	}
	db := con("db1", data, p.GetDatabaseService(), "db", dataNet, bindDB, bindDBContMAC)
	eb.setup(func() { eb.cons[db.id] = db })
	f.startAgent("a", portAgentCase{Desired: desiredA, Socket: ea.socket, Dir: t.TempDir()})
	f.startAgent("b", portAgentCase{Desired: desiredB, Socket: eb.socket, Dir: t.TempDir()})
	target := bindDB + ":5432"
	resolver := fleet.DNSAddress(netip.MustParsePrefix(bindAppSubnet), 0).String() + ":53"
	t.Run("a_reader_connects", func(t *testing.T) {
		for until := time.Now().Add(15 * time.Second); ; {
			if got := f.dial("reader", target, ""); got == "db" {
				return
			} else if time.Now().After(until) {
				t.Fatalf("the reader read %q from the database", got)
			}
		}
	})
	t.Run("a_reader_resolves_the_name", func(t *testing.T) {
		if got := f.resolve("reader", resolver, p.GetPrivateName()); got != "answer "+bindDB {
			t.Fatalf("the reader's resolver said %s", got)
		}
	})
	t.Run("nothing_else_resolves_or_connects", func(t *testing.T) {
		if got := f.resolve("intruder", resolver, p.GetPrivateName()); got != "rcode "+strconv.Itoa(int(dnsmessage.RCodeNameError)) {
			t.Fatalf("a container that doesn't read the link got %s", got)
		}
		for _, role := range []string{"intruder", "other"} {
			if got := f.dial(role, target, ""); got != "" {
				t.Fatalf("%s read %q from the database", role, got)
			}
		}
		if got := f.dial("reader", bindDB+":5433", ""); got != "" {
			t.Fatalf("the reader read %q from another port", got)
		}
	})
}
