// SPDX-License-Identifier: AGPL-3.0-only

// Package loki implements Loki's JSON push protocol.
package loki

import (
	"bytes"
	"strconv"
	"unicode/utf8"
)

// Stream is one entry in the push request. Only stable fields become labels.
type Stream struct {
	Labels map[string]string `json:"stream"`
	Values [][]any           `json:"values"`
}

// Append writes directly into the caller's reserved batch. The common
// printable path does not allocate an encoded copy of the whole line.
func Append(dst []byte, at int64, text string, labels, metadata [][2]string) []byte {
	dst = append(dst, `{"stream":`...)
	dst = object(dst, labels)
	dst = append(dst, `,"values":[["`...)
	dst = strconv.AppendInt(dst, at, 10)
	dst = append(dst, '"', ',')
	dst = quote(dst, text)
	if len(metadata) > 0 {
		dst = object(append(dst, ','), metadata)
	}
	return append(dst, ']', ']', '}')
}

func object(dst []byte, fields [][2]string) []byte {
	dst = append(dst, '{')
	for i, field := range fields {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = quote(dst, field[0])
		dst = quote(append(dst, ':'), field[1])
	}
	return append(dst, '}')
}

// QuotedSize bounds the encoded line without allocating a second copy.
func QuotedSize(s string) int {
	n := len(s) + 2
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == '"' || s[i] == '\\' || s[i] >= 0x80 {
			n += 5
		}
	}
	return n
}

// Write JSON escapes straight into the batch. Go string quoting would
// allow invalid JSON escapes such as backslash-x for control characters.
func quote(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
	dst = append(dst, '"')
	for _, c := range s {
		switch {
		case c == '"' || c == '\\':
			dst = append(dst, '\\', byte(c))
		case c < 0x20:
			dst = append(dst, '\\', 'u', '0', '0', hex[c>>4], hex[c&15])
		case c < utf8.RuneSelf:
			dst = append(dst, byte(c))
		default:
			dst = utf8.AppendRune(dst, c)
		}
	}
	return append(dst, '"')
}

// Reason returns only known codes. A Loki error can quote the line and labels.
func Reason(body []byte) string {
	b := bytes.ToLower(body)
	for _, p := range [][2]string{{"too old", "too_old"}, {"too far behind", "too_old"}, {"out of order", "out_of_order"}, {"line too long", "line_too_long"}, {"line size", "line_too_long"}, {"structured metadata", "metadata"}, {"label", "labels"}} {
		if bytes.Contains(b, []byte(p[0])) {
			return p[1]
		}
	}
	return "rejected"
}
