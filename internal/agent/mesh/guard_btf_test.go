// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"testing"
)

type btfTestByteOrder interface {
	binary.ByteOrder
	binary.AppendByteOrder
}

func guardBTFFixture(order btfTestByteOrder, unrelated int) []byte {
	var types, names []byte
	names = append(names, 0)
	str := func(s string) uint32 {
		if s == "" {
			return 0
		}
		off := uint32(len(names))
		names = append(names, s...)
		names = append(names, 0)
		return off
	}
	record := func(a, b, c uint32) {
		types = order.AppendUint32(types, a)
		types = order.AppendUint32(types, b)
		types = order.AppendUint32(types, c)
	}
	unrelatedName := str("unrelated")
	for range unrelated {
		record(unrelatedName, 4<<24, 0)
	}
	record(str("bpf_nf_ctx"), 4<<24|2, 16)
	record(str("state"), 0, 0)
	record(str("skb"), 0, 64)
	record(str("nf_hook_state"), 4<<24|2, 48)
	record(str("in"), 0, 192)
	record(str("out"), 0, 256)
	record(str("net_device"), 4<<24|2, 64)
	record(str("name"), 0, 128)
	record(str("ifalias"), 0, 384)
	record(str("sk_buff"), 4<<24|1, 96)
	record(0, uint32(unrelated+6), 512)
	record(str("dev_ifalias"), 4<<24|1, 24)
	record(str("ifalias"), 0, 128)
	record(0, 5<<24|1|1<<31, 16)
	record(str("mark"), 0, 64)
	hdr := order.AppendUint16(nil, 0xeb9f)
	hdr = append(hdr, 1, 0)
	for _, word := range []uint32{24, 0, uint32(len(types)), uint32(len(types)), uint32(len(names))} {
		hdr = order.AppendUint32(hdr, word)
	}
	return append(append(hdr, types...), names...)
}

func TestMeshBTFLayout(t *testing.T) {
	want := guardLayout{state: 0, skb: 8, in: 24, out: 32, name: 16, mark: 72, alias: 48, aliasName: 16}
	for _, order := range []btfTestByteOrder{binary.LittleEndian, binary.BigEndian} {
		t.Run(order.String(), func(t *testing.T) {
			data := guardBTFFixture(order, 519)
			got, err := readGuardLayout(bytes.NewReader(data))
			if err != nil || got != want {
				t.Fatalf("layout = %+v, %v, want %+v", got, err, want)
			}
			if _, err := readGuardLayout(bytes.NewReader(data[:25])); err == nil {
				t.Fatal("a truncated BTF section was accepted")
			}
		})
	}
}

func TestMeshBTFLayoutAllocationBudget(t *testing.T) {
	data := guardBTFFixture(binary.LittleEndian, 250000)
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			if _, err := readGuardLayout(bytes.NewReader(data)); err != nil {
				b.Fatal(err)
			}
		}
	})
	if result.AllocedBytesPerOp() > 2_000_000 {
		t.Fatalf("BTF layout allocated %d bytes per scan; limit is 2 MB", result.AllocedBytesPerOp())
	}
	t.Logf("BTF layout allocated %d bytes per scan", result.AllocedBytesPerOp())
}

func TestMeshBTFRunsOnHost(t *testing.T) {
	if _, err := os.Stat(guardBTFPath); errors.Is(err, os.ErrNotExist) {
		t.Skip("the kernel has no vmlinux BTF file")
	}
	layout, err := kernelGuardLayout()
	if err != nil {
		t.Skipf("kernel lacks the mesh netfilter layout: %v", err)
	}
	if layout.in == layout.out || layout.state == layout.skb || layout.name == layout.alias {
		t.Fatalf("implausible BTF layout: %+v", layout)
	}
	t.Logf("kernel BTF layout: %+v", layout)
}
