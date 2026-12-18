// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

// The gates every path of a server's own sources goes through (ADR 0141
// slice 4a), each failing closed where it can't tell:
//   - granted (B): a source is read on a server only with its own approval
//     there; none is no grant.
//   - sendable (A): what was read of a container Dockwell didn't make is sent,
//     at every attempt, only while it's still one and only on a position begun
//     after it was last Dockwell's; anything the gate can't read is "Dockwell's".
//   - startOf (C): a source's first position is a function of its grant's
//     time, written with the grant in one checkpoint.

// granted reports a source read on server under drain spec: its server named,
// with an approval for that source. One with no approval isn't granted, and
// nothing is read or listed for it.
func granted(spec *r.DrainSpec, server, source string) bool {
	if !slices.Contains(spec.GetSources(), source) {
		return false
	}
	return slices.ContainsFunc(spec.GetServers(), func(s *r.DrainServer) bool {
		return s.GetServer() == server && s.GetSourceApprovals()[source] > 0
	})
}

// serverSources are the drain's sources read from this server itself and
// granted here, but containers Dockwell didn't make, which are found with
// Docker's list.
func (d *drainManager) serverSources(spec *r.DrainSpec) []drainSource {
	var out []drainSource
	for _, src := range drain.ServerSources(spec.GetSources()) {
		if src == drain.SourceUnmanagedLogs || !granted(spec, d.server, src) {
			continue
		}
		key := drain.ServerKey(src)
		out = append(out, drainSource{drainBinding: drainBinding{Container: key, Server: d.server, Service: key}, kind: src})
	}
	return out
}

// stranger reports a container Docker lists that Dockwell didn't make, by what
// the list says of it: no label of Dockwell's own, not taken on, and no
// Compose project of an environment or a server of Dockwell's. Its secrets
// would go unmasked, so one Dockwell made before drains isn't one.
func stranger(c *docker.ContainerDigest) bool {
	return !c.Own && !c.Taken && !strings.HasPrefix(c.Project, "env_") && !strings.HasPrefix(c.Project, "srv_")
}

// unmanagedSource is a container Dockwell didn't make, as a drain reads it.
func (d *drainManager) unmanagedSource(c *docker.ContainerDigest) drainSource {
	name := c.Name
	if name == "" {
		name = c.ID[:min(12, len(c.ID))]
	}
	key := drain.ServerKey(drain.SourceUnmanagedLogs)
	return drainSource{drainBinding: drainBinding{Container: c.ID, Server: d.server, Service: key, Name: name, Image: c.Image}, kind: drain.SourceUnmanagedLogs}
}

// strangerSet keeps the first MaxUnmanaged strangers by name, as Docker's list
// streams, so which are read doesn't change from one scan to the next, and
// says whether it left any out. It never holds more than it keeps.
type strangerSet struct {
	list []drainSource
	over bool
}

func (u *strangerSet) add(src drainSource) {
	key := func(s drainSource) string { return s.Name + "/" + s.Container }
	at, _ := slices.BinarySearchFunc(u.list, key(src), func(s drainSource, k string) int { return strings.Compare(key(s), k) })
	if at >= drain.MaxUnmanaged {
		u.over = true
		return
	}
	if len(u.list) == drain.MaxUnmanaged {
		u.over = true
		u.list = u.list[:drain.MaxUnmanaged-1]
	}
	u.list = slices.Insert(u.list, at, src)
}

// managedNow reports a container that is Dockwell's now, or may be: a binding,
// a record of taking it on, or either unreadable.
func (d *drainManager) managedNow(id string) bool {
	if _, err := os.Stat(filepath.Join(d.dir, "bindings", id)); !errors.Is(err, fs.ErrNotExist) {
		return true
	}
	taken, err := d.docker.Adopted.Holds(id)
	return taken || err != nil
}

// sendable is gate A: what was read of a source may be sent now. It's asked at
// the read and at every attempt to send: the first, each retry, and each half
// of a split delivery. A container Dockwell didn't make is sendable only while
// it isn't Dockwell's, and only on a position begun after it was last let go.
func (x *exportRun) sendable(src drainSource, cur *drainCursor) bool {
	if src.kind != drain.SourceUnmanagedLogs {
		return true
	}
	return !x.d.managedNow(src.Container) && x.d.releasedAt(src.Container) < cur.From
}

// forget drops a source's position at once: what was read of it is never sent,
// and it starts again, by startOf, if it's read again.
func (x *exportRun) forget(src drainSource) error {
	delete(x.p.Sources, src.Container)
	return x.p.save(x.path)
}

// The record of releases: when each container Dockwell let go of was let go of,
// so a stranger's position from before is never read on from, across a
// restart. It's kept only while a grant reads strangers, of containers Docker
// still has, at most maxReleased of them, in a file of fixed-size entries the
// reader reads within its bound. Its floor is when it began, or the time past
// which entries were dropped: a container with no entry counts as let go of at
// the floor. Missing, too big, unreadable or unsaved, it counts as begun when
// this agent started: every stranger starts from then.
const (
	maxReleased     = 256
	releasedMagic   = "dwrel001"
	releasedHeader  = len(releasedMagic) + 8
	releasedEntry   = 64 + 8
	releasedMaxSize = releasedHeader + maxReleased*releasedEntry
)

// releasedRecord is the record in memory.
type releasedRecord struct {
	floor int64
	at    map[string]int64
}

// releasedAt is when a container was last let go of, or the record's floor.
func (d *drainManager) releasedAt(id string) int64 {
	d.touchMu.Lock()
	defer d.touchMu.Unlock()
	rec := d.loadReleased()
	return max(rec.floor, rec.at[id])
}

// release records that a container was let go of now, while a grant reads
// strangers; with none, nothing is kept.
func (d *drainManager) release(id string) {
	d.touchMu.Lock()
	defer d.touchMu.Unlock()
	if !d.readsStrangers || len(id) != 64 {
		return
	}
	rec := d.loadReleased()
	rec.at[id] = time.Now().UnixNano()
	for len(rec.at) > maxReleased {
		// The oldest goes, and the floor rises to it: a container with no
		// entry counts as let go of then, which only ever starts it later.
		oldest, at := "", int64(0)
		for k, v := range rec.at {
			if oldest == "" || v < at {
				oldest, at = k, v
			}
		}
		delete(rec.at, oldest)
		rec.floor = max(rec.floor, at)
	}
	d.saveReleased(rec)
}

// pruneReleased keeps the entries of containers Docker still has, from a whole
// list: present are the record's own IDs seen in it.
func (d *drainManager) pruneReleased(present map[string]bool) {
	d.touchMu.Lock()
	defer d.touchMu.Unlock()
	if !d.readsStrangers {
		return
	}
	rec := d.loadReleased()
	n := len(rec.at)
	for id := range rec.at {
		if !present[id] {
			delete(rec.at, id)
		}
	}
	if len(rec.at) != n {
		d.saveReleased(rec)
	}
}

// releasedIDs is the record's own IDs, for a list to look for.
func (d *drainManager) releasedIDs() map[string]bool {
	d.touchMu.Lock()
	defer d.touchMu.Unlock()
	if !d.readsStrangers {
		return nil
	}
	out := map[string]bool{}
	for id := range d.loadReleased().at {
		out[id] = false
	}
	return out
}

// loadReleased reads the record once while strangers are read; the caller
// holds touchMu. It fails closed to a record begun at this agent's start.
func (d *drainManager) loadReleased() *releasedRecord {
	if d.released != nil {
		return d.released
	}
	d.released = &releasedRecord{floor: d.started, at: map[string]int64{}}
	f, err := os.Open(d.path("released"))
	if err != nil {
		return d.released
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, int64(releasedMaxSize)+1))
	if err != nil || len(b) > releasedMaxSize || len(b) < releasedHeader || (len(b)-releasedHeader)%releasedEntry != 0 || string(b[:len(releasedMagic)]) != releasedMagic {
		return d.released
	}
	rec := &releasedRecord{floor: int64(binary.BigEndian.Uint64(b[len(releasedMagic):releasedHeader])), at: map[string]int64{}} //nolint:gosec // a time this agent wrote
	for e := b[releasedHeader:]; len(e) > 0; e = e[releasedEntry:] {
		id := string(e[:64])
		if _, err := hex.DecodeString(id); err != nil {
			return d.released
		}
		rec.at[id] = int64(binary.BigEndian.Uint64(e[64:releasedEntry])) //nolint:gosec // a time this agent wrote
	}
	d.released = rec
	return rec
}

// saveReleased writes the record whole. The old file goes first, so a write that
// fails leaves none, which reads as begun at the next start, never as an old
// record that misses a release.
func (d *drainManager) saveReleased(rec *releasedRecord) {
	path := d.path("released")
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return
	}
	var b bytes.Buffer
	b.WriteString(releasedMagic)
	_ = binary.Write(&b, binary.BigEndian, uint64(rec.floor)) //nolint:gosec // a time
	for id, at := range rec.at {
		b.WriteString(id)
		_ = binary.Write(&b, binary.BigEndian, uint64(at)) //nolint:gosec // a time
	}
	if os.MkdirAll(d.path(""), 0o700) != nil {
		return
	}
	tmp := d.path(".released")
	if os.WriteFile(tmp, b.Bytes(), 0o600) == nil {
		_ = os.Rename(tmp, path)
	}
}

// readStrangers turns the record on or off as grants read strangers or stop:
// with none, it holds nothing, and its charge goes back. The caller holds
// replace.
func (d *drainManager) readStrangers(on bool) {
	d.touchMu.Lock()
	defer d.touchMu.Unlock()
	switch {
	case on && !d.readsStrangers:
		if !d.memory.Take(drain.ReleasedBytes) {
			return
		}
		d.readsStrangers = true
		if _, err := os.Stat(d.path("released")); errors.Is(err, fs.ErrNotExist) {
			// The record begins now; a stranger's position starts at its
			// grant, after it.
			d.saveReleased(&releasedRecord{floor: d.started, at: map[string]int64{}})
		}
	case !on && d.readsStrangers:
		d.readsStrangers, d.released = false, nil
		d.memory.Give(drain.ReleasedBytes)
		_ = os.Remove(d.path("released"))
	}
}

// startOf is gate C: a source's first position, a function of its grant's
// time alone, so preparing it again after any stop gives the same answer. The
// journal's is the grant's time, and each entry before it is passed over; a
// file's is its end, when it's readable as the grant is written, in the same
// write; any other file, one not there yet or unreadable, or a grant written
// by an earlier run, is read from its start with each record before the
// grant's time passed over. A stranger's is the later of the grant and its
// last release.
func (x *exportRun) startOf(src drainSource, path string) logs.Position {
	grant := x.p.Since[src.Service]
	switch src.kind {
	case drain.SourceUnmanagedLogs:
		return logs.Position{Identity: drain.Identity{Time: max(grant, x.d.releasedAt(src.Container))}}
	case drain.SourceSystemLog, drain.SourceAccessLogs:
		if path == "" && src.kind == drain.SourceSystemLog && x.d.system.HasJournal() {
			return logs.Position{Identity: drain.Identity{Time: grant}}
		}
		pos := logs.Position{Identity: drain.Identity{Time: grant}, File: sinceGrant}
		if grant < x.opened {
			return pos
		}
		if f, err := os.Open(path); err == nil { //nolint:gosec // the server's own log, or the ingress's
			if spot, size, err := spotOf(f, -1); err == nil {
				pos.File, pos.Offset = spot.String(), size
			}
			_ = f.Close()
		}
		return pos
	}
	return logs.Position{Identity: drain.Identity{Time: grant}}
}

// filePath is where a file source is read, or "" for the journal's.
func (x *exportRun) filePath(ctx context.Context, src drainSource) string {
	switch {
	case src.kind == drain.SourceSystemLog && !x.d.system.HasJournal():
		return x.d.system.MessagesFile()
	case src.kind == drain.SourceAccessLogs && x.d.access != nil:
		// It's on from the grant.
		_, _ = x.d.accessLog(ctx)
		return x.d.access.AccessLogFile()
	}
	return ""
}

// prepare gives each server source granted here that has no position its
// startOf, in the checkpoint its grant is written in: the caller saves the two
// in one write.
func (x *exportRun) prepare(ctx context.Context) {
	own := x.d.serverSources(x.g.Spec)
	for i := range own {
		src := own[i]
		if x.p.Sources[src.Container] != nil || x.p.Since[src.Service] == 0 {
			continue
		}
		cur := x.cursor(src)
		cur.Position = x.startOf(src, x.filePath(ctx, src))
	}
}
