// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
)

// CloudflareAPI is Cloudflare's API, which a test may point elsewhere.
const CloudflareAPI = "https://api.cloudflare.com/client/v4"

// Doer sends a request, as http.Client's Do does.
type Doer interface {
	Do(*http.Request) (*http.Response, error)
}

// Cloudflare writes records through Cloudflare's API, with an API token.
type Cloudflare struct {
	// Token is the API token, which goes in the Authorization header alone.
	Token string
	// Base is the API's address: CloudflareAPI unless a test's.
	Base string
	// Client reaches it: netguard's, for the internet alone, unless a test's.
	Client Doer
}

// NewCloudflare reaches Cloudflare's own API, through netguard, with token.
func NewCloudflare(token string) *Cloudflare {
	return &Cloudflare{Token: token, Base: CloudflareAPI, Client: netguard.Client(netguard.Options{MaxBody: 4 << 20, Timeout: 15 * time.Second})}
}

// cloudflareName is the provider's name in what it says.
const cloudflareName = "Cloudflare"

// APIError is what a provider's API said when it said no, in its own words.
type APIError struct {
	Provider  string
	Status    int
	Code      int
	ErrorCode string
	Message   string
	// RecordMissing marks a confirmed record-level absence (Cloudflare 81044,
	// or a Hetzner missing RRSet/value inside a confirmed reachable pinned zone).
	RecordMissing bool
	// RetryAfter is the wait asked for by Retry-After or RateLimit-Reset headers.
	RetryAfter time.Duration
	// ResetAt is the wall-clock time when a rate-limit window resets, if reported.
	ResetAt time.Time
}

type ownershipChangedError struct{}

func (ownershipChangedError) Error() string {
	return "record ownership comment changed at the DNS provider"
}

func (ownershipChangedError) OwnershipChanged() bool { return true }

// ErrOwnershipChanged is returned when a live record at the provider has the
// expected address/value under a different ownership comment, so Dockwell
// refuses to delete it (ADR 0136).
var ErrOwnershipChanged error = ownershipChangedError{}

func (e *APIError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("%s: %s (%d)", e.Provider, e.Message, e.Code)
	}
	if e.ErrorCode != "" {
		return fmt.Sprintf("%s: %s (%s)", e.Provider, e.Message, e.ErrorCode)
	}
	return fmt.Sprintf("%s: %s", e.Provider, e.Message)
}

// Refused says the provider refused the token itself, as opposed to one action
// the token may not take.
func (e *APIError) Refused() bool {
	return e.Status == http.StatusUnauthorized || e.Code == 1000 || e.Code == 6003 || e.ErrorCode == "unauthorized"
}

// Denied says the provider refused the request for want of a token right
// (read-only token or missing scope). It excludes maintenance, quota limits,
// locks, and change protection so those map to their own fixes.
func (e *APIError) Denied() bool {
	if e.ErrorCode != "" {
		return e.ErrorCode == "forbidden"
	}
	return e.Status == http.StatusForbidden || e.Code == 10000 || e.Code == 9109
}

// Maintenance says the provider reported temporary service maintenance (Hetzner 403 maintenance).
func (e *APIError) Maintenance() bool {
	return e.ErrorCode == "maintenance"
}

// QuotaExceeded says the provider refused a write because a zone or project quota
// was reached (Hetzner 403 resource_limit_exceeded).
func (e *APIError) QuotaExceeded() bool {
	return e.ErrorCode == "resource_limit_exceeded"
}

// Protected says the target RRSet or zone has change protection enabled (Hetzner 423 protected).
func (e *APIError) Protected() bool {
	return e.ErrorCode == "protected"
}

// Locked says another operation currently locks the resource (Hetzner 423 locked).
func (e *APIError) Locked() bool {
	return e.ErrorCode == "locked"
}

// WrongZoneMode says the operation requires a primary zone (Hetzner 422 incorrect_zone_mode).
func (e *APIError) WrongZoneMode() bool {
	return e.ErrorCode == "incorrect_zone_mode"
}

// NotFound says the provider gave a record-level confirmation that the record is
// already gone (Cloudflare 81044, or a Hetzner missing RRSet/value inside a
// confirmed reachable pinned zone). A generic 404 or missing zone/endpoint is
// never treated as a deleted record.
func (e *APIError) NotFound() bool {
	if e.RecordMissing {
		return true
	}
	return e.Code == 81044
}

// RateLimited says the provider asked Dockwell to slow down.
func (e *APIError) RateLimited() bool {
	return e.Status == http.StatusTooManyRequests || e.ErrorCode == "rate_limit_exceeded"
}

// Conflict says a record already exists at that name or collided with a concurrent write.
func (e *APIError) Conflict() bool {
	return e.Status == http.StatusConflict || e.Code == 81053 || e.ErrorCode == "uniqueness_error" || e.ErrorCode == "conflict"
}

// ConcurrentConflict says a concurrent update collided and can be retried (Hetzner 409 conflict).
func (e *APIError) ConcurrentConflict() bool {
	return e.ErrorCode == "conflict"
}

// parseRateLimitHeaders populates RetryAfter and ResetAt from standard
// Retry-After and Hetzner's RateLimit-Reset headers.
func parseRateLimitHeaders(h http.Header, now time.Time) (retryAfter time.Duration, resetAt time.Time) {
	if raw := strings.TrimSpace(h.Get("Retry-After")); raw != "" {
		if secs, err := strconv.ParseInt(raw, 10, 64); err == nil && secs > 0 {
			d := time.Duration(secs) * time.Second
			return d, now.Add(d)
		}
		if t, err := http.ParseTime(raw); err == nil && t.After(now) {
			return t.Sub(now), t
		}
	}
	if raw := strings.TrimSpace(h.Get("RateLimit-Reset")); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			// Hetzner Cloud sends RateLimit-Reset as a Unix timestamp in seconds.
			if n >= 1_000_000_000 {
				t := time.Unix(n, 0)
				if t.After(now) {
					return t.Sub(now), t
				}
				return 0, t
			}
			d := time.Duration(n) * time.Second
			return d, now.Add(d)
		}
	}
	return 0, time.Time{}
}

var (
	_ RecordAPI         = (*Cloudflare)(nil)
	_ ProxyAPI          = (*Cloudflare)(nil)
	_ TunnelAPI         = (*Cloudflare)(nil)
	_ CapabilityChecker = (*Cloudflare)(nil)
	_ DNSSECReader      = (*Cloudflare)(nil)
)

// ErrGlobalKey is a Cloudflare Global API Key offered where an API token goes, which
// is never sent.
var ErrGlobalKey = dnsprovider.ErrGlobalKey

// envelope is the shape of every answer from Cloudflare's API.
type envelope struct {
	Success bool            `json:"success"`
	Errors  []apiMessage    `json:"errors"`
	Result  json.RawMessage `json:"result"`
	Info    *struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
}

type apiMessage struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *Cloudflare) call(ctx context.Context, method, path string, body, into any) (*envelope, error) {
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(c.Base, "/")+path, payload)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("can't reach Cloudflare: %s", netguard.Words(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, fmt.Errorf("can't read Cloudflare's answer: %w", err)
	}
	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, &APIError{Provider: cloudflareName, Status: resp.StatusCode, Message: fmt.Sprintf("answered %d with something that isn't its API's JSON", resp.StatusCode)}
	}
	if !env.Success || resp.StatusCode >= 300 {
		retryAfter, resetAt := parseRateLimitHeaders(resp.Header, time.Now())
		e := &APIError{Provider: cloudflareName, Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode), RetryAfter: retryAfter, ResetAt: resetAt}
		if len(env.Errors) > 0 {
			e.Code, e.Message = env.Errors[0].Code, oneLine(env.Errors[0].Message)
		}
		if e.Code == 81044 {
			e.RecordMissing = true
		}
		return nil, e
	}
	if into != nil {
		if err := json.Unmarshal(env.Result, into); err != nil {
			return nil, fmt.Errorf("can't read Cloudflare's answer: %w", err)
		}
	}
	return &env, nil
}

// oneLine is s on one line, cut to 300 bytes, as a provider's words are shown.
func oneLine(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

// Verify says whether the token is a working API token.
func (c *Cloudflare) Verify(ctx context.Context) error {
	if dnsprovider.IsGlobalKey(c.Token) {
		return ErrGlobalKey
	}
	var got struct {
		Status string `json:"status"`
	}
	if _, err := c.call(ctx, http.MethodGet, "/user/tokens/verify", nil, &got); err != nil {
		// A token an account owns verifies only at its account's own address, which
		// isn't known yet, and here reads as invalid (1000): it's good if it reads zones.
		var api *APIError
		if errors.As(err, &api) && api.Code == 1000 {
			if _, zerr := c.call(ctx, http.MethodGet, "/zones?per_page=1", nil, nil); zerr == nil {
				return nil
			}
		}
		return err
	}
	if got.Status != "active" {
		return &APIError{Provider: cloudflareName, Status: http.StatusUnauthorized, Message: "the token is " + oneLine(got.Status) + ", not active"}
	}
	return nil
}

// maxZonePages bounds how many pages of zones are read, 50 at a time.
const maxZonePages = 20

// Zones lists the zones the token reaches.
func (c *Cloudflare) Zones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	for page := 1; page <= maxZonePages; page++ {
		var got []struct {
			ID      string `json:"id"`
			Name    string `json:"name"`
			Account struct {
				ID string `json:"id"`
			} `json:"account"`
			NameServers       []string `json:"name_servers"`
			VanityNameServers []string `json:"vanity_name_servers"`
		}
		env, err := c.call(ctx, http.MethodGet, "/zones?per_page=50&page="+strconv.Itoa(page), nil, &got)
		if err != nil {
			return nil, err
		}
		for _, z := range got {
			ns := z.NameServers
			if len(z.VanityNameServers) > 0 {
				ns = append(append([]string(nil), ns...), z.VanityNameServers...)
			}
			out = append(out, Zone{
				ID:          z.ID,
				Name:        strings.ToLower(z.Name),
				Account:     z.Account.ID,
				Nameservers: NormalizeNameservers(ns),
			})
		}
		if env.Info == nil || page >= env.Info.TotalPages {
			break
		}
	}
	return out, nil
}

// AppendTXT adds a TXT record of value at name, a full name in zone, and returns
// its ID.
func (c *Cloudflare) AppendTXT(ctx context.Context, zone Zone, name, value string) (string, error) {
	var got struct {
		ID string `json:"id"`
	}
	body := map[string]any{"type": "TXT", "name": name, "content": strconv.Quote(value), "ttl": 60}
	if _, err := c.call(ctx, http.MethodPost, "/zones/"+url.PathEscape(zone.ID)+"/dns_records", body, &got); err != nil {
		return "", err
	}
	if got.ID == "" {
		return "", &APIError{Provider: cloudflareName, Message: "wrote the record and said nothing of its ID"}
	}
	return got.ID, nil
}

// TXTAt lists the TXT records at name, a full name in zone, as the API reads them.
func (c *Cloudflare) TXTAt(ctx context.Context, zone Zone, name string) ([]TXT, error) {
	var got []struct {
		ID      string `json:"id"`
		Content string `json:"content"`
	}
	q := url.Values{"type": {"TXT"}, "name": {name}}
	if _, err := c.call(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone.ID)+"/dns_records?"+q.Encode(), nil, &got); err != nil {
		return nil, err
	}
	out := make([]TXT, 0, len(got))
	for _, r := range got {
		out = append(out, TXT{ID: r.ID, Value: strings.Trim(r.Content, `"`)})
	}
	return out, nil
}

// Delete removes the record with id from zone.
func (c *Cloudflare) Delete(ctx context.Context, zone Zone, id string) error {
	if !recordID(id) {
		return ErrNotARecordID
	}
	_, err := c.call(ctx, http.MethodDelete, "/zones/"+url.PathEscape(zone.ID)+"/dns_records/"+url.PathEscape(id), nil, nil)
	return err
}

// DNSSECEnabled reports whether DNSSEC signing is currently active or pending
// for zone at Cloudflare (ADR 0138). Tokens lacking DNSSEC read permission
// return (false, nil) so callers fall back to public DS queries cleanly.
func (c *Cloudflare) DNSSECEnabled(ctx context.Context, zone Zone) (bool, error) {
	var got struct {
		Status string `json:"status"`
	}
	if _, err := c.call(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone.ID)+"/dnssec", nil, &got); err != nil {
		var api *APIError
		if errors.As(err, &api) && (api.Denied() || api.Status == http.StatusNotFound) {
			return false, nil
		}
		return false, err
	}
	status := strings.ToLower(strings.TrimSpace(got.Status))
	return status == "active" || status == "pending" || status == "pending-disabled", nil
}

// DisableDNSSEC stops signing a Cloudflare zone. The caller checks public DS
// records before invoking this zone-wide action.
func (c *Cloudflare) DisableDNSSEC(ctx context.Context, zone Zone) error {
	_, err := c.call(ctx, http.MethodPatch, "/zones/"+url.PathEscape(zone.ID)+"/dnssec", map[string]string{"status": "disabled"}, nil)
	return err
}
