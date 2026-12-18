// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"strconv"
	"unicode/utf16"
	"unicode/utf8"
)

// JournalEntry is an entry of journalctl's JSON as a drain reads it: each
// field a slice of the line, or of the parser's scratch where it was escaped,
// valid until the next Parse.
type JournalEntry struct {
	Cursor, Boot, Message, Priority, Unit, Identifier []byte
	// SeqID and Seq are the cursor's seqnum ID and seqnum, which name the
	// entry in its journal: seqnums go up by one within a seqnum ID.
	SeqID []byte
	Seq   uint64
	// At is __REALTIME_TIMESTAMP, in nanoseconds.
	At int64
	// NoMessage says MESSAGE is null or missing, as journalctl prints a field
	// it won't, so the entry can't be sent as it was.
	NoMessage bool
}

// JournalScratch is a parser's scratch: a line, and the words for seven
// binary fields.
const JournalScratch = MaxJournalLine + 7*40

// JournalParser decodes journal entries without allocating: the scratch it
// holds is as long as the longest line, as an escaped value never decodes
// longer than it was written, with room for the few words that say a field
// is binary.
type JournalParser struct{ scratch []byte }

// NewJournalParser holds scratch for lines up to MaxJournalLine.
func NewJournalParser() *JournalParser {
	return &JournalParser{scratch: make([]byte, 0, JournalScratch)}
}

// Parse reads line into e, or reports it isn't an entry with a cursor.
func (p *JournalParser) Parse(line []byte, e *JournalEntry) bool {
	*e = JournalEntry{}
	if len(line) > MaxJournalLine {
		return false
	}
	p.scratch = p.scratch[:0]
	ok := eachMember(line, func(key, value []byte) bool {
		var dst *[]byte
		switch string(key) {
		case "__CURSOR":
			dst = &e.Cursor
		case "__REALTIME_TIMESTAMP":
			v := p.text(value)
			us, err := parseUint(v)
			if err != nil {
				return false
			}
			e.At = int64(min(us, 1<<62/1000)) * 1000
			return true
		case "_BOOT_ID":
			dst = &e.Boot
		case "MESSAGE":
			if string(value) == "null" {
				e.NoMessage = true
				return true
			}
			dst = &e.Message
		case "PRIORITY":
			dst = &e.Priority
		case "_SYSTEMD_UNIT":
			dst = &e.Unit
		case "SYSLOG_IDENTIFIER":
			dst = &e.Identifier
		default:
			return true
		}
		*dst = p.text(value)
		return true
	})
	if !ok || len(e.Cursor) == 0 {
		return false
	}
	for part := range bytes.SplitSeq(e.Cursor, []byte(";")) {
		switch {
		case bytes.HasPrefix(part, []byte("s=")):
			e.SeqID = part[2:]
		case bytes.HasPrefix(part, []byte("i=")):
			n, err := parseHex(part[2:])
			if err != nil {
				return false
			}
			e.Seq = n
		}
	}
	return len(e.SeqID) > 0
}

// text is a value's text: a string's, unescaped where it has to be, or the
// bytes of an array of numbers journald keeps a field as when it isn't text.
func (p *JournalParser) text(v []byte) []byte {
	switch {
	case len(v) >= 2 && v[0] == '"':
		inner := v[1 : len(v)-1]
		if bytes.IndexByte(inner, '\\') < 0 {
			return inner
		}
		start := len(p.scratch)
		p.scratch = unescape(p.scratch, inner)
		return p.scratch[start:]
	case len(v) >= 2 && v[0] == '[':
		start := len(p.scratch)
		for n := range bytes.SplitSeq(bytes.TrimSpace(v[1:len(v)-1]), []byte(",")) {
			b, err := parseUint(bytes.TrimSpace(n))
			if err != nil {
				break
			}
			p.scratch = append(p.scratch, byte(b&0xff))
		}
		if out := p.scratch[start:]; utf8.Valid(out) {
			return out
		}
		n := len(p.scratch) - start
		p.scratch = append(p.scratch[:start], "a binary message of "...)
		p.scratch = strconv.AppendInt(p.scratch, int64(n), 10)
		p.scratch = append(p.scratch, " bytes"...)
		return p.scratch[start:]
	}
	return nil
}

// eachMember passes each member of a JSON object, its key and its value's
// raw bytes, and reports whether the object was whole and each said go on.
func eachMember(b []byte, each func(key, value []byte) bool) bool {
	i := skipSpace(b, 0)
	if i >= len(b) || b[i] != '{' {
		return false
	}
	i = skipSpace(b, i+1)
	if i < len(b) && b[i] == '}' {
		return true
	}
	for i < len(b) {
		if b[i] != '"' {
			return false
		}
		end := stringEnd(b, i)
		if end < 0 {
			return false
		}
		key := b[i+1 : end-1]
		i = skipSpace(b, end)
		if i >= len(b) || b[i] != ':' {
			return false
		}
		i = skipSpace(b, i+1)
		vend := valueEnd(b, i)
		if vend < 0 {
			return false
		}
		if !each(key, b[i:vend]) {
			return false
		}
		i = skipSpace(b, vend)
		switch {
		case i < len(b) && b[i] == ',':
			i = skipSpace(b, i+1)
		case i < len(b) && b[i] == '}':
			return true
		default:
			return false
		}
	}
	return false
}

func skipSpace(b []byte, i int) int {
	for i < len(b) && (b[i] == ' ' || b[i] == '\t' || b[i] == '\n' || b[i] == '\r') {
		i++
	}
	return i
}

// stringEnd is the index after the string that starts at b[i], or -1.
func stringEnd(b []byte, i int) int {
	for j := i + 1; j < len(b); j++ {
		switch b[j] {
		case '\\':
			j++
		case '"':
			return j + 1
		}
	}
	return -1
}

// valueEnd is the index after the value that starts at b[i], or -1.
func valueEnd(b []byte, i int) int {
	if i >= len(b) {
		return -1
	}
	switch b[i] {
	case '"':
		return stringEnd(b, i)
	case '[', '{':
		depth := 0
		for j := i; j < len(b); j++ {
			switch b[j] {
			case '"':
				end := stringEnd(b, j)
				if end < 0 {
					return -1
				}
				j = end - 1
			case '[', '{':
				depth++
			case ']', '}':
				depth--
				if depth == 0 {
					return j + 1
				}
			}
		}
		return -1
	}
	j := i
	for j < len(b) && b[j] != ',' && b[j] != '}' && b[j] != ']' && b[j] != ' ' && b[j] != '\n' && b[j] != '\t' && b[j] != '\r' {
		j++
	}
	if j == i {
		return -1
	}
	return j
}

// unescape appends a JSON string's unescaped text to dst. It never writes
// more than in holds.
func unescape(dst, in []byte) []byte {
	for i := 0; i < len(in); i++ {
		c := in[i]
		if c != '\\' || i+1 == len(in) {
			dst = append(dst, c)
			continue
		}
		i++
		switch in[i] {
		case 'n':
			dst = append(dst, '\n')
		case 't':
			dst = append(dst, '\t')
		case 'r':
			dst = append(dst, '\r')
		case 'b':
			dst = append(dst, '\b')
		case 'f':
			dst = append(dst, '\f')
		case 'u':
			r, n := hexRune(in[i+1:])
			if n == 0 {
				dst = append(dst, '\\', 'u')
				continue
			}
			i += n
			if utf16.IsSurrogate(r) && i+2 < len(in) && in[i+1] == '\\' && in[i+2] == 'u' {
				if r2, n2 := hexRune(in[i+3:]); n2 > 0 {
					if d := utf16.DecodeRune(r, r2); d != utf8.RuneError {
						r = d
						i += 2 + n2
					}
				}
			}
			dst = utf8.AppendRune(dst, r)
		default:
			dst = append(dst, in[i])
		}
	}
	return dst
}

func hexRune(b []byte) (rune, int) {
	if len(b) < 4 {
		return 0, 0
	}
	n, err := parseHex(b[:4])
	if err != nil {
		return 0, 0
	}
	return rune(n), 4 //nolint:gosec // four hex digits
}

func parseHex(b []byte) (uint64, error) {
	if len(b) == 0 || len(b) > 16 {
		return 0, strconv.ErrSyntax
	}
	var n uint64
	for _, c := range b {
		switch {
		case c >= '0' && c <= '9':
			n = n<<4 | uint64(c-'0')
		case c >= 'a' && c <= 'f':
			n = n<<4 | uint64(c-'a'+10)
		case c >= 'A' && c <= 'F':
			n = n<<4 | uint64(c-'A'+10)
		default:
			return 0, strconv.ErrSyntax
		}
	}
	return n, nil
}

func parseUint(b []byte) (uint64, error) {
	if len(b) == 0 || len(b) > 19 {
		return 0, strconv.ErrSyntax
	}
	var n uint64
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, strconv.ErrSyntax
		}
		n = n*10 + uint64(c-'0')
	}
	return n, nil
}

// JournalLevel is a journal priority's level, as ADR 0067 reads one.
func JournalLevel(priority []byte) string {
	if len(priority) == 1 {
		switch priority[0] {
		case '0', '1', '2', '3':
			return "error"
		case '4':
			return "warn"
		case '7':
			return "debug"
		}
	}
	return "info"
}

// CutText cuts text to MaxMessage on a character boundary, and reports a cut.
func CutText(text []byte) ([]byte, bool) {
	if len(text) <= MaxMessage {
		return text, false
	}
	n := MaxMessage
	for n > 0 && !utf8.RuneStart(text[n]) {
		n--
	}
	return text[:n], true
}
