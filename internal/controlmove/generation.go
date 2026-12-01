// SPDX-License-Identifier: AGPL-3.0-only

// Package controlmove moves the control plane to another machine, and keeps
// the old control server as one of its servers (ADR 0126).
//
// The old control server hands over on its agent listener, as the new machine
// dials it with the move's ticket: it stops taking writes, seals its store and
// key as a control plane bundle (ADR 0073), and sends it, with the bundle's key
// sealed to a key the new machine made for the move alone. Once the new machine
// holds all of it, the old control server stops leading for good, tells its
// agents where the control plane went, and starts again as an agent of the new
// one, with the same server identity, so what runs on it stays placed there.
//
// Only the full build links this package (ADR 0023).
package controlmove

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/seal"
)

// macPurpose names the key a generation's MAC is made under.
const macPurpose = "control generation mac"

// mac is the control plane's MAC over a generation, under a key from the
// install's key, so only a control plane of this install can make one.
func mac(key *seal.Key, install string, number int64, genID string) []byte {
	k := key.Derive(macPurpose)
	defer clear(k)
	h := hmac.New(sha256.New, k)
	h.Write([]byte("dockwell control generation\x00" + install + "\x00"))
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(number))) //nolint:gosec // a generation is positive
	h.Write([]byte("\x00" + genID))
	return h.Sum(nil)
}

// Signed is a generation with the control plane's MAC.
func Signed(key *seal.Key, install string, number int64, genID string) *agentv1.Generation {
	return &agentv1.Generation{Number: number, Id: genID, Mac: mac(key, install, number, genID)}
}

// Valid reports a generation whose MAC this install's key made.
func Valid(key *seal.Key, install string, gen *agentv1.Generation) bool {
	if gen.GetNumber() <= 0 || gen.GetId() == "" {
		return false
	}
	return hmac.Equal(gen.GetMac(), mac(key, install, gen.GetNumber(), gen.GetId()))
}

// Above reports whether a is a generation above b: a higher number, or the
// same number with another ID, which no agent follows both of.
func Above(a, b *agentv1.Generation) bool {
	return a.GetNumber() > b.GetNumber() || a.GetNumber() == b.GetNumber() && a.GetId() != b.GetId()
}

// Next is the number of a generation after current: the time in seconds, or
// one more than current, whichever is higher (ADR 0073).
func Next(now time.Time, current int64) int64 { return max(now.Unix(), current+1) }

// NewGenerationID is a generation's random ID.
func NewGenerationID() string {
	var random [16]byte
	_, _ = rand.Read(random[:])
	return "gen_" + id.Crockford(random[:])
}
