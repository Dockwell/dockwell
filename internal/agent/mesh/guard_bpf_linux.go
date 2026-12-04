// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unsafe"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/asm"
	"github.com/cilium/ebpf/link"
	"golang.org/x/sys/unix"

	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	guardBPFFS = "/sys/fs/bpf"
	nfDrop     = 0 // NF_DROP from linux/netfilter.h
	nfAccept   = 1 // NF_ACCEPT
	nfIPv4     = 2 // NFPROTO_IPV4
	nfInput    = 1 // NF_INET_LOCAL_IN
	nfForward  = 2 // NF_INET_FORWARD
	nfOutput   = 3 // NF_INET_LOCAL_OUT
	// BPF requires an unoccupied priority at attach time. Run immediately
	// before the corresponding legacy raw and mangle hooks.
	bpfEarlyOutput     = -301
	bpfApprovedTraffic = -151
)

type guardHook struct {
	name     string
	hook     uint32
	priority int32
	mark     int32
}

var guardHooks = [...]guardHook{
	{"early_output", nfOutput, bpfEarlyOutput, nftables.MeshIngressMark},
	{"input", nfInput, bpfApprovedTraffic, nftables.MeshIngressMark},
	{"output", nfOutput, bpfApprovedTraffic, nftables.MeshIngressMark},
	{"forward", nfForward, bpfApprovedTraffic, nftables.MeshForwardMark},
}

const (
	guardBTFUnavailable    = "the kernel's BTF information is unavailable or incomplete. Boot a kernel with vmlinux BTF or install iptables-legacy"
	guardKernelUnsupported = "the kernel doesn't support BPF netfilter links. Boot Linux 6.4 or newer, or a distribution kernel that backports them, or install iptables-legacy"
	guardBPFMount          = "the agent couldn't mount bpffs at /sys/fs/bpf. Allow the mount or mount bpffs there before starting the agent"
	guardPinUnavailable    = "the mesh guard pins are missing or can't be verified. Keep /sys/fs/bpf mounted and allow the agent to manage its pins"
	guardHookMissing       = "a pinned BPF mesh guard was detached and the agent couldn't attach it again, so this server stays out of the mesh. Stop the software that detaches BPF programs, then restart the agent"
)

type bpfGuard struct {
	dir   string
	links [len(guardHooks)]guardLink
}

type guardLink struct {
	id      link.ID
	program ebpf.ProgramID
}

type bpfProbeVerdict struct {
	err error
}

func (m *Manager) probeGuardBPF() error {
	if m.bpfProbe != nil {
		return m.bpfProbe.err
	}
	err := probeBPFGuard()
	// Kernel support and a verified probe are stable. Mounts, permissions and
	// temporary hook conflicts can be fixed while the agent is running.
	if err == nil {
		m.bpfProbe = &bpfProbeVerdict{}
		return nil
	}
	// A read that failed for a moment isn't the kernel's answer, so it isn't
	// kept: the next probe reads again (#978's re-check, N4).
	switch guardReason(err) {
	case guardKernelUnsupported:
		m.bpfProbe = &bpfProbeVerdict{err}
	case guardBTFUnavailable:
		if btfErrorStable(err) {
			m.bpfProbe = &bpfProbeVerdict{err}
		}
	}
	return err
}

func guardPinDir() (string, error) {
	var ns unix.Stat_t
	if err := unix.Stat("/proc/thread-self/ns/net", &ns); err != nil {
		return "", guardProblem(guardPinUnavailable, err)
	}
	return filepath.Join(guardBPFFS, fmt.Sprintf("dockwell_mesh_%d", ns.Ino)), nil
}

func checkGuardBPFFS() error {
	var stat unix.Statfs_t
	if err := unix.Statfs(guardBPFFS, &stat); err != nil {
		return guardProblem(guardBPFMount, err)
	}
	if stat.Type == unix.BPF_FS_MAGIC {
		return nil
	}
	if err := unix.Mount("bpf", guardBPFFS, "bpf", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, "mode=700"); err != nil {
		if check := unix.Statfs(guardBPFFS, &stat); check == nil && stat.Type == unix.BPF_FS_MAGIC {
			return nil // Another process mounted it while we checked.
		}
		return guardProblem(guardBPFMount, err)
	}
	return nil
}

func probeBPFGuard() error {
	programs, err := guardPrograms()
	if err != nil {
		return err
	}
	if err := checkGuardBPFFS(); err != nil {
		return err
	}
	for _, program := range programs {
		p, err := ebpf.NewProgram(program)
		if err != nil {
			return guardLoadError(err)
		}
		_ = p.Close()
	}
	// A fixed namespace-local staging path means even a previous crash's
	// accept-only link can be reclaimed without touching another namespace.
	active, err := guardPinDir()
	if err != nil {
		return err
	}
	sweepOldBPFProbes()
	dir := active + "_probe"
	probe := guardHook{name: "probe", hook: nfInput, priority: -159}
	if err := removeBPFProbe(dir); err != nil {
		return guardPinError(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return guardPinError(err)
	}
	ref, err := probe.pin(dir, guardProgram(asm.Instructions{asm.Mov.Imm(asm.R0, nfAccept), asm.Return()}))
	if err == nil {
		err = verifyGuardHooks([]guardHook{probe}, []ebpf.ProgramID{ref.program})
	}
	if cleanup := removeBPFProbe(dir); cleanup != nil {
		err = errors.Join(err, guardPinError(cleanup))
	}
	return err
}

func removeBPFProbe(dir string) error {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	return errors.Join(removeActiveGuardPin(dir, "probe"), os.Remove(dir))
}

// An earlier version used random staging names. Reap only abandoned probe
// directories, leaving time for a concurrently starting older agent to finish.
func sweepOldBPFProbes() {
	f, err := os.Open(guardBPFFS)
	if err != nil {
		return
	}
	defer f.Close()
	cutoff := time.Now().Add(-time.Minute)
	for {
		rows, err := f.ReadDir(32)
		for _, row := range rows {
			if !row.IsDir() || !strings.HasPrefix(row.Name(), "dockwell_mesh_probe_") {
				continue
			}
			if stat, err := row.Info(); err == nil && stat.ModTime().Before(cutoff) {
				_ = removeBPFProbe(filepath.Join(guardBPFFS, row.Name()))
			}
		}
		if err != nil {
			return
		}
	}
}

func installBPFGuard() (*bpfGuard, error) {
	if err := checkGuardBPFFS(); err != nil {
		return nil, err
	}
	dir, err := guardPinDir()
	if err != nil {
		return nil, err
	}
	programs, err := guardPrograms()
	if err != nil {
		return nil, err
	}
	guard := &bpfGuard{dir: dir}
	for i, hook := range guardHooks {
		guard.links[i], err = hook.check(dir, programs[i])
		if err != nil {
			break
		}
	}
	if err == nil && guard.attached() == nil {
		return guard, nil
	}
	// Disable both data paths before replacing a stale or incomplete guard.
	if err := pauseMesh(); err != nil {
		return nil, err
	}
	if err := removeBPFGuard(dir); err != nil {
		return nil, guardPinError(err)
	}
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, guardPinError(err)
	}
	for i, hook := range guardHooks {
		guard.links[i], err = hook.pin(dir, programs[i])
		if err != nil {
			return nil, errors.Join(err, removeBPFGuard(dir))
		}
	}
	if err := guard.attached(); err != nil {
		return nil, errors.Join(err, removeBPFGuard(dir))
	}
	return guard, nil
}

func (g *bpfGuard) present() error {
	if g == nil {
		return guardProblem(guardPinUnavailable, errors.New("no BPF guard has been installed"))
	}
	for i, hook := range guardHooks {
		ref, err := hook.check(g.dir, nil)
		if err != nil {
			return guardProblem(guardPinUnavailable, err)
		}
		if ref != g.links[i] {
			return guardProblem(guardPinUnavailable, fmt.Errorf("the %s pin changed", hook.name))
		}
	}
	return g.attached()
}

func (g *bpfGuard) attached() error {
	var programs [len(guardHooks)]ebpf.ProgramID
	for i, ref := range g.links {
		programs[i] = ref.program
	}
	return verifyGuardHooks(guardHooks[:], programs[:])
}

func guardPermission(err error) bool {
	return errors.Is(err, unix.EPERM) || errors.Is(err, unix.EACCES)
}

func guardUnsupported(err error) bool {
	return errors.Is(err, ebpf.ErrNotSupported) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS)
}

func guardLoadError(err error) error {
	if v, ok := errors.AsType[*ebpf.VerifierError](err); ok && len(v.Log) != 0 {
		return guardProblem("the kernel verifier rejected the BPF mesh guard. Update the kernel or install iptables-legacy", err)
	}
	switch {
	case guardUnsupported(err):
		return guardProblem(guardKernelUnsupported, err)
	case guardPermission(err):
		return guardProblem("the agent was denied permission to load the BPF mesh guard. Allow BPF program loads for the agent and check SELinux audit logs", err)
	default:
		return guardProblem("the agent couldn't load the BPF mesh guard. Check the agent logs or install iptables-legacy", err)
	}
}

func guardAttachError(err error) error {
	switch {
	case errors.Is(err, unix.EBUSY):
		return guardProblem("another filter occupies a BPF mesh guard hook priority. Move that filter or install iptables-legacy", err)
	case guardUnsupported(err):
		return guardProblem(guardKernelUnsupported, err)
	case guardPermission(err):
		return guardProblem("the agent was denied permission to attach the BPF mesh guard. Allow network administration and check SELinux audit logs", err)
	default:
		return guardProblem("the agent couldn't attach the BPF mesh guard. Check the agent logs or install iptables-legacy", err)
	}
}

func guardPinError(err error) error {
	if guardPermission(err) {
		return guardProblem("the agent was denied permission to pin the BPF mesh guard. Allow writes to its bpffs directory and check SELinux audit logs", err)
	}
	return guardProblem(guardPinUnavailable, err)
}

func guardHookReadError(err error) error {
	if guardPermission(err) {
		return guardProblem("the agent was denied permission to read netfilter hooks. Allow network administration and check SELinux audit logs", err)
	}
	return guardProblem("the agent couldn't read the kernel's netfilter hooks. Load nfnetlink_hook or boot a kernel with netfilter hook dumps", err)
}

func removeBPFGuard(dir string) error {
	if _, err := os.Stat(dir); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	}
	var err error
	for _, hook := range guardHooks {
		err = errors.Join(err, removeActiveGuardPin(dir, hook.name))
	}
	if cleanup := os.Remove(dir); !errors.Is(cleanup, fs.ErrNotExist) {
		err = errors.Join(err, cleanup)
	}
	return err
}

func removeActiveGuardPin(dir, name string) error {
	pinned, err := link.LoadPinnedLink(filepath.Join(dir, name), nil)
	if err == nil {
		info, infoErr := pinned.Info()
		if infoErr == nil && info.Netfilter() != nil {
			err = detachGuardLink(pinned)
		}
		_ = pinned.Close()
		if err != nil && !guardUnsupported(err) {
			return err
		}
	}
	return removeGuardPin(dir, name)
}

func detachGuardLink(pinned link.Link) error {
	handle, ok := pinned.(interface{ FD() int })
	if !ok {
		return errors.New("the pin isn't a netfilter BPF link")
	}
	fd := handle.FD()
	if fd < 0 || uint64(fd) > uint64(^uint32(0)) {
		return errors.New("the mesh guard has an invalid link descriptor")
	}
	attr := uint32(fd)
	// BPF_LINK_DETACH takes a single u32 link descriptor. This makes the
	// priority available before a replacement attaches, even if the old pin
	// has other open descriptors or the kernel defers its final release.
	if _, _, errno := unix.Syscall(unix.SYS_BPF, unix.BPF_LINK_DETACH, uintptr(unsafe.Pointer(&attr)), unsafe.Sizeof(attr)); errno != 0 { //nolint:gosec // The syscall reads the checked u32 link descriptor.
		return errno
	}
	return nil
}

func removeGuardPin(dir, name string) error {
	if err := os.Remove(filepath.Join(dir, name)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

func (h guardHook) pin(dir string, spec *ebpf.ProgramSpec) (guardLink, error) {
	p, err := ebpf.NewProgram(spec)
	if err != nil {
		return guardLink{}, guardLoadError(err)
	}
	defer p.Close()
	opts := link.NetfilterOptions{
		Program: p, ProtocolFamily: nfIPv4, HookNumber: h.hook, Priority: h.priority,
	}
	l, err := link.AttachNetfilter(opts)
	if errors.Is(err, unix.EBUSY) {
		time.Sleep(50 * time.Millisecond)
		l, err = link.AttachNetfilter(opts)
	}
	if err != nil {
		return guardLink{}, guardAttachError(err)
	}
	defer l.Close()
	info, err := l.Info()
	if err != nil {
		return guardLink{}, err
	}
	if err := l.Pin(filepath.Join(dir, h.name)); err != nil {
		return guardLink{}, guardPinError(err)
	}
	return guardLink{info.ID, info.Program}, nil
}

func (h guardHook) check(dir string, spec *ebpf.ProgramSpec) (guardLink, error) {
	l, err := link.LoadPinnedLink(filepath.Join(dir, h.name), nil)
	if err != nil {
		return guardLink{}, err
	}
	defer l.Close()
	info, err := l.Info()
	if err != nil {
		return guardLink{}, err
	}
	nf := info.Netfilter()
	if nf == nil || nf.Pf != nfIPv4 || nf.Hooknum != h.hook || nf.Priority != h.priority || nf.Flags != 0 {
		return guardLink{}, fmt.Errorf("the %s BPF guard is attached to a different hook", h.name)
	}
	if spec != nil {
		p, err := ebpf.NewProgramFromID(info.Program)
		if err != nil {
			return guardLink{}, err
		}
		defer p.Close()
		program, err := p.Info()
		if err != nil {
			return guardLink{}, err
		}
		// Compare kernel tags so this works on kernels using either tag hash.
		expected, err := ebpf.NewProgram(spec)
		if err != nil {
			return guardLink{}, err
		}
		defer expected.Close()
		expectedInfo, err := expected.Info()
		if err != nil {
			return guardLink{}, err
		}
		if program.Tag != expectedInfo.Tag {
			return guardLink{}, fmt.Errorf("the %s BPF guard has different instructions", h.name)
		}
	}
	return guardLink{info.ID, info.Program}, nil
}

func guardProgram(insns asm.Instructions) *ebpf.ProgramSpec {
	return &ebpf.ProgramSpec{
		Name: "dockwell_mesh", Type: ebpf.Netfilter, AttachType: ebpf.AttachNetfilter, License: "GPL", Instructions: insns,
	}
}

func guardPrograms() ([len(guardHooks)]*ebpf.ProgramSpec, error) {
	var programs [len(guardHooks)]*ebpf.ProgramSpec
	layout, err := kernelGuardLayout()
	if errors.Is(err, errNoNetfilterBTF) {
		return programs, guardProblem(guardKernelUnsupported, err)
	}
	if err != nil {
		return programs, guardProblem(guardBTFUnavailable, err)
	}
	for i, hook := range guardHooks {
		programs[i] = guardProgram(hook.instructions(layout))
	}
	return programs, nil
}

// Each hook returns NF_ACCEPT for traffic outside the two mesh interfaces.
// At raw OUTPUT it drops premarked packets. The later hooks invert that test,
// after nft had its chance to approve packets at priority -160.
func (h guardHook) instructions(l guardLayout) asm.Instructions {
	insns := asm.Instructions{asm.LoadMem(asm.R2, asm.R1, l.state, asm.DWord)}
	if h.hook != nfOutput {
		insns = append(insns, l.matchDevice(l.in, "input", "after_input")...)
	}
	if h.hook != nfInput {
		out := l.matchDevice(l.out, "output", "accept")
		if h.hook == nfForward {
			out[0] = out[0].WithSymbol("after_input")
		}
		insns = append(insns, out...)
	} else {
		insns = append(insns, asm.Ja.Label("accept").WithSymbol("after_input"))
	}
	verdict := asm.JEq
	if h.priority == bpfEarlyOutput {
		verdict = asm.JNE
	}
	return append(insns,
		asm.LoadMem(asm.R2, asm.R1, l.skb, asm.DWord).WithSymbol("mesh"),
		asm.LoadMem(asm.R3, asm.R2, l.mark, asm.Word),
		asm.And.Imm32(asm.R3, h.mark),
		verdict.Imm32(asm.R3, h.mark, "accept"),
		asm.Mov.Imm(asm.R0, nfDrop), asm.Return(),
		asm.Mov.Imm(asm.R0, nfAccept).WithSymbol("accept"), asm.Return(),
	)
}

func (l guardLayout) matchDevice(dev int16, label, miss string) asm.Instructions {
	insns := asm.Instructions{asm.LoadMem(asm.R3, asm.R2, dev, asm.DWord), asm.JEq.Imm(asm.R3, 0, miss)}
	for i, device := range [...]struct{ name, alias string }{
		{fleet.Interface, fleet.InterfaceAlias}, {fleet.TransitInterface, fleet.TransitAlias},
	} {
		next := miss
		if i == 0 {
			next = label + "_relay"
		}
		// Include the terminator and ignore bytes past it in the kernel buffer.
		offset := l.name
		for chunk := range slices.Chunk(append([]byte(device.name), 0), 4) {
			load := asm.LoadMem(asm.R4, asm.R3, offset, asm.Word)
			if i == 1 && offset == l.name {
				load = load.WithSymbol(label + "_relay")
			}
			insns = append(insns, load)
			offset += 4
			var bytes, mask [4]byte
			copy(bytes[:], chunk)
			for k := range chunk {
				mask[k] = 255
			}
			if len(chunk) < 4 {
				insns = append(insns, asm.And.Imm32(asm.R4, guardWord(mask)))
			}
			insns = append(insns, asm.JNE.Imm32(asm.R4, guardWord(bytes), next))
		}
		// Leave foreign links alone even if they use one of the reserved names.
		// The alias is variable length. Stop at the first mismatch or NUL.
		insns = append(insns, asm.LoadMem(asm.R5, asm.R3, l.alias, asm.DWord), asm.JEq.Imm(asm.R5, 0, miss))
		for j, c := range append([]byte(device.alias), 0) {
			insns = append(insns,
				asm.LoadMem(asm.R4, asm.R5, l.aliasName+int16(j), asm.Byte),
				asm.JNE.Imm32(asm.R4, int32(c), miss),
			)
		}
		insns = append(insns, asm.Ja.Label("mesh"))
	}
	return insns
}

func guardWord(word [4]byte) int32 {
	return int32(binary.NativeEndian.Uint32(word[:])) //nolint:gosec // The eBPF assembler takes a signed immediate and retains all 32 bits.
}
