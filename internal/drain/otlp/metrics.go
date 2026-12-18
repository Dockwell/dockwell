// SPDX-License-Identifier: AGPL-3.0-only

package otlp

import (
	"math"

	"google.golang.org/protobuf/encoding/protowire"
)

// Series is what a series' points share: the metric's name and unit, and
// the point's attributes, at most three. Sum points are cumulative and
// monotonic. Minutes point to one Series rather than copy it.
type Series struct {
	Name, Unit string
	Sum        bool
	Attributes [][2]string
}

// Point is one data point of a series, in 32 bytes, as a drain's buffered
// minutes hold it.
type Point struct {
	*Series
	// Value is the minute's average for a gauge, or the cumulative total for
	// a sum, with Start its start time in Unix nanoseconds. Max is a gauge's
	// high, or a sum's increase over the minute, which Datadog's count
	// sends; OTLP sends the cumulative total alone.
	Value, Max float64
	Start      uint64
}

// begin opens a length-delimited field whose length is written by end. Three
// bytes hold any length under 2 MiB, past every batch the drain makes, so the
// body is written once and moved back by at most two bytes.
func begin(dst []byte, n protowire.Number) ([]byte, int) {
	dst = protowire.AppendTag(dst, n, protowire.BytesType)
	return append(dst, 0, 0, 0), len(dst)
}

func end(dst []byte, mark int) []byte {
	body := len(dst) - mark - 3
	n := uint64(body) //nolint:gosec // a bounded batch
	size := protowire.SizeVarint(n)
	protowire.AppendVarint(dst[mark:mark], n)
	copy(dst[mark+size:], dst[mark+3:])
	return dst[:len(dst)-(3-size)]
}

func appendPoint(dst []byte, p *Point, at uint64, value float64, integer bool) []byte {
	dst, dp := begin(dst, 1) // NumberDataPoint
	if p.Sum {
		dst = protowire.AppendFixed64(protowire.AppendTag(dst, 2, protowire.Fixed64Type), p.Start)
	}
	dst = protowire.AppendFixed64(protowire.AppendTag(dst, 3, protowire.Fixed64Type), at)
	if integer {
		dst = protowire.AppendFixed64(protowire.AppendTag(dst, 6, protowire.Fixed64Type), uint64(int64(value))) //nolint:gosec // sfixed64 holds the bits of a counter
	} else {
		dst = protowire.AppendFixed64(protowire.AppendTag(dst, 4, protowire.Fixed64Type), math.Float64bits(value))
	}
	dst = appendAttrs(dst, 7, p.Attributes)
	return end(dst, dp)
}

// appendMetric writes one Metric with the points that share its name. A gauge
// is written twice: its averages under its name and its highs under
// <name>.max, as ADR 0141 section 7 says.
func appendMetric(dst []byte, points []Point, at uint64, high bool) []byte {
	p := &points[0]
	dst, m := begin(dst, 2) // ScopeMetrics.metrics
	name := p.Name
	if high {
		name += ".max"
	}
	dst = field(dst, 1, name)
	dst = field(dst, 3, p.Unit)
	if p.Sum {
		var sum int
		dst, sum = begin(dst, 7)
		for i := range points {
			dst = appendPoint(dst, &points[i], at, points[i].Value, true)
		}
		dst = protowire.AppendVarint(protowire.AppendTag(dst, 2, protowire.VarintType), 2) // cumulative
		dst = protowire.AppendVarint(protowire.AppendTag(dst, 3, protowire.VarintType), 1) // monotonic
		dst = end(dst, sum)
	} else {
		var gauge int
		dst, gauge = begin(dst, 5)
		for i := range points {
			v := points[i].Value
			if high {
				v = points[i].Max
			}
			dst = appendPoint(dst, &points[i], at, v, false)
		}
		dst = end(dst, gauge)
	}
	return end(dst, m)
}

// AppendResourceMetrics adds one ResourceMetrics to an
// ExportMetricsServiceRequest: a resource's points for the minute ending at
// at (Unix nanoseconds), in one scope. Points that share a name are next to
// each other.
func AppendResourceMetrics(dst []byte, at uint64, resource [][2]string, points []Point) []byte {
	dst, rm := begin(dst, 1)
	dst = header(dst, 1, attrsSize(resource))
	dst = appendAttrs(dst, 1, resource)
	dst, sm := begin(dst, 2)
	dst = header(dst, 1, size(len("dockwell")))
	dst = field(dst, 1, "dockwell")
	for i := 0; i < len(points); {
		j := i + 1
		for j < len(points) && points[j].Name == points[i].Name {
			j++
		}
		dst = appendMetric(dst, points[i:j], at, false)
		if !points[i].Sum {
			dst = appendMetric(dst, points[i:j], at, true)
		}
		i = j
	}
	dst = end(dst, sm)
	return end(dst, rm)
}

// Bound is at least what AppendResourceMetrics writes for these points, so a
// caller can refuse a group before it would grow a fixed buffer.
func Bound(resource [][2]string, points []Point) int {
	n := 64 + attrsSize(resource)
	for i := range points {
		p := &points[i]
		each := 96 + 2*len(p.Name) + 2*len(p.Unit)
		for _, a := range p.Attributes {
			each += 16 + len(a[0]) + len(a[1])
		}
		n += 2 * each
	}
	return n
}
