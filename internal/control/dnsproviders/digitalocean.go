// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// DigitalOceanAPI is DigitalOcean's API.
const DigitalOceanAPI = "https://api.digitalocean.com/v2"

// DigitalOceanNameservers are DigitalOcean's fixed nameservers for every
// domain, for ADR 0138's picking by public delegation.
var DigitalOceanNameservers = []string{"ns1.digitalocean.com", "ns2.digitalocean.com", "ns3.digitalocean.com"}

// doMinTTL is the smallest TTL DigitalOcean takes for a record, as ADR 0143
// has it; its API reference states none, and the fake pins this one.
const doMinTTL = 30

// DigitalOcean writes records one by one, by ID: under the leases it reads
// each set again, compares values, TTLs and record IDs, then creates, updates
// or deletes in order (ADR 0143, section 3). It has no atomic multi-record
// write, so it writes no create marker: a create whose answer is lost is held
// as unsure.
type DigitalOcean struct {
	g         gate
	id, token string
	zones     []string
	probeName func() string
}

var (
	_ Guarded       = (*DigitalOcean)(nil)
	_ Creator       = (*DigitalOcean)(nil)
	_ zoneLister    = (*DigitalOcean)(nil)
	_ probingClient = (*DigitalOcean)(nil)
	_ markerless    = (*DigitalOcean)(nil)
)

// NewDigitalOcean opens a DigitalOcean connection's token.
func NewDigitalOcean(c Credentials, e Endpoint, b *Budget) (*DigitalOcean, error) {
	token := c.Spec.GetApiToken()
	if token == "" {
		return nil, errors.New("enter the DigitalOcean API token")
	}
	d := &DigitalOcean{id: c.ID, token: token, zones: c.Spec.GetZones(), probeName: probeLabel}
	scope := tokenScope(token)
	d.g = gate{
		http: newRest(e, DigitalOceanAPI, "DigitalOcean", "Bearer "+token), budget: b, share: ShareOther, display: "DigitalOcean",
		// DigitalOcean counts every request of a token alike, and its 429 holds
		// the token: one lane per token.
		meter: meter{lane: doTokenClass + scope, plan: func(context.Context, *store.Tx, Share, string, request) ([]store.QuotaLimit, []string, error) {
			return doLimits(scope), []string{doTokenClass + scope}, nil
		}},
	}
	return d, nil
}

func (d *DigitalOcean) noCreateMarker() {}

// send names a DigitalOcean request for the gate, which counts and sends it.
func (d *DigitalOcean) send(ctx context.Context, zone, method, path string, body any) (answer, error) {
	return d.g.send(ctx, request{method: method, path: path, body: body, zone: zone})
}

// FindZones lists every domain the token reaches.
func (d *DigitalOcean) FindZones(ctx context.Context) ([]string, error) {
	all := *d
	all.zones = nil
	var names []string
	page := "/domains?per_page=200&page=1"
	for page != "" {
		a, err := all.send(ctx, "", http.MethodGet, page, nil)
		if err != nil {
			return nil, err
		}
		if a.status != http.StatusOK {
			return nil, fmt.Errorf("DigitalOcean answered %d listing domains: %s. Give the token domain read", a.status, detail(a.body))
		}
		var v struct {
			Domains []struct {
				Name string `json:"name"`
			} `json:"domains"`
			Links doLinks `json:"links"`
		}
		if err := json.Unmarshal(a.body, &v); err != nil {
			return nil, err
		}
		for _, x := range v.Domains {
			names = append(names, strings.ToLower(x.Name))
		}
		page = v.Links.Pages.Next
	}
	slices.Sort(names)
	return names, nil
}

type doLinks struct {
	Pages struct {
		Next string `json:"next"`
	} `json:"pages"`
}

// Zones lists the connected domains the token reaches, in pages of 200.
func (d *DigitalOcean) Zones(ctx context.Context) ([]Zone, error) {
	var listed []string
	page := "/domains?per_page=200&page=1"
	for page != "" {
		a, err := d.send(ctx, "", http.MethodGet, page, nil)
		if err != nil {
			return nil, err
		}
		if a.status == http.StatusForbidden {
			return nil, errors.New("the DigitalOcean token can't read domains. Dockwell can't find its zones. Give the token domain read")
		}
		if a.status != http.StatusOK {
			return nil, fmt.Errorf("DigitalOcean answered %d listing domains: %s", a.status, detail(a.body))
		}
		var v struct {
			Domains []struct {
				Name string `json:"name"`
			} `json:"domains"`
			Links doLinks `json:"links"`
		}
		if err := json.Unmarshal(a.body, &v); err != nil {
			return nil, fmt.Errorf("DigitalOcean's domain list didn't read: %w", err)
		}
		for _, x := range v.Domains {
			listed = append(listed, strings.ToLower(x.Name))
		}
		page = v.Links.Pages.Next
	}
	var out []Zone
	for _, name := range d.zones {
		if !slices.Contains(listed, name) {
			return nil, fmt.Errorf("the DigitalOcean token doesn't reach %s. Dockwell can't write its records. Check the domain is in this DigitalOcean team", name)
		}
		out = append(out, Zone{ID: name, Name: name, MinTTL: doMinTTL, Nameservers: slices.Clone(DigitalOceanNameservers)})
	}
	return out, nil
}

type doRecord struct {
	ID   int64  `json:"id,omitempty"`
	Type string `json:"type"`
	Name string `json:"name"`
	Data string `json:"data"`
	TTL  int    `json:"ttl"`
}

func (d *DigitalOcean) owns(z Zone) bool { return z.ID == z.Name && slices.Contains(d.zones, z.Name) }

func doName(z Zone, name string) string { return cmpOr(subname(z, name), "@") }

// records reads every record a filter selects, page by page.
func (d *DigitalOcean) records(ctx context.Context, z Zone, query url.Values) ([]doRecord, error) {
	if !d.owns(z) {
		return nil, fmt.Errorf("%s: %w", z.Name, ErrNotOurs)
	}
	query.Set("per_page", "200")
	query.Set("page", "1")
	page := "/domains/" + url.PathEscape(z.Name) + "/records?" + query.Encode()
	var out []doRecord
	for page != "" {
		a, err := d.send(ctx, z.Name, http.MethodGet, page, nil)
		if err != nil {
			return nil, err
		}
		if a.status != http.StatusOK {
			return nil, fmt.Errorf("DigitalOcean answered %d reading %s's records: %s", a.status, z.Name, detail(a.body))
		}
		var v struct {
			Records []doRecord `json:"domain_records"`
			Links   doLinks    `json:"links"`
		}
		if err := json.Unmarshal(a.body, &v); err != nil {
			return nil, fmt.Errorf("DigitalOcean's records for %s didn't read: %w", z.Name, err)
		}
		out = append(out, v.Records...)
		page = v.Links.Pages.Next
	}
	return out, nil
}

// sets groups records into RRSets as Identity has them. Records of one set
// whose TTLs differ read as TTL -1, which no identity holds.
func doSets(z Zone, rs []doRecord) map[changeKey]RRSet {
	out := map[changeKey]RRSet{}
	for _, r := range rs {
		name := z.Name
		if r.Name != "@" && r.Name != "" {
			name = strings.ToLower(r.Name) + "." + z.Name
		}
		k := changeKey{name, r.Type}
		s, seen := out[k]
		if !seen {
			s = RRSet{Name: name, Type: r.Type, TTL: r.TTL, IDs: map[string]string{}}
		} else if s.TTL != r.TTL {
			s.TTL = -1
		}
		v := r.Data
		switch r.Type {
		case "A", "AAAA":
			v = cmpOr(canonicalAddress(r.Type, v), v)
		case "CNAME":
			v = strings.TrimSuffix(strings.ToLower(v), ".")
			if v == "@" {
				v = z.Name
			}
		}
		s.Values = append(s.Values, v)
		if _, dup := s.IDs[v]; !dup {
			s.IDs[v] = strconv.FormatInt(r.ID, 10)
		} else {
			// Two records with one value: neither is told apart, so neither holds.
			s.IDs[v] = "?"
		}
		out[k] = s
	}
	for k, s := range out {
		slices.Sort(s.Values)
		out[k] = s
	}
	return out
}

// Read returns the records at one name and type, with their IDs.
func (d *DigitalOcean) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	s := RRSet{Name: name, Type: typ}
	if !dnsprovider.Covers(z.Name, name) {
		return s, fmt.Errorf("%s %s: %w", name, typ, ErrNotOurs)
	}
	rs, err := d.records(ctx, z, url.Values{"name": {name}, "type": {typ}})
	if err != nil {
		return s, err
	}
	if got, ok := doSets(z, rs)[changeKey{name, typ}]; ok {
		return got, nil
	}
	return s, nil
}

// ReadNames reads each name's records in one filtered listing.
func (d *DigitalOcean) ReadNames(ctx context.Context, z Zone, names []string) ([]RRSet, error) {
	var out []RRSet
	for _, name := range names {
		rs, err := d.records(ctx, z, url.Values{"name": {name}})
		if err != nil {
			return nil, err
		}
		sets := doSets(z, rs)
		for _, typ := range []string{"A", "AAAA", "CNAME"} {
			s, ok := sets[changeKey{name, typ}]
			if !ok {
				s = RRSet{Name: name, Type: typ}
			}
			out = append(out, s)
		}
	}
	return out, nil
}

// ReadZone reads every record of a domain, as drift does.
func (d *DigitalOcean) ReadZone(ctx context.Context, z Zone) ([]RRSet, error) {
	rs, err := d.records(ctx, z, url.Values{})
	if err != nil {
		return nil, err
	}
	var out []RRSet
	for _, s := range doSets(z, rs) {
		out = append(out, s)
	}
	return out, nil
}

// Create adds want only if its set is still expect, and returns it with the
// record ID DigitalOcean gave it.
func (d *DigitalOcean) Create(ctx context.Context, z Zone, want Identity, expect RRSet) (Identity, error) {
	landed, err := d.ApplyCreated(ctx, z, []Change{{Operation: AddValue, Identity: want, Expect: expect}})
	want.ProviderID = landed[want.Key()]
	return want, err
}

// SetTTL changes every record of the set only if it's still expect.
func (d *DigitalOcean) SetTTL(ctx context.Context, z Zone, id Identity, ttl int, expect RRSet) (Identity, error) {
	_, err := d.ApplyCreated(ctx, z, []Change{{Operation: SetLifetime, Identity: id, Expect: expect, TTL: ttl}})
	if err == nil {
		id.TTL = ttl
	}
	return id, err
}

// Delete removes id by its record ID only if the set is still expect.
func (d *DigitalOcean) Delete(ctx context.Context, z Zone, id Identity, expect RRSet, keepOne bool) error {
	_, err := d.ApplyCreated(ctx, z, []Change{{Operation: RemoveValue, Identity: id, Expect: expect, KeepOne: keepOne}})
	return err
}

// Apply is ApplyCreated without the IDs.
func (d *DigitalOcean) Apply(ctx context.Context, z Zone, changes []Change) error {
	_, err := d.ApplyCreated(ctx, z, changes)
	return err
}

// errLanded is a write that failed after others of the same batch landed:
// never a refusal, as the landed ones are kept.
var errLanded = errors.New("DigitalOcean took some of the changes, then stopped. Dockwell keeps those it confirmed, and checks the rest again")

// ApplyCreated reads each set again under the caller's leases, compares it
// with what the changes were planned from, values, TTLs and record IDs, and
// then writes one record at a time. It says which changes landed, with each
// created record's ID, by the identity's Key; a write after one that landed
// never fails as a refusal.
func (d *DigitalOcean) ApplyCreated(ctx context.Context, z Zone, changes []Change) (map[string]string, error) {
	landed := map[string]string{}
	if len(changes) == 0 {
		return landed, nil
	}
	if !d.owns(z) {
		return landed, fmt.Errorf("%s: %w", z.Name, ErrNotOurs)
	}
	if err := checkChanges(dnsprovider.DigitalOcean, z, changes); err != nil {
		return landed, err
	}
	var work []Change
	live := map[changeKey]RRSet{}
	for idx := range changes {
		ch := changes[idx]
		// A marker proves nothing where the writes aren't one request.
		if isMarker(ch.Identity) {
			continue
		}
		work = append(work, ch)
		k := changeKey{ch.Identity.Name, ch.Identity.Type}
		if _, ok := live[k]; ok {
			continue
		}
		s, err := d.Read(ctx, z, k.name, k.typ)
		if err != nil {
			return landed, err
		}
		live[k] = s
	}
	if _, _, err := planSets(work, live); err != nil {
		return landed, err
	}
	fail := func(err error) (map[string]string, error) {
		if len(landed) > 0 && (errors.Is(err, ErrRefused) || errors.Is(err, ErrBudget)) {
			return landed, fmt.Errorf("%w: %v", errLanded, err) //nolint:errorlint // what landed is kept, so the rest isn't a refusal
		}
		return landed, err
	}
	base := "/domains/" + url.PathEscape(z.Name) + "/records"
	for idx := range work {
		ch := work[idx]
		id := ch.Identity
		k := changeKey{id.Name, id.Type}
		switch ch.Operation {
		case AddValue:
			a, err := d.send(ctx, z.Name, http.MethodPost, base, doRecord{Type: id.Type, Name: doName(z, id.Name), Data: id.Value, TTL: id.TTL})
			if err != nil {
				return fail(err)
			}
			if a.status != http.StatusCreated {
				return fail(d.refused(a, z, "add", id))
			}
			var v struct {
				Record doRecord `json:"domain_record"`
			}
			if err := json.Unmarshal(a.body, &v); err != nil || v.Record.ID == 0 {
				return landed, fmt.Errorf("DigitalOcean's answer for %s didn't say the new record's ID, so Dockwell can't tell whether it made it", id.Name)
			}
			landed[id.Key()] = strconv.FormatInt(v.Record.ID, 10)
		case RemoveValue:
			rid := live[k].IDs[id.Value]
			if rid == "" || rid != id.ProviderID {
				return landed, id.notOurs()
			}
			a, err := d.send(ctx, z.Name, http.MethodDelete, base+"/"+rid, nil)
			if err != nil {
				return fail(err)
			}
			if a.status != http.StatusNoContent && a.status != http.StatusNotFound {
				return fail(d.refused(a, z, "delete", id))
			}
			landed[id.Key()] = ""
		case SetLifetime:
			for _, v := range live[k].Values {
				rid := live[k].IDs[v]
				a, err := d.send(ctx, z.Name, http.MethodPut, base+"/"+rid, doRecord{Type: id.Type, Name: doName(z, id.Name), Data: v, TTL: ch.TTL})
				if err != nil {
					return fail(err)
				}
				if a.status != http.StatusOK {
					return fail(d.refused(a, z, "update", id))
				}
			}
			landed[id.Key()] = id.ProviderID
		default:
			return landed, id.notOurs()
		}
	}
	return landed, nil
}

func (d *DigitalOcean) refused(a answer, z Zone, verb string, id Identity) error {
	switch a.status {
	case http.StatusForbidden:
		return fmt.Errorf("%w: DigitalOcean's token may not %s records in %s (%s). Records stay as they were. Give the token domain update", ErrRefused, verb, z.Name, detail(a.body))
	case http.StatusBadRequest, http.StatusUnprocessableEntity, http.StatusNotFound:
		return fmt.Errorf("%w: DigitalOcean refused the %s record for %s (%d: %s). Records stay as they were. Check the domain at DigitalOcean", ErrRefused, id.Type, id.Name, a.status, detail(a.body))
	default:
		return fmt.Errorf("DigitalOcean answered %d writing %s, so Dockwell can't tell whether it changed. It checks again on the next tick", a.status, id.Name)
	}
}

func (d *DigitalOcean) withProbe(label string) Guarded {
	c := *d
	c.probeName = func() string { return label }
	return &c
}

func (d *DigitalOcean) nextProbe() string { return d.probeName() }

func (d *DigitalOcean) probeTypes() []string { return []string{"TXT"} }

// Check proves section 4's DigitalOcean row: the domain list and one records
// page per domain, and a TXT at a fresh name created, its TTL updated, and
// deleted at once. DigitalOcean's scopes don't tell record types or names
// apart, so each right proven by the TXT holds for A and AAAA too, as its
// documentation has it. DigitalOcean has no API that makes tokens.
func (d *DigitalOcean) Check(ctx context.Context, zones []Zone) ScopeResult {
	var result ScopeResult
	result.Checks = append(result.Checks, Scope{Zone: "", Type: TokenScopeType, Operation: TokenScopeManage, NameScope: TokenScopeAccount, State: Lacks})
	for _, z := range zones {
		if _, err := d.records(ctx, z, url.Values{"type": {"SOA"}}); err != nil {
			result.Err = err
			return result
		}
		probe := Identity{Kind: dnsprovider.DigitalOcean, ZoneID: z.ID, Name: d.probeName() + "." + z.Name, Type: "TXT", Value: "dockwell-check", TTL: max(60, z.MinTTL)}
		add, update, del, err := d.probe(ctx, z, probe)
		if err != nil {
			result.Err = err
			return result
		}
		for _, typ := range []string{"A", "AAAA", "TXT"} {
			result.Checks = append(result.Checks,
				Scope{z.Name, typ, "read", "apex", Has},
				Scope{z.Name, typ, "add", "random", add}, Scope{z.Name, typ, "add", HostScope, add},
				Scope{z.Name, typ, "update", HostScope, update}, Scope{z.Name, typ, "delete", "random", del})
		}
	}
	return result
}

func (d *DigitalOcean) probe(ctx context.Context, z Zone, probe Identity) (add, update, del Have, err error) {
	// A delete and an update of a record that can't exist change nothing: a
	// 403 says the token lacks that scope, a 404 that it has it, as
	// DigitalOcean checks a token's scope before the record (the fake pins it).
	// Without delete, nothing is written that couldn't be removed.
	noop := func(method string) (Have, error) {
		a, err := d.send(ctx, z.Name, method, "/domains/"+url.PathEscape(z.Name)+"/records/0", doRecord{Type: "TXT", Name: "@", Data: "dockwell-check", TTL: probe.TTL})
		switch {
		case err != nil:
			return Unknown, err
		case a.status == http.StatusForbidden:
			return Lacks, nil
		case a.status == http.StatusNotFound:
			return Has, nil
		}
		return Unknown, nil
	}
	if del, err = noop(http.MethodDelete); err != nil || del != Has {
		return Unknown, Unknown, del, err
	}
	if update, err = noop(http.MethodPut); err != nil {
		return Unknown, Unknown, del, err
	}
	got, err := d.Create(ctx, z, probe, RRSet{Name: probe.Name, Type: probe.Type})
	if errors.Is(err, ErrRefused) {
		return Lacks, update, del, nil
	}
	if err != nil {
		return Unknown, update, del, fmt.Errorf("the check's TXT record at %s may have been written, and Dockwell couldn't confirm it. Check again to clean it up: %w", probe.Name, err)
	}
	live, err := d.Read(ctx, z, probe.Name, probe.Type)
	if err != nil {
		return Has, update, del, err
	}
	if err := d.Delete(ctx, z, got, live, false); err != nil {
		return Has, update, Unknown, fmt.Errorf("the check's TXT record at %s couldn't be deleted. Remove it at DigitalOcean: %w", probe.Name, err)
	}
	return Has, update, Has, nil
}
