// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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

type drainCursor struct {
	Service  string
	Position logs.Position
	Counts   *v.DrainCounts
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

func (p *drainCheckpoint) load(path string, g drain.Grant) error {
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
	for _, a := range g.Spec.GetAllow() {
		service := a.GetService()
		approval[service] = a.GetApprovalRevision()
		at := p.Since[service]
		if at <= 0 || p.Approval[service] != approval[service] {
			at = now
		}
		since[service] = at
	}
	for id, cur := range p.Sources {
		if cur == nil || since[cur.Service] == 0 || p.Since[cur.Service] <= 0 || p.Approval[cur.Service] != approval[cur.Service] {
			delete(p.Sources, id)
		}
	}
	p.Since, p.Approval = since, approval
	return p.save(path)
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
	live      []string
	kept      []string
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
	for id := range x.p.Sources {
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
	if cur := x.p.Sources[src.Container]; cur != nil {
		return cur
	}
	cur := &drainCursor{Service: src.Service, Position: logs.Position{Identity: drain.Identity{Time: x.p.Since[src.Service]}}, Counts: &v.DrainCounts{Service: src.Service}}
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
	if code == "gap" {
		x.gapUntil = now.Add(12 * time.Minute)
	}
	if code == "sending" && now.Before(x.gapUntil) {
		code = "gap"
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
	d.export(ctx, g, drain.ClientFor(g.Connection, d.policy().Dialer(g.Spec.GetPrivateDestination())))
}

func (d *drainManager) export(ctx context.Context, g drain.Grant, client *http.Client) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	x := exportRun{d: d, g: g, path: d.path(g.ID + ".pos"), lastWrite: time.Now(), stop: cancel}
	logsOn := drain.Logs(g.Spec.GetSources())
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
		if x.p.load(x.path, g) != nil {
			x.status("checkpoint")
			return
		}
		if x.p.Blocked != 0 && x.p.Blocked == g.Spec.GetConnectionRevision() {
			x.status("key")
			return
		}
	}
	// One connection, with gRPC's framing and receipt, and the fixed-size
	// index of batch positions: what drain.Fixed admits.
	workerBytes := drain.WorkerBytes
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
	var positions []logs.Position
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
		info, err := d.docker.Info(ctx)
		if err != nil {
			x.status("docker")
			if !sleep(ctx, 5*time.Second) {
				return
			}
			continue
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
			cur := x.p.Sources[src.Container]
			if cur == nil {
				cur = x.cursor(*src)
				if err = x.p.save(x.path); err != nil {
					x.status("checkpoint")
					return
				}
			}
			shared.Lock()
			held = true
			batch.Reset(g.Connection.GetLoki() != nil, x.g.Legacy)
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
				x.behind = max(0, time.Now().Unix()-positions[0].Time/int64(time.Second))
				if !x.deliver(ctx, cur, batch, positions, 0, batch.Len(), true) {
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
			if wait := time.Duration(used)*time.Second/time.Duration(pace) - time.Since(start); wait > 0 && !sleep(ctx, wait) {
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

func (x *exportRun) collect(ctx context.Context, src drainSource, cur *drainCursor, root string, quota int, batch *drain.Batch, positions *[]logs.Position) (int, string) {
	// Match one source at a time. The 512 KiB matcher is built from
	// at most 256 KiB each of sealed, decrypted and decoded history.
	const masking = drain.MaskingBytes
	if !x.d.memory.Take(masking) {
		return 0, "limit"
	}
	matcher, err := x.d.matcher(src.drainBinding)
	// The sealed and decrypted input buffers have left scope. Only the
	// decoded strings and matcher overlap the reader.
	x.d.memory.Give(512 << 10)
	defer x.d.memory.Give(masking - (512 << 10))
	if err != nil {
		return 0, "mask"
	}
	instance := drain.Instance(x.g.Spec.GetReplicaKey(), src.Service, x.d.server, src.Replica)
	var size int
	levels := []string{"trace", "debug", "info", "warn", "error", "fatal"}
	minimum := slices.Index(levels, x.g.Spec.GetMinLevel())
	start := time.Now()
	each := func(line logs.ExportLine) bool {
		if ctx.Err() != nil {
			return false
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
		text, cut := matcher.Line(line.Text, line.Cut)
		switch {
		case line.Cut:
			cur.Counts.Cut++
		case level < minimum:
			cur.Counts.Filtered++
		default:
			rec := drain.Record{At: line.Time, Level: levels[level], Text: text, Stream: line.Stream, Replica: instance, Revision: replica(src.Revision), Container: src.Container, Name: src.Name, Image: src.Image, UID: line.UID(src.Container), Service: src.Name, Project: src.allow.GetProjectName(), Environment: src.allow.GetEnvironmentName(), Host: x.d.host}
			if !batch.Append(rec) {
				return false
			}
			if cut {
				cur.Counts.Cut++
			}
			if *positions == nil {
				*positions = make([]logs.Position, 0, drain.MaxRecords)
			}
			*positions = append(*positions, line.Position)
			size += len(text)
			return size < quota && batch.Len() < drain.MaxRecords && time.Since(start) < 2*time.Second
		}
		if batch.Len() == 0 {
			cur.Position = line.Position
			x.p.pending++
		} else {
			(*positions)[batch.Len()-1] = line.Position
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
		if !ok {
			return size, "unreadable"
		}
		if !accept(t, entry.Stream, entry.Text, entry.Cut != 0) {
			break
		}
	}
	return size, "api"
}

func (x *exportRun) deliver(ctx context.Context, cur *drainCursor, b *drain.Batch, positions []logs.Position, lo, hi int, split bool) bool {
	for attempt := 0; ctx.Err() == nil; attempt++ {
		result := x.sender.Send(ctx, b, lo, hi, attempt)
		if result.Code == "metadata" && b.Loki && !b.Legacy {
			// Retry from the same durable position using the legacy label set.
			x.g.Legacy = true
			return true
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
			return false
		}
		if result.Retry {
			x.behind = max(0, time.Now().Unix()-positions[lo].Time/int64(time.Second))
			x.status(result.Code)
			if !sleep(ctx, result.Wait) {
				return false
			}
			continue
		}
		if result.Rejected == hi-lo && result.Code != "" && split && hi-lo > 1 {
			mid := (lo + hi) / 2
			return x.deliver(ctx, cur, b, positions, lo, mid, false) && x.deliver(ctx, cur, b, positions, mid, hi, false)
		}
		cur.Counts.Sent += uint64(max(0, result.Sent))
		cur.Counts.Rejected += uint64(max(0, result.Rejected))
		if result.Rejected > 0 {
			x.failed = "rejected"
			if strings.TrimSpace(result.Code) != "" {
				x.failed = result.Code
			}
		}
		cur.Position = positions[hi-1]
		if result.Sent > 0 {
			x.p.Last = time.Now().Unix()
		}
		if x.p.save(x.path) != nil {
			x.status("checkpoint")
			return false
		}
		x.lastWrite = time.Now()
		return true
	}
	return false
}
