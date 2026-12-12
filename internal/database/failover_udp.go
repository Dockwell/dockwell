// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
)

const (
	leasePacketSize      = 88
	leasePacketVersion   = 1
	leaseKindRequest     = 1
	leaseKindReply       = 2
	leaseFlagGranted     = 1 << 0
	leaseFlagRevoked     = 1 << 1
	leaseFlagStopPending = 1 << 2
)

var leasePacketMagic = [4]byte{'D', 'W', 'F', 'L'}

// leasePacket is the fixed-size authenticated UDP payload exchanged between a
// primary and its failover standby over WireGuard UDP 51827 (ADR 0137).
type leasePacket struct {
	Kind        byte
	Granted     bool
	Revoked     bool
	StopPending bool
	Generation  uint64
	DurationMs  uint64
	DBHash      [16]byte
	Nonce       [16]byte
}

func hashDatabaseID(databaseID string) [16]byte {
	sum := sha256.Sum256([]byte("dockwell-failover-db:" + databaseID))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

func encodeLeasePacket(p leasePacket, key []byte) ([]byte, error) {
	if len(key) != 32 {
		return nil, errors.New("failover lease key must be 32 bytes")
	}
	var buf [leasePacketSize]byte
	copy(buf[0:4], leasePacketMagic[:])
	buf[4] = leasePacketVersion
	buf[5] = p.Kind
	var flags byte
	if p.Granted {
		flags |= leaseFlagGranted
	}
	if p.Revoked {
		flags |= leaseFlagRevoked
	}
	if p.StopPending {
		flags |= leaseFlagStopPending
	}
	buf[6] = flags
	buf[7] = 0
	binary.BigEndian.PutUint64(buf[8:16], p.Generation)
	binary.BigEndian.PutUint64(buf[16:24], p.DurationMs)
	copy(buf[24:40], p.DBHash[:])
	copy(buf[40:56], p.Nonce[:])
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(buf[0:56])
	copy(buf[56:88], mac.Sum(nil))
	return buf[:], nil
}

func decodeLeasePacketHeader(raw []byte) (leasePacket, error) {
	if len(raw) != leasePacketSize {
		return leasePacket{}, errors.New("invalid lease packet length")
	}
	if [4]byte(raw[0:4]) != leasePacketMagic || raw[4] != leasePacketVersion {
		return leasePacket{}, errors.New("invalid lease packet header")
	}
	var p leasePacket
	p.Kind = raw[5]
	if p.Kind != leaseKindRequest && p.Kind != leaseKindReply {
		return leasePacket{}, errors.New("unknown lease packet kind")
	}
	p.Granted = raw[6]&leaseFlagGranted != 0
	p.Revoked = raw[6]&leaseFlagRevoked != 0
	p.StopPending = raw[6]&leaseFlagStopPending != 0
	p.Generation = binary.BigEndian.Uint64(raw[8:16])
	p.DurationMs = binary.BigEndian.Uint64(raw[16:24])
	copy(p.DBHash[:], raw[24:40])
	copy(p.Nonce[:], raw[40:56])
	return p, nil
}

func verifyLeasePacketMAC(raw, key []byte) bool {
	if len(raw) != leasePacketSize || len(key) != 32 {
		return false
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(raw[0:56])
	return hmac.Equal(raw[56:88], mac.Sum(nil))
}
