// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/drain"
)

// ADR 0141 slice 4a, review round 4.

// inZones runs a test again in a process whose local time is each zone, as a
// server outside UTC has it, and reports how each went.
func inZones(t *testing.T, run func(t *testing.T)) {
	t.Helper()
	if os.Getenv("DOCKWELL_TEST_ZONE") != "" {
		run(t)
		return
	}
	for _, zone := range []string{"Asia/Tokyo", "America/Los_Angeles"} {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1")
		cmd.Env = append(os.Environ(), "TZ="+zone, "DOCKWELL_TEST_ZONE="+zone)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("in %s: %v\n%s", zone, err, out)
		}
	}
}

// syslogLine is a line of /var/log/messages as traditional syslog writes it:
// the server's local time, with no zone.
func syslogLine(at time.Time, msg string) string {
	return at.Local().Format("Jan _2 15:04:05") + " one prog[7]: " + msg + "\n"
}

// Round 4, high 1: a syslog line's time is the server's local time. On a
// server east of UTC, a line from an hour before the grant isn't sent; west
// of it, a line after the grant is.
func TestDrainWorkerSyslogTimeIsLocal(t *testing.T) {
	inZones(t, func(t *testing.T) {
		d, g, dir, sink := messagesDrain(t)
		startWorkers(t, d, g, sink)
		positioned(t, d, g, drain.SourceSystemLog)
		appendFile(t, filepath.Join(dir, "messages"), syslogLine(time.Now().Add(-time.Hour), "an hour before")+syslogLine(time.Now().Add(2*time.Second), "after the grant"))
		until(t, "the line after the grant", func() bool { return got(sink, "after the grant") })
		if got(sink, "an hour before") {
			t.Fatal("a line from before the grant was sent")
		}
	})
}

// Round 4, medium 3: a rotation scan that stops at its bound, in a folder of
// more than MaxRotationEntries files, may have missed rotations written since
// the grant: one gap is counted.
func TestDrainWorkerRotationScanAtItsBoundIsAGap(t *testing.T) {
	d, g, dir, sink := messagesDrain(t)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	d.close()
	at := time.Now().Add(2 * time.Second)
	appendFile(t, filepath.Join(dir, "messages.1"), messagesLine(at, "rotated, past the scan"))
	for i := range 40 * drain.MaxRotationEntries {
		f, err := os.Create(filepath.Join(dir, "other-"+strconv.Itoa(i)))
		if err != nil {
			t.Fatal(err)
		}
		_ = f.Close()
	}
	appendFile(t, filepath.Join(dir, "messages"), messagesLine(at, "live"))
	restartAgent(t, d)
	until(t, "the live line", func() bool { return got(sink, "live") })
	if n := gaps(t, d, g, drain.SourceSystemLog); n == 0 && !got(sink, "rotated, past the scan") {
		t.Fatal("a rotation the scan didn't reach was lost without a gap")
	}
}

// checkingAccess is an ingress that, as it's turned on, notes whether the
// drain's first checkpoint is on disk, then logs a request.
type checkingAccess struct {
	fakeAccess
	t     *testing.T
	saved func() bool
	ok    atomic.Int32
}

func (f *checkingAccess) AccessLog(ctx context.Context, on bool) (string, error) {
	if on && len(f.calls()) == 0 {
		if f.saved() {
			f.ok.Store(1)
		} else {
			f.ok.Store(2)
		}
		request(f.t, f.file, "/during-the-enable", time.Now())
	}
	return f.fakeAccess.AccessLog(ctx, on)
}

// Round 4, medium 4: the first checkpoint, the access log's position with it,
// is saved before the access log is turned on, so an agent that stops while
// it's being turned on reads on from there, and loses no request.
func TestDrainWorkerSavesBeforeTheEnable(t *testing.T) {
	d, g, sink, plain := accessDrain(t)
	access := &checkingAccess{fakeAccess: fakeAccess{file: plain.file}, t: t}
	access.saved = func() bool {
		var p drainCheckpoint
		b, err := os.ReadFile(d.path(g.ID + ".pos"))
		return err == nil && json.Unmarshal(b, &p) == nil && p.Sources[drain.ServerKey(drain.SourceAccessLogs)] != nil
	}
	d.access = access
	startWorkers(t, d, g, sink)
	until(t, "the request during the enable", func() bool { return got(sink, `"/during-the-enable"`) })
	if access.ok.Load() != 1 {
		t.Fatal("the access log was turned on before the drain's first checkpoint was saved")
	}
}

// cuts is the lines the worker saved as cut for src.
func cuts(t *testing.T, d *drainManager, g drain.Grant, src string) uint64 {
	t.Helper()
	var p drainCheckpoint
	if err := p.open(d.path(g.ID+".pos"), g, "srv_one"); err != nil {
		t.Fatal(err)
	}
	if cur := p.Sources[drain.ServerKey(src)]; cur != nil {
		return cur.Counts.GetCut()
	}
	return 0
}

// Round 4, low 7: a journal entry with no time of its own is passed as cut,
// as a file's is, never as from before the grant.
func TestDrainWorkerJournalEntryWithNoTimeIsCut(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	j := fakeJournal(t, root)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceSystemLog)
	at := time.Now().Add(time.Second)
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: at, unit: "x", msg: "no time", untimed: true}, {sid: "aa", seq: 2, boot: "b", at: at.Add(time.Second), unit: "x", msg: "timed"}}, false)
	until(t, "the timed entry", func() bool { return got(sink, "timed") })
	if got(sink, "no time") {
		t.Fatal("an entry with no time was sent")
	}
	until(t, "the untimed entry counted as cut", func() bool { return cuts(t, d, g, drain.SourceSystemLog) > 0 })
}

// Round 4, low 8: a compressed rotation of the access log, written since the
// grant, isn't read, and counts as a gap, as the system log's does.
func TestDrainWorkerCompressedAccessRotationIsAGap(t *testing.T) {
	d, g, sink, access := accessDrain(t)
	startWorkers(t, d, g, sink)
	positioned(t, d, g, drain.SourceAccessLogs)
	d.close()
	appendFile(t, filepath.Join(filepath.Dir(access.file), "dockwell-access-2026-12-18T00-00-00.000.log.gz"), "not read")
	if err := os.Remove(access.file); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	request(t, access.file, "/live", time.Now().Add(time.Second))
	restartAgent(t, d)
	until(t, "the live request", func() bool { return got(sink, `"/live"`) })
	if n := gaps(t, d, g, drain.SourceAccessLogs); n == 0 {
		t.Fatal("a compressed access log rotation written since the grant counted no gap")
	}
}
