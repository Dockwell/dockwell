// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"encoding/binary"
	"testing"

	"github.com/cilium/ebpf/asm"

	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

type simDev struct {
	name  string
	alias *string
}

type simMem struct {
	regions map[uint64][]byte
}

func (m *simMem) load(addr uint64, size int) uint64 {
	for base, b := range m.regions {
		if addr >= base && addr+uint64(size) <= base+uint64(len(b)) {
			off := addr - base
			switch size {
			case 1:
				return uint64(b[off])
			case 4:
				return uint64(binary.NativeEndian.Uint32(b[off:]))
			case 8:
				return binary.NativeEndian.Uint64(b[off:])
			}
		}
	}
	return 0 // PROBE_MEM semantics: a fault reads zero
}

func simulate(t *testing.T, insns asm.Instructions, l guardLayout, in, out *simDev, mark uint32) int {
	t.Helper()
	mem := &simMem{regions: map[uint64][]byte{}}
	next := uint64(0x10000)
	alloc := func(size int) (uint64, []byte) {
		b := make([]byte, size)
		addr := next
		mem.regions[addr] = b
		next += 0x10000
		return addr, b
	}
	dev := func(d *simDev) uint64 {
		if d == nil {
			return 0
		}
		addr, b := alloc(4096)
		copy(b[l.name:l.name+16], d.name)
		if d.alias != nil {
			aaddr, ab := alloc(int(l.aliasName) + 256)
			copy(ab[l.aliasName:], *d.alias)
			binary.NativeEndian.PutUint64(b[l.alias:], aaddr)
		}
		return addr
	}
	stateAddr, state := alloc(4096)
	binary.NativeEndian.PutUint64(state[l.in:], dev(in))
	binary.NativeEndian.PutUint64(state[l.out:], dev(out))
	skbAddr, skb := alloc(4096)
	binary.NativeEndian.PutUint32(skb[l.mark:], mark)
	ctxAddr, ctx := alloc(64)
	binary.NativeEndian.PutUint64(ctx[l.state:], stateAddr)
	binary.NativeEndian.PutUint64(ctx[l.skb:], skbAddr)

	symbols := map[string]int{}
	for i, ins := range insns {
		if s := ins.Symbol(); s != "" {
			if _, dup := symbols[s]; dup {
				t.Fatalf("duplicate symbol %s", s)
			}
			symbols[s] = i
		}
	}
	var r [11]uint64
	r[1] = ctxAddr
	for pc, steps := 0, 0; steps < 10000; steps++ {
		if pc < 0 || pc >= len(insns) {
			t.Fatalf("program counter %d is outside the program", pc)
		}
		ins := insns[pc]
		op := ins.OpCode
		switch op.Class() {
		case asm.LdXClass:
			r[ins.Dst] = mem.load(r[ins.Src]+uint64(int64(ins.Offset)), op.Size().Sizeof())
			pc++
		case asm.ALUClass, asm.ALU64Class:
			imm := uint64(ins.Constant)
			switch op.ALUOp() {
			case asm.Mov:
				r[ins.Dst] = imm
			case asm.And:
				r[ins.Dst] &= imm
			default:
				t.Fatalf("unhandled ALU op %v", ins)
			}
			if op.Class() == asm.ALUClass {
				r[ins.Dst] = uint64(uint32(r[ins.Dst]))
			}
			pc++
		case asm.JumpClass, asm.Jump32Class:
			jop := op.JumpOp()
			if jop == asm.Exit {
				return int(r[0])
			}
			if jop == asm.Ja {
				target, ok := symbols[ins.Reference()]
				if !ok {
					t.Fatalf("unresolved %q", ins.Reference())
				}
				pc = target
				continue
			}
			a, b := r[ins.Dst], uint64(ins.Constant)
			if op.Class() == asm.Jump32Class {
				a, b = uint64(uint32(a)), uint64(uint32(b))
			}
			var taken bool
			switch jop {
			case asm.JEq:
				taken = a == b
			case asm.JNE:
				taken = a != b
			default:
				t.Fatalf("unhandled jump %v", ins)
			}
			if taken {
				target, ok := symbols[ins.Reference()]
				if !ok {
					t.Fatalf("unresolved %q", ins.Reference())
				}
				pc = target
			} else {
				pc++
			}
		default:
			t.Fatalf("unhandled class %v", ins)
		}
	}
	t.Fatal("no exit")
	return -1
}

func TestMeshBPFProgramVerdicts(t *testing.T) {
	layout := guardLayout{state: 0, skb: 8, in: 24, out: 32, name: 16, mark: 72, alias: 48, aliasName: 16}
	str := func(s string) *string { return &s }
	mesh, relay := str(fleet.InterfaceAlias), str(fleet.TransitAlias)
	devices := []struct {
		name    string
		dev     *simDev
		guarded bool
	}{
		{"none", nil, false},
		{"other", &simDev{"eth0", nil}, false},
		{"primary", &simDev{fleet.Interface, mesh}, true},
		{"relay", &simDev{fleet.TransitInterface, relay}, true},
		{"missing alias", &simDev{fleet.Interface, nil}, false},
		{"foreign alias", &simDev{fleet.Interface, str("foreign")}, false},
		{"wrong alias", &simDev{fleet.Interface, relay}, false},
		{"long alias", &simDev{fleet.Interface, str(fleet.InterfaceAlias + "x")}, false},
		{"short alias", &simDev{fleet.Interface, str(fleet.InterfaceAlias[:len(fleet.InterfaceAlias)-1])}, false},
		{"long name", &simDev{fleet.Interface + "X", mesh}, false},
		{"short name", &simDev{fleet.Interface[:len(fleet.Interface)-1], mesh}, false},
		{"foreign relay", &simDev{fleet.TransitInterface, mesh}, false},
	}
	for _, hook := range guardHooks {
		program := hook.instructions(layout)
		for _, in := range devices {
			for _, out := range devices {
				for _, mark := range []uint32{0, nftables.MeshIngressMark, nftables.MeshForwardMark, nftables.MeshIngressMark | nftables.MeshForwardMark, 0xffff0000, 0xffffffff} {
					block := false
					switch hook.name {
					case "early_output":
						block = out.guarded && mark&nftables.MeshIngressMark != 0
					case "input":
						block = in.guarded && mark&nftables.MeshIngressMark == 0
					case "output":
						block = out.guarded && mark&nftables.MeshIngressMark == 0
					case "forward":
						block = (in.guarded || out.guarded) && mark&nftables.MeshForwardMark == 0
					}
					want := nfAccept
					if block {
						want = nfDrop
					}
					if got := simulate(t, program, layout, in.dev, out.dev, mark); got != want {
						t.Fatalf("%s from %s to %s, mark %#x: verdict %d, want %d", hook.name, in.name, out.name, mark, got, want)
					}
				}
			}
		}
	}
}
