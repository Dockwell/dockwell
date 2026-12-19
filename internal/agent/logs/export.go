// SPDX-License-Identifier: AGPL-3.0-only

package logs

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
)

// Position is a logical checkpoint with an optional physical hint. Each
// container has its own position. Offset points to the record, not past it.
type Position struct {
	drain.Identity
	Offset int64
	File   string
}

// ExportLine is valid only during the callback.
type ExportLine struct {
	Position
	Text   []byte
	Cut    bool
	Gap    bool
	NoTime bool
}

// ExportReader is shared by the drains and reads one file at a time.
type ExportReader struct {
	mem   *drain.Memory
	buf   *bufio.Reader
	gz    *gzip.Reader
	parts [2]fragment
}
type fragment struct {
	at    time.Time
	data  []byte
	over  bool
	start int64
	file  string
}
type dockerLine struct {
	Log    string
	Stream string
	Time   time.Time
}

// One physical line, a partial line for each stream, flate's reader,
// the inotify event buffer, and transient JSON decode space.
const fileBytes = drain.FileReaderBytes

// Open acquires the shared reader once, before allocating its buffers.
func (r *ExportReader) Open(mem *drain.Memory) bool {
	if r.mem != nil {
		return r.mem == mem
	}
	if !mem.Take(fileBytes) {
		return false
	}
	r.mem = mem
	return true
}

// Close returns the reader's memory on revocation, renewal or shutdown.
func (r *ExportReader) Close() {
	mem := r.mem
	*r = ExportReader{}
	if mem != nil {
		mem.Give(fileBytes)
	}
}

// A missing timestamp is a cut at the last known position on its stream.
// Before the stream's first timestamp there is only the seek time. Keep
// those cuts in a separate sequence so a replay cannot mistake one for
// the dated record it is looking for. They never produce a record UID.
const undatedSequence = 1 << 63

func lineIdentity(at time.Time, stream string, prev drain.Identity, pos Position) drain.Identity {
	if at.IsZero() {
		if prev.Stream == "" {
			return drain.Identity{Stream: stream, Time: pos.Time, Seq: undatedSequence}
		}
		prev.Seq++
		return prev
	}
	id := drain.Identity{Stream: stream, Time: at.UnixNano()}
	if prev.Stream != "" && prev.Time == id.Time && prev.Seq < undatedSequence {
		id.Seq = prev.Seq + 1
	}
	return id
}

// ReadFiles follows renames through the open file and recovers by identity
// through retained generations when a hint no longer identifies the record.
func (r *ExportReader) ReadFiles(ctx context.Context, path string, pos Position, each func(ExportLine) bool) error {
	if r.mem == nil {
		return errors.New("drain reader has no memory reservation")
	}
	for i := range r.parts {
		r.parts[i] = fragment{data: r.parts[i].data[:0]}
	}
	if r.buf == nil {
		r.buf = bufio.NewReaderSize(nil, 128<<10)
		for i := range r.parts {
			r.parts[i].data = make([]byte, 0, 64<<10)
		}
	}
	// For equal timestamps the hint points to the first occurrence, so
	// resuming can verify the sequence without rescanning every rotation.
	var first [2]Position
	var prev [2]drain.Identity
	found := pos.Stream == ""
	visit := func(file string, compressed, hint bool) (done bool, err error) {
		f, err := os.Open(file) //nolint:gosec // path built from the engine root and a verified container ID
		if err != nil {
			return false, err
		}
		defer f.Close()
		var input io.Reader = f
		var off int64
		if compressed {
			if r.gz == nil {
				r.gz, err = gzip.NewReader(f)
			} else {
				err = r.gz.Reset(f)
			}
			if err != nil {
				return false, err
			}
			defer r.gz.Close()
			input = r.gz
			if hint {
				off, err = io.CopyN(io.Discard, input, pos.Offset)
				if errors.Is(err, io.EOF) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
			}
		} else if hint {
			off, err = f.Seek(pos.Offset, io.SeekStart)
			if err != nil {
				return false, err
			}
		}
		r.buf.Reset(input)
		for {
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			raw, err := r.buf.ReadSlice('\n')
			if errors.Is(err, io.EOF) {
				return false, nil
			}
			if err != nil {
				return false, err
			}
			name, at, text, end, err := decodeDockerLine(raw)
			if err != nil {
				if hint {
					return false, nil
				}
				return false, err
			}
			stream := 0
			if name == "stderr" {
				stream = 1
			} else if name != "stdout" {
				return false, errors.New("unknown Docker output stream")
			}
			p := &r.parts[stream]
			if p.file == "" {
				p.at, p.start, p.file = at, off, file
			}
			off += int64(len(raw))
			if len(p.data)+len(text) > 64<<10 {
				p.over = true
			} else if !p.over {
				p.data = append(p.data, text...)
			}
			if !end {
				continue
			}
			id := lineIdentity(p.at, name, prev[stream], pos)
			if id.Seq == 0 || id.Seq == undatedSequence {
				first[stream] = Position{Offset: p.start, File: p.file}
				if r.parts[1-stream].file != "" {
					first[stream].File = ""
				}
			}
			entry := ExportLine{Position: Position{Identity: id, Offset: first[stream].Offset, File: first[stream].File}, Text: bytes.TrimSuffix(p.data, []byte{'\r'}), Cut: p.over || p.at.IsZero(), NoTime: p.at.IsZero()}
			*p = fragment{data: p.data[:0]}
			if hint {
				if id.Time != pos.Time || id.Stream != pos.Stream {
					return false, nil
				}
				hint = false
			}
			prev[stream] = id
			if !found && id == pos.Identity {
				found = true
				continue
			}
			if !found && id.Time > pos.Time {
				entry.Gap = true
				found = true
			}
			if !found || pos.Stream == "" && !entry.NoTime && id.Time < pos.Time {
				continue
			}
			if !each(entry) {
				return true, nil
			}
		}
	}
	oldest := 4
	if !found && pos.File != "" && pos.Offset >= 0 {
		// A compressed hint is a decompressed offset. Skipping bytes in
		// flate avoids decoding the whole backlog before every batch.
		// Only derive paths from the authenticated container, never from
		// the checkpoint, and check the logical identity at the hint.
		for generation := 0; generation <= oldest; generation++ {
			file := path
			if generation != 0 {
				file += "." + strconv.Itoa(generation)
			}
			compressed := generation != 0 && pos.File == file+".gz"
			if compressed {
				file += ".gz"
			}
			if pos.File != file {
				continue
			}
			done, err := visit(file, compressed, true)
			if err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			if done || found && generation == 0 {
				return nil
			}
			if found {
				oldest = generation - 1
				break
			}
			prev = [2]drain.Identity{}
			for i := range r.parts {
				r.parts[i] = fragment{data: r.parts[i].data[:0]}
			}
			break
		}
	}
	for i := oldest; i >= 1; i-- {
		base := path + "." + strconv.Itoa(i)
		done, err := visit(base+".gz", true, false)
		if errors.Is(err, os.ErrNotExist) {
			done, err = visit(base, false, false)
		}
		if done || err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	_, err := visit(path, false, false)
	return err
}

// Resume matches a position in API or archive output. Equal timestamps are
// counted independently on the two streams.
func Resume(pos Position, each func(ExportLine) bool) func(time.Time, docker.LogStream, []byte, bool) bool {
	var prev [3]drain.Identity
	found := pos.Stream == ""
	return func(t time.Time, s docker.LogStream, text []byte, cut bool) bool {
		stream := "stdout"
		if s == docker.Stderr {
			stream = "stderr"
		}
		id := lineIdentity(t, stream, prev[s], pos)
		prev[s] = id
		if !found && id == pos.Identity {
			found = true
			return true
		}
		gap := !found && id.Time > pos.Time
		found = found || gap
		if !found || pos.Stream == "" && !t.IsZero() && id.Time < pos.Time {
			return true
		}
		return each(ExportLine{Position: Position{Identity: id}, Text: text, Cut: cut || t.IsZero(), NoTime: t.IsZero(), Gap: gap})
	}
}

// Plain Docker records need no intermediate string or decoder. Only take
// the exact three-field shape with no escapes except the final newline.
// Fragments, quoted text, attributes and other field orders use JSON.
func decodeDockerLine(raw []byte) (string, time.Time, []byte, bool, error) {
	if b, ok := bytes.CutPrefix(raw, []byte(`{"log":`)); ok {
		b = bytes.TrimPrefix(b, []byte(" "))
		if len(b) > 0 && b[0] == '"' {
			i := bytes.IndexAny(b[1:], "\\\"")
			if i >= 0 && bytes.HasPrefix(b[1+i:], []byte(`\n",`)) {
				body := b[1 : 1+i]
				tail := bytes.TrimPrefix(b[1+i+4:], []byte(" "))
				stream := ""
				for _, name := range []string{"stdout", "stderr"} {
					if rest, ok := bytes.CutPrefix(tail, []byte(`"stream":"`+name+`","time":"`)); ok {
						tail = rest
						stream = name
						break
					}
					if rest, ok := bytes.CutPrefix(tail, []byte(`"stream": "`+name+`", "time": "`)); ok {
						tail = rest
						stream = name
						break
					}
				}
				if stamp, ok := bytes.CutSuffix(tail, []byte("\"}\n")); ok && stream != "" && len(stamp) <= 40 {
					if at, err := time.Parse(time.RFC3339Nano, string(stamp)); err == nil {
						return stream, at, body, true, nil
					}
				}
			}
		}
	}
	var line dockerLine
	err := json.Unmarshal(raw, &line)
	text, end := strings.CutSuffix(line.Log, "\n")
	return line.Stream, line.Time, []byte(text), end, err
}
