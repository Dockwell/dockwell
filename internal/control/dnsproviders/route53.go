// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/aws/aws-sdk-go-v2/service/route53/types"

	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
)

// Route53 changes only simple record sets, by exact-match batches.
type Route53 struct {
	api        *route53.Client
	g          awsLane
	entry      *route53Identity
	ids, names []string
	principal  string
	probeName  func() string
}

var _ probingClient = (*Route53)(nil)

func hostedZone(h *types.HostedZone) Zone {
	if h == nil || h.Config != nil && h.Config.PrivateZone {
		return Zone{}
	}
	return Zone{ID: strings.TrimPrefix(aws.ToString(h.Id), "/hostedzone/"), Name: dnsprovider.Zone(aws.ToString(h.Name))}
}

// ListPublicZones is the picker. Listing needs an account-wide permission
// that neither a saved connection nor an explicitly named zone requires.
func (r *Route53) ListPublicZones(ctx context.Context) ([]Zone, error) {
	in := &route53.ListHostedZonesInput{MaxItems: aws.Int32(100)}
	var out []Zone
	seen := map[string]bool{}
	for {
		page, err := awsCall(ctx, &r.g, r.api.ListHostedZones, in)
		if awsCode(err) == "AccessDenied" {
			return nil, ErrZonesUnlisted
		}
		if err != nil {
			return nil, err
		}
		for i := range page.HostedZones {
			z := hostedZone(&page.HostedZones[i])
			if z.Name != "" && z.ID != "" {
				out = append(out, z)
			}
		}
		if !page.IsTruncated {
			break
		}
		next := aws.ToString(page.NextMarker)
		if next == "" || seen[next] {
			return nil, errors.New("the Route 53 zone list is incomplete. Enter the hosted zone IDs instead")
		}
		seen[next] = true
		in.Marker = page.NextMarker
	}
	slices.SortFunc(out, func(a, b Zone) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// ZonesFor resolves only the most specific connected apex for each name
// when the provider charges a separate request per hosted zone. Other
// providers already list their zones together or need the full list.
func ZonesFor(ctx context.Context, g Guarded, names []string) ([]Zone, error) {
	r, ok := g.(*Route53)
	if !ok {
		return g.Zones(ctx)
	}
	needed := map[string]bool{}
	for _, name := range names {
		best := ""
		for _, apex := range r.names {
			if len(apex) > len(best) && dnsprovider.Covers(apex, name) {
				best = apex
			}
		}
		needed[best] = true
	}
	return r.zones(ctx, needed)
}

// Zones checks every explicit ID afresh for admin checks, rotation and
// restore. Discovery starts with IDs alone, or lists public zones.
func (r *Route53) Zones(ctx context.Context) ([]Zone, error) {
	if len(r.ids) == 0 {
		return r.ListPublicZones(ctx)
	}
	return r.zones(ctx, nil)
}

func (r *Route53) zones(ctx context.Context, needed map[string]bool) ([]Zone, error) {
	if (needed != nil || len(r.names) > 0) && len(r.names) != len(r.ids) {
		return nil, errors.New("enter one hosted zone ID for each Route 53 zone")
	}
	var zones []Zone
	seen := map[string]bool{}
	for i, id := range r.ids {
		if needed != nil && !needed[r.names[i]] {
			continue
		}
		z, err := r.delegation(ctx, id, needed != nil)
		if err != nil {
			return nil, err
		}
		if seen[z.Name] || len(r.names) > 0 && r.names[i] != z.Name {
			return nil, fmt.Errorf("%s doesn't identify a distinct public zone in this connection. Choose one public hosted zone per domain", id)
		}
		seen[z.Name] = true
		zones = append(zones, z)
	}
	slices.SortFunc(zones, func(a, b Zone) int { return strings.Compare(a.Name, b.Name) })
	return zones, nil
}

func (r *Route53) delegation(ctx context.Context, id string, cached bool) (Zone, error) {
	if cached {
		r.entry.mu.Lock()
		saved := r.entry.zones[id]
		r.entry.mu.Unlock()
		if r.g.budget.now().Before(saved.expires) {
			z := saved.zone
			z.Nameservers = slices.Clone(z.Nameservers)
			return z, nil
		}
	}
	got, err := awsCall(ctx, &r.g, r.api.GetHostedZone, &route53.GetHostedZoneInput{Id: aws.String(id)})
	if err != nil {
		return Zone{}, fmt.Errorf("can't read hosted zone %s. Check the ID and allow route53:GetHostedZone: %w", id, err)
	}
	z := hostedZone(got.HostedZone)
	if z.ID != id || z.Name == "" || got.DelegationSet == nil || len(got.DelegationSet.NameServers) == 0 {
		return Zone{}, fmt.Errorf("%s doesn't identify a public hosted zone. Choose a public hosted zone ID", id)
	}
	for _, ns := range got.DelegationSet.NameServers {
		z.Nameservers = append(z.Nameservers, strings.TrimSuffix(strings.ToLower(ns), "."))
	}
	r.entry.mu.Lock()
	if r.entry.zones != nil {
		r.entry.zones[id] = route53Delegation{zone: z, expires: r.g.budget.now().Add(time.Minute)}
	}
	r.entry.mu.Unlock()
	z.Nameservers = slices.Clone(z.Nameservers)
	return z, nil
}

func (r *Route53) owns(z Zone) bool {
	i := slices.Index(r.ids, z.ID)
	return i >= 0 && (len(r.names) == 0 || i < len(r.names) && r.names[i] == z.Name)
}

func route53Name(s string) string {
	return strings.ReplaceAll(strings.TrimSuffix(strings.ToLower(s), "."), `\052`, "*")
}

func simpleSet(raw *types.ResourceRecordSet) (RRSet, error) {
	s := RRSet{Name: route53Name(aws.ToString(raw.Name)), Type: string(raw.Type), TTL: int(aws.ToInt64(raw.TTL))}
	if raw.TTL == nil || raw.AliasTarget != nil || raw.SetIdentifier != nil || raw.HealthCheckId != nil || aws.ToBool(raw.MultiValueAnswer) || raw.TrafficPolicyInstanceId != nil || len(raw.ResourceRecords) == 0 {
		return s, fmt.Errorf("%s has a Route 53 %s record Dockwell can't manage. Use simple records without a routing policy, alias or health check", s.Name, s.Type)
	}
	for _, rr := range raw.ResourceRecords {
		v := aws.ToString(rr.Value)
		switch s.Type {
		case "TXT":
			parts, err := unquoteTXT(v)
			if err != nil || quoteTXT(parts) != v {
				return s, fmt.Errorf("the Route 53 TXT value at %s cannot be preserved", s.Name)
			}
			v = joinTXT(parts)
		case "A", "AAAA":
			original := v
			v = canonicalAddress(s.Type, v)
			if v == "" {
				return s, fmt.Errorf("the Route 53 address for %s is invalid", s.Name)
			}
			if original != v {
				if s.rawAddresses == nil {
					s.rawAddresses = make(map[string]string)
				}
				s.rawAddresses[v] = original
			}
		}
		s.Values = append(s.Values, v)
	}
	slices.Sort(s.Values)
	return s, nil
}

// Read starts at the exact name and type. A successor means absence.
func (r *Route53) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	s := RRSet{Name: name, Type: typ}
	if !r.owns(z) || !dnsprovider.Covers(z.Name, name) {
		return s, ErrNotOurs
	}
	page, err := awsCall(ctx, &r.g, r.api.ListResourceRecordSets, &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(z.ID), StartRecordName: aws.String(name), StartRecordType: types.RRType(typ), MaxItems: aws.Int32(1)})
	if err != nil {
		return s, err
	}
	if len(page.ResourceRecordSets) == 0 {
		return s, nil
	}
	raw := &page.ResourceRecordSets[0]
	if route53Name(aws.ToString(raw.Name)) != name || string(raw.Type) != typ {
		return s, nil
	}
	return simpleSet(raw)
}

// ReadNames reads only the record types that can block publishing.
func (r *Route53) ReadNames(ctx context.Context, z Zone, names []string) ([]RRSet, error) {
	var sets []RRSet
	for _, name := range names {
		for _, typ := range []string{"A", "AAAA", "CNAME"} {
			s, err := r.Read(ctx, z, name, typ)
			if err != nil {
				return nil, err
			}
			sets = append(sets, s)
		}
	}
	return sets, nil
}

// Create adds want to its RRset only if it's still expect.
func (r *Route53) Create(ctx context.Context, z Zone, want Identity, expect RRSet) (Identity, error) {
	return want, r.Apply(ctx, z, []Change{{Operation: AddValue, Identity: want, Expect: expect}})
}

// SetTTL changes the RRset's TTL only if it's still expect.
func (r *Route53) SetTTL(ctx context.Context, z Zone, id Identity, ttl int, expect RRSet) (Identity, error) {
	err := r.Apply(ctx, z, []Change{{Operation: SetLifetime, Identity: id, Expect: expect, TTL: ttl}})
	if err == nil {
		id.TTL = ttl
	}
	return id, err
}

// Delete removes id only if the RRset is still expect.
func (r *Route53) Delete(ctx context.Context, z Zone, id Identity, expect RRSet, keepOne bool) error {
	return r.Apply(ctx, z, []Change{{Operation: RemoveValue, Identity: id, Expect: expect, KeepOne: keepOne}})
}

func route53Change(action types.ChangeAction, s RRSet) types.Change {
	set := &types.ResourceRecordSet{Name: aws.String(s.Name + "."), Type: types.RRType(s.Type), TTL: aws.Int64(int64(s.TTL))}
	for _, v := range s.Values {
		if s.Type == "TXT" {
			v = quoteTXT(splitTXT(v))
		} else if raw, ok := s.rawAddresses[v]; ok {
			v = raw
		}
		set.ResourceRecords = append(set.ResourceRecords, types.ResourceRecord{Value: aws.String(v)})
	}
	return types.Change{Action: action, ResourceRecordSet: set}
}

// Apply folds all changes to one set before emitting its exact DELETE and
// replacement CREATE. Empty sets need just one half. The journal's markers
// are changes in this same atomic request.
func (r *Route53) Apply(ctx context.Context, z Zone, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	if !r.owns(z) {
		return ErrNotOurs
	}
	if err := checkChanges(dnsprovider.Route53, z, changes); err != nil {
		return err
	}
	expected := map[changeKey]RRSet{}
	var keys []changeKey
	for i := range changes {
		s := changes[i].Expect
		k := changeKey{s.Name, s.Type}
		if prev, ok := expected[k]; ok {
			if !sameSet(prev, s) {
				return ErrRRSetChanged
			}
			continue
		}
		expected[k] = s
		keys = append(keys, k)
	}
	after, ttl, err := planSets(changes, expected)
	if err != nil {
		return err
	}
	var batch []types.Change
	for _, k := range keys {
		if len(expected[k].Values) > 0 {
			batch = append(batch, route53Change(types.ChangeActionDelete, expected[k]))
		}
		if len(after[k]) > 0 {
			batch = append(batch, route53Change(types.ChangeActionCreate, RRSet{Name: k.name, Type: k.typ, TTL: ttl[k], Values: after[k], rawAddresses: expected[k].rawAddresses}))
		}
	}
	err = r.change(ctx, z, batch)
	if awsCode(err) != "InvalidChangeBatch" {
		return err
	}
	// A rejected transaction changed nothing. Read back to distinguish a
	// lost identity from a sibling race, without retrying a different batch.
	for i := range changes {
		ch := &changes[i]
		if ch.Operation == AddValue {
			continue
		}
		s, e := r.Read(ctx, z, ch.Identity.Name, ch.Identity.Type)
		if e == nil && !s.Holds(ch.Identity) {
			return ch.Identity.notOurs()
		}
	}
	return ErrRRSetChanged
}

func (r *Route53) change(ctx context.Context, z Zone, batch []types.Change) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	release, err := takeLane(ctx, "route53:zone:"+z.ID)
	if err != nil {
		return err
	}
	defer release()
	in := &route53.ChangeResourceRecordSetsInput{HostedZoneId: aws.String(z.ID), ChangeBatch: &types.ChangeBatch{Changes: batch}}
	for {
		_, err = awsCall(ctx, &r.g, r.api.ChangeResourceRecordSets, in)
		switch awsCode(err) {
		case "PriorRequestNotComplete":
			if err := pause(ctx, time.Second); err != nil {
				return err
			}
		case "AccessDenied":
			return fmt.Errorf("%w: Route 53 denied changes in %s. Allow route53:ChangeResourceRecordSets for A, AAAA and TXT", ErrRefused, z.Name)
		default:
			return err
		}
	}
}

// TODO(ADR 0143 section 10): confirm IAM checks all changes before batch
// validation in AWS before enabling this instead of the real TXT probe.
const route53BatchProbe = false

func (r *Route53) nextProbe() string { return r.probeName() }
func (r *Route53) withProbe(label string) Guarded {
	c := *r
	c.probeName = func() string { return label }
	return &c
}

func (*Route53) probeTypes() []string {
	if route53BatchProbe {
		return []string{"TXT", "A", "AAAA"}
	}
	return []string{"TXT"}
}

// A CREATE followed by a mismatched DELETE of the same type cannot
// succeed, whether an owner already has a record here or not.
func (r *Route53) batchProbe(ctx context.Context, z Zone, name string) (Have, error) {
	var batch []types.Change
	for _, record := range []struct{ typ, value string }{{"TXT", "dockwell-check"}, {"A", "192.0.2.1"}, {"AAAA", "2001:db8::1"}, {"TXT", "absent"}} {
		action := types.ChangeActionCreate
		if record.value == "absent" {
			action = types.ChangeActionDelete
		}
		batch = append(batch, route53Change(action, RRSet{Name: name, Type: record.typ, TTL: 60, Values: []string{record.value}}))
	}
	err := r.change(ctx, z, batch)
	if awsCode(err) == "InvalidChangeBatch" {
		return Has, nil
	}
	if errors.Is(err, ErrRefused) {
		return Lacks, nil
	}
	if err == nil {
		err = errors.New("the invalid check batch was accepted. Check the zone at Route 53")
	}
	return Unknown, err
}

// Check runs only in an admin check, after GetCallerIdentity and GetHostedZone.
func (r *Route53) Check(ctx context.Context, zones []Zone) ScopeResult {
	var result ScopeResult
	for _, z := range zones {
		if !r.owns(z) {
			return ScopeResult{Err: ErrNotOurs}
		}
		_, err := awsCall(ctx, &r.g, r.api.ListResourceRecordSets, &route53.ListResourceRecordSetsInput{HostedZoneId: aws.String(z.ID), MaxItems: aws.Int32(1)})
		if err != nil {
			return ScopeResult{Err: fmt.Errorf("can't read records in %s. Allow route53:ListResourceRecordSets: %w", z.Name, err)}
		}
		name := r.nextProbe() + "." + z.Name
		var write Have
		if route53BatchProbe {
			write, err = r.batchProbe(ctx, z, name)
		} else {
			probe := Identity{Kind: dnsprovider.Route53, ZoneID: z.ID, Name: name, Type: "TXT", Value: "dockwell-check", TTL: 60}
			write, err = probeWrite(ctx, r, z, probe)
		}
		if err != nil {
			return ScopeResult{Err: err}
		}
		for _, typ := range []string{"TXT", "A", "AAAA"} {
			result.Checks = append(result.Checks, Scope{z.Name, typ, "read", "zone", Has}, Scope{z.Name, typ, "add", HostScope, Unknown})
			if typ == "TXT" || route53BatchProbe {
				result.Checks = append(result.Checks, Scope{z.Name, typ, "add", "random", write})
			}
		}
		result.Checks = append(result.Checks, Scope{z.Name, "TXT", "delete", "random", write})
	}
	return result
}
