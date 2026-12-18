// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bufio"
	"bytes"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/ingress"
)

// The access log goes on and off through the admin API, with no restart, and
// says the upstream each request went to (ADR 0141 slice 4a).
func TestTheAccessLogGoesOnAndOffWithNoRestartOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	web := backend(t, "web")
	put(t, c, aRoute("dockwell.env.www", "app.example.net", "", web))
	c.whoAt(t, "app.example.net", "/who")
	c.proc.mu.Lock()
	pid := c.proc.cmd.Process.Pid
	c.proc.mu.Unlock()
	if _, err := os.Stat(c.AccessLogFile()); !os.IsNotExist(err) {
		t.Fatal("an access log was written before a drain asked for one", err)
	}
	for range 2 {
		if err := c.AccessLog(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	res, err := c.client("app.example.net").Get("https://app.example.net/who?key=setup-secret&ref=mail")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	lines := waitLines(t, c.AccessLogFile())
	if bytes.Contains(lines[0], []byte("setup-secret")) || bytes.Contains(lines[0], []byte(`"headers"`)) {
		t.Fatalf("the line keeps what it shouldn't: %s", lines[0])
	}
	p := drain.NewAccessParser()
	var a drain.Access
	if !p.Parse(lines[0], true, true, &a) {
		t.Fatalf("a drain can't read %s", lines[0])
	}
	var body map[string]any
	if err := json.Unmarshal(a.Body, &body); err != nil {
		t.Fatal(err)
	}
	if body["host"] != "app.example.net" || body["path"] != "/who" || body["status"] != 200.0 || body["upstream"] != web || body["query"] != "ref=mail" || body["client"] != "127.0.0.1" {
		t.Fatalf("read %s from %s", a.Body, lines[0])
	}
	// What a drain reads of the routes is as Dockwell wrote them.
	routes, err := c.Routes(t.Context())
	if err != nil || len(routes) != 1 || routes[0].Edited {
		t.Fatalf("routes %+v, %v", routes, err)
	}
	// The default logger doesn't get the requests too.
	if out, _ := os.ReadFile(c.proc.dir + "/caddy.out"); bytes.Contains(out, []byte("handled request")) {
		t.Fatal("the default log has the access log's lines")
	}
	for range 2 {
		if err := c.AccessLog(t.Context(), false); err != nil {
			t.Fatal(err)
		}
	}
	res, err = c.client("app.example.net").Get("https://app.example.net/who")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	time.Sleep(500 * time.Millisecond)
	if n := len(waitLines(t, c.AccessLogFile())); n != 1 {
		t.Fatalf("%d lines after it went off", n)
	}
	c.proc.mu.Lock()
	again := c.proc.cmd.Process.Pid
	c.proc.mu.Unlock()
	if again != pid {
		t.Fatal("the ingress restarted")
	}
	who := c.whoAt(t, "app.example.net", "/who")
	if who["name"] != "web" {
		t.Fatalf("serves %v", who)
	}
}

// R11: an enable that stopped after the logger, before the default logger left
// its lines out, is finished by the next: no request reaches the default log.
func TestAnInterruptedEnableIsFinishedOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	web := backend(t, "web")
	put(t, c, aRoute("dockwell.env.www", "app.example.net", "", web))
	c.whoAt(t, "app.example.net", "/who")
	if err := c.AccessLog(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	// As an agent stopped between the two parts leaves it.
	if _, _, err := c.call(t.Context(), http.MethodDelete, accessLogsPath+"/default/exclude", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.AccessLog(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	res, err := c.client("app.example.net").Get("https://app.example.net/who?interrupted=1")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	waitLines(t, c.AccessLogFile())
	time.Sleep(300 * time.Millisecond)
	if out, _ := os.ReadFile(c.proc.dir + "/caddy.out"); bytes.Contains(out, []byte("interrupted=1")) {
		t.Fatal("the default log has the access log's lines after an interrupted enable")
	}
}

// Round 3: when Caddy refuses to leave the access log's lines out of the
// default log, turning it on says so, for the agent to try again.
func TestARefusedExclusionIsAnErrorOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	// A default logger whose include the exclusion isn't under: Caddy refuses it.
	if _, _, err := c.call(t.Context(), http.MethodPost, accessLogsPath+"/default/include", []byte(`["tls"]`), nil); err != nil {
		t.Fatal(err)
	}
	if err := c.AccessLog(t.Context(), true); err == nil {
		t.Fatal("turning the access log on said nothing of the default log's refusal")
	}
}

// Round 4: with no default logger in its config, Caddy logs to stderr through
// an implicit one. Turning the access log on writes one like it that leaves the
// access log's lines out, and turning it off takes that away again.
func TestTheImplicitDefaultLoggerLeavesRequestsOutOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	web := backend(t, "web")
	put(t, c, aRoute("dockwell.env.www", "app.example.net", "", web))
	c.whoAt(t, "app.example.net", "/who")
	if _, _, err := c.call(t.Context(), http.MethodDelete, accessLogsPath+"/default", nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := c.AccessLog(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	res, err := c.client("app.example.net").Get("https://app.example.net/who?implicit=1")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	waitLines(t, c.AccessLogFile())
	time.Sleep(300 * time.Millisecond)
	if out, _ := os.ReadFile(c.proc.dir + "/caddy.out"); bytes.Contains(out, []byte("implicit=1")) {
		t.Fatal("Caddy's implicit default logger logged a request the access log has")
	}
	if err := c.AccessLog(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if def, err := c.readPart(t.Context(), accessLogsPath+"/default"); err != nil || def != nil {
		t.Fatalf("the default logger Dockwell wrote outlived the access log: %s, %v", def, err)
	}
}

// waitLines waits for a file to hold a line, and returns its lines.
func waitLines(t *testing.T, path string) [][]byte {
	t.Helper()
	var lines [][]byte
	for range 100 {
		lines = nil
		f, err := os.Open(path)
		if err == nil {
			sc := bufio.NewScanner(f)
			for sc.Scan() {
				if strings.TrimSpace(sc.Text()) != "" {
					lines = append(lines, bytes.Clone(sc.Bytes()))
				}
			}
			f.Close()
		}
		if len(lines) >= 1 {
			return lines
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("%s has no line", path)
	return nil
}

// M1: turning the access log on, off and on again leaves every route as it
// was, byte for byte, and as the agent reads it back.
func TestTheAccessLogLeavesRoutesAloneOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	web := backend(t, "web")
	put(t, c, aRoute("dockwell.env.www", "app.example.net", "", web))
	c.whoAt(t, "app.example.net", "/who")
	routesNow := func() ([]byte, []ingress.Route) {
		t.Helper()
		raw, _, err := c.call(t.Context(), http.MethodGet, serversPath+"/"+serverName+"/routes", nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		read, err := c.Routes(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		return raw, read
	}
	rawBefore, before := routesNow()
	for _, on := range []bool{true, false, true} {
		if err := c.AccessLog(t.Context(), on); err != nil {
			t.Fatal(err)
		}
	}
	rawAfter, after := routesNow()
	if !bytes.Equal(rawBefore, rawAfter) || !reflect.DeepEqual(before, after) {
		t.Fatalf("toggling the access log changed the routes:\n%s\n%s\n%+v\n%+v", rawBefore, rawAfter, before, after)
	}
	// The config still reads as the current one: no response is told to close
	// its connection, as one from an older config is.
	h1 := c.client("app.example.net")
	tr := h1.Transport.(*http.Transport)
	tr.ForceAttemptHTTP2, tr.TLSNextProto = false, map[string]func(string, *tls.Conn) http.RoundTripper{}
	res, err := h1.Get("https://app.example.net/who")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.Close {
		t.Fatal("after toggling the access log, Caddy closes each connection as if its config were old")
	}
}

// H9: checking an access log that's on already reads only the parts of the
// config it decides by, whatever the routes hold.
func TestTheAccessLogCheckIsBoundedOnRealCaddy(t *testing.T) {
	c := startCaddy(t)
	web := backend(t, "web")
	var routes []ingress.Route
	for i := range 300 {
		routes = append(routes, aRoute(fmt.Sprintf("dockwell.env.r%03d", i), fmt.Sprintf("r%03d.example.net", i), "", web))
	}
	if err := c.PutRoutes(t.Context(), routes); err != nil {
		t.Fatal(err)
	}
	if err := c.AccessLog(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	type read struct {
		path string
		n    int
	}
	var reads []read
	c.sawRead = func(path string, n int) { reads = append(reads, read{path, n}) }
	if err := c.AccessLog(t.Context(), true); err != nil {
		t.Fatal(err)
	}
	c.sawRead = nil
	if len(reads) == 0 || len(reads) > 4 {
		t.Fatalf("the check made %d reads: %+v", len(reads), reads)
	}
	for _, r := range reads {
		if r.n > drain.AccessConfigRead || r.path == serversPath || strings.Contains(r.path, "routes") {
			t.Fatalf("the check read %d bytes of %s", r.n, r.path)
		}
	}
}
