// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"context"
	"encoding/binary"
	"errors"
	"io/fs"
	"net/netip"
	"path/filepath"
	"syscall"

	"github.com/vishvananda/netlink/nl"
	"golang.org/x/sys/unix"
)

// proxySockets attributes old local connections to Caddy's host sockets even
// when their first packets predated fleet address support.
func (k *Kernel) proxySockets(ctx context.Context, dials map[netip.AddrPort]bool) (map[socketPair]bool, error) {
	if k.ProxyGroup == nil {
		return nil, nil
	}
	group, err := k.ProxyGroup(ctx)
	if err != nil || group == "" {
		return nil, err
	}
	base := groupRoot()
	if groupMatch(base, group) == "" {
		return nil, errors.New("could not verify Caddy's legacy socket cgroup")
	}
	ids := map[uint64]bool{}
	if err := filepath.WalkDir(filepath.Join(base, group), func(_ string, e fs.DirEntry, err error) error {
		if err != nil || !e.IsDir() {
			return err
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			ids[st.Ino] = true
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return socketsInGroups(ids, dials)
}

func liveSocket(state uint8) bool {
	const (
		timeWait = 6
		closed   = 7
		listen   = 10
	)
	return state != timeWait && state != closed && state != listen
}

// inet_diag attaches INET_DIAG_CGROUP_ID to live TCP sockets. Read that
// attribute so attribution needs no access to a different user's /proc/fd.
func socketsInGroups(ids map[uint64]bool, dials map[netip.AddrPort]bool) (map[socketPair]bool, error) {
	const (
		reqSize    = 56 // struct inet_diag_req_v2
		msgSize    = 72 // struct inet_diag_msg
		cgroupAttr = 21 // INET_DIAG_CGROUP_ID in linux/inet_diag.h
	)
	out := map[socketPair]bool{}
	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		req := nl.NewNetlinkRequest(nl.SOCK_DIAG_BY_FAMILY, unix.NLM_F_DUMP)
		body := make([]byte, reqSize)
		body[0], body[1] = family, unix.IPPROTO_TCP
		binary.NativeEndian.PutUint32(body[4:8], 0xfff)
		req.AddRawData(body)
		var invalid error
		err := req.ExecuteIter(unix.NETLINK_INET_DIAG, nl.SOCK_DIAG_BY_FAMILY, func(msg []byte) bool {
			if len(msg) < msgSize {
				invalid = errors.New("the kernel returned an incomplete TCP socket record")
				return false
			}
			if !liveSocket(msg[1]) {
				return true
			}
			n := 4
			if family == unix.AF_INET6 {
				n = 16
			}
			src, _ := netip.AddrFromSlice(msg[8 : 8+n])
			dst, _ := netip.AddrFromSlice(msg[24 : 24+n])
			dial := netip.AddrPortFrom(dst.Unmap(), binary.BigEndian.Uint16(msg[6:8]))
			if !dials[dial] {
				return true
			}
			attrs, err := nl.ParseRouteAttr(msg[msgSize:])
			if err != nil {
				invalid = err
				return false
			}
			for _, attr := range attrs {
				if attr.Attr.Type != cgroupAttr || len(attr.Value) < 8 {
					continue
				}
				if ids[binary.NativeEndian.Uint64(attr.Value)] {
					local := netip.AddrPortFrom(src.Unmap(), binary.BigEndian.Uint16(msg[4:6]))
					out[socketPair{local: dial, peer: local}] = true
				}
				return true
			}
			invalid = errors.New("the kernel could not attribute a legacy TCP socket to its cgroup")
			return false
		})
		if family == unix.AF_INET6 && errors.Is(err, unix.EAFNOSUPPORT) {
			continue
		}
		if err := errors.Join(err, invalid); err != nil {
			return nil, err
		}
	}
	return out, nil
}
