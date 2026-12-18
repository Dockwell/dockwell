// SPDX-License-Identifier: AGPL-3.0-only

// Package jsonl writes JSON straight into a drain's reserved batch: the JSON
// lines a https_json connection posts, a record or a data point a line, and
// the escaping Loki's and Datadog's JSON use (ADR 0141 sections 2 and 7).
package jsonl

import (
	"math"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/dockwell/dockwell/internal/drain/otlp"
)

// Escape writes s as the inside of a JSON string. Go's own quoting would
// allow escapes JSON doesn't have, such as backslash-x for control bytes,
// and an invalid UTF-8 byte becomes U+FFFD.
func Escape(dst []byte, s string) []byte {
	const hex = "0123456789abcdef"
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
	return dst
}

// Quote writes s as a JSON string.
func Quote(dst []byte, s string) []byte {
	return append(Escape(append(dst, '"'), s), '"')
}

// QuotedSize bounds what Quote writes for s, without writing it: a control
// byte takes six, and any byte past ASCII at most three (U+FFFD for one
// invalid byte), both within six.
func QuotedSize(s string) int {
	n := len(s) + 2
	for i := range len(s) {
		if s[i] < 0x20 || s[i] == '"' || s[i] == '\\' || s[i] >= 0x80 {
			n += 5
		}
	}
	return n
}

// Object writes fields as a JSON object of strings.
func Object(dst []byte, fields [][2]string) []byte {
	dst = append(dst, '{')
	for i, f := range fields {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = Quote(dst, f[0])
		dst = Quote(append(dst, ':'), f[1])
	}
	return append(dst, '}')
}

// ObjectSize bounds what Object writes.
func ObjectSize(fields [][2]string) int {
	n := 2
	for _, f := range fields {
		n += 2 + QuotedSize(f[0]) + QuotedSize(f[1])
	}
	return n
}

// Time writes a time in Unix nanoseconds as a quoted RFC 3339 time in UTC.
func Time(dst []byte, at int64) []byte {
	dst = append(dst, '"')
	dst = time.Unix(0, at).UTC().AppendFormat(dst, time.RFC3339Nano)
	return append(dst, '"')
}

// timeSize is the most Time writes.
const timeSize = len(`"2006-01-02T15:04:05.999999999Z"`) + 8

// Number writes a float as JSON, which has no NaN or infinity: null for them.
func Number(dst []byte, v float64) []byte {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return append(dst, "null"...)
	}
	return strconv.AppendFloat(dst, v, 'g', -1, 64)
}

// numberSize is the most Number writes.
const numberSize = 24

// AppendLog writes one log record as a line:
//
//	{"type":"log","time":"…","level":"info","body":"…","resource":{…},"attributes":{…}}
func AppendLog(dst []byte, at int64, level, text string, resource, attributes [][2]string) []byte {
	dst = append(dst, `{"type":"log","time":`...)
	dst = Time(dst, at)
	dst = append(dst, `,"level":`...)
	dst = Quote(dst, level)
	dst = append(dst, `,"body":`...)
	dst = Quote(dst, text)
	dst = append(dst, `,"resource":`...)
	dst = Object(dst, resource)
	dst = append(dst, `,"attributes":`...)
	dst = Object(dst, attributes)
	return append(dst, '}', '\n')
}

// LogSize bounds what AppendLog writes.
func LogSize(level, text string, resource, attributes [][2]string) int {
	return 96 + timeSize + QuotedSize(level) + QuotedSize(text) + ObjectSize(resource) + ObjectSize(attributes)
}

// AppendMetrics writes a resource's points for the minute that ends at at
// (Unix nanoseconds), a line each. A gauge's line holds the minute's average
// and its high; a counter's its cumulative value and its start:
//
//	{"type":"metric","time":"…","name":"…","unit":"By","kind":"gauge","avg":1,"max":2,"resource":{…},"attributes":{…}}
//	{"type":"metric","time":"…","name":"…","unit":"By","kind":"counter","value":7,"start":"…","resource":{…},"attributes":{…}}
func AppendMetrics(dst []byte, at int64, resource [][2]string, points []otlp.Point) []byte {
	for i := range points {
		p := &points[i]
		dst = append(dst, `{"type":"metric","time":`...)
		dst = Time(dst, at)
		dst = append(dst, `,"name":`...)
		dst = Quote(dst, p.Name)
		dst = append(dst, `,"unit":`...)
		dst = Quote(dst, p.Unit)
		if p.Sum {
			dst = append(dst, `,"kind":"counter","value":`...)
			dst = strconv.AppendInt(dst, int64(p.Value), 10)
			dst = append(dst, `,"start":`...)
			dst = Time(dst, int64(min(p.Start, math.MaxInt64)))
		} else {
			dst = append(dst, `,"kind":"gauge","avg":`...)
			dst = Number(dst, p.Value)
			dst = append(dst, `,"max":`...)
			dst = Number(dst, p.Max)
		}
		dst = append(dst, `,"resource":`...)
		dst = Object(dst, resource)
		dst = append(dst, `,"attributes":`...)
		dst = Object(dst, p.Attributes)
		dst = append(dst, '}', '\n')
	}
	return dst
}

// MetricsSize bounds what AppendMetrics writes.
func MetricsSize(resource [][2]string, points []otlp.Point) int {
	res := ObjectSize(resource)
	n := 0
	for i := range points {
		n += 128 + 2*timeSize + 2*numberSize + QuotedSize(points[i].Name) + QuotedSize(points[i].Unit) + res + ObjectSize(points[i].Attributes)
	}
	return n
}
