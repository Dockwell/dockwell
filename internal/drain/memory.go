// SPDX-License-Identifier: AGPL-3.0-only

package drain

import "sync/atomic"

// Memory is the server's byte semaphore. A worker must never wait for
// memory while holding a batch or the shared reader. Refuse the operation
// instead, leaving its durable cursor untouched.
type Memory struct{ used atomic.Int64 }

// Take acquires n bytes before allocating or opening a buffered reader.
func (m *Memory) Take(n int) bool {
	if n <= 0 || n > Budget {
		return false
	}
	for {
		used := m.used.Load()
		if used+int64(n) > Budget {
			return false
		}
		if m.used.CompareAndSwap(used, used+int64(n)) {
			return true
		}
	}
}

// Give returns a reservation when the last user drops the buffer.
func (m *Memory) Give(n int) {
	if n <= 0 || m.used.Add(-int64(n)) < 0 {
		panic("unbalanced drain buffer release")
	}
}

// Used is the sum of outstanding reservations, including library workspaces.
func (m *Memory) Used() int64 { return m.used.Load() }

const (
	// TLSBytes covers the transport's two TLS record buffers, headers
	// and HTTP read and write buffers. A sender opens at most one connection.
	TLSBytes = 64 << 10
	// HuffmanOnly keeps a 32 KiB window and no LZ77 hash tables or history.
	compressorBytes = 384 << 10
	responseBytes   = 16 << 10
)

// NewBatch acquires the raw payload, split offsets, bounded gzip output
// and response body before any are allocated. Probes carry just one line.
func NewBatch(mem *Memory, probe bool) *Batch {
	size, records := MaxPayload, MaxRecords
	if probe {
		size, records = 4096, 1
	}
	n := 2*size + 8*records + responseBytes
	if !mem.Take(n) {
		return nil
	}
	// Reserve both slots now so a stalled peer can never prevent a
	// first send. Quiet placements need no backing pages until then.
	return &Batch{mem: mem, charge: n, size: size, records: records}
}

// Close drops both payloads even if the destination is stalled or refused.
func (b *Batch) Close() {
	mem, n := b.mem, b.charge
	*b = Batch{}
	if mem != nil {
		mem.Give(n)
	}
}
