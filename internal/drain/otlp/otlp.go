// SPDX-License-Identifier: AGPL-3.0-only

// Package otlp implements the logs subset of OTLP/HTTP without registering
// collector descriptors in the agent.
package otlp

import (
	"google.golang.org/protobuf/encoding/protowire"
)

func field(dst []byte, n protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(dst, n, protowire.BytesType), value)
}

func attr(dst []byte, n protowire.Number, key, value string) []byte {
	kv := field(nil, 1, []byte(key))
	return field(dst, n, field(kv, 2, field(nil, 1, []byte(value))))
}

// Append adds one ResourceLogs entry to an ExportLogsServiceRequest.
func Append(dst []byte, at, severity uint64, level, text string, resource, attributes [][2]string) []byte {
	var res []byte
	for _, a := range resource {
		res = attr(res, 1, a[0], a[1])
	}
	rec := protowire.AppendFixed64(protowire.AppendTag(nil, 1, protowire.Fixed64Type), at)
	rec = protowire.AppendVarint(protowire.AppendTag(rec, 2, protowire.VarintType), severity)
	rec = field(rec, 3, []byte(level))
	rec = field(rec, 5, field(nil, 1, []byte(text)))
	for _, a := range attributes {
		rec = attr(rec, 6, a[0], a[1])
	}
	return field(dst, 1, field(field(nil, 1, res), 2, field(nil, 2, rec)))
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
