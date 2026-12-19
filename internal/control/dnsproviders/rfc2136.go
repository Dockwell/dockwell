// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"github.com/miekg/dns"
	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
)

// RFC2136 uses one signed TCP exchange per request. Never follow referrals,
// consult a recursive resolver for records or fall back to unsigned answers.
type RFC2136 struct {
	id, server, key, algorithm, secret string
	zones                              []string
	dial                               netguard.DialFunc
	probeName                          func() string
}

// NewRFC2136 validates an opened TSIG credential before dialing.
func NewRFC2136(c Credentials) (*RFC2136, error) {
	spec := proto.CloneOf(c.Spec)
	if err := (dnsprovider.Type{}).Validate(spec); err != nil {
		return nil, err
	}
	if err := (dnsprovider.Type{}).CheckNew(spec); err != nil {
		return nil, err
	}
	k := spec.GetRfc2136()
	if k == nil {
		return nil, errors.New("missing TSIG key")
	}
	if err := checkDialTarget(k.Server); err != nil {
		return nil, err
	}
	return &RFC2136{id: c.ID, server: k.Server, key: dns.Fqdn(k.KeyName), algorithm: dns.Fqdn(k.Algorithm), secret: k.Secret, zones: spec.Zones, dial: netguard.Dialer(netguard.Options{Private: k.AllowPrivate, Loopback: isTestProcess()}), probeName: probeLabel}, nil
}

func (c *RFC2136) exchange(ctx context.Context, m *dns.Msg, zone string) (*dns.Msg, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	conn, err := c.dial(ctx, "tcp", c.server)
	if err != nil {
		return nil, fmt.Errorf("can't reach the DNS primary at %s. Check the server and private address setting: %w", c.server, err)
	}
	defer conn.Close()
	m.SetTsig(c.key, c.algorithm, 300, time.Now().Unix())
	client := dns.Client{Net: "tcp", Timeout: 15 * time.Second, TsigSecret: map[string]string{c.key: c.secret}}
	r, _, err := client.ExchangeWithConnContext(ctx, m, &dns.Conn{Conn: conn})
	if r != nil && r.Rcode == dns.RcodeNotAuth {
		if sig := r.IsTsig(); sig != nil {
			switch sig.Error {
			case dns.RcodeBadKey:
				return nil, errors.New("the primary doesn't know this TSIG key (BADKEY). Check its name and algorithm")
			case dns.RcodeBadSig:
				return nil, errors.New("the TSIG signature didn't match (BADSIG). Enter the key's secret again")
			case dns.RcodeBadTime:
				return nil, errors.New("the TSIG time is outside the allowed interval (BADTIME). Synchronize both servers' clocks")
			}
		}
		return nil, fmt.Errorf("%s isn't the primary for %s. Dockwell can't update its records there. Enter the zone's primary server", c.server, zone)
	}
	if err != nil {
		return nil, fmt.Errorf("the signed DNS request to %s failed: %w", c.server, err)
	}
	sig := r.IsTsig()
	if sig == nil || sig.Error != 0 || !strings.EqualFold(sig.Hdr.Name, c.key) || !strings.EqualFold(sig.Algorithm, c.algorithm) || !r.Response || r.Opcode != m.Opcode || r.Truncated {
		return nil, errors.New("the primary didn't return a complete signed DNS answer. Check its TSIG configuration")
	}
	return r, nil
}

func (c *RFC2136) query(ctx context.Context, zone, name string, typ uint16) ([]dns.RR, error) {
	if !dnsprovider.Covers(zone, name) || !slices.Contains(c.zones, zone) {
		return nil, fmt.Errorf("%s is outside the connected zone %s. Dockwell can't check its records. Check the zone and name", name, zone)
	}
	m := new(dns.Msg).SetQuestion(dns.Fqdn(name), typ)
	m.RecursionDesired = false
	r, err := c.exchange(ctx, m, zone)
	if err != nil {
		return nil, err
	}
	if !r.Authoritative || r.Rcode != dns.RcodeSuccess && r.Rcode != dns.RcodeNameError {
		return nil, fmt.Errorf("%s didn't answer authoritatively for %s (%s). Check the zone and key", c.server, name, dns.RcodeToString[r.Rcode])
	}
	var out []dns.RR
	for _, rr := range r.Answer {
		if rr.Header().Rrtype == typ && strings.EqualFold(rr.Header().Name, dns.Fqdn(name)) {
			out = append(out, rr)
		}
	}
	return out, nil
}

func (c *RFC2136) serial(ctx context.Context, zone string) (uint32, error) {
	rr, err := c.query(ctx, zone, zone, dns.TypeSOA)
	if err != nil {
		return 0, err
	}
	if len(rr) != 1 {
		return 0, fmt.Errorf("%s has no SOA at %s. Enter its primary server", zone, c.server)
	}
	return rr[0].(*dns.SOA).Serial, nil
}

// Zones verifies each configured apex and reads its nameservers.
func (c *RFC2136) Zones(ctx context.Context) ([]Zone, error) {
	var zones []Zone
	for _, name := range c.zones {
		if _, err := c.serial(ctx, name); err != nil {
			return nil, err
		}
		ns, err := c.query(ctx, name, name, dns.TypeNS)
		if err != nil {
			return nil, err
		}
		z := Zone{ID: "rfc2136:" + c.id + ":" + name, Name: name}
		for _, rr := range ns {
			z.Nameservers = append(z.Nameservers, strings.TrimSuffix(strings.ToLower(rr.(*dns.NS).Ns), "."))
		}
		zones = append(zones, z)
	}
	return zones, nil
}

// Read returns the signed primary answer for one name and type.
func (c *RFC2136) Read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	s, err := c.read(ctx, z, name, typ)
	if err != nil || len(s.Values) == 0 || name == z.Name || strings.HasPrefix(name, "*.") {
		return s, err
	}
	match, err := c.matchesSibling(ctx, z, s)
	s.PossibleWildcard = match
	// A synthesized answer at a random marker name is no proof of a create.
	if match && typ == "TXT" && strings.HasPrefix(name, markerPrefix) {
		s.Values = nil
		s.TTL = 0
	}
	return s, err
}

func (c *RFC2136) matchesSibling(ctx context.Context, z Zone, s RRSet) (bool, error) {
	_, parent, _ := strings.Cut(s.Name, ".")
	sibling := strings.ToLower(rand.Text()) + "." + parent
	if len(sibling) > 253 {
		return false, nil
	}
	other, err := c.read(ctx, z, sibling, s.Type)
	return err == nil && s.TTL == other.TTL && slices.Equal(s.Values, other.Values), err
}

func (c *RFC2136) read(ctx context.Context, z Zone, name, typ string) (RRSet, error) {
	s := RRSet{Name: name, Type: typ}
	if z.ID != "rfc2136:"+c.id+":"+z.Name {
		return s, fmt.Errorf("%s %s: %w", name, typ, ErrNotOurs)
	}
	rows, err := c.query(ctx, z.Name, name, dns.StringToType[typ])
	if err != nil {
		return s, err
	}
	for idx := range rows {
		rr := rows[idx]
		s.TTL = int(rr.Header().Ttl)
		var value string
		switch v := rr.(type) {
		case *dns.A:
			value = v.A.String()
		case *dns.AAAA:
			value = v.AAAA.String()
		case *dns.CNAME:
			value = strings.TrimSuffix(strings.ToLower(v.Target), ".")
		case *dns.TXT:
			// Segment boundaries are significant in an RFC 2136 prerequisite. Never
			// collapse an owner's multi-string TXT into a challenge value.
			if len(v.Txt) == 1 && !strings.HasPrefix(v.Txt[0], txtParts) {
				value = v.Txt[0]
			} else {
				parts, err := json.Marshal(v.Txt)
				if err != nil {
					return s, err
				}
				value = txtParts + string(parts)
			}
		default:
			return s, fmt.Errorf("%s %s: %w", name, typ, ErrNotOurs)
		}
		s.Values = append(s.Values, value)
	}
	slices.Sort(s.Values)
	return s, nil
}

// ReadNames reads just the records that could conflict with publication.
func (c *RFC2136) ReadNames(ctx context.Context, z Zone, names []string) ([]RRSet, error) {
	var sets []RRSet
	for _, name := range names {
		for _, typ := range []string{"A", "AAAA", "CNAME"} {
			s, err := c.Read(ctx, z, name, typ)
			if err != nil {
				return nil, err
			}
			sets = append(sets, s)
		}
	}
	return sets, nil
}

// miekg renders non-printable TXT octets as escapes, so a NUL prefix
// cannot collide with an owner's single-string value.
const txtParts = "\x00"

func wireRecord(id Identity) (dns.RR, error) {
	if id.TTL < 0 || id.TTL > 2147483647 {
		return nil, id.notOurs()
	}
	h := dns.RR_Header{Name: dns.Fqdn(id.Name), Rrtype: dns.StringToType[id.Type], Class: dns.ClassINET, Ttl: uint32(id.TTL)}
	if id.Type == "TXT" {
		parts := []string{id.Value}
		if data, encoded := strings.CutPrefix(id.Value, txtParts); encoded {
			if err := json.Unmarshal([]byte(data), &parts); err != nil {
				return nil, id.notOurs()
			}
		}
		return &dns.TXT{Hdr: h, Txt: parts}, nil
	}
	addr, err := netip.ParseAddr(id.Value)
	if err != nil || addr.String() != id.Value {
		return nil, id.notOurs()
	}
	if id.Type == "A" && addr.Is4() {
		return &dns.A{Hdr: h, A: net.IP(addr.AsSlice())}, nil
	}
	if id.Type == "AAAA" && addr.Is6() {
		return &dns.AAAA{Hdr: h, AAAA: net.IP(addr.AsSlice())}, nil
	}
	return nil, id.notOurs()
}

// Create adds a value alongside its expected siblings.
func (c *RFC2136) Create(ctx context.Context, z Zone, id Identity, s RRSet) (Identity, error) {
	return id, c.Apply(ctx, z, []Change{{Operation: AddValue, Identity: id, Expect: s}})
}

// Delete removes only the identified value from the expected set.
func (c *RFC2136) Delete(ctx context.Context, z Zone, id Identity, s RRSet, keep bool) error {
	return c.Apply(ctx, z, []Change{{Operation: RemoveValue, Identity: id, Expect: s, KeepOne: keep}})
}

// SetTTL changes the shared lifetime without dropping siblings.
func (c *RFC2136) SetTTL(ctx context.Context, z Zone, id Identity, ttl int, s RRSet) (Identity, error) {
	err := c.Apply(ctx, z, []Change{{Operation: SetLifetime, Identity: id, Expect: s, TTL: ttl}})
	if err == nil {
		id.TTL = ttl
	}
	return id, err
}

func prerequisite(m *dns.Msg, id Identity, s RRSet) error {
	var rows []dns.RR
	for _, v := range s.Values {
		id.Value = v
		rr, err := wireRecord(id)
		if err != nil {
			return err
		}
		rows = append(rows, rr)
	}
	if len(rows) == 0 {
		m.RRsetNotUsed([]dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: dns.Fqdn(id.Name), Rrtype: dns.StringToType[id.Type]}}})
	} else {
		m.Used(rows)
	}
	if id.Type != "CNAME" {
		m.RRsetNotUsed([]dns.RR{&dns.CNAME{Hdr: dns.RR_Header{Name: dns.Fqdn(id.Name), Rrtype: dns.TypeCNAME}}})
	}
	return nil
}

// Apply compares the original RRset once, even for several edits to it.
// RFC 2136 section 2.4.2 ignores TTL. Drift checks TTL on the next read.
func (c *RFC2136) Apply(ctx context.Context, z Zone, changes []Change) error {
	if len(changes) == 0 {
		return nil
	}
	m := new(dns.Msg).SetUpdate(dns.Fqdn(z.Name))
	type key struct{ name, typ string }
	seen := map[key]RRSet{}
	left := map[key][]string{}
	for idx := range changes {
		ch := changes[idx]
		id, s := ch.Identity, ch.Expect
		if id.Kind != dnsprovider.RFC2136 || id.ZoneID != z.ID || z.ID != "rfc2136:"+c.id+":"+z.Name || !slices.Contains(c.zones, z.Name) || !dnsprovider.Covers(z.Name, id.Name) || id.Name != s.Name || id.Type != s.Type || id.ProviderID != "" {
			return id.notOurs()
		}
		k := key{id.Name, id.Type}
		if prev, ok := seen[k]; ok {
			if prev.TTL != s.TTL || !slices.Equal(prev.Values, s.Values) {
				return ErrRRSetChanged
			}
		} else {
			if err := prerequisite(m, id, s); err != nil {
				return err
			}
			seen[k] = s
			left[k] = slices.Clone(s.Values)
		}
		rr, err := wireRecord(id)
		if err != nil {
			return err
		}
		i := slices.Index(left[k], id.Value)
		if ch.Operation != AddValue && (!s.Holds(id) || i < 0) {
			return id.notOurs()
		}
		switch ch.Operation {
		case AddValue:
			if i >= 0 {
				return id.notOurs()
			}
			if len(s.Values) > 0 && s.TTL != id.TTL {
				return ErrRRSetChanged
			}
			m.Insert([]dns.RR{rr})
			left[k] = append(left[k], id.Value)
		case RemoveValue:
			if ch.KeepOne && len(left[k]) <= 1 {
				return ErrLastLiveRecord
			}
			m.Remove([]dns.RR{rr})
			left[k] = slices.Delete(left[k], i, i+1)
		case SetLifetime:
			if len(left[k]) != len(s.Values) {
				return ErrRRSetChanged
			}
			// One TTL holds for a whole RRset (RFC 2181 section 5.2), so changing
			// it changes every value's. As at deSEC and DigitalOcean, Dockwell
			// changes it only where its value is the set's only one.
			if len(s.Values) != 1 {
				return fmt.Errorf("%s has %d %s records, which share one TTL at %s. Dockwell can't change its own record's TTL without changing the others'. Change the TTL at %s: %w", id.Name, len(s.Values), id.Type, c.server, c.server, ErrRefused)
			}
			m.RemoveRRset([]dns.RR{rr})
			for _, v := range s.Values {
				id.Value = v
				id.TTL = ch.TTL
				next, err := wireRecord(id)
				if err != nil {
					return err
				}
				m.Insert([]dns.RR{next})
			}
		default:
			return id.notOurs()
		}
	}
	r, err := c.exchange(ctx, m, z.Name)
	if err != nil {
		return err
	}
	switch r.Rcode {
	case dns.RcodeSuccess:
		return nil
	case dns.RcodeNXRrset, dns.RcodeYXRrset, dns.RcodeYXDomain, dns.RcodeNameError:
		for idx := range changes {
			ch := changes[idx]
			if ch.Operation != AddValue {
				live, e := c.Read(ctx, z, ch.Identity.Name, ch.Identity.Type)
				if e == nil && !live.Holds(ch.Identity) {
					return ch.Identity.notOurs()
				}
				continue
			}
			typ := ch.Identity.Type
			if !ch.Expect.PossibleWildcard {
				if r.Rcode != dns.RcodeYXRrset {
					continue
				}
				// An explicit CNAME identical to a wildcard can also
				// fail the update's RRsetNotUsed prerequisite.
				alias, e := c.Read(ctx, z, ch.Identity.Name, "CNAME")
				if e != nil || !alias.PossibleWildcard {
					continue
				}
				typ = "CNAME"
			}
			return fmt.Errorf("%s already has an explicit %s record or the set changed. Dockwell left the records alone. Check the exact name at the primary and plan again: %w", ch.Identity.Name, typ, ErrRRSetChanged)
		}
		return ErrRRSetChanged
	default:
		return fmt.Errorf("%w for %s at %s (%s). Records stay as they were. Check the key's update policy", ErrRefused, z.Name, c.server, dns.RcodeToString[r.Rcode])
	}
}

func (c *RFC2136) withProbe(label string) Guarded {
	prepared := *c
	prepared.probeName = func() string { return label }
	return &prepared
}

func (c *RFC2136) nextProbe() string { return c.probeName() }

func (c *RFC2136) probeTypes() []string { return []string{"A", "AAAA", "TXT"} }

// Check tests empty deletions at fresh names, without inferring add rights.
func (c *RFC2136) Check(ctx context.Context, zones []Zone) ScopeResult {
	var result ScopeResult
	for _, z := range zones {
		before, err := c.serial(ctx, z.Name)
		if err != nil {
			result.Err = err
			return result
		}
		for _, typ := range []string{"A", "AAAA", "TXT"} {
			if _, err = c.Read(ctx, z, z.Name, typ); err != nil {
				result.Err = err
				return result
			}
			name := dns.Fqdn(c.probeName() + "." + z.Name)
			m := new(dns.Msg).SetUpdate(dns.Fqdn(z.Name))
			rr := []dns.RR{&dns.ANY{Hdr: dns.RR_Header{Name: name, Rrtype: dns.StringToType[typ]}}}
			m.NameNotUsed(rr)
			m.RemoveRRset(rr)
			r, err := c.exchange(ctx, m, z.Name)
			if err != nil {
				result.Err = err
				return result
			}
			state := Unknown
			switch r.Rcode {
			case dns.RcodeSuccess:
				state = Has
			case dns.RcodeRefused:
				// A server may authorize before evaluating NameNotUsed.
				// Only a proven empty name gives a conclusive denial.
				question := new(dns.Msg).SetQuestion(name, dns.TypeA)
				question.RecursionDesired = false
				answer, e := c.exchange(ctx, question, z.Name)
				if e == nil && answer.Authoritative {
					switch answer.Rcode {
					case dns.RcodeNameError:
						state = Lacks
					case dns.RcodeSuccess:
						// A wildcard can mask NXDOMAIN at the random probe name.
						set, readErr := c.Read(ctx, z, strings.TrimSuffix(name, "."), "A")
						if readErr == nil && set.PossibleWildcard {
							state = Lacks
						}
					}
				}
			case dns.RcodeYXDomain:
			default:
				result.Err = fmt.Errorf("the primary returned %s checking %s. Check the update policy", dns.RcodeToString[r.Rcode], typ)
				return result
			}
			result.Checks = append(result.Checks, Scope{z.Name, typ, "read", "apex", Has}, Scope{z.Name, typ, "delete", "random", state}, Scope{z.Name, typ, "add", HostScope, Unknown})
		}
		after, err := c.serial(ctx, z.Name)
		if err != nil {
			result.Err = err
			return result
		}
		if after != before {
			result.Err = fmt.Errorf("%s's serial changed during the check. Dockwell can't confirm the result. Check again when the zone is quiet", z.Name)
			return result
		}
	}
	return result
}
