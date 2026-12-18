// SPDX-License-Identifier: AGPL-3.0-only

// Package datadog writes logs for Datadog's log intake and metrics for its
// series API, straight into a drain's reserved batch, and reads their
// receipts in place (ADR 0141 sections 5 and 7).
package datadog

import (
	"bytes"
	"strconv"
	"unicode/utf8"

	"github.com/dockwell/dockwell/internal/drain/jsonl"
	"github.com/dockwell/dockwell/internal/drain/otlp"
)

// Sites are the Datadog sites a connection may name.
var Sites = []string{"datadoghq.com", "us3.datadoghq.com", "us5.datadoghq.com", "datadoghq.eu", "ap1.datadoghq.com", "ap2.datadoghq.com", "ddog-gov.com"}

// LogsURL is a site's log intake.
func LogsURL(site string) string { return "https://http-intake.logs." + site + "/api/v2/logs" }

// SeriesURL is a site's metric intake.
func SeriesURL(site string) string { return "https://api." + site + "/api/v2/series" }

// ValidateURL checks an API key at a site.
func ValidateURL(site string) string { return "https://api." + site + "/api/v1/validate" }

// Header carries the API key.
const Header = "DD-API-KEY"

// status is Datadog's status for a level: it has no trace or fatal.
func status(level string) string {
	switch level {
	case "trace", "debug":
		return "debug"
	case "warn":
		return "warning"
	case "error":
		return "error"
	case "fatal":
		return "critical"
	}
	return "info"
}

// maxTag is the longest tag Datadog keeps.
const maxTag = 200

// tag writes key:value as the inside of a JSON string, cut to maxTag, with
// the comma that separates ddtags made an underscore.
func tag(dst []byte, key, value string) []byte {
	value = value[:min(len(value), max(0, maxTag-len(key)-1))]
	// Not inside a character the cut split.
	for value != "" {
		if r, size := utf8.DecodeLastRuneInString(value); r != utf8.RuneError || size != 1 {
			break
		}
		value = value[:len(value)-1]
	}
	dst = jsonl.Escape(dst, key)
	dst = append(dst, ':')
	start := len(dst)
	dst = jsonl.Escape(dst, value)
	for i := start; i < len(dst); i++ {
		if dst[i] == ',' {
			dst[i] = '_'
		}
	}
	return dst
}

// AppendLog writes one log record as Datadog takes it, an element of the
// request's array: ddsource, service, hostname and status from the level,
// ddtags with the project, environment, replica and source, the message and
// its time in milliseconds, and the record's other attributes under their
// own names (ADR 0141 section 7).
func AppendLog(dst []byte, at int64, level, text, service, host string, tags, attributes [][2]string) []byte {
	dst = append(dst, `{"ddsource":"dockwell","service":`...)
	dst = jsonl.Quote(dst, service)
	dst = append(dst, `,"hostname":`...)
	dst = jsonl.Quote(dst, host)
	dst = append(dst, `,"status":"`...)
	dst = append(dst, status(level)...)
	dst = append(dst, `","timestamp":`...)
	dst = strconv.AppendInt(dst, at/1e6, 10)
	dst = append(dst, `,"ddtags":"`...)
	for i, t := range tags {
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = tag(dst, t[0], t[1])
	}
	dst = append(dst, `","message":`...)
	dst = jsonl.Quote(dst, text)
	for _, a := range attributes {
		dst = append(dst, ',')
		dst = jsonl.Quote(dst, a[0])
		dst = append(dst, ':')
		dst = jsonl.Quote(dst, a[1])
	}
	return append(dst, '}')
}

// LogSize bounds what AppendLog writes.
func LogSize(text, service, host string, tags, attributes [][2]string) int {
	n := 160 + jsonl.QuotedSize(service) + jsonl.QuotedSize(host) + jsonl.QuotedSize(text) + jsonl.ObjectSize(attributes)
	for _, t := range tags {
		n += 2 + 6*(len(t[0])+len(t[1]))
	}
	return n
}

// AppendSeries writes a resource's points for the minute that ends at at
// (Unix seconds), as elements of the series request's array: a gauge as
// type 3 twice, its average under its name and its high as <name>.max, and a
// sum as a count, type 1, of the minute's increase over 60 s. The host goes
// as the series' resource, everything else as tags.
func AppendSeries(dst []byte, at int64, host string, tags [][2]string, points []otlp.Point) []byte {
	for i := range points {
		p := &points[i]
		if i > 0 {
			dst = append(dst, ',')
		}
		dst = series(dst, at, host, tags, p, false)
		if !p.Sum {
			dst = series(append(dst, ','), at, host, tags, p, true)
		}
	}
	return dst
}

func series(dst []byte, at int64, host string, tags [][2]string, p *otlp.Point, high bool) []byte {
	dst = append(dst, `{"metric":"`...)
	dst = jsonl.Escape(dst, p.Name)
	value := p.Value
	if high {
		dst = append(dst, ".max"...)
		value = p.Max
	}
	if p.Sum {
		// A sum's Max is the minute's increase (otlp.Point).
		dst = append(dst, `","type":1,"interval":60,"points":[{"timestamp":`...)
		value = max(p.Max, 0)
	} else {
		dst = append(dst, `","type":3,"points":[{"timestamp":`...)
	}
	dst = strconv.AppendInt(dst, at, 10)
	dst = append(dst, `,"value":`...)
	dst = jsonl.Number(dst, value)
	dst = append(dst, `}],"resources":[{"type":"host","name":`...)
	dst = jsonl.Quote(dst, host)
	dst = append(dst, `}],"tags":[`...)
	first := true
	for _, list := range [2][][2]string{tags, p.Attributes} {
		for _, t := range list {
			if !first {
				dst = append(dst, ',')
			}
			first = false
			dst = append(dst, '"')
			dst = tag(dst, t[0], t[1])
			dst = append(dst, '"')
		}
	}
	return append(dst, ']', '}')
}

// SeriesSize bounds what AppendSeries writes.
func SeriesSize(host string, tags [][2]string, points []otlp.Point) int {
	shared := seriesBytes + jsonl.QuotedSize(host) + tagsSize(tags)
	n := 0
	for i := range points {
		each := shared + jsonl.QuotedSize(points[i].Name) + tagsSize(points[i].Attributes)
		if points[i].Sum {
			n += each
		} else {
			// The average and the high, as <name>.max.
			n += 2 * each
		}
	}
	return n
}

// seriesBytes is a series' own JSON beside its name, host and tags: its
// keys, type and interval, a timestamp, a value, the brackets and the comma
// before the next.
const seriesBytes = 176

// tagsSize bounds what tag writes for tags, each quoted with its comma: a
// tag is key:value, cut, never longer than the two quoted.
func tagsSize(tags [][2]string) int {
	n := 0
	for _, t := range tags {
		n += jsonl.QuotedSize(t[0]) + jsonl.QuotedSize(t[1])
	}
	return n
}

// Errors counts the entries of a series receipt's errors array, read in
// place, at most limit: each names a series Datadog refused. A receipt
// with no such array, or one cut short, counts what it holds.
func Errors(body []byte, limit int) int {
	i := bytes.Index(body, []byte(`"errors"`))
	if i < 0 {
		return 0
	}
	b := body[i+len(`"errors"`):]
	// The colon, then the array.
	j := 0
	for j < len(b) && (b[j] == ' ' || b[j] == '\n' || b[j] == '\r' || b[j] == '\t' || b[j] == ':') {
		j++
	}
	if j >= len(b) || b[j] != '[' {
		return 0
	}
	b = b[j+1:]
	n, depth, in, esc, seen := 0, 0, false, false, false
	for _, c := range b {
		switch {
		case esc:
			esc = false
		case in:
			switch c {
			case '\\':
				esc = true
			case '"':
				in = false
			}
		case c == '"':
			in, seen = true, true
		case c == '[' || c == '{':
			depth++
			seen = true
		case c == '}':
			depth--
		case c == ']':
			if depth == 0 {
				if seen {
					n++
				}
				return min(n, limit)
			}
			depth--
		case c == ',' && depth == 0:
			// An entry ends at its comma, and the next begins.
			if seen {
				n++
			}
			seen = false
		case c != ' ' && c != '\n' && c != '\r' && c != '\t':
			seen = true
		}
	}
	if seen {
		n++
	}
	return min(n, limit)
}
