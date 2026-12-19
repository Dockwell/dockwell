// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

// Charged for the lifetime of each open checkpoint, including load/save.
const checkpointBytes = drain.CheckpointBytes

// batched is a record in the batch: the position its delivery saves, which
// lines passed after it move on, its own time, which the endpoint's time
// limit is checked by, and the counts of the lines passed with it, its own
// cut included. Those counts are final only once its position is saved, so a
// restart that reads them again counts them once (ADR 0141 section 4).
type batched struct {
	logs.Position
	at                    int64
	filtered, cut, tooOld uint32
}

type drainCursor struct {
	// Set from the inventory, never trusted to the checkpoint.
	unmanagedID string
	Service     string
	Position    logs.Position
	Counts      *v.DrainCounts
}
type drainCheckpoint struct {
	From     int64
	Since    map[string]int64
	Approval map[string]int64
	Last     int64
	Blocked  int64
	Sources  map[string]*drainCursor
	saved    time.Time
	pending  int
}

func replica(n int) string { return strconv.Itoa(n) }
func (p *drainCheckpoint) save(path string) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".position-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	data, err := json.Marshal(p)
	if err == nil && len(data) > checkpointBytes {
		err = errors.New("the log drain position file is full")
	}
	if err == nil {
		_, err = f.Write(data)
	}
	if err == nil && time.Since(p.saved) >= time.Second {
		err = f.Sync()
		p.saved = time.Now()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	p.pending = 0
	return os.Rename(f.Name(), path)
}

func (p *drainCheckpoint) load(path string, g drain.Grant, server string) error {
	if err := p.open(path, g, server); err != nil {
		return err
	}
	return p.save(path)
}

// open reads a drain's positions and its grants' times on server, for the
// caller to save with what it adds: the grant and its first positions in one
// write.
func (p *drainCheckpoint) open(path string, g drain.Grant, server string) error {
	now := time.Now().UnixNano()
	f, err := os.Open(path) //nolint:gosec // server-issued drain ID
	switch {
	case errors.Is(err, os.ErrNotExist):
		p.From = now
		p.Sources = map[string]*drainCursor{}
	case err != nil:
		return err
	default:
		defer f.Close()
		info, err := f.Stat()
		if err != nil || !info.Mode().IsRegular() || info.Size() > checkpointBytes {
			return errors.New("invalid log drain position file")
		}
		data, err := io.ReadAll(io.LimitReader(f, checkpointBytes+1))
		if err != nil || len(data) > checkpointBytes || json.Unmarshal(data, p) != nil || p.Sources == nil || p.From == 0 {
			return errors.New("the drain position cannot be read")
		}
	}
	// A server can miss the entire interval between removal and reapproval.
	// Only an uninterrupted authorization can resume from its old cursor.
	approval := make(map[string]int64, len(g.Spec.GetAllow()))
	since := make(map[string]int64, len(g.Spec.GetAllow()))
	authorize := func(service string, revision int64) {
		approval[service] = revision
		at := p.Since[service]
		if at <= 0 || p.Approval[service] != revision {
			at = now
		}
		since[service] = at
	}
	// A service is read for app logs alone: its allowlist serves metrics too.
	if drain.Logs(g.Spec.GetSources()) {
		for _, a := range g.Spec.GetAllow() {
			authorize(a.GetService(), a.GetApprovalRevision())
		}
	}
	// A server's own sources each have a run of their own on this server,
	// with the revision that began it, read by gate B alone. A source with
	// none, or another server's, isn't granted here.
	for _, src := range drain.ServerSources(g.Spec.GetSources()) {
		if revision := approvalOf(g.Spec, server, src); revision > 0 {
			authorize(drain.ServerKey(src), revision)
		}
	}
	for id, cur := range p.Sources {
		if cur == nil || since[cur.Service] == 0 || p.Since[cur.Service] <= 0 || p.Approval[cur.Service] != approval[cur.Service] {
			delete(p.Sources, id)
		}
	}
	p.Since, p.Approval = since, approval
	return nil
}

type exportRun struct {
	d         *drainManager
	stop      context.CancelFunc
	g         drain.Grant
	path      string
	p         drainCheckpoint
	sender    drain.Sender
	behind    int64
	bytes     int64
	failed    string
	lastWrite time.Time
	measured  time.Time
	lastLag   int64
	growing   bool
	gapUntil  time.Time
	// gapCode is the gap that's shown while gapUntil lasts: a source's lines
	// lost to rotation, or a journal vacuumed before they were sent.
	gapCode string
	// quiet is when each quiet journal source is read again.
	quiet map[string]time.Time
	live  []string
	kept  []string
	// written is syslog's last batch written: its source and the times of
	// its first and last records. A connection that drops after it can't
	// say whether it arrived (ADR 0141 section 5).
	written                *drainCursor
	writtenFrom, writtenTo int64
	// clock is the time an endpoint's time limits are checked by, and pause
	// a retry's wait: time.Now and a sleep, or a test's.
	clock func() time.Time
	pause func(context.Context, time.Duration) bool
	// opened is when this run opened its checkpoint: a grant written then is
	// written with its sources' first positions. ends is where each file
	// source ended before then.
	opened int64
	ends   map[string]fileEnd
}

// now is the time the endpoint's time limits are checked by.
func (x *exportRun) now() time.Time {
	if x.clock != nil {
		return x.clock()
	}
	return time.Now()
}

// wait waits out a retry, or reports the run stopped.
func (x *exportRun) wait(ctx context.Context, d time.Duration) bool {
	if x.pause != nil {
		return x.pause(ctx, d)
	}
	return sleep(ctx, d)
}

// A complete inventory includes authenticated kept logs. Keep an archived
// cursor through its last read, but never publish it as a live container.
func (x *exportRun) inventory(sources []drainSource, seen drainInventory) error {
	x.live = x.live[:0]
	for i := range sources {
		src := &sources[i]
		if src.kept == nil && len(x.live) < 1024 {
			x.live = append(x.live, src.Container)
		}
	}
	if seen.incomplete || seen.live == nil {
		return nil
	}
	before := len(x.p.Sources)
	for id, cur := range x.p.Sources {
		// A syslog batch's source is kept while a gap may still land on it,
		// and a server's own source while it's granted, as load says.
		if cur == x.written || strings.HasPrefix(id, "server:") {
			continue
		}
		if !seen.live[id] && !seen.archived[id[:min(12, len(id))]] {
			delete(x.p.Sources, id)
		}
	}
	if len(x.p.Sources) != before {
		return x.p.save(x.path)
	}
	return nil
}

func (x *exportRun) cursor(src drainSource) *drainCursor {
	if cur := x.p.Sources[src.Container]; cur != nil && cur.Service == src.Service {
		return cur
	}
	// Gate C: a position begins at its grant; a server source's by startOf,
	// made with its grant (prepare).
	pos := logs.Position{Identity: drain.Identity{Time: x.p.Since[src.Service]}}
	if src.kind != "" {
		pos = x.startOf(src)
	}
	cur := &drainCursor{Service: src.Service, Position: pos, Counts: &v.DrainCounts{Service: src.Service}}
	x.p.Sources[src.Container] = cur
	return cur
}

// A kept source starts only once the reader gets to it. A stalled sibling
// or missing masking history can leave an eligible archive unopened. Keep
// reporting starts for the life of this grant in case a heartbeat is lost.
func (x *exportRun) startKept(service string) {
	if i, ok := slices.BinarySearch(x.kept, service); !ok {
		x.kept = slices.Insert(x.kept, i, service)
	}
}

func (x *exportRun) status(code string) {
	now := time.Now()
	if code == "gap" || code == "journal_gap" {
		x.gapUntil, x.gapCode = now.Add(12*time.Minute), code
	}
	if code == "sending" && now.Before(x.gapUntil) {
		code = x.gapCode
	}
	if x.behind == 0 {
		x.growing = false
		x.lastLag = 0
		x.measured = now
	} else if now.Sub(x.measured) >= 30*time.Second {
		x.growing = !x.measured.IsZero() && x.behind > x.lastLag
		x.lastLag, x.measured = x.behind, now
	}
	st := &v.DrainStatus{Growing: x.growing, Server: x.d.server, Drain: x.g.ID, Code: code, LastAccepted: x.p.Last, BehindSeconds: x.behind, BehindBytes: x.bytes}
	st.KeptServices = slices.Clone(x.kept)
	for _, id := range x.live {
		if cur := x.p.Sources[id]; cur != nil {
			st.Sources = append(st.Sources, proto.CloneOf(cur.Counts))
		}
	}
	x.d.mu.Lock()
	x.d.statuses[x.g.ID] = st
	x.d.mu.Unlock()
}

// beside runs f beside the drain's logs, and returns what stops it and waits
// for it.
func beside(ctx context.Context, f func(context.Context)) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var done sync.WaitGroup
	done.Go(func() { f(ctx) })
	return func() {
		cancel()
		done.Wait()
	}
}

// release lets go of the batch, if the logs hold it, before stopping the
// metrics: their sender may be waiting for it.
func release(shared *sync.Mutex, held *bool, stopMetrics func()) {
	if *held {
		*held = false
		shared.Unlock()
	}
	stopMetrics()
}

func (d *drainManager) runDrain(ctx context.Context, g drain.Grant) {
	d.export(ctx, g, drainClient(d, g))
}

// drainClient is the client a drain sends with, through the destination
// policy; a test of the worker's lifecycle gives its own receiver's.
var drainClient = func(d *drainManager, g drain.Grant) *http.Client {
	return drain.ClientFor(g.Connection, d.policy().Dialer(g.Spec.GetPrivateDestination()))
}

func (d *drainManager) export(ctx context.Context, g drain.Grant, client *http.Client) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	x := exportRun{d: d, g: g, path: d.path(g.ID + ".pos"), lastWrite: time.Now(), stop: cancel, quiet: map[string]time.Time{}}
	logsOn := drain.Reads(g.Spec.GetSources())
	if d.stopped(g) {
		x.status("key")
		return
	}
	// A drain of metrics alone keeps no log position: logs enabled later
	// start from then (ADR 0141 section 1).
	if logsOn {
		if !d.memory.Take(checkpointBytes) {
			x.status("limit")
			return
		}
		defer d.memory.Give(checkpointBytes)
		// Gate C: the grant and its sources' first positions are one write,
		// each file's taken where it ended before the grant's time.
		x.opened = time.Now().UnixNano()
		x.ends = x.fileEnds()
		if x.p.open(x.path, g, d.server) != nil {
			x.status("checkpoint")
			return
		}
		x.prepare()
		if x.p.save(x.path) != nil {
			x.status("checkpoint")
			return
		}
		x.turnOn(ctx)
		if x.p.Blocked != 0 && x.p.Blocked == g.Spec.GetConnectionRevision() {
			x.status("key")
			return
		}
	}
	// One connection, with gRPC's framing and receipt, and the fixed-size
	// index of batch positions: what drain.Fixed admits.
	workerBytes := drain.WorkerBytes + drain.KindBytes(g.Connection)
	if drain.GRPC(g.Connection) {
		workerBytes += drain.H2Bytes + drain.ReceiptInflate
	}
	if !d.memory.Take(workerBytes) {
		x.status("limit")
		return
	}
	defer d.memory.Give(workerBytes)
	batch := drain.NewBatch(&d.memory, false)
	if batch == nil {
		x.status("limit")
		return
	}
	defer batch.Close()
	x.sender = drain.Sender{Spec: g.Connection, Client: client, Zip: &d.zip}
	defer x.sender.Client.CloseIdleConnections()
	defer x.sender.Close()
	// Metrics share the drain's batch and connection with its logs, in turn.
	var shared sync.Mutex
	held := false
	stopMetrics := func() {}
	if drain.Metrics(g.Spec.GetSources()) {
		stopMetrics = beside(ctx, func(ctx context.Context) {
			sender := drain.Sender{Spec: g.Connection, Client: client, Zip: &d.zip}
			d.exportMetrics(ctx, g, &sender, batch, &shared, x.p.From, cancel)
		})
	}
	defer release(&shared, &held, stopMetrics)
	defer func() {
		if d.stopped(g) {
			x.status("key")
		}
	}()
	if !logsOn {
		<-ctx.Done()
		return
	}
	x.status("sending")
	idleAPI := time.Duration(0)
	var positions []batched
	for ctx.Err() == nil {
		seen := drainInventory{tracked: x.p.Sources}
		sources, code, err := d.sources(ctx, g.Spec, &seen)
		if err != nil {
			x.status(code)
			if !sleep(ctx, 5*time.Second) {
				return
			}
			continue
		}
		if err = x.inventory(sources, seen); err != nil {
			x.status("checkpoint")
			return
		}
		// Only container logs need Docker's data root.
		info := &docker.Info{}
		if slices.ContainsFunc(sources, func(src drainSource) bool { return src.kind == "" || src.kind == drain.SourceUnmanagedLogs }) {
			if info, err = d.docker.Info(ctx); err != nil {
				x.status("docker")
				if !sleep(ctx, 5*time.Second) {
					return
				}
				continue
			}
		}
		start := time.Now()
		x.failed = code
		// Release API slots after a container is replaced or archived.
		d.reading.Lock()
		for slot := range d.api {
			id, mine := strings.CutPrefix(slot, g.ID+"/")
			if mine && !slices.ContainsFunc(sources, func(src drainSource) bool { return src.Container == id && src.kept == nil }) {
				delete(d.api, slot)
			}
		}
		d.reading.Unlock()
		pace := max(1, int(g.Spec.GetPace()))
		used := 0
		allAPI := len(sources) > 0
		pending := x.p.pending

		for i := range sources {
			src := &sources[i]
			if ctx.Err() != nil {
				return
			}
			previous := x.p.Sources[src.Container]
			cur := x.cursor(*src)
			if previous != cur {
				if err = x.p.save(x.path); err != nil {
					x.status("checkpoint")
					return
				}
			}
			shared.Lock()
			held = true
			batch.ResetFor(g.Connection, x.g.Legacy)
			positions = positions[:0]
			d.reading.Lock()
			n, reason := x.collect(ctx, *src, cur, info.DockerRootDir, max(1, pace/max(len(sources), 1)), batch, &positions)
			d.reading.Unlock()
			allAPI = allAPI && reason == "api"
			if reason != "" && (x.failed == "" || reason != "api") {
				x.failed = reason
			}
			if batch.Len() > 0 {
				x.bytes = int64(n)
				x.behind = max(0, time.Now().Unix()-positions[0].at/int64(time.Second))
				if !x.deliver(ctx, cur, batch, positions) {
					return
				}
				x.bytes = 0
			} else if err = x.saveFiltered(time.Now()); err != nil {
				x.status("checkpoint")
				return
			}
			shared.Unlock()
			held = false
			used += n
			if wait := drain.PaceDelay(used, pace, time.Since(start)); wait > 0 && !sleep(ctx, wait) {
				return
			}
		}
		if x.failed == "" {
			x.failed = "sending"
		}
		if used == 0 {
			x.bytes = 0
			x.behind = 0
		}
		x.status(x.failed)
		// API snapshots have no file notification. A quiet source
		// otherwise repeats list, info, inspect and log reads every
		// second. Only back off empty API-only scans, never a file or
		// a scan making filtered progress.
		if allAPI && used == 0 && x.p.pending == pending {
			idleAPI = min(5*time.Second, max(time.Second, idleAPI*2))
			if !sleep(ctx, idleAPI) {
				return
			}
			continue
		}
		idleAPI = 0
		if used == 0 && !d.watch.wait(ctx) {
			return
		}
	}
}

// settle moves a source past delivered records: their position, and the
// counts of the lines passed with them, which are final now, with expired of
// them dropped as TOO_OLD.
func (x *exportRun) settle(cur *drainCursor, delivered []batched, expired int) {
	cur.Counts.TooOld += uint64(expired) //nolint:gosec // within the batch
	for i := range delivered {
		e := &delivered[i]
		cur.Counts.Filtered += uint64(e.filtered)
		cur.Counts.Cut += uint64(e.cut)
		cur.Counts.TooOld += uint64(e.tooOld)
	}
	cur.Position = delivered[len(delivered)-1].Position
}

// nextExpired is the index of the first record past the endpoint's time
// limit, or -1.
func (x *exportRun) nextExpired(positions []batched) int {
	if x.g.Connection.GetDatadog() == nil {
		return -1
	}
	oldest := x.now().Add(-drain.DatadogLogAge).UnixNano()
	for i := range positions {
		if positions[i].at < oldest {
			return i
		}
	}
	return -1
}

// expired counts the leading records past the endpoint's time limit: Datadog
// takes lines up to 18 hours old.
func (x *exportRun) expired(positions []batched) int {
	if x.g.Connection.GetDatadog() == nil {
		return 0
	}
	oldest := x.now().Add(-drain.DatadogLogAge).UnixNano()
	n := 0
	for n < len(positions) && positions[n].at < oldest {
		n++
	}
	return n
}

func (x *exportRun) saveFiltered(now time.Time) error {
	if x.p.pending == 0 || x.p.pending < 10000 && now.Sub(x.lastWrite) < 30*time.Second {
		return nil
	}
	if err := x.p.save(x.path); err != nil {
		return err
	}
	x.lastWrite = now
	return nil
}

func (x *exportRun) collect(ctx context.Context, src drainSource, cur *drainCursor, root string, quota int, batch *drain.Batch, positions *[]batched) (int, string) {
	if src.kind != "" && src.kind != drain.SourceUnmanagedLogs {
		return x.collectServer(ctx, src, cur, quota, batch, positions)
	}
	var matcher *drain.Masker
	var err error
	var instance, revision string
	if src.kind == drain.SourceUnmanagedLogs {
		cur.unmanagedID = src.Container
		if ok, code := x.d.mayReadUnmanaged(src.Container); !ok {
			return 0, code
		}
	} else {
		// Match one source at a time. The 512 KiB matcher is built from
		// at most 256 KiB each of sealed, decrypted and decoded history.
		const masking = drain.MaskingBytes
		if !x.d.memory.Take(masking) {
			return 0, "limit"
		}
		matcher, err = x.d.matcher(src.drainBinding)
		// The sealed and decrypted input buffers have left scope. Only the
		// decoded strings and matcher overlap the reader.
		x.d.memory.Give(512 << 10)
		defer x.d.memory.Give(masking - (512 << 10))
		if err != nil {
			return 0, "mask"
		}
		revision = replica(src.Revision)
		instance = drain.Instance(x.g.Spec.GetReplicaKey(), src.Service, x.d.server, src.Replica)
	}
	var size int
	minimum := slices.Index(levels, x.g.Spec.GetMinLevel())
	start := time.Now()
	// Datadog takes lines up to 18 hours old: an older one is dropped as
	// TOO_OLD, counted, before it's sent (ADR 0141 section 5).
	oldest := int64(math.MinInt64)
	if x.g.Connection.GetDatadog() != nil {
		oldest = x.now().Add(-drain.DatadogLogAge).UnixNano()
	}
	// A cut with no time can advance even an app's cursor before its
	// first dated line. In that case the reader's initial seek no longer
	// filters records before the grant. Unmasked logs always check each
	// line because fragments can finish out of order on the two streams.
	grant := x.p.Since[src.Service]
	checkGrant := src.kind == drain.SourceUnmanagedLogs || cur.Position.Stream != "" && cur.Position.Time <= grant
	each := func(line logs.ExportLine) bool {
		if ctx.Err() != nil {
			return false
		}
		if checkGrant && !line.NoTime && line.Time < grant {
			return true
		}
		if line.Gap {
			x.failed = "gap"
			cur.Counts.Gaps++
			cur.Counts.GapStart = cur.Position.Time
			cur.Counts.GapEnd = line.Time
		}
		if x.d.panel != nil {
			x.d.panel.PaceExport(ctx, len(line.Text))
		}
		level := int(logs.ReadLevel(line.Text))
		if level == 0 {
			level = 2
		}
		var text string
		var cut bool
		if matcher != nil {
			text, cut = matcher.Line(line.Text, line.Cut)
		} else {
			raw, truncated := drain.CutText(line.Text)
			valid, extra := drain.CutText([]byte(strings.ToValidUTF8(string(raw), "�")))
			text, cut = string(valid), truncated || extra
		}
		// A line passed counts with its position: at once before the
		// batch's first record, or else with the record before it.
		var filtered, cuts, tooOld uint32
		switch {
		case line.Cut:
			cuts = 1
		case level < minimum:
			filtered = 1
		case line.Time < oldest:
			tooOld = 1
		default:
			rec := drain.Record{At: line.Time, Level: levels[level], Text: text, Stream: line.Stream, Replica: instance, Revision: revision, Source: src.kind, Container: src.Container, Name: src.Name, Image: src.Image, UID: line.UID(src.Container), Service: src.Name, Project: src.allow.GetProjectName(), Environment: src.allow.GetEnvironmentName(), Host: x.d.host}
			if !batch.Append(rec) {
				return false
			}
			if *positions == nil {
				*positions = make([]batched, 0, drain.MaxRecords)
			}
			entry := batched{Position: line.Position, at: line.Time}
			if cut || batch.Cut {
				entry.cut = 1
			}
			*positions = append(*positions, entry)
			size += len(text)
			return size < quota && batch.Len() < drain.MaxRecords && time.Since(start) < 2*time.Second
		}
		if batch.Len() == 0 {
			cur.Counts.Filtered += uint64(filtered)
			cur.Counts.Cut += uint64(cuts)
			cur.Counts.TooOld += uint64(tooOld)
			cur.Position = line.Position
			x.p.pending++
		} else {
			e := &(*positions)[batch.Len()-1]
			e.filtered, e.cut, e.tooOld = e.filtered+filtered, e.cut+cuts, e.tooOld+tooOld
			e.Position = line.Position
		}
		return x.p.pending < 10000 && time.Since(start) < 2*time.Second
	}
	if k := src.kept; k != nil {
		const archiveBytes = 256 << 10
		if !x.d.memory.Take(archiveBytes) {
			return 0, "limit"
		}
		defer x.d.memory.Give(archiveBytes)
		if !k.HoleFrom.IsZero() && cur.Position.Time < k.HoleTo.UnixNano() && cur.Counts.GetGapEnd() != k.HoleTo.UnixNano() {
			x.failed = "gap"
			cur.Counts.Gaps++
			cur.Counts.GapStart = k.HoleFrom.UnixNano()
			cur.Counts.GapEnd = k.HoleTo.UnixNano()
		}
		x.startKept(src.Service)
		if err = k.Export(ctx, logs.Resume(cur.Position, each)); err != nil {
			return size, "unreadable"
		}
		return size, ""
	}
	if filepath.IsAbs(root) {
		path := filepath.Join(root, "containers", src.Container, src.Container+"-json.log")
		if _, err = os.Stat(path); err == nil {
			if !x.d.reader.Open(&x.d.memory) {
				return 0, "limit"
			}
			x.d.watch.add(ctx, filepath.Dir(path))
			if err = x.d.reader.ReadFiles(ctx, path, cur.Position, each); err == nil {
				delete(x.d.api, x.g.ID+"/"+src.Container)
				return size, ""
			}
			if size > 0 || !errors.Is(err, os.ErrPermission) {
				return size, "unreadable"
			}
		}
	}
	slot := x.g.ID + "/" + src.Container
	tty, admitted := x.d.api[slot]
	if !admitted && len(x.d.api) >= 8 {
		return 0, "limit"
	}
	// Fallback slots are shared. Only the serialized reader has an
	// open Docker body, frame buffer and two wide partial lines.
	const apiBytes = 384 << 10
	if !x.d.memory.Take(apiBytes) {
		return 0, "limit"
	}
	defer x.d.memory.Give(apiBytes)
	if !admitted {
		// TTY framing and the log driver are fixed at container creation.
		// Cache just the framing bit for this verified full Docker ID.
		// Repeated idle reads need no inspect response with app secrets.
		c, err := x.d.docker.InspectContainer(ctx, src.Container)
		if err != nil || c.ID != src.Container || c.HostConfig.LogConfig != nil && c.HostConfig.LogConfig.Type == "none" {
			return 0, "unreadable"
		}
		tty = c.Config.Tty
		x.d.api[slot] = tty
	}
	call, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	rd, err := x.d.docker.ContainerLogs(call, src.Container, tty, docker.LogOptions{Since: time.Unix(0, cur.Position.Time)})
	if err != nil {
		return 0, "unreadable"
	}
	defer rd.Close()
	rd.ForMasking()
	accept := logs.Resume(cur.Position, each)
	if cur.Position.Stream != "" {
		cur.Counts.Ambiguous++
	}
	for {
		entry, err := rd.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return size, "unreadable"
		}
		t, ok := docker.ParseLogTime(entry.Time)
		if !ok && len(entry.Time) != 0 {
			return size, "unreadable"
		}
		if !accept(t, entry.Stream, entry.Text, entry.Cut != 0) {
			break
		}
	}
	return size, "api"
}

type deliveryState uint8

const (
	deliverySettled deliveryState = iota
	deliveryHeld
	deliveryStopped
)

// A hold abandons the rest of this batch without stopping the worker.
// Only a settled prefix lets a split move on to the next range.
func (x *exportRun) deliver(ctx context.Context, cur *drainCursor, b *drain.Batch, positions []batched) bool {
	return x.deliverRange(ctx, cur, b, positions, 0, b.Len(), true) != deliveryStopped
}

func (x *exportRun) deliverRange(ctx context.Context, cur *drainCursor, b *drain.Batch, positions []batched, lo, hi int, split bool) deliveryState {
	first := lo
	for attempt := 0; ctx.Err() == nil; attempt++ {
		// Datadog's 18 hours are checked before every attempt, by each
		// record's own time, as a retry's wait can take a line past them:
		// what has expired is dropped, and counted with the rest once the
		// position passes it. An expired head is dropped here. Records
		// aren't in time order, as Docker completes a newer line on one
		// stream before an older one in fragments on the other, so a range
		// with an expired record further on goes as two: up to it, then from
		// it, where it's the head.
		lo = first + x.expired(positions[first:hi])
		if lo == hi {
			x.settle(cur, positions[first:hi], hi-first)
			if x.p.save(x.path) != nil {
				x.status("checkpoint")
				return deliveryStopped
			}
			return deliverySettled
		}
		if at := x.nextExpired(positions[lo:hi]); at > 0 {
			if state := x.deliverRange(ctx, cur, b, positions, first, lo+at, split); state != deliverySettled {
				return state
			}
			return x.deliverRange(ctx, cur, b, positions, lo+at, hi, split)
		}
		if cur.unmanagedID != "" {
			if ok, code := x.d.mayReadUnmanaged(cur.unmanagedID); !ok {
				if code != "" {
					x.failed = code
				}
				return deliveryHeld
			}
		}
		result := x.sender.Send(ctx, b, lo, hi, attempt)
		if result.Code == "metadata" && b.Format == drain.FormatLoki && !b.Legacy {
			// Retry from the same durable position using the legacy label set.
			x.g.Legacy = true
			return deliveryHeld
		}
		if result.Auth {
			// One stop for the drain: its metrics stop too.
			if x.d.stopDrain(x.g) != nil {
				x.status("checkpoint")
			} else {
				x.status("key")
			}
			if x.stop != nil {
				x.stop()
			}
			return deliveryStopped
		}
		if result.Unknown && x.written != nil {
			// Syslog's connection dropped: the batch written on it before
			// can't be known to have arrived. One gap, its times as known.
			x.written.Counts.Gaps++
			x.written.Counts.GapStart, x.written.Counts.GapEnd = x.writtenFrom, x.writtenTo
			x.written = nil
			x.status("gap")
			// Saved at once, with this batch still unsent, so a stop in the
			// retry below keeps the gap.
			if x.p.save(x.path) != nil {
				x.status("checkpoint")
				return deliveryStopped
			}
		}
		if result.Retry {
			x.behind = max(0, time.Now().Unix()-positions[lo].at/int64(time.Second))
			x.status(result.Code)
			if !x.wait(ctx, result.Wait) {
				return deliveryStopped
			}
			continue
		}
		if result.Rejected == hi-lo && result.Code != "" && split && hi-lo > 1 {
			mid := (lo + hi) / 2
			// The first half takes the expired head, which it drops again.
			if state := x.deliverRange(ctx, cur, b, positions, first, mid, false); state != deliverySettled {
				return state
			}
			return x.deliverRange(ctx, cur, b, positions, mid, hi, false)
		}
		cur.Counts.Sent += uint64(max(0, result.Sent))
		cur.Counts.Rejected += uint64(max(0, result.Rejected))
		if result.Rejected > 0 {
			x.failed = "rejected"
			if strings.TrimSpace(result.Code) != "" {
				x.failed = result.Code
			}
		}
		x.settle(cur, positions[first:hi], lo-first)
		if result.Sent > 0 {
			x.p.Last = time.Now().Unix()
		}
		if b.Format == drain.FormatSyslog {
			x.written, x.writtenFrom, x.writtenTo = cur, positions[lo].at, positions[hi-1].at
		}
		if x.p.save(x.path) != nil {
			x.status("checkpoint")
			return deliveryStopped
		}
		x.lastWrite = time.Now()
		return deliverySettled
	}
	return deliveryStopped
}
