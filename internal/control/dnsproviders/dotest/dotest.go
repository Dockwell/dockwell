// SPDX-License-Identifier: AGPL-3.0-only

// Package dotest is a stand-in for DigitalOcean's domains and domain records
// API (api.digitalocean.com/v2), as its reference read on 2026-12-19 has it:
// domains in pages of up to 200 with links.pages.next, records by integer ID,
// filtered by a fully qualified name and type, created with 201, changed with
// PUT and deleted with 204, custom token scopes as its OpenAPI spec takes them
// (domain:update for creating, changing and deleting a record), and 429 for a
// spent token (ADR 0143). Tests and e2e runs reach it instead of DigitalOcean.
package dotest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MinTTL is the smallest record TTL the stand-in takes, as ADR 0143 has it;
// DigitalOcean's reference states none.
const MinTTL = 30

// Token is a test token's custom scopes, such as "domain:read".
type Token struct{ Scopes []string }

// ReadUpdate is the token Dockwell asks for: domain read and update alone.
// DigitalOcean's OpenAPI spec takes domain:update for creating and deleting a
// record as well as changing one (domains_create_record.yml and
// domains_delete_record.yml in digitalocean/openapi); domain:create and
// domain:delete also create and delete whole domains.
var ReadUpdate = Token{Scopes: []string{"domain:read", "domain:update"}}

// Record is one record.
type Record struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"`
}

// API is the stand-in. Its fields are safe to change under Lock.
type API struct {
	mu      sync.Mutex
	Tokens  map[string]Token
	Domains map[string][]Record
	// MaxPerPage is the largest per_page it takes: 200, as DigitalOcean's.
	MaxPerPage int
	// Requests counts every request by token.
	Requests  map[string]int
	nextID    int64
	throttled map[string]time.Time
	// AfterCreate runs once a record is created, before the answer is written;
	// a test cuts the answer off there.
	AfterCreate func(Record)
}

// Lock holds the stand-in still while a test changes its fields.
func (a *API) Lock() { a.mu.Lock() }

// Unlock lets it answer again.
func (a *API) Unlock() { a.mu.Unlock() }

// New serves token with every domain scope, and the domains.
func New(token string, domains ...string) *API {
	a := &API{Tokens: map[string]Token{token: ReadUpdate}, Domains: map[string][]Record{}, MaxPerPage: 200, Requests: map[string]int{}, nextID: 1000, throttled: map[string]time.Time{}}
	for _, d := range domains {
		a.Domains[d] = []Record{{ID: a.id(), Type: "SOA", Name: "@", Data: "1800", TTL: 1800}, {ID: a.id(), Type: "NS", Name: "@", Data: "ns1.digitalocean.com", TTL: 1800}}
	}
	return a
}

func (a *API) id() int64 { a.nextID++; return a.nextID }

// Throttle answers 429 to token until after has passed.
func (a *API) Throttle(token string, after time.Duration) {
	a.Lock()
	defer a.Unlock()
	a.throttled[token] = time.Now().Add(after)
}

// Add puts a record in as an owner would by hand, and returns its ID.
func (a *API) Add(domain string, r Record) int64 {
	a.Lock()
	defer a.Unlock()
	r.ID = a.id()
	a.Domains[domain] = append(a.Domains[domain], r)
	return r.ID
}

// Remove deletes a record by ID, as an owner would by hand.
func (a *API) Remove(domain string, id int64) {
	a.Lock()
	defer a.Unlock()
	a.Domains[domain] = slices.DeleteFunc(a.Domains[domain], func(r Record) bool { return r.ID == id })
}

// Records lists a domain's records.
func (a *API) Records(domain string) []Record {
	a.Lock()
	defer a.Unlock()
	return slices.Clone(a.Domains[domain])
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, id, msg string) {
	write(w, status, map[string]string{"id": id, "message": msg})
}

func (t Token) may(scope string) bool { return slices.Contains(t.Scopes, scope) }

// paged writes one page with links.pages.next, as DigitalOcean's do.
func (a *API) paged(w http.ResponseWriter, r *http.Request, key string, n int, item func(i int) any) {
	q := r.URL.Query()
	per, err := strconv.Atoi(cmp(q.Get("per_page"), "20"))
	if err != nil || per < 1 || per > a.MaxPerPage {
		fail(w, http.StatusBadRequest, "bad_request", "per_page must be between 1 and "+strconv.Itoa(a.MaxPerPage))
		return
	}
	page, err := strconv.Atoi(cmp(q.Get("page"), "1"))
	if err != nil || page < 1 {
		fail(w, http.StatusBadRequest, "bad_request", "page must be at least 1")
		return
	}
	from, to := min(n, (page-1)*per), min(n, page*per)
	items := []any{}
	for i := from; i < to; i++ {
		items = append(items, item(i))
	}
	links := map[string]any{}
	if to < n {
		q.Set("page", strconv.Itoa(page+1))
		u := url.URL{Scheme: "http", Host: r.Host, Path: r.URL.Path, RawQuery: q.Encode()}
		links["pages"] = map[string]string{"next": u.String()}
	}
	write(w, http.StatusOK, map[string]any{key: items, "links": links, "meta": map[string]int{"total": n}})
}

func cmp(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	scheme, secret, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	tok, ok := a.Tokens[secret]
	if scheme != "Bearer" || !ok {
		fail(w, http.StatusUnauthorized, "unauthorized", "Unable to authenticate you")
		return
	}
	a.Requests[secret]++
	if until, ok := a.throttled[secret]; ok && time.Now().Before(until) {
		w.Header().Set("Ratelimit-Limit", "5000")
		w.Header().Set("Ratelimit-Remaining", "0")
		w.Header().Set("Ratelimit-Reset", strconv.FormatInt(until.Unix(), 10))
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(time.Until(until).Seconds()+0.5))))
		fail(w, http.StatusTooManyRequests, "too_many_requests", "API Rate limit exceeded.")
		return
	}
	// Each route takes any of its scopes, as the spec's security alternatives
	// have them, and the scope is checked before the record is looked up.
	need := map[string][]string{
		http.MethodGet:    {"domain:read"},
		http.MethodPost:   {"domain:create", "domain:update"},
		http.MethodPut:    {"domain:update"},
		http.MethodPatch:  {"domain:update"},
		http.MethodDelete: {"domain:delete", "domain:update"},
	}[r.Method]
	if !slices.ContainsFunc(need, tok.may) {
		fail(w, http.StatusForbidden, "forbidden", "You are not authorized to perform this operation")
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/v2"), "/"), "/")
	switch {
	case len(parts) == 1 && parts[0] == "domains" && r.Method == http.MethodGet:
		names := make([]string, 0, len(a.Domains))
		for n := range a.Domains {
			names = append(names, n)
		}
		slices.Sort(names)
		a.paged(w, r, "domains", len(names), func(i int) any { return map[string]any{"name": names[i], "ttl": 1800} })
	case len(parts) >= 3 && parts[0] == "domains" && parts[2] == "records":
		d := parts[1]
		if _, ok := a.Domains[d]; !ok {
			fail(w, http.StatusNotFound, "not_found", "The resource you were accessing could not be found.")
			return
		}
		a.records(w, r, d, parts[3:])
	default:
		fail(w, http.StatusNotFound, "not_found", "The resource you were accessing could not be found.")
	}
}

func (a *API) records(w http.ResponseWriter, r *http.Request, d string, rest []string) {
	if len(rest) == 0 && r.Method == http.MethodGet {
		q := r.URL.Query()
		var out []Record
		for _, rec := range a.Domains[d] {
			fqdn := d
			if rec.Name != "@" {
				fqdn = rec.Name + "." + d
			}
			if q.Has("name") && q.Get("name") != fqdn || q.Has("type") && q.Get("type") != rec.Type {
				continue
			}
			out = append(out, rec)
		}
		a.paged(w, r, "domain_records", len(out), func(i int) any { return out[i] })
		return
	}
	if len(rest) == 0 && r.Method == http.MethodPost {
		var rec Record
		if err := json.NewDecoder(r.Body).Decode(&rec); err != nil || rec.Type == "" || rec.Data == "" {
			fail(w, http.StatusUnprocessableEntity, "unprocessable_entity", "type and data are required")
			return
		}
		if rec.TTL < MinTTL {
			fail(w, http.StatusUnprocessableEntity, "unprocessable_entity", fmt.Sprintf("TTL must be at least %d", MinTTL))
			return
		}
		rec.ID = a.id()
		a.Domains[d] = append(a.Domains[d], rec)
		if a.AfterCreate != nil {
			a.AfterCreate(rec)
		}
		write(w, http.StatusCreated, map[string]any{"domain_record": rec})
		return
	}
	if len(rest) != 1 {
		fail(w, http.StatusNotFound, "not_found", "The resource you were accessing could not be found.")
		return
	}
	id, _ := strconv.ParseInt(rest[0], 10, 64)
	i := slices.IndexFunc(a.Domains[d], func(rec Record) bool { return rec.ID == id })
	if i < 0 {
		fail(w, http.StatusNotFound, "not_found", "The resource you were accessing could not be found.")
		return
	}
	switch r.Method {
	case http.MethodGet:
		write(w, http.StatusOK, map[string]any{"domain_record": a.Domains[d][i]})
	case http.MethodPut, http.MethodPatch:
		var rec Record
		if err := json.NewDecoder(r.Body).Decode(&rec); err != nil {
			fail(w, http.StatusUnprocessableEntity, "unprocessable_entity", "bad body")
			return
		}
		if rec.TTL != 0 && rec.TTL < MinTTL {
			fail(w, http.StatusUnprocessableEntity, "unprocessable_entity", fmt.Sprintf("TTL must be at least %d", MinTTL))
			return
		}
		cur := &a.Domains[d][i]
		if rec.TTL != 0 {
			cur.TTL = rec.TTL
		}
		if rec.Data != "" {
			cur.Data = rec.Data
		}
		write(w, http.StatusOK, map[string]any{"domain_record": *cur})
	case http.MethodDelete:
		a.Domains[d] = slices.Delete(a.Domains[d], i, i+1)
		w.WriteHeader(http.StatusNoContent)
	default:
		fail(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
	}
}
