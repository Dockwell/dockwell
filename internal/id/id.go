// SPDX-License-Identifier: AGPL-3.0-only

// Package id makes the identifiers Dockwell gives its objects: a short type
// prefix and a ULID, such as "srv_01JD6Z3R8M9QF2K7T4XW5BNC0V".
//
// The prefix says what an ID names wherever it appears (logs, URLs, the CLI);
// the ULID sorts by creation time, which keeps database indexes compact.
package id

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
)

// Prefixes for each kind of object.
const (
	Server    = "srv"
	JoinToken = "jtk"
	Event     = "evt"
	User      = "usr"
	Session   = "ses"
	Resource  = "res"
	Change    = "chg"
	Passkey   = "pky"
	Link      = "lnk"
	Token     = "tok"
	// ProviderLink is an account at a sign-in provider linked to a person (ADR 0095).
	ProviderLink = "plk"

	ComposeTemplate = "cpt"

	Organization       = "org"
	Project            = "prj"
	Environment        = "env"
	Service            = "svc"
	Variable           = "var"
	Secret             = "sec"
	Route              = "rte"
	Backup             = "bkp"
	Build              = "bld"
	BuildPublication   = "pub"
	Drill              = "drl"
	TaskRun            = "run"
	AlertRule          = "alr"
	AlertChannel       = "ach"
	AlertCheck         = "chk"
	Alert              = "alt"
	Terminal           = "trm"
	TerminalCommand    = "tcm"
	Invite             = "inv"
	GitHook            = "ghk"
	CIStatus           = "cis"
	Preview            = "prv"
	PreviewAuth        = "pva"
	PreviewReconcile   = "pvr"
	PreviewSharedValue = "psv"

	// Keys that seal what may be secret at rest (ADR 0022).
	KeyEncryptionKey = "kek"
	DataKey          = "dek"
)

// CrockfordAlphabet is Crockford's base32 alphabet: no I, L, O or U, so IDs
// and codes survive being read aloud or copied by hand.
const CrockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

const ulidLen = 26

// New returns a new ID with the given prefix, using the current time.
// IDs made by one process are strictly increasing, even within a
// millisecond, so they sort in the order they were made.
func New(prefix string) string {
	return gen.next(prefix, time.Now())
}

// At is an ID for something that happened at t, named by seed: the same t and seed
// make the same ID, as for an entry a server sends again, so it's kept once.
func At(prefix string, t time.Time, seed string) string {
	ms := uint64(max(t.UnixMilli(), 0))
	sum := sha256.Sum256([]byte(seed))
	var b [16]byte
	// The 48-bit timestamp is split across 2 and 4 bytes; truncation is the point.
	binary.BigEndian.PutUint16(b[0:2], uint16(ms>>32)) //nolint:gosec // see above
	binary.BigEndian.PutUint32(b[2:6], uint32(ms))     //nolint:gosec // see above
	copy(b[6:], sum[:10])
	return prefix + "_" + encode(b)
}

// generator makes monotonic ULIDs: within one millisecond it increments the
// previous random part instead of drawing a new one.
type generator struct {
	mu   sync.Mutex
	ms   uint64
	last [10]byte
}

var gen generator

func (g *generator) next(prefix string, t time.Time) string {
	ms := uint64(t.UnixMilli())
	g.mu.Lock()
	if ms > g.ms {
		g.ms = ms
		// crypto/rand.Read never fails on supported platforms (Go 1.24+).
		_, _ = rand.Read(g.last[:])
	} else {
		ms = g.ms // never step backwards, even if the clock does
		increment(&g.last)
	}
	var b [16]byte
	// The 48-bit timestamp is split across 2 and 4 bytes; truncation is the point.
	binary.BigEndian.PutUint16(b[0:2], uint16(ms>>32)) //nolint:gosec // see above
	binary.BigEndian.PutUint32(b[2:6], uint32(ms))     //nolint:gosec // see above
	copy(b[6:], g.last[:])
	g.mu.Unlock()
	return prefix + "_" + encode(b)
}

// increment adds one to an 80-bit big-endian number, wrapping on overflow
// (2^80 IDs in one millisecond won't happen).
func increment(b *[10]byte) {
	for i := len(b) - 1; i >= 0; i-- {
		b[i]++
		if b[i] != 0 {
			return
		}
	}
}

// encode writes 128 bits as 26 base32 characters, most significant first.
func encode(b [16]byte) string { return Crockford(b[:]) }

// Crockford writes b, read as one big-endian number, in Crockford's base32,
// most significant digit first, with as many digits as its bits need: 26
// for a ULID's 16 bytes, of which the first carries 3 bits, or 16 for 10
// bytes.
func Crockford(b []byte) string {
	out := make([]byte, (len(b)*8+4)/5)
	var buf, bits uint
	next := len(b) - 1
	for i := len(out) - 1; i >= 0; i-- {
		for bits < 5 && next >= 0 {
			buf |= uint(b[next]) << bits
			bits += 8
			next--
		}
		out[i] = CrockfordAlphabet[buf&31]
		buf >>= 5
		bits -= min(bits, 5)
	}
	return string(out)
}

// ErrMalformed reports an ID that isn't prefix_ULID.
var ErrMalformed = errors.New("malformed ID")

// Parse checks that s is an ID with the given prefix and returns the time
// it was created.
func Parse(prefix, s string) (time.Time, error) {
	p, ulid, ok := strings.Cut(s, "_")
	if !ok || p != prefix || len(ulid) != ulidLen {
		return time.Time{}, fmt.Errorf("%w: %q is not a %s_ ID", ErrMalformed, s, prefix)
	}
	// The first character carries only 3 bits of the 130 encoded, so it
	// can't exceed 7.
	if strings.IndexByte(CrockfordAlphabet[:8], ulid[0]) < 0 {
		return time.Time{}, fmt.Errorf("%w: %q is out of range", ErrMalformed, s)
	}
	var ms uint64
	for i := range 10 {
		v := strings.IndexByte(CrockfordAlphabet, ulid[i])
		if v < 0 {
			return time.Time{}, fmt.Errorf("%w: %q has a character outside base32", ErrMalformed, s)
		}
		ms = ms<<5 | uint64(v)
	}
	for i := 10; i < ulidLen; i++ {
		if strings.IndexByte(CrockfordAlphabet, ulid[i]) < 0 {
			return time.Time{}, fmt.Errorf("%w: %q has a character outside base32", ErrMalformed, s)
		}
	}
	return time.UnixMilli(int64(ms)).UTC(), nil
}
