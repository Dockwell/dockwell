// SPDX-License-Identifier: AGPL-3.0-only

// Package webhook signs what Dockwell posts to a URL a person gave it: an
// alert channel's webhook (ADR 0044) and a JSON lines drain (ADR 0141), the
// same way, as docs/webhooks.md says.
package webhook

import (
	"crypto/sha256"
	"encoding/hex"
	"hash"
	"strconv"
	"time"
)

// Header is the header the signature goes in.
const Header = "Dockwell-Signature"

// Signature is what signs a body: when it was sent, and the HMAC-SHA256, under
// the secret, of that time, a dot, and the body, as "t=<unix>,v1=<hex>".
//
// It's HMAC as crypto/hmac computes it, written out so the secret is read in
// place: crypto/hmac copies its key, which a drain's reservation would have
// to cover at the secret's length.
func Signature(secret string, at time.Time, body []byte) string {
	t := strconv.FormatInt(at.Unix(), 10)
	var key [sha256.BlockSize]byte
	if len(secret) > sha256.BlockSize {
		h := sha256.New()
		writeString(h, secret)
		h.Sum(key[:0])
	} else {
		copy(key[:], secret)
	}
	var pad [sha256.BlockSize]byte
	for i := range key {
		pad[i] = key[i] ^ 0x36
	}
	inner := sha256.New()
	inner.Write(pad[:])
	writeString(inner, t)
	inner.Write([]byte{'.'})
	inner.Write(body)
	var sum [sha256.Size]byte
	inner.Sum(sum[:0])
	for i := range key {
		pad[i] = key[i] ^ 0x5c
	}
	outer := sha256.New()
	outer.Write(pad[:])
	outer.Write(sum[:])
	outer.Sum(sum[:0])
	return "t=" + t + ",v1=" + hex.EncodeToString(sum[:])
}

// writeString hashes s through a small buffer, never a copy of it whole.
func writeString(h hash.Hash, s string) {
	var buf [sha256.BlockSize]byte
	for s != "" {
		n := copy(buf[:], s)
		h.Write(buf[:n])
		s = s[n:]
	}
}
