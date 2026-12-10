// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/control/fleetingress"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// TestLinksThroughMovesAndPromotionOnRealDocker is ADR 0134's slice 4 end to end
// on two servers, each a Docker of its own, joined by the agents' WireGuard: a
// PostgreSQL 17 in the data environment, read by blog from another environment,
// through every change that moves an end, each step's policies as the control
// plane derives them, the database's end first:
//
//   - blog moves to another environment while it reads, and its new replica signs
//     in by the same private name and reads what it wrote before;
//   - the database moves to blog's server, with its volume: the reader there
//     reaches it on the link network, the reader on the other server through a
//     new port path, both by the same name;
//   - a streaming replica on the other server is promoted: the readers follow it
//     the other way round, and read what was written before;
//   - fleet ingress passes over blog's replica whose path to the database fails,
//     from its agent's own check, and lists it again once its check passes.
//
// Each step's subtest is named in CI's Docker job, which greps its PASS line.
func TestLinksThroughMovesAndPromotionOnRealDocker(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") != "1" {
		t.Skip("set DOCKWELL_TEST_REAL_MESH=1 to run in Docker with NET_ADMIN")
	}
	const image = "postgres:17-alpine"
	const admin, password, replication = "the-administrators", "a-password-for-blog", "a-password-for-replication"
	// The helpers fail the step that runs them, never the test around it, which
	// can't fail from a step's goroutine.
	cur := t
	step := func(name string, f func(t *testing.T)) bool {
		return t.Run(name, func(st *testing.T) {
			cur = st
			defer func() { cur = t }()
			f(st)
		})
	}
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
	wan := d("network", "create", "--subnet", "198.51.102.0/24", "dockwell-link-moves-test")
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", wan).Run() })
	node := func(ip string) dockerNode {
		cur.Helper()
		top := t.TempDir()
		c := d("run", "-d", "--network", wan, "--ip", ip, "--privileged", "--cgroupns=private", "--pid=host",
			"--sysctl", "net.ipv4.ip_forward=1", "--entrypoint", "", "-v", top+":/dw", "-v", top+":"+top,
			dockerFixtureImage, "sleep", "infinity")
		t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", c).Run() })
		return dockerNode{id: c, pid: d("inspect", "-f", "{{.State.Pid}}", c), dir: filepath.Join(top, "agent"), socket: filepath.Join(top, "docker.sock")}
	}
	a, b := node("198.51.102.10"), node("198.51.102.11")
	in := func(n dockerNode, args ...string) string {
		cur.Helper()
		return run("nsenter", append([]string{"-t", n.pid, "-n", "--"}, args...)...)
	}
	for _, n := range []dockerNode{a, b} {
		d("exec", n.id, "sh", "-ec", "ln -sf \"$(command -v iptables-nft)\" /usr/local/bin/iptables")
		d("exec", "-d", n.id, "sh", "-ec",
			`exec /usr/local/bin/dind dockerd --host=unix:///dw/docker.sock --pidfile=/dw/dockerd.pid --storage-driver=vfs --data-root "$1" >>/dw/dockerd.log 2>&1`,
			"sh", filepath.Join(filepath.Dir(n.socket), "docker-data"))
		client := docker.New(n.socket)
		for until := time.Now().Add(60 * time.Second); client.Ping(t.Context()) != nil; time.Sleep(100 * time.Millisecond) {
			if time.Now().After(until) {
				logs, _ := os.ReadFile(filepath.Join(filepath.Dir(n.socket), "dockerd.log"))
				t.Fatalf("nested Docker did not start:\n%s", logs)
			}
		}
	}
	on := func(n dockerNode, args ...string) string {
		cur.Helper()
		return d(append([]string{"--host=unix://" + n.socket}, args...)...)
	}
	saved := filepath.Join(t.TempDir(), "postgres.tar")
	d("save", "-o", saved, image)
	for _, n := range []dockerNode{a, b} {
		on(n, "load", "-i", saved)
	}

	// Three environments: blog's first, the one it moves to, and the database's.
	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 3)
	appX, appY, data := env[0], env[1], env[2]
	hostRange, pool, _ := fleet.Ranges(fleet.DefaultOverlay, fleet.DefaultPool)
	var keys [2]wgtypes.Key
	for i, n := range []*dockerNode{&a, &b} {
		local, block := fleet.Server(hostRange, pool, uint32(i+1))
		m := Manager{Dir: n.dir}
		if err := m.loadKey(); err != nil {
			t.Fatal(err)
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
	xa, pxa := network(a, appX)
	ya, pya := network(a, appY)
	da, pda := network(a, data)
	yb, pyb := network(b, appY)
	dbn, pdb := network(b, data)
	// The link network on each server, where the database answers to its private
	// name for a reader beside it in another environment (ADR 0134), as Dockwell
	// makes it once one runs there. Made before the firewall loads, as the agent's
	// firewall takes in each network Docker has.
	linkNet := docker.Project(appY) + "_db-link"
	for _, n := range []dockerNode{a, b} {
		on(n, "network", "create", "--internal", linkNet)
	}
	a.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "b", PublicKey: keys[1][:], Address: b.d.GetAddress(), ContainerBlock: b.d.GetContainerBlock(),
		Endpoint: "198.51.102.11:51820", OuterAddress: "198.51.102.11", KeepAlive: true, Networks: []*agentv1.MeshNetwork{pyb, pdb},
	}}
	b.d.Peers = []*agentv1.MeshPeer{{
		ServerId: "a", PublicKey: keys[0][:], Address: a.d.GetAddress(), ContainerBlock: a.d.GetContainerBlock(),
		Endpoint: "198.51.102.10:51820", OuterAddress: "198.51.102.10", KeepAlive: true, Networks: []*agentv1.MeshNetwork{pxa, pya, pda},
	}}
	name := fleet.LinkedDNSName("shared-db", "production", "data")
	addrOf := func(p *agentv1.MeshNetwork, n int) string { return nthAddr(netip.MustParsePrefix(p.GetSubnet()), n) }
	dbB, dbA, replicaB := addrOf(pdb, 10), addrOf(pda, 10), addrOf(pdb, 12)
	// pathFrom is the link's port path from blog's server and environment to the
	// database at address on its server, as the control plane derives it.
	pathFrom := func(appServer string, app *agentv1.MeshNetwork, dbServer, address string) *agentv1.MeshPortPath {
		return &agentv1.MeshPortPath{
			Key: app.GetScope() + "/db", AppServer: appServer, AppSubnet: app.GetSubnet(), AppScope: app.GetScope(), Readers: []string{"blog"},
			DatabaseServer: dbServer, DatabaseAddress: address, Port: 5432, DatabaseScope: data, DatabaseService: "shared-db", PrivateName: name,
		}
	}
	first := pathFrom("a", pxa, "b", dbB)
	a.d.PortPaths, b.d.PortPaths = []*agentv1.MeshPortPath{first}, []*agentv1.MeshPortPath{proto.CloneOf(first)}

	for _, n := range []dockerNode{a, b} {
		manager := &Manager{Docker: docker.New(n.socket)}
		networks, err := manager.localNetworks(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		var bridges []string
		for _, nw := range networks {
			bridges = append(bridges, nw.bridge)
		}
		base, err := (nftables.Table{DenyRest: true, DockerInterfaces: bridges}).Script()
		if err != nil {
			t.Fatal(err)
		}
		cmd := exec.CommandContext(t.Context(), "nsenter", "-t", n.pid, "-n", "--", "nft", "-f", "-")
		cmd.Stdin = strings.NewReader(base)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("load Dockwell's standard firewall: %v %s", err, out)
		}
		in(n, "sysctl", "-qw", "net.ipv4.conf.all.rp_filter=0", "net.ipv4.conf.default.rp_filter=0")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	agentA := startPortAgent(t, "a", []string{"nsenter", "-t", a.pid, "-n", "--"}, exe, portAgentCase{Desired: a.d, Socket: a.socket, Dir: a.dir, Whole: true})
	agentB := startPortAgent(t, "b", []string{"nsenter", "-t", b.pid, "-n", "--"}, exe, portAgentCase{Desired: b.d, Socket: b.socket, Dir: b.dir, Whole: true})
	agents := map[string]*portAgent{"a": agentA, "b": agentB}
	nodes := map[string]*dockerNode{"a": &a, "b": &b}
	// give hands a server its next policy, with these paths, as the control plane
	// sends one.
	give := func(server string, paths ...*agentv1.MeshPortPath) {
		cur.Helper()
		n := nodes[server]
		next := proto.CloneOf(n.d)
		next.Generation++
		next.PortPaths = nil
		for _, p := range paths {
			next.PortPaths = append(next.PortPaths, proto.CloneOf(p))
		}
		raw, err := protojson.Marshal(next)
		if err != nil {
			cur.Fatal(err)
		}
		if got := agents[server].ask(cur, "apply "+string(raw)); got != "applied <nil>" {
			cur.Fatalf("%s's agent applying its policy: %s", server, got)
		}
		n.d = next
	}
	resolvers := func(agent *portAgent, network string) []string {
		cur.Helper()
		said := agent.ask(cur, "dns "+network)
		list, _, _ := strings.Cut(strings.TrimPrefix(said, "dns "), " ")
		if !strings.HasPrefix(said, "dns ") || list == "" {
			cur.Fatalf("the agent gives %s no resolver: %q", network, said)
		}
		var out []string
		for _, r := range strings.Split(list, ",") {
			out = append(out, "--dns", r)
		}
		return out
	}
	labels := func(scope, service string, number int) []string {
		return []string{
			"-l", docker.LabelProject + "=" + docker.Project(scope), "-l", docker.LabelService + "=" + service,
			"-l", docker.LabelNumber + "=" + string(rune('0'+number)),
		}
	}
	// reader is blog's replica on a server, in an environment, with psql, as its
	// server's agent gives it a resolver.
	reader := func(server, scope, network string, number int) string {
		cur.Helper()
		args := append([]string{
			"run", "-d", "--name", docker.InstanceName(docker.Project(scope), "blog", number), "--network", network, "--entrypoint", "sleep",
		}, append(resolvers(agents[server], network), labels(scope, "blog", number)...)...)
		return on(*nodes[server], append(args, image, "86400")...)
	}
	// sql is what a query prints, quietly: since psql 15 a string of several
	// statements prints each one's result, and its notices go to stderr, which
	// only an error returns.
	sql := func(server, container, host, query string) (string, error) {
		ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
		defer cancel()
		var out, errs bytes.Buffer
		cmd := exec.CommandContext(ctx, "docker", "--host=unix://"+nodes[server].socket, "exec", container,
			"psql", "postgresql://blog:"+password+"@"+host+":5432/blog?connect_timeout=3", "-qtAc", query)
		cmd.Stdout, cmd.Stderr = &out, &errs
		if err := cmd.Run(); err != nil {
			return strings.TrimSpace(out.String() + errs.String()), err
		}
		return strings.TrimSpace(out.String()), nil
	}
	// reads has a reader sign in by host and see want, within.
	reads := func(server, container, host, query, want string, within time.Duration) {
		cur.Helper()
		var said string
		for until := time.Now().Add(within); ; time.Sleep(time.Second) {
			got, err := sql(server, container, host, query)
			if err == nil && got == want {
				return
			}
			said = got
			if time.Now().After(until) {
				cur.Fatalf("%s on %s reading %q at %s: %s", container[:12], server, query, host, said)
			}
		}
	}
	refused := func(server, container, host string) {
		cur.Helper()
		if got, err := sql(server, container, host, "select 1"); err == nil {
			cur.Fatalf("%s on %s signed in at %s: %s", container[:12], server, host, got)
		}
	}
	startDatabase := func(server, network, address, volume string, number int) string {
		cur.Helper()
		args := append([]string{
			"run", "-d", "--restart=always", "--name", docker.InstanceName(docker.Project(data), "shared-db", number),
			"--network", network, "--ip", address, "-v", volume + ":/var/lib/postgresql/data", "-e", "POSTGRES_PASSWORD=" + admin,
		}, labels(data, "shared-db", number)...)
		c := on(*nodes[server], append(args, image)...)
		// Over TCP: the image's first start runs a server on its socket alone.
		for until := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
			if _, err := exec.CommandContext(t.Context(), "docker", "--host=unix://"+nodes[server].socket, "exec", "-e", "PGPASSWORD="+admin, c,
				"psql", "-h", "127.0.0.1", "-U", "postgres", "-tAc", "select 1").CombinedOutput(); err == nil {
				return c
			}
			if time.Now().After(until) {
				logLinkDatabase(cur, *nodes[server], c)
				cur.Fatalf("shared-db didn't start on %s", server)
			}
		}
	}
	admins := func(server, container, query string) string {
		cur.Helper()
		return on(*nodes[server], "exec", "-e", "PGPASSWORD="+admin, container, "psql", "-h", "127.0.0.1", "-U", "postgres", "-qtAc", query)
	}
	// joinLink has the database answer to its private name on a server's link
	// network, and blog's replicas there join it (ADR 0134).
	joinLink := func(server, database string, readers ...string) {
		cur.Helper()
		n := *nodes[server]
		on(n, "network", "connect", "--alias", name, linkNet, database)
		for _, r := range readers {
			on(n, "network", "connect", linkNet, r)
		}
	}
	ipOn := func(server, container, network string) string {
		cur.Helper()
		return on(*nodes[server], "inspect", "-f", "{{(index .NetworkSettings.Networks \""+network+"\").IPAddress}}", container)
	}

	// The database on B, blog's user made by B's agent as it makes any, and blog
	// in the first environment on A.
	sharedDB := startDatabase("b", dbn, dbB, "shared-db-data", 1)
	users := &database.UserDriver{Client: docker.New(b.socket), Dir: t.TempDir(), Wait: 2 * time.Minute, Every: time.Second}
	if err := users.Apply(resource.WithValues(t.Context(), map[string]string{"PASSWORD": password}),
		resource.Step{Ref: resource.Ref{Kind: database.UserKind, Scope: data, Name: "blog"}, Action: resource.ActionCreate},
		&resourcev1.DatabaseUser{Service: "shared-db", Password: "BLOG_DATABASE_PASSWORD"}); err != nil {
		logLinkDatabase(t, b, sharedDB)
		t.Fatalf("B's agent making blog's user: %v", err)
	}
	oldReader := reader("a", appX, xa, 1)
	reads("a", oldReader, name, "create table if not exists proof (n int primary key); insert into proof values (1) on conflict do nothing; select count(*) from proof", "1", 2*time.Minute)

	var movedReader, otherReader string
	if !step("an_app_moved_to_another_environment_keeps_reading", func(t *testing.T) {
		// The move's plan: the link takes blog's new environment, and its path
		// opens from there, at the database's end first, while the old one stays
		// until the old replica goes.
		moved := pathFrom("a", pya, "b", dbB)
		give("b", first, moved)
		give("a", first, moved)
		movedReader = reader("a", appY, ya, 1)
		reads("a", movedReader, name, "insert into proof values (2) on conflict do nothing; select count(*) from proof", "2", time.Minute)
		on(a, "rm", "-f", oldReader)
		give("b", moved)
		give("a", moved)
		// A container left in the old environment, as blog by its labels, neither
		// finds nor reaches the database.
		left := reader("a", appX, xa, 2)
		refused("a", left, name)
		refused("a", left, dbB)
		on(a, "rm", "-f", left)
		// The new replica still reads.
		reads("a", movedReader, name, "select count(*) from proof", "2", 10*time.Second)
	}) {
		return
	}

	var dbOnA string
	if !step("a_moved_database_keeps_its_readers", func(t *testing.T) {
		// A second replica of blog, beside the database on B, on the link network.
		otherReader = reader("b", appY, yb, 2)
		joinLink("b", sharedDB, otherReader)
		reads("b", otherReader, name, "select count(*) from proof", "2", time.Minute)
		// The move (ADR 0124): the database stops, its volume goes to A, and it
		// starts there at its new pinned address.
		on(b, "stop", sharedDB)
		save := exec.CommandContext(t.Context(), "docker", "--host=unix://"+b.socket, "run", "--rm", "-v", "shared-db-data:/from",
			"--entrypoint", "tar", image, "-C", "/from", "-cf", "-", ".")
		load := exec.CommandContext(t.Context(), "docker", "--host=unix://"+a.socket, "run", "--rm", "-i", "-v", "shared-db-data:/to",
			"--entrypoint", "tar", image, "-C", "/to", "-xf", "-")
		pipe, err := save.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var saveErr, loadErr bytes.Buffer
		save.Stderr, load.Stdin, load.Stderr = &saveErr, pipe, &loadErr
		if err := save.Start(); err != nil {
			t.Fatal(err)
		}
		if err := load.Run(); err != nil {
			t.Fatalf("copying the volume to A: %v %s", err, loadErr.String())
		}
		if err := save.Wait(); err != nil {
			t.Fatalf("reading the volume on B: %v %s", err, saveErr.String())
		}
		on(b, "rm", sharedDB)
		on(b, "network", "disconnect", linkNet, otherReader)
		dbOnA = startDatabase("a", da, dbA, "shared-db-data", 1)
		// The readers' ends: beside it on A, the link network; from B, a port path
		// to its new address, at the database's end first.
		joinLink("a", dbOnA, movedReader)
		fromB := pathFrom("b", pyb, "a", dbA)
		give("a", fromB)
		give("b", fromB)
		// Both read by the name their values hold, which didn't change.
		reads("a", movedReader, name, "insert into proof values (3) on conflict do nothing; select count(*) from proof", "3", time.Minute)
		reads("b", otherReader, name, "select count(*) from proof", "3", 2*time.Minute)
		// The path from A to its old address is gone.
		refused("a", movedReader, dbB)
	}) {
		return
	}

	var promoted string
	if !step("a_promoted_replica_keeps_its_readers_in_another_environment", func(t *testing.T) {
		// A streaming replica on B, in the database's environment, which the
		// environment's own network carries between the servers (ADR 0119).
		admins("a", dbOnA, "create role replicator with replication login password '"+replication+"'")
		on(a, "exec", dbOnA, "sh", "-ec", `echo "host replication replicator all scram-sha-256" >> "$PGDATA/pg_hba.conf"`)
		admins("a", dbOnA, "select pg_reload_conf()")
		args := append([]string{
			"run", "-d", "--name", docker.InstanceName(docker.Project(data), "shared-db", 2), "--network", dbn, "--ip", replicaB,
			"--user", "postgres", "-v", "replica-data:/var/lib/postgresql/data", "--entrypoint", "sh",
		}, labels(data, "shared-db", 2)...)
		promoted = on(b, append(args, image, "-ec",
			`until pg_basebackup -d "host=`+dbA+` user=replicator password=`+replication+` connect_timeout=3" -D "$PGDATA" -R -X stream -c fast; do rm -rf "$PGDATA"/* ; sleep 1; done
chmod 700 "$PGDATA"
exec postgres`)...)
		for until := time.Now().Add(2 * time.Minute); ; time.Sleep(time.Second) {
			if got, err := exec.CommandContext(t.Context(), "docker", "--host=unix://"+b.socket, "exec", "-u", "postgres", promoted,
				"psql", "-qtAc", "select count(*) from proof", "blog").Output(); err == nil && strings.TrimSpace(string(got)) == "3" {
				break
			}
			if time.Now().After(until) {
				logLinkDatabase(t, b, promoted)
				t.Fatal("the replica on B didn't stream the primary's rows")
			}
		}
		reads("a", movedReader, name, "insert into proof values (4) on conflict do nothing; select count(*) from proof", "4", 10*time.Second)
		for until := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			got, err := exec.CommandContext(t.Context(), "docker", "--host=unix://"+b.socket, "exec", "-u", "postgres", promoted,
				"psql", "-qtAc", "select count(*) from proof", "blog").Output()
			if err == nil && strings.TrimSpace(string(got)) == "4" {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("the replica didn't catch up: %v %s", err, got)
			}
		}
		// The promotion: the old primary is fenced, the replica takes writes, and
		// the database's address, pinned on its new bridge, is the replica's.
		on(a, "stop", dbOnA)
		if got := on(b, "exec", "-u", "postgres", promoted, "psql", "-qtAc", "select pg_promote()"); got != "t" {
			t.Fatalf("promoting the replica: %s", got)
		}
		// The readers follow it the other way round: beside it on B, the link
		// network; from A, a port path, at the database's end first.
		on(a, "network", "disconnect", linkNet, movedReader)
		joinLink("b", promoted, otherReader)
		fromA := pathFrom("a", pya, "b", replicaB)
		give("b", fromA)
		give("a", fromA)
		reads("b", otherReader, name, "insert into proof values (5) on conflict do nothing; select count(*) from proof", "5", time.Minute)
		reads("a", movedReader, name, "select count(*) from proof", "5", 2*time.Minute)
		refused("a", movedReader, dbA)
	}) {
		return
	}

	step("ingress_passes_over_a_replica_whose_link_fails_and_back", func(t *testing.T) {
		// blog serves on both servers, each ingress for it: A's replica reaches
		// the database through its path, B's beside it.
		key := appY + "/db"
		route := fleetingress.Route{ID: "rte_blog", Environment: appY, Name: "www", Service: "blog", Port: 5432, Ingress: []string{"a", "b"}, Replicas: []string{"a", "b"}}
		replicaA := fleetingress.Replica{Server: "a", Environment: appY, Service: "blog"}
		addresses := map[fleetingress.Replica][]fleetingress.Address{
			replicaA: {{Address: ipOn("a", movedReader, ya), Container: movedReader}},
			{Server: "b", Environment: appY, Service: "blog"}: {{Address: ipOn("b", otherReader, yb), Container: otherReader}},
		}
		var failing []fleetingress.LinkFailure
		now := time.Now()
		keeper := &fleetingress.Keeper{
			Routes: func(context.Context) ([]fleetingress.Route, error) { return []fleetingress.Route{route}, nil },
			Mesh: twoServerMesh{members: map[string]fleetingress.Member{
				"a": {Address: meshAddr(a.d), Running: true},
				"b": {Address: meshAddr(b.d), Running: true},
			}},
			Health: fixedHealth(addresses),
			Links:  func() []fleetingress.LinkFailure { return failing },
			Now:    func() time.Time { return now },
		}
		// failures are A's agent's own check of its path, as the control plane reads
		// it: the database's end says first why it admits nothing (linkPortReach).
		failures := func() []fleetingress.LinkFailure {
			t.Helper()
			stateOf := func(agent *portAgent) *agentv1.MeshPortPathState {
				for _, s := range agent.states(t) {
					if s.GetKey() == key {
						return s
					}
				}
				return nil
			}
			st := stateOf(agentA)
			if bound := stateOf(agentB); !bound.GetOk() && bound.GetProblem() != agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED {
				st = bound
			}
			if st.GetProblem() == agentv1.MeshPortPathProblem_MESH_PORT_PATH_PROBLEM_UNSPECIFIED {
				return nil
			}
			return []fleetingress.LinkFailure{{
				Replica: replicaA, Link: "db", Database: "shared-db", DatabaseServer: "b",
				Problem: dockwellv1.LinkReachProblem(st.GetProblem()), Port: 5432, Since: time.Unix(st.GetSinceUnix(), 0),
			}}
		}
		// passedOver says what B's ingress list does with A's replica, and what
		// B's proxy would dial of the others from it.
		passedOver := func() bool {
			t.Helper()
			if err := keeper.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			plan, _ := keeper.Plan()
			call := plan.Calls["b"]
			if call == nil || len(call.GetRoutes()) != 1 {
				t.Fatalf("B's ingress list: %v", call)
			}
			r := call.GetRoutes()[0]
			fr := ingress.FleetRoute{Environment: r.GetEnvironment(), Name: r.GetName(), Service: r.GetService(), Port: r.GetPort()}
			draining := false
			for _, u := range r.GetUpstreams() {
				if u.GetServerId() == "a" {
					draining = u.GetDraining()
				}
				fr.Upstreams = append(fr.Upstreams, ingress.FleetUpstream{Server: u.GetServerId(), Address: u.GetAddress(), Draining: u.GetDraining()})
			}
			dialed := ingress.Remote(fr, "", nil, func(string) (bool, bool) { return true, true })
			if draining != (len(dialed) == 0) {
				t.Fatalf("B's list says A's replica drains %t, and its proxy dials %v", draining, dialed)
			}
			if local := plan.Calls["a"].GetRoutes()[0].GetLocalDraining(); local != draining {
				t.Fatalf("A's own list passes over its replica %t, B's %t", local, draining)
			}
			return draining
		}
		for until := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			if failing = failures(); len(failing) == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("A's check of its path before anything breaks: %v", failing)
			}
		}
		if passedOver() {
			t.Fatal("A's replica is passed over while its link answers")
		}
		// A's path to the database breaks: WireGuard between the two servers drops.
		in(a, "nft", "add", "table", "inet", "dwtest_cut")
		in(a, "nft", "add", "chain", "inet", "dwtest_cut", "out", "{ type filter hook output priority -300; policy accept; }")
		in(a, "nft", "add", "chain", "inet", "dwtest_cut", "in", "{ type filter hook input priority -300; policy accept; }")
		in(a, "nft", "add", "rule", "inet", "dwtest_cut", "out", "udp", "dport", "51820", "drop")
		in(a, "nft", "add", "rule", "inet", "dwtest_cut", "in", "udp", "sport", "51820", "drop")
		for until := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			if failing = failures(); len(failing) == 1 {
				break
			}
			if time.Now().After(until) {
				t.Fatal("A's check never said its path fails")
			}
		}
		refused("a", movedReader, name)
		t.Logf("A's check: %v since %s", failing[0].Problem, failing[0].Since)
		// Under the alert's two minutes, it's kept; from then, passed over.
		now = failing[0].Since.Add(fleetingress.LinkFailsAfter - time.Second)
		if passedOver() {
			t.Fatal("A's replica is passed over before its link failed for two minutes")
		}
		now = failing[0].Since.Add(fleetingress.LinkFailsAfter)
		if !passedOver() {
			t.Fatal("A's replica isn't passed over once its link failed for two minutes")
		}
		if h := keeper.LinkHolds()[replicaA]; !h.PassedOver || h.Database != "shared-db" {
			t.Fatalf("the keeper holds %v", keeper.LinkHolds())
		}
		// B's replica, beside the database, still reads.
		reads("b", otherReader, name, "select count(*) from proof", "5", 10*time.Second)
		// The path is back: A's check passes, and its replica is listed again.
		in(a, "nft", "delete", "table", "inet", "dwtest_cut")
		for until := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			if failing = failures(); len(failing) == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("A's check still fails once its path is back: %v", failing)
			}
		}
		if passedOver() {
			t.Fatal("A's replica stays passed over once its link answers")
		}
		reads("a", movedReader, name, "select count(*) from proof", "5", time.Minute)
	})
	if t.Failed() {
		for _, n := range []dockerNode{a, b} {
			out, _ := exec.Command("nsenter", "-t", n.pid, "-n", "--", "nft", "list", "ruleset").CombinedOutput()
			t.Logf("rules on %s:\n%s", n.id[:12], out)
		}
	}
}

// meshAddr is a server's own address on the private network.
func meshAddr(d *agentv1.MeshDesired) netip.Addr {
	return netip.MustParseAddr(strings.TrimSuffix(d.GetAddress(), "/32"))
}

// twoServerMesh is the private network as fleet ingress reads it, with its paths
// the agents keep from their own policies here.
type twoServerMesh struct {
	members map[string]fleetingress.Member
}

func (m twoServerMesh) Members() map[string]fleetingress.Member      { return m.members }
func (twoServerMesh) SetIngress(func(string) []*agentv1.MeshIngress) {}
func (twoServerMesh) Wake()                                          {}

// fixedHealth is each replica's containers that serve, by their address.
type fixedHealth map[fleetingress.Replica][]fleetingress.Address

func (h fixedHealth) Addresses(ref resource.Ref, server string) []fleetingress.Address {
	return h[fleetingress.Replica{Server: server, Environment: ref.Scope, Service: ref.Name}]
}

func (fixedHealth) Replica(resource.Ref, string) dockwellv1.HealthState {
	return dockwellv1.HealthState_HEALTH_STATE_HEALTHY
}
