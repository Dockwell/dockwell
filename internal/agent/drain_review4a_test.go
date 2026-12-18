// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
)

// ADR 0141 slice 4a, review round 1.

// H2: a drain of a server's own sources reads no app's logs, whatever services
// its allowlist names for other sources.
func TestDrainServerSourcesReadNoAppLogs(t *testing.T) {
	d, eng, g := exportFixture(t)
	labels := map[string]string{docker.LabelService: "api", docker.LabelProject: docker.Project("env_shop"), docker.LabelNumber: "1"}
	c := eng.AddContainer(docker.Container{Name: "api", Config: docker.Config{Labels: labels}})
	ctx := resource.WithDeploy(t.Context(), resource.Deploy{ResourceID: "svc_api", Revision: 1})
	if err := d.bind(ctx, container.Target{Service: "api", Scope: "env_shop", Number: 1, Scoped: true}, c.ID, "image", nil); err != nil {
		t.Fatal(err)
	}
	g.Spec.Sources = []string{drain.SourceAccessLogs, drain.SourceUnmanagedLogs, drain.SourceContainerMetrics}
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_one", SourceApprovals: approvals(g.Spec.Sources)}}
	list, _, err := d.sources(t.Context(), g.Spec, &drainInventory{})
	if err != nil {
		t.Fatal(err)
	}
	for _, src := range list {
		if src.Container == c.ID {
			t.Fatal("an app's container was read for a drain that doesn't send app logs")
		}
	}
	var p drainCheckpoint
	if err := p.load(filepath.Join(d.dir, "pos"), g); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.Since["svc_api"]; ok {
		t.Fatal("an app is authorized for a drain that doesn't send its logs")
	}
}

// H4: a source turned off and on again starts afresh, though another stayed on.
func TestDrainServerSourceRunsAreTheirOwn(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog, drain.SourceAccessLogs)
	j := fakeJournal(t, root)
	d.access = &fakeAccess{file: filepath.Join(root, "dockwell-access.log")}
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	round(t, x, src, sink, true)
	before := time.Now().Add(-time.Hour)
	_ = before
	// The system log went off at revision 2 and on again at 3; access logs
	// stayed on. This agent missed revision 2.
	g.Spec.Servers[0].SourceApprovals = map[string]int64{drain.SourceSystemLog: 3, drain.SourceAccessLogs: 1}
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: time.Now(), unit: "x", msg: "while disabled"}}, false)
	time.Sleep(10 * time.Millisecond)
	x2 := startRun(t, d, g, sink)
	if got := round(t, x2, src, sink, true); len(got) != 0 {
		t.Fatalf("a source turned on again sent what came while it was off: %q", got)
	}
	if x2.p.Approval[drain.ServerKey(drain.SourceAccessLogs)] != 1 {
		t.Fatal("the source that stayed on lost its run")
	}
}

// H5: the journal sends nothing from before the grant, to the nanosecond.
func TestDrainJournalFiltersBeforeTheGrantExactly(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	j := fakeJournal(t, root)
	key := drain.ServerKey(drain.SourceSystemLog)
	second := time.Now().Truncate(time.Second).Add(time.Second)
	for !time.Now().After(second.Add(950 * time.Millisecond)) {
		time.Sleep(10 * time.Millisecond)
	}
	x := startRun(t, d, g, sink)
	// The grant began 900 ms into a second; an entry 837 ms before it is in
	// the same second.
	x.p.Since[key] = second.Add(900 * time.Millisecond).UnixNano()
	delete(x.p.Sources, key)
	x.prepare(t.Context())
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: second.Add(63 * time.Millisecond), unit: "x", msg: "before the grant"}, {sid: "aa", seq: 2, boot: "b", at: second.Add(950 * time.Millisecond), unit: "x", msg: "after"}}, false)
	src := d.serverSources(g.Spec)[0]
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"after"}) {
		t.Fatalf("got %q", got)
	}
}

// H6: journalctl prints every field whole, and a message it couldn't is cut,
// never an empty line sent.
func TestDrainJournalLongMessageIsCut(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	j := fakeJournal(t, root)
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	round(t, x, src, sink, true)
	at := time.Now().Add(time.Second)
	j.write([]entry{{sid: "aa", seq: 1, boot: "b", at: at, unit: "x", msg: "\x00null"}, {sid: "aa", seq: 2, boot: "b", at: at, unit: "x", msg: "next"}}, false)
	got := round(t, x, src, sink, true)
	if !slices.Equal(got, []string{"next"}) {
		t.Fatalf("got %q", got)
	}
	c := x.p.Sources[src.Container].Counts
	if c.GetCut() != 1 || c.GetSent() != 1 {
		t.Fatalf("counts %+v", c)
	}
	if args, _ := os.ReadFile(j.args); !strings.Contains(string(args), "--all") {
		t.Fatalf("journalctl was asked %s", args)
	}
}

// H7: two rotations are read in order, each to its end; and a position whose file
// is gone is a gap from its time.
func TestDrainMessagesFollowsTheRotationChain(t *testing.T) {
	d, g, root, sink := serverFixture(t, drain.SourceSystemLog)
	dir := filepath.Join(root, "var", "log")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "messages")
	now := time.Now()
	appendFile(t, path, messagesLine(now, "old"))
	x := startRun(t, d, g, sink)
	src := d.serverSources(g.Spec)[0]
	round(t, x, src, sink, true)
	appendFile(t, path, messagesLine(now, "a"))
	mv := func(from, to string) {
		t.Helper()
		time.Sleep(20 * time.Millisecond)
		if err := os.Rename(filepath.Join(dir, from), filepath.Join(dir, to)); err != nil {
			t.Fatal(err)
		}
	}
	mv("messages", "messages.1")
	appendFile(t, filepath.Join(dir, "messages.1"), messagesLine(now, "b"))
	time.Sleep(20 * time.Millisecond)
	appendFile(t, path, messagesLine(now, "c"))
	mv("messages.1", "messages.2")
	mv("messages", "messages.1")
	appendFile(t, filepath.Join(dir, "messages.1"), messagesLine(now, "d"))
	time.Sleep(20 * time.Millisecond)
	appendFile(t, path, messagesLine(now, "e"))
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"a", "b", "c", "d", "e"}) {
		t.Fatalf("across two rotations, got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetGaps() != 0 {
		t.Fatalf("two rotations counted a gap: %+v", c)
	}
	for _, name := range []string{"messages.1", "messages.2"} {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	appendFile(t, path, messagesLine(now, "f"))
	mv("messages", "messages.1")
	if err := os.Remove(filepath.Join(dir, "messages.1")); err != nil {
		t.Fatal(err)
	}
	appendFile(t, path, messagesLine(now, "g"))
	if got := round(t, x, src, sink, true); !slices.Equal(got, []string{"g"}) {
		t.Fatalf("got %q", got)
	}
	if c := x.p.Sources[src.Container].Counts; c.GetGaps() != 1 {
		t.Fatalf("a rotation gone counted %d gaps", c.GetGaps())
	}
}

// H10: Docker's list is streamed, and only the strangers read are kept, within
// a charge.
func TestDrainUnmanagedListIsBounded(t *testing.T) {
	d, eng, g := exportFixture(t)
	g.Spec.Allow, g.Spec.Sources = nil, []string{drain.SourceUnmanagedLogs}
	g.Spec.Servers = []*r.DrainServer{{Server: "srv_one", SourceApprovals: approvals(g.Spec.Sources)}}
	for i := range 1250 {
		eng.AddContainer(docker.Container{Name: fmt.Sprintf("/stranger-%04d", i)})
	}
	seen := &drainInventory{tracked: map[string]*drainCursor{}}
	list, code, err := d.sources(t.Context(), g.Spec, seen)
	if err != nil || len(list) != drain.MaxUnmanaged || code != "unmanaged_limit" || list[0].Name != "stranger-0000" {
		t.Fatalf("%d read, %q, %v", len(list), code, err)
	}
	if len(seen.live) > drain.MaxUnmanaged {
		t.Fatalf("%d containers kept", len(seen.live))
	}
	// The list is charged: with no room, nothing is read.
	room := int(drain.Budget - d.memory.Used())
	if !d.memory.Take(room) {
		t.Fatal("can't fill the budget")
	}
	if _, code, _ := d.sources(t.Context(), g.Spec, seen); code != "limit" {
		t.Fatalf("an unbudgeted list read as %q", code)
	}
	d.memory.Give(room)
}

// M2: a grant's expiry turns the access log off.
func TestDrainExpiryTurnsTheAccessLogOff(t *testing.T) {
	d, g, root, _ := serverFixture(t, drain.SourceAccessLogs)
	access := &fakeAccess{file: filepath.Join(root, "dockwell-access.log")}
	d.access = access
	if _, err := d.accessLog(t.Context()); err != nil {
		t.Fatal(err)
	}
	d.drainRuntime = nil
	d.ctx = t.Context()
	if err := d.install(drainSnapshot{Expires: time.Now().Add(1200*time.Millisecond).Unix() + 1, Grants: []drain.Grant{g}}); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && !slices.Contains(access.calls(), false) {
		time.Sleep(50 * time.Millisecond)
	}
	if !slices.Contains(access.calls(), false) {
		t.Fatalf("the access log stayed on past the grant: %v", access.calls())
	}
	_ = v.DrainStatus{}
	_ = context.Background
}
