// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

// ADR 0141 slice 4a, review rounds 2 and 3: each test drives the worker as the agent
// runs it. The grant is installed, the worker started, and it reads and sends
// to a receiver, retrying, until the test restarts the agent on its disk. Only
// the client it sends with is the test's.

// startWorkers installs g on d as a grant from the control plane does, and
// starts its worker, sending to sink.
func startWorkers(t *testing.T, d *drainManager, g drain.Grant, sink *lokiSink) {
	t.Helper()
	client, idle, retry := drainClient, journalIdle, accessRetryEvery
	drainClient = func(*drainManager, drain.Grant) *http.Client { return sink.srv.Client() }
	journalIdle, accessRetryEvery = 100*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { drainClient, journalIdle, accessRetryEvery = client, idle, retry })
	// Its workers stop before what they read is put back.
	t.Cleanup(d.close)
	if d.statuses == nil {
		d.statuses = map[string]*v.DrainStatus{}
	}
	if err := d.install(drainSnapshot{Expires: time.Now().Add(time.Hour).Unix(), Grants: []drain.Grant{g}}); err != nil {
		t.Fatal(err)
	}
}

// restartAgent stops d's workers and starts an agent again on the same disk,
// as a restart does: what it knows is what its disk holds.
func restartAgent(t *testing.T, d *drainManager) *drainManager {
	t.Helper()
	d.close()
	n := &drainManager{ctx: d.ctx, dir: d.dir, server: d.server, host: d.host, control: d.control, docker: d.docker, store: d.store, system: d.system, access: d.access, meshReady: true}
	n.run = rand.Text()
	n.boot(false)
	t.Cleanup(n.close)
	return n
}

// positioned waits for the worker to write the grant and src's first position:
// what comes after is the drain's.
func positioned(t *testing.T, d *drainManager, g drain.Grant, src string) {
	t.Helper()
	until(t, "the grant's positions", func() bool {
		var p drainCheckpoint
		return p.open(d.path(g.ID+".pos"), g, "srv_one") == nil && p.Sources[drain.ServerKey(src)] != nil
	})
}

// until waits for cond, or fails with what it says.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(25 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// got says the sink has a line holding text.
func got(sink *lokiSink, text string) bool {
	lines := sink.seen()
	return slices.ContainsFunc(lines, func(l string) bool { return strings.Contains(l, text) })
}

// accessDrain is a drain of the access log of an ingress that writes it to a
// file once asked.
func accessDrain(t *testing.T) (*drainManager, drain.Grant, *lokiSink, *fakeAccess) {
	t.Helper()
	d, g, root, sink := serverFixture(t, drain.SourceAccessLogs)
	access := &fakeAccess{file: filepath.Join(root, "dockwell-access.log")}
	d.access = access
	return d, g, sink, access
}

func request(t *testing.T, file, path string, at time.Time) {
	t.Helper()
	appendFile(t, file, `{"ts":`+strconv.FormatFloat(float64(at.UnixNano())/1e9, 'f', 6, 64)+`,"request":{"method":"GET","host":"h","uri":"`+path+`"},"status":200}`+"\n")
}

// H8 and R5: a file that doesn't exist as the grant is written is read from its
// start once it does, as Caddy's access log is made by turning it on.
func TestDrainWorkerReadsAFileMadeAfterTheGrant(t *testing.T) {
	d, g, sink, access := accessDrain(t)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceAccessLogs)
	request(t, access.file, "/first", time.Now())
	until(t, "the first request", func() bool { return got(sink, `"/first"`) })
}

// R5: a file unreadable as the grant is written is read once it's readable,
// from its start, with nothing from before the grant.
func TestDrainWorkerUnreadableFileSendsNothingFromBefore(t *testing.T) {
	d, g, sink, access := accessDrain(t)
	request(t, access.file, "/before", time.Now().Add(-time.Minute))
	if err := os.Chmod(access.file, 0); err != nil {
		t.Fatal(err)
	}
	if f, err := os.Open(access.file); err == nil {
		f.Close()
		t.Skip("this user reads a file of mode 0")
	}
	startWorkers(t, d, g, sink)
	time.Sleep(time.Second)
	if err := os.Chmod(access.file, 0o600); err != nil {
		t.Fatal(err)
	}
	request(t, access.file, "/after", time.Now())
	until(t, "the request after the grant", func() bool { return got(sink, `"/after"`) })
	if got(sink, `"/before"`) {
		t.Fatal("a request from before the grant was sent")
	}
}

// H8 and R5: a request written after the grant, before the source's first read,
// is sent, across a restart in between.
func TestDrainWorkerPositionAtTheGrantSurvivesARestart(t *testing.T) {
	d, g, sink, access := accessDrain(t)
	// A request with no time of its own, first in the file: only its place
	// says it came before the grant.
	appendFile(t, access.file, `{"request":{"method":"GET","host":"h","uri":"/untimed"},"status":200}`+"\n")
	request(t, access.file, "/old", time.Now().Add(-time.Minute))
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceAccessLogs)
	d.close()
	request(t, access.file, "/new", time.Now())
	restartAgent(t, d)
	until(t, "the request from the restart", func() bool { return got(sink, `"/new"`) })
	if got(sink, `"/old"`) || got(sink, `"/untimed"`) {
		t.Fatal("a request from before the grant was sent")
	}
}

// R5: an agent that stopped after writing the grant, before its sources'
// first positions, reads on from the grant's time when it starts again: what
// came between is sent, and nothing from before.
func TestDrainWorkerStopBetweenGrantAndPositions(t *testing.T) {
	d, g, sink, access := accessDrain(t)
	request(t, access.file, "/old", time.Now().Add(-time.Minute))
	// The grant, written alone, as an agent that stopped before the rest.
	var p drainCheckpoint
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.open(d.path(g.ID+".pos"), g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if err := p.save(d.path(g.ID + ".pos")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	request(t, access.file, "/between", time.Now())
	startWorkers(t, d, g, sink)
	until(t, "the request from between", func() bool { return got(sink, `"/between"`) })
	if got(sink, `"/old"`) {
		t.Fatal("a request from before the grant was sent")
	}
}

// R6: the journal sends nothing from before the grant, though a cursor found it
// after one sent, as with the clock set back.
func TestDrainWorkerJournalClockSetBack(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	j := fakeJournal(t, root)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	at := time.Now().Add(time.Second)
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: at, unit: "x", msg: "after the grant"}}, false)
	until(t, "the first entry", func() bool { return got(sink, "after the grant") })
	j.write([]entry{{sid: "aa", seq: 2, boot: "b", at: at.Add(-time.Hour), unit: "x", msg: "before grant"}, {sid: "aa", seq: 3, boot: "b", at: at.Add(time.Second), unit: "x", msg: "and on"}}, true)
	until(t, "the entry after", func() bool { return got(sink, "and on") })
	if got(sink, "before grant") {
		t.Fatal("an entry from before the grant was sent")
	}
}

// R7: rotations whose times tie are read in their order, every one, dated
// ones too, whose names sort the other way from numbered ones.
func TestDrainWorkerRotationsInOrder(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	dir := filepath.Join(root, "var", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "messages")
	now := time.Now().Add(2 * time.Second)
	appendFile(t, path, messagesLine(now.Add(-time.Hour), "old"))
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	d.close()
	appendFile(t, path, messagesLine(now, "first"))
	if err := os.Rename(path, filepath.Join(dir, "messages-20261201")); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, messagesLine(now, "second"))
	if err := os.Rename(path, filepath.Join(dir, "messages-20261202")); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, messagesLine(now, "live"))
	tied := time.Now()
	for _, name := range []string{"messages", "messages-20261201", "messages-20261202"} {
		if err := os.Chtimes(filepath.Join(dir, name), tied, tied); err != nil {
			t.Fatal(err)
		}
	}
	restartAgent(t, d)
	until(t, "the live line", func() bool { return got(sink, "live") })
	if lines := sink.seen(); !slices.Equal(lines, []string{"first", "second", "live"}) {
		t.Fatalf("got %q", lines)
	}
}

// R7: a log made after the grant, and rotated before its first read, is read
// whole, its rotated file first.
func TestDrainWorkerFileMadeAndRotatedBeforeItsRead(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	dir := filepath.Join(root, "var", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// A server with no journal, whose messages file comes after the grant.
	if err := os.WriteFile(filepath.Join(dir, "messages"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "messages")); err != nil {
		t.Fatal(err)
	}
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	d.close()
	now := time.Now().Add(2 * time.Second)
	path := filepath.Join(dir, "messages")
	appendFile(t, path, messagesLine(now, "first"))
	if err := os.Rename(path, filepath.Join(dir, "messages.1")); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, messagesLine(now, "second"))
	restartAgent(t, d)
	until(t, "the second line", func() bool { return got(sink, "second") })
	if lines := sink.seen(); !slices.Equal(lines, []string{"first", "second"}) {
		t.Fatalf("got %q", lines)
	}
}

// R4: a source with no approval on the server isn't granted: nothing is read,
// listed or positioned for it.
func TestDrainNoApprovalIsNoGrant(t *testing.T) {
	d, eng, g := exportFixture(t)
	eng.AddContainer(docker.Container{Name: "/watchtower"})
	g.Spec.Allow = nil
	g.Spec.Sources = []string{drain.SourceSystemLog, drain.SourceAccessLogs}
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_one"}}
	list, _, err := d.sources(t.Context(), g.Spec, &drainInventory{})
	if err != nil || len(list) != 0 {
		t.Fatalf("read %d sources with no approval: %v", len(list), err)
	}
	var p drainCheckpoint
	if err := p.open(filepath.Join(d.dir, "pos"), g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if len(p.Since) != 0 {
		t.Fatalf("authorized %v with no approval", p.Since)
	}
}

// Round 3, low 2: another server's approval is no grant here: the worker
// installed with it reads nothing and takes no grant's time for it.
func TestDrainWorkerAnotherServersApproval(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_two", SourceApprovals: approvals(g.Spec.Sources)}}
	dir := filepath.Join(root, "var", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	startWorkers(t, d, g, sink)
	appendFile(t, filepath.Join(dir, "messages"), messagesLine(time.Now().Add(2*time.Second), "another server's"))
	until(t, "the worker's checkpoint", func() bool {
		_, err := os.Stat(d.path(g.ID + ".pos"))
		return err == nil
	})
	time.Sleep(time.Second)
	var p drainCheckpoint
	if err := p.open(d.path(g.ID+".pos"), g, "srv_two"); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(d.path(g.ID + ".pos"))
	if strings.Contains(string(b), drain.ServerKey(drain.SourceSystemLog)) || got(sink, "another server's") {
		t.Fatalf("srv_one took srv_two's approval: %s", b)
	}
}

// Round 3, high 3: every record is compared with the grant's time at every
// read. Past 10,000 records passed, the reader saves where it is and reads on
// from there, and a record before the grant after that is passed too.
func TestDrainWorkerComparesEveryRecordAfterAResume(t *testing.T) {
	d, g, sink, access := accessDrain(t)
	old := time.Now().Add(-time.Hour)
	var b strings.Builder
	for i := range 12_000 {
		b.WriteString(`{"ts":` + strconv.FormatFloat(float64(old.UnixNano())/1e9, 'f', 6, 64) + `,"request":{"method":"GET","host":"h","uri":"/old-` + strconv.Itoa(i) + `"},"status":200}` + "\n")
	}
	appendFile(t, access.file, b.String())
	request(t, access.file, "/late-old", old)
	// The grant, written by a run that stopped before its positions: the file
	// is read from its start.
	writeGrantAlone(t, d, g)
	time.Sleep(20 * time.Millisecond)
	request(t, access.file, "/new", time.Now())
	startWorkers(t, d, g, sink)
	until(t, "the request after the grant", func() bool { return got(sink, `"/new"`) })
	// One with no time of its own takes none from the line sent before it: cut.
	appendFile(t, access.file, `{"request":{"method":"GET","host":"h","uri":"/untimed"},"status":200}`+"\n")
	request(t, access.file, "/last", time.Now())
	until(t, "the last request", func() bool { return got(sink, `"/last"`) })
	if got(sink, `"/late-old"`) || got(sink, `"/old-`) {
		t.Fatal("a request from before the grant was sent after a resume")
	}
	if got(sink, `"/untimed"`) || !got(sink, `"/new"`) {
		t.Fatal("a request with no time of its own was sent, or one after the grant wasn't")
	}
}

// writeGrantAlone writes g's grant with no positions, as a run that stopped
// before it took them.
func writeGrantAlone(t *testing.T, d *drainManager, g drain.Grant) {
	t.Helper()
	var p drainCheckpoint
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := p.open(d.path(g.ID+".pos"), g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if err := p.save(d.path(g.ID + ".pos")); err != nil {
		t.Fatal(err)
	}
}

// enablingAccess is an ingress that logs a request while it's being turned on.
type enablingAccess struct {
	fakeAccess
	t *testing.T
}

func (f *enablingAccess) AccessLog(ctx context.Context, on bool) (string, error) {
	if on && len(f.calls()) == 0 {
		request(f.t, f.file, "/during-the-enable", time.Now())
	}
	return f.fakeAccess.AccessLog(ctx, on)
}

// Round 3, high 4: a request that comes while the access log is being turned
// on is sent: a first position at a file's end is where it ended before the
// grant's time, and the access log is turned on after.
func TestDrainWorkerSendsARequestDuringTheEnable(t *testing.T) {
	d, g, sink, plain := accessDrain(t)
	request(t, plain.file, "/old", time.Now().Add(-time.Minute))
	d.access = &enablingAccess{fakeAccess: fakeAccess{file: plain.file}, t: t}
	startWorkers(t, d, g, sink)
	until(t, "the request during the enable", func() bool { return got(sink, `"/during-the-enable"`) })
	if got(sink, `"/old"`) {
		t.Fatal("a request from before the grant was sent")
	}
}

// gaps is the gaps the worker saved for src.
func gaps(t *testing.T, d *drainManager, g drain.Grant, src string) uint64 {
	t.Helper()
	var p drainCheckpoint
	if err := p.open(d.path(g.ID+".pos"), g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if cur := p.Sources[drain.ServerKey(src)]; cur != nil {
		return cur.Counts.GetGaps()
	}
	return 0
}

// messagesDrain is a drain of the system log on a server with no journal and
// no /var/log/messages yet.
func messagesDrain(t *testing.T) (*drainManager, drain.Grant, string, *lokiSink) {
	t.Helper()
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	dir := filepath.Join(root, "var", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return d, g, dir, sink
}

// Round 3, high 5: rotations written since the grant that aren't read, past
// MaxRotated, count as a gap.
func TestDrainWorkerRotationsPastTheCapAreAGap(t *testing.T) {
	d, g, dir, sink := messagesDrain(t)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	d.close()
	path := filepath.Join(dir, "messages")
	at := time.Now().Add(2 * time.Second)
	for i := drain.MaxRotated + 2; i >= 1; i-- {
		appendFile(t, filepath.Join(dir, "messages."+strconv.Itoa(i)), messagesLine(at, "rotated "+strconv.Itoa(i)))
	}
	appendFile(t, path, messagesLine(at, "live"))
	restartAgent(t, d)
	until(t, "the live line", func() bool { return got(sink, "live") })
	if n := gaps(t, d, g, drain.SourceSystemLog); n == 0 {
		t.Fatal("rotations past the cap, written since the grant, counted no gap")
	}
}

// Round 3, high 5: a compressed rotation written since the grant isn't read,
// and counts as a gap.
func TestDrainWorkerFreshCompressedRotationIsAGap(t *testing.T) {
	d, g, dir, sink := messagesDrain(t)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	d.close()
	at := time.Now().Add(2 * time.Second)
	appendFile(t, filepath.Join(dir, "messages.1.gz"), "not read")
	appendFile(t, filepath.Join(dir, "messages"), messagesLine(at, "live"))
	restartAgent(t, d)
	until(t, "the live line", func() bool { return got(sink, "live") })
	if n := gaps(t, d, g, drain.SourceSystemLog); n == 0 {
		t.Fatal("a compressed rotation written since the grant counted no gap")
	}
}

// failingAccess is an ingress whose cleanup fails a few times.
type failingAccess struct {
	fakeAccess
	fails int
}

func (f *failingAccess) AccessLog(ctx context.Context, on bool) (string, error) {
	f.mu.Lock()
	if !on && f.fails > 0 {
		f.fails--
		f.asks = append(f.asks, on)
		f.mu.Unlock()
		return "", errors.New("the ingress is down")
	}
	f.mu.Unlock()
	return f.fakeAccess.AccessLog(ctx, on)
}

// R9 and R10: turning the access log off is charged, and a cleanup that fails, or
// that a grant expired while the agent was down left, is done at boot and
// tried again until it's done.
func TestDrainAccessLogOffAtBootRetriedAndCharged(t *testing.T) {
	d, g, _, _ := accessDrain(t)
	access := &failingAccess{fakeAccess: fakeAccess{file: d.access.AccessLogFile()}, fails: 2}
	d.access = access
	if _, err := d.accessLog(t.Context()); err != nil {
		t.Fatal(err)
	}
	// The grant expired while the agent was down.
	if err := d.saveSnapshot(drainSnapshot{Expires: time.Now().Add(-time.Minute).Unix(), Grants: []drain.Grant{g}}); err != nil {
		t.Fatal(err)
	}
	retry := accessRetryEvery
	accessRetryEvery = 100 * time.Millisecond
	t.Cleanup(func() { accessRetryEvery = retry })
	// No room in the budget: off waits for it, and asks nothing uncharged.
	room := int(drain.Budget - d.memory.Used())
	if !d.memory.Take(room) {
		t.Fatal("can't fill the budget")
	}
	n := &drainManager{ctx: d.ctx, dir: d.dir, server: d.server, store: d.store, docker: d.docker, access: access, meshReady: true}
	n.memory.Take(room)
	t.Cleanup(n.close)
	n.boot(false)
	time.Sleep(300 * time.Millisecond)
	if slices.Contains(access.calls(), false) {
		t.Fatal("the access log was turned off with no charge for it")
	}
	n.memory.Give(room)
	until(t, "the access log off", func() bool {
		calls := access.calls()
		return len(calls) >= 4 && !calls[len(calls)-1] && !n.marked()
	})
}

// marked says the access log is on by this agent's doing.
func (d *drainManager) marked() bool {
	d.accessMu.Lock()
	defer d.accessMu.Unlock()
	return d.accessMarked
}
