// SPDX-License-Identifier: AGPL-3.0-only

// Package hztest is a stand-in for the unified Hetzner Cloud DNS API
// (https://api.hetzner.cloud/v1), covering zones, RRSets, add_records,
// remove_records, change_ttl, action polling, read-only tokens, secondary
// zones, change protection, and rate limits (ADR 0136). Tests and e2e runs
// reach it instead of Hetzner's live API.
package hztest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// Token describes what a test token is allowed to do on the stand-in.
type Token struct {
	// Write allows mutating RRSets; false simulates a Read-only Hetzner token (403 forbidden).
	Write bool
}

// Zone is a zone held by the stand-in.
type Zone struct {
	ID   int64
	Name string
	// Mode is "primary" (default) or "secondary" (read-only AXFR sync).
	Mode string
	TTL  int
}

// Record is one record inside an RRSet.
type Record struct {
	Value   string `json:"value"`
	Comment string `json:"comment,omitempty"`
}

// RRSet is one resource record set (name + type) inside a zone.
type RRSet struct {
	Name      string
	Type      string
	TTL       int
	Protected bool
	Records   []Record
}

// API is an http.Handler simulating Hetzner Cloud DNS (/v1/zones, /v1/actions).
type API struct {
	mu      sync.Mutex
	Tokens  map[string]Token
	zones   map[int64]*Zone
	byName  map[string]int64
	rrsets  map[int64]map[string]*RRSet // zoneID -> "name/TYPE" -> RRSet
	nextID  int64
	nextAct int64
	// Asked logs each request as "METHOD path" with no token.
	Asked []string
	// TooMany returns true to answer a request with HTTP 429 rate_limit_exceeded.
	TooMany func(asked string) bool
	// AsyncActions makes mutating actions return status "running" once before
	// /v1/actions/{id} returns "success", exercising action polling.
	AsyncActions bool
	// LoseWrites writes the record and then returns 502, simulating a lost response.
	LoseWrites bool
	actions    map[int64]int
}

// New returns a stand-in serving zones with one Read & Write token.
func New(token string, zones ...string) *API {
	a := &API{
		Tokens:  map[string]Token{token: {Write: true}},
		zones:   map[int64]*Zone{},
		byName:  map[string]int64{},
		rrsets:  map[int64]map[string]*RRSet{},
		nextID:  1000,
		nextAct: 1,
		actions: map[int64]int{},
	}
	for _, z := range zones {
		a.AddZone(z, "primary", 3600)
	}
	return a
}

// AddZone registers a zone with mode ("primary" or "secondary") and default TTL.
func (a *API) AddZone(name, mode string, ttl int) int64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	name = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	if mode == "" {
		mode = "primary"
	}
	if ttl <= 0 {
		ttl = 3600
	}
	a.nextID++
	id := a.nextID
	a.zones[id] = &Zone{ID: id, Name: name, Mode: mode, TTL: ttl}
	a.byName[name] = id
	a.rrsets[id] = map[string]*RRSet{}
	return id
}

// AddRecord seeds an existing record into zone (e.g. a record made by hand in Hetzner Console).
func (a *API) AddRecord(zone, rrName, rrType, value, comment string, ttl int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.byName[strings.ToLower(zone)]
	if !ok {
		return
	}
	rrType = strings.ToUpper(rrType)
	key := rrName + "/" + rrType
	rr := a.rrsets[id][key]
	if rr == nil {
		if ttl <= 0 {
			ttl = a.zones[id].TTL
		}
		rr = &RRSet{Name: rrName, Type: rrType, TTL: ttl}
		a.rrsets[id][key] = rr
	}
	rr.Records = append(rr.Records, Record{Value: value, Comment: comment})
}

// Protect marks an RRSet as change-protected so writes return 403 protected.
func (a *API) Protect(zone, rrName, rrType string, protected bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.byName[strings.ToLower(zone)]
	if !ok {
		return
	}
	key := rrName + "/" + strings.ToUpper(rrType)
	if rr := a.rrsets[id][key]; rr != nil {
		rr.Protected = protected
	}
}

// RRSets returns a snapshot of all RRSets currently in zone.
func (a *API) RRSets(zone string) []RRSet {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.byName[strings.ToLower(zone)]
	if !ok {
		return nil
	}
	var out []RRSet
	for _, rr := range a.rrsets[id] {
		cp := *rr
		cp.Records = slices.Clone(rr.Records)
		out = append(out, cp)
	}
	slices.SortFunc(out, func(x, y RRSet) int {
		if c := strings.Compare(x.Name, y.Name); c != 0 {
			return c
		}
		return strings.Compare(x.Type, y.Type)
	})
	return out
}

// ServeHTTP serves the subset of Hetzner Cloud DNS v1 used by Dockwell.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	asked := r.Method + " " + r.URL.Path
	a.Asked = append(a.Asked, asked)
	if a.TooMany != nil && a.TooMany(asked) {
		w.Header().Set("RateLimit-Remaining", "0")
		writeErr(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate limit exceeded")
		return
	}
	tok, ok := a.auth(r)
	if !ok {
		writeErr(w, http.StatusUnauthorized, "unauthorized", "unable to authenticate")
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/v1")
	switch {
	case path == "/zones" && r.Method == http.MethodGet:
		a.handleListZones(w, r)
	case strings.HasPrefix(path, "/actions/") && r.Method == http.MethodGet:
		a.handleGetAction(w, strings.TrimPrefix(path, "/actions/"))
	case strings.HasPrefix(path, "/zones/"):
		a.handleZone(w, r, tok, strings.TrimPrefix(path, "/zones/"))
	default:
		writeErr(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

func (a *API) auth(r *http.Request) (Token, bool) {
	const prefix = "Bearer "
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, prefix) {
		return Token{}, false
	}
	tok, ok := a.Tokens[strings.TrimPrefix(h, prefix)]
	return tok, ok
}

func (a *API) handleListZones(w http.ResponseWriter, r *http.Request) {
	var all []*Zone
	for _, z := range a.zones {
		all = append(all, z)
	}
	slices.SortFunc(all, func(x, y *Zone) int { return strings.Compare(x.Name, y.Name) })
	page, perPage := pageParams(r)
	slice, next := paginate(all, page, perPage)
	type wireZone struct {
		ID   int64  `json:"id"`
		Name string `json:"name"`
		Mode string `json:"mode"`
		TTL  int    `json:"ttl"`
	}
	out := make([]wireZone, 0, len(slice))
	for _, z := range slice {
		out = append(out, wireZone{ID: z.ID, Name: z.Name, Mode: z.Mode, TTL: z.TTL})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"zones": out,
		"meta":  map[string]any{"pagination": map[string]any{"page": page, "per_page": perPage, "next_page": next}},
	})
}

func (a *API) handleGetAction(w http.ResponseWriter, rawID string) {
	id, err := strconv.ParseInt(rawID, 10, 64)
	if err != nil {
		writeErr(w, http.StatusNotFound, "not_found", "action not found")
		return
	}
	rem, ok := a.actions[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "action not found")
		return
	}
	status := "success"
	if rem > 0 {
		a.actions[id] = rem - 1
		if a.actions[id] > 0 {
			status = "running"
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": map[string]any{"id": id, "status": status}})
}

func (a *API) handleZone(w http.ResponseWriter, r *http.Request, tok Token, rest string) {
	zoneKey, sub, hasSub := strings.Cut(rest, "/")
	zoneKey, _ = url.PathUnescape(zoneKey)
	z := a.findZone(zoneKey)
	if z == nil {
		writeErr(w, http.StatusNotFound, "not_found", "zone not found")
		return
	}
	if !hasSub || sub == "" {
		writeJSON(w, http.StatusOK, map[string]any{"zone": map[string]any{"id": z.ID, "name": z.Name, "mode": z.Mode, "ttl": z.TTL}})
		return
	}
	if sub == "rrsets" && r.Method == http.MethodGet {
		a.handleListRRSets(w, r, z)
		return
	}
	if !strings.HasPrefix(sub, "rrsets/") {
		writeErr(w, http.StatusNotFound, "not_found", "unknown zone endpoint")
		return
	}
	parts := strings.Split(strings.TrimPrefix(sub, "rrsets/"), "/")
	if len(parts) < 2 {
		writeErr(w, http.StatusNotFound, "not_found", "invalid rrset path")
		return
	}
	rrName, _ := url.PathUnescape(parts[0])
	rrType := strings.ToUpper(parts[1])
	key := rrName + "/" + rrType

	if len(parts) == 2 && r.Method == http.MethodGet {
		rr := a.rrsets[z.ID][key]
		if rr == nil {
			writeErr(w, http.StatusNotFound, "not_found", "rrset not found")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"rrset": wireRRSet(rr)})
		return
	}
	if len(parts) == 4 && parts[2] == "actions" && r.Method == http.MethodPost {
		if !tok.Write {
			writeErr(w, http.StatusForbidden, "forbidden", "insufficient permissions")
			return
		}
		if z.Mode != "primary" {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_input", "cannot modify secondary zone")
			return
		}
		if rr := a.rrsets[z.ID][key]; rr != nil && rr.Protected {
			writeErr(w, http.StatusForbidden, "protected", "rrset is protected from changes")
			return
		}
		switch parts[3] {
		case "add_records":
			a.handleAddRecords(w, r, z, rrName, rrType)
		case "remove_records":
			a.handleRemoveRecords(w, r, z, rrName, rrType)
		case "change_ttl":
			a.handleChangeTTL(w, r, z, rrName, rrType)
		default:
			writeErr(w, http.StatusNotFound, "not_found", "unknown action")
		}
		return
	}
	writeErr(w, http.StatusNotFound, "not_found", "unknown rrset endpoint")
}

func (a *API) handleListRRSets(w http.ResponseWriter, r *http.Request, z *Zone) {
	filterName := strings.ToLower(r.URL.Query().Get("name"))
	filterType := strings.ToUpper(r.URL.Query().Get("type"))
	var all []*RRSet
	for _, rr := range a.rrsets[z.ID] {
		if filterName != "" && !strings.EqualFold(rr.Name, filterName) {
			continue
		}
		if filterType != "" && rr.Type != filterType {
			continue
		}
		all = append(all, rr)
	}
	slices.SortFunc(all, func(x, y *RRSet) int {
		if c := strings.Compare(x.Name, y.Name); c != 0 {
			return c
		}
		return strings.Compare(x.Type, y.Type)
	})
	page, perPage := pageParams(r)
	slice, next := paginate(all, page, perPage)
	out := make([]map[string]any, 0, len(slice))
	for _, rr := range slice {
		out = append(out, wireRRSet(rr))
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"rrsets": out,
		"meta":   map[string]any{"pagination": map[string]any{"page": page, "per_page": perPage, "next_page": next}},
	})
}

func (a *API) handleAddRecords(w http.ResponseWriter, r *http.Request, z *Zone, rrName, rrType string) {
	var body struct {
		TTL     *int     `json:"ttl"`
		Records []Record `json:"records"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Records) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_input", "records required")
		return
	}
	if body.TTL != nil && *body.TTL < 60 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_input", fmt.Sprintf("ttl %d is below minimum 60", *body.TTL))
		return
	}
	key := rrName + "/" + rrType
	rr := a.rrsets[z.ID][key]
	if rr == nil {
		ttl := z.TTL
		if body.TTL != nil {
			ttl = *body.TTL
		}
		rr = &RRSet{Name: rrName, Type: rrType, TTL: ttl}
		a.rrsets[z.ID][key] = rr
	}
	for _, rec := range body.Records {
		if slices.ContainsFunc(rr.Records, func(x Record) bool { return x.Value == rec.Value }) {
			writeErr(w, http.StatusConflict, "uniqueness_error", "record already exists in rrset")
			return
		}
		rr.Records = append(rr.Records, rec)
	}
	if a.LoseWrites {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction()})
}

func (a *API) handleRemoveRecords(w http.ResponseWriter, r *http.Request, z *Zone, rrName, rrType string) {
	var body struct {
		Records []Record `json:"records"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Records) == 0 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_input", "records required")
		return
	}
	key := rrName + "/" + rrType
	rr := a.rrsets[z.ID][key]
	if rr == nil {
		writeErr(w, http.StatusNotFound, "not_found", "rrset not found")
		return
	}
	removed := false
	for _, want := range body.Records {
		before := len(rr.Records)
		rr.Records = slices.DeleteFunc(rr.Records, func(x Record) bool { return x.Value == want.Value })
		if len(rr.Records) < before {
			removed = true
		}
	}
	if !removed {
		writeErr(w, http.StatusNotFound, "not_found", "record not found in rrset")
		return
	}
	if len(rr.Records) == 0 {
		delete(a.rrsets[z.ID], key)
	}
	writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction()})
}

func (a *API) handleChangeTTL(w http.ResponseWriter, r *http.Request, z *Zone, rrName, rrType string) {
	var body struct {
		TTL *int `json:"ttl"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_input", "invalid ttl body")
		return
	}
	if body.TTL != nil && *body.TTL < 60 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_input", fmt.Sprintf("ttl %d is below minimum 60", *body.TTL))
		return
	}
	key := rrName + "/" + rrType
	rr := a.rrsets[z.ID][key]
	if rr == nil {
		writeErr(w, http.StatusNotFound, "not_found", "rrset not found")
		return
	}
	if body.TTL == nil {
		rr.TTL = z.TTL
	} else {
		rr.TTL = *body.TTL
	}
	writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction()})
}

func (a *API) newAction() map[string]any {
	id := a.nextAct
	a.nextAct++
	status := "success"
	if a.AsyncActions {
		status = "running"
		a.actions[id] = 1
	} else {
		a.actions[id] = 0
	}
	return map[string]any{"id": id, "status": status}
}

func (a *API) findZone(key string) *Zone {
	if id, err := strconv.ParseInt(key, 10, 64); err == nil {
		return a.zones[id]
	}
	if id, ok := a.byName[strings.ToLower(key)]; ok {
		return a.zones[id]
	}
	return nil
}

func wireRRSet(rr *RRSet) map[string]any {
	return map[string]any{
		"id":      rr.Name + "/" + rr.Type,
		"name":    rr.Name,
		"type":    rr.Type,
		"ttl":     rr.TTL,
		"records": rr.Records,
	}
}

func pageParams(r *http.Request) (page, perPage int) {
	page = 1
	perPage = 25
	if p, err := strconv.Atoi(r.URL.Query().Get("page")); err == nil && p > 0 {
		page = p
	}
	if pp, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && pp > 0 {
		perPage = pp
	}
	return page, perPage
}

func paginate[T any](items []T, page, perPage int) ([]T, *int) {
	start := (page - 1) * perPage
	if start >= len(items) {
		return nil, nil
	}
	end := min(start+perPage, len(items))
	var next *int
	if end < len(items) {
		n := page + 1
		next = &n
	}
	return items[start:end], next
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]any{"error": map[string]any{"code": code, "message": message}})
}
