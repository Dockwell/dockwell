// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"bytes"
	"context"
	"encoding/base64"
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
)

// HetznerAPI is the unified Hetzner Cloud API (v1), which manages DNS zones
// and RRSets after the legacy dns.hetzner.com API was retired (ADR 0136).
const HetznerAPI = "https://api.hetzner.cloud/v1"

const (
	hetznerName       = "Hetzner"
	hetznerMinTTL     = 60
	hetznerConsoleURL = "https://console.hetzner.cloud/"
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
}

var (
	_ RecordAPI         = (*Hetzner)(nil)
	_ CapabilityChecker = (*Hetzner)(nil)
)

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
	ID   hetznerZoneID `json:"id"`
	Name string        `json:"name"`
	Mode string        `json:"mode"`
	TTL  int           `json:"ttl"`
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

func (h *Hetzner) call(ctx context.Context, method, path string, body, into any) error {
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
		e := &APIError{Provider: hetznerName, Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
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

func (h *Hetzner) waitAction(ctx context.Context, a hetznerAction) error {
	if a.ID == 0 || a.Status == "" || a.Status == "success" {
		return nil
	}
	if a.Status == "error" {
		return actionError(a)
	}
	interval := h.pollInterval()
	for range 40 {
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

func actionError(a hetznerAction) error {
	e := &APIError{Provider: hetznerName, Status: http.StatusUnprocessableEntity, Message: fmt.Sprintf("action %d failed", a.ID)}
	if a.Error != nil {
		e.ErrorCode = oneLine(a.Error.Code)
		if a.Error.Message != "" {
			e.Message = oneLine(a.Error.Message)
		}
	}
	return e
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
			out = append(out, Zone{
				ID:         string(z.ID),
				Name:       name,
				ReadOnly:   z.Mode != "" && !strings.EqualFold(z.Mode, "primary"),
				DefaultTTL: z.TTL,
			})
		}
		if got.Meta.Pagination.NextPage == nil || *got.Meta.Pagination.NextPage <= page {
			break
		}
	}
	return out, nil
}

// AppendTXT adds one TXT record for DNS-01 or token checks with a 60 s TTL and
// returns its deterministic per-record ID.
func (h *Hetzner) AppendTXT(ctx context.Context, zone Zone, name, value string) (string, error) {
	rec, err := h.CreateRecord(ctx, zone, Record{
		Type:    "TXT",
		Name:    name,
		Content: value,
		TTL:     hetznerMinTTL,
	})
	if err != nil {
		return "", err
	}
	return rec.ID, nil
}

// TXTAt lists the TXT records at name in zone.
func (h *Hetzner) TXTAt(ctx context.Context, zone Zone, name string) ([]TXT, error) {
	rrName := hetznerRRName(zone.Name, name)
	rrset, err := h.getRRSet(ctx, zone, rrName, "TXT")
	if err != nil {
		var api *APIError
		if errors.As(err, &api) && api.NotFound() {
			return nil, nil
		}
		return nil, err
	}
	out := make([]TXT, 0, len(rrset.Records))
	for _, r := range rrset.Records {
		clean := parseHetznerTXT(r.Value)
		out = append(out, TXT{
			ID:    hetznerRecordID(zone.ID, rrName, "TXT", clean),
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

// RecordByID reads one record by its deterministic Hetzner record ID.
func (h *Hetzner) RecordByID(ctx context.Context, zone Zone, id string) (Record, error) {
	zoneID, rrName, rrType, content, ok := parseHetznerRecordID(id)
	if !ok || (zone.ID != "" && zoneID != zone.ID) {
		return Record{}, ErrNotARecordID
	}
	rrset, err := h.getRRSet(ctx, zone, rrName, rrType)
	if err != nil {
		return Record{}, err
	}
	for _, rec := range rrsetToRecords(zone, rrset) {
		if rec.ID == id || rec.Content == content {
			return rec, nil
		}
	}
	return Record{}, &APIError{Provider: hetznerName, Status: http.StatusNotFound, ErrorCode: "not_found", Message: "record not found"}
}

// CreateRecord adds r to its RRSet in zone, creating the RRSet if needed, and
// applies its TTL when set (>= 60 s).
func (h *Hetzner) CreateRecord(ctx context.Context, zone Zone, r Record) (Record, error) {
	if r.Proxied {
		return Record{}, &APIError{Provider: hetznerName, Status: http.StatusBadRequest, Message: "proxied records are only available on Cloudflare"}
	}
	rrType := strings.ToUpper(strings.TrimSpace(r.Type))
	rrName := hetznerRRName(zone.Name, r.Name)
	clean := normalizeHetznerContent(rrType, r.Content)
	wireVal := formatHetznerValue(rrType, clean)

	body := map[string]any{
		"records": []hetznerRRSetRecord{{Value: wireVal, Comment: r.Comment}},
	}
	wantTTL := effectiveHetznerTTL(r.TTL)
	if wantTTL > 0 {
		body["ttl"] = wantTTL
	}
	var got struct {
		Action hetznerAction `json:"action"`
	}
	path := hetznerRRSetPath(zone.ID, rrName, rrType) + "/actions/add_records"
	if err := h.call(ctx, http.MethodPost, path, body, &got); err != nil {
		return Record{}, err
	}
	if err := h.waitAction(ctx, got.Action); err != nil {
		return Record{}, err
	}
	// Ensure an explicit TTL (such as FleetTTL = 60) takes effect even when
	// adding to a pre-existing RRSet that held a longer TTL.
	if wantTTL > 0 && rrType != "TXT" {
		var ttlResp struct {
			Action hetznerAction `json:"action"`
		}
		ttlPath := hetznerRRSetPath(zone.ID, rrName, rrType) + "/actions/change_ttl"
		if err := h.call(ctx, http.MethodPost, ttlPath, map[string]any{"ttl": wantTTL}, &ttlResp); err != nil {
			return Record{}, err
		}
		if err := h.waitAction(ctx, ttlResp.Action); err != nil {
			return Record{}, err
		}
	}
	outTTL := wantTTL
	if outTTL == 0 {
		outTTL = zone.DefaultTTL
	}
	return Record{
		ID:      hetznerRecordID(zone.ID, rrName, rrType, clean),
		Type:    rrType,
		Name:    hetznerFQDN(zone.Name, rrName),
		Content: clean,
		Proxied: false,
		TTL:     outTTL,
		Comment: r.Comment,
	}, nil
}

// Delete removes one record from its RRSet without disturbing sibling records.
// When the last record in an RRSet is removed, Hetzner removes the empty RRSet.
func (h *Hetzner) Delete(ctx context.Context, zone Zone, id string) error {
	zoneID, rrName, rrType, content, ok := parseHetznerRecordID(id)
	if !ok || (zone.ID != "" && zoneID != zone.ID) {
		return ErrNotARecordID
	}
	wireVal := formatHetznerValue(rrType, content)
	body := map[string]any{
		"records": []hetznerRRSetRecord{{Value: wireVal}},
	}
	var got struct {
		Action hetznerAction `json:"action"`
	}
	path := hetznerRRSetPath(zone.ID, rrName, rrType) + "/actions/remove_records"
	if err := h.call(ctx, http.MethodPost, path, body, &got); err != nil {
		return err
	}
	return h.waitAction(ctx, got.Action)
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
		return hetznerRRSetWire{}, err
	}
	return got.RRSet, nil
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

func rrsetToRecords(zone Zone, rr hetznerRRSetWire) []Record {
	ttl := zone.DefaultTTL
	if rr.TTL != nil && *rr.TTL > 0 {
		ttl = *rr.TTL
	}
	rrType := strings.ToUpper(rr.Type)
	fqdn := hetznerFQDN(zone.Name, rr.Name)
	out := make([]Record, 0, len(rr.Records))
	for _, r := range rr.Records {
		clean := parseHetznerValue(rrType, r.Value)
		out = append(out, Record{
			ID:      hetznerRecordID(zone.ID, rr.Name, rrType, clean),
			Type:    rrType,
			Name:    fqdn,
			Content: clean,
			Proxied: false,
			TTL:     ttl,
			Comment: r.Comment,
		})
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

func hetznerRecordID(zoneID, rrName, rrType, content string) string {
	encoded := base64.RawURLEncoding.EncodeToString([]byte(content))
	return "hz:" + zoneID + ":" + rrName + ":" + strings.ToUpper(rrType) + ":" + encoded
}

func parseHetznerRecordID(id string) (zoneID, rrName, rrType, content string, ok bool) {
	parts := strings.Split(id, ":")
	if len(parts) != 5 || parts[0] != "hz" || parts[1] == "" || parts[2] == "" || parts[3] == "" || parts[4] == "" {
		return "", "", "", "", false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[4])
	if err != nil {
		return "", "", "", "", false
	}
	return parts[1], parts[2], strings.ToUpper(parts[3]), string(raw), true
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
	for len(s) > 0 {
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
	for len(rest) > 0 {
		rest = strings.TrimLeft(rest, " \t")
		if len(rest) == 0 {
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
