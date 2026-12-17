// SPDX-License-Identifier: AGPL-3.0-only

// Package otlp implements the logs subset of OTLP/HTTP without registering
// collector descriptors in the agent.
package otlp

import (
	"google.golang.org/protobuf/encoding/protowire"
)

// Length-delimited messages are sized first so even a wide log line
// needs no scratch buffers outside the reserved batch.
func size(n int) int { return 1 + protowire.SizeBytes(n) } // all tags here are one byte

func header(dst []byte, n protowire.Number, length int) []byte {
	return protowire.AppendVarint(protowire.AppendTag(dst, n, protowire.BytesType), uint64(length)) //nolint:gosec // length of a bounded field
}

func field(dst []byte, n protowire.Number, value string) []byte {
	return protowire.AppendString(protowire.AppendTag(dst, n, protowire.BytesType), value)
}

func attrSize(a [2]string) int {
	return size(len(a[0])) + size(size(len(a[1])))
}

func attrsSize(attrs [][2]string) int {
	var total int
	for _, a := range attrs {
		total += size(attrSize(a))
	}
	return total
}

func appendAttrs(dst []byte, n protowire.Number, attrs [][2]string) []byte {
	for _, a := range attrs {
		dst = header(dst, n, attrSize(a))
		dst = field(dst, 1, a[0])
		dst = header(dst, 2, size(len(a[1])))
		dst = field(dst, 1, a[1])
	}
	return dst
}

// Append adds one ResourceLogs entry to an ExportLogsServiceRequest.
func Append(dst []byte, at, severity uint64, level, text string, resource, attributes [][2]string) []byte {
	res := attrsSize(resource)
	rec := 9 + 1 + protowire.SizeVarint(severity) + size(len(level)) + size(size(len(text))) + attrsSize(attributes)
	dst = header(dst, 1, size(res)+size(size(rec))) // ResourceLogs
	dst = header(dst, 1, res)
	dst = appendAttrs(dst, 1, resource)
	dst = header(dst, 2, size(rec)) // ScopeLogs
	dst = header(dst, 2, rec)
	dst = protowire.AppendFixed64(protowire.AppendTag(dst, 1, protowire.Fixed64Type), at)
	dst = protowire.AppendVarint(protowire.AppendTag(dst, 2, protowire.VarintType), severity)
	dst = field(dst, 3, level)
	dst = header(dst, 5, size(len(text)))
	dst = field(dst, 1, text)
	return appendAttrs(dst, 6, attributes)
}

// Rejected returns the count in partial_success. Malformed responses cannot
// acknowledge a batch. Skip unknown fields, including the provider's text.
func Rejected(b []byte) (uint64, bool) {
	var rejected uint64
	for len(b) > 0 {
		n, t, k := protowire.ConsumeTag(b)
		if k < 0 {
			return 0, false
		}
		b = b[k:]
		size := protowire.ConsumeFieldValue(n, t, b)
		if size < 0 {
			return 0, false
		}
		if n == 1 {
			if t != protowire.BytesType {
				return 0, false
			}
			sub, _ := protowire.ConsumeBytes(b)
			for len(sub) > 0 {
				f, wire, j := protowire.ConsumeTag(sub)
				if j < 0 {
					return 0, false
				}
				sub = sub[j:]
				m := protowire.ConsumeFieldValue(f, wire, sub)
				if m < 0 {
					return 0, false
				}
				if f == 1 {
					if wire != protowire.VarintType {
						return 0, false
					}
					rejected, _ = protowire.ConsumeVarint(sub)
				}
				sub = sub[m:]
			}
		}
		b = b[size:]
	}
	return rejected, true
}
