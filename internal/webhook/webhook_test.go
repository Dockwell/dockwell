// SPDX-License-Identifier: AGPL-3.0-only

package webhook

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"math"
	"strconv"
	"strings"
	"testing"
	"time"
)

// check is docs/webhooks.md's check of a request, as a receiver writes it:
// t and v1 from the header, t within 5 minutes, and the HMAC-SHA256 of t, a
// dot and the body under the secret, compared in constant time.
func check(header string, body []byte, secret string, now time.Time) bool {
	var t, v1 string
	for _, part := range strings.Split(header, ",") {
		k, v, _ := strings.Cut(part, "=")
		switch k {
		case "t":
			t = v
		case "v1":
			v1 = v
		}
	}
	sent, err := strconv.ParseInt(t, 10, 64)
	if err != nil || math.Abs(now.Sub(time.Unix(sent, 0)).Minutes()) > 5 {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(t + "."))
	mac.Write(body)
	want, err := hex.DecodeString(v1)
	return err == nil && hmac.Equal(mac.Sum(nil), want)
}

func TestSignatureAsTheDocsCheckIt(t *testing.T) {
	at := time.Unix(1794139230, 0)
	body := []byte(`{"version":1,"status":"firing"}`)
	for _, secret := range []string{"s", "s3cret", strings.Repeat("k", 64), strings.Repeat("k", 65), strings.Repeat("k", 8<<10)} {
		sig := Signature(secret, at, body)
		if !strings.HasPrefix(sig, "t=1794139230,v1=") || !check(sig, body, secret, at) {
			t.Fatalf("%d-byte secret: %s", len(secret), sig)
		}
		if check(sig, append([]byte{' '}, body...), secret, at) || check(sig, body, secret+"x", at) || check(sig, body, secret, at.Add(6*time.Minute)) {
			t.Fatal("a changed body, secret or time passed")
		}
	}
}

// L2: signing takes no copy of the secret, so what it allocates stays within
// the 1 KiB a JSON lines drain reserves for it, however long the secret.
func TestSignatureStaysWithinItsCharge(t *testing.T) {
	secret := strings.Repeat("k", 8<<10)
	body := []byte("{}")
	res := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			Signature(secret, time.Unix(1794139230, 0), body)
		}
	})
	if n := res.AllocedBytesPerOp(); n > 1<<10 {
		t.Fatalf("%d bytes a signature", n)
	}
}
