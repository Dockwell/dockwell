// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/agent/system"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

// ADR 0141 slice 4a: a server's own sources, on the agent.

// lokiSink is a Loki that keeps each line's text it accepts, in order.
type lokiSink struct {
	mu       sync.Mutex
	lines    []string
	status   int
	requests int
	srv      *httptest.Server
}

func newLokiSink(t *testing.T) *lokiSink {
	t.Helper()
	s := &lokiSink{status: http.StatusNoContent}
	s.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var body io.Reader = req.Body
		if req.Header.Get("Content-Encoding") == "gzip" {
			zr, err := gzip.NewReader(req.Body)
			if err != nil {
				t.Error(err)
				return
			}
			body = zr
		}
		var push struct {
			Streams []struct {
				Values [][]any `json:"values"`
			} `json:"streams"`
		}
		if err := json.NewDecoder(body).Decode(&push); err != nil {
			t.Error(err)
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.requests++
		if s.status != http.StatusNoContent {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(s.status)
			return
		}
		for _, st := range push.Streams {
			for _, v := range st.Values {
				s.lines = append(s.lines, v[1].(string))
			}
		}
		w.WriteHeader(s.status)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

// set answers each request with status from now on.
func (s *lokiSink) set(status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = status
}

// seen is every line accepted so far, and the requests made.
func (s *lokiSink) seen() ([]string, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lines), s.requests
}

func (s *lokiSink) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.lines
	s.lines = nil
	return out
}

// serverFixture is a drain of a server's own sources on a stand whose root
// holds the server's files and tools.
func serverFixture(t *testing.T, sources ...string) (*drainManager, drain.Grant, string, *lokiSink) {
	t.Helper()
	d, _, g := exportFixture(t)
	root := t.TempDir()
	d.system = &system.Reader{Tools: &hosttool.Runner{Root: root}, Root: root}
	g.Spec.Allow, g.Spec.Sources, g.Spec.Install = nil, sources, true
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_one", Name: "one", SourceApprovals: approvals(sources)}}
	g.Spec.MinLevel = "info"
	sink := newLokiSink(t)
	g.Connection.Loki.Url = sink.srv.URL
	return d, g, root, sink
}

// startRun is an export run as the agent starts one, its position loaded.
func startRun(t *testing.T, d *drainManager, g drain.Grant, sink *lokiSink) *exportRun {
	t.Helper()
	x := &exportRun{d: d, g: g, path: filepath.Join(d.dir, g.ID+".pos"), quiet: map[string]time.Time{}, sender: drain.Sender{Spec: g.Connection, Client: sink.srv.Client(), Zip: &d.zip}}
	// As the worker does: the grant and its first positions in one write.
	if err := x.p.open(x.path, g); err != nil {
		t.Fatal(err)
	}
	x.prepare(t.Context())
	if err := x.p.save(x.path); err != nil {
		t.Fatal(err)
	}
	return x
}

// approvals is each source's run, begun at revision 1.
func approvals(sources []string) map[string]int64 {
	out := map[string]int64{}
	for _, src := range sources {
		out[src] = 1
	}
	return out
}

// round reads a source once, as the run's loop does, delivers what it read
// unless hold says not to, and says what the sink got.
func round(t *testing.T, x *exportRun, src drainSource, sink *lokiSink, deliver bool) []string {
	t.Helper()
	cur := x.p.Sources[src.Container]
	if cur == nil {
		cur = x.cursor(src)
		if err := x.p.save(x.path); err != nil {
			t.Fatal(err)
		}
	}
	x.quiet = map[string]time.Time{}
	batch := drain.NewBatch(&x.d.memory, false)
	defer batch.Close()
	batch.ResetFor(x.g.Connection, false)
	var positions []batched
	x.failed = ""
	if _, code := x.collect(t.Context(), src, cur, "", 1<<20, batch, &positions); code != "" && code != "journal_gap" && code != "gap" {
		t.Fatalf("read: %s", code)
	}
	if batch.Len() > 0 && deliver && !x.deliver(t.Context(), cur, batch, positions, 0, batch.Len(), true) {
		t.Fatal("not delivered")
	}
	if !deliver {
		return nil
	}
	if err := x.saveFiltered(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	return sink.take()
}

// journal is a stand-in journalctl over a table of entries: seqnum ID, seqnum,
// time, unit and the entry's JSON. A cursor seeks to its seqnum, or by its time
// when its seqnum ID is gone, as journalctl does.
type journal struct {
	t     *testing.T
	store string
	args  string
}

func fakeJournal(t *testing.T, root string) *journal {
	t.Helper()
	j := &journal{t: t, store: filepath.Join(root, "journal.tsv"), args: filepath.Join(root, "args")}
	for _, dir := range []string{"run/systemd/journal", "usr/bin"} {
		if err := os.MkdirAll(filepath.Join(root, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	script := fmt.Sprintf(`#!/bin/sh
store='%s'
echo "$*" >> '%s'
cursor=''; since=''; unit=''
for a in "$@"; do
  case "$a" in
  --cursor=*) cursor=${a#--cursor=} ;;
  --since=@*) since=${a#--since=@} ;;
  --unit=*) unit=${a#--unit=} ;;
  esac
done
[ -f "$store" ] || exit 0
sid=''; seq=0; t=0
if [ -n "$cursor" ]; then
  sid=$(printf '%%s\n' "$cursor" | tr ';' '\n' | sed -n 's/^s=//p')
  seq=$((0x$(printf '%%s\n' "$cursor" | tr ';' '\n' | sed -n 's/^i=//p')))
  t=$((0x$(printf '%%s\n' "$cursor" | tr ';' '\n' | sed -n 's/^t=//p')))
  grep -q "^$sid	" "$store" || sid=''
fi
exec awk -F'\t' -v cursor="$cursor" -v sid="$sid" -v seq="$seq" -v t="$t" -v since="$since" -v unit="$unit" '
unit != "" && $4 != unit { next }
since != "" && $3 < since * 1000000 { next }
cursor != "" && !on { if (sid != "" ? ($1 == sid && $2 >= seq + 0) : ($3 >= t + 0)) on = 1; else next }
{ print $5 }' "$store"
`, j.store, j.args)
	if err := os.WriteFile(filepath.Join(root, "usr", "bin", "journalctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return j
}

type entry struct {
	sid  string
	seq  int
	boot string
	at   time.Time
	unit string
	msg  string
	prio string
}

func (j *journal) write(es []entry, add bool) {
	j.t.Helper()
	flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
	if add {
		flags = os.O_CREATE | os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(j.store, flags, 0o600)
	if err != nil {
		j.t.Fatal(err)
	}
	defer f.Close()
	for _, e := range es {
		us := e.at.UnixMicro()
		prio := e.prio
		if prio == "" {
			prio = "6"
		}
		var message any = e.msg
		if e.msg == "\x00null" {
			// What journalctl prints, without --all, of a field past 4,096 bytes.
			message = nil
		}
		line, _ := json.Marshal(map[string]any{
			"__CURSOR": fmt.Sprintf("s=%s;i=%x;b=%s;m=1;t=%x;x=0", e.sid, e.seq, e.boot, us), "__REALTIME_TIMESTAMP": strconv.FormatInt(us, 10),
			"_BOOT_ID": e.boot, "MESSAGE": message, "PRIORITY": prio, "_SYSTEMD_UNIT": e.unit,
		})
		fmt.Fprintf(f, "%s\t%d\t%d\t%s\t%s\n", e.sid, e.seq, us, e.unit, line)
	}
}

func TestDrainJournalAcrossRestartRebootAndVacuum(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	j := fakeJournal(t, root)
	start := time.Now().Add(time.Second)
	at := func(n int) time.Time { return start.Add(time.Duration(n) * time.Second) }
	j.write([]entry{{sid: "aa", seq: 1, boot: "b1", at: start.Add(-time.Hour), unit: "cron.service", msg: "before the drain"}}, false)
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	if src.kind != drain.SourceSystemLog || src.Container != "server:system-log" {
		t.Fatalf("source %+v", src)
	}
	if got := round(t, x, src, sink, true); len(got) != 0 {
		t.Fatalf("a drain sent history: %q", got)
	}
	j.write([]entry{{sid: "aa", seq: 2, boot: "b1", at: at(1), unit: "ssh.service", msg: "first"}, {sid: "aa", seq: 3, boot: "b1", at: at(2), unit: "cron.service", msg: "debug line", prio: "7"}, {sid: "aa", seq: 4, boot: "b1", at: at(3), unit: "ssh.service", msg: "second"}}, true)
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"first", "second"}) {
		t.Fatalf("got %q", got)
	}
	// An agent restart reads on from the position it saved: the entry sent last
	// isn't sent again.
	x = startRun(t, d, g, sink)
	j.write([]entry{{sid: "aa", seq: 5, boot: "b1", at: at(4), unit: "ssh.service", msg: "after restart"}}, true)
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"after restart"}) {
		t.Fatalf("after a restart, got %q", got)
	}
	if args, _ := os.ReadFile(j.args); !strings.Contains(string(args), "--cursor=s=aa;i=4;t=") || !strings.Contains(string(args), "--system") {
		t.Fatalf("journalctl was asked %s", args)
	}
	// A reboot is a new boot in the same journal: nothing is lost.
	j.write([]entry{{sid: "aa", seq: 6, boot: "b2", at: at(5), unit: "systemd", msg: "after reboot"}}, true)
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"after reboot"}) {
		t.Fatalf("after a reboot, got %q", got)
	}
	cur := x.p.Sources[src.Container]
	if cur.Counts.GetGaps() != 0 || cur.Position.File != "b2" || cur.Counts.GetFiltered() != 1 {
		t.Fatalf("counts %+v at %+v", cur.Counts, cur.Position)
	}
	// A vacuum takes the entry sent last: what came between is one gap, from its
	// time to the oldest entry left, counted once across a restart.
	j.write([]entry{{sid: "aa", seq: 9, boot: "b2", at: at(9), unit: "ssh.service", msg: "after vacuum"}, {sid: "aa", seq: 10, boot: "b2", at: at(10), unit: "ssh.service", msg: "and on"}}, false)
	round(t, x, src, sink, false)
	x = startRun(t, d, g, sink)
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"after vacuum", "and on"}) {
		t.Fatalf("after a vacuum, got %q", got)
	}
	cur = x.p.Sources[src.Container]
	if cur.Counts.GetGaps() != 1 || cur.Counts.GetGapStart() != at(5).UnixMicro()*1000 || cur.Counts.GetGapEnd() != at(9).UnixMicro()*1000 {
		t.Fatalf("the vacuum counted %+v", cur.Counts)
	}
	if x.gapCode != "" && x.gapCode != "journal_gap" {
		t.Fatalf("gap code %s", x.gapCode)
	}
	if got := round(t, x, src, sink, true); len(got) != 0 || x.p.Sources[src.Container].Counts.GetGaps() != 1 {
		t.Fatalf("a quiet journal sent %q", got)
	}
}

func TestDrainDockwellLogsReadItsOwnUnit(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceDockwellLogs)
	j := fakeJournal(t, root)
	start := time.Now().Add(time.Second)
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	round(t, x, src, sink, true)
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: start, unit: "dockwell.service", msg: "level=INFO msg=\"agent connected\""}, {sid: "aa", seq: 2, boot: "b", at: start, unit: "ssh.service", msg: "someone else's"}}, false)
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"level=INFO msg=\"agent connected\""}) {
		t.Fatalf("got %q", got)
	}
	if args, _ := os.ReadFile(j.args); !strings.Contains(string(args), "--unit=dockwell.service") {
		t.Fatalf("journalctl was asked %s", args)
	}
}

func TestDrainJournalLineTooLongIsCutOnce(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	j := fakeJournal(t, root)
	start := time.Now().Add(time.Second)
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	round(t, x, src, sink, true)
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: start, unit: "x", msg: strings.Repeat("y", drain.MaxJournalLine)}, {sid: "aa", seq: 2, boot: "b", at: start, unit: "x", msg: "next"}}, false)
	round(t, x, src, sink, false)
	x = startRun(t, d, g, sink)
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"next"}) {
		t.Fatalf("got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetCut() != 1 {
		t.Fatalf("cut %d, want 1", c.GetCut())
	}
}

func TestDrainNoJournalSaysSo(t *testing.T) {
	d, g, _, sink := serverFixture(t, drain.SourceSystemLog, drain.SourceDockwellLogs)
	x := startRun(t, d, g, sink)
	for _, src := range d.serverSources(g.Spec) {
		cur := x.cursor(src)
		batch := drain.NewBatch(&d.memory, false)
		batch.ResetFor(g.Connection, false)
		var positions []batched
		if _, code := x.collect(t.Context(), src, cur, "", 1<<20, batch, &positions); code != "no_journal" {
			t.Fatalf("%s: %q", src.kind, code)
		}
		batch.Close()
	}
}

// messagesLine is a line of /var/log/messages at a time.
func messagesLine(at time.Time, msg string) string {
	return at.UTC().Format(time.RFC3339) + " one prog[7]: " + msg + "\n"
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestDrainMessagesAcrossRotationCopytruncateAndReuse(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	dir := filepath.Join(root, "var", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "messages")
	now := time.Now()
	appendFile(t, path, messagesLine(now, "before the drain"))
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	if got := round(t, x, src, sink, true); len(got) != 0 {
		t.Fatalf("history sent: %q", got)
	}
	appendFile(t, path, messagesLine(now, "one"))
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"one"}) {
		t.Fatalf("got %q", got)
	}
	// A rotation by rename: what the old file got before it was let go is read
	// from it, then the new file from its start.
	if err := os.Rename(path, filepath.Join(dir, "messages.1")); err != nil {
		t.Fatal(err)
	}
	appendFile(t, filepath.Join(dir, "messages.1"), messagesLine(now, "two"))
	appendFile(t, path, messagesLine(now, "three"))
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"two", "three"}) {
		t.Fatalf("across a rename, got %q", got)
	}
	// A partial line waits until it's whole.
	appendFile(t, path, "2026-12-17T10:00:00Z one prog[7]: half")
	if got := round(t, x, src, sink, true); len(got) != 0 {
		t.Fatalf("a partial line was sent: %q", got)
	}
	appendFile(t, path, " done\n")
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"half done"}) {
		t.Fatalf("got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetGaps() != 0 {
		t.Fatalf("a rename counted a gap: %+v", c)
	}
	// A copytruncate: the file shrank under the position. What it held past it
	// is gone, and the new start is read.
	if err := os.Truncate(path, 0); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, messagesLine(now, "four"))
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"four"}) {
		t.Fatalf("after a copytruncate, got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetGaps() != 1 {
		t.Fatalf("a copytruncate counted %d gaps", c.GetGaps())
	}
	// The same inode, written again from its start past the position: its first
	// line tells it apart.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(messagesLine(now, "a reused file, longer than the last one was") + messagesLine(now, "five")); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"a reused file, longer than the last one was", "five"}) {
		t.Fatalf("after reuse, got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetGaps() != 2 {
		t.Fatalf("reuse counted %d gaps in all", c.GetGaps())
	}
	// Rotated and gone before it was read: a gap, then the new file.
	appendFile(t, path, messagesLine(now, "lost"))
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, messagesLine(now, "six"))
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"six"}) {
		t.Fatalf("got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetGaps() != 3 {
		t.Fatalf("a lost rotation counted %d gaps in all", c.GetGaps())
	}
}

// fakeAccess is an ingress that writes its access log to a file while asked.
type fakeAccess struct {
	file string
	mu   sync.Mutex
	asks []bool
}

func (f *fakeAccess) AccessLog(_ context.Context, on bool) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asks = append(f.asks, on)
	return f.file, nil
}

func (f *fakeAccess) AccessLogFile() string { return f.file }

func (f *fakeAccess) calls() []bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asks)
}

func TestDrainAccessLogOnMaskedAndOff(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceAccessLogs)
	access := &fakeAccess{file: filepath.Join(root, "dockwell-access.log")}
	d.access = access
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	// The log isn't written yet: it's read from its start once it is.
	round(t, x, src, sink, true)
	if !slices.Equal(access.calls(), []bool{true}) {
		t.Fatalf("the ingress was asked %v", access.calls())
	}
	appendFile(t, access.file, `{"ts":`+strconv.FormatFloat(float64(time.Now().UnixNano())/1e9, 'f', 6, 64)+`,"request":{"client_ip":"198.51.100.23","method":"GET","host":"shop.example.com","uri":"/a?token=t&key=k"},"status":200,"size":10,"duration":0.001,"upstream":"10.233.0.2:80"}`+"\n")
	got := round(t, x, src, sink, true)
	if len(got) != 1 || !strings.Contains(got[0], `"client":"198.51.100.0"`) || strings.Contains(got[0], "token") || !strings.Contains(got[0], `"upstream":"10.233.0.2:80"`) {
		t.Fatalf("got %q", got)
	}
	// Asked again within the minute, it's on already.
	round(t, x, src, sink, true)
	if len(access.calls()) != 1 {
		t.Fatalf("the ingress was asked %v", access.calls())
	}
	// No drain here sends it: it goes off, once.
	d.accessOff(t.Context())
	d.accessOff(t.Context())
	if !slices.Equal(access.calls(), []bool{true, false}) {
		t.Fatalf("the ingress was asked %v", access.calls())
	}
	if _, err := os.Stat(d.path("access")); !os.IsNotExist(err) {
		t.Fatal("the mark outlived the access log", err)
	}
}

func TestDrainNoIngressSaysSo(t *testing.T) {
	d, g, _, sink := serverFixture(t, drain.SourceAccessLogs)
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	batch := drain.NewBatch(&d.memory, false)
	defer batch.Close()
	batch.ResetFor(g.Connection, false)
	var positions []batched
	if _, code := x.collect(t.Context(), src, x.cursor(src), "", 1<<20, batch, &positions); code != "no_ingress" {
		t.Fatalf("code %q", code)
	}
}

func TestDrainUnmanagedContainers(t *testing.T) {
	d, eng, g := exportFixture(t)
	g.Spec.Allow, g.Spec.Sources = nil, []string{drain.SourceUnmanagedLogs}
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_one", SourceApprovals: approvals(g.Spec.Sources)}}
	stranger := eng.AddContainer(docker.Container{Name: "watchtower", Config: docker.Config{Labels: map[string]string{"com.example": "x"}}})
	eng.AddContainer(docker.Container{Name: "env_shop-api-1", Config: docker.Config{Labels: map[string]string{docker.LabelProject: "env_shop", docker.LabelService: "api"}}})
	eng.AddContainer(docker.Container{Name: "probe", Config: docker.Config{Labels: map[string]string{docker.LabelProbe: "1"}}})
	eng.AddContainer(docker.Container{Name: "caddy", Config: docker.Config{Labels: map[string]string{docker.LabelIngress: "proxy"}}})
	list, code, err := d.sources(t.Context(), g.Spec, &drainInventory{})
	if err != nil || code != "" || len(list) != 1 || list[0].Container != stranger.ID || list[0].kind != drain.SourceUnmanagedLogs || list[0].Name != "watchtower" {
		t.Fatalf("got %+v, %q, %v", list, code, err)
	}
	// A stranger read before has no binding, and that's no ambiguity.
	seen := &drainInventory{tracked: map[string]*drainCursor{stranger.ID: {Service: drain.ServerKey(drain.SourceUnmanagedLogs)}}}
	if _, code, _ = d.sources(t.Context(), g.Spec, seen); code != "" {
		t.Fatalf("a tracked stranger read as %q", code)
	}
	// Not on a server the drain doesn't name.
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_two"}}
	if list, _, _ = d.sources(t.Context(), g.Spec, &drainInventory{}); len(list) != 0 {
		t.Fatalf("read on a server not named: %+v", list)
	}
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_one", SourceApprovals: approvals(g.Spec.Sources)}}
	for i := range drain.MaxUnmanaged + 3 {
		eng.AddContainer(docker.Container{Name: fmt.Sprintf("other-%02d", i)})
	}
	list, code, _ = d.sources(t.Context(), g.Spec, &drainInventory{})
	if len(list) != drain.MaxUnmanaged || code != "unmanaged_limit" {
		t.Fatalf("%d read, %q", len(list), code)
	}
}

func TestDrainServerGrantsInTheirOwnPart(t *testing.T) {
	d, _, g := exportFixture(t)
	server := g
	server.ID = "drn_journal"
	server.Spec = &r.DrainSpec{Sources: []string{drain.SourceSystemLog}, Servers: []*r.DrainServer{{Server: "srv_one"}}}
	if err := d.saveSnapshot(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{g, server}}); err != nil {
		t.Fatal(err)
	}
	// What an agent from before slice 4a reads of the file.
	var old struct {
		Grants, More, Third []drain.Grant
	}
	if err := d.store.OpenLocal(d.path("grant"), "grant", d.server, &old); err != nil {
		t.Fatal(err)
	}
	for _, list := range [][]drain.Grant{old.Grants, old.More, old.Third} {
		if slices.ContainsFunc(list, func(x drain.Grant) bool { return x.ID == server.ID }) {
			t.Fatal("an agent before slice 4a would read the system log's grant")
		}
	}
	var snap drainSnapshot
	if err := d.loadSnapshot(&snap); err != nil || len(snap.Grants) != 2 {
		t.Fatalf("read back %d grants, %v", len(snap.Grants), err)
	}
	if slice(server) != 4 || slice(g) != 1 {
		t.Fatal("slices")
	}
}

func TestDrainServerSourcesCountedAsTheirOwn(t *testing.T) {
	// A server source's counts are under its key, apart from containers'.
	st := &v.DrainStatus{Sources: []*v.DrainCounts{{Service: "svc_api", Sent: 3}, {Service: drain.ServerKey(drain.SourceSystemLog), Sent: 5}}}
	d, _, g := exportFixture(t)
	g.Spec.Sources = []string{drain.SourceLogs, drain.SourceSystemLog, drain.SourceHostMetrics}
	d.statuses[g.ID] = st
	m := &metricsRun{d: d, g: g}
	sample := m.sample(sampling.Sample{Wall: time.Now(), Every: 10 * time.Second})
	sent := map[string]uint64{}
	for _, o := range sample.Own {
		sent[o.Source] = o.Sent
	}
	if sent[drain.SourceLogs] != 3 || sent[drain.SourceSystemLog] != 5 {
		t.Fatalf("own counts %v", sent)
	}
}
