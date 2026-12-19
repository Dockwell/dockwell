// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
)

// Endpoint is where a REST provider's API is: its own, unless a test's
// stand-in (DOCKWELL_TEST_DESEC, DOCKWELL_TEST_DIGITALOCEAN).
type Endpoint struct {
	Base   string
	Client Doer
}

// rest is the HTTP side shared by the deSEC and DigitalOcean clients: one
// request at a time, each bounded by 15 s, through netguard unless a test's.
type rest struct {
	base, display string
	client        Doer
	auth          string
}

func newRest(e Endpoint, fallback, display, auth string) rest {
	r := rest{base: strings.TrimSuffix(cmpOr(e.Base, fallback), "/"), display: display, client: e.Client, auth: auth}
	if r.client == nil {
		r.client = netguard.Client(netguard.Options{MaxBody: 8 << 20, Timeout: 15 * time.Second})
	}
	return r
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// answer is one response, read whole.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// maxRetryAfter bounds how long any 429 holds a scope, whatever it says: a
// provider's day, the longest window it counts in.
const maxRetryAfter = 24 * time.Hour

// retryAfter is how long a 429 asks to wait, between a second and a day:
// Retry-After in seconds, or DigitalOcean's Ratelimit-Reset, the Unix time its
// oldest counted request expires, or a minute. Each is bounded before any
// arithmetic, so no value overflows into a century or a negative wait.
func retryAfter(h http.Header) time.Duration {
	bounded := func(sec int64) time.Duration {
		return time.Duration(min(max(sec, 1), int64(maxRetryAfter/time.Second))) * time.Second
	}
	if n, err := strconv.ParseInt(strings.TrimSpace(h.Get("Retry-After")), 10, 64); err == nil && n >= 0 {
		return bounded(n)
	}
	if reset, err := strconv.ParseInt(strings.TrimSpace(h.Get("Ratelimit-Reset")), 10, 64); err == nil && reset > 0 {
		now := time.Now().Unix()
		if reset > now+int64(maxRetryAfter/time.Second) {
			return maxRetryAfter
		}
		return bounded(reset - now)
	}
	return time.Minute
}

// errBodyCut is an answer whose body was cut off after its headers arrived.
var errBodyCut = errors.New("the answer was cut off")

// do sends one request. A transport error leaves the outcome unknown, and is
// returned as is: never as a refusal, which would read as "didn't land". It
// sends only what the gate counted (gate.go), and hands the status and
// headers to headers as soon as they arrive, before the body is read; an error
// from it is the answer.
func (r rest) do(ctx context.Context, method, url string, body any, headers func(int, http.Header) error) (answer, error) {
	if ctx.Value(gateMark{}) == nil {
		return answer{}, errUngated
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return answer{}, err
		}
		in = bytes.NewReader(b)
	}
	switch {
	case !strings.HasPrefix(url, "http"):
		url = r.base + url
	case !strings.HasPrefix(url, r.base+"/"):
		// A next page the provider names is followed only within its own API,
		// so an answer can't send the token anywhere else.
		return answer{}, fmt.Errorf("%s named a next page outside its API, so Dockwell didn't follow it. Records stay as they were", r.display)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, in)
	if err != nil {
		return answer{}, err
	}
	req.Header.Set("Authorization", r.auth)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := r.client.Do(req)
	if err != nil {
		return answer{}, fmt.Errorf("can't reach %s's API. Records stay as they were until it answers: %w", r.display, err)
	}
	defer res.Body.Close()
	a := answer{status: res.StatusCode, header: res.Header}
	if headers != nil {
		if err := headers(res.StatusCode, res.Header); err != nil {
			return a, err
		}
	}
	if a.body, err = io.ReadAll(io.LimitReader(res.Body, 8<<20)); err != nil {
		return a, fmt.Errorf("%s's answer was cut off: %w: %w", r.display, errBodyCut, err)
	}
	return a, nil
}

// detail is a short reason from an error body, never the request.
func detail(b []byte) string {
	var v struct {
		Detail  string `json:"detail"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(b, &v)
	s := cmpOr(v.Detail, v.Message)
	if s == "" {
		s = strings.TrimSpace(string(b))
	}
	if len(s) > 200 {
		s = s[:200]
	}
	return strings.TrimSuffix(s, ".")
}

// tokenScope is a token's budget scope: a hash, so no token reaches the store.
func tokenScope(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:12])
}

// probeLabel is a fresh name no owner would write, for a connection check.
func probeLabel() string { return "_dockwell-check-" + strings.ToLower(rand.Text()) }

// canonicalAddress writes an A or AAAA value as Identity has it, or "" when
// it isn't one of type typ.
func canonicalAddress(typ, v string) string {
	a, err := netip.ParseAddr(strings.TrimSpace(v))
	if err != nil || typ == "A" && !a.Is4() || typ == "AAAA" && (!a.Is6() || a.Is4In6()) {
		return ""
	}
	return a.String()
}

// changeKey names one RRSet a change touches.
type changeKey struct{ name, typ string }

// checkChanges refuses a change outside the zone or the kind, as RFC 2136's
// Apply does, before anything is read or sent.
func checkChanges(kind string, z Zone, changes []Change) error {
	for idx := range changes {
		ch := changes[idx]
		id, s := ch.Identity, ch.Expect
		if id.Kind != kind || id.ZoneID != z.ID || !dnsprovider.Covers(z.Name, id.Name) || id.Name != s.Name || id.Type != s.Type {
			return id.notOurs()
		}
		switch id.Type {
		case "A", "AAAA":
			if canonicalAddress(id.Type, id.Value) != id.Value {
				return id.notOurs()
			}
		case "TXT":
			// Dockwell writes only values that read the same quoted or not, so
			// an owner's escaped strings are never decoded on their way back.
			if ch.Operation == AddValue && !txtSafe(id.Value) {
				return id.notOurs()
			}
		default:
			return id.notOurs()
		}
		if ch.Operation == AddValue && id.TTL < max(z.MinTTL, 1) || ch.Operation == SetLifetime && ch.TTL < max(z.MinTTL, 1) {
			return fmt.Errorf("%s keeps %s's records for at least %d s, so Dockwell can't write %s with a shorter TTL: %w", dnsprovider.DisplayName(kind), z.Name, z.MinTTL, id.Name, ErrRefused)
		}
	}
	return nil
}

// sameSet says whether live is still the set a change was planned from:
// values, TTL and, where the provider has them, record IDs.
func sameSet(live, expect RRSet) bool {
	if !slices.Equal(live.Values, expect.Values) || len(live.Values) > 0 && live.TTL != expect.TTL {
		return false
	}
	for v, id := range expect.IDs {
		if live.IDs[v] != id {
			return false
		}
	}
	return true
}

// planSets works out each RRSet's values after the changes, from the sets the
// provider holds now, under the leases. It's the compare of the guard: any set
// that isn't as planned stops every change, with nothing sent.
func planSets(changes []Change, live map[changeKey]RRSet) (map[changeKey][]string, map[changeKey]int, error) {
	after := map[changeKey][]string{}
	ttl := map[changeKey]int{}
	for idx := range changes {
		ch := changes[idx]
		id, s := ch.Identity, ch.Expect
		k := changeKey{id.Name, id.Type}
		now := live[k]
		if _, ok := after[k]; !ok {
			if !sameSet(now, s) {
				// Dockwell's value gone, or any field of its identity changed, is
				// not ours; a sibling changed around it is a retry.
				if ch.Operation != AddValue && !now.Holds(id) {
					return nil, nil, id.notOurs()
				}
				return nil, nil, ErrRRSetChanged
			}
			after[k] = slices.Clone(now.Values)
			ttl[k] = now.TTL
		}
		i := slices.Index(after[k], id.Value)
		if ch.Operation != AddValue && (!now.Holds(id) || i < 0) {
			return nil, nil, id.notOurs()
		}
		switch ch.Operation {
		case AddValue:
			if i >= 0 {
				return nil, nil, id.notOurs()
			}
			if len(after[k]) > 0 && ttl[k] != id.TTL {
				return nil, nil, ErrRRSetChanged
			}
			after[k] = append(after[k], id.Value)
			ttl[k] = id.TTL
		case RemoveValue:
			if ch.KeepOne && len(after[k]) <= 1 {
				return nil, nil, ErrLastLiveRecord
			}
			after[k] = slices.Delete(after[k], i, i+1)
		case SetLifetime:
			// One TTL holds for a whole set, so changing it changes every value's.
			// Dockwell changes it only where its value is the set's only one.
			if len(now.Values) != 1 {
				return nil, nil, fmt.Errorf("%s has %d %s records, which share one TTL at %s. Dockwell can't change its own record's TTL without changing the others'. Change the TTL at %s: %w", id.Name, len(now.Values), id.Type, dnsprovider.DisplayName(id.Kind), dnsprovider.DisplayName(id.Kind), ErrRefused)
			}
			ttl[k] = ch.TTL
		default:
			return nil, nil, id.notOurs()
		}
	}
	for k := range after {
		slices.Sort(after[k])
	}
	return after, ttl, nil
}

// isMarker says whether id is a create marker (receipts.go).
func isMarker(id Identity) bool {
	return id.Type == "TXT" && strings.HasPrefix(id.Name, markerPrefix+id.Value+".")
}
