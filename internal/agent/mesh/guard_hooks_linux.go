// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cilium/ebpf"
	"github.com/mdlayher/netlink"
	"golang.org/x/sys/unix"
)

const (
	nfHookGet       = 12 << 8 // NFNL_SUBSYS_HOOK, NFNL_MSG_HOOK_GET
	nfHookNumber    = 1
	nfHookPriority  = 2
	nfHookFunction  = 4
	nfHookChainInfo = 6
	nfHookInfoDesc  = 1
	nfHookInfoType  = 2
	nfHookTypeBPF   = 2
	nfHookBPFID     = 1
)

type observedGuardHook struct {
	number      uint32
	priority    int32
	program     ebpf.ProgramID
	bpfFunction bool
}

func readGuardHook(data []byte) (observedGuardHook, error) {
	var hook observedGuardHook
	if len(data) < 4 || data[0] != nfIPv4 {
		return hook, errors.New("unexpected netfilter hook family")
	}
	ad, err := netlink.NewAttributeDecoder(data[4:])
	if err != nil {
		return hook, err
	}
	ad.ByteOrder = binary.BigEndian
	for ad.Next() {
		switch ad.Type() {
		case nfHookNumber:
			hook.number = ad.Uint32()
		case nfHookPriority:
			hook.priority = ad.Int32()
		case nfHookFunction:
			name, _, _ := strings.Cut(ad.String(), ".")
			hook.bpfFunction = name == "nf_hook_run_bpf"
		case nfHookChainInfo:
			ad.Nested(func(info *netlink.AttributeDecoder) error {
				var kind uint32
				var descriptor []byte
				for info.Next() {
					switch info.Type() {
					case nfHookInfoType:
						kind = info.Uint32()
					case nfHookInfoDesc:
						descriptor = info.Bytes()
					}
				}
				if kind != nfHookTypeBPF || info.Err() != nil {
					return info.Err()
				}
				desc, err := netlink.NewAttributeDecoder(descriptor)
				if err != nil {
					return err
				}
				desc.ByteOrder = binary.BigEndian
				for desc.Next() {
					if desc.Type() == nfHookBPFID {
						hook.program = ebpf.ProgramID(desc.Uint32())
					}
				}
				return desc.Err()
			})
		}
	}
	return hook, ad.Err()
}

func verifyGuardHooks(expected []guardHook, programs []ebpf.ProgramID) error {
	conn, err := netlink.Dial(unix.NETLINK_NETFILTER, nil)
	if err != nil {
		return guardHookReadError(err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		return guardHookReadError(err)
	}
	var found [len(guardHooks)]bool
	var anonymous [len(guardHooks)]uint8
	for _, number := range []uint32{nfInput, nfOutput, nfForward} {
		queried := false
		for _, h := range expected {
			queried = queried || h.hook == number
		}
		if !queried {
			continue
		}
		attrs := netlink.NewAttributeEncoder()
		attrs.ByteOrder = binary.BigEndian
		attrs.Uint32(nfHookNumber, number)
		data, err := attrs.Encode()
		if err != nil {
			return guardHookReadError(err)
		}
		rows, err := conn.Execute(netlink.Message{
			Header: netlink.Header{Type: nfHookGet, Flags: netlink.Request | netlink.Dump},
			Data:   append([]byte{nfIPv4, 0, 0, 0}, data...),
		})
		if err != nil {
			return guardHookReadError(err)
		}
		for _, row := range rows {
			if row.Header.Flags&netlink.DumpInterrupted != 0 {
				return guardHookReadError(errors.New("the netfilter hooks changed during the read"))
			}
			hook, err := readGuardHook(row.Data)
			if err != nil {
				return guardHookReadError(err)
			}
			for i, want := range expected {
				if hook.number != want.hook || hook.priority != want.priority {
					continue
				}
				if hook.program == programs[i] && hook.program != 0 {
					found[i] = true
				} else if hook.bpfFunction && hook.program == 0 && anonymous[i] < 2 {
					anonymous[i]++
				}
			}
		}
	}
	for i, h := range expected {
		// The AlmaLinux 9 backport lists the BPF callback without the
		// program ID. Its priority must be exclusive to this guard.
		if !found[i] && anonymous[i] > 1 {
			return guardProblem("another BPF filter shares a mesh guard hook priority. Move the other filter or use iptables-legacy", fmt.Errorf("hook %s has multiple BPF callbacks", h.name))
		}
		if !found[i] && anonymous[i] == 0 {
			return guardProblem(guardHookMissing, fmt.Errorf("hook %s is missing program %d at priority %d", h.name, programs[i], h.priority))
		}
	}
	return nil
}
