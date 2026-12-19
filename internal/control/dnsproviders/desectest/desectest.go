// SPDX-License-Identifier: AGPL-3.0-only

// Package desectest is a stand-in for deSEC's REST API (desec.io/api/v1), as
// its documentation read on 2026-12-19 has it: domains with minimum_ttl, RRsets
// read one by one or in cursor pages of up to 500, an atomic bulk PATCH, token
// policies by domain, subname and type, perm_manage_tokens, and 429 with
// Retry-After per domain and per account (ADR 0143). Tests and e2e runs reach
// it instead of deSEC.
package desectest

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

// Policy is one token policy: nil fields match anything, as deSEC's default
// policy does. The most specific matching policy decides.
type Policy struct {
	Domain, Subname, Type *string
	Write                 bool
}

// Token is what a test token may do.
type Token struct {
	// ManageTokens is perm_manage_tokens: the token endpoints and the account.
	ManageTokens bool
	// Policies restrict the token. With none, it writes everywhere and may read
	// the account if it manages tokens; with any, it's restricted.
	Policies []Policy
	// ListDomains allows GET /domains/ for a restricted token. deSEC's
	// documentation doesn't say whether it does, so a test chooses.
	ListDomains bool
	// Account is the account the token belongs to.
	Account string
}

// RRSet is one RRset as deSEC holds it: records in presentation format.
type RRSet struct {
	Subname, Type string
	TTL           int
	Records       []string
}

// Domain is one domain of an account.
type Domain struct {
	Name       string
	MinimumTTL int
	Account    string
	RRSets     []RRSet
}

// API is the stand-in. Its fields are safe to change under Lock.
type API struct {
	mu      sync.Mutex
	Tokens  map[string]Token
	Domains map[string]*Domain
	// PageSize is how many items a page holds: 500, as deSEC's, unless a test's.
	PageSize int
	// Requests counts every request by account, to check Dockwell's budget.
	Requests map[string]int
	// Writes counts every bulk PATCH by domain.
	Writes map[string]int
	// throttled answers 429 until a time, by "domain:<name>" or "account:<id>".
	throttled map[string]time.Time
	// AfterPatch runs once a PATCH has applied, before its answer is written; a
	// test cuts the answer off there.
	AfterPatch func(domain string)
}

// Lock holds the stand-in still while a test changes its fields.
func (a *API) Lock() { a.mu.Lock() }

// Unlock lets it answer again.
func (a *API) Unlock() { a.mu.Unlock() }

// New serves token, which writes everywhere in its account, and the domains.
func New(token string, domains ...string) *API {
	a := &API{Tokens: map[string]Token{token: {Account: "acct-1"}}, Domains: map[string]*Domain{}, PageSize: 500, Requests: map[string]int{}, Writes: map[string]int{}, throttled: map[string]time.Time{}}
	for _, d := range domains {
		a.Domains[d] = &Domain{Name: d, MinimumTTL: 3600, Account: "acct-1", RRSets: []RRSet{{Subname: "", Type: "SOA", TTL: 3600, Records: []string{"get.desec.io. get.desec.io. 1 86400 3600 2419200 3600"}}, {Subname: "", Type: "NS", TTL: 3600, Records: []string{"ns1.desec.io.", "ns2.desec.org."}}}}
	}
	return a
}

// Throttle answers 429 with Retry-After for a domain's writes ("domain:x") or
// every request of an account ("account:x") until after has passed.
func (a *API) Throttle(scope string, after time.Duration) {
	a.Lock()
	defer a.Unlock()
	a.throttled[scope] = time.Now().Add(after)
}

// Put sets an RRset as an owner would by hand. Empty records delete it.
func (a *API) Put(domain, subname, typ string, ttl int, records ...string) {
	a.Lock()
	defer a.Unlock()
	d := a.Domains[domain]
	d.RRSets = slices.DeleteFunc(d.RRSets, func(r RRSet) bool { return r.Subname == subname && r.Type == typ })
	if len(records) > 0 {
		d.RRSets = append(d.RRSets, RRSet{Subname: subname, Type: typ, TTL: ttl, Records: slices.Clone(records)})
	}
}

// Get returns an RRset as deSEC holds it.
func (a *API) Get(domain, subname, typ string) (RRSet, bool) {
	a.Lock()
	defer a.Unlock()
	for _, r := range a.Domains[domain].RRSets {
		if r.Subname == subname && r.Type == typ {
			return r, true
		}
	}
	return RRSet{}, false
}

type wire struct {
	Subname string   `json:"subname"`
	Type    string   `json:"type"`
	TTL     *int     `json:"ttl,omitempty"`
	Records []string `json:"records"`
	Name    string   `json:"name,omitempty"`
	Domain  string   `json:"domain,omitempty"`
}

func write(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func fail(w http.ResponseWriter, status int, msg string) {
	write(w, status, map[string]string{"detail": msg})
}

func (a *API) restricted(t Token) bool { return len(t.Policies) > 0 }

// mayWrite applies deSEC's most specific matching policy.
func (t Token) mayWrite(domain, subname, typ string) bool {
	if len(t.Policies) == 0 {
		return true
	}
	best, score := false, -1
	for _, p := range t.Policies {
		s := 0
		for i, f := range []struct {
			want *string
			have string
		}{{p.Domain, domain}, {p.Subname, subname}, {p.Type, typ}} {
			if f.want == nil {
				continue
			}
			if *f.want != f.have {
				s = -1
				break
			}
			s += 1 << (2 - i)
		}
		if s > score {
			best, score = p.Write, s
		}
	}
	return best
}

func (a *API) throttle(w http.ResponseWriter, scope string) bool {
	until, ok := a.throttled[scope]
	if !ok || time.Now().After(until) {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(max(1, int(time.Until(until).Seconds()+0.5))))
	fail(w, http.StatusTooManyRequests, "Request was throttled.")
	return true
}

func (a *API) page(w http.ResponseWriter, r *http.Request, n int) (int, int, bool) {
	q := r.URL.Query()
	if !q.Has("cursor") {
		if n > a.PageSize {
			fail(w, http.StatusBadRequest, "Pagination required. Use the cursor query parameter.")
			return 0, 0, false
		}
		return 0, n, true
	}
	from, _ := strconv.Atoi(q.Get("cursor"))
	to := min(n, from+a.PageSize)
	if to < n {
		u := *r.URL
		q.Set("cursor", strconv.Itoa(to))
		u.RawQuery = q.Encode()
		w.Header().Add("Link", fmt.Sprintf("<http://%s%s>; rel=\"next\"", r.Host, u.String()))
	}
	return from, to, true
}

func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.Lock()
	defer a.Unlock()
	scheme, secret, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	tok, ok := a.Tokens[secret]
	if scheme != "Token" || !ok {
		fail(w, http.StatusUnauthorized, "Invalid token.")
		return
	}
	a.Requests[tok.Account]++
	if a.throttle(w, "account:"+tok.Account) {
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1")
	parts := strings.Split(strings.Trim(path, "/"), "/")
	switch {
	case path == "/auth/tokens/" && r.Method == http.MethodGet:
		if !tok.ManageTokens {
			fail(w, http.StatusForbidden, "You do not have permission to perform this action.")
			return
		}
		write(w, http.StatusOK, []map[string]any{{"id": "tok", "perm_manage_tokens": true}})
	case path == "/auth/account/" && r.Method == http.MethodGet:
		if !tok.ManageTokens || a.restricted(tok) {
			fail(w, http.StatusForbidden, "You do not have permission to perform this action.")
			return
		}
		write(w, http.StatusOK, map[string]any{"id": tok.Account, "email": tok.Account + "@example.org"})
	case path == "/domains/" && r.Method == http.MethodGet:
		if a.restricted(tok) && !tok.ListDomains {
			fail(w, http.StatusForbidden, "You do not have permission to perform this action.")
			return
		}
		var mine []map[string]any
		names := make([]string, 0, len(a.Domains))
		for n := range a.Domains {
			names = append(names, n)
		}
		slices.Sort(names)
		for _, n := range names {
			if d := a.Domains[n]; d.Account == tok.Account {
				mine = append(mine, map[string]any{"name": d.Name, "minimum_ttl": d.MinimumTTL})
			}
		}
		from, to, ok := a.page(w, r, len(mine))
		if ok {
			write(w, http.StatusOK, append([]map[string]any{}, mine[from:to]...))
		}
	case len(parts) >= 2 && parts[0] == "domains":
		d := a.Domains[parts[1]]
		if d == nil || d.Account != tok.Account {
			fail(w, http.StatusNotFound, "Not found.")
			return
		}
		a.domain(w, r, tok, d, parts[2:])
	default:
		fail(w, http.StatusNotFound, "Not found.")
	}
}

func (a *API) domain(w http.ResponseWriter, r *http.Request, tok Token, d *Domain, rest []string) {
	switch {
	case len(rest) == 0 && r.Method == http.MethodGet:
		if a.restricted(tok) && !tok.ListDomains {
			fail(w, http.StatusForbidden, "You do not have permission to perform this action.")
			return
		}
		write(w, http.StatusOK, map[string]any{"name": d.Name, "minimum_ttl": d.MinimumTTL})
	case len(rest) == 1 && rest[0] == "rrsets" && r.Method == http.MethodGet:
		q := r.URL.Query()
		var out []wire
		for _, s := range d.RRSets {
			if q.Has("subname") && s.Subname != q.Get("subname") || q.Has("type") && s.Type != q.Get("type") {
				continue
			}
			out = append(out, a.wire(d, s))
		}
		from, to, ok := a.page(w, r, len(out))
		if ok {
			write(w, http.StatusOK, append([]wire{}, out[from:to]...))
		}
	case len(rest) == 3 && rest[0] == "rrsets" && r.Method == http.MethodGet:
		sub, _ := url.PathUnescape(rest[1])
		if sub == "@" {
			sub = ""
		}
		for _, s := range d.RRSets {
			if s.Subname == sub && s.Type == rest[2] {
				write(w, http.StatusOK, a.wire(d, s))
				return
			}
		}
		fail(w, http.StatusNotFound, "Not found.")
	case len(rest) == 1 && rest[0] == "rrsets" && r.Method == http.MethodPatch:
		a.bulk(w, r, tok, d)
	default:
		fail(w, http.StatusMethodNotAllowed, "Method not allowed.")
	}
}

func (a *API) wire(d *Domain, s RRSet) wire {
	ttl := s.TTL
	name := d.Name + "."
	if s.Subname != "" {
		name = s.Subname + "." + name
	}
	return wire{Subname: s.Subname, Type: s.Type, TTL: &ttl, Records: slices.Clone(s.Records), Name: name, Domain: d.Name}
}

// bulk applies every part or none: deSEC's documentation says bulk operations
// are atomic, and a 400 names each part's errors in order.
func (a *API) bulk(w http.ResponseWriter, r *http.Request, tok Token, d *Domain) {
	if a.throttle(w, "domain:"+d.Name) {
		return
	}
	a.Writes[d.Name]++
	var parts []wire
	if err := json.NewDecoder(r.Body).Decode(&parts); err != nil {
		fail(w, http.StatusBadRequest, "JSON parse error.")
		return
	}
	errs := make([]map[string]any, len(parts))
	bad := false
	for i, p := range parts {
		errs[i] = map[string]any{}
		if !tok.mayWrite(d.Name, p.Subname, p.Type) {
			fail(w, http.StatusForbidden, "Insufficient token permissions.")
			return
		}
		if len(p.Records) == 0 {
			continue
		}
		if p.TTL == nil {
			if _, ok := a.find(d, p.Subname, p.Type); !ok {
				errs[i]["ttl"] = []string{"This field is required for new RRsets."}
				bad = true
			}
		} else if *p.TTL < d.MinimumTTL || *p.TTL > 86400 {
			errs[i]["ttl"] = []string{fmt.Sprintf("Ensure this value is greater than or equal to %d.", d.MinimumTTL)}
			bad = true
		}
		for _, rec := range p.Records {
			if p.Type == "TXT" && !strings.HasPrefix(rec, `"`) {
				errs[i]["records"] = []string{"TXT records must be quoted."}
				bad = true
			}
		}
	}
	if bad {
		write(w, http.StatusBadRequest, errs)
		return
	}
	for _, p := range parts {
		i, ok := a.find(d, p.Subname, p.Type)
		switch {
		case len(p.Records) == 0:
			if ok {
				d.RRSets = slices.Delete(d.RRSets, i, i+1)
			}
		case ok:
			d.RRSets[i].Records = slices.Clone(p.Records)
			if p.TTL != nil {
				d.RRSets[i].TTL = *p.TTL
			}
		default:
			d.RRSets = append(d.RRSets, RRSet{Subname: p.Subname, Type: p.Type, TTL: *p.TTL, Records: slices.Clone(p.Records)})
		}
	}
	if a.AfterPatch != nil {
		a.AfterPatch(d.Name)
	}
	var out []wire
	for _, p := range parts {
		if i, ok := a.find(d, p.Subname, p.Type); ok {
			out = append(out, a.wire(d, d.RRSets[i]))
		}
	}
	write(w, http.StatusOK, append([]wire{}, out...))
}

func (a *API) find(d *Domain, sub, typ string) (int, bool) {
	i := slices.IndexFunc(d.RRSets, func(s RRSet) bool { return s.Subname == sub && s.Type == typ })
	return i, i >= 0
}

// Str is a policy field, for a test's literal.
func Str(s string) *string { return &s }
