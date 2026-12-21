// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"cmp"
	"context"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
)

// fakePostgres keeps roles and databases as psql's \gexec would make them, and can
// be told to take SQL and make nothing, or to fail what makes a database.
type fakePostgres struct {
	mu        sync.Mutex
	roles     map[string]bool
	databases map[string]string // a database's owner
	makeNone  bool
	failDB    bool
	said      []string
	// starting is how many more times it answers as a server that's starting.
	starting int
	// restartsAfterRole is how many times it answers as a server that's starting
	// once it has made a role, as PostgreSQL's image stops its first server and
	// starts the real one on an empty volume.
	restartsAfterRole int
	// dump is what its pg_dump writes, by database, and loaded what its psql was
	// given to load, by database; loads are the environment and the arguments of each
	// load, and loadFails fails each after it reads what it's given.
	dump      map[string]string
	loaded    map[string]string
	loads     []fakeLoad
	loadFails bool
	// psql is what its psql -V says: 17.6 unless set. trusts lets anyone in with no
	// password from any host, as POSTGRES_HOST_AUTH_METHOD=trust does; from loopback
	// it always does, as the official image's pg_hba.conf has it. superuser and shell
	// say a load became the administrator, or ran a shell, as a \connect or a \! it
	// was given would have it; onLoad runs as each load starts.
	psql     string
	dumpedAs []string
	// probeSays is what a sign-in with no password says, where it says something
	// other than that a password is needed.
	probeSays string
	trusts    bool
	superuser bool
	shell     bool
	onLoad    func()
	// closed are the databases whose public schema their owner can't make things in,
	// as on a server before 15 once template1 was closed, or one upgraded from it.
	closed map[string]bool
	// passwords are what a sign-in from another host checks, by role; supers are the
	// roles its reading says are superusers.
	passwords map[string]string
	supers    map[string]bool
	// elsewhere are the roles that own or were granted something in shop, another
	// database every role may connect to.
	elsewhere map[string]bool
}

// fakeLoad is how a load ran: its environment and the arguments after its script.
type fakeLoad struct {
	env  []string
	args []string
}

var (
	fakeElsewhere  = regexp.MustCompile(`(?s)^\\connect "shop"\n.*aclexplode\(c\.relacl\) a WHERE a\.grantee <> 0 AND pg_has_role\('([a-z0-9_]+)'`)
	fakeReach      = regexp.MustCompile(`pg_has_role\('([a-z0-9_]+)', r\.oid, 'MEMBER'\).*FROM pg_database WHERE datname = '([a-z0-9_]+)'`)
	fakeCreateRole = regexp.MustCompile(`SELECT 'CREATE ROLE "([a-z0-9_]+)" LOGIN'`)
	fakeCreateDB   = regexp.MustCompile(`SELECT 'CREATE DATABASE "([a-z0-9_]+)" OWNER "([a-z0-9_]+)"'`)
	fakeAsk        = regexp.MustCompile(`'user', EXISTS \(SELECT 1 FROM pg_roles WHERE rolname = '([a-z0-9_]+)'\), 'owner', coalesce\(\(SELECT pg_get_userbyid\(datdba\) FROM pg_database WHERE datname = '([a-z0-9_]+)'`)
	fakeDropDB     = regexp.MustCompile(`DROP DATABASE IF EXISTS "([a-z0-9_]+)"`)
	fakeConnect    = regexp.MustCompile(`\\connect "([a-z0-9_]+)"`)
	fakeDropRole   = regexp.MustCompile(`DROP ROLE IF EXISTS "([a-z0-9_]+)"`)
	fakeOwner      = regexp.MustCompile(`json_build_object\('owner', r.rolname\) FROM pg_database d JOIN pg_roles r ON r.oid = d.datdba WHERE d.datname = '([a-z0-9_]+)'`)
)

func (f *fakePostgres) exec(x dockertest.Exec) int {
	script := strings.Join(x.Cmd, " ")
	switch {
	case strings.Contains(script, "pg_dump"):
		f.mu.Lock()
		defer f.mu.Unlock()
		// pg_dump's arguments are the database, then who it runs as.
		f.dumpedAs = append(f.dumpedAs, x.Cmd[len(x.Cmd)-1])
		_, _ = io.WriteString(x.Stdout, f.dump[x.Cmd[len(x.Cmd)-2]])
		return 0
	case slices.Equal(x.Cmd, []string{"psql", "-V"}):
		f.mu.Lock()
		defer f.mu.Unlock()
		_, _ = io.WriteString(x.Stdout, cmp.Or(f.psql, "psql (PostgreSQL) 17.6 (Debian 17.6-1.pgdg120+1)")+"\n")
		return 0
	case strings.Contains(script, "psql") && strings.Contains(script, " -w ") && strings.Contains(script, "SELECT 1"):
		f.mu.Lock()
		defer f.mu.Unlock()
		// Its arguments end with the address it dials, then the database.
		if f.probeSays != "" {
			_, _ = io.WriteString(x.Stderr, f.probeSays+"\n")
			return 2
		}
		if f.trusts || x.Cmd[len(x.Cmd)-2] == "127.0.0.1" {
			return 0
		}
		// A sign-in with the password its environment holds, as a user's check makes,
		// where the role has that password.
		if !strings.Contains(script, "unset PGPASSWORD") {
			user := x.Cmd[len(x.Cmd)-4]
			for _, kv := range x.Env {
				if pw, ok := strings.CutPrefix(kv, "PGPASSWORD="); ok && pw != "" && f.passwords[user] == pw {
					return 0
				}
			}
			_, _ = io.WriteString(x.Stderr, "psql: error: connection to server failed: FATAL:  password authentication failed for user \""+user+"\"\n")
			return 2
		}
		_, _ = io.WriteString(x.Stderr, "psql: error: fe_sendauth: no password supplied\n")
		return 2
	case strings.Contains(script, "psql") && strings.Contains(script, `-d "$d"`):
		if f.onLoad != nil {
			f.onLoad()
		}
		b, _ := io.ReadAll(x.Stdin)
		f.mu.Lock()
		defer f.mu.Unlock()
		if f.loaded == nil {
			f.loaded = map[string]string{}
		}
		args := x.Cmd[4:]
		f.loads = append(f.loads, fakeLoad{env: x.Env, args: args})
		// What psql does with the client commands it's given.
		restricted, kept := "", []string{}
		for i, line := range strings.SplitAfter(string(b), "\n") {
			cmd := strings.TrimSpace(line)
			switch {
			case i == 0 && strings.HasPrefix(cmd, `\restrict `):
				restricted = strings.TrimPrefix(cmd, `\restrict `)
				continue
			case !strings.HasPrefix(cmd, `\`):
				kept = append(kept, line)
				continue
			case restricted != "" && cmd != `\unrestrict `+restricted:
				_, _ = io.WriteString(x.Stderr, "psql:<stdin>:"+strconv.Itoa(i+1)+": error: backslash commands are restricted; only \\unrestrict is allowed\n")
				return 3
			case strings.HasPrefix(cmd, `\connect - postgres`):
				if f.trusts || args[3] == "127.0.0.1" {
					f.superuser = true
					continue
				}
				_, _ = io.WriteString(x.Stderr, "psql:<stdin>:"+strconv.Itoa(i+1)+": error: connection to server failed: FATAL:  password authentication failed for user \"postgres\"\n")
				return 2
			case strings.HasPrefix(cmd, `\!`):
				f.shell = true
			}
		}
		b = []byte(strings.Join(kept, ""))
		if f.loadFails {
			_, _ = io.WriteString(x.Stderr, "psql:<stdin>:2: ERROR:  relation \"posts\" already exists\n")
			return 3
		}
		f.loaded[args[1]] = string(b)
		return 0
	}
	b, _ := io.ReadAll(x.Stdin)
	sql := string(b)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.said = append(f.said, sql)
	if f.starting > 0 {
		f.starting--
		_, _ = io.WriteString(x.Stderr, "psql: error: connection to server on socket \"/var/run/postgresql/.s.PGSQL.5432\" failed: FATAL:  the database system is shutting down\n")
		return 2
	}
	if m := fakeConnect.FindStringSubmatch(sql); m != nil && strings.Contains(sql, "has_schema_privilege(") {
		if strings.Contains(sql, "format('ALTER SCHEMA public OWNER TO") {
			delete(f.closed, m[1])
		} else {
			_, _ = io.WriteString(x.Stdout, map[bool]string{true: "t", false: "f"}[f.closed[m[1]]]+"\n")
			return 0
		}
	}
	if m := fakeElsewhere.FindStringSubmatch(sql); m != nil {
		_, _ = io.WriteString(x.Stdout, map[bool]string{true: "1", false: "0"}[f.elsewhere[m[1]]]+"\n")
		return 0
	}
	if m := fakeReach.FindStringSubmatch(sql); m != nil {
		// What a user reaches: past its database where supers says so, and its database
		// where it owns it; then shop, which it may connect to.
		one := map[bool]string{true: "1", false: "0"}
		_, _ = io.WriteString(x.Stdout, one[f.supers[m[1]]]+" "+one[f.databases[m[2]] == m[1]]+"\nshop\n")
		return 0
	}
	if m := fakeOwner.FindStringSubmatch(sql); m != nil {
		_, _ = io.WriteString(x.Stdout, `{"owner":"`+f.databases[m[1]]+`"}`+"\n")
		return 0
	}
	if m := fakeAsk.FindStringSubmatch(sql); m != nil {
		_, _ = io.WriteString(x.Stdout, `{"user":`+map[bool]string{true: "true", false: "false"}[f.roles[m[1]]]+`,"owner":"`+f.databases[m[2]]+`"}`+"\n")
		return 0
	}
	if f.makeNone {
		return 0
	}
	for _, m := range fakeCreateRole.FindAllStringSubmatch(sql, -1) {
		f.roles[m[1]] = true
		f.starting, f.restartsAfterRole = f.restartsAfterRole, 0
	}
	for _, m := range fakeCreateDB.FindAllStringSubmatch(sql, -1) {
		if f.failDB {
			_, _ = io.WriteString(x.Stderr, "psql:<stdin>:4: ERROR:  could not write to file \"base/16384/PG_VERSION\": No space left on device\n")
			return 3
		}
		if _, has := f.databases[m[1]]; !has {
			f.databases[m[1]] = m[2]
		}
	}
	for _, m := range fakeDropDB.FindAllStringSubmatch(sql, -1) {
		delete(f.databases, m[1])
	}
	for _, m := range fakeDropRole.FindAllStringSubmatch(sql, -1) {
		delete(f.roles, m[1])
	}
	return 0
}

// userStand is a PostgreSQL service's container on a fake Docker Engine, and a
// driver that makes users in it.
func userStand(t *testing.T) (*UserDriver, *fakePostgres, *dockertest.Engine) {
	t.Helper()
	pg := &fakePostgres{roles: map[string]bool{"postgres": true}, databases: map[string]string{"postgres": "postgres"}}
	e := dockertest.New(t)
	e.AddLocalImage("postgres:17", dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: pg.exec})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "env_1-db-1", &docker.CreateRequest{Config: docker.Config{
		Image: "postgres:17", Labels: map[string]string{docker.LabelProject: "env_1", docker.LabelService: "db", docker.LabelNumber: "1"},
		Env: []string{"POSTGRES_PASSWORD=the-administrators"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	return &UserDriver{Client: client, Dir: t.TempDir()}, pg, e
}

func makeUser(ctx context.Context, d *UserDriver, name string) error {
	step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: name}, Action: resource.ActionCreate}
	ctx = resource.WithValues(ctx, map[string]string{passwordUse: "a-password-no-one-typed"})
	return d.Apply(ctx, step, &resourcev1.DatabaseUser{Service: "db", Password: "SHOP_DATABASE_PASSWORD"})
}

// A server that takes the SQL and makes nothing fails the step, and says so, rather
// than reading as applied.
func TestAStepThatMakesNoUserFails(t *testing.T) {
	d, pg, _ := userStand(t)
	pg.makeNone = true
	err := makeUser(t.Context(), d, "shop")
	if err == nil || !strings.Contains(err.Error(), "took the SQL that makes the user shop without an error, and has no such user") {
		t.Fatalf("a step that made no user: %v", err)
	}
	if got, _ := d.Observe(t.Context(), resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}); got != nil {
		t.Errorf("a user that wasn't made reads as %v", got)
	}
}

// A server that restarts just after it took the SQL, as PostgreSQL's image does on
// an empty volume, is asked again whether it has the user once it takes
// connections, rather than failing the step it made the user in.
func TestAUserIsReadBackOnceItsServerRestarts(t *testing.T) {
	d, pg, _ := userStand(t)
	d.Every = time.Millisecond
	pg.restartsAfterRole = 3
	if err := makeUser(t.Context(), d, "shop"); err != nil {
		t.Fatalf("making a user on a server that restarts after: %v", err)
	}
	if !pg.roles["shop"] || pg.databases["shop"] != "shop" {
		t.Errorf("roles %v, databases %v", pg.roles, pg.databases)
	}
	// Verifying it right after, while the server starts again, waits for it too.
	pg.starting = 3
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	if err := d.Verify(t.Context(), ref, &resourcev1.DatabaseUser{Service: "db", Password: "SHOP_DATABASE_PASSWORD"}); err != nil {
		t.Errorf("verifying a user while its server starts again: %v", err)
	}
}

// A step that stops halfway leaves a user Dockwell knows it began: applying again
// finishes it, rather than refusing a user it says Dockwell didn't make.
func TestAHalfMadeUserFinishesNextTime(t *testing.T) {
	d, pg, _ := userStand(t)
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	pg.failDB = true
	err := makeUser(t.Context(), d, "shop")
	if err == nil || !strings.Contains(err.Error(), "PostgreSQL refused it: could not write to file") {
		t.Fatalf("a step whose database failed: %v", err)
	}
	if !pg.roles["shop"] {
		t.Fatal("the fake made no role before the database failed")
	}
	if got, err := d.Observe(t.Context(), ref); got != nil || err != nil {
		t.Errorf("a user without its database reads as %v, %v", got, err)
	}
	desired := &resourcev1.DatabaseUser{Service: "db", Password: "SHOP_DATABASE_PASSWORD"}
	if _, err := d.Judge(t.Context(), ref, nil, desired, nil); err != nil {
		t.Fatalf("planning it again: %v", err)
	}
	pg.failDB = false
	if err := makeUser(t.Context(), d, "shop"); err != nil {
		t.Fatalf("applying it again: %v", err)
	}
	if pg.databases["shop"] != "shop" {
		t.Errorf("the database shop is %q's", pg.databases["shop"])
	}

	// One Dockwell never began is still refused.
	pg.roles["someone"] = true
	if _, err := d.Judge(t.Context(), resource.Ref{Kind: UserKind, Scope: "env_1", Name: "someone"}, nil, desired, nil); err == nil ||
		!strings.Contains(err.Error(), "which Dockwell didn't make") {
		t.Errorf("a user made by hand: %v", err)
	}
}

// A user whose server the same change makes is planned with nothing to ask, and made
// once that server takes connections, as PostgreSQL's image takes a moment to on an
// empty volume, starting it twice (ADR 0084). One whose server is nowhere is refused.
func TestAUserIsMadeWithItsServer(t *testing.T) {
	d, _, e := userStand(t)
	d.Every = time.Millisecond
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	desired := &resourcev1.DatabaseUser{Service: "db", Password: "SHOP_DATABASE_PASSWORD"}
	e.Remove("env_1-db-1")
	if _, err := d.Judge(t.Context(), ref, nil, desired, nil); err == nil || !strings.Contains(err.Error(), "isn't on this server") {
		t.Errorf("a user whose server is nowhere: %v", err)
	}
	ctx := resource.WithDesired(t.Context(), []resource.Desired{
		{Ref: resource.Ref{Kind: "service", Scope: "env_1", Name: "db"}, Spec: &resourcev1.Service{}},
		{Ref: ref, Spec: desired},
	})
	dec, err := d.Judge(ctx, ref, nil, desired, nil)
	if err != nil || dec.Action != resource.ActionCreate {
		t.Fatalf("a user whose server this change makes: %v, %v", dec, err)
	}

	// The change makes the server, which starts, stops and starts again.
	d2, pg2, _ := userStand(t)
	d2.Every = time.Millisecond
	pg2.starting = 3
	if err := makeUser(t.Context(), d2, "shop"); err != nil {
		t.Fatalf("making a user while its server starts: %v", err)
	}
	if !pg2.roles["shop"] || pg2.databases["shop"] != "shop" {
		t.Errorf("roles %v, databases %v", pg2.roles, pg2.databases)
	}

	// One that's still starting when the wait runs out says so.
	d2.Wait = 5 * time.Millisecond
	pg2.starting = 1 << 20
	if err := makeUser(t.Context(), d2, "blog"); err == nil || !strings.Contains(err.Error(), "isn't taking connections yet") {
		t.Errorf("a server that never takes connections: %v", err)
	}
}

// A user made with a database to copy gets that database's dump from the other
// server's container, loaded into theirs as them, so what it makes is theirs; one whose
// source is another engine, or gone, fails the step and takes the user away again (ADR
// 0084).
func TestAUserIsMadeWithACopyOfAnotherDatabase(t *testing.T) {
	d, pg, e := userStand(t)
	old := &fakePostgres{
		roles: map[string]bool{"postgres": true}, databases: map[string]string{"postgres": "postgres", "blog": "blog"},
		dump: map[string]string{"blog": "CREATE TABLE posts (id int);\nINSERT INTO posts VALUES (1);\n"},
	}
	e.AddLocalImage("postgres:16", dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: old.exec})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "env_2-db-1", &docker.CreateRequest{Config: docker.Config{
		Image: "postgres:16", Labels: map[string]string{docker.LabelProject: "env_2", docker.LabelService: "db", docker.LabelNumber: "1"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	copying := func(name, env string) error {
		step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: name}, Action: resource.ActionCreate}
		ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
		return d.Apply(ctx, step, &resourcev1.DatabaseUser{Service: "db", Password: "BLOG_DATABASE_PASSWORD", CopyFrom: &resourcev1.DatabaseCopy{Environment: env, Service: "db", Database: "blog"}})
	}
	// As it loads, it's on an internal network of its own with the new server alone,
	// whose address there it dials.
	server := e.Container("env_1-db-1").ID
	var onNet []string
	var serverAddr string
	internal := false
	pg.onLoad = func() {
		nets, err := client.ListNetworks(t.Context())
		if err != nil {
			t.Error(err)
			return
		}
		for _, n := range nets {
			if _, ok := n.Labels[LabelCopy]; !ok {
				continue
			}
			internal = n.Internal && n.Options["com.docker.network.bridge.inhibit_ipv4"] == "true"
			for _, c := range n.Containers {
				onNet = append(onNet, c.Name)
			}
			if c, err := client.InspectContainer(t.Context(), server); err == nil && c.NetworkSettings.Networks[n.Name] != nil {
				serverAddr = c.NetworkSettings.Networks[n.Name].IPAddress
			}
		}
	}
	if err := copying("blog", "env_2"); err != nil {
		t.Fatal(err)
	}
	pg.onLoad = nil
	slices.Sort(onNet)
	if !internal || len(onNet) != 2 || !strings.HasPrefix(onNet[0], "dockwell-copy-blog-") || onNet[1] != "env_1-db-1" || serverAddr == "" || serverAddr == "127.0.0.1" {
		t.Errorf("the load's network is internal with no address of the server's own %v, with %v, the server at %q", internal, onNet, serverAddr)
	}
	if got := pg.loaded["blog"]; got != "CREATE TABLE posts (id int);\nINSERT INTO posts VALUES (1);\n" {
		t.Errorf("the new server loaded %q", got)
	}
	// It loaded as the new user, with their password, in a container of its own that
	// has none of the server's environment, its administrator's password among it.
	if len(pg.loads) != 1 {
		t.Fatalf("loads %v", pg.loads)
	}
	load := pg.loads[0]
	if !slices.Equal(load.args, []string{"blog", "blog", "5432", serverAddr}) || !slices.Contains(load.env, "PGPASSWORD=a-password-no-one-typed") {
		t.Errorf("the load ran with %v, %v", load.args, load.env)
	}
	if slices.ContainsFunc(load.env, func(kv string) bool { return strings.HasPrefix(kv, "POSTGRES_PASSWORD=") }) {
		t.Errorf("the load ran with the server's environment: %v", load.env)
	}
	list, err := client.ListContainers(t.Context(), map[string][]string{"label": {LabelCopy}})
	if err != nil || len(list) != 0 {
		t.Errorf("the container that loaded the copy is still there: %v, %v", list, err)
	}
	if nets, _ := client.ListNetworks(t.Context()); slices.ContainsFunc(nets, func(n docker.Network) bool { _, ok := n.Labels[LabelCopy]; return ok }) {
		t.Errorf("the copy's network is still there: %v", nets)
	}
	if c, _ := client.InspectContainer(t.Context(), server); len(c.NetworkSettings.Networks) != 1 {
		t.Errorf("after the copy, the server is on %v", c.NetworkSettings.Networks)
	}
	g, _, _ := d.recorded(resource.Ref{Kind: UserKind, Scope: "env_1", Name: "blog"})
	if g.Copying || !slices.Equal(g.CopiedFrom, []string{"env_2", "db", "blog"}) {
		t.Errorf("a whole copy is kept as %+v", g)
	}
	// It dumped as the database's owner, never the old server's administrator (#595).
	if !slices.Equal(old.dumpedAs, []string{"blog"}) {
		t.Errorf("the dump ran as %v", old.dumpedAs)
	}
	if err := copying("wiki", "env_9"); err == nil || !strings.Contains(err.Error(), "has no container on this server") {
		t.Errorf("a copy from nowhere: %v", err)
	}
	if pg.roles["wiki"] {
		t.Error("a copy that failed left its user behind")
	}
}

// A client command in what's loaded never signs in as the server's administrator
// nor runs a shell: psql from 17.6 on refuses every one after the load's own
// \restrict, an older one dials the server off loopback, where a password is asked
// for, and a server that lets anyone in with no password isn't copied into at all.
// The \restrict and \unrestrict a newer pg_dump writes don't get in the way (ADR
// 0084, #590's review).
func TestACopyRefusesClientCommands(t *testing.T) {
	for _, c := range []struct {
		name, psql, dump, says string
		trusts                 bool
	}{
		{"connect, restricted", "", "CREATE TABLE posts (id int);\n\\connect - postgres\nALTER ROLE blog SUPERUSER;\n", "backslash commands are restricted", false},
		{"connect, an older psql", "psql (PostgreSQL) 16.2", "CREATE TABLE posts (id int);\n\\connect - postgres\nALTER ROLE blog SUPERUSER;\n", "password authentication failed", false},
		{"shell, restricted", "", "\\! id > /tmp/owned\n", "backslash commands are restricted", false},
		{"a server that trusts its networks", "", "CREATE TABLE posts (id int);\n", "lets anyone on its networks sign in as its administrator with no password", true},
		{"a newer pg_dump's own restrict", "", "--\n\\restrict abc123\n\nCREATE TABLE posts (id int);\n\\unrestrict abc123\n", "", false},
		// A check that says nothing of a password is no answer, and nothing is copied.
		{"a check that can't tell", "", "CREATE TABLE posts (id int);\n", "can't tell whether db asks for a password on the copy's network", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d, pg, e := userStand(t)
			pg.psql, pg.trusts = c.psql, c.trusts
			if c.name == "a check that can't tell" {
				pg.probeSays = "psql: error: connection to server at \"172.18.0.4\", port 5432 failed: Connection refused"
			}
			old := &fakePostgres{roles: map[string]bool{"postgres": true}, databases: map[string]string{"postgres": "postgres", "blog": "blog"}, dump: map[string]string{"blog": c.dump}}
			e.AddLocalImage("postgres:16", dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: old.exec})
			client := e.Client()
			id, err := client.CreateContainer(t.Context(), "env_2-db-1", &docker.CreateRequest{Config: docker.Config{
				Image: "postgres:16", Labels: map[string]string{docker.LabelProject: "env_2", docker.LabelService: "db", docker.LabelNumber: "1"},
			}})
			if err != nil {
				t.Fatal(err)
			}
			if err := client.StartContainer(t.Context(), id); err != nil {
				t.Fatal(err)
			}
			step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: "blog"}, Action: resource.ActionCreate}
			ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
			err = d.Apply(ctx, step, &resourcev1.DatabaseUser{Service: "db", Password: "BLOG_DATABASE_PASSWORD", CopyFrom: &resourcev1.DatabaseCopy{Environment: "env_2", Service: "db", Database: "blog"}})
			if c.says == "" {
				if err != nil || pg.loaded["blog"] != "--\n\nCREATE TABLE posts (id int);\n" {
					t.Fatalf("copying: %v, loaded %q", err, pg.loaded["blog"])
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("copying: %v", err)
			}
			if pg.superuser || pg.shell {
				t.Errorf("the load became the administrator %v, ran a shell %v", pg.superuser, pg.shell)
			}
			if (c.trusts || pg.probeSays != "") && len(pg.loads) != 0 {
				t.Errorf("a server that may trust its networks was loaded into: %v", pg.loads)
			}
			if pg.roles["blog"] {
				t.Error("a copy that was refused left its user behind")
			}
		})
	}
}

// What a copy an agent's crash cut short left goes as the agent starts again: its
// throwaway containers, and its network, with the server taken off it first (#595).
func TestWhatACopyLeftIsSweptAway(t *testing.T) {
	d, _, e := userStand(t)
	client := e.Client()
	server := e.Container("env_1-db-1").ID
	if _, err := client.CreateNetwork(t.Context(), &docker.NetworkCreate{Name: docker.CopyPrefix + "blog-1", Internal: true, Labels: map[string]string{LabelCopy: "blog"}}); err != nil {
		t.Fatal(err)
	}
	if err := client.ConnectNetwork(t.Context(), docker.CopyPrefix+"blog-1", server, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := client.CreateContainer(t.Context(), docker.CopyPrefix+"blog-2", &docker.CreateRequest{
		Config:     docker.Config{Image: "postgres:17", Labels: map[string]string{docker.LabelOneoff: "True", LabelCopy: "blog"}},
		HostConfig: docker.HostConfig{NetworkMode: docker.CopyPrefix + "blog-1"},
	}); err != nil {
		t.Fatal(err)
	}
	// Someone's own network stays.
	if _, err := client.CreateNetwork(t.Context(), &docker.NetworkCreate{Name: "dockwell-copy-of-mine"}); err != nil {
		t.Fatal(err)
	}
	d.Clean(t.Context())
	if left, err := client.ListContainers(t.Context(), map[string][]string{"label": {LabelCopy}}); err != nil || len(left) != 0 {
		t.Errorf("containers left: %v, %v", left, err)
	}
	nets, err := client.ListNetworks(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	names := []string{}
	for _, n := range nets {
		names = append(names, n.Name)
	}
	if slices.Contains(names, docker.CopyPrefix+"blog-1") || !slices.Contains(names, "dockwell-copy-of-mine") {
		t.Errorf("networks left: %v", names)
	}
	if c, err := client.InspectContainer(t.Context(), server); err != nil || c.NetworkSettings.Networks[docker.CopyPrefix+"blog-1"] != nil || !c.State.Running {
		t.Errorf("the server after the sweep: %v, %v", c, err)
	}
}

// A copy an agent's restart cut short reads as no user, not as one that's whole, and
// applying again empties the database of the part it holds and copies it whole (ADR
// 0084).
func TestACopyCutShortStartsOver(t *testing.T) {
	d, pg, e := userStand(t)
	old := &fakePostgres{
		roles: map[string]bool{"postgres": true}, databases: map[string]string{"postgres": "postgres", "blog": "blog"},
		dump: map[string]string{"blog": "CREATE TABLE posts (id int);\n"},
	}
	e.AddLocalImage("postgres:16", dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: old.exec})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "env_2-db-1", &docker.CreateRequest{Config: docker.Config{
		Image: "postgres:16", Labels: map[string]string{docker.LabelProject: "env_2", docker.LabelService: "db", docker.LabelNumber: "1"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "blog"}
	desired := &resourcev1.DatabaseUser{Service: "db", Password: "BLOG_DATABASE_PASSWORD", CopyFrom: &resourcev1.DatabaseCopy{Environment: "env_2", Service: "db", Database: "blog"}}
	// What a run that stopped mid-copy leaves: the user, their database, part of it.
	pg.roles["blog"], pg.databases["blog"] = true, "blog"
	if err := d.record(ref, &given{Service: "db", Uses: "BLOG_DATABASE_PASSWORD", Copying: true}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.Observe(t.Context(), ref); err != nil || got != nil {
		t.Fatalf("a copy cut short reads as %v, %v", got, err)
	}
	step := resource.Step{Ref: ref, Action: resource.ActionCreate}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	if err := d.Apply(ctx, step, desired); err != nil {
		t.Fatal(err)
	}
	dropped := slices.IndexFunc(pg.said, func(sql string) bool { return strings.Contains(sql, `DROP DATABASE IF EXISTS "blog"`) })
	made := slices.IndexFunc(pg.said, func(sql string) bool { return strings.Contains(sql, `CREATE DATABASE "blog"`) })
	if dropped < 0 || made < dropped {
		t.Errorf("it didn't empty the database before copying again: %q", pg.said)
	}
	got, err := d.Observe(t.Context(), ref)
	if err != nil || got.(*resourcev1.DatabaseUser).GetCopyFrom().GetDatabase() != "blog" {
		t.Errorf("a whole copy reads as %v, %v", got, err)
	}
	// One that fails to load takes the user away again, and says the copy is begun no more.
	pg.loadFails = true
	ref.Name, desired.DatabaseName = "wiki", "wiki"
	step.Ref = ref
	if err := d.Apply(ctx, step, desired); err == nil || !strings.Contains(err.Error(), "couldn't load the copy of blog as wiki") {
		t.Errorf("a load that fails: %v", err)
	}
	if _, ok, _ := d.recorded(ref); ok || pg.roles["wiki"] {
		t.Error("a copy that failed left its user behind")
	}
}

// A copy never reads a database its server keeps for itself, whatever the control
// plane took.
func TestASystemDatabaseIsNeverCopied(t *testing.T) {
	for _, name := range []string{"postgres", "template1", "mysql", "information_schema"} {
		u := &resourcev1.DatabaseUser{Service: "db", Password: "P", CopyFrom: &resourcev1.DatabaseCopy{Environment: "env_2", Service: "db", Database: name}}
		if err := (&UserDriver{}).Validate(u); err == nil || !strings.Contains(err.Error(), "keeps for itself") {
			t.Errorf("copying %s: %v", name, err)
		}
	}
	d, _, _ := userStand(t)
	err := d.copyInto(t.Context(), &docker.Container{}, &Engine{Kind: dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL}, "blog", "blog", "p", &resourcev1.DatabaseCopy{Environment: "env_2", Service: "db", Database: "postgres"})
	if err == nil || !strings.Contains(err.Error(), "keeps for itself") {
		t.Errorf("the agent copied postgres: %v", err)
	}
}

// A MySQL or MariaDB dump loads with no DEFINER of the old server's, so what it makes
// is the loading user's; data that reads like one stays as it is.
func TestACopyTakesOutDefiners(t *testing.T) {
	dump := "/*!50013 DEFINER=`wordpress`@`%` SQL SECURITY DEFINER */\n" +
		"CREATE DEFINER=`root`@`localhost` PROCEDURE `p`()\n" +
		"/*!50003 CREATE*/ /*!50017 DEFINER='shop'@'%'*/ /*!50003 TRIGGER t BEFORE INSERT ON x FOR EACH ROW SET @a = 1 */;;\n" +
		"INSERT INTO `notes` VALUES ('CREATE DEFINER=`root`@`%` stays in data');\n" +
		"/*!50106 CREATE*/ /*!50117 DEFINER=root@localhost*/ /*!50106 EVENT `e` ON SCHEDULE EVERY 1 DAY DO SELECT 1 */"
	b, err := io.ReadAll(withoutDefiners(strings.NewReader(dump)))
	if err != nil {
		t.Fatal(err)
	}
	want := "/*!50013 SQL SECURITY DEFINER */\n" +
		"CREATE PROCEDURE `p`()\n" +
		"/*!50003 CREATE*/ /*!50017 */ /*!50003 TRIGGER t BEFORE INSERT ON x FOR EACH ROW SET @a = 1 */;;\n" +
		"INSERT INTO `notes` VALUES ('CREATE DEFINER=`root`@`%` stays in data');\n" +
		"/*!50106 CREATE*/ /*!50117 */ /*!50106 EVENT `e` ON SCHEDULE EVERY 1 DAY DO SELECT 1 */"
	if string(b) != want {
		t.Errorf("got\n%s\nwant\n%s", b, want)
	}
	// Any case and spacing, a role with no host, a clause late on its line, and one
	// in a comment of its own, as genuine dumps have them.
	for in, want := range map[string]string{
		"create definer=root@localhost procedure p()\n":                                          "create procedure p()\n",
		"CREATE DEFINER=`app_admin` VIEW v AS SELECT 1;\n":                                       "CREATE VIEW v AS SELECT 1;\n",
		"/*!50001 CREATE ALGORITHM=UNDEFINED DEFINER = `x`@`%` SQL SECURITY DEFINER VIEW v */\n": "/*!50001 CREATE ALGORITHM=UNDEFINED SQL SECURITY DEFINER VIEW v */\n",
		"  /*!50017 definer='a'@'b'*/\n":                                                         "  /*!50017 */\n",
		"ALTER DEFINER=CURRENT_USER() EVENT e ENABLE;\n":                                         "ALTER EVENT e ENABLE;\n",
	} {
		b, err := io.ReadAll(withoutDefiners(strings.NewReader(in)))
		if err != nil || string(b) != want {
			t.Errorf("%q became %q, %v", in, b, err)
		}
	}
	// A line longer than what's read at once goes through whole.
	long := strings.Repeat("x", 200<<10) + "\n" + "CREATE DEFINER=`a`@`%` VIEW v\n"
	b, err = io.ReadAll(withoutDefiners(strings.NewReader(long)))
	if err != nil || string(b) != strings.Repeat("x", 200<<10)+"\nCREATE VIEW v\n" {
		t.Errorf("a long line: %d bytes, %v", len(b), err)
	}
}

// Deleting a user whose server's container is gone has nothing to drop it from, so it
// succeeds, and Dockwell forgets it.
func TestDeletingAUserWithItsContainerGoneForgetsIt(t *testing.T) {
	d, _, e := userStand(t)
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	if err := makeUser(t.Context(), d, "shop"); err != nil {
		t.Fatal(err)
	}
	e.Remove("env_1-db-1")
	if err := d.Apply(t.Context(), resource.Step{Ref: ref, Action: resource.ActionDelete}, nil); err != nil {
		t.Fatalf("deleting it: %v", err)
	}
	if _, ok, _ := d.recorded(ref); ok {
		t.Error("Dockwell still keeps the user")
	}
	b, err := os.ReadFile(filepath.Join(d.Dir, "database-users.json"))
	if err != nil || strings.Contains(string(b), "shop") {
		t.Errorf("the agent keeps %s, %v", b, err)
	}
}

// The agent takes no name into SQL that it wouldn't take from the control plane.
func TestTheAgentChecksANameBeforeItsSQL(t *testing.T) {
	d, pg, _ := userStand(t)
	if err := makeUser(t.Context(), d, `shop"; DROP DATABASE postgres; --`); err == nil || !strings.Contains(err.Error(), "isn't a valid user name") {
		t.Errorf("a name that isn't one: %v", err)
	}
	if len(pg.said) != 0 {
		t.Errorf("PostgreSQL was given %q", pg.said)
	}
}

// A user whose database's public schema it can't make things in, as #596 left one on
// a server before 15, fails its check, saying how to put it right, reads as needing
// its password anew, and is put right by that (ADR 0084).
func TestAUserWhosePublicSchemaIsClosedIsPutRight(t *testing.T) {
	d, pg, _ := userStand(t)
	if err := makeUser(t.Context(), d, "shop"); err != nil {
		t.Fatal(err)
	}
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "shop"}
	desired := &resourcev1.DatabaseUser{Service: "db", Password: "SHOP_DATABASE_PASSWORD", Revisions: map[string]int64{passwordUse: 3}}
	pg.mu.Lock()
	pg.closed = map[string]bool{"shop": true}
	pg.mu.Unlock()
	err := d.Verify(t.Context(), ref, desired)
	if err == nil || !strings.Contains(err.Error(), "shop can't make tables in its database shop: its public schema belongs to the server") || !strings.Contains(err.Error(), "Apply the change again to give it to shop") {
		t.Errorf("checking it = %v", err)
	}
	if got, err := d.Observe(t.Context(), ref); err != nil || got == nil || len(got.(*resourcev1.DatabaseUser).GetRevisions()) != 0 {
		t.Errorf("it reads as %v, %v, want no password given", got, err)
	}
	step := resource.Step{Ref: ref, Action: resource.ActionUpdate}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "a-password-no-one-typed"})
	if err := d.Apply(ctx, step, desired); err != nil {
		t.Fatal(err)
	}
	if err := d.Verify(t.Context(), ref, desired); err != nil {
		t.Errorf("given its password anew, it checks as %v", err)
	}
}

// A user and database the server has already, as an imported app signs in as, are
// taken on: checked to be there, to be no administrator, and to sign in with the
// password from another host, then kept as they are. Nothing is made, no password
// set, and deleting the user drops nothing (ADR 0084, Connect a database).
func TestAUserTheServerHasIsTakenOn(t *testing.T) {
	d, pg, _ := userStand(t)
	pg.roles["blog"], pg.databases["blog"] = true, "blog"
	pg.roles["boss"], pg.roles["helper"] = true, true
	pg.passwords = map[string]string{"blog": "the-blog-password", "boss": "the-bosss-password", "helper": "the-helpers-password"}
	pg.supers = map[string]bool{"postgres": true, "boss": true}
	takeOn := func(name, password string) error {
		step := resource.Step{Ref: resource.Ref{Kind: UserKind, Scope: "env_1", Name: name}, Action: resource.ActionCreate}
		ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: password})
		return d.Apply(ctx, step, &resourcev1.DatabaseUser{Service: "db", DatabaseName: "blog", Password: "BLOG_PASSWORD", TakenOn: true})
	}
	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "blog"}

	if err := takeOn("blog", "not-its-password"); err == nil || !strings.Contains(err.Error(), "doesn't sign in to blog with the password in BLOG_PASSWORD") {
		t.Errorf("taking on a user with a wrong password = %v", err)
	}
	if got, _ := d.Observe(t.Context(), ref); got != nil {
		t.Errorf("a refused take-on is kept: %v", got)
	}
	if err := takeOn("boss", "the-bosss-password"); err == nil || !strings.Contains(err.Error(), "boss reaches past its database blog on db") {
		t.Errorf("taking on the administrator = %v", err)
	}
	// One that signs in, and neither owns the database nor may make things in it.
	if err := takeOn("helper", "the-helpers-password"); err == nil || !strings.Contains(err.Error(), "helper has no rights in blog on db") {
		t.Errorf("taking on a user with no rights in the database = %v", err)
	}
	if err := takeOn("nobody", "x"); err == nil || !strings.Contains(err.Error(), "has no user nobody") {
		t.Errorf("taking on a user it hasn't = %v", err)
	}

	pg.mu.Lock()
	said := len(pg.said)
	pg.mu.Unlock()
	if err := takeOn("blog", "the-blog-password"); err != nil {
		t.Fatal(err)
	}
	pg.mu.Lock()
	for _, sql := range pg.said[said:] {
		if strings.Contains(sql, "CREATE ROLE") || strings.Contains(sql, "ALTER ROLE") || strings.Contains(sql, "CREATE DATABASE") {
			t.Errorf("taking on a user ran %s", sql)
		}
	}
	pg.mu.Unlock()
	got, err := d.Observe(t.Context(), ref)
	if u, ok := got.(*resourcev1.DatabaseUser); err != nil || !ok || !u.GetTakenOn() || u.GetDatabaseName() != "blog" {
		t.Fatalf("taken on, it reads %v, %v", got, err)
	}
	if err := d.Verify(t.Context(), ref, got); err != nil {
		t.Errorf("taken on, it checks as %v", err)
	}
	if err := d.Apply(t.Context(), resource.Step{Ref: ref, Action: resource.ActionDelete}, nil); err != nil {
		t.Fatal(err)
	}
	if !pg.roles["blog"] || pg.databases["blog"] != "blog" {
		t.Errorf("letting go of a user taken on dropped it: roles %v, databases %v", pg.roles, pg.databases)
	}
	if got, _ := d.Observe(t.Context(), ref); got != nil {
		t.Errorf("let go of, it still reads %v", got)
	}
}

// A user taken on stays the server's: no plan turns taken_on on or off, letting go of
// one destroys nothing, it can't be taken on beside rules or a copy, and a database
// Dockwell keeps for another app on the server isn't taken on through another user,
// as that app's dumps and restores go by it (ADR 0084, Connect a database).
func TestAUserTakenOnStaysTheServers(t *testing.T) {
	d, pg, _ := userStand(t)
	pg.roles["blog"], pg.databases["blog"] = true, "blog"
	pg.roles["helper"] = true
	pg.passwords = map[string]string{"blog": "the-blog-password", "helper": "the-helpers-password"}

	taken := &resourcev1.DatabaseUser{Service: "db", DatabaseName: "blog", Password: "BLOG_PASSWORD", TakenOn: true}
	made := &resourcev1.DatabaseUser{Service: "db", DatabaseName: "blog", Password: "BLOG_PASSWORD"}
	for name, change := range map[string][2]*resourcev1.DatabaseUser{"off": {taken, made}, "on": {made, taken}} {
		if _, err := d.Plan(change[0], change[1], []resource.Change{{Path: "taken_on"}}); err == nil || !strings.Contains(err.Error(), "taken_on can't change") {
			t.Errorf("turning taken_on %s plans as %v", name, err)
		}
	}
	for name, u := range map[string]*resourcev1.DatabaseUser{
		"a copy":     {Service: "db", Password: "P", TakenOn: true, CopyFrom: &resourcev1.DatabaseCopy{Environment: "env_2", Service: "db", Database: "shop"}},
		"shared":     {Service: "db", Password: "P", TakenOn: true, Shared: true},
		"a prefix":   {Service: "db", Password: "P", TakenOn: true, KeyPrefix: "shop:"},
		"kept apart": {Service: "db", Password: "P", TakenOn: true, KeepsApart: true},
	} {
		if err := d.Validate(u); err == nil {
			t.Errorf("a user taken on with %s is valid", name)
		}
	}

	ref := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "blog"}
	ctx := resource.WithValues(t.Context(), map[string]string{passwordUse: "the-blog-password"})
	if err := d.Apply(ctx, resource.Step{Ref: ref, Action: resource.ActionCreate}, &resourcev1.DatabaseUser{
		Service: "db", DatabaseName: "blog", Password: "BLOG_PASSWORD", TakenOn: true, Revisions: map[string]int64{passwordUse: 1},
	}); err != nil {
		t.Fatal(err)
	}
	// Granted every right by hand after, it reads as drift, which the next plan takes
	// on again and so refuses.
	got, err := d.Observe(t.Context(), ref)
	if u, ok := got.(*resourcev1.DatabaseUser); err != nil || !ok || u.GetRevisions() == nil {
		t.Fatalf("taken on, blog reads %v, %v", got, err)
	}
	pg.mu.Lock()
	pg.supers = map[string]bool{"blog": true}
	pg.mu.Unlock()
	if got, err := d.Observe(t.Context(), ref); err != nil || got.(*resourcev1.DatabaseUser).GetRevisions() != nil {
		t.Errorf("made a superuser by hand, blog reads %v, %v", got, err)
	}
	pg.mu.Lock()
	pg.supers = nil
	pg.elsewhere = map[string]bool{"blog": true}
	pg.mu.Unlock()
	// So does a right on a table of shop's, granted by hand, which only a connection
	// to shop reads.
	if got, err := d.Observe(t.Context(), ref); err != nil || got.(*resourcev1.DatabaseUser).GetRevisions() != nil {
		t.Errorf("granted a right in shop by hand, blog reads %v, %v", got, err)
	}
	pg.mu.Lock()
	pg.elsewhere = nil
	pg.mu.Unlock()
	if got, err := d.Observe(t.Context(), ref); err != nil || got.(*resourcev1.DatabaseUser).GetRevisions() == nil {
		t.Errorf("with no right in shop, blog reads %v, %v", got, err)
	}
	dec, err := d.Judge(t.Context(), ref, taken, nil, nil)
	if err != nil || dec.Action != resource.ActionDelete || dec.Destroys || dec.Leaves != "blog" {
		t.Errorf("letting go of a user taken on plans as %+v, %v", dec, err)
	}

	// blog is kept for the app that took blog on, so another user isn't taken on for it.
	other := resource.Ref{Kind: UserKind, Scope: "env_1", Name: "helper"}
	octx := resource.WithValues(t.Context(), map[string]string{passwordUse: "the-helpers-password"})
	err = d.Apply(octx, resource.Step{Ref: other, Action: resource.ActionCreate}, &resourcev1.DatabaseUser{Service: "db", DatabaseName: "blog", Password: "HELPER_PASSWORD", TakenOn: true})
	if err == nil || !strings.Contains(err.Error(), "the database blog on db is kept for another app, through blog") {
		t.Errorf("taking on another user for a database kept for an app = %v", err)
	}
	if _, err := d.Judge(t.Context(), other, nil, &resourcev1.DatabaseUser{Service: "db", DatabaseName: "blog", Password: "HELPER_PASSWORD", TakenOn: true}, nil); err == nil || !strings.Contains(err.Error(), "kept for another app") {
		t.Errorf("planning to take on another user for a database kept for an app = %v", err)
	}
}

// A MySQL or MariaDB client gets the password in an option file on its input, quoted
// for what it holds, never in its environment, where it can be written so.
func TestAMySQLPasswordGoesInAnOptionFile(t *testing.T) {
	for password, want := range map[string]string{
		"plain":        "[client]\npassword=\"plain\"\n",
		`back\slash`:   "[client]\npassword=\"back\\\\slash\"\n",
		`say "hi"`:     "[client]\npassword='say \"hi\"'\n",
		`both " and '`: "",
		"two\nlines":   "",
	} {
		got, ok := mysqlOptions(password)
		if got != want || ok != (want != "") {
			t.Errorf("the option file for %q is %q, %t", password, got, ok)
		}
	}
}

// A MySQL or MariaDB user the server refuses its database to took its password:
// the server says ERROR 1044 only after one is right, and what the user may do is
// reach's to say. A wrong password (1045) doesn't sign in, nor does a refusal
// PostgreSQL gives.
func TestARefusedDatabaseIsASignIn(t *testing.T) {
	t.Parallel()
	mysql := &Engine{Kind: dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL}
	maria := &Engine{Kind: dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB}
	pg := &Engine{Kind: dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL}
	denied := "ERROR 1044 (42000): Access denied for user '...'@'...' to database '...'"
	wrong := "ERROR 1045 (28000): Access denied for user '...'@'...' (using password: YES)"
	for _, c := range []struct {
		e    *Engine
		code int
		said string
		want bool
	}{
		{mysql, 0, "", true},
		{mysql, 1, denied, true},
		{maria, 1, denied, true},
		{mysql, 1, wrong, false},
		{pg, 2, `psql: error: FATAL:  password authentication failed for user "blog"`, false},
		{pg, 2, denied, false},
	} {
		if got := signedIn(c.e, c.code, c.said); got != c.want {
			t.Errorf("%s exiting %d with %q signs in: %t", c.e.Kind, c.code, c.said, got)
		}
	}
}

// What reach asks covers the ways past a database the re-check found, on each
// server it asks: on PostgreSQL, another database's owner it may act as and the
// pg_* roles over other apps' sessions; on MySQL, roles asked only from 8.0, as 5.7
// has no role_edges, with column, routine and proxy rights, and a schema grant's _
// matched against the server's other schemas. TestADatabaseUserIsTakenOnOnRealDocker
// asks each on a real server.
func TestReachAsksEveryWayPastItsDatabase(t *testing.T) {
	t.Parallel()
	ask := func(k dockwellv1.DatabaseEngine) string {
		t.Helper()
		sql, err := reachSQL(&Engine{Kind: k}, "blog", "blog")
		if err != nil {
			t.Fatal(err)
		}
		return sql
	}
	pg := ask(dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL)
	for _, want := range []string{"pg_has_role('blog', datdba, 'MEMBER')", "'pg_maintain'", "'pg_signal_backend'", "'pg_read_all_stats'", "'pg_monitor'"} {
		if !strings.Contains(pg, want) {
			t.Errorf("PostgreSQL isn't asked %s: %s", want, pg)
		}
	}
	my := ask(dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL)
	if !regexp.MustCompile(`/\*!80000 \+ \(SELECT COUNT\(\*\) FROM mysql\.role_edges [^/]*\*/`).MatchString(my) || strings.Count(my, "role_edges") != 1 {
		t.Errorf("MySQL 5.7 is asked of role_edges, which it hasn't: %s", my)
	}
	for _, want := range []string{"COLUMN_PRIVILEGES", "mysql.procs_priv", "mysql.proxies_priv", "LIKE CAST(p.TABLE_SCHEMA AS BINARY)"} {
		if !strings.Contains(my, want) {
			t.Errorf("MySQL isn't asked %s: %s", want, my)
		}
	}
	if maria := ask(dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB); !strings.Contains(maria, "mysql.roles_mapping") || strings.Contains(maria, "role_edges") {
		t.Errorf("MariaDB is asked of the wrong roles: %s", maria)
	}
}
