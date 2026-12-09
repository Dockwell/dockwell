// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
)

// A database that doesn't answer costs its own row, within readWait, and not the
// others'.
func TestADatabaseThatHangsCostsItsOwnRow(t *testing.T) {
	was := readWait
	readWait = 200 * time.Millisecond
	t.Cleanup(func() { readWait = was })

	e := dockertest.New(t)
	e.AddLocalImage("postgres:17", dockertest.Image{Config: docker.Config{Cmd: []string{"postgres"}}, Exec: func(dockertest.Exec) int {
		time.Sleep(2 * time.Second)
		return 0
	}})
	e.AddLocalImage("redis:7", dockertest.Image{Config: docker.Config{Cmd: []string{"redis-server"}}, Exec: func(x dockertest.Exec) int {
		_, _ = x.Stdout.Write([]byte("redis_version:7.4.1\r\nconnected_clients:3\r\n"))
		return 0
	}})
	client := e.Client()
	for _, s := range []struct{ name, image string }{{"db", "postgres:17"}, {"cache", "redis:7"}} {
		id, err := client.CreateContainer(t.Context(), "env_1-"+s.name+"-1", &docker.CreateRequest{Config: docker.Config{
			Image: s.image, Labels: map[string]string{docker.LabelProject: "env_1", docker.LabelService: s.name, docker.LabelNumber: "1"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if err := client.StartContainer(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}

	started := time.Now()
	got, err := Reader{Client: client}.Read(t.Context(), &agentv1.DatabaseCall{Databases: []*agentv1.DatabaseAsked{
		{Service: &dockwellv1.ResourceRef{Kind: "service", Scope: "env_1", Name: "db"}, Engine: dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL},
		{Service: &dockwellv1.ResourceRef{Kind: "service", Scope: "env_1", Name: "cache"}, Engine: dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > time.Second {
		t.Errorf("reading took %s, past what one database gets", took)
	}
	if why := got.GetReadings()[0].GetUnread(); !strings.Contains(why, "PostgreSQL didn't answer within") {
		t.Errorf("the database that hangs reads as %q", why)
	}
	if r := got.GetReadings()[1]; r.GetUnread() != "" || r.GetVersion() != "7.4.1" || r.GetConnections() != 2 {
		t.Errorf("the one beside it reads %v", r)
	}
}

// Each tool runs under timeout, which ends it within what the reading waits however
// its connection and statements go: their limits alone add up past it, as a slow
// connect and a slow statement come one after the other. Each engine's own limits
// are shorter still, so its own words come first.
func TestEachEngineGivesUpBeforeTheReading(t *testing.T) {
	outer := regexp.MustCompile(`exec timeout (\d+) `)
	for _, c := range []struct {
		engine dockwellv1.DatabaseEngine
		limits map[string]time.Duration
	}{
		{dockwellv1.DatabaseEngine_DATABASE_ENGINE_POSTGRESQL, map[string]time.Duration{`statement_timeout=(\d+)`: time.Millisecond, `PGCONNECT_TIMEOUT=(\d+)`: time.Second}},
		{dockwellv1.DatabaseEngine_DATABASE_ENGINE_MYSQL, map[string]time.Duration{`max_execution_time = (\d+)`: time.Millisecond, `--connect-timeout=(\d+)`: time.Second}},
		{dockwellv1.DatabaseEngine_DATABASE_ENGINE_MARIADB, map[string]time.Duration{`max_statement_time = (\d+)`: time.Second, `--connect-timeout=(\d+)`: time.Second}},
		{dockwellv1.DatabaseEngine_DATABASE_ENGINE_REDIS, nil},
		{dockwellv1.DatabaseEngine_DATABASE_ENGINE_VALKEY, nil},
	} {
		cmd, sql := Of(c.engine).reading(0)
		said := strings.Join(cmd, " ") + "\n" + sql
		m := outer.FindStringSubmatch(said)
		if m == nil {
			t.Errorf("%s reads with no timeout around its tool: %q", c.engine, cmd)
			continue
		}
		n, _ := strconv.Atoi(m[1])
		total := time.Duration(n) * time.Second
		if total != clientWait || total >= readWait {
			t.Errorf("%s's tool runs for %s at most, which isn't within the reading's %s", c.engine, total, readWait)
		}
		for limit, unit := range c.limits {
			m := regexp.MustCompile(limit).FindStringSubmatch(said)
			if m == nil {
				t.Errorf("%s reads with no %s", c.engine, limit)
				continue
			}
			n, _ := strconv.Atoi(m[1])
			if got := time.Duration(n) * unit; got <= 0 || got >= total {
				t.Errorf("%s gives up after %s by %s, which isn't before its tool's %s", c.engine, got, limit, total)
			}
		}
	}
}

// timeout ending a tool reads as a database that didn't answer, as coreutils and
// busybox each say it.
func TestAToolTimeoutEndsSaysItDidntAnswer(t *testing.T) {
	for _, code := range []int{124, 143} {
		e := dockertest.New(t)
		e.AddLocalImage("redis:7", dockertest.Image{Config: docker.Config{Cmd: []string{"redis-server"}}, Exec: func(dockertest.Exec) int { return code }})
		client := e.Client()
		id, err := client.CreateContainer(t.Context(), "c-redis", &docker.CreateRequest{Config: docker.Config{Image: "redis:7"}})
		if err != nil {
			t.Fatal(err)
		}
		if err := client.StartContainer(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		eng := Recognise("redis:7")
		cmd, _ := eng.reading(0)
		_, err = Reader{Client: client}.ask(t.Context(), id, eng, cmd, "")
		if want := "Redis didn't answer within 7s"; err == nil || err.Error() != want {
			t.Errorf("a tool timeout ended with %d says %v, want %q", code, err, want)
		}
	}
}

func TestARefusedStatementSaysWhyInItsEnginesWords(t *testing.T) {
	e := dockertest.New(t)
	said := map[string]string{
		"postgres:17": "psql:<stdin>:1: NOTICE:  role \"x\" does not exist, skipping\npsql:<stdin>:2: ERROR:  shop has something outside its database shop, so nothing was dropped\nCONTEXT:  PL/pgSQL function inline_code_block line 1 at RAISE\n",
		"mysql:8.4":   "ERROR 1049 (42000) at line 3: Unknown database 'shopx'\n",
	}
	for image, stderr := range said {
		e.AddLocalImage(image, dockertest.Image{Config: docker.Config{Cmd: []string{"x"}}, Exec: func(x dockertest.Exec) int {
			_, _ = io.WriteString(x.Stderr, stderr)
			return 3
		}})
	}
	client := e.Client()
	for image, want := range map[string]string{
		"postgres:17": "PostgreSQL refused it: shop has something outside its database shop, so nothing was dropped",
		"mysql:8.4":   "MySQL refused it: Unknown database '...'",
	} {
		id, err := client.CreateContainer(t.Context(), "c-"+strings.Split(image, ":")[0], &docker.CreateRequest{Config: docker.Config{Image: image}})
		if err != nil {
			t.Fatal(err)
		}
		if err := client.StartContainer(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		eng := Recognise(image)
		cmd, _ := eng.reading(0)
		_, err = Reader{Client: client}.ask(t.Context(), id, eng, cmd, "SELECT 1;")
		if err == nil || err.Error() != want {
			t.Errorf("%s says %v, want %q", image, err, want)
		}
	}
}

// A database that doesn't take connections yet, as it starts, says so in a way a
// caller can wait on, rather than as a statement it refused.
func TestADatabaseThatsStartingSaysSo(t *testing.T) {
	e := dockertest.New(t)
	said := map[string]string{
		"postgres:17": "psql: error: connection to server on socket \"/var/run/postgresql/.s.PGSQL.5432\" failed: FATAL:  the database system is starting up\n",
		"postgres:16": "psql: error: connection to server on socket \"/var/run/postgresql/.s.PGSQL.5432\" failed: No such file or directory\n",
		"mysql:8.4":   "ERROR 2002 (HY000): Can't connect to local MySQL server through socket '/var/run/mysqld/mysqld.sock' (2)\n",
		"mariadb:12":  "ERROR 2002 (HY000): Can't connect to local server through socket '/run/mysqld/mysqld.sock' (2)\n",
	}
	for image, stderr := range said {
		e.AddLocalImage(image, dockertest.Image{Config: docker.Config{Cmd: []string{"x"}}, Exec: func(x dockertest.Exec) int {
			_, _ = io.WriteString(x.Stderr, stderr)
			return 2
		}})
	}
	client := e.Client()
	for image := range said {
		id, err := client.CreateContainer(t.Context(), "c-"+strings.ReplaceAll(image, ":", "-"), &docker.CreateRequest{Config: docker.Config{Image: image}})
		if err != nil {
			t.Fatal(err)
		}
		if err := client.StartContainer(t.Context(), id); err != nil {
			t.Fatal(err)
		}
		eng := Recognise(image)
		cmd, _ := eng.reading(0)
		_, err = Reader{Client: client}.ask(t.Context(), id, eng, cmd, "SELECT 1;")
		if !errors.Is(err, ErrStarting) || err.Error() != eng.Name+" isn't taking connections yet" {
			t.Errorf("%s says %v, want that it isn't taking connections yet", image, err)
		}
	}
}

// lateContext is a context whose deadline has passed and whose timer hasn't fired
// yet, as a socket's deadline can see it a moment before the context does.
type lateContext struct {
	context.Context
	deadline time.Time
	done     chan struct{}
}

func (c *lateContext) Deadline() (time.Time, bool) { return c.deadline, true }
func (c *lateContext) Done() <-chan struct{}       { return c.done }
func (c *lateContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// Whose deadline ended a call: the caller's, even when its timer fires a moment after
// the socket's; a reading's own; or Docker's, which neither context has.
func TestADeadlineIsSaidAsWhoseItWas(t *testing.T) {
	late := &lateContext{Context: context.Background(), deadline: time.Now().Add(-time.Millisecond), done: make(chan struct{})}
	time.AfterFunc(20*time.Millisecond, func() { close(late.done) })
	if got := whoseTime(late); got != callersTime {
		t.Errorf("a passed deadline whose timer fires a moment later is %d, want the caller's", got)
	}

	reading, cancel := context.WithTimeoutCause(t.Context(), time.Millisecond, errReadWait)
	defer cancel()
	<-reading.Done()
	if got := whoseTime(reading); got != readingsTime {
		t.Errorf("a reading's own time is %d, want the reading's", got)
	}

	if got := whoseTime(t.Context()); got != notOurTime {
		t.Errorf("a live context with no deadline is %d, want neither's", got)
	}
}

// PostgreSQL's image sets a new database up on a server of its own, then stops it,
// ending what was connected: that's a server still starting, which a step waits for.
func TestAServerTheImageStopsIsStillStarting(t *testing.T) {
	for _, said := range []string{
		"psql: error: FATAL:  terminating connection due to administrator command",
		"psql:<stdin>:1: server closed the connection unexpectedly\n\tThis probably means the server terminated abnormally",
	} {
		if !startingUp(said) {
			t.Errorf("%q reads as more than a server starting", said)
		}
	}
}

func TestMySQLUsesTheServersSocketWhenTheClientDefaultIsMissing(t *testing.T) {
	dir := t.TempDir()
	socket := filepath.Join(dir, "actual mysql.sock")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	for _, tool := range []string{"sed", "tail"} {
		program, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(program, filepath.Join(dir, tool)); err != nil {
			t.Fatal(err)
		}
	}
	for name, script := range map[string]string{
		"my_print_defaults": `case "$1" in
client) printf '%s\n' "--socket=$DW_MISSING_SOCKET" ;;
mysqld) printf '%s\n' "--socket=$DW_SERVER_SOCKET" ;;
esac`,
		"timeout": `shift; exec "$@"`,
		"mysql": `
if [ "$1" != --protocol=SOCKET ] || [ "$2" != "--socket=$DW_SERVER_SOCKET" ]; then
	printf '%s\n' "ERROR 2002 (HY000): Can't connect to local MySQL server through socket '$DW_MISSING_SOCKET' (2)" >&2
	exit 1
fi
test "$MYSQL_PWD" = the-administrators || exit 1
IFS= read -r sql
test "$sql" = 'SELECT 1;' || exit 1
printf '1\n'`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir)
	t.Setenv("MYSQL_UNIX_PORT", "")
	t.Setenv("MYSQL_ROOT_PASSWORD", "the-administrators")
	t.Setenv("MARIADB_ROOT_PASSWORD", "")
	t.Setenv("DW_MISSING_SOCKET", filepath.Join(dir, "missing.sock"))
	t.Setenv("DW_SERVER_SOCKET", socket)

	// Inventory and user creation share the local client. First-password
	// changes use the same endpoint while reading their password on stdin.
	cmd, _ := Recognise("mysql:8.4.11").reading(3306)
	for _, tc := range []struct {
		args  []string
		input string
	}{
		{cmd, "SELECT 1;\n"},
		{withPassword(), "the-administrators\nSELECT 1;\n"},
	} {
		run := exec.CommandContext(t.Context(), "/bin/sh", tc.args[1:]...)
		run.Stdin = strings.NewReader(tc.input)
		got, err := run.CombinedOutput()
		if err != nil || strings.TrimSpace(string(got)) != "1" {
			t.Errorf("local MySQL query: %v, %s", err, got)
		}
	}
}

func TestMySQLDistinguishesStartupFromAuthenticationAndQueryErrors(t *testing.T) {
	e := dockertest.New(t)
	var stderr atomic.Pointer[string]
	e.AddLocalImage("mysql:8.4.11", dockertest.Image{Exec: func(x dockertest.Exec) int {
		_, _ = io.WriteString(x.Stderr, *stderr.Load())
		return 1
	}})
	client := e.Client()
	id, err := client.CreateContainer(t.Context(), "mysql", &docker.CreateRequest{Config: docker.Config{Image: "mysql:8.4.11"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.StartContainer(t.Context(), id); err != nil {
		t.Fatal(err)
	}
	eng := Recognise("mysql:8.4.11")
	cmd, _ := eng.reading(3306)
	for _, tc := range []struct {
		said, want string
		wait       bool
	}{
		{"ERROR 2002 (HY000): Can't connect to local MySQL server through socket '/var/lib/mysql/mysql.sock' (2)", "isn't taking connections yet", true},
		{"ERROR 2002 (HY000): Can't connect to local MySQL server through socket '/var/lib/mysql/mysql.sock' (13)", "(13)", false},
		{"ERROR 2003 (HY000): Can't connect to MySQL server on '127.0.0.1:3306' (111)", "isn't taking connections yet", true},
		{`ERROR 2002 (HY000): Can't connect to local MySQL server through socket '/run/mysqld/mysqld.sock' (2 "No such file or directory")`, "isn't taking connections yet", true},
		{"ERROR 2002 (HY000): Can't connect to local MySQL server through socket '/run/mysqld/mysqld.sock' (11)", "isn't taking connections yet", true},
		{"ERROR 2013 (HY000): Lost connection to MySQL server at 'reading initial communication packet', system error: 0", "isn't taking connections yet", true},
		{"ERROR 2013 (HY000): Lost connection to MySQL server at 'handshake: reading initial communication packet', system error: 0", "isn't taking connections yet", true},
		{"ERROR 1045 (28000): Access denied (connection refused by authentication plugin)", "refused Dockwell's sign-in", false},
		{"ERROR 1045 (28000): 1045", "refused Dockwell's sign-in", false},
		{"ERROR 1044 (42000): Access denied for user 'blog'@'localhost' to database 'other'", "refused it", false},
		{"ERROR 2013 (HY000) at line 1: Lost connection to MySQL server during query", "Lost connection", false},
	} {
		stderr.Store(&tc.said)
		_, err := (Reader{Client: client}).ask(t.Context(), id, eng, cmd, "SELECT 1;")
		if err == nil || errors.Is(err, ErrStarting) != tc.wait || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q and retry %t", tc.said, err, tc.want, tc.wait)
		}
	}
}
