// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"sync"
)

const (
	guardBTFPath  = "/sys/kernel/btf/vmlinux"
	btfStride     = 256
	btfRecordSize = 12
)

var errNoNetfilterBTF = errors.New("kernel BTF has no BPF netfilter context")

type guardLayout struct {
	state, skb, in, out, name, mark, alias, aliasName int16
}

// layoutCache keeps the kernel's answer: a layout, or BTF that is missing or
// doesn't describe what the guard needs. The kernel can't change under a
// running agent. A read that failed for a moment is asked again.
var layoutCache struct {
	sync.Mutex
	done   bool
	layout guardLayout
	err    error
}

func kernelGuardLayout() (guardLayout, error) {
	layoutCache.Lock()
	defer layoutCache.Unlock()
	if layoutCache.done {
		return layoutCache.layout, layoutCache.err
	}
	layout, err := readKernelGuardLayout()
	if err == nil || btfErrorStable(err) {
		layoutCache.done, layoutCache.layout, layoutCache.err = true, layout, err
	}
	return layout, err
}

func readKernelGuardLayout() (guardLayout, error) {
	file, err := os.Open(guardBTFPath)
	if err != nil {
		return guardLayout{}, err
	}
	defer file.Close()
	return readGuardLayout(file)
}

// btfErrorStable says a BTF failure is the kernel's answer rather than a read
// that failed for a moment: no BTF file, or BTF that doesn't describe the
// guard's context. Opening or reading the file can fail for a moment, and
// those failures come as *fs.PathError.
func btfErrorStable(err error) bool {
	_, transient := errors.AsType[*fs.PathError](err)
	return !transient || errors.Is(err, fs.ErrNotExist)
}

type guardBTF struct {
	types, strings *io.SectionReader
	order          binary.ByteOrder
	checkpoints    []int64
	record         [btfRecordSize]byte
	text           [32]byte
}

type btfRecord struct {
	name, info, ref uint32
}

func (r btfRecord) kind() uint32  { return (r.info >> 24) & 31 }
func (r btfRecord) count() uint32 { return r.info & 0xffff }

// payloadSize follows the BTF kind record sizes in linux/btf.h.
func (r btfRecord) payloadSize() (int64, error) {
	switch r.kind() {
	case 0, 2, 7, 8, 9, 10, 11, 12, 16, 18: // simple types and wrappers
		return 0, nil
	case 1, 14, 17: // int, var, decl tag
		return 4, nil
	case 3: // array
		return 12, nil
	case 6, 13: // enum, func proto
		return 8 * int64(r.count()), nil
	case 4, 5, 15, 19: // struct, union, datasec, enum64
		return 12 * int64(r.count()), nil
	default:
		return 0, fmt.Errorf("unknown BTF type kind %d", r.kind())
	}
}

func readGuardLayout(vmlinux io.ReaderAt) (guardLayout, error) {
	var header [24]byte
	if _, err := vmlinux.ReadAt(header[:], 0); err != nil {
		return guardLayout{}, err
	}
	var order binary.ByteOrder = binary.LittleEndian
	if order.Uint16(header[:2]) != 0xeb9f {
		order = binary.BigEndian
	}
	if order.Uint16(header[:2]) != 0xeb9f || header[2] != 1 || order.Uint32(header[4:8]) < uint32(len(header)) {
		return guardLayout{}, errors.New("vmlinux has an invalid BTF header")
	}
	base := int64(order.Uint32(header[4:8]))
	btf := guardBTF{
		order:   order,
		types:   io.NewSectionReader(vmlinux, base+int64(order.Uint32(header[8:12])), int64(order.Uint32(header[12:16]))),
		strings: io.NewSectionReader(vmlinux, base+int64(order.Uint32(header[16:20])), int64(order.Uint32(header[20:24]))),
	}
	var layout guardLayout
	type field struct {
		name   string
		offset *int16
	}
	structs := [...]struct {
		name   string
		pos    int64
		fields []field
	}{
		{"bpf_nf_ctx", -1, []field{{"state", &layout.state}, {"skb", &layout.skb}}},
		{"nf_hook_state", -1, []field{{"in", &layout.in}, {"out", &layout.out}}},
		{"net_device", -1, []field{{"name", &layout.name}, {"ifalias", &layout.alias}}},
		{"sk_buff", -1, []field{{"mark", &layout.mark}}},
		{"dev_ifalias", -1, []field{{"ifalias", &layout.aliasName}}},
	}
	// Keep a sparse index so anonymous members can refer to types anywhere in
	// the section. The scan retains one record and no decoded type objects.
	reader := bufio.NewReaderSize(btf.types, 32*1024)
	for pos, index := int64(0), 0; pos < btf.types.Size(); index++ {
		if index%btfStride == 0 {
			btf.checkpoints = append(btf.checkpoints, pos)
		}
		if _, err := io.ReadFull(reader, btf.record[:]); err != nil {
			return guardLayout{}, err
		}
		rec := btf.decodeRecord()
		size, err := rec.payloadSize()
		if err != nil {
			return guardLayout{}, err
		}
		if rec.kind() == 4 && rec.name != 0 {
			name := btf.readName(rec.name)
			for i := range structs {
				if structs[i].pos < 0 && string(name) == structs[i].name {
					structs[i].pos = pos
					break
				}
			}
		}
		// The largest payload is 12*65535 bytes.
		if _, err := reader.Discard(int(size)); err != nil {
			return guardLayout{}, err
		}
		pos += btfRecordSize + size
	}
	for _, s := range structs {
		if s.pos < 0 {
			if s.name == "bpf_nf_ctx" {
				return guardLayout{}, errNoNetfilterBTF
			}
			return guardLayout{}, fmt.Errorf("kernel BTF has no %s struct", s.name)
		}
		for _, f := range s.fields {
			bits, ok, err := btf.member(s.pos, f.name, 0)
			if err != nil {
				return guardLayout{}, err
			}
			offset := bits / 8
			if !ok || bits%8 != 0 || offset > math.MaxInt16-32 {
				return guardLayout{}, fmt.Errorf("kernel BTF has no usable offset for %s.%s", s.name, f.name)
			}
			*f.offset = int16(offset)
		}
	}
	return layout, nil
}

func (b *guardBTF) decodeRecord() btfRecord {
	return btfRecord{b.order.Uint32(b.record[:4]), b.order.Uint32(b.record[4:8]), b.order.Uint32(b.record[8:12])}
}

func (b *guardBTF) readName(off uint32) []byte {
	n, _ := b.strings.ReadAt(b.text[:], int64(off))
	end := bytes.IndexByte(b.text[:n], 0)
	if end < 0 {
		return nil
	}
	return b.text[:end]
}

func (b *guardBTF) readRecord(pos int64) (btfRecord, error) {
	if _, err := b.types.ReadAt(b.record[:], pos); err != nil {
		return btfRecord{}, err
	}
	return b.decodeRecord(), nil
}

func (b *guardBTF) typePosition(id uint32) (int64, error) {
	if id == 0 || uint64((id-1)/btfStride) >= uint64(len(b.checkpoints)) {
		return 0, fmt.Errorf("invalid BTF type ID %d", id)
	}
	pos := b.checkpoints[(id-1)/btfStride]
	for range (id - 1) % btfStride {
		rec, err := b.readRecord(pos)
		if err != nil {
			return 0, err
		}
		size, err := rec.payloadSize()
		if err != nil {
			return 0, err
		}
		pos += btfRecordSize + size
	}
	return pos, nil
}

func (b *guardBTF) member(pos int64, name string, depth int) (uint64, bool, error) {
	if depth == 32 {
		return 0, false, errors.New("kernel BTF members are nested too deeply")
	}
	rec, err := b.readRecord(pos)
	if err != nil {
		return 0, false, err
	}
	switch rec.kind() {
	case 8, 9, 10, 11, 18: // wrappers around anonymous types
		child, err := b.typePosition(rec.ref)
		if err != nil {
			return 0, false, err
		}
		return b.member(child, name, depth+1)
	case 4, 5: // struct or union
	default:
		return 0, false, nil
	}
	for i := range int64(rec.count()) {
		// A member and a type record each contain three u32 fields.
		f, err := b.readRecord(pos + btfRecordSize*(i+1))
		if err != nil {
			return 0, false, err
		}
		bits := uint64(f.ref)
		if rec.info>>31 != 0 {
			if bits>>24 != 0 {
				continue
			}
			bits &= 0xffffff
		}
		if f.name == 0 {
			child, err := b.typePosition(f.info)
			if err != nil {
				return 0, false, err
			}
			if nested, ok, err := b.member(child, name, depth+1); err != nil || ok {
				return bits + nested, ok, err
			}
		} else if string(b.readName(f.name)) == name {
			return bits, true, nil
		}
	}
	return 0, false, nil
}
