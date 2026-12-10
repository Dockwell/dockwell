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
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/compose"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/mesh/meshtest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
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
	image, data              string
	catalogID, passwordInput string
	env                      []string
	ports                    []uint32
	adminTCP                 []string
	signIn                   func(host, password string) []string
	native                   func(host, password string) []string
	otherClient              func(host, user, password, query string) []string
	otherSeed, otherRead     string
	dnsError, denied         string
	sameEnvironment          bool
	fleetCacheMove           bool
	cacheCLI                 string
}

func TestALinkReachesRedisOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, cacheLinkDatabase("redis", "REDIS_PASSWORD", "redis-cli"), false)
}

func TestALinkReachesValkeyOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, cacheLinkDatabase("valkey", "VALKEY_PASSWORD", "valkey-cli"), false)
}

func TestFleetCacheMoveOnRealDocker(t *testing.T) {
	if os.Getenv("DOCKWELL_TEST_REAL_MESH") == "1" && os.Getenv("DOCKWELL_TEST_VOLUME_HELPER") == "" {
		t.Fatal("set DOCKWELL_TEST_VOLUME_HELPER to the static Dockwell agent binary")
	}
	for _, entry := range []struct{ name, password, cli string }{
		{"redis", "REDIS_PASSWORD", "redis-cli"},
		{"valkey", "VALKEY_PASSWORD", "valkey-cli"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			db := cacheLinkDatabase(entry.name, entry.password, entry.cli)
			db.sameEnvironment, db.fleetCacheMove = true, true
			testDatabaseLinkOnRealDocker(t, db, false)
		})
	}
}

func cacheLinkDatabase(entry, input, cli string) dockerLinkDatabase {
	return dockerLinkDatabase{
		catalogID: entry, passwordInput: input, ports: []uint32{6379}, cacheCLI: cli,
		adminTCP: []string{cli, "-e", "EXISTS", "dockwell-proof"},
		signIn: func(host, password string) []string {
			return cacheLinkCommand(cli, host, "blog", password, "PING")
		},
	}
}

func cacheLinkCommand(cli, host, user, password string, args ...string) []string {
	return append([]string{"env", "REDISCLI_AUTH=" + password, "timeout", "12", cli, "-e", "-h", host, "--user", user}, args...)
}

func TestALinkReachesMySQLOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, mysqlLinkDatabase(), false)
}

func TestALinkReachesMySQLInOneEnvironmentOnRealDocker(t *testing.T) {
	db := mysqlLinkDatabase()
	db.sameEnvironment = true
	testDatabaseLinkOnRealDocker(t, db, false)
}

func mysqlLinkDatabase() dockerLinkDatabase {
	return dockerLinkDatabase{
		catalogID: "mysql", passwordInput: "MYSQL_ROOT_PASSWORD", ports: []uint32{3306},
		adminTCP: []string{"sh", "-ec", `MYSQL_PWD="$MYSQL_ROOT_PASSWORD" exec mysql --protocol=TCP -h 127.0.0.1 -uroot --connect-timeout=3 -Nse "SELECT 1"`},
		signIn: func(host, password string) []string {
			return []string{
				"env", "MYSQL_PWD=" + password, "mysql", "--get-server-public-key", "--ssl-mode=DISABLED", "--connect-timeout=3",
				"-h", host, "-ublog", "blog", "-Nse", "SELECT SUBSTRING_INDEX(CURRENT_USER(),'@',1)",
			}
		},
		otherClient: func(host, user, password, query string) []string {
			return []string{
				"env", "MYSQL_PWD=" + password, "mysql", "--get-server-public-key", "--ssl-mode=DISABLED",
				"--connect-timeout=3", "-h", host, "-u" + user, "-Nse", query,
			}
		},
		otherSeed: "CREATE TABLE elsewhere.proof (id INT); INSERT INTO elsewhere.proof VALUES (1)",
		otherRead: "SELECT id FROM elsewhere.proof",
		dnsError:  "error 2005", denied: "error 1142",
	}
}

func TestALinkReachesMariaDBOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		catalogID: "mariadb", passwordInput: "MARIADB_ROOT_PASSWORD", ports: []uint32{3306},
		signIn: func(host, password string) []string {
			return []string{
				"env", "MYSQL_PWD=" + password, "mariadb", "--skip-ssl", "--connect-timeout=3", "-h", host, "-ublog",
				"blog", "-Nse", "SELECT SUBSTRING_INDEX(CURRENT_USER(),'@',1)",
			}
		},
		otherClient: func(host, user, password, query string) []string {
			return []string{
				"env", "MYSQL_PWD=" + password, "mariadb", "--skip-ssl", "--connect-timeout=3",
				"-h", host, "-u" + user, "-Nse", query,
			}
		},
		otherSeed: "CREATE TABLE elsewhere.proof (id INT); INSERT INTO elsewhere.proof VALUES (1)",
		otherRead: "SELECT id FROM elsewhere.proof",
		dnsError:  "error 2005", denied: "error 1142",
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
		otherClient: func(host, user, password, query string) []string {
			return []string{
				"mongosh", "--quiet", "mongodb://" + user + ":" + password + "@" + host + ":27017/" + user + "?serverSelectionTimeoutMS=3000",
				"--eval", query,
			}
		},
		otherSeed: `db.getSiblingDB("elsewhere").proof.insertOne({id: 1})`,
		otherRead: `print(db.getSiblingDB("elsewhere").proof.findOne().id)`,
		dnsError:  "enotfound", denied: "not authorized",
	}, false)
}

func TestALinkReachesClickHouseOnAnotherServerOnRealDocker(t *testing.T) {
	testDatabaseLinkOnRealDocker(t, dockerLinkDatabase{
		catalogID: "clickhouse", passwordInput: "CLICKHOUSE_PASSWORD", ports: []uint32{8123, 9000},
		signIn: func(host, password string) []string {
			return []string{
				"wget", "-qO-", "-T", "4", "--header=X-ClickHouse-User: blog", "--header=X-ClickHouse-Key: " + password,
				"http://" + host + ":8123/?database=blog&query=SELECT%20currentUser()",
			}
		},
		native: func(host, password string) []string {
			return []string{
				"clickhouse-client", "--connect_timeout", "3", "--host", host, "--user", "blog",
				"--password", password, "--database", "blog", "--query", "SELECT currentUser()",
			}
		},
		otherClient: func(host, user, password, query string) []string {
			return []string{
				"clickhouse-client", "--connect_timeout", "3", "--host", host, "--user", user,
				"--password", password, "--database", user, "--multiquery", "--query", query,
			}
		},
		otherSeed: "CREATE TABLE elsewhere.proof (id UInt8) ENGINE = Memory; INSERT INTO elsewhere.proof VALUES (1)",
		otherRead: "SELECT id FROM elsewhere.proof",
		dnsError:  "bad address", denied: "access_denied",
	}, false)
}

func catalogLinkDatabase(t *testing.T, dbCase dockerLinkDatabase) *resourcev1.Container {
	t.Helper()
	entries, err := catalog.BuiltIn("")
	if err != nil {
		t.Fatal(err)
	}
	entries, err = entries.WithNativeDatabase()
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := entries.Entry(dbCase.catalogID)
	if !ok {
		t.Fatalf("no catalog entry %q", dbCase.catalogID)
	}
	values := map[string]string{dbCase.passwordInput: "the-administrators"}
	for _, input := range entry.GetInputs() {
		if input.GetDefaultValue() != "" {
			values[input.GetName()] = input.GetDefaultValue()
		}
	}
	stack, err := compose.Parse(t.Context(), []byte(entry.GetCompose()), values)
	if err != nil {
		t.Fatal(err)
	}
	for _, svc := range stack.Services {
		app := svc.Spec.GetApp()
		if e := database.Recognise(app.GetImage()); e != nil && strings.EqualFold(e.Name, dbCase.catalogID) {
			return app
		}
	}
	t.Fatalf("catalog entry %q has no database service", dbCase.catalogID)
	return nil
}

func logLinkDatabase(t *testing.T, n dockerNode, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "--host=unix://"+n.socket, "logs", "--tail", "40", name).CombinedOutput()
	t.Logf("database container log (%v):\n%s", err, out)
}

func logMySQLDefaults(t *testing.T, n dockerNode, name string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, "docker", "--host=unix://"+n.socket, "exec", "--user", "mysql", name,
		"sh", "-c", "ls -l /etc/my.cnf; mysqld --print-defaults").CombinedOutput()
	t.Logf("the mysql user's option file and server defaults (%v):\n%s", err, out)
}

func startCatalogLinkDatabase(t *testing.T, n dockerNode, scope, service, network, addr string, spec *resourcev1.Container) string {
	t.Helper()
	client := docker.New(n.socket)
	project := docker.Project(scope)
	target := container.Target{
		Name: docker.ContainerName(project, service), Project: project, Service: service,
		Scope: scope, Scoped: true,
	}
	spec = proto.CloneOf(spec)
	// The installed service uses the environment's default network. Here the
	// fleet's bridge already exists, and the container driver pins its address.
	spec.Networks = nil
	spec.PostgresPrimaryAddress = addr
	runtime := &container.Docker{
		Client:     client,
		MeshBridge: func(context.Context, string) (string, error) { return network, nil },
		HealthWait: 75 * time.Second,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	// The fixture runs outside the nested daemon's mount namespace. Use the
	// agent's file writer and bind the same files at the daemon's /dw path.
	files := &container.Files{Dir: filepath.Join(filepath.Dir(n.socket), "files")}
	for _, mount := range spec.GetMounts() {
		switch {
		case mount.GetVolume() != "":
			if _, err := client.CreateVolume(ctx, &docker.VolumeCreate{
				Name: target.VolumeName(mount), Labels: map[string]string{docker.LabelProject: project, docker.LabelVolume: mount.GetVolume()},
			}); err != nil {
				t.Fatal(err)
			}
		case mount.GetFile() != nil:
			file := mount.GetFile()
			mode := file.GetMode()
			if mode == 0 {
				mode = 0o444
			}
			local, err := files.Write(file.GetContent(), mode)
			if err != nil {
				t.Fatal(err)
			}
			source := "/dw/files/" + filepath.Base(local)
			if out, err := exec.CommandContext(ctx, "docker", "exec", n.id, "test", "-f", source).CombinedOutput(); err != nil {
				t.Fatalf("database config %s is not visible to the nested Docker: %v %s", mount.GetTarget(), err, out)
			}
			mount.Source, mount.ReadOnly = &resourcev1.Mount_HostPath{HostPath: source}, true
		}
	}
	if err := runtime.Run(ctx, target, spec, resource.Decision{Action: resource.ActionCreate}); err != nil {
		logLinkDatabase(t, n, target.Name)
		t.Fatalf("starting the catalog's %s: %v", spec.GetImage(), err)
	}
	if err := runtime.Healthy(ctx, target); err != nil {
		logLinkDatabase(t, n, target.Name)
		t.Fatalf("waiting for %s to pass its catalog health check: %v", spec.GetImage(), err)
	}
	return target.Name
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
	password := "a-password-for-blog"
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
	var catalogSpec *resourcev1.Container
	var imageID string
	if dbCase.catalogID != "" {
		catalogSpec = catalogLinkDatabase(t, dbCase)
		ref := catalogSpec.GetImage()
		tag, digest, pinned := strings.Cut(ref, "@")
		if !pinned {
			t.Fatalf("catalog database image %q has no digest", ref)
		}
		ref = docker.Repository(ref) + "@" + digest
		d("pull", ref)
		// The archive loads on both Engines even when they don't retain registry
		// digests. Use the pinned image's ID to restore its name on each one.
		imageID = d("image", "inspect", "--format", "{{.Id}}", ref)
		image, catalogSpec.Image = tag, tag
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
	if imageID != "" {
		d("save", "-o", saved, imageID)
	} else {
		d("save", "-o", saved, image)
	}
	for _, n := range []dockerNode{a, b} {
		on(n, "load", "-i", saved)
		if imageID != "" {
			on(n, "tag", imageID, image)
		}
	}

	db, _ := storetest.Open(t, store.SQLite)
	env := meshtest.Environments(t, db, 2)
	appEnv, dbEnv := env[0], env[1]
	if dbCase.sameEnvironment {
		dbEnv = appEnv
	}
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
	if dbCase.sameEnvironment {
		name = fleet.DNSName("shared-db", "production")
		a.d.DnsRecords = fleet.RecordsForReplica("b", "shared-db", "production", "data", dbAddr, pb, []*agentv1.MeshNetwork{pa}, nil)
	}
	path := &agentv1.MeshPortPath{
		Key: appEnv + "/database", AppServer: "a", AppSubnet: pa.GetSubnet(), AppScope: appEnv, Readers: []string{"blog"},
		DatabaseServer: "b", DatabaseAddress: dbAddr, Port: dbCase.ports[0], DatabaseScope: dbEnv, DatabaseService: "shared-db", PrivateName: name,
	}
	if dbCase.fleetCacheMove {
		path.Readers = append(path.Readers, "worker")
	}
	a.d.PortPaths = []*agentv1.MeshPortPath{path}
	if !dbCase.sameEnvironment {
		b.d.PortPaths = []*agentv1.MeshPortPath{proto.CloneOf(path)}
	}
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
	var volumeCgroup string
	if dbCase.fleetCacheMove {
		volumeCgroup, err = os.MkdirTemp(nftCgroupRoot, "dockwell-cache-move-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			if err := os.Remove(volumeCgroup); err != nil {
				t.Error(err)
			}
		})
	}
	agentA := startPortAgent(t, "a", []string{"nsenter", "-t", a.pid, "-n", "--"}, exe, portAgentCase{
		Desired: a.d, Socket: a.socket, Dir: a.dir, Whole: true, VolumeCgroup: volumeCgroup, EventHold: 1500 * time.Millisecond,
	})
	agentB := startPortAgent(t, "b", []string{"nsenter", "-t", b.pid, "-n", "--"}, exe, portAgentCase{
		Desired: b.d, Socket: b.socket, Dir: b.dir, Whole: true, VolumeCgroup: volumeCgroup,
	})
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
		if catalogSpec != nil {
			return startCatalogLinkDatabase(cur, b, dbEnv, service, nb, addr, catalogSpec)
		}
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
	clientB := docker.New(b.socket)
	userCtx := t.Context()
	wait := 2 * time.Minute
	var ready string
	if catalogSpec != nil {
		wait = 2 * time.Second
		var cancel context.CancelFunc
		userCtx, cancel = context.WithTimeout(userCtx, 15*time.Second)
		defer cancel()
		ready = " after the catalog health check passed"
		if len(dbCase.adminTCP) != 0 {
			// mysqladmin ping confirms the listener even when it refuses login.
			// A TCP query separates that from a failure in the Unix-socket user driver.
			var out, errs bytes.Buffer
			code, err := clientB.Exec(userCtx, sharedDB, dbCase.adminTCP, docker.Streams{Stdout: &out, Stderr: &errs})
			want := "1"
			if dbCase.cacheCLI != "" {
				want = "0"
			}
			if err != nil || code != 0 || strings.TrimSpace(out.String()) != want {
				logLinkDatabase(cur, b, sharedDB)
				cur.Fatalf("administrator's TCP query after the catalog health check (exit %d): %v\n%s%s", code, err, errs.String(), out.String())
			}
			ready += " and the administrator signed in over TCP"
		}
	}
	users := &database.UserDriver{Client: clientB, Dir: t.TempDir(), Wait: wait, Every: time.Second}
	step := resource.Step{Ref: resource.Ref{Kind: database.UserKind, Scope: dbEnv, Name: "blog"}, Action: resource.ActionCreate}
	userSpec := &resourcev1.DatabaseUser{Service: "shared-db", Password: "BLOG_DATABASE_PASSWORD"}
	if dbCase.cacheCLI != "" {
		userSpec.Shared, userSpec.KeyPrefix = true, "blog:"
	}
	if err := users.Apply(resource.WithValues(userCtx, map[string]string{"PASSWORD": password}), step,
		userSpec); err != nil {
		logLinkDatabase(cur, b, sharedDB)
		if dbCase.catalogID == "mysql" {
			logMySQLDefaults(cur, b, sharedDB)
		}
		cur.Fatalf("B's agent making the app's user%s: %v", ready, err)
	}

	// The app's reader and a container beside it that doesn't read the link, each
	// with psql, on A's bridge for the app's environment.
	app := func(service string) string {
		cur.Helper()
		args := append([]string{
			"run", "-d", "--name", docker.ContainerName(docker.Project(appEnv), service),
			"--network", na, "--entrypoint", "sleep",
		}, append(dns, labels(appEnv, service)...)...)
		return on(a, append(args, image, "86400")...)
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
		want := "blog"
		if dbCase.cacheCLI != "" {
			want = "PONG"
		}
		var said string
		for until := time.Now().Add(within); ; {
			got, err := signIn(container, host)
			if err == nil && got == want {
				return
			}
			said = got
			if time.Now().After(until) {
				cur.Fatalf("%s can't sign in at %s: %s", container[:12], host, said)
			}
			time.Sleep(time.Second)
		}
	}
	if dbCase.fleetCacheMove {
		fixture := fleetCacheDockerFixture{
			source: b, target: a, sourceNetwork: nb, targetNetwork: na,
			sourceAddress: dbAddr, targetAddress: nthAddr(netip.MustParsePrefix(pa.GetSubnet()), 10),
			scope: dbEnv, catalog: catalogSpec, cli: dbCase.cacheCLI, path: path,
			readerAgent: agentA, cacheAgent: agentB, readerNetwork: pa,
			database: sharedDB, sourceUsers: users, password: password,
			reader: reader, worker: worker, client: client, privateName: name,
		}
		fixture.moveAndUndo(t)
		return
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
	if dbCase.sameEnvironment {
		phase("the ordinary environment network also reaches the database", func(t *testing.T) {
			signsIn(worker, name, 10*time.Second)
		})
	} else {
		phase("a non-reader neither finds nor reaches it", func(t *testing.T) {
			got, err := signIn(worker, name)
			dnsError := dbCase.dnsError
			if lifecycle {
				dnsError = "could not translate host name"
			}
			lower := strings.ToLower(got)
			dnsRefused := strings.Contains(lower, dnsError)
			if dbCase.cacheCLI != "" {
				dnsRefused = strings.Contains(lower, "name or service not known") ||
					strings.Contains(lower, "name does not resolve") || strings.Contains(lower, "temporary failure in name resolution")
			}
			if err == nil || !dnsRefused {
				t.Fatalf("the non-reader did not get the expected DNS refusal: %v %s", err, got)
			}
			refused(worker, dbAddr)
			if lifecycle {
				refused(reader, otherAddr)
			}
		})
	}
	if cli := dbCase.cacheCLI; cli != "" {
		phase("the first connection of a new reader gets through", func(t *testing.T) {
			args := append([]string{
				"run", "--rm", "--name", docker.InstanceName(docker.Project(appEnv), "blog", 2), "--network", na,
				"--entrypoint", "env",
			}, append(dns, labels(appEnv, "blog")...)...)
			got := on(a, append(append(args, image), dbCase.signIn(name, password)[1:]...)...)
			if got != "PONG" {
				t.Fatalf("the reader's first connection: %s", got)
			}
		})
		phase("the reader keeps to its key prefix", func(t *testing.T) {
			const otherPassword = "password-for-the-other-app"
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			other := step
			other.Ref.Name = "elsewhere"
			if err := users.Apply(resource.WithValues(ctx, map[string]string{"PASSWORD": otherPassword}), other,
				&resourcev1.DatabaseUser{Service: "shared-db", Password: "OTHER_CACHE_PASSWORD", Shared: true, KeyPrefix: "elsewhere:"}); err != nil {
				t.Fatal(err)
			}
			if got, err := client(reader, cacheLinkCommand(cli, name, "elsewhere", otherPassword, "SET", "elsewhere:proof", "private")); err != nil || got != "OK" {
				t.Fatalf("the other user couldn't write its own key: %v %s", err, got)
			}
			if got, err := client(reader, cacheLinkCommand(cli, name, "blog", password, "SET", "blog:proof", "mine")); err != nil || got != "OK" {
				t.Fatalf("the reader couldn't write its own key: %v %s", err, got)
			}
			if got, err := client(reader, cacheLinkCommand(cli, name, "blog", password, "GET", "elsewhere:proof")); err == nil || !strings.Contains(got, "NOPERM") {
				t.Fatalf("the reader didn't get a prefix refusal: %v %s", err, got)
			}
		})
		phase("rotation ends the session and refuses the old password", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			waiting := cacheLinkCommand(cli, name, "blog", password, "BLPOP", "blog:wait", "60")
			watch := exec.CommandContext(ctx, "docker", append([]string{"--host=unix://" + a.socket, "exec", reader}, waiting...)...)
			var output bytes.Buffer
			watch.Stdout, watch.Stderr = &output, &output
			if err := watch.Start(); err != nil {
				t.Fatal(err)
			}
			exited := make(chan struct{})
			var waitErr error
			go func() {
				waitErr = watch.Wait()
				close(exited)
			}()
			t.Cleanup(func() { cancel(); <-exited })
			for {
				got := on(b, "exec", sharedDB, cli, "CLIENT", "LIST")
				if slices.ContainsFunc(strings.Split(got, "\n"), func(line string) bool {
					return strings.Contains(line, "user=blog") && strings.Contains(line, "cmd=blpop")
				}) {
					break
				}
				if ctx.Err() != nil {
					t.Fatal("the reader never opened its blocking session")
				}
				time.Sleep(100 * time.Millisecond)
			}
			const newPassword = "new-password-for-blog"
			update := step
			update.Action = resource.ActionUpdate
			changed := proto.CloneOf(userSpec)
			changed.EndsSessions = true
			if err := users.Apply(resource.WithValues(ctx, map[string]string{"PASSWORD": newPassword}), update, changed); err != nil {
				t.Fatal(err)
			}
			select {
			case <-exited:
				if waitErr == nil || !strings.Contains(strings.ToLower(output.String()), "closed") {
					t.Fatalf("the client didn't report its session closed: %v %s", waitErr, output.String())
				}
			case <-time.After(3 * time.Second):
				t.Fatal("the authenticated session stayed open")
			}
			if got, err := signIn(reader, name); err == nil || !strings.Contains(got, "WRONGPASS") {
				t.Fatalf("the old password didn't get an authentication refusal: %v %s", err, got)
			}
			password = newPassword
			signsIn(reader, name, 10*time.Second)
		})
		phase("the ACL user returns after a restart", func(t *testing.T) {
			on(b, "restart", sharedDB)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				users.KeepRedisUsers(ctx)
			}()
			defer func() { cancel(); <-done }()
			signsIn(reader, name, 45*time.Second)
			if got, err := client(reader, cacheLinkCommand(cli, name, "blog", password, "GET", "blog:proof")); err != nil || got != "mine" {
				t.Fatalf("the reader's data wasn't available after restart: %v %s", err, got)
			}
		})
	}
	if dbCase.otherClient != nil {
		phase("the reader cannot read a different database", func(t *testing.T) {
			const otherUser, otherPassword = "elsewhere", "password-for-the-other-app"
			otherUserStep := step
			otherUserStep.Ref.Name = otherUser
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			if err := users.Apply(resource.WithValues(ctx, map[string]string{"PASSWORD": otherPassword}), otherUserStep,
				&resourcev1.DatabaseUser{Service: "shared-db", Password: "OTHER_DATABASE_PASSWORD"}); err != nil {
				t.Fatalf("B's agent making the other app's user: %v", err)
			}
			if out, err := client(reader, dbCase.otherClient(name, otherUser, otherPassword, dbCase.otherSeed)); err != nil {
				t.Fatalf("the other app's user couldn't write its data: %v %s", err, out)
			}
			if out, err := client(reader, dbCase.otherClient(name, otherUser, otherPassword, dbCase.otherRead)); err != nil || out != "1" {
				t.Fatalf("the other app's user couldn't read its data: %v %s", err, out)
			}
			got, err := client(reader, dbCase.otherClient(name, "blog", password, dbCase.otherRead))
			if err == nil || !strings.Contains(strings.ToLower(got), dbCase.denied) {
				t.Fatalf("the reader did not get the expected permission refusal: %v %s", err, got)
			}
		})
	}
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
					return s.GetKey() == key && s.GetOk() && (dbCase.sameEnvironment || s.GetReaders() == 1)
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
