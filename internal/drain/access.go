// SPDX-License-Identifier: AGPL-3.0-only

package drain

import (
	"bytes"
	"net/netip"
	"slices"
	"strconv"
)

// Access log options (ADR 0141 section 2).
const (
	// AddressesMasked sends a client's address cut to its /24 or /48, the
	// default.
	AddressesMasked = "masked"
	// AddressesFull sends it whole.
	AddressesFull = "full"
)

// alwaysDropped are query parameters never sent, whatever query_strings
// says: a setup link's key and a sign-in's code and state, which still work
// while they sit in a log (ADR 0105), as Caddy's own log filters them.
var alwaysDropped = [...]string{"key", "code", "state"}

// AccessParser reads the ingress's access log, one line of Caddy's JSON a
// request, into a record's body, with a drain's options.
type AccessParser struct {
	JournalParser
	body []byte
}

// accessScratch is a parser's scratch: an escaped value never decodes longer
// than the line it's in.
const accessScratch = MaxAccessLine

// accessBody is a body's room: its text up to MaxMessage, and the last
// character, numbers and closing past it.
const accessBody = MaxMessage + 1024

// NewAccessParser holds scratch for lines up to MaxAccessLine.
func NewAccessParser() *AccessParser {
	return &AccessParser{JournalParser: JournalParser{scratch: make([]byte, 0, accessScratch)}, body: make([]byte, 0, accessBody)}
}

// Access is a request as a drain sends it.
type Access struct {
	// Body is the record's text: a JSON object of the request's host,
	// method, path, its query when sent, status, size, duration in
	// milliseconds, upstream and client address. It's the parser's until
	// the next Parse.
	Body []byte
	// At is when Caddy logged it, in nanoseconds.
	At int64
	// Level is from the status: error for 5xx, warn for 4xx, else info.
	Level string
	// Cut says the body was cut to MaxMessage.
	Cut bool
}

// Parse reads one line of the access log, or reports it isn't a request's.
func (p *AccessParser) Parse(line []byte, queries, full bool, out *Access) bool {
	*out = Access{}
	if len(line) > MaxAccessLine {
		return false
	}
	p.scratch = p.scratch[:0]
	var host, method, uri, client, remote, upstream []byte
	var status, size uint64
	var duration float64
	var seen bool
	ok := eachMember(line, func(key, value []byte) bool {
		switch string(key) {
		case "ts":
			ts, err := strconv.ParseFloat(string(value), 64)
			if err != nil {
				return false
			}
			out.At = int64(ts * 1e9)
		case "status":
			status, _ = parseUint(value)
			seen = true
		case "size":
			size, _ = parseUint(value)
		case "duration":
			duration, _ = strconv.ParseFloat(string(value), 64)
		case "upstream":
			upstream = p.text(value)
		case "request":
			return eachMember(value, func(key, value []byte) bool {
				switch string(key) {
				case "host":
					host = p.text(value)
				case "method":
					method = p.text(value)
				case "uri":
					uri = p.text(value)
				case "client_ip":
					client = p.text(value)
				case "remote_ip":
					remote = p.text(value)
				}
				return true
			})
		}
		return true
	})
	if !ok || !seen || len(method) == 0 {
		return false
	}
	if len(client) == 0 {
		client = remote
	}
	path, query, _ := bytes.Cut(uri, []byte("?"))
	b := p.body[:0]
	b = append(b, `{"host":`...)
	b = appendJSON(b, host)
	b = append(b, `,"method":`...)
	b = appendJSON(b, method)
	b = append(b, `,"path":`...)
	b = appendJSON(b, path)
	if queries {
		b = appendQuery(b, query)
	}
	b = append(b, `,"status":`...)
	b = strconv.AppendUint(b, status, 10)
	b = append(b, `,"size":`...)
	b = strconv.AppendUint(b, size, 10)
	b = append(b, `,"duration_ms":`...)
	b = strconv.AppendFloat(b, duration*1000, 'f', 3, 64)
	if len(upstream) > 0 {
		b = append(b, `,"upstream":`...)
		b = appendJSON(b, upstream)
	}
	if len(client) > 0 {
		b = append(b, `,"client":`...)
		var addr [64]byte
		b = appendJSON(b, clientAddress(addr[:0], client, full))
	}
	b = append(b, '}')
	p.body = b
	out.Body, out.Cut = b, len(b) > MaxMessage
	switch {
	case status >= 500:
		out.Level = "error"
	case status >= 400:
		out.Level = "warn"
	default:
		out.Level = "info"
	}
	return true
}

// appendQuery appends the query's parameters, but those always dropped, as a
// "query" member, or nothing when none are left.
func appendQuery(b, query []byte) []byte {
	mark := len(b)
	b = append(b, `,"query":"`...)
	first := true
	for param := range bytes.SplitSeq(query, []byte("&")) {
		name, _, _ := bytes.Cut(param, []byte("="))
		if len(param) == 0 || slices.Contains(alwaysDropped[:], string(name)) {
			continue
		}
		if !first {
			b = append(b, '&')
		}
		first = false
		b = appendEscaped(b, param)
	}
	if first {
		return b[:mark]
	}
	return append(b, '"')
}

// clientAddress is a client's address as sent: cut to its /24 or /48 unless
// full, and nothing that isn't an address.
func clientAddress(dst, b []byte, full bool) []byte {
	ip, err := netip.ParseAddr(string(b))
	if err != nil {
		return nil
	}
	ip = ip.Unmap().WithZone("")
	if !full {
		bits := 24
		if ip.Is6() {
			bits = 48
		}
		if p, err := ip.Prefix(bits); err == nil {
			ip = p.Addr()
		}
	}
	return ip.AppendTo(dst)
}

// appendJSON appends s as a JSON string.
func appendJSON(dst, s []byte) []byte {
	return append(appendEscaped(append(dst, '"'), s), '"')
}

// appendEscaped appends s escaped for a JSON string, cut on a character
// boundary once the body passes MaxMessage, so it stays within its room.
func appendEscaped(dst, s []byte) []byte {
	const hex = "0123456789abcdef"
	for _, c := range s {
		if len(dst) > MaxMessage && (c < 0x80 || c >= 0xc0) {
			break
		}
		switch {
		case c == '"' || c == '\\':
			dst = append(dst, '\\', c)
		case c < 0x20:
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&0xf])
		default:
			dst = append(dst, c)
		}
	}
	return dst
}
