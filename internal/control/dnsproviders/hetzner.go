// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/netguard"
)

// HetznerAPI is the unified Hetzner Cloud API (v1), which manages DNS zones
// and RRSets (GA 10 November 2025, ADR 0136).
const HetznerAPI = "https://api.hetzner.cloud/v1"

const (
	hetznerName       = "Hetzner"
	hetznerMinTTL     = 60
	hetznerConsoleURL = "https://console.hetzner.cloud/"
	hetznerMaxPolls   = 20
)

// Hetzner writes DNS records through the Hetzner Cloud API (api.hetzner.cloud/v1)
// using a project-scoped Read & Write API token (ADR 0136).
type Hetzner struct {
	// Token is the Hetzner Cloud project API token, sent in the Authorization header alone.
	Token string
	// Base is the API's base URL: HetznerAPI unless a test overrides it.
	Base string
	// Client reaches it: netguard's client unless a test overrides it.
	Client Doer
	// PollInterval sets the initial action poll interval; zero uses 250ms.
	PollInterval time.Duration
	// LockWaitTimeout bounds how long a caller waits to enter a per-RRSet lock
	// before giving up so the fleet keeper moves on and retries (D10, E1).
	// Provider HTTP calls keep Client's own timeout (15s). Zero uses 10s.
	LockWaitTimeout time.Duration
}

const defaultHetznerLockWait = 10 * time.Second

func (h *Hetzner) lockWaitTimeout() time.Duration {
	if h.LockWaitTimeout > 0 {
		return h.LockWaitTimeout
	}
	return defaultHetznerLockWait
}

var (
	_ RecordAPI         = (*Hetzner)(nil)
	_ TTLUpdater        = (*Hetzner)(nil)
	_ GuardedDeleter    = (*Hetzner)(nil)
	_ CapabilityChecker = (*Hetzner)(nil)
)

type rrsetLock struct {
	sem  chan struct{}
	refs int
}

var hetznerRRLocks = struct {
	mu    sync.Mutex
	locks map[string]*rrsetLock
}{locks: map[string]*rrsetLock{}}

// lockRRSet serializes Dockwell operations targeting the same Hetzner RRSet
// across client instances in this process (C2) while respecting ctx
// cancellation and bounding only the lock wait to LockWaitTimeout (10s default)
// so a slow mutation cannot stall the fleet keeper indefinitely without cutting
// off provider HTTP timeouts (D10, E1).
func (h *Hetzner) lockRRSet(ctx context.Context, zoneID, rrName, rrType string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	lockCtx, cancel := context.WithTimeout(ctx, h.lockWaitTimeout())
	defer cancel()
	key := h.baseURL() + "\x00" + zoneID + "\x00" + strings.ToLower(rrName) + "\x00" + strings.ToUpper(rrType)
	hetznerRRLocks.mu.Lock()
	l := hetznerRRLocks.locks[key]
	if l == nil {
		l = &rrsetLock{sem: make(chan struct{}, 1)}
		hetznerRRLocks.locks[key] = l
	}
	l.refs++
	hetznerRRLocks.mu.Unlock()

	select {
	case l.sem <- struct{}{}:
		return func() {
			<-l.sem
			hetznerRRLocks.mu.Lock()
			l.refs--
			if l.refs == 0 {
				delete(hetznerRRLocks.locks, key)
			}
			hetznerRRLocks.mu.Unlock()
		}, nil
	case <-lockCtx.Done():
		hetznerRRLocks.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(hetznerRRLocks.locks, key)
		}
		hetznerRRLocks.mu.Unlock()
		return nil, lockCtx.Err()
	}
}

// NewHetzner reaches Hetzner Cloud's DNS API through netguard with token.
func NewHetzner(token string) *Hetzner {
	return &Hetzner{
		Token:  token,
		Base:   HetznerAPI,
		Client: netguard.Client(netguard.Options{MaxBody: 4 << 20, Timeout: 15 * time.Second}),
	}
}

func (h *Hetzner) baseURL() string {
	if h.Base != "" {
		return strings.TrimSuffix(h.Base, "/")
	}
	return HetznerAPI
}

func (h *Hetzner) doer() Doer {
	if h.Client != nil {
		return h.Client
	}
	return http.DefaultClient
}

func (h *Hetzner) pollInterval() time.Duration {
	if h.PollInterval > 0 {
		return h.PollInterval
	}
	return 250 * time.Millisecond
}

type hetznerErrorWire struct {
	Error struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type hetznerAction struct {
	ID     int64  `json:"id"`
	Status string `json:"status"`
	Error  *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type hetznerPagination struct {
	NextPage *int `json:"next_page"`
}

type hetznerMeta struct {
	Pagination hetznerPagination `json:"pagination"`
}

type hetznerZoneID string

func (z *hetznerZoneID) UnmarshalJSON(b []byte) error {
	b = bytes.TrimSpace(b)
	if len(b) == 0 || bytes.Equal(b, []byte("null")) {
		*z = ""
		return nil
	}
	if b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*z = hetznerZoneID(s)
		return nil
	}
	var n int64
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*z = hetznerZoneID(strconv.FormatInt(n, 10))
	return nil
}

type hetznerZoneWire struct {
	ID                       hetznerZoneID `json:"id"`
	Name                     string        `json:"name"`
	Mode                     string        `json:"mode"`
	TTL                      int           `json:"ttl"`
	AuthoritativeNameservers struct {
		Assigned []string `json:"assigned"`
	} `json:"authoritative_nameservers"`
}

type hetznerRRSetRecord struct {
	Value   string `json:"value"`
	Comment string `json:"comment,omitempty"`
}

type hetznerRRSetWire struct {
	ID      string               `json:"id"`
	Name    string               `json:"name"`
	Type    string               `json:"type"`
	TTL     *int                 `json:"ttl"`
	Records []hetznerRRSetRecord `json:"records"`
}

func (h *Hetzner) call(ctx context.Context, method, path string, body, into any) (result error) {
	var payload io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.baseURL()+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+h.Token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// Only an unanswered POST that reached the wire can still remove a
	// record. A dial failure or explicit refusal is safe to retry.
	if method == http.MethodPost && strings.HasSuffix(path, "/actions/remove_records") {
		var sent atomic.Bool
		req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
			WroteRequest: func(info httptrace.WroteRequestInfo) { sent.Store(info.Err == nil) },
		}))
		defer func() {
			var api *APIError
			if result != nil && sent.Load() && (!errors.As(result, &api) || api.Status >= 500) {
				result = errors.Join(dnswork.ErrRemovalPending, result)
			}
		}()
	}
	resp, err := h.doer().Do(req)
	if err != nil {
		return fmt.Errorf("can't reach Hetzner: %s", netguard.Words(err))
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("can't read Hetzner's answer: %w", err)
	}
	if resp.StatusCode >= 300 {
		retryAfter, resetAt := parseRateLimitHeaders(resp.Header, time.Now())
		e := &APIError{
			Provider:   hetznerName,
			Status:     resp.StatusCode,
			Message:    http.StatusText(resp.StatusCode),
			RetryAfter: retryAfter,
			ResetAt:    resetAt,
		}
		var wire hetznerErrorWire
		if json.Unmarshal(raw, &wire) == nil && (wire.Error.Code != "" || wire.Error.Message != "") {
			e.ErrorCode = oneLine(wire.Error.Code)
			if wire.Error.Message != "" {
				e.Message = oneLine(wire.Error.Message)
			}
		}
		return e
	}
	if into != nil && resp.StatusCode != http.StatusNoContent && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, into); err != nil {
			return fmt.Errorf("can't read Hetzner's answer: %w", err)
		}
	}
	return nil
}

// callMutate sends a mutating Hetzner action request, retrying transient 409
// conflict and 423 locked responses with bounded backoff and requiring a
// documented action object in the response (M6).
func (h *Hetzner) callMutate(ctx context.Context, path string, body any) (hetznerAction, error) {
	wait := h.pollInterval()
	var lastErr error
	for attempt := range 3 {
		if attempt > 0 {
			delay := wait
			var apiErr *APIError
			if errors.As(lastErr, &apiErr) && apiErr.RetryAfter > 0 {
				if apiErr.RetryAfter > 3*time.Second {
					return hetznerAction{}, lastErr
				}
				delay = apiErr.RetryAfter
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return hetznerAction{}, ctx.Err()
			case <-timer.C:
			}
			wait = min(wait*2, 2*time.Second)
		}
		var got struct {
			Action hetznerAction `json:"action"`
		}
		err := h.call(ctx, http.MethodPost, path, body, &got)
		if err != nil {
			lastErr = err
			var apiErr *APIError
			if errors.As(err, &apiErr) && (apiErr.ConcurrentConflict() || apiErr.Locked()) {
				continue
			}
			return hetznerAction{}, err
		}
		if err := validateHetznerAction(got.Action); err != nil {
			if strings.HasSuffix(path, "/actions/remove_records") {
				return got.Action, errors.Join(dnswork.ErrRemovalPending, err)
			}
			return hetznerAction{}, err
		}
		return got.Action, nil
	}
	return hetznerAction{}, lastErr
}

func validateHetznerAction(a hetznerAction) error {
	if a.ID <= 0 {
		return &APIError{Provider: hetznerName, Status: http.StatusBadGateway, Message: "returned a mutation response without a valid action ID"}
	}
	switch a.Status {
	case "running", "success", "error":
		return nil
	default:
		return &APIError{Provider: hetznerName, Status: http.StatusBadGateway, Message: fmt.Sprintf("returned action %d with unexpected status %q", a.ID, a.Status)}
	}
}

func (h *Hetzner) waitAction(ctx context.Context, a hetznerAction) error {
	if err := validateHetznerAction(a); err != nil {
		return err
	}
	if a.Status == "success" {
		return nil
	}
	if a.Status == "error" {
		return actionError(a)
	}
	interval := h.pollInterval()
	for range hetznerMaxPolls {
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
		var got struct {
			Action hetznerAction `json:"action"`
		}
		if err := h.call(ctx, http.MethodGet, "/actions/"+strconv.FormatInt(a.ID, 10), nil, &got); err != nil {
			var apiErr *APIError
			if errors.As(err, &apiErr) && apiErr.RateLimited() && apiErr.RetryAfter > 0 && apiErr.RetryAfter <= 3*time.Second {
				interval = apiErr.RetryAfter
				continue
			}
			return err
		}
		if err := validateHetznerAction(got.Action); err != nil {
			return err
		}
		switch got.Action.Status {
		case "success":
			return nil
		case "running":
			interval = min(interval*2, 2*time.Second)
		default:
			return actionError(got.Action)
		}
	}
	return &APIError{Provider: hetznerName, Status: http.StatusGatewayTimeout, Message: fmt.Sprintf("action %d did not finish in time", a.ID)}
}

// RemovalStatus resumes an interrupted wait without resending the removal.
func (h *Hetzner) RemovalStatus(ctx context.Context, id int64) (string, error) {
	var got struct {
		Action hetznerAction `json:"action"`
	}
	if err := h.call(ctx, http.MethodGet, "/actions/"+strconv.FormatInt(id, 10), nil, &got); err != nil {
		return "", err
	}
	if err := validateHetznerAction(got.Action); err != nil {
		return "", err
	}
	if got.Action.ID != id {
		return "", errors.New("the action ID changed while checking a Hetzner withdrawal")
	}
	return got.Action.Status, nil
}

type failedAction struct{ *APIError }

func (e *failedAction) Unwrap() error { return e.APIError }

func actionError(a hetznerAction) error {
	e := &APIError{Provider: hetznerName, Status: http.StatusUnprocessableEntity, Message: fmt.Sprintf("action %d failed", a.ID)}
	if a.Error != nil {
		e.ErrorCode = oneLine(a.Error.Code)
		if a.Error.Message != "" {
			e.Message = oneLine(a.Error.Message)
		}
	}
	return &failedAction{e}
}

// Verify checks that Hetzner accepts the project token for reading zones.
func (h *Hetzner) Verify(ctx context.Context) error {
	return h.call(ctx, http.MethodGet, "/zones?per_page=1", nil, nil)
}

// Zones lists the DNS zones in the Hetzner Cloud project.
func (h *Hetzner) Zones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	for page := 1; page <= maxZonePages; page++ {
		var got struct {
			Zones []hetznerZoneWire `json:"zones"`
			Meta  hetznerMeta       `json:"meta"`
		}
		if err := h.call(ctx, http.MethodGet, "/zones?per_page=50&page="+strconv.Itoa(page), nil, &got); err != nil {
			return nil, err
		}
		for _, z := range got.Zones {
			name := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(z.Name), "."))
			if name == "" {
				continue
			}
			ns := NormalizeNameservers(z.AuthoritativeNameservers.Assigned)
			readOnly := z.Mode != "" && !strings.EqualFold(z.Mode, "primary")
			if len(ns) == 0 && !readOnly {
				ns = NormalizeNameservers(HetznerDefaultNameservers)
			}
			out = append(out, Zone{
				ID:          string(z.ID),
				Name:        name,
				ReadOnly:    readOnly,
				DefaultTTL:  z.TTL,
				Nameservers: ns,
			})
		}
		if got.Meta.Pagination.NextPage == nil || *got.Meta.Pagination.NextPage <= page {
			break
		}
	}
	return out, nil
}

// AppendTXT adds one TXT record for DNS-01 or token checks and returns its
// deterministic per-record ID. When a shared TXT RRSet already exists (for
// example a long-lived _acme-challenge RRSet), its existing TTL is preserved
// by omitting ttl from add_records so Hetzner does not reject a TTL mismatch (M1).
func (h *Hetzner) AppendTXT(ctx context.Context, zone Zone, name, value string) (string, error) {
	rrName := hetznerRRName(zone.Name, name)
	clean := normalizeHetznerContent("TXT", value)
	wireVal := formatHetznerValue("TXT", clean)

	unlock, err := h.lockRRSet(ctx, zone.ID, rrName, "TXT")
	if err != nil {
		return "", err
	}
	defer unlock()

	existing, getErr := h.getRRSet(ctx, zone, rrName, "TXT")
	if getErr != nil && !isRecordMissing(getErr) {
		return "", getErr
	}
	rrExists := getErr == nil
	hasProof := func(set hetznerRRSetWire) bool {
		return slices.ContainsFunc(set.Records, func(r hetznerRRSetRecord) bool {
			return parseHetznerTXT(r.Value) == clean
		})
	}
	if rrExists && hasProof(existing) {
		// Already usable for validation, but never ours to remove.
		return "", nil
	}

	addBody := func(withTTL bool) map[string]any {
		body := map[string]any{
			"records": []hetznerRRSetRecord{{Value: wireVal}},
		}
		if withTTL {
			body["ttl"] = hetznerMinTTL
		}
		return body
	}

	path := hetznerRRSetPath(zone.ID, rrName, "TXT") + "/actions/add_records"
	sentTTL := !rrExists
	act, err := h.callMutate(ctx, path, addBody(sentTTL))
	if err != nil && sentTTL {
		// If another writer created the TXT RRSet with a different TTL in the
		// meantime, Hetzner rejects add_records with invalid_input; retry once
		// without ttl to preserve the existing RRSet's TTL.
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode == "invalid_input" {
			if current, checkErr := h.getRRSet(ctx, zone, rrName, "TXT"); checkErr == nil {
				if hasProof(current) {
					return "", nil
				}
				act, err = h.callMutate(ctx, path, addBody(false))
			}
		}
	}
	if err != nil {
		return "", err
	}
	if err := h.waitAction(ctx, act); err != nil {
		return "", err
	}
	// Confirm the wire value Hetzner stored so the receipt ID matches what the
	// provider actually returns (C7).
	savedWire := wireVal
	if cur, readErr := h.getRRSet(ctx, zone, rrName, "TXT"); readErr == nil {
		if matched, ok := findReturnedTXTValue(cur.Records, wireVal, value, ""); ok {
			savedWire = matched
		}
	}
	return hetznerRecordID(zone.ID, rrName, "TXT", savedWire, ""), nil
}

// TXTAt lists the TXT records at name in zone, preserving each record's exact
// wire value and ownership digest in its ID.
func (h *Hetzner) TXTAt(ctx context.Context, zone Zone, name string) ([]TXT, error) {
	rrName := hetznerRRName(zone.Name, name)
	rrset, err := h.getRRSet(ctx, zone, rrName, "TXT")
	if err != nil {
		if isRecordMissing(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]TXT, 0, len(rrset.Records))
	for _, r := range rrset.Records {
		clean := parseHetznerTXT(r.Value)
		out = append(out, TXT{
			ID:    hetznerRecordID(zone.ID, rrName, "TXT", r.Value, r.Comment),
			Value: clean,
		})
	}
	return out, nil
}

// RecordsAt lists all records of any type at name in zone.
func (h *Hetzner) RecordsAt(ctx context.Context, zone Zone, name string) ([]Record, error) {
	rrName := hetznerRRName(zone.Name, name)
	return h.listRRSets(ctx, zone, url.Values{"name": {rrName}})
}

// ZoneRecords lists all records in zone.
func (h *Hetzner) ZoneRecords(ctx context.Context, zone Zone) ([]Record, error) {
	return h.listRRSets(ctx, zone, url.Values{})
}

// RecordsCommented lists all records in zone whose comment starts with prefix.
func (h *Hetzner) RecordsCommented(ctx context.Context, zone Zone, prefix string) ([]Record, error) {
	all, err := h.ZoneRecords(ctx, zone)
	if err != nil {
		return nil, err
	}
	out := make([]Record, 0, len(all))
	for _, r := range all {
		if strings.HasPrefix(r.Comment, prefix) {
			out = append(out, r)
		}
	}
	return out, nil
}

// RecordByID reads one record by its deterministic Hetzner record ID, matching
// pinned zone ID, RRSet name/type, canonical/wire value, AND comment digest
// (H2, C4, C7). If the live value still exists under a different comment, it
// returns ErrOwnershipChanged rather than not_found so callers do not confuse
// an operator edit with absence.
func (h *Hetzner) RecordByID(ctx context.Context, zone Zone, id string) (Record, error) {
	key, ok := parseHetznerRecordID(id)
	if !ok || (zone.ID != "" && key.zoneID != zone.ID) {
		return Record{}, ErrNotARecordID
	}
	rrset, err := h.getRRSet(ctx, zone, key.rrName, key.rrType)
	if err != nil {
		return Record{}, err
	}
	matchedValue := false
	for _, r := range rrset.Records {
		if hetznerValueMatches(key.rrType, r.Value, key.wireValue) {
			matchedValue = true
			if hetznerCommentDigest(r.Comment) == key.commentDigest {
				return hetznerRecordFromWire(zone, rrset, r), nil
			}
		}
	}
	if matchedValue {
		return Record{}, fmt.Errorf("%w: %s %s in zone %s", ErrOwnershipChanged, key.rrType, hetznerFQDN(zone.Name, key.rrName), zone.Name)
	}
	return Record{}, &APIError{Provider: hetznerName, Status: http.StatusNotFound, ErrorCode: "not_found", Message: "record not found", RecordMissing: true}
}

// CreateRecord adds r to its RRSet in zone, creating the RRSet if needed, and
// applies its explicit TTL when set (>= 60 s) without triggering Hetzner's
// add_records TTL mismatch rule on pre-existing RRSets (M1). It confirms the
// provider's returned wire value before building the receipt ID (C7).
func (h *Hetzner) CreateRecord(ctx context.Context, zone Zone, r Record) (Record, error) {
	if r.Proxied {
		return Record{}, &APIError{Provider: hetznerName, Status: http.StatusBadRequest, Message: "proxied records are only available on Cloudflare"}
	}
	rrType := strings.ToUpper(strings.TrimSpace(r.Type))
	rrName := hetznerRRName(zone.Name, r.Name)
	clean := normalizeHetznerContent(rrType, r.Content)
	wireVal := formatHetznerValue(rrType, clean)
	wantTTL := effectiveHetznerTTL(r.TTL)

	unlock, err := h.lockRRSet(ctx, zone.ID, rrName, rrType)
	if err != nil {
		return Record{}, err
	}
	defer unlock()

	existing, getErr := h.getRRSet(ctx, zone, rrName, rrType)
	if getErr != nil && !isRecordMissing(getErr) {
		return Record{}, getErr
	}
	rrExists := getErr == nil

	body := map[string]any{
		"records": []hetznerRRSetRecord{{Value: wireVal, Comment: r.Comment}},
	}
	// Hetzner requires any supplied add_records TTL to match an existing RRSet's
	// explicit TTL. Supply ttl only when creating a new RRSet or when it matches
	// the existing explicit TTL; otherwise omit ttl and change_ttl in place after.
	sentTTL := false
	if wantTTL > 0 && (!rrExists || (existing.TTL != nil && *existing.TTL == wantTTL)) {
		body["ttl"] = wantTTL
		sentTTL = true
	}
	path := hetznerRRSetPath(zone.ID, rrName, rrType) + "/actions/add_records"
	act, err := h.callMutate(ctx, path, body)
	if err != nil && sentTTL {
		var apiErr *APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode == "invalid_input" {
			if cur, checkErr := h.getRRSet(ctx, zone, rrName, rrType); checkErr == nil {
				existing = cur
				rrExists = true
				delete(body, "ttl")
				act, err = h.callMutate(ctx, path, body)
			}
		}
	}
	if err == nil {
		err = h.waitAction(ctx, act)
	}
	var confirmed *hetznerRRSetWire
	if err != nil {
		// Reconcile an ambiguous add/action error by checking whether our exact
		// record actually landed at Hetzner (M1).
		if !refusedWrite(err) {
			if cur, checkErr := h.getRRSet(ctx, zone, rrName, rrType); checkErr == nil {
				if _, ok := findReturnedRecord(cur.Records, rrType, wireVal, clean, r.Comment); ok {
					existing = cur
					confirmed = &cur
					rrExists = true
					err = nil
				}
			}
		}
		if err != nil {
			return Record{}, err
		}
	}

	outTTL := wantTTL
	switch {
	case rrType == "TXT":
		if rrExists && existing.TTL != nil && *existing.TTL > 0 {
			outTTL = *existing.TTL
		} else if outTTL == 0 {
			outTTL = zone.DefaultTTL
		}
	case wantTTL > 0 && rrExists && (existing.TTL == nil || *existing.TTL != wantTTL):
		// Reconcile the RRSet's TTL in place without dropping live values.
		if err := h.changeRRSetTTL(ctx, zone, rrName, rrType, wantTTL); err != nil {
			return Record{}, err
		}
		confirmed = nil
	case outTTL == 0:
		if rrExists && existing.TTL != nil && *existing.TTL > 0 {
			outTTL = *existing.TTL
		} else {
			outTTL = zone.DefaultTTL
		}
	}

	// Read back the RRSet so the saved receipt ID and content match the exact
	// wire value Hetzner returned (C7).
	savedWire := wireVal
	if confirmed == nil {
		if cur, readErr := h.getRRSet(ctx, zone, rrName, rrType); readErr == nil {
			confirmed = &cur
		}
	}
	if confirmed != nil {
		if rec, ok := findReturnedRecord(confirmed.Records, rrType, wireVal, clean, r.Comment); ok {
			savedWire = rec.Value
		}
		if confirmed.TTL != nil && *confirmed.TTL > 0 {
			outTTL = *confirmed.TTL
		}
	}

	return Record{
		ID:      hetznerRecordID(zone.ID, rrName, rrType, savedWire, r.Comment),
		Type:    rrType,
		Name:    hetznerFQDN(zone.Name, rrName),
		Content: normalizeHetznerContent(rrType, savedWire),
		Proxied: false,
		TTL:     outTTL,
		Comment: r.Comment,
	}, nil
}

// ChangeRecordComment updates a single live value's comment without replacing
// the rest of its RRSet. The returned receipt reflects the new comment digest.
func (h *Hetzner) ChangeRecordComment(ctx context.Context, zone Zone, record Record, comment string) (Record, error) {
	key, ok := parseHetznerRecordID(record.ID)
	if !ok || key.zoneID != zone.ID {
		return Record{}, ErrNotARecordID
	}
	unlock, err := h.lockRRSet(ctx, zone.ID, key.rrName, key.rrType)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	if err := checkMutation(ctx, h, zone, record); err != nil {
		return Record{}, err
	}
	path := hetznerRRSetPath(zone.ID, key.rrName, key.rrType) + "/actions/update_records"
	body := map[string]any{"records": []hetznerRRSetRecord{{Value: key.wireValue, Comment: comment}}}
	act, err := h.callMutate(ctx, path, body)
	if err == nil {
		err = h.waitAction(ctx, act)
	}
	if err != nil {
		return Record{}, err
	}
	record.ID, record.Comment = hetznerRecordID(zone.ID, key.rrName, key.rrType, key.wireValue, comment), comment
	return record, nil
}

// ChangeTTL updates an existing RRSet's TTL in place via /actions/change_ttl
// without deleting or recreating any live record value (H3, M1).
func (h *Hetzner) ChangeTTL(ctx context.Context, zone Zone, r Record, ttl int) (Record, error) {
	rrType := strings.ToUpper(strings.TrimSpace(r.Type))
	rrName := hetznerRRName(zone.Name, r.Name)
	wantTTL := effectiveHetznerTTL(ttl)
	unlock, err := h.lockRRSet(ctx, zone.ID, rrName, rrType)
	if err != nil {
		return Record{}, err
	}
	defer unlock()
	if err := checkMutation(ctx, h, zone, r); err != nil {
		return Record{}, err
	}
	if err := h.changeRRSetTTL(ctx, zone, rrName, rrType, wantTTL); err != nil {
		return Record{}, err
	}
	out := r
	if wantTTL > 0 {
		out.TTL = wantTTL
	} else {
		out.TTL = zone.DefaultTTL
	}
	return out, nil
}

func (h *Hetzner) changeRRSetTTL(ctx context.Context, zone Zone, rrName, rrType string, wantTTL int) error {
	var ttlVal any
	if wantTTL > 0 {
		ttlVal = wantTTL
	}
	ttlPath := hetznerRRSetPath(zone.ID, rrName, rrType) + "/actions/change_ttl"
	act, err := h.callMutate(ctx, ttlPath, map[string]any{"ttl": ttlVal})
	if err == nil {
		err = h.waitAction(ctx, act)
	}
	if err != nil {
		// Reconcile an ambiguous TTL action by reading the RRSet back (M1).
		if !refusedWrite(err) {
			if cur, checkErr := h.getRRSet(ctx, zone, rrName, rrType); checkErr == nil {
				if (wantTTL == 0 && cur.TTL == nil) || (wantTTL > 0 && cur.TTL != nil && *cur.TTL == wantTTL) {
					return nil
				}
			}
		}
		return err
	}
	return nil
}

// Delete removes one record from its RRSet without disturbing sibling records.
//
// Deletion contract (H2, H8, C2, C8): Hetzner's remove_records matches by wire
// value alone, so Delete serializes operations on the RRSet, reads the live
// RRSet in the pinned zone first, and verifies that a live entry matches BOTH
// the value (canonical for A/AAAA/CNAME, exact wire for TXT) AND the ownership
// comment digest encoded in id. If a live entry has the same value under a
// different comment, Delete refuses with ErrOwnershipChanged and leaves it
// untouched.
func (h *Hetzner) Delete(ctx context.Context, zone Zone, id string) error {
	return h.DeleteTracked(ctx, zone, id, false, nil)
}

// DeleteKeepingOne removes one record from its RRSet only when the same final
// RRSet read that proves ownership also shows at least one other live record
// remaining in that RRSet (C2).
func (h *Hetzner) DeleteKeepingOne(ctx context.Context, zone Zone, id string) error {
	return h.DeleteTracked(ctx, zone, id, true, nil)
}

// DeleteTracked saves a running action before waiting for its final status.
func (h *Hetzner) DeleteTracked(ctx context.Context, zone Zone, id string, keepOne bool, started func(int64) error) error {
	key, ok := parseHetznerRecordID(id)
	if !ok || (zone.ID != "" && key.zoneID != zone.ID) {
		return ErrNotARecordID
	}
	unlock, err := h.lockRRSet(ctx, zone.ID, key.rrName, key.rrType)
	if err != nil {
		return err
	}
	defer unlock()

	rrset, err := h.getRRSet(ctx, zone, key.rrName, key.rrType)
	if err != nil {
		return err
	}
	matchedValue := false
	matchedOwner := false
	matchedWireVal := ""
	otherLive := 0
	for _, r := range rrset.Records {
		if !matchedOwner && hetznerValueMatches(key.rrType, r.Value, key.wireValue) {
			matchedValue = true
			if hetznerCommentDigest(r.Comment) == key.commentDigest {
				matchedOwner = true
				matchedWireVal = r.Value
				continue
			}
		}
		otherLive++
	}
	if !matchedValue {
		return &APIError{Provider: hetznerName, Status: http.StatusNotFound, ErrorCode: "not_found", Message: "record not found in rrset", RecordMissing: true}
	}
	if !matchedOwner {
		return fmt.Errorf("%w: %s %s in zone %s", ErrOwnershipChanged, key.rrType, hetznerFQDN(zone.Name, key.rrName), zone.Name)
	}
	if keepOne && otherLive == 0 {
		return fmt.Errorf("%w: %s %s in zone %s", ErrLastLiveRecord, key.rrType, hetznerFQDN(zone.Name, key.rrName), zone.Name)
	}
	body := map[string]any{
		"records": []hetznerRRSetRecord{{Value: matchedWireVal}},
	}
	path := hetznerRRSetPath(zone.ID, key.rrName, key.rrType) + "/actions/remove_records"
	act, err := h.callMutate(ctx, path, body)
	if err != nil {
		return h.confirmRemovalNotFound(ctx, zone, key, matchedWireVal, err)
	}
	if act.Status == "running" && started != nil {
		if err := started(act.ID); err != nil {
			return errors.Join(dnswork.ErrRemovalPending, err)
		}
	}
	if err := h.waitAction(ctx, act); err != nil {
		if !errors.As(err, new(*failedAction)) {
			return errors.Join(dnswork.ErrRemovalPending, err)
		}
		return err
	}
	return nil
}

// confirmRemovalNotFound re-reads the pinned RRSet when remove_records returns
// HTTP 404 not_found so a missing action endpoint is never mistaken for a
// missing record while the live value still exists (C8).
func (h *Hetzner) confirmRemovalNotFound(ctx context.Context, zone Zone, key hetznerRecordKey, wireVal string, err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.ErrorCode != "not_found" {
		return err
	}
	cur, readErr := h.getRRSet(ctx, zone, key.rrName, key.rrType)
	if readErr != nil {
		if isRecordMissing(readErr) {
			return readErr
		}
		return err
	}
	for _, r := range cur.Records {
		if hetznerValueMatches(key.rrType, r.Value, wireVal) {
			// The live value still exists at Hetzner, so the 404 came from a
			// missing/broken action endpoint rather than an absent record.
			cp := *apiErr
			cp.RecordMissing = false
			return &cp
		}
	}
	cp := *apiErr
	cp.RecordMissing = true
	return &cp
}

// CheckCapabilitiesForZones reports what a Hetzner Cloud token can do without
// writing DNS records (ADR 0136). Hetzner Cloud's API has no token-introspection
// endpoint (so Read vs Read & Write stays Unknown until a write check proves it)
// and has no API endpoint to create API tokens (MakesTokens is always false).
func (h *Hetzner) CheckCapabilitiesForZones(_ context.Context, _ []Zone, dnsWrites bool) Capabilities {
	dns := Unknown
	if dnsWrites {
		dns = Has
	}
	return Capabilities{
		DNS:                  dns,
		Tunnels:              Lacks,
		ZoneSettings:         Lacks,
		OwnRights:            Unknown,
		MakesTokens:          false,
		FixURL:               hetznerConsoleURL,
		SupportsTunnels:      false,
		SupportsZoneSettings: false,
		SupportsOwnRights:    false,
		DNSDetail:            "The Hetzner token lacks write access for DNS. Create a Read & Write API token in Hetzner Console",
	}
}

func (h *Hetzner) getRRSet(ctx context.Context, zone Zone, rrName, rrType string) (hetznerRRSetWire, error) {
	var got struct {
		RRSet hetznerRRSetWire `json:"rrset"`
	}
	if err := h.call(ctx, http.MethodGet, hetznerRRSetPath(zone.ID, rrName, rrType), nil, &got); err != nil {
		return hetznerRRSetWire{}, h.classifyRRSetNotFound(ctx, zone, err)
	}
	return got.RRSet, nil
}

// classifyRRSetNotFound distinguishes a missing RRSet inside a confirmed
// reachable pinned zone (RecordMissing = true) from a deleted/missing zone or
// broken endpoint (RecordMissing = false) (H8).
func (h *Hetzner) classifyRRSetNotFound(ctx context.Context, zone Zone, err error) error {
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound || apiErr.ErrorCode != "not_found" {
		return err
	}
	var got struct {
		Zone hetznerZoneWire `json:"zone"`
	}
	if zerr := h.call(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone.ID), nil, &got); zerr != nil {
		// Pinned zone itself is missing or unreachable: do not treat as record already gone.
		return zerr
	}
	if zone.ID != "" && string(got.Zone.ID) != "" && string(got.Zone.ID) != zone.ID {
		return &APIError{Provider: hetznerName, Status: http.StatusNotFound, ErrorCode: "not_found", Message: "pinned zone ID no longer matches"}
	}
	cp := *apiErr
	cp.RecordMissing = true
	return &cp
}

func isRecordMissing(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.NotFound()
}

func hetznerValueMatches(rrType, wireA, wireB string) bool {
	switch strings.ToUpper(rrType) {
	case "A", "AAAA":
		a, errA := netip.ParseAddr(strings.TrimSpace(wireA))
		b, errB := netip.ParseAddr(strings.TrimSpace(wireB))
		if errA == nil && errB == nil {
			return a.Unmap() == b.Unmap()
		}
		return strings.EqualFold(strings.TrimSpace(wireA), strings.TrimSpace(wireB))
	case "CNAME":
		return strings.EqualFold(strings.TrimSuffix(strings.TrimSpace(wireA), "."), strings.TrimSuffix(strings.TrimSpace(wireB), "."))
	default:
		// Retain exact segment representation for TXT and all other record types (C7).
		return wireA == wireB
	}
}

func findReturnedRecord(recs []hetznerRRSetRecord, rrType, wireVal, cleanVal, comment string) (hetznerRRSetRecord, bool) {
	for _, r := range recs {
		if r.Comment != comment {
			continue
		}
		if hetznerValueMatches(rrType, r.Value, wireVal) {
			return r, true
		}
		if strings.EqualFold(rrType, "TXT") && parseHetznerTXT(r.Value) == cleanVal {
			return r, true
		}
	}
	return hetznerRRSetRecord{}, false
}

func findReturnedTXTValue(recs []hetznerRRSetRecord, wireVal, cleanVal, comment string) (string, bool) {
	if rec, ok := findReturnedRecord(recs, "TXT", wireVal, cleanVal, comment); ok {
		return rec.Value, true
	}
	return "", false
}

func (h *Hetzner) listRRSets(ctx context.Context, zone Zone, q url.Values) ([]Record, error) {
	var out []Record
	for page := 1; page <= maxRecordPages; page++ {
		q.Set("per_page", "50")
		q.Set("page", strconv.Itoa(page))
		var got struct {
			RRSets []hetznerRRSetWire `json:"rrsets"`
			Meta   hetznerMeta        `json:"meta"`
		}
		if err := h.call(ctx, http.MethodGet, "/zones/"+url.PathEscape(zone.ID)+"/rrsets?"+q.Encode(), nil, &got); err != nil {
			return nil, err
		}
		for _, rr := range got.RRSets {
			out = append(out, rrsetToRecords(zone, rr)...)
		}
		if got.Meta.Pagination.NextPage == nil || *got.Meta.Pagination.NextPage <= page {
			break
		}
	}
	return out, nil
}

func hetznerRecordFromWire(zone Zone, rr hetznerRRSetWire, r hetznerRRSetRecord) Record {
	ttl := zone.DefaultTTL
	if rr.TTL != nil && *rr.TTL > 0 {
		ttl = *rr.TTL
	}
	rrType := strings.ToUpper(rr.Type)
	fqdn := hetznerFQDN(zone.Name, rr.Name)
	return Record{
		ID:      hetznerRecordID(zone.ID, rr.Name, rrType, r.Value, r.Comment),
		Type:    rrType,
		Name:    fqdn,
		Content: parseHetznerValue(rrType, r.Value),
		Proxied: false,
		TTL:     ttl,
		Comment: r.Comment,
	}
}

func rrsetToRecords(zone Zone, rr hetznerRRSetWire) []Record {
	out := make([]Record, 0, len(rr.Records))
	for _, r := range rr.Records {
		out = append(out, hetznerRecordFromWire(zone, rr, r))
	}
	return out
}

func hetznerRRSetPath(zoneID, rrName, rrType string) string {
	return "/zones/" + url.PathEscape(zoneID) + "/rrsets/" + url.PathEscape(rrName) + "/" + url.PathEscape(strings.ToUpper(rrType))
}

// hetznerRRName converts an FQDN to a Hetzner relative RRSet name ("@" for apex).
func hetznerRRName(zoneName, fqdn string) string {
	z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(zoneName), "."))
	n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(fqdn), "."))
	if n == "" || n == "@" || n == z {
		return "@"
	}
	if sub, ok := strings.CutSuffix(n, "."+z); ok && sub != "" {
		return sub
	}
	return n
}

// hetznerFQDN converts a Hetzner relative RRSet name back to an FQDN.
func hetznerFQDN(zoneName, rrName string) string {
	z := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(zoneName), "."))
	n := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(rrName), "."))
	if n == "" || n == "@" {
		return z
	}
	if n == z || strings.HasSuffix(n, "."+z) {
		return n
	}
	return n + "." + z
}

func hetznerCommentDigest(comment string) string {
	sum := sha256.Sum256([]byte(comment))
	return base64.RawURLEncoding.EncodeToString(sum[:12])
}

func hetznerRecordID(zoneID, rrName, rrType, wireValue, comment string) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(wireValue))
	return "hz:" + zoneID + ":" + rrName + ":" + strings.ToUpper(rrType) + ":" + encoded + ":" + hetznerCommentDigest(comment)
}

type hetznerRecordKey struct {
	zoneID        string
	rrName        string
	rrType        string
	wireValue     string
	commentDigest string
}

func parseHetznerRecordID(id string) (hetznerRecordKey, bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 6 || parts[0] != "hz" || parts[1] == "" || parts[2] == "" || parts[3] == "" || parts[4] == "" || parts[5] == "" {
		return hetznerRecordKey{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil {
		return hetznerRecordKey{}, false
	}
	return hetznerRecordKey{
		zoneID:        parts[1],
		rrName:        parts[2],
		rrType:        strings.ToUpper(parts[3]),
		wireValue:     string(raw),
		commentDigest: parts[5],
	}, true
}

// SameHetznerAddressID compares the stable part of an address ID during
// emergency withdrawal. A comment edit changes only the final digest.
func SameHetznerAddressID(oldID, liveID string) bool {
	old, ok := parseHetznerRecordID(oldID)
	live, valid := parseHetznerRecordID(liveID)
	old.commentDigest = live.commentDigest
	return ok && valid && (old.rrType == "A" || old.rrType == "AAAA") && old == live
}

// effectiveHetznerTTL translates Dockwell's TTL to Hetzner's rules: 0 or 1
// (Cloudflare's "auto") omits TTL so Hetzner uses the zone default; explicit
// TTLs below Hetzner's 60 s minimum are clamped to 60 s.
func effectiveHetznerTTL(ttl int) int {
	if ttl <= 1 {
		return 0
	}
	if ttl < hetznerMinTTL {
		return hetznerMinTTL
	}
	return ttl
}

func normalizeHetznerContent(rrType, value string) string {
	switch rrType {
	case "TXT":
		return parseHetznerTXT(value)
	case "CNAME":
		return strings.TrimSuffix(strings.TrimSpace(value), ".")
	default:
		return strings.TrimSpace(value)
	}
}

func formatHetznerValue(rrType, clean string) string {
	switch rrType {
	case "TXT":
		return formatHetznerTXT(clean)
	case "CNAME":
		if strings.Contains(clean, ".") && !strings.HasSuffix(clean, ".") {
			return clean + "."
		}
		return clean
	default:
		return clean
	}
}

func parseHetznerValue(rrType, wire string) string {
	switch rrType {
	case "TXT":
		return parseHetznerTXT(wire)
	case "CNAME":
		return strings.TrimSuffix(strings.TrimSpace(wire), ".")
	default:
		return strings.TrimSpace(wire)
	}
}

// formatHetznerTXT wraps a TXT value in double-quoted 255-byte chunks as
// Hetzner Cloud DNS stores them.
func formatHetznerTXT(s string) string {
	const chunk = 255
	if len(s) <= chunk {
		return strconv.Quote(s)
	}
	var parts []string
	for s != "" {
		n := min(len(s), chunk)
		parts = append(parts, strconv.Quote(s[:n]))
		s = s[n:]
	}
	return strings.Join(parts, " ")
}

// parseHetznerTXT unquotes one or more space-separated double-quoted TXT chunks.
func parseHetznerTXT(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, `"`) {
		return trimmed
	}
	var b strings.Builder
	rest := trimmed
	for rest != "" {
		rest = strings.TrimLeft(rest, " \t")
		if rest == "" {
			break
		}
		if rest[0] != '"' {
			return strings.Trim(trimmed, `"`)
		}
		// Find the matching unescaped closing quote.
		end := -1
		escaped := false
		for i := 1; i < len(rest); i++ {
			if escaped {
				escaped = false
				continue
			}
			if rest[i] == '\\' {
				escaped = true
				continue
			}
			if rest[i] == '"' {
				end = i
				break
			}
		}
		if end < 0 {
			return strings.Trim(trimmed, `"`)
		}
		unq, err := strconv.Unquote(rest[:end+1])
		if err != nil {
			unq = rest[1:end]
		}
		b.WriteString(unq)
		rest = rest[end+1:]
	}
	return b.String()
}
