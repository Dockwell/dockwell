// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"encoding/binary"
	"errors"
	"strings"
	"testing"

	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

func TestMeshGuardHookMetadata(t *testing.T) {
	for _, tc := range []struct {
		name          string
		kind, program uint32
		symbol        string
	}{
		{"program ID", nfHookTypeBPF, 42, "nf_hook_run_bpf"},
		{"older callback", 0, 0, "nf_hook_run_bpf"},
		{"nftables chain", 1, 0, "nft_do_chain"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			enc := netlink.NewAttributeEncoder()
			enc.ByteOrder = binary.BigEndian
			enc.Uint32(nfHookNumber, nfOutput)
			enc.Int32(nfHookPriority, bpfEarlyOutput)
			enc.String(nfHookFunction, tc.symbol)
			if tc.kind != 0 {
				enc.Nested(nfHookChainInfo, func(info *netlink.AttributeEncoder) error {
					info.Nested(nfHookInfoDesc, func(desc *netlink.AttributeEncoder) error {
						if tc.kind == nfHookTypeBPF {
							desc.Uint32(nfHookBPFID, tc.program)
						} else {
							desc.String(nfHookBPFID, "test-table")
						}
						return nil
					})
					info.Uint32(nfHookInfoType, tc.kind)
					return nil
				})
			}
			attrs, err := enc.Encode()
			if err != nil {
				t.Fatal(err)
			}
			got, err := readGuardHook(append([]byte{nfIPv4, 0, 0, 0}, attrs...))
			if err != nil || got.priority != bpfEarlyOutput || got.number != nfOutput || uint32(got.program) != tc.program ||
				got.bpfFunction != (tc.symbol == "nf_hook_run_bpf") {
				t.Fatalf("hook metadata = %+v, %v", got, err)
			}
		})
	}
}

func TestMeshGuardFailureReasons(t *testing.T) {
	for _, tc := range []struct {
		err error
		fix string
	}{
		{guardProblem(guardBTFUnavailable, unix.ENOENT), "vmlinux BTF"},
		{guardLoadError(unix.EINVAL), "Boot Linux 6.4"},
		{guardLoadError(unix.EACCES), "Allow BPF program loads"},
		{guardAttachError(unix.EPERM), "check SELinux audit logs"},
		{guardPinError(unix.EPERM), "Allow writes"},
		{guardPinError(unix.ENOENT), "Keep /sys/fs/bpf mounted"},
		{guardHookReadError(unix.EINVAL), "Load nfnetlink_hook"},
		{guardProblem(guardHookMissing, errors.New("test detach")), "restart the agent"},
	} {
		reason := guardReason(errors.Join(errors.New("another failure"), tc.err))
		if !strings.Contains(reason, tc.fix) || len(reason) > 240 || reason[0] < 'a' || reason[0] > 'z' {
			t.Errorf("reason %q lacks an actionable fix %q or doesn't fit the plan", reason, tc.fix)
		}
	}
}
