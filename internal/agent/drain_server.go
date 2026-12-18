// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/agent/system"
	"github.com/dockwell/dockwell/internal/drain"
)

// A server's own sources (ADR 0141 slice 4a): Dockwell's own logs and the
// system log from the journal, or /var/log/messages where there's no journal;
// and the ingress's access log. Each is read
// only on a server the drain's allowlist names, and each keeps a position as a
// container's does, saved only once what it passed is delivered.

// How often a journal source runs journalctl: at once while it reads lines, and
// at most this often while the journal is quiet, which has no event to wait on.
var journalIdle = 5 * time.Second

// intake takes a source's lines into the batch, or passes them, as a
// container's are: a passed line's counts go with the record before it, or at
// once before the batch's first, so they're final only with its position.
type intake struct {
	x         *exportRun
	cur       *drainCursor
	batch     *drain.Batch
	positions *[]batched
	minimum   int
	oldest    int64
	start     time.Time
	quota     int
	size      int
	// carry is lines passed with no position of their own, as one past the
	// buffer: they're counted as cut with the next line that has one.
	carry uint32
}

var levels = []string{"trace", "debug", "info", "warn", "error", "fatal"}

func (x *exportRun) intake(cur *drainCursor, batch *drain.Batch, positions *[]batched, quota int) *intake {
	in := &intake{x: x, cur: cur, batch: batch, positions: positions, minimum: slices.Index(levels, x.g.Spec.GetMinLevel()), oldest: math.MinInt64, start: time.Now(), quota: quota}
	if x.g.Connection.GetDatadog() != nil {
		in.oldest = x.now().Add(-drain.DatadogLogAge).UnixNano()
	}
	return in
}

// more says whether to read on.
func (in *intake) more() bool {
	return in.x.p.pending < 10000 && time.Since(in.start) < 2*time.Second && in.size < in.quota && in.batch.Len() < drain.MaxRecords
}

// pass moves past a line that isn't sent.
func (in *intake) pass(pos logs.Position, filtered, cuts, tooOld uint32) bool {
	cuts += in.carry
	in.carry = 0
	if in.batch.Len() == 0 {
		c := in.cur.Counts
		c.Filtered += uint64(filtered)
		c.Cut += uint64(cuts)
		c.TooOld += uint64(tooOld)
		in.cur.Position = pos
		in.x.p.pending++
	} else {
		e := &(*in.positions)[in.batch.Len()-1]
		e.filtered, e.cut, e.tooOld = e.filtered+filtered, e.cut+cuts, e.tooOld+tooOld
		e.Position = pos
	}
	return in.more()
}

// add takes rec, at pos, or passes it as filtered, cut or too old. It reports
// whether to read on: false with the record left out when the batch is full.
func (in *intake) add(rec drain.Record, pos logs.Position, unread, cut bool) bool {
	level := slices.Index(levels, rec.Level)
	switch {
	case unread:
		return in.pass(pos, 0, 1, 0)
	case level < in.minimum:
		return in.pass(pos, 1, 0, 0)
	case rec.At < in.oldest:
		return in.pass(pos, 0, 0, 1)
	}
	if !in.batch.Append(rec) {
		return false
	}
	if *in.positions == nil {
		*in.positions = make([]batched, 0, drain.MaxRecords)
	}
	e := batched{Position: pos, at: rec.At, cut: in.carry}
	in.carry = 0
	if cut || in.batch.Cut {
		e.cut++
	}
	*in.positions = append(*in.positions, e)
	in.size += len(rec.Text)
	return in.more()
}

// gap counts a source's lines from one time to another as gone, once, and saves
// it at once, so a restart before the position moves past it counts it again
// never (ADR 0141 section 5).
func (x *exportRun) gap(cur *drainCursor, code string, from, to int64) error {
	x.failed = code
	if cur.Counts.GetGaps() > 0 && cur.Counts.GetGapStart() == from && cur.Counts.GetGapEnd() == to {
		return nil
	}
	cur.Counts.Gaps++
	cur.Counts.GapStart, cur.Counts.GapEnd = from, to
	return x.p.save(x.path)
}

// collectServer reads one of the server's own sources.
func (x *exportRun) collectServer(ctx context.Context, src drainSource, cur *drainCursor, quota int, batch *drain.Batch, positions *[]batched) (int, string) {
	if !x.due(src.kind) {
		return 0, ""
	}
	// Taken while the reading lock is held, as masking's is: never both.
	if !x.d.memory.Take(drain.ServerReadBytes) {
		return 0, "limit"
	}
	defer x.d.memory.Give(drain.ServerReadBytes)
	in := x.intake(cur, batch, positions, quota)
	sys := x.d.system
	switch src.kind {
	case drain.SourceDockwellLogs:
		if !sys.HasJournal() {
			return 0, "no_journal"
		}
		return x.collectJournal(ctx, in, src.kind, sys.OwnUnit())
	case drain.SourceSystemLog:
		if sys.HasJournal() {
			return x.collectJournal(ctx, in, src.kind, "")
		}
		if path := sys.MessagesFile(); path != "" {
			return x.collectFile(ctx, in, path, messagesKey, drain.MaxMessagesLine, x.messagesLine())
		}
		return 0, "no_journal"
	case drain.SourceAccessLogs:
		path, err := x.d.accessLog(ctx)
		if err != nil {
			return 0, "no_ingress"
		}
		return x.collectFile(ctx, in, path, accessKey, drain.MaxAccessLine, x.accessLine())
	}
	return 0, ""
}

// due says a source is to be read now, as a quiet journal is read at most every
// journalIdle.
func (x *exportRun) due(kind string) bool {
	return time.Now().After(x.quiet[kind])
}

// journalCursor is where a journal position resumes: its seqnum ID and
// seqnum, with its time for a journal whose seqnum ID is gone.
func journalCursor(p logs.Position) string {
	return fmt.Sprintf("s=%s;i=%x;t=%x", p.Stream, p.Seq, max(p.Time, 0)/1000)
}

// collectJournal reads the journal from the source's position: of unit, or the
// whole system log. A position is the entry's seqnum ID and seqnum, its time,
// and its boot (in File). Reading from it gives the entry itself first, when the
// journal still has it; when it doesn't, as after a vacuum, what came between
// is gone, and counted as GAP_UNKNOWN from its time to the first entry left.
func (x *exportRun) collectJournal(ctx context.Context, in *intake, kind, unit string) (int, string) {
	cur := in.cur
	buf := make([]byte, drain.JournalBuffer)
	parser := drain.NewJournalParser()
	anchored := cur.Position.Stream != ""
	cursor := ""
	if anchored {
		cursor = journalCursor(cur.Position)
	}
	since := time.Unix(0, cur.Position.Time)
	grant := x.p.Since[cur.Service]
	var e drain.JournalEntry
	var seqID, boot string
	first, read, code := true, 0, ""
	service := "dockwell"
	each := func(line []byte) bool {
		if ctx.Err() != nil {
			return false
		}
		if line == nil || !parser.Parse(line, &e) {
			// A line past the buffer, or not an entry: it has no place of its
			// own, so it's counted as cut with the next entry, once its
			// position passes it.
			in.carry++
			return true
		}
		read++
		if !bytes.Equal(e.SeqID, []byte(seqID)) {
			seqID = string(e.SeqID)
		}
		if !bytes.Equal(e.Boot, []byte(boot)) {
			boot = string(e.Boot)
		}
		pos := logs.Position{Identity: drain.Identity{Time: e.At, Stream: seqID, Seq: e.Seq}, File: boot}
		if first && anchored {
			first = false
			if seqID == cur.Position.Stream && e.Seq == cur.Position.Seq {
				return true // the entry sent last
			}
			if err := x.gap(cur, "journal_gap", cur.Position.Time, max(e.At, cur.Position.Time)); err != nil {
				code = "checkpoint"
				return false
			}
		}
		first = false
		if e.At <= 0 {
			// No time of its own to compare with the grant: passed as cut,
			// the position keeping the time it had.
			pos.Time = cur.Position.Time
			return in.pass(pos, 0, 1, 0)
		}
		if e.At < grant {
			// Before the grant, to the nanosecond, whether found from a
			// cursor or since a second, or with the clock set back: passed.
			return in.pass(pos, 0, 0, 0)
		}
		text, cut := drain.CutText(e.Message)
		name := service
		if kind == drain.SourceSystemLog {
			name = string(e.Unit)
			if name == "" || name == "init.scope" && len(e.Identifier) > 0 {
				name = string(e.Identifier)
			}
		}
		rec := drain.Record{At: e.At, Level: drain.JournalLevel(e.Priority), Text: strings.ToValidUTF8(string(text), "\uFFFD"), Service: name, Host: x.d.host, HostID: x.hostID(), Source: kind, UID: pos.UID(drain.ServerKey(kind))}
		// A message journalctl couldn't print is passed, and counted as cut.
		return in.add(rec, pos, e.NoMessage, cut)
	}
	err := x.d.system.DrainJournal(ctx, unit, cursor, since, buf, each)
	switch {
	case code != "":
		return in.size, code
	case errors.Is(err, system.ErrNoJournal):
		return 0, "no_journal"
	case err != nil && anchored && read == 0 && ctx.Err() == nil:
		// A cursor journalctl can't seek to at all: read from its time, and
		// say what came between may be gone.
		from, now := cur.Position.Time, time.Now().UnixNano()
		cur.Position = logs.Position{Identity: drain.Identity{Time: now}}
		if x.gap(cur, "journal_gap", from, now) != nil {
			return 0, "checkpoint"
		}
		return 0, "journal_gap"
	case err != nil:
		return in.size, "unreadable"
	}
	if read <= 1 && anchored || read == 0 {
		x.quiet[kind] = time.Now().Add(journalIdle)
	}
	return in.size, ""
}

// hostID is the server's ID for a drain with install authority (section 6).
func (x *exportRun) hostID() string {
	if x.g.Spec.GetInstall() {
		return x.d.server
	}
	return ""
}

// sinceGrant is the position of a log not written yet: read from its start.
const sinceGrant = "start"

// fileSpot names a file a position is in: its device and inode, and a hash of
// its first bytes, up to HeadBytes, which tells a copytruncate or a reused inode.
type fileSpot struct {
	dev, ino uint64
	n        int
	head     [sha256.Size]byte
}

func (f fileSpot) String() string {
	return fmt.Sprintf("%d:%d:%d:%s", f.dev, f.ino, f.n, hex.EncodeToString(f.head[:]))
}

func parseSpot(s string) (fileSpot, bool) {
	parts := strings.Split(s, ":")
	if len(parts) != 4 {
		return fileSpot{}, false
	}
	var f fileSpot
	var err1, err2, err3 error
	f.dev, err1 = strconv.ParseUint(parts[0], 10, 64)
	f.ino, err2 = strconv.ParseUint(parts[1], 10, 64)
	f.n, err3 = strconv.Atoi(parts[2])
	head, err4 := hex.DecodeString(parts[3])
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || len(head) != sha256.Size || f.n < 0 || f.n > drain.HeadBytes {
		return fileSpot{}, false
	}
	copy(f.head[:], head)
	return f, true
}

// spotOf is where f is, hashing its first n bytes; n < 0 hashes up to
// HeadBytes.
func spotOf(f *os.File, n int) (fileSpot, int64, error) {
	info, err := f.Stat()
	if err != nil {
		return fileSpot{}, 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() {
		return fileSpot{}, 0, errors.New("not a file")
	}
	if n < 0 {
		n = int(min(info.Size(), drain.HeadBytes))
	}
	var head [drain.HeadBytes]byte
	got, err := f.ReadAt(head[:n], 0)
	if err != nil && !errors.Is(err, io.EOF) {
		return fileSpot{}, 0, err
	}
	return fileSpot{dev: uint64(st.Dev), ino: st.Ino, n: got, head: sha256.Sum256(head[:got])}, info.Size(), nil //nolint:unconvert // a device number
}

// A log's rotated files are ordered by their names, which can't tie: logrotate's
// messages.1 is newer than messages.2, and messages-20261218 and Caddy's
// dockwell-access-<time>.log sort by the time in them. A key that sorts
// lower is older. A compressed rotation is in the order, but can't be read on.
func messagesKey(name string) (key string, gz, ok bool) {
	base := name
	for _, ext := range compressedExts {
		if strings.HasSuffix(base, ext) {
			base, gz = strings.TrimSuffix(base, ext), true
		}
	}
	switch rest, numbered := strings.CutPrefix(base, "messages."); {
	case numbered:
		n, err := strconv.Atoi(rest)
		if err != nil || n < 0 {
			return "", false, false
		}
		return fmt.Sprintf("n%019d", math.MaxInt32-n), gz, true
	case strings.HasPrefix(base, "messages-") && len(base) > len("messages-"):
		return "d" + strings.TrimPrefix(base, "messages-"), gz, true
	}
	return "", false, false
}

func accessKey(name string) (key string, gz, ok bool) {
	rest, ok := strings.CutPrefix(name, "dockwell-access-")
	for _, ext := range compressedExts {
		if strings.HasSuffix(rest, ext) {
			rest, gz = strings.TrimSuffix(rest, ext), true
		}
	}
	if !ok || !strings.HasSuffix(rest, ".log") {
		return "", false, false
	}
	return "d" + strings.TrimSuffix(rest, ".log"), gz, true
}

var compressedExts = []string{".gz", ".xz", ".bz2", ".zst", ".lz4"}

// rotatedFile is a rotated file beside a log, in its order, with when it was
// last written.
type rotatedFile struct {
	name, key string
	gz        bool
	at        int64
}

// rotations lists a log's rotated files, oldest first, at most MaxRotated of the
// newest, reading at most MaxRotationEntries of its folder. known says their
// order is: a folder past its bound, or names of two kinds, can't say it.
// whole says the scan saw the whole folder, not stopped at its bound. beyond is
// when the newest of those past MaxRotated was last written, or 0.
func rotations(path string, key func(string) (string, bool, bool)) (files []rotatedFile, known, whole bool, beyond int64) {
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return nil, false, false, 0
	}
	defer dir.Close()
	read, kinds := 0, map[byte]bool{}
	for read < drain.MaxRotationEntries {
		entries, err := dir.ReadDir(128)
		read += len(entries)
		for _, e := range entries {
			k, gz, ok := key(e.Name())
			if !ok || !e.Type().IsRegular() {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			kinds[k[0]] = true
			f := rotatedFile{name: e.Name(), key: k, gz: gz, at: info.ModTime().UnixNano()}
			at, _ := slices.BinarySearchFunc(files, k, func(f rotatedFile, k string) int { return strings.Compare(f.key, k) })
			files = slices.Insert(files, at, f)
			if len(files) > drain.MaxRotated {
				beyond = max(beyond, files[0].at)
				files = files[1:]
			}
		}
		if err != nil {
			return files, len(kinds) <= 1, true, beyond
		}
	}
	return files, false, false, beyond
}

// fileLine reads one line of a file at its position: it returns the record, or
// unread for a line it can't read, which is passed as cut.
type fileLine func(raw []byte, pos *logs.Position) (rec drain.Record, unread, cut bool)

// filePart is a file a read goes through, from an offset.
type filePart struct {
	f     *os.File
	spot  fileSpot
	from  int64
	ended bool
}

// collectFile reads a log file that rolls, from the source's position, through
// its rotations in order. A position is the file's spot and the offset after
// the last line passed: the file it names is read on from there, then each
// rotated after it from its start, then the file now. A position not taken as
// its grant was written (sinceGrant) reads every rotation and the file now from
// their starts. Whatever the position, every record read is compared with the
// grant's time (gate C): one before it is passed, as the journal's are, and one
// with no time of its own is passed as cut. A rotation written since the grant
// that isn't read (compressed, unreadable, past MaxRotated or in an order that
// can't be known), a copytruncate, a file that shrank or changed its first
// line, or a rotated file gone, is a GAP_UNKNOWN.
func (x *exportRun) collectFile(ctx context.Context, in *intake, path string, key func(string) (string, bool, bool), limit int, read fileLine) (int, string) {
	cur := in.cur
	if !x.d.memory.Take(drain.RotationBytes) {
		return 0, "limit"
	}
	defer x.d.memory.Give(drain.RotationBytes)
	x.d.watch.add(ctx, filepath.Dir(path))
	grant := x.p.Since[cur.Service]
	floor := grant
	var parts []filePart
	defer func() {
		for _, p := range parts {
			_ = p.f.Close()
		}
	}()
	open := func(name string, n int) (*os.File, fileSpot, int64, bool) {
		f, err := os.Open(filepath.Join(filepath.Dir(path), name)) //nolint:gosec // the server's own log, its rotations, or the ingress's
		if err != nil {
			return nil, fileSpot{}, 0, false
		}
		spot, size, err := spotOf(f, n)
		if err != nil {
			_ = f.Close()
			return nil, fileSpot{}, 0, false
		}
		return f, spot, size, true
	}
	files, known, whole, beyond := rotations(path, key)
	// lost is when the newest rotation that may hold records after the grant,
	// and isn't read, was written, or 0: one written before it holds none.
	lost := int64(0)
	miss := func(at int64) {
		if at >= grant {
			lost = max(lost, at)
		}
	}
	current := func() {
		if f, spot, _, ok := open(filepath.Base(path), -1); ok {
			parts = append(parts, filePart{f: f, spot: spot})
		}
	}
	// Everything from rotated file i on, oldest first, then the file now.
	from := func(i int, offset int64) {
		for j := i; j < len(files); j++ {
			if files[j].gz {
				miss(files[j].at)
				continue
			}
			f, spot, _, ok := open(files[j].name, -1)
			if !ok {
				miss(files[j].at)
				continue
			}
			start := int64(0)
			if j == i {
				start = offset
			}
			parts = append(parts, filePart{f: f, spot: spot, from: start, ended: true})
		}
		current()
	}
	saved, concrete := parseSpot(cur.Position.File)
	switch {
	case !concrete:
		// Not taken at the grant: every rotation, and the file now. Those past
		// MaxRotated, or all when their order can't be known, aren't read, nor
		// any a scan stopped at its bound didn't see, which may be newer.
		miss(beyond)
		if !whole {
			miss(grant)
		}
		if known {
			from(0, 0)
		} else {
			for _, f := range files {
				miss(f.at)
			}
			current()
		}
		if lost > 0 && x.gap(cur, "gap", grant, lost) != nil {
			return 0, "checkpoint"
		}
	default:
		now, spot, size, ok := open(filepath.Base(path), saved.n)
		if ok && spot.dev == saved.dev && spot.ino == saved.ino && spot.head == saved.head && cur.Position.Offset <= size {
			whole, _, _ := spotOf(now, -1)
			parts = append(parts, filePart{f: now, spot: whole, from: cur.Position.Offset})
			break
		}
		if ok {
			_ = now.Close()
		}
		at := -1
		for i, rf := range files {
			if rf.gz {
				continue
			}
			if f, s, _, ok := open(rf.name, saved.n); ok {
				_ = f.Close()
				if s.dev == saved.dev && s.ino == saved.ino && s.head == saved.head {
					at = i
					break
				}
			}
		}
		gone := at < 0 || !known
		if gone {
			// What was between is gone, or can't be told apart: the file now,
			// from its start.
			current()
		} else {
			from(at, cur.Position.Offset)
		}
		if gone || lost > 0 {
			// Saved with the position moved past what's gone, at the first
			// part's start.
			gapFrom := cur.Position.Time
			if gone {
				next := sinceGrant
				if len(parts) > 0 {
					next = parts[0].spot.String()
				}
				cur.Position = logs.Position{Identity: drain.Identity{Time: gapFrom}, File: next}
			}
			if x.gap(cur, "gap", gapFrom, time.Now().UnixNano()) != nil {
				return 0, "checkpoint"
			}
			floor = max(grant, gapFrom)
		}
	}
	if len(parts) == 0 {
		return 0, ""
	}
	// A file that hasn't grown since is read no further, and costs no buffer.
	if len(parts) == 1 && !parts[0].ended {
		if info, err := parts[0].f.Stat(); err == nil && info.Size() == parts[0].from {
			return 0, ""
		}
	}
	buf := make([]byte, limit)
	for i, p := range parts {
		name := p.spot.String()
		more, err := readFileLines(ctx, p.f, p.from, p.ended, buf, func(raw []byte, end int64) bool {
			pos := logs.Position{Identity: drain.Identity{Time: cur.Position.Time}, File: name, Offset: end}
			if raw == nil {
				return in.pass(pos, 0, 1, 0)
			}
			rec, unread, cut := read(raw, &pos)
			if !unread && rec.At < floor {
				// Before the grant, at every read, or what was sent before a
				// gap: passed, as the journal's are.
				return in.pass(pos, 0, 0, 0)
			}
			return in.add(rec, pos, unread, cut)
		})
		if err != nil {
			return in.size, "unreadable"
		}
		if !more {
			return in.size, ""
		}
		if !p.ended || i+1 == len(parts) {
			continue
		}
		// Read to its end: the position moves to the next file's start.
		next := parts[i+1].spot.String()
		if in.batch.Len() == 0 {
			cur.Position = logs.Position{Identity: drain.Identity{Time: cur.Position.Time}, File: next}
			in.x.p.pending++
		} else {
			e := &(*in.positions)[in.batch.Len()-1]
			e.Position = logs.Position{Identity: drain.Identity{Time: e.Time}, File: next}
		}
	}
	return in.size, ""
}

// readFileLines reads whole lines of f from offset, each into buf, and gives
// each with the offset after it; a line past buf comes as nil. A last line with
// no newline waits, unless the file ended, as a rotated one has. It reports
// whether it read to the end.
func readFileLines(ctx context.Context, f *os.File, offset int64, ended bool, buf []byte, each func(line []byte, end int64) bool) (bool, error) {
	start, end := 0, 0
	skipping, eof := false, false
	for ctx.Err() == nil {
		if i := bytes.IndexByte(buf[start:end], '\n'); i >= 0 {
			line := buf[start : start+i]
			start += i + 1
			offset += int64(i + 1)
			if skipping {
				skipping = false
				line = nil
			}
			if !each(line, offset) {
				return false, nil
			}
			continue
		}
		if eof {
			// A last line with no newline is whole only in a file that ended.
			if ended && end > start && !skipping {
				offset += int64(end - start)
				return each(buf[start:end], offset), nil
			}
			return true, nil
		}
		switch {
		case start > 0:
			end = copy(buf, buf[start:end])
			start = 0
		case end == len(buf):
			// A line past buf: what's read of it goes, and the rest of it
			// up to its newline, which passes it as cut.
			offset += int64(end)
			skipping, end = true, 0
		}
		n, err := f.ReadAt(buf[end:], offset+int64(end))
		end += n
		switch {
		case errors.Is(err, io.EOF) || n == 0 && err == nil:
			eof = true
		case err != nil:
			return false, err
		}
	}
	return false, ctx.Err()
}

// messagesLine reads a line of /var/log/messages.
func (x *exportRun) messagesLine() fileLine {
	year := time.Now().Year()
	return func(raw []byte, pos *logs.Position) (drain.Record, bool, bool) {
		line, ok := system.MessagesEntry(strings.ToValidUTF8(string(raw), "\uFFFD"), year)
		if !ok {
			return drain.Record{}, true, false
		}
		t := line.GetTime()
		if t == nil {
			// No time of its own to compare with the grant: passed as cut.
			return drain.Record{}, true, false
		}
		pos.Time = t.AsTime().UnixNano()
		text, cut := drain.CutText([]byte(line.GetMessage()))
		rec := drain.Record{At: pos.Time, Level: logLevel(line.GetLevel().String()), Text: string(text), Service: line.GetUnit(), Host: x.d.host, HostID: x.hostID(), Source: drain.SourceSystemLog, UID: pos.UID(pos.File + "/" + strconv.FormatInt(pos.Offset, 10))}
		return rec, false, cut
	}
}

// logLevel is a system log line's level as a drain names it.
func logLevel(l string) string {
	switch l {
	case "LOG_LEVEL_ERROR":
		return "error"
	case "LOG_LEVEL_WARN":
		return "warn"
	case "LOG_LEVEL_DEBUG":
		return "debug"
	}
	return "info"
}

// accessLine reads a line of the ingress's access log, with the drain's options.
func (x *exportRun) accessLine() fileLine {
	var parser *drain.AccessParser
	queries := x.g.Spec.GetQueryStrings()
	full := x.g.Spec.GetClientAddresses() == drain.AddressesFull
	var a drain.Access
	return func(raw []byte, pos *logs.Position) (drain.Record, bool, bool) {
		if parser == nil {
			parser = drain.NewAccessParser()
		}
		if !parser.Parse(raw, queries, full, &a) {
			return drain.Record{}, true, false
		}
		if a.At <= 0 {
			// No time of its own to compare with the grant: passed as cut.
			return drain.Record{}, true, false
		}
		pos.Time = a.At
		rec := drain.Record{At: pos.Time, Level: a.Level, Text: string(a.Body), Service: "ingress", Host: x.d.host, HostID: x.hostID(), Source: drain.SourceAccessLogs, UID: pos.UID(pos.File + "/" + strconv.FormatInt(pos.Offset, 10))}
		return rec, false, a.Cut
	}
}

// accessLog has the ingress write its access log while a drain sends it, and
// says where: asked of the ingress at most once a minute, as it's already on.
func (d *drainManager) accessLog(ctx context.Context) (string, error) {
	if d.access == nil {
		return "", errors.New("this server runs no ingress")
	}
	d.accessMu.Lock()
	defer d.accessMu.Unlock()
	// Asked at most once a minute, whether it said yes or no.
	if time.Since(d.accessAt) < time.Minute {
		if d.accessFile == "" {
			return "", errors.New("this server's ingress can't log requests now")
		}
		return d.accessFile, nil
	}
	if err := os.MkdirAll(d.path(""), 0o700); err != nil {
		return "", err
	}
	if err := os.WriteFile(d.path("access"), nil, 0o600); err != nil {
		return "", err
	}
	d.accessMarked = true
	// The check reads parts of the ingress's config, within its charge.
	if !d.memory.Take(drain.AccessCheckBytes) {
		return "", errors.New("no room in the drain budget to check the access log")
	}
	defer d.memory.Give(drain.AccessCheckBytes)
	call, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	path, err := d.access.AccessLog(call, true)
	d.accessAt = time.Now()
	if err != nil {
		d.accessFile = ""
		return "", err
	}
	d.accessFile, d.accessAt = path, time.Now()
	return path, nil
}

// accessRetryEvery is how often a cleanup of the access log that failed is
// tried again, while no grant wants it.
var accessRetryEvery = time.Minute

// wantAccess says whether a grant here sends the access log; one that doesn't
// any more turns it off.
func (d *drainManager) wantAccess(on bool) {
	d.accessMu.Lock()
	d.accessWanted = on
	d.accessMu.Unlock()
	if !on {
		d.accessOff(d.ctx)
	}
}

// reconcileAccess turns the access log off if a drain turned it on and none
// here wants it now, as at boot.
func (d *drainManager) reconcileAccess() {
	d.accessMu.Lock()
	wanted := d.accessWanted
	d.accessMu.Unlock()
	if !wanted {
		d.accessOff(d.ctx)
	}
}

// accessOff turns the access log off once no drain here sends it, if a drain
// turned it on: the mark says so across a restart. It's charged as turning it
// on is, and a cleanup that fails is tried again on its own.
func (d *drainManager) accessOff(ctx context.Context) {
	d.accessMu.Lock()
	defer d.accessMu.Unlock()
	d.accessFile, d.accessAt = "", time.Time{}
	if !d.accessMarked || d.access == nil {
		return
	}
	if d.memory.Take(drain.AccessCheckBytes) {
		call, cancel := context.WithTimeout(ctx, 10*time.Second)
		_, err := d.access.AccessLog(call, false)
		cancel()
		d.memory.Give(drain.AccessCheckBytes)
		if err == nil && os.Remove(d.path("access")) == nil {
			d.accessMarked = false
			return
		}
	}
	if d.accessRetry == nil && ctx.Err() == nil {
		d.accessRetry = time.AfterFunc(accessRetryEvery, func() {
			d.accessMu.Lock()
			d.accessRetry = nil
			d.accessMu.Unlock()
			d.reconcileAccess()
		})
	}
}

// wantsAccess reports a grant that sends this server's access log.
func wantsAccess(grants []drain.Grant, server string) bool {
	return slices.ContainsFunc(grants, func(g drain.Grant) bool {
		return granted(g.Spec, server, drain.SourceAccessLogs)
	})
}
