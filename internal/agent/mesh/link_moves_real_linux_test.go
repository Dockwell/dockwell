// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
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
	"github.com/dockwell/dockwell/internal/control/linkpaths"
	meshcontrol "github.com/dockwell/dockwell/internal/control/mesh"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// TestLinksThroughMovesAndPromotionOnRealDocker is ADR 0134's slice 4 end to end
// on two servers, each a Docker of its own, joined by the agents' WireGuard: a
// PostgreSQL 17 in the data environment, read by blog from another environment,
// through every change that moves an end. Each step's policies are what the
// control plane derives (linkpaths.Paths) from where the link's ends run then,
// sent the database's end first; each database runs as the container driver
// makes it, at its pinned address; the replica is the agent's replica runtime's,
// promoted by it; and fleet ingress reads the agents' own checks through the
// control plane's reach and failure rules (meshcontrol.ReachOf, Failures):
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
	const image, registryImage = "postgres:17-alpine", "registry:2.8.3"
	const admin, password = "the-administrators", "a-password-for-blog"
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
			// A registry of B's own stands in for Docker Hub while the test makes the
			// replica's image, which ADR 0119 pins by digest.
			`exec /usr/local/bin/dind dockerd --host=unix:///dw/docker.sock --pidfile=/dw/dockerd.pid --storage-driver=vfs --registry-mirror=http://127.0.0.1:5000 --data-root "$1" >>/dw/dockerd.log 2>&1`,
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
	// The replica's image by its digest, as ADR 0119 pins it: a loaded image keeps
	// no registry digest, so B pushes PostgreSQL to a registry of its own, which
	// its Docker takes as Docker Hub's mirror, and pulls it back by digest.
	replicaImage := func() string {
		registry := filepath.Join(t.TempDir(), "registry.tar")
		d("save", "-o", registry, registryImage)
		on(b, "load", "-i", registry)
		reg := on(b, "run", "-d", "-p", "127.0.0.1:5000:5000", registryImage)
		defer on(b, "rm", "-f", reg)
		for until := time.Now().Add(30 * time.Second); exec.Command("docker", "exec", b.id, "wget", "-qO-", "http://127.0.0.1:5000/v2/").Run() != nil; time.Sleep(500 * time.Millisecond) {
			if time.Now().After(until) {
				t.Fatal("B's registry didn't start")
			}
		}
		mirrored := "127.0.0.1:5000/library/postgres:17-alpine"
		on(b, "tag", image, mirrored)
		pushed := on(b, "push", mirrored)
		_, digest, found := strings.Cut(pushed, "digest: ")
		digest, _, _ = strings.Cut(digest, " ")
		if !found || !strings.HasPrefix(digest, "sha256:") {
			t.Fatalf("pushing PostgreSQL to B's registry said %q", pushed)
		}
		on(b, "pull", "postgres@"+digest)
		return image + "@" + digest
	}()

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
	dbB, dbA := addrOf(pdb, 10), addrOf(pda, 10)
	// Each server's bridges, as its agent reports them to the control plane.
	bridges := map[string][]*agentv1.MeshNetwork{"a": {pxa, pya, pda}, "b": {pyb, pdb}}
	// linkFrom is blog's link to shared-db as the control plane reads it from the
	// store: blog in app's environment on appServers, the database on dbServer,
	// pinned at address.
	linkFrom := func(app *agentv1.MeshNetwork, appServers []string, dbServer, address string) linkpaths.Link {
		return linkpaths.Link{
			Key: app.GetScope() + "/db", Name: "db", AppEnvironment: app.GetScope(), Readers: []string{"blog"}, ReaderIDs: []string{"svc_blog"},
			AppServers: appServers, DatabaseEnvironment: data, DatabaseService: "shared-db", DatabaseID: "svc_shared_db",
			DatabaseServers: []string{dbServer}, Address: address, Port: 5432, PrivateName: name, Engine: resourcev1.LinkEngine_LINK_ENGINE_POSTGRESQL,
		}
	}
	first := linkFrom(pxa, []string{"a"}, "b", dbB)
	derived := linkpaths.Paths([]linkpaths.Link{first}, bridges)
	a.d.PortPaths, b.d.PortPaths = derived["a"], derived["b"]
	if len(a.d.GetPortPaths()) != 1 || len(b.d.GetPortPaths()) != 1 {
		t.Fatalf("the control plane derives %v for blog on A and shared-db on B", derived)
	}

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
	give := func(server string, paths []*agentv1.MeshPortPath) {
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
	// apply gives each server the paths the control plane derives for links as
	// they stand after a change, the database's end first, as it sends them
	// (ADR 0134).
	apply := func(links ...linkpaths.Link) {
		cur.Helper()
		paths := linkpaths.Paths(links, bridges)
		first := map[string]bool{}
		for i := range links {
			first[links[i].DatabaseServers[0]] = true
		}
		for _, server := range []string{"a", "b"} {
			if first[server] {
				give(server, paths[server])
			}
		}
		for _, server := range []string{"a", "b"} {
			if !first[server] {
				give(server, paths[server])
			}
		}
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
	// startDatabase runs shared-db on a server as the container driver makes it,
	// at its pinned address on its environment's bridge, its data in the volume
	// key names, and waits until it takes connections over TCP.
	startDatabase := func(server, network, address, volume string, env map[string]string) string {
		cur.Helper()
		n := *nodes[server]
		client := docker.New(n.socket)
		project := docker.Project(data)
		target := container.Target{Name: docker.ContainerName(project, "shared-db"), Project: project, Service: "shared-db", Scope: data, Scoped: true}
		spec := &resourcev1.Container{
			Image: image, Env: map[string]string{"POSTGRES_PASSWORD": admin}, PostgresPrimaryAddress: address,
			Mounts: []*resourcev1.Mount{{Source: &resourcev1.Mount_Volume{Volume: volume}, Target: "/var/lib/postgresql/data"}},
		}
		maps.Copy(spec.Env, env)
		runtime := &container.Docker{Client: client, MeshBridge: func(context.Context, string) (string, error) { return network, nil }}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{Name: target.VolumeName(spec.GetMounts()[0])}); err != nil {
			cur.Fatal(err)
		}
		if err := runtime.Run(ctx, target, spec, resource.Decision{Action: resource.ActionCreate}); err != nil {
			logLinkDatabase(cur, n, target.Name)
			cur.Fatalf("the container driver starting shared-db on %s: %v", server, err)
		}
		if got := on(n, "inspect", "-f", "{{(index .NetworkSettings.Networks \""+network+"\").IPAddress}}", target.Name); got != address {
			cur.Fatalf("shared-db runs on %s at %s, not its pinned %s", server, got, address)
		}
		// Over TCP: the image's first start runs a server on its socket alone.
		for until := time.Now().Add(90 * time.Second); ; time.Sleep(time.Second) {
			if _, err := exec.CommandContext(t.Context(), "docker", "--host=unix://"+n.socket, "exec", "-e", "PGPASSWORD="+admin, target.Name,
				"psql", "-h", "127.0.0.1", "-U", "postgres", "-qtAc", "select 1").CombinedOutput(); err == nil {
				return target.Name
			}
			if time.Now().After(until) {
				logLinkDatabase(cur, n, target.Name)
				cur.Fatalf("shared-db didn't start on %s", server)
			}
		}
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
	sharedDB := startDatabase("b", dbn, dbB, "data", nil)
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
		moved := linkFrom(pya, []string{"a"}, "b", dbB)
		apply(first, moved)
		movedReader = reader("a", appY, ya, 1)
		reads("a", movedReader, name, "insert into proof values (2) on conflict do nothing; select count(*) from proof", "2", time.Minute)
		// Across the switch, the old replica reads what the new one wrote.
		reads("a", oldReader, name, "select count(*) from proof", "2", 10*time.Second)
		on(a, "rm", "-f", oldReader)
		apply(moved)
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
		apply(linkFrom(pya, []string{"a", "b"}, "b", dbB))
		joinLink("b", sharedDB, otherReader)
		reads("b", otherReader, name, "select count(*) from proof", "2", time.Minute)
		// The move (ADR 0124): the database stops, its volume goes to A, and the
		// container driver starts it there at its new pinned address. The volume's
		// copy is a tar here; the agents' own transfer is TestMeshIsolationAndNAT's
		// FleetVolumeMoves.
		on(b, "stop", sharedDB)
		volume := docker.ScopedName(docker.Project(data), "data")
		save := exec.CommandContext(t.Context(), "docker", "--host=unix://"+b.socket, "run", "--rm", "-v", volume+":/from",
			"--entrypoint", "tar", image, "-C", "/from", "-cf", "-", ".")
		load := exec.CommandContext(t.Context(), "docker", "--host=unix://"+a.socket, "run", "--rm", "-i", "-v", volume+":/to",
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
		dbOnA = startDatabase("a", da, dbA, "data", nil)
		// The readers' ends: beside it on A, the link network; from B, a port path
		// to its new address, at the database's end first.
		joinLink("a", dbOnA, movedReader)
		apply(linkFrom(pya, []string{"a", "b"}, "a", dbA))
		// Both read by the name their values hold, which didn't change.
		reads("a", movedReader, name, "insert into proof values (3) on conflict do nothing; select count(*) from proof", "3", time.Minute)
		reads("b", otherReader, name, "select count(*) from proof", "3", 2*time.Minute)
		// The path from A to its old address is gone.
		refused("a", movedReader, dbB)
	}) {
		return
	}

	var promoted string
	var promotedLink linkpaths.Link
	if !step("a_promoted_replica_keeps_its_readers_in_another_environment", func(t *testing.T) {
		// A streaming replica on B, in the database's environment, which the
		// environment's own network carries between the servers, made and promoted
		// by each server's agent's replica runtime, as ADR 0119's steps call it.
		runtimeOn := func(server, bridge string) *database.ReplicaRuntime {
			r := &database.ReplicaRuntime{
				Client: docker.New(nodes[server].socket), FenceDir: t.TempDir(),
				Bridge: func(context.Context, string) (string, error) { return bridge, nil },
				Address: func(_ context.Context, _ string, c *docker.Container) (string, error) {
					if ip := c.NetworkSettings.Networks[bridge]; ip != nil && ip.IPAddress != "" {
						return ip.IPAddress, nil
					}
					return "", errors.New("no address on the data bridge")
				},
			}
			r.InstallFence()
			return r
		}
		primaryRuntime, standbyRuntime := runtimeOn("a", da), runtimeOn("b", dbn)
		replica := &resourcev1.PostgresReplica{
			Service: "shared-db", DatabaseId: "svc_shared_db", PrimaryServer: "a", Server: "b",
			Image: replicaImage, FirstUser: "postgres", Password: strings.Repeat("r", 32),
		}
		call := func(r *database.ReplicaRuntime, op agentv1.PostgresReplicaCall_Operation, address string) *agentv1.PostgresReplicaResult {
			t.Helper()
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
			defer cancel()
			out, err := r.Call(ctx, &agentv1.PostgresReplicaCall{Scope: data, Replica: replica, Operation: op, ReplicaAddress: address})
			if err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			return out
		}
		src := call(primaryRuntime, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, "")
		replica.PrimaryContainer, replica.PrimaryAddress, replica.Port, replica.Major = src.GetContainer(), src.GetAddress(), src.GetPort(), src.GetMajor()
		replica.PrimaryVolume, replica.WalLimitMib = src.GetPrimaryVolume(), src.GetWalLimitMib()
		if replica.GetPrimaryAddress() != dbA {
			t.Fatalf("the primary's runtime reads it at %s, not its pinned %s", replica.GetPrimaryAddress(), dbA)
		}
		replica.Slot = "dw_rep_" + strings.Repeat("5", 24)
		reviewed := call(primaryRuntime, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, "")
		replica.ReviewedWalCapMib, replica.WalLimitMib = reviewed.CurrentRetention, reviewed.GetWalLimitMib()
		standby := call(standbyRuntime, agentv1.PostgresReplicaCall_OPERATION_PREPARE, "")
		call(primaryRuntime, agentv1.PostgresReplicaCall_OPERATION_AUTHORIZE_REVIEWED, standby.GetAddress())
		call(standbyRuntime, agentv1.PostgresReplicaCall_OPERATION_SEED, "")
		for until := time.Now().Add(2 * time.Minute); call(standbyRuntime, agentv1.PostgresReplicaCall_OPERATION_STATUS, "").GetState() != "streaming"; time.Sleep(time.Second) {
			if time.Now().After(until) {
				logLinkDatabase(t, b, standby.GetContainer())
				t.Fatal("the replica on B never streamed from the primary on A")
			}
		}
		reads("a", movedReader, name, "insert into proof values (4) on conflict do nothing; select count(*) from proof", "4", 10*time.Second)
		for until := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			if read := call(primaryRuntime, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, ""); read.LagBytes != nil && read.GetLagBytes() == 0 {
				break
			}
			if time.Now().After(until) {
				t.Fatal("the replica didn't catch up with the primary")
			}
		}
		// The promotion: the old primary is fenced, the replica promoted, and the
		// database made again on B from the replica's volume, at the address the
		// standby held, which its pin takes.
		call(primaryRuntime, agentv1.PostgresReplicaCall_OPERATION_FENCE, "")
		call(standbyRuntime, agentv1.PostgresReplicaCall_OPERATION_PROMOTE, "")
		promotedAt := standby.GetAddress()
		on(a, "network", "disconnect", linkNet, movedReader)
		promoted = startDatabase("b", dbn, promotedAt, replica.GetSlot(), map[string]string{"PGDATA": "/var/lib/postgresql/data/dockwell-data"})
		// The readers follow it the other way round: beside it on B, the link
		// network; from A, a port path, at the database's end first.
		joinLink("b", promoted, otherReader)
		promotedLink = linkFrom(pya, []string{"a", "b"}, "b", promotedAt)
		apply(promotedLink)
		reads("b", otherReader, name, "insert into proof values (5) on conflict do nothing; select count(*) from proof", "5", time.Minute)
		reads("a", movedReader, name, "select count(*) from proof", "5", 2*time.Minute)
		refused("a", movedReader, dbA)
	}) {
		return
	}

	step("ingress_passes_over_a_replica_whose_link_fails_and_back", func(t *testing.T) {
		// What's real here: the agents' own checks of the link, read through the
		// control plane's reach and failure rules, and the keeper's own Refresh with
		// its hold rule, from each ingress's view of the tunnel. What stands in:
		// - each failures() builds its reach afresh with the test's seen, so the
		//   control plane's failure clock across reports (reset on a pass, kept
		//   across a change of kind) is its unit tests', not this step's;
		// - each ingress's status is its agent's echo of the other server, not a
		//   fleet proxy's probe of the replica, as no proxy runs here;
		// - lists() runs B's proxy's choice with every address healthy, so it
		//   checks the lists' drain marks, not what B's proxy reaches.
		// blog serves on both servers, each an ingress for it: A's replica reaches
		// the database through its path, B's beside it.
		route := fleetingress.Route{ID: "rte_blog", Environment: appY, Name: "www", Service: "blog", Port: 5432, Ingress: []string{"a", "b"}, Replicas: []string{"a", "b"}}
		replicaA := fleetingress.Replica{Server: "a", Environment: appY, Service: "blog"}
		addresses := map[fleetingress.Replica][]fleetingress.Address{
			replicaA: {{Address: ipOn("a", movedReader, ya), Container: movedReader}},
			{Server: "b", Environment: appY, Service: "blog"}: {{Address: ipOn("b", otherReader, yb), Container: otherReader}},
		}
		var failing []fleetingress.LinkFailure
		now := time.Now()
		statuses := &tunnelStatus{route: route, answers: map[string]map[string]bool{}}
		keeper := &fleetingress.Keeper{
			Routes: func(context.Context) ([]fleetingress.Route, error) { return []fleetingress.Route{route}, nil },
			Mesh: twoServerMesh{members: map[string]fleetingress.Member{
				"a": {Address: meshAddr(a.d), Running: true},
				"b": {Address: meshAddr(b.d), Running: true},
			}},
			Health: fixedHealth(addresses),
			Agents: statuses,
			Links:  func() []fleetingress.LinkFailure { return failing },
			Now:    func() time.Time { return now },
		}
		// failures are what fleet ingress reads of the agents' own checks of the
		// link, through the control plane's reach and failure rules, each report as
		// first seen at seen.
		var seen time.Time
		failures := func() []fleetingress.LinkFailure {
			t.Helper()
			reports := map[string]*agentv1.MeshReport{
				"a": {PortPaths: agentA.states(t)}, "b": {PortPaths: agentB.states(t)},
			}
			at := seen
			if at.IsZero() {
				at = time.Now()
			}
			return meshcontrol.Failures(meshcontrol.ReachOf([]linkpaths.Link{promotedLink}, reports, map[string]time.Time{"a": at, "b": at}))
		}
		// answered is whether an agent's probe finds a peer through the tunnel,
		// tried three times, as the firewall lets two echoes a second through.
		answered := func(agent *portAgent, peer string) bool {
			t.Helper()
			for try := range 3 {
				if try > 0 {
					time.Sleep(time.Second)
				}
				if agent.peers(t)[peer] {
					return true
				}
			}
			return false
		}
		// lists has the keeper read the fleet again, each ingress's status as its
		// agent finds the tunnel now, and says whether B's ingress list passes over
		// A's replica, as B's proxy dials it, and whether A's own list does.
		lists := func() (byB, byA bool) {
			t.Helper()
			statuses.set("a", map[string]bool{"b": answered(agentA, "b")})
			statuses.set("b", map[string]bool{"a": answered(agentB, "a")})
			if err := keeper.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			plan, _ := keeper.Plan()
			call := plan.Calls["b"]
			if call == nil || len(call.GetRoutes()) != 1 || len(plan.Calls["a"].GetRoutes()) != 1 {
				t.Fatalf("the ingress lists: %v", plan.Calls)
			}
			r := call.GetRoutes()[0]
			fr := ingress.FleetRoute{Environment: r.GetEnvironment(), Name: r.GetName(), Service: r.GetService(), Port: r.GetPort()}
			for _, u := range r.GetUpstreams() {
				if u.GetServerId() == "a" {
					byB = u.GetDraining()
				}
				fr.Upstreams = append(fr.Upstreams, ingress.FleetUpstream{Server: u.GetServerId(), Address: u.GetAddress(), Draining: u.GetDraining()})
			}
			if dialed := ingress.Remote(fr, "", nil, func(string) (bool, bool) { return true, true }); byB != (len(dialed) == 0) {
				t.Fatalf("B's list says A's replica drains %t, and its proxy dials %v", byB, dialed)
			}
			return byB, plan.Calls["a"].GetRoutes()[0].GetLocalDraining()
		}
		holdOfA := func() fleetingress.LinkHold {
			h, ok := keeper.LinkHolds()[replicaA]
			if !ok || h.Database != "shared-db" || h.DatabaseServer != "b" {
				t.Fatalf("the keeper holds %+v", keeper.LinkHolds())
			}
			return h
		}
		for until := time.Now().Add(time.Minute); ; time.Sleep(time.Second) {
			if failing = failures(); len(failing) == 0 && answered(agentA, "b") && answered(agentB, "a") {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("before anything breaks, A's check of its path says %v, or the agents don't find each other through the tunnel", failing)
			}
		}
		if byB, byA := lists(); byB || byA {
			t.Fatalf("A's replica is passed over while its link answers: by B %t, by A %t", byB, byA)
		}

		// A's link to the database breaks, and nothing else: B drops what comes
		// through the tunnel for the database's port, so both ingresses still
		// reach both replicas.
		in(b, "nft", "add", "table", "inet", "dwtest_link")
		in(b, "nft", "add", "chain", "inet", "dwtest_link", "cut", "{ type filter hook forward priority -300; policy accept; }")
		in(b, "nft", "add", "rule", "inet", "dwtest_link", "cut", "iifname", `"`+fleet.Interface+`"`,
			"ip", "daddr", promotedLink.Address, "tcp", "dport", "5432", "drop")
		for until := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			if failing = failures(); len(failing) == 1 {
				seen = failing[0].Since
				break
			}
			if time.Now().After(until) {
				t.Fatalf("A's check never said its path fails: %v", failing)
			}
		}
		if failing[0].Replica != replicaA || failing[0].Database != "shared-db" || failing[0].DatabaseServer != "b" {
			t.Fatalf("the control plane reads A's failing check as %+v", failing[0])
		}
		refused("a", movedReader, name)
		t.Logf("A's check: %v since %s", failing[0].Problem, failing[0].Since)
		// Under the alert's two minutes, it's kept; from then, both ingresses pass
		// it over.
		now = failing[0].Since.Add(fleetingress.LinkFailsAfter - time.Second)
		if byB, byA := lists(); byB || byA {
			t.Fatalf("A's replica is passed over before its link failed for two minutes: by B %t, by A %t", byB, byA)
		}
		now = failing[0].Since.Add(fleetingress.LinkFailsAfter)
		if byB, byA := lists(); !byB || !byA {
			t.Fatalf("once its link failed for two minutes, A's replica is passed over by B %t, by A %t", byB, byA)
		}
		if h := holdOfA(); !h.PassedOver || h.KeptAlone {
			t.Fatalf("the keeper says A's replica is passed over %t, kept alone %t", h.PassedOver, h.KeptAlone)
		}
		// B's replica, beside the database, still reads.
		reads("b", otherReader, name, "select count(*) from proof", "5", 10*time.Second)

		// Then the tunnel between the two servers drops too: A's ingress reaches
		// no other replica, so it keeps its own, while B's still passes it over.
		in(a, "nft", "add", "table", "inet", "dwtest_cut")
		in(a, "nft", "add", "chain", "inet", "dwtest_cut", "out", "{ type filter hook output priority -300; policy accept; }")
		in(a, "nft", "add", "chain", "inet", "dwtest_cut", "in", "{ type filter hook input priority -300; policy accept; }")
		in(a, "nft", "add", "rule", "inet", "dwtest_cut", "out", "udp", "dport", "51820", "drop")
		in(a, "nft", "add", "rule", "inet", "dwtest_cut", "in", "udp", "sport", "51820", "drop")
		for until := time.Now().Add(time.Minute); answered(agentA, "b"); time.Sleep(2 * time.Second) {
			if time.Now().After(until) {
				t.Fatal("A's agent still finds B through the tunnel once it's cut")
			}
		}
		if failing = failures(); len(failing) != 1 || failing[0].Replica != replicaA {
			t.Fatalf("with the tunnel cut too, the control plane reads %v", failing)
		}
		if byB, byA := lists(); !byB || byA {
			t.Fatalf("with the tunnel cut, A's replica is passed over by B %t, by A %t", byB, byA)
		}
		if h := holdOfA(); h.PassedOver || !h.KeptAlone {
			t.Fatalf("the keeper says A's replica is passed over %t, kept alone %t", h.PassedOver, h.KeptAlone)
		}

		// Both are back: A's check passes, and its replica is listed again.
		in(a, "nft", "delete", "table", "inet", "dwtest_cut")
		in(b, "nft", "delete", "table", "inet", "dwtest_link")
		for until := time.Now().Add(2 * time.Minute); ; time.Sleep(2 * time.Second) {
			if failing = failures(); len(failing) == 0 {
				seen = time.Time{}
				break
			}
			if time.Now().After(until) {
				t.Fatalf("A's check still fails once its path is back: %v", failing)
			}
		}
		if byB, byA := lists(); byB || byA {
			t.Fatalf("A's replica stays passed over once its link answers: by B %t, by A %t", byB, byA)
		}
		if _, held := keeper.LinkHolds()[replicaA]; held {
			t.Fatalf("the keeper still holds A's replica: %+v", keeper.LinkHolds())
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

// tunnelStatus is each ingress's fleet status: which of the route's replicas on
// other servers its proxy last found answering. No proxy runs here, so each
// says what its agent's own probe finds of the tunnel to the replica's server.
type tunnelStatus struct {
	mu      sync.Mutex
	route   fleetingress.Route
	answers map[string]map[string]bool
}

func (s *tunnelStatus) set(server string, peers map[string]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers[server] = peers
}

func (s *tunnelStatus) Connected() []string { return s.route.Ingress }

func (s *tunnelStatus) Balancer(server string) (fleetingress.Balancer, bool) {
	return tunnelBalancer{status: s, ingress: server}, true
}

type tunnelBalancer struct {
	status  *tunnelStatus
	ingress string
}

func (tunnelBalancer) BalancesFleet() bool { return true }

func (tunnelBalancer) PutFleet(_ context.Context, call *agentv1.PutFleetCall) (uint64, error) {
	return call.GetGeneration(), nil
}

func (b tunnelBalancer) FleetStatus(context.Context) (*agentv1.FleetStatusResult, error) {
	s := b.status
	s.mu.Lock()
	defer s.mu.Unlock()
	out := &agentv1.FleetStatusResult{}
	for _, server := range s.route.Replicas {
		if server != b.ingress && s.answers[b.ingress][server] {
			out.Upstreams = append(out.Upstreams, &agentv1.FleetUpstreamStatus{
				Environment: s.route.Environment, Name: s.route.Name, ServerId: server, Healthy: true,
			})
		}
	}
	return out, nil
}

// fixedHealth is each replica's containers that serve, by their address.
type fixedHealth map[fleetingress.Replica][]fleetingress.Address

func (h fixedHealth) Addresses(ref resource.Ref, server string) []fleetingress.Address {
	return h[fleetingress.Replica{Server: server, Environment: ref.Scope, Service: ref.Name}]
}

func (fixedHealth) Replica(resource.Ref, string) dockwellv1.HealthState {
	return dockwellv1.HealthState_HEALTH_STATE_HEALTHY
}
