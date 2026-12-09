// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// TestALinkReachesPostgresOnAnotherServerOnRealDocker is ADR 0134 end to end on
// two servers, each a Docker of its own, joined by the agents' WireGuard: a
// PostgreSQL 17 on server B, with the app's user made by B's agent as it makes
// any, and the app on server A signing in to it by its private name, through the
// port path both agents keep, while another container on A neither finds nor
// reaches it. The agents run their mesh whole, as on a server, with no control
// plane: each keeps the path from Docker's events and its own reads, through a
// restart of B's Docker, an address taken from the database, and the database
// made again.
func TestALinkReachesPostgresOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		image: "postgres:17-alpine", data: "/var/lib/postgresql/data", ports: []uint32{5432},
		env: []string{"POSTGRES_PASSWORD=the-administrators"},
		signIn: func(host, password string) []string {
			return []string{
				"psql", "postgresql://blog:" + password + "@" + host + ":5432/blog?connect_timeout=3",
				"-tAc", "select current_user",
			}
		},
	}, true)
}

type dockerLinkDatabase struct {
	image, data string
	env         []string
	ports       []uint32
	signIn      func(host, password string) []string
	native      func(host, password string) []string
}

func TestALinkReachesMySQLOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		image: "mysql:8.4", data: "/var/lib/mysql", ports: []uint32{3306}, env: []string{"MYSQL_ROOT_PASSWORD=the-administrators"},
		signIn: func(host, password string) []string {
			return []string{
				"env", "MYSQL_PWD=" + password, "mysql", "--get-server-public-key", "--ssl-mode=DISABLED", "--connect-timeout=3",
				"-h", host, "-ublog", "blog", "-Nse", "SELECT SUBSTRING_INDEX(CURRENT_USER(),'@',1)",
			}
		},
	}, false)
}

func TestALinkReachesMariaDBOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		image: "mariadb:11.4", data: "/var/lib/mysql", ports: []uint32{3306}, env: []string{"MARIADB_ROOT_PASSWORD=the-administrators"},
		signIn: func(host, password string) []string {
			return []string{
				"env", "MYSQL_PWD=" + password, "mariadb", "--skip-ssl", "--connect-timeout=3", "-h", host, "-ublog",
				"blog", "-Nse", "SELECT SUBSTRING_INDEX(CURRENT_USER(),'@',1)",
			}
		},
	}, false)
}

func TestALinkReachesMongoDBOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		image: "mongo:8.0", data: "/data/db", ports: []uint32{27017},
		env: []string{"MONGO_INITDB_ROOT_USERNAME=root", "MONGO_INITDB_ROOT_PASSWORD=the-administrators"},
		signIn: func(host, password string) []string {
			return []string{
				"mongosh", "--quiet", "mongodb://blog:" + password + "@" + host + ":27017/blog?serverSelectionTimeoutMS=3000",
				"--eval", "print(db.runCommand({connectionStatus: 1}).authInfo.authenticatedUsers[0].user)",
			}
		},
	}, false)
}

func TestALinkReachesClickHouseOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		image: "clickhouse/clickhouse-server:25.8", data: "/var/lib/clickhouse", ports: []uint32{8123, 9000},
		env: []string{"CLICKHOUSE_USER=default", "CLICKHOUSE_PASSWORD=the-administrators", "CLICKHOUSE_DEFAULT_ACCESS_MANAGEMENT=1"},
		signIn: func(host, password string) []string {
			return []string{
				"wget", "-qO-", "--timeout=4", "--tries=1", "--header=X-ClickHouse-User: blog", "--header=X-ClickHouse-Key: " + password,
				"http://" + host + ":8123/?database=blog&query=SELECT%20currentUser()",
			}
		},
		native: func(host, password string) []string {
			return []string{
				"clickhouse-client", "--connect_timeout", "3", "--host", host, "--user", "blog",
				"--password", password, "--database", "blog", "--query", "SELECT currentUser()",
			}
		},
	}, false)
}

func testDatabaseLinkOnRealDocker(t *testing.T, dbCase dockerLinkDatabase, lifecycle bool) {
	t.Helper()
	// The helpers below fail the step that runs them, never the test around it,
	// which can't fail from a step's goroutine.
	cur := t
	phase := func(name string, f func(t *testing.T)) {
		t.Run(name, func(st *testing.T) {
			cur = st
			defer func() { cur = t }()
			f(st)
		})
	}
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run in Docker with NET_ADMIN")
	}
	const password = "a-password-for-blog"
	image := dbCase.image
	run := func(name string, args ...string) string {
		cur.Helper()
		out, err := exec.CommandContext(t.Context(), name, args...).CombinedOutput()
		if err != nil {
			cur.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
		return strings.TrimSpace(string(out))
	}
	d := func(args ...string) string {
		cur.Helper()
		return run("docker", args...)
	}
	wan := d("network", "create", "--subnet", "198.51.101.0/24", "dockwell-database-link-test")
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", wan).Run() })
	// Each server is a Docker in a container, in the host's process namespace, so
	// the process IDs its Docker gives are the host's, as the agent reads them.
	node := func(ip string) dockerNode {
		cur.Helper()
		top := t.TempDir()
		c := d("run", "-d", "--network", wan, "--ip", ip, "--privileged", "--cgroupns=private", "--pid=host",
			"--sysctl", "net.ipv4.ip_forward=1", "--entrypoint", "", "-v", top+":/dw", "-v", top+":"+top,
			dockerFixtureImage, "sleep", "infinity")
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", c).Run() })
		return dockerNode{id: c, pid: d("inspect", "-f", "{{.State.Pid}}", c), dir: filepath.Join(top, "agent"), socket: filepath.Join(top, "docker.sock")}
	}
	a, b := node("198.51.101.10"), node("198.51.101.11")
	in := func(n dockerNode, args ...string) string {
		cur.Helper()
		return run("nsenter", append([]string{"-t", n.pid, "-n", "--"}, args...)...)
	}
	daemon := func(n dockerNode) {
		cur.Helper()
		d("exec", "-d", n.id, "sh", "-ec",
			`exec /usr/local/bin/dind dockerd --host=unix:///dw/docker.sock --pidfile=/dw/dockerd.pid --storage-driver=vfs --data-root "$1" >>/dw/dockerd.log 2>&1`,
			"sh", filepath.Join(filepath.Dir(n.socket), "docker-data"))
		client := docker.New(n.socket)
		for until := time.Now().Add(60 * time.Second); ; {
			if err := client.Ping(t.Context()); err == nil {
				return
			} else if time.Now().After(until) {
				logs, _ := os.ReadFile(filepath.Join(filepath.Dir(n.socket), "dockerd.log"))
				cur.Fatalf("nested Docker did not start: %v\n%s", err, logs)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	for _, n := range []dockerNode{a, b} {
		d("exec", n.id, "sh", "-ec", "command -v iptables-nft; ln -sf \"$(command -v iptables-nft)\" /usr/local/bin/iptables")
		daemon(n)
	}
	on := func(n dockerNode, args ...string) string {
		cur.Helper()
		return d(append([]string{"--host=unix://" + n.socket}, args...)...)
	}
	saved := filepath.Join(t.TempDir(), "database.tar")
	d("save", "-o", saved, image)
	for _, n := range []dockerNode{a, b} {
		on(n, "load", "-i", saved)
	}

	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 2)
	appEnv, dbEnv := env[0], env[1]
	hostRange, pool, _ := fleet.Ranges(fleet.DefaultOverlay, fleet.DefaultPool)
	var keys [2]wgtypes.Key
	for i, n := range []*dockerNode{&a, &b} {
		local, block := fleet.Server(hostRange, pool, uint32(i+1))
		m := Manager{Dir: n.dir}
		if err := m.loadKey(); err != nil {
			cur.Fatal(err)
		}
		keys[i] = m.key.PublicKey()
		n.d = &agentv1.MeshDesired{
			Address: local.String(), ContainerBlock: block.String(),
			OverlayRange: hostRange.String(), ContainerPool: pool.String(), ListenPort: fleet.Port, PublicKey: keys[i][:], Generation: 1,
		}
	}
	network := func(n dockerNode, scope string) (string, *agentv1.MeshNetwork) {
		cur.Helper()
		client := docker.New(n.socket)
		m := &Manager{Dir: n.dir, Docker: client, running: true, desired: n.d}
		req := &docker.NetworkCreate{Name: docker.Project(scope) + "_default", Driver: "bridge"}
		if err := m.ConfigureNetwork(t.Context(), req, docker.Project(scope)); err != nil {
			cur.Fatal(err)
		}
		if _, err := client.CreateNetwork(t.Context(), req); err != nil {
			cur.Fatal(err)
		}
		return req.Name, &agentv1.MeshNetwork{Scope: scope, Subnet: req.Labels[labelSubnet]}
	}
	na, pa := network(a, appEnv)
	nb, pb := network(b, dbEnv)
	dbSubnet := netip.MustParsePrefix(pb.GetSubnet())
	dbAddr, otherAddr := nthAddr(dbSubnet, 10), nthAddr(dbSubnet, 11)
	a.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "b", PublicKey: keys[1][:], Address: b.d.GetAddress(), ContainerBlock: b.d.GetContainerBlock(),
		Endpoint: "198.51.101.11:51820", OuterAddress: "198.51.101.11", KeepAlive: true, Networks: []*agentv1.MeshNetwork{pb},
	}}
	b.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "a", PublicKey: keys[0][:], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(),
		Endpoint: "198.51.101.10:51820", OuterAddress: "198.51.101.10", KeepAlive: true, Networks: []*agentv1.MeshNetwork{pa},
	}}
	name := fleet.LinkedDNSName("shared-db", "production", "data")
	path := &agentv1.MeshPortPath{
		Key: appEnv + "/database", AppServer: "a", AppSubnet: pa.GetSubnet(), AppScope: appEnv, Readers: []string{"blog"},
		DatabaseServer: "b", DatabaseAddress: dbAddr, Port: dbCase.ports[0], DatabaseScope: dbEnv, DatabaseService: "shared-db", PrivateName: name,
	}
	a.d.PortPaths = []*agentv1.MeshPortPath{path}
	b.d.PortPaths = []*agentv1.MeshPortPath{proto.CloneOf(path)}
	for i, key := range database.LinkPathKeys(path.GetKey(), dbCase.ports) {
		if i == 0 {
			continue
		}
		other := proto.CloneOf(path)
		other.Key, other.Port = key, dbCase.ports[i]
		a.d.PortPaths = append(a.d.PortPaths, other)
		b.d.PortPaths = append(b.d.PortPaths, proto.CloneOf(other))
	}

	// Dockwell's standard firewall, as on any server, under the mesh's.
	for _, n := range []dockerNode{a, b} {
		manager := &Manager{Docker: docker.New(n.socket)}
		networks, err := manager.localNetworks(t.Context())
		if err != nil {
			cur.Fatal(err)
		}
		var bridges []string
		for _, nw := range networks {
			bridges = append(bridges, nw.bridge)
		}
		base, err := (nftables.Table{DenyRest: true, DockerInterfaces: bridges}).Script()
		if err != nil {
			cur.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(base)
		if out, err := cmd.CombinedOutput(); err != nil {
			cur.Fatalf("load Dockwell's standard firewall: %v %s", err, out)
		}
	}
	in(a, "sysctl", "-qw", "net.ipv4.conf.all.rp_filter=0", "net.ipv4.conf.default.rp_filter=0")
	exe, err := os.Executable()
	if err != nil {
		cur.Fatal(err)
	}
	agentA := startPortAgent(t, "a", []string{"nsenter", "-t", a.pid, "-n", "--"}, exe, portAgentCase{Desired: a.d, Socket: a.socket, Dir: a.dir, Whole: true, EventHold: 1500 * time.Millisecond})
	agentB := startPortAgent(t, "b", []string{"nsenter", "-t", b.pid, "-n", "--"}, exe, portAgentCase{Desired: b.d, Socket: b.socket, Dir: b.dir, Whole: true})
	said := agentA.ask(cur, "dns "+na)
	resolvers, _, _ := strings.Cut(strings.TrimPrefix(said, "dns "), " ")
	if !strings.HasPrefix(said, "dns ") || resolvers == "" {
		cur.Fatalf("the agent on A gives the app's network no resolver: %q", said)
	}
	var dns []string
	for _, r := range strings.Split(resolvers, ",") {
		dns = append(dns, "--dns", r)
	}

	// The database on B, at the address its spec pins, as the container driver
	// makes it, with its data in a volume that outlives its container.
	labels := func(env, service string) []string {
		return []string{
			"-l", docker.LabelProject + "=" + docker.Project(env), "-l", docker.LabelService + "=" + service, "-l", docker.LabelNumber + "=1",
		}
	}
	startDatabase := func(service, addr, volume string) string {
		cur.Helper()
		args := append([]string{
			"run", "-d", "--restart=always", "--name", docker.ContainerName(docker.Project(dbEnv), service),
			"--network", nb, "--ip", addr, "-v", volume + ":" + dbCase.data,
		},
			labels(dbEnv, service)...)
		for _, env := range dbCase.env {
			args = append(args, "-e", env)
		}
		return on(b, append(args, image)...)
	}
	sharedDB := startDatabase("shared-db", dbAddr, "shared-db-data")
	var otherDB string
	if lifecycle {
		otherDB = startDatabase("other-db", otherAddr, "other-db-data")
	}
	users := &database.UserDriver{Client: docker.New(b.socket), Dir: t.TempDir(), Wait: 2 * time.Minute, Every: time.Second}
	step := resource.Step{Ref: resource.Ref{Kind: database.UserKind, Scope: dbEnv, Name: "blog"}, Action: resource.ActionCreate}
	if err := users.Apply(resource.WithValues(t.Context(), map[string]string{"PASSWORD": password}), step,
		&resourcev1.DatabaseUser{Service: "shared-db", Password: "BLOG_DATABASE_PASSWORD"}); err != nil {
		cur.Fatalf("B's agent making the app's user: %v", err)
	}

	// The app's reader and a container beside it that doesn't read the link, each
	// with psql, on A's bridge for the app's environment.
	app := func(service string) string {
		cur.Helper()
		args := append([]string{
			"run", "-d", "--name", docker.ContainerName(docker.Project(appEnv), service),
			"--network", na, "--entrypoint", "sleep",
		}, append(dns, labels(appEnv, service)...)...)
		return on(a, append(args, image, "infinity")...)
	}
	reader, worker := app("blog"), app("worker")
	client := func(container string, args []string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "docker", append([]string{"--host=unix://" + a.socket, "exec", container}, args...)...)
		out, err := cmd.CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	signIn := func(container, host string) (string, error) {
		return client(container, dbCase.signIn(host, password))
	}
	signsIn := func(container, host string, within time.Duration) {
		cur.Helper()
		var said string
		for until := time.Now().Add(within); ; {
			got, err := signIn(container, host)
			if err == nil && got == "blog" {
				return
			}
			said = got
			if time.Now().After(until) {
				cur.Fatalf("%s can't sign in at %s: %s", container[:12], host, said)
			}
			time.Sleep(time.Second)
		}
	}
	refused := func(container, host string) {
		cur.Helper()
		if got, err := signIn(container, host); err == nil {
			cur.Fatalf("%s signed in at %s: %s", container[:12], host, got)
		}
	}
	state := func(agent *portAgent, want func(*agentv1.MeshPortPathState) bool, within time.Duration) *agentv1.MeshPortPathState {
		cur.Helper()
		var last []*agentv1.MeshPortPathState
		for until := time.Now().Add(within); ; {
			last = agent.states(cur)
			for _, s := range last {
				if s.GetKey() == path.GetKey() && want(s) {
					return s
				}
			}
			if time.Now().After(until) {
				cur.Fatalf("no state came as asked: %v", last)
			}
			time.Sleep(time.Second)
		}
	}
	running := func(container string) {
		cur.Helper()
		if got := on(b, "inspect", "-f", "{{.State.Running}}", container); got != "true" {
			cur.Fatalf("%s isn't running: %s", container[:12], got)
		}
	}
	addressOf := func(container string) string {
		cur.Helper()
		return on(b, "inspect", "-f", "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", container)
	}

	phase("a reader signs in by the private name", func(t *testing.T) {
		signsIn(reader, name, 2*time.Minute)
	})
	phase("a non-reader neither finds nor reaches it", func(t *testing.T) {
		got, err := signIn(worker, name)
		if err == nil || lifecycle && !strings.Contains(got, "could not translate host name") {
			t.Fatalf("the private name answered a non-reader: %v %s", err, got)
		}
		refused(worker, dbAddr)
		if lifecycle {
			refused(reader, otherAddr)
		}
	})
	if dbCase.native != nil {
		phase("the native port reaches only the reader", func(t *testing.T) {
			if out, err := client(reader, dbCase.native(name, password)); err != nil || out != "blog" {
				t.Fatalf("reader can't sign in over the native port: %v %s", err, out)
			}
			if out, err := client(worker, dbCase.native(dbAddr, password)); err == nil {
				t.Fatalf("non-reader signed in over the native port: %s", out)
			}
		})
	}
	if !lifecycle {
		phase("the check reaches each port from the reader", func(t *testing.T) {
			keys := database.LinkPathKeys(path.GetKey(), dbCase.ports)
			if got := agentA.ask(t, "reach "+reader+" "+strings.Join(keys, " ")+" 30s"); got != "reach <nil>" {
				t.Fatalf("reader check: %s", got)
			}
			states := agentA.states(t)
			for _, key := range keys {
				if !slices.ContainsFunc(states, func(s *agentv1.MeshPortPathState) bool {
					return s.GetKey() == key && s.GetOk() && s.GetReaders() == 1
				}) {
					t.Fatalf("no successful reader-side check for %s", key)
				}
			}
		})
		return
	}
	phase("the first connection of a new reader gets through", func(t *testing.T) {
		// With its path held, a new replica of the reader whose first act is to
		// sign in, as an app that connects at start does. The agent on A holds
		// each reader's event 1.5 s between taking it and loading its set, so the
		// lookup comes in between: it waits until the set is loaded, and is never
		// told the name doesn't exist (the CI failure on 49f1762b2) (ADR 0134).
		args := append([]string{
			"run", "--rm", "--name", docker.InstanceName(docker.Project(appEnv), "blog", 2), "--network", na,
		}, append(dns, labels(appEnv, "blog")...)...)
		args = append(args, "--entrypoint", "psql", image,
			"postgresql://blog:"+password+"@"+name+":5432/blog?connect_timeout=10", "-tAc", "select current_user")
		var out bytes.Buffer
		cmd := exec.CommandContext(t.Context(), "docker", append([]string{"--host=unix://" + a.socket}, args...)...)
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil || strings.TrimSpace(out.String()) != "blog" {
			t.Fatalf("the reader's first connection: %v: %s", err, out.String())
		}
	})
	phase("the check reports a round trip", func(t *testing.T) {
		s := state(agentA, func(s *agentv1.MeshPortPathState) bool { return s.GetOk() && s.GetRttMicros() > 0 }, 30*time.Second)
		if s.GetReaders() != 1 {
			t.Fatalf("A's check counts %d readers", s.GetReaders())
		}
		state(agentB, func(s *agentv1.MeshPortPathState) bool { return s.GetOk() && s.GetBound() }, 30*time.Second)
	})
	phase("two databases on one bridge after Docker restarts", func(t *testing.T) {
		pidFile := filepath.Join(filepath.Dir(b.socket), "dockerd.pid")
		pid, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		d("exec", b.id, "kill", "-TERM", string(bytes.TrimSpace(pid)))
		for until := time.Now().Add(60 * time.Second); ; {
			if _, err := os.Stat(pidFile); os.IsNotExist(err) {
				break
			}
			if time.Now().After(until) {
				t.Fatal("B's Docker did not stop")
			}
			time.Sleep(100 * time.Millisecond)
		}
		daemon(b)
		for until := time.Now().Add(90 * time.Second); ; {
			if on(b, "inspect", "-f", "{{.State.Running}}", sharedDB) == "true" && on(b, "inspect", "-f", "{{.State.Running}}", otherDB) == "true" {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the databases didn't start again with Docker")
			}
			time.Sleep(time.Second)
		}
		if got := addressOf(sharedDB); got != dbAddr {
			t.Fatalf("shared-db came back at %s, not %s", got, dbAddr)
		}
		if got := addressOf(otherDB); got != otherAddr {
			t.Fatalf("other-db came back at %s, not %s", got, otherAddr)
		}
		// Only shared-db has blog's user: a sign-in proves the path leads there.
		signsIn(reader, name, 2*time.Minute)
		refused(reader, otherAddr)
		running(sharedDB)
		running(otherDB)
	})
	phase("an address taken from the database is reported and nothing is stopped", func(t *testing.T) {
		on(b, "stop", sharedDB)
		args := append([]string{"run", "-d", "--name", "squatter", "--network", nb, "--ip", dbAddr, "-e", "POSTGRES_PASSWORD=the-administrators"},
			labels(dbEnv, "squatter")...)
		squatter := on(b, append(args, image)...)
		s := state(agentB, func(s *agentv1.MeshPortPathState) bool {
			return s.GetProblem() == agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_ADDRESS_TAKEN
		}, time.Minute)
		if s.GetOk() || s.GetBound() {
			t.Fatalf("B's check says the path holds the database: %v", s)
		}
		refused(reader, name)
		running(squatter)
		running(otherDB)
		on(b, "rm", "-f", squatter)
		on(b, "start", sharedDB)
		signsIn(reader, name, 2*time.Minute)
	})
	phase("the database made again keeps its address and the app reconnects", func(t *testing.T) {
		on(b, "rm", "-f", sharedDB)
		sharedDB = startDatabase("shared-db", dbAddr, "shared-db-data")
		if got := addressOf(sharedDB); got != dbAddr {
			t.Fatalf("shared-db made again at %s, not %s", got, dbAddr)
		}
		signsIn(reader, name, 2*time.Minute)
		state(agentB, func(s *agentv1.MeshPortPathState) bool { return s.GetOk() && s.GetBound() }, time.Minute)
	})
	if t.Failed() {
		for _, n := range []dockerNode{a, b} {
			out, _ := exec.Command("nsenter", "-t", n.pid, "-n", "--", "nft", "list", "ruleset").CombinedOutput()
			t.Logf("rules on %s:\n%s", n.id[:12], out)
		}
		raw, _ := json.Marshal(map[string]string{"reader": reader, "worker": worker})
		t.Logf("containers: %s", raw)
	}
}

// nthAddr is the nth address in prefix.
func nthAddr(prefix netip.Prefix, n int) string {
	a := prefix.Masked().Addr()
	for range n {
		a = a.Next()
	}
	return a.String()
}
