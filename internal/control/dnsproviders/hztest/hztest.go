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
	// Nameservers overrides Hetzner's default assigned authoritative nameservers.
	Nameservers []string
}

// DefaultNameservers are Hetzner Cloud DNS's fixed primary authoritative nameservers.
var DefaultNameservers = []string{"hydrogen.ns.hetzner.com.", "oxygen.ns.hetzner.com.", "helium.ns.hetzner.de."}

func (z *Zone) assignedNameservers() []string {
	if len(z.Nameservers) > 0 {
		return slices.Clone(z.Nameservers)
	}
	if z.Mode != "" && !strings.EqualFold(z.Mode, "primary") {
		return nil
	}
	return slices.Clone(DefaultNameservers)
}

// Record is one record inside an RRSet.
type Record struct {
	Value   string `json:"value"`
	Comment string `json:"comment,omitempty"`
}

// RRSet is one resource record set (name + type) inside a zone.
type RRSet struct {
	Name        string
	Type        string
	TTL         int
	ExplicitTTL bool
	Protected   bool
	Records     []Record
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
	// RateLimitReset, when positive, is sent as the RateLimit-Reset header on 429 responses.
	RateLimitReset int64
	// Maintenance returns true to answer a request with HTTP 403 maintenance.
	Maintenance func(asked string) bool
	// QuotaExceeded returns true to answer a write with HTTP 403 resource_limit_exceeded.
	QuotaExceeded func(asked string) bool
	// Conflict returns true to answer a write with HTTP 409 conflict.
	Conflict func(asked string) bool
	// Locked returns true to answer a write with HTTP 423 locked.
	Locked func(asked string) bool
	// ActionErr, when returning a non-empty code, makes the next action finish with status "error".
	ActionErr func(asked string) (code, msg string)
	// AsyncActions makes mutating actions return status "running" once before
	// /v1/actions/{id} returns "success", exercising action polling.
	AsyncActions bool
	// LoseWrites writes the record and then returns 502, simulating a lost response.
	LoseWrites bool
	actions    map[int64]actionState
}

type actionState struct {
	remaining int
	errCode   string
	errMsg    string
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
		actions: map[int64]actionState{},
	}
	for _, z := range zones {
		a.AddZone(z, "primary", 3600)
	}
	return a
}

// NumberZonesFrom has the zones added from now on take IDs after n, so two
// stand-ins can play two accounts, each holding its own copy of one zone.
func (a *API) NumberZonesFrom(n int64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nextID = n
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
		explicit := ttl > 0
		if ttl <= 0 {
			ttl = a.zones[id].TTL
		}
		rr = &RRSet{Name: rrName, Type: rrType, TTL: ttl, ExplicitTTL: explicit}
		a.rrsets[id][key] = rr
	}
	rr.Records = append(rr.Records, Record{Value: value, Comment: comment})
}

// DeleteZone removes a zone from the stand-in (for testing missing/deleted zones).
func (a *API) DeleteZone(name string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	key := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(name), "."))
	if id, ok := a.byName[key]; ok {
		delete(a.byName, key)
		delete(a.zones, id)
		delete(a.rrsets, id)
	}
}

// RemoveRecordValue removes one value from an RRSet directly (simulating a manual
// deletion in Hetzner Console).
func (a *API) RemoveRecordValue(zone, rrName, rrType, value string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.byName[strings.ToLower(zone)]
	if !ok {
		return
	}
	key := rrName + "/" + strings.ToUpper(rrType)
	rr := a.rrsets[id][key]
	if rr == nil {
		return
	}
	rr.Records = slices.DeleteFunc(rr.Records, func(r Record) bool { return r.Value == value })
	if len(rr.Records) == 0 {
		delete(a.rrsets[id], key)
	}
}

// ReplaceRecordComment changes the comment of an existing record value directly
// (simulating an operator replacing a managed record with the same value under a
// different comment).
func (a *API) ReplaceRecordComment(zone, rrName, rrType, value, newComment string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	id, ok := a.byName[strings.ToLower(zone)]
	if !ok {
		return
	}
	key := rrName + "/" + strings.ToUpper(rrType)
	rr := a.rrsets[id][key]
	if rr == nil {
		return
	}
	for i := range rr.Records {
		if rr.Records[i].Value == value {
			rr.Records[i].Comment = newComment
		}
	}
}

// Protect marks an RRSet as change-protected so writes return 423 protected.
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

// Calls returns a race-free snapshot of requests received by the stand-in.
func (a *API) Calls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Clone(a.Asked)
}

// ServeHTTP serves the subset of Hetzner Cloud DNS v1 used by Dockwell.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	asked := r.Method + " " + r.URL.Path
	a.Asked = append(a.Asked, asked)
	w.Header().Set("RateLimit-Limit", "3600")
	if a.TooMany != nil && a.TooMany(asked) {
		w.Header().Set("RateLimit-Remaining", "0")
		if a.RateLimitReset > 0 {
			w.Header().Set("RateLimit-Reset", strconv.FormatInt(a.RateLimitReset, 10))
		}
		writeErr(w, http.StatusTooManyRequests, "rate_limit_exceeded", "rate limit exceeded")
		return
	}
	w.Header().Set("RateLimit-Remaining", "3599")
	if a.Maintenance != nil && a.Maintenance(asked) {
		writeErr(w, http.StatusForbidden, "maintenance", "service is currently under maintenance")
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
		a.handleZone(w, r, tok, asked, strings.TrimPrefix(path, "/zones/"))
	default:
		writeErr(w, http.StatusNotFound, "not_found", "unknown endpoint")
	}
}

// RevokeToken makes the test provider refuse the token on subsequent requests.
func (a *API) RevokeToken(token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.Tokens, token)
}

// GrantToken lets token do what t says again, as a token a test revoked and
// the person made anew.
func (a *API) GrantToken(token string, t Token) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.Tokens[token] = t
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
	type wireAuthNS struct {
		Assigned []string `json:"assigned"`
	}
	type wireZone struct {
		ID                       int64      `json:"id"`
		Name                     string     `json:"name"`
		Mode                     string     `json:"mode"`
		TTL                      int        `json:"ttl"`
		AuthoritativeNameservers wireAuthNS `json:"authoritative_nameservers"`
	}
	out := make([]wireZone, 0, len(slice))
	for _, z := range slice {
		out = append(out, wireZone{
			ID:   z.ID,
			Name: z.Name,
			Mode: z.Mode,
			TTL:  z.TTL,
			AuthoritativeNameservers: wireAuthNS{
				Assigned: z.assignedNameservers(),
			},
		})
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
	st, ok := a.actions[id]
	if !ok {
		writeErr(w, http.StatusNotFound, "not_found", "action not found")
		return
	}
	status := "success"
	if st.remaining > 0 {
		st.remaining--
		a.actions[id] = st
		if st.remaining > 0 {
			status = "running"
		}
	}
	act := map[string]any{"id": id, "status": status}
	if status == "success" && st.errCode != "" {
		act["status"] = "error"
		act["error"] = map[string]any{"code": st.errCode, "message": st.errMsg}
	}
	writeJSON(w, http.StatusOK, map[string]any{"action": act})
}

func (a *API) handleZone(w http.ResponseWriter, r *http.Request, tok Token, asked, rest string) {
	zoneKey, sub, hasSub := strings.Cut(rest, "/")
	zoneKey, _ = url.PathUnescape(zoneKey)
	z := a.findZone(zoneKey)
	if z == nil {
		writeErr(w, http.StatusNotFound, "not_found", "zone not found")
		return
	}
	if !hasSub || sub == "" {
		writeJSON(w, http.StatusOK, map[string]any{"zone": map[string]any{
			"id":   z.ID,
			"name": z.Name,
			"mode": z.Mode,
			"ttl":  z.TTL,
			"authoritative_nameservers": map[string]any{
				"assigned": z.assignedNameservers(),
			},
		}})
		return
	}
	if sub == "rrsets" && r.Method == http.MethodGet {
		if z.Mode != "primary" {
			writeErr(w, http.StatusUnprocessableEntity, "incorrect_zone_mode", "rrsets are only available for primary zones")
			return
		}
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
		if z.Mode != "primary" {
			writeErr(w, http.StatusUnprocessableEntity, "incorrect_zone_mode", "rrsets are only available for primary zones")
			return
		}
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
			writeErr(w, http.StatusUnprocessableEntity, "incorrect_zone_mode", "cannot modify secondary zone")
			return
		}
		if a.QuotaExceeded != nil && a.QuotaExceeded(asked) {
			writeErr(w, http.StatusForbidden, "resource_limit_exceeded", "zone record limit exceeded")
			return
		}
		if a.Locked != nil && a.Locked(asked) {
			writeErr(w, http.StatusLocked, "locked", "resource is locked by another action")
			return
		}
		if a.Conflict != nil && a.Conflict(asked) {
			writeErr(w, http.StatusConflict, "conflict", "resource changed concurrently")
			return
		}
		if rr := a.rrsets[z.ID][key]; rr != nil && rr.Protected {
			writeErr(w, http.StatusLocked, "protected", "rrset is protected from changes")
			return
		}
		switch parts[3] {
		case "add_records":
			a.handleAddRecords(w, r, z, asked, rrName, rrType)
		case "remove_records":
			a.handleRemoveRecords(w, r, z, asked, rrName, rrType)
		case "update_records":
			a.handleUpdateRecords(w, r, z, asked, rrName, rrType)
		case "change_ttl":
			a.handleChangeTTL(w, r, z, asked, rrName, rrType)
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

func (a *API) handleAddRecords(w http.ResponseWriter, r *http.Request, z *Zone, asked, rrName, rrType string) {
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
	if rr != nil && body.TTL != nil {
		// Hetzner Cloud DNS requires a supplied add_records TTL to match an
		// existing RRSet's explicit TTL (M1).
		if !rr.ExplicitTTL || *body.TTL != rr.TTL {
			writeErr(w, http.StatusUnprocessableEntity, "invalid_input", "ttl does not match existing rrset ttl")
			return
		}
	}
	if rr == nil {
		ttl := z.TTL
		explicit := false
		if body.TTL != nil {
			ttl = *body.TTL
			explicit = true
		}
		rr = &RRSet{Name: rrName, Type: rrType, TTL: ttl, ExplicitTTL: explicit}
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
	writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction(asked)})
}

func (a *API) handleRemoveRecords(w http.ResponseWriter, r *http.Request, z *Zone, asked, rrName, rrType string) {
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
	writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction(asked)})
}

func (a *API) handleUpdateRecords(w http.ResponseWriter, r *http.Request, z *Zone, asked, rrName, rrType string) {
	var body struct{ Records []Record }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Records) != 1 {
		writeErr(w, http.StatusUnprocessableEntity, "invalid_input", "expected one record")
		return
	}
	if rr := a.rrsets[z.ID][rrName+"/"+rrType]; rr != nil {
		for i := range rr.Records {
			if rr.Records[i].Value == body.Records[0].Value {
				rr.Records[i].Comment = body.Records[0].Comment
				writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction(asked)})
				return
			}
		}
	}
	writeErr(w, http.StatusNotFound, "not_found", "record not found")
}

func (a *API) handleChangeTTL(w http.ResponseWriter, r *http.Request, z *Zone, asked, rrName, rrType string) {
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
		rr.ExplicitTTL = false
	} else {
		rr.TTL = *body.TTL
		rr.ExplicitTTL = true
	}
	writeJSON(w, http.StatusCreated, map[string]any{"action": a.newAction(asked)})
}

func (a *API) newAction(asked string) map[string]any {
	id := a.nextAct
	a.nextAct++
	var errCode, errMsg string
	if a.ActionErr != nil {
		errCode, errMsg = a.ActionErr(asked)
	}
	if a.AsyncActions {
		a.actions[id] = actionState{remaining: 1, errCode: errCode, errMsg: errMsg}
		return map[string]any{"id": id, "status": "running"}
	}
	a.actions[id] = actionState{remaining: 0, errCode: errCode, errMsg: errMsg}
	if errCode != "" {
		return map[string]any{"id": id, "status": "error", "error": map[string]any{"code": errCode, "message": errMsg}}
	}
	return map[string]any{"id": id, "status": "success"}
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
	var ttl any
	if rr.ExplicitTTL {
		ttl = rr.TTL
	}
	return map[string]any{
		"id":      rr.Name + "/" + rr.Type,
		"name":    rr.Name,
		"type":    rr.Type,
		"ttl":     ttl,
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
