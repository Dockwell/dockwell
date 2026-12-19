// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// DeSECAPI is deSEC's REST API.
const DeSECAPI = "https://desec.io/api/v1"

// DesecNameservers are deSEC's fixed nameservers for every domain, for ADR
// 0138's picking by public delegation.
var DesecNameservers = []string{"ns1.desec.io", "ns2.desec.org"}

// desecUnknownMinTTL is the floor taken when a token can't read a domain's
// minimum_ttl: the larger of the values deSEC sets in practice, which deSEC
// accepts whatever the domain's own is.
const desecUnknownMinTTL = 3600

// DeSEC writes whole RRsets through deSEC's API: read, check and write under
// the leases, every tick's changes for a domain in one atomic bulk PATCH
// (ADR 0143, section 3). Its token stays on the control plane.
type DeSEC struct {
	g         gate
	id, token string
	zones     []string
	probeName func() string
}

var (
	_ Guarded       = (*DeSEC)(nil)
	_ zoneLister    = (*DeSEC)(nil)
	_ probingClient = (*DeSEC)(nil)
)

// NewDeSEC opens a deSEC connection's token.
func NewDeSEC(c Credentials, e Endpoint, b *Budget) (*DeSEC, error) {
	token := c.Spec.GetApiToken()
	if token == "" {
		return nil, errors.New("enter the deSEC API token")
	}
	d := &DeSEC{id: c.ID, token: token, zones: c.Spec.GetZones(), probeName: probeLabel}
	// Every deSEC request can overlap every other through the unknown-account
	// pool, which every known account's windows sum: one lane for all.
	d.g = gate{
		http: newRest(e, DeSECAPI, "deSEC", "Token "+token), budget: b, share: ShareOther, display: "deSEC",
		meter: meter{resolve: d.resolve, plan: d.plan, lane: "desec"},
	}
	return d, nil
}

// resolve is the token's account, asking deSEC first, through the gate, if
// it isn't known yet; discovery itself counts as an unknown account's.
func (d *DeSEC) resolve(ctx context.Context, r request) (string, error) {
	if r.discovery {
		return "", nil
	}
	return d.account(ctx)
}

// plan counts a deSEC request: in its account's windows once the token's
// account is known, otherwise in the unknown pool's, with room needed in every
// known account's, as the store holds them in this transaction. A write also
// counts in its domain's windows. deSEC's 429 doesn't say which limit it hit,
// so a write's holds its domain and its account both; any other's holds the
// account.
func (d *DeSEC) plan(ctx context.Context, tx *store.Tx, share Share, account string, r request) ([]store.QuotaLimit, []string, error) {
	count, err := desecLimitsTx(ctx, tx, account, r.zone, r.kind, share)
	if err != nil {
		return nil, nil, err
	}
	refused, err := desecAccountsTx(ctx, tx, account)
	if r.kind == desecWrite {
		refused = append(refused, desecDomainClass+r.zone)
	}
	return count, refused, err
}

// desecAccounts remembers, per token, the account deSEC says it's in, or
// that it won't say, for six hours, so each open doesn't ask again.
var desecAccountCache = struct {
	sync.Mutex
	m map[string]desecAccountSeen
}{m: map[string]desecAccountSeen{}}

type desecAccountSeen struct {
	account string
	at      time.Time
	keep    time.Duration
}

// account is the account scope this token counts in, or "" when the token
// can't read it (GET /auth/account/ is refused to restricted tokens and to
// tokens without perm_manage_tokens), so it counts in the unknown pool. The
// question itself goes through the gate as an unknown account's request, and
// a spent budget or a 429 for it stops the request that needed the answer.
func (d *DeSEC) account(ctx context.Context) (string, error) {
	key := tokenScope(d.token)
	desecAccountCache.Lock()
	seen, ok := desecAccountCache.m[key]
	desecAccountCache.Unlock()
	if ok && time.Since(seen.at) < seen.keep {
		return seen.account, nil
	}
	seen = desecAccountSeen{at: time.Now(), keep: 6 * time.Hour}
	a, err := d.g.send(ctx, request{method: http.MethodGet, path: "/auth/account/", kind: desecManage, discovery: true})
	switch {
	case errors.Is(err, ErrBudget), errors.Is(err, ErrBadToken), errors.Is(err, errUngated):
		return "", err
	case err != nil:
		// Unreachable for now: count as unknown, and ask again soon.
		seen.keep = time.Minute
	case a.status == http.StatusOK:
		var v struct {
			ID    string `json:"id"`
			Email string `json:"email"`
		}
		if json.Unmarshal(a.body, &v) == nil && cmpOr(v.ID, v.Email) != "" {
			sum := sha256.Sum256([]byte(cmpOr(v.ID, v.Email)))
			seen.account = hex.EncodeToString(sum[:12])
		}
	}
	desecAccountCache.Lock()
	desecAccountCache.m[key] = seen
	desecAccountCache.Unlock()
	return seen.account, nil
}

// send names a deSEC request for the gate, which counts and sends it.
func (d *DeSEC) send(ctx context.Context, kind desecKind, domain, method, path string, body any) (answer, error) {
	return d.g.send(ctx, request{method: method, path: path, body: body, zone: domain, kind: kind})
}

// FindZones lists every domain the token's account holds, or says deSEC
// won't list them for this token.
func (d *DeSEC) FindZones(ctx context.Context) ([]string, error) {
	listed, err := d.listDomains(ctx)
	if errors.Is(err, errListRefused) {
		return nil, ErrZonesUnlisted
	}
	names := make([]string, 0, len(listed))
	for _, x := range listed {
		names = append(names, x.Name)
	}
	slices.Sort(names)
	return names, err
}

// desecNext is the next page's URL from a Link header, or "".
var desecNext = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)

func next(h http.Header) string {
	for _, l := range h.Values("Link") {
		if m := desecNext.FindStringSubmatch(l); m != nil {
			return m[1]
		}
	}
	return ""
}

type desecDomain struct {
	Name       string `json:"name"`
	MinimumTTL int    `json:"minimum_ttl"`
}

func (d *DeSEC) zone(dom desecDomain) Zone {
	return Zone{ID: dom.Name, Name: dom.Name, MinTTL: dom.MinimumTTL, Nameservers: slices.Clone(DesecNameservers)}
}

// errListRefused is a token deSEC won't list domains for.
var errListRefused = errors.New("deSEC refused the domain list")

// Zones lists the connected domains the token reaches, with each one's
// minimum_ttl. deSEC doesn't say whether a token restricted by policies may
// list domains (GET /domains/); where it's refused, each named domain is read
// on its own, and where that's refused too, its RRsets are, with the larger
// floor deSEC sets taken for it.
func (d *DeSEC) Zones(ctx context.Context) ([]Zone, error) {
	// The list is kept for a few minutes, so drift's pass over a zone is one
	// request, as section 7's arithmetic has it.
	key := d.g.http.base + "\x00" + tokenScope(d.token) + "\x00" + strings.Join(d.zones, ",")
	desecZoneCache.Lock()
	seen, ok := desecZoneCache.m[key]
	desecZoneCache.Unlock()
	if ok && time.Since(seen.at) < desecZonesFor {
		return slices.Clone(seen.zones), nil
	}
	zones, err := d.zonesNow(ctx)
	if err == nil {
		desecZoneCache.Lock()
		desecZoneCache.m[key] = desecZonesSeen{zones: slices.Clone(zones), at: time.Now()}
		desecZoneCache.Unlock()
	}
	return zones, err
}

// desecZonesFor is how long a token's domain list is reused.
const desecZonesFor = 10 * time.Minute

var desecZoneCache = struct {
	sync.Mutex
	m map[string]desecZonesSeen
}{m: map[string]desecZonesSeen{}}

type desecZonesSeen struct {
	zones []Zone
	at    time.Time
}

func (d *DeSEC) zonesNow(ctx context.Context) ([]Zone, error) {
	listed, err := d.listDomains(ctx)
	if errors.Is(err, errListRefused) {
		return d.namedDomains(ctx)
	}
	if err != nil {
		return nil, err
	}
	var out []Zone
	for _, name := range d.zones {
		i := slices.IndexFunc(listed, func(x desecDomain) bool { return x.Name == name })
		if i < 0 {
			return nil, fmt.Errorf("the deSEC token doesn't reach %s. Dockwell can't write its records. Check the domain is in this deSEC account", name)
		}
		out = append(out, d.zone(listed[i]))
	}
	return out, nil
}

func (d *DeSEC) listDomains(ctx context.Context) ([]desecDomain, error) {
	var out []desecDomain
	page := "/domains/?cursor="
	for page != "" {
		a, err := d.send(ctx, desecRead, "", http.MethodGet, page, nil)
		if err != nil {
			return nil, err
		}
		if a.status == http.StatusForbidden {
			return nil, errListRefused
		}
		if a.status != http.StatusOK {
			return nil, fmt.Errorf("deSEC answered %d listing domains: %s", a.status, detail(a.body))
		}
		var doms []desecDomain
		if err := json.Unmarshal(a.body, &doms); err != nil {
			return nil, fmt.Errorf("deSEC's domain list didn't read: %w", err)
		}
		out = append(out, doms...)
		page = next(a.header)
	}
	return out, nil
}

func (d *DeSEC) namedDomains(ctx context.Context) ([]Zone, error) {
	var out []Zone
	for _, name := range d.zones {
		a, err := d.send(ctx, desecRead, "", http.MethodGet, "/domains/"+url.PathEscape(name)+"/", nil)
		if err != nil {
			return nil, err
		}
		switch a.status {
		case http.StatusOK:
			var dom desecDomain
			if err := json.Unmarshal(a.body, &dom); err != nil || dom.Name != name {
				return nil, fmt.Errorf("deSEC's answer for %s didn't read. Check the domain name", name)
			}
			out = append(out, d.zone(dom))
			continue
		case http.StatusForbidden:
		case http.StatusNotFound:
			return nil, fmt.Errorf("deSEC has no domain %s in this account. Dockwell can't write its records. Check the name", name)
		default:
			return nil, fmt.Errorf("deSEC answered %d for %s: %s", a.status, name, detail(a.body))
		}
		z := d.zone(desecDomain{Name: name, MinimumTTL: desecUnknownMinTTL})
		if _, err := d.Read(ctx, z, name, "SOA"); err != nil {
			return nil, err
		}
		out = append(out, z)
	}
	return out, nil
}

type desecRRSet struct {
	Subname string   `json:"subname"`
	Type    string   `json:"type"`
	TTL     int      `json:"ttl,omitempty"`
	Records []string `json:"records"`
}

func subname(z Zone, name string) string {
	if name == z.Name {
		return ""
	}
	return strings.TrimSuffix(name, "."+z.Name)
}

func (d *DeSEC) owns(z Zone) bool { return z.ID == z.Name && slices.Contains(d.zones, z.Name) }

// set reads deSEC's RRset into Identity's canonical form.
func desecSet(z Zone, r desecRRSet) (RRSet, error) {
	name := z.Name
	if r.Subname != "" {
		name = r.Subname + "." + z.Name
	}
	s := RRSet{Name: strings.ToLower(name), Type: r.Type, TTL: r.TTL}
	for _, v := range r.Records {
		switch r.Type {
		case "A", "AAAA":
			if c := canonicalAddress(r.Type, v); c != "" {
				v = c
			}
		case "CNAME":
			v = strings.TrimSuffix(strings.ToLower(v), ".")
		case "TXT":
			parts, err := unquoteTXT(v)
			if err != nil {
				return s, err
			}
			v = joinTXT(parts)
		}
		s.Values = append(s.Values, v)
	}
	slices.Sort(s.Values)
	return s, nil
}

// Read returns deSEC's RRset at one name and type.
func (d *DeSEC) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	s := RRSet{Name: name, Type: typ}
	if !d.owns(z) || !dnsprovider.Covers(z.Name, name) {
		return s, fmt.Errorf("%s %s: %w", name, typ, ErrNotOurs)
	}
	sub := cmpOr(subname(z, name), "@")
	a, err := d.send(ctx, desecRead, z.Name, http.MethodGet, "/domains/"+url.PathEscape(z.Name)+"/rrsets/"+url.PathEscape(sub)+"/"+typ+"/", nil)
	if err != nil {
		return s, err
	}
	switch a.status {
	case http.StatusNotFound:
		return s, nil
	case http.StatusOK:
	default:
		return s, fmt.Errorf("deSEC answered %d reading %s %s: %s", a.status, name, typ, detail(a.body))
	}
	var r desecRRSet
	if err := json.Unmarshal(a.body, &r); err != nil {
		return s, fmt.Errorf("deSEC's RRset for %s didn't read: %w", name, err)
	}
	return desecSet(z, r)
}

// ReadNames reads each name's RRsets in one filtered listing.
func (d *DeSEC) ReadNames(ctx context.Context, z Zone, names []string) ([]RRSet, error) {
	var out []RRSet
	for _, name := range names {
		sets, err := d.list(ctx, z, "subname="+url.QueryEscape(subname(z, name)))
		if err != nil {
			return nil, err
		}
		for _, typ := range []string{"A", "AAAA", "CNAME"} {
			s := RRSet{Name: name, Type: typ}
			if i := slices.IndexFunc(sets, func(x RRSet) bool { return x.Type == typ }); i >= 0 {
				s = sets[i]
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// ReadZone reads every RRset of a domain in one listing, as drift does.
func (d *DeSEC) ReadZone(ctx context.Context, z Zone) ([]RRSet, error) { return d.list(ctx, z, "") }

func (d *DeSEC) list(ctx context.Context, z Zone, filter string) ([]RRSet, error) {
	if !d.owns(z) {
		return nil, fmt.Errorf("%s: %w", z.Name, ErrNotOurs)
	}
	page := "/domains/" + url.PathEscape(z.Name) + "/rrsets/?cursor="
	if filter != "" {
		page += "&" + filter
	}
	var out []RRSet
	for page != "" {
		a, err := d.send(ctx, desecRead, z.Name, http.MethodGet, page, nil)
		if err != nil {
			return nil, err
		}
		if a.status != http.StatusOK {
			return nil, fmt.Errorf("deSEC answered %d listing %s's records: %s", a.status, z.Name, detail(a.body))
		}
		var rs []desecRRSet
		if err := json.Unmarshal(a.body, &rs); err != nil {
			return nil, fmt.Errorf("deSEC's records for %s didn't read: %w", z.Name, err)
		}
		for _, r := range rs {
			s, err := desecSet(z, r)
			if err != nil {
				return nil, err
			}
			out = append(out, s)
		}
		page = next(a.header)
	}
	return out, nil
}

// Create adds want to its RRset only if it's still expect.
func (d *DeSEC) Create(ctx context.Context, z Zone, want Identity, expect RRSet) (Identity, error) {
	return want, d.Apply(ctx, z, []Change{{Operation: AddValue, Identity: want, Expect: expect}})
}

// SetTTL changes the RRset's TTL only if it's still expect.
func (d *DeSEC) SetTTL(ctx context.Context, z Zone, id Identity, ttl int, expect RRSet) (Identity, error) {
	err := d.Apply(ctx, z, []Change{{Operation: SetLifetime, Identity: id, Expect: expect, TTL: ttl}})
	if err == nil {
		id.TTL = ttl
	}
	return id, err
}

// Delete removes id only if the RRset is still expect.
func (d *DeSEC) Delete(ctx context.Context, z Zone, id Identity, expect RRSet, keepOne bool) error {
	return d.Apply(ctx, z, []Change{{Operation: RemoveValue, Identity: id, Expect: expect, KeepOne: keepOne}})
}

// Apply reads each RRset again under the caller's leases, compares it with
// what the change was planned from, and only then sends one bulk PATCH, which
// deSEC applies whole or not at all. A create's marker goes in the same PATCH.
func (d *DeSEC) Apply(ctx context.Context, z Zone, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	if !d.owns(z) {
		return fmt.Errorf("%s: %w", z.Name, ErrNotOurs)
	}
	if err := checkChanges(dnsprovider.DeSEC, z, changes); err != nil {
		return err
	}
	live := map[changeKey]RRSet{}
	for idx := range changes {
		id := changes[idx].Identity
		k := changeKey{id.Name, id.Type}
		if _, ok := live[k]; ok {
			continue
		}
		s, err := d.Read(ctx, z, id.Name, id.Type)
		if err != nil {
			return err
		}
		live[k] = s
	}
	after, ttl, err := planSets(changes, live)
	if err != nil {
		return err
	}
	body := make([]desecRRSet, 0, len(after))
	for k, values := range after {
		r := desecRRSet{Subname: subname(z, k.name), Type: k.typ, Records: []string{}}
		if len(values) > 0 {
			r.TTL = ttl[k]
			for _, v := range values {
				if k.typ == "TXT" {
					v = quoteTXT(splitTXT(v))
				}
				r.Records = append(r.Records, v)
			}
		}
		body = append(body, r)
	}
	slices.SortFunc(body, func(a, b desecRRSet) int { return strings.Compare(a.Subname+" "+a.Type, b.Subname+" "+b.Type) })
	a, err := d.send(ctx, desecWrite, z.Name, http.MethodPatch, "/domains/"+url.PathEscape(z.Name)+"/rrsets/", body)
	if err != nil {
		return err
	}
	switch a.status {
	case http.StatusOK, http.StatusNoContent:
		return nil
	case http.StatusForbidden:
		return fmt.Errorf("%w for %s at deSEC: the token's policy doesn't allow it (%s). Records stay as they were. Allow the token to write A, AAAA and TXT records in %s", ErrRefused, z.Name, detail(a.body), z.Name)
	case http.StatusBadRequest, http.StatusConflict, http.StatusNotFound:
		return fmt.Errorf("%w for %s at deSEC (%d: %s). Records stay as they were. Check the domain at deSEC", ErrRefused, z.Name, a.status, detail(a.body))
	default:
		// A server error may or may not have landed. Never read it as refused.
		return fmt.Errorf("deSEC answered %d writing %s's records, so Dockwell can't tell whether they changed. It checks again on the next tick", a.status, z.Name)
	}
}

// probe is a TXT probe at name, written and deleted through Apply.
func (d *DeSEC) withProbe(label string) Guarded {
	c := *d
	c.probeName = func() string { return label }
	return &c
}

func (d *DeSEC) nextProbe() string { return d.probeName() }

func (d *DeSEC) probeTypes() []string { return []string{"TXT"} }

// Check proves what section 4's deSEC row says: no token management, a read
// per domain, and a TXT write below each domain, deleted at once. A and AAAA
// writes stay unknown: policies grant by type, and deSEC lets no token
// without perm_manage_tokens read its policies.
func (d *DeSEC) Check(ctx context.Context, zones []Zone) ScopeResult {
	var result ScopeResult
	manage := Lacks
	a, err := d.send(ctx, desecManage, "", http.MethodGet, "/auth/tokens/", nil)
	if err != nil {
		result.Err = err
		return result
	}
	switch a.status {
	case http.StatusForbidden:
	case http.StatusOK:
		manage = Has
	default:
		manage = Unknown
	}
	result.Checks = append(result.Checks, Scope{Zone: "", Type: TokenScopeType, Operation: TokenScopeManage, NameScope: TokenScopeAccount, State: manage})
	for _, z := range zones {
		if _, err := d.list(ctx, z, "type=SOA"); err != nil {
			result.Err = err
			return result
		}
		probe := Identity{Kind: dnsprovider.DeSEC, ZoneID: z.ID, Name: d.probeName() + "." + z.Name, Type: "TXT", Value: "dockwell-check", TTL: max(60, z.MinTTL)}
		write, err := probeWrite(ctx, d, z, probe)
		if err != nil {
			result.Err = err
			return result
		}
		for _, typ := range []string{"A", "AAAA", "TXT"} {
			result.Checks = append(result.Checks, Scope{z.Name, typ, "read", "apex", Has})
		}
		result.Checks = append(result.Checks,
			Scope{z.Name, "TXT", "add", "random", write}, Scope{z.Name, "TXT", "delete", "random", write},
			Scope{z.Name, "A", "add", HostScope, Unknown}, Scope{z.Name, "AAAA", "add", HostScope, Unknown}, Scope{z.Name, "TXT", "add", HostScope, Unknown})
	}
	return result
}

// probeWrite writes a TXT at a fresh name through the guard and deletes that
// identity at once. A refusal is Lacks; nothing else is at the name, so the
// delete can't touch an owner's record.
func probeWrite(ctx context.Context, g Guarded, z Zone, probe Identity) (Have, error) {
	got, err := g.Create(ctx, z, probe, RRSet{Name: probe.Name, Type: probe.Type})
	if errors.Is(err, ErrRefused) {
		return Lacks, nil
	}
	if err != nil {
		return Unknown, fmt.Errorf("the check's TXT record at %s may have been written, and Dockwell couldn't confirm it. Check again to clean it up: %w", probe.Name, err)
	}
	live, err := g.Read(ctx, z, probe.Name, probe.Type)
	if err != nil {
		return Unknown, err
	}
	got, ok := found(got, live)
	if !ok {
		return Unknown, fmt.Errorf("the check's TXT record at %s didn't read back. Dockwell can't confirm the token's rights. Check again", probe.Name)
	}
	if err := g.Delete(ctx, z, got, live, false); err != nil {
		return Unknown, fmt.Errorf("the check's TXT record at %s couldn't be deleted. Remove it at the provider: %w", probe.Name, err)
	}
	return Has, nil
}

// TXT values in deSEC's presentation format: each string quoted, its escapes
// (\" \\ \DDD) kept exactly as deSEC wrote them. A value is never decoded:
// an owner's string goes back to deSEC byte for byte as deSEC gave it, and a
// value Dockwell writes needs no escape (txtSafe), so it reads the same both
// ways.
func quoteTXT(parts []string) string {
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = `"` + p + `"`
	}
	return strings.Join(quoted, " ")
}

func unquoteTXT(s string) ([]string, error) {
	var parts []string
	s = strings.TrimSpace(s)
	for s != "" {
		if s[0] != '"' {
			// An unquoted word is one string, as zone files allow.
			word, rest, _ := strings.Cut(s, " ")
			parts = append(parts, word)
			s = strings.TrimSpace(rest)
			continue
		}
		i := 1
		for ; i < len(s) && s[i] != '"'; i++ {
			if s[i] == '\\' {
				i++ // the escaped octet, or the first digit of \DDD
			}
		}
		if i >= len(s) {
			return nil, errors.New("deSEC returned a TXT record that doesn't read")
		}
		parts = append(parts, s[1:i])
		s = strings.TrimSpace(s[i+1:])
	}
	return parts, nil
}

// txtSafe says whether a value Dockwell writes needs no escape in a TXT
// string: printable ASCII without a quote or a backslash, as a challenge's or
// a marker's is.
func txtSafe(v string) bool {
	for i := range len(v) {
		if c := v[i]; c < 0x20 || c > 0x7e || c == '"' || c == '\\' {
			return false
		}
	}
	return v != "" && !strings.HasPrefix(v, txtParts)
}

// joinTXT and splitTXT write a TXT's strings as Identity's value, as RFC
// 2136's client does: one string as itself, several as their JSON.
func joinTXT(parts []string) string {
	if len(parts) == 1 && !strings.HasPrefix(parts[0], txtParts) {
		return parts[0]
	}
	b, _ := json.Marshal(parts)
	return txtParts + string(b)
}

func splitTXT(v string) []string {
	if data, ok := strings.CutPrefix(v, txtParts); ok {
		var parts []string
		if json.Unmarshal([]byte(data), &parts) == nil {
			return parts
		}
	}
	return []string{v}
}
