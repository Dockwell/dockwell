// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/store"
)

// OwnerDNS shares one reading between a certificate try, Traffic path and
// automatic departures. Striped locks bound the coordination state even as
// domains come and go. No database transaction waits on DNS or an agent.
type OwnerDNS struct {
	KeysConfirmed    func(context.Context, *store.Tx) (map[string]map[string]bool, error)
	Records          *Records
	Servers          func() []*dockwellv1.Server
	HasNetworkReport func(*dockwellv1.Server) bool
	Read             func(context.Context, string) (map[string]uint32, bool)
	// Observe, when set, reads in Read's place and says when the reading was
	// taken, which Check stores. fresh is a certificate try's: never a finished
	// reading (ADR 0143, "taken afresh for each try").
	Observe     func(ctx context.Context, domain string, fresh bool) (Reading, bool)
	Certificate func(context.Context, string) (*dockwellv1.TrafficCertificateRenewal, error)
	Ready       func(string, string) bool
	Refresh     func(context.Context, string, string)
	locks       [32]sync.Mutex

	// auth is, by domain, which addresses the zone's own nameservers answered
	// in its last reading, and that reading's generation, for Traffic path.
	authMu sync.Mutex
	auth   map[string]authAnswer
}

type authAnswer struct {
	checked int64
	set     map[string]bool
}

// answered keeps which addresses the zone's own nameservers answered in the
// reading of generation checked.
func (o *OwnerDNS) answered(domain string, checked int64, r Reading) {
	set := r.Authoritative
	if set == nil {
		set = map[string]bool{}
		for ip := range r.Addresses {
			set[ip] = true
		}
	}
	o.authMu.Lock()
	defer o.authMu.Unlock()
	if o.auth == nil {
		o.auth = map[string]authAnswer{}
	}
	o.auth[strings.ToLower(domain)] = authAnswer{checked: checked, set: set}
}

// Authoritative is which addresses the zone's own nameservers answered in the
// reading of generation checked, or false where that isn't known, as after a
// restart until the next reading: only those show a server in DNS (ADR 0147).
func (o *OwnerDNS) Authoritative(domain string, checked int64) (map[string]bool, bool) {
	o.authMu.Lock()
	defer o.authMu.Unlock()
	a, ok := o.auth[strings.ToLower(domain)]
	if !ok || a.checked != checked {
		return nil, false
	}
	return a.set, true
}

// OwnerRoute groups all ingress placements for one name, including departures.
type OwnerRoute struct {
	Domain  string
	Servers []string
	Leaving map[string]bool
}

// Routes collects owner-kept domains from the current route revisions.
func (o *OwnerDNS) Routes(ctx context.Context) (map[string]*OwnerRoute, error) {
	routes, err := ReadRoutes(ctx, o.Records.DB, o.Records.Decoder)
	if err != nil {
		return nil, err
	}
	out := map[string]*OwnerRoute{}
	for i := range routes {
		r := &routes[i]
		if !r.OwnerDNS {
			continue
		}
		d := out[r.Domain]
		if d == nil {
			d = &OwnerRoute{Domain: r.Domain, Leaving: map[string]bool{}}
			out[r.Domain] = d
		}
		for _, s := range r.Ingress {
			if !slices.Contains(d.Servers, s) {
				d.Servers = append(d.Servers, s)
			}
		}
		for _, id := range r.Leaving {
			d.Leaving[id] = true
		}
	}
	return out, nil
}

// Fresh checks public DNS for a certificate attempt regardless of the schedule.
func (o *OwnerDNS) Fresh(ctx context.Context, domain string) (*dockwellv1.TrafficOwnerDns, error) {
	routes, err := o.Routes(ctx)
	if err != nil {
		return nil, err
	}
	if routes[domain] == nil {
		return nil, errors.New("this domain no longer uses owner-kept records")
	}
	path, _, _, err := o.Check(ctx, routes[domain], CertificateTry)
	return path, err
}

// CheckReason selects the interval between DNS reads.
type CheckReason int

// The scheduler, panel and certificate worker share one clock per name.
const (
	Scheduled CheckReason = iota
	TrafficOpen
	CheckAgain
	CertificateTry
	// GuardCheck is the fleet guard's, at plan and again before commit (ADR
	// 0147): a reading taken afresh, as a certificate try's is.
	GuardCheck
)

// OwnerSeenFor is how old a conclusive reading may be and still show an address
// in DNS: the age at which Traffic path says it can't tell (ADR 0143, ADR 0147).
const OwnerSeenFor = 10 * time.Minute

// GuardReading is a fresh reading of a domain's public DNS as the fleet guard
// takes it: the readings as stored with this one among them, and the addresses
// the zone's own nameservers answered in this one. Only those can show a server
// in DNS: a public resolver's cached sighting counts for a departure's wait,
// never as proof (ADR 0147).
type GuardReading struct {
	Stored        store.OwnerDNS
	Authoritative map[string]bool
}

// Guard reads a domain's public DNS afresh for the fleet guard, and says what
// the readings hold, this one in them: when the last conclusive one was, any
// blind stretch since, and each address with whether it was in that one. The
// guard asks it at plan and again before commit.
func (o *OwnerDNS) Guard(ctx context.Context, domain string) (GuardReading, error) {
	routes, err := o.Routes(ctx)
	if err != nil {
		return GuardReading{}, err
	}
	r := routes[strings.ToLower(domain)]
	if r == nil {
		r = routes[domain]
	}
	if r == nil {
		r = &OwnerRoute{Domain: domain, Leaving: map[string]bool{}}
	}
	_, _, d, read, err := o.check(ctx, r, GuardCheck)
	out := GuardReading{Stored: d, Authoritative: read.Authoritative}
	if out.Authoritative == nil {
		out.Authoritative = map[string]bool{}
		for ip := range read.Addresses {
			out.Authoritative[ip] = true
		}
	}
	return out, err
}

// Check refreshes a reading when due and derives the records and departure times.
func (o *OwnerDNS) Check(ctx context.Context, r *OwnerRoute, reason CheckReason) (*dockwellv1.TrafficOwnerDns, *dockwellv1.TrafficCertificateRenewal, store.OwnerDNS, error) {
	path, renewal, d, _, err := o.check(ctx, r, reason)
	return path, renewal, d, err
}

// check is Check, saying too what the reading it took held, where it took one.
func (o *OwnerDNS) check(ctx context.Context, r *OwnerRoute, reason CheckReason) (*dockwellv1.TrafficOwnerDns, *dockwellv1.TrafficCertificateRenewal, store.OwnerDNS, Reading, error) {
	var taken Reading
	// Stream calls can take seconds. A GET sees only completed acknowledgements
	// and can still read the domain while a join is in flight.
	if (reason == Scheduled || reason == CheckAgain) && o.Refresh != nil {
		for _, id := range r.Servers {
			o.Refresh(ctx, r.Domain, id)
		}
	}
	var d store.OwnerDNS
	var hash uint32
	for i := range len(r.Domain) {
		hash = hash*31 + uint32(r.Domain[i])
	}
	lock := &o.locks[hash%uint32(len(o.locks))]
	lock.Lock()
	defer lock.Unlock()
	now := o.Records.now()
	var keys map[string]map[string]bool
	err := o.Records.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		if d, err = tx.OwnerDNS(ctx, r.Domain); err != nil {
			return err
		}
		keys, err = o.KeysConfirmed(ctx, tx)
		return err
	})
	if err != nil {
		return nil, nil, d, taken, err
	}
	renewal := &dockwellv1.TrafficCertificateRenewal{Proof: dockwellv1.CertificateProof_CERTIFICATE_PROOF_HTTP_ON_EVERY_INGRESS}
	if o.Certificate != nil {
		renewal, err = o.Certificate(ctx, r.Domain)
		if err != nil {
			return nil, nil, d, taken, err
		}
	}
	var servers []*dockwellv1.OwnerDnsServer
	complete := map[string]bool{}
	assigned := map[string]string{}
	addrs := o.Records.Addresses()
	for _, srv := range o.Servers() {
		id := srv.GetId()
		if !slices.Contains(r.Servers, id) {
			continue
		}
		var ready func(string, string) bool
		if reason != CertificateTry {
			ready = o.Ready
		}
		s := OwnerServer(srv, r.Domain, r.Leaving[id], keys, ready, addrs[id], o.Records.FamilyStanding, renewal.ExpiresAt != nil)
		for _, ip := range s.Addresses {
			assigned[ip] = id
		}
		// A disconnected hub can lose a NAT address while retaining an
		// interface address. An empty family needs a current agent report.
		if s.Leaving && srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED {
			n := srv.GetNetwork()
			v4, v6 := n.GetIpv4().GetAddress(), n.GetIpv6().GetAddress()
			reported := (v4 == "" || v6 == "") && o.HasNetworkReport != nil && o.HasNetworkReport(srv)
			complete[id] = (v4 == "" && reported || slices.Contains(s.Addresses, v4)) &&
				(v6 == "" && reported || slices.Contains(s.Addresses, v6))
		}
		servers = append(servers, s)
	}
	interval := 5 * time.Minute
	if d.Blind == 0 && reason == Scheduled && d.State == int32(dockwellv1.OwnerDnsState_OWNER_DNS_STATE_MATCHES) {
		interval = time.Hour
	}
	if len(r.Leaving) > 0 {
		interval = time.Minute
	}
	if reason == CheckAgain {
		interval = 10 * time.Second
	}
	fresh := reason == CertificateTry || reason == GuardCheck
	read := fresh || d.Checked == 0 || now.Sub(time.UnixMilli(d.Checked)) >= interval
	var expired []string
	if read {
		taken = o.observeDNS(ctx, r.Domain, fresh, now)
		seen, ok, at := taken.Addresses, taken.Conclusive, taken.At
		if ctx.Err() != nil {
			return nil, nil, d, taken, ctx.Err()
		}
		// Stored at when the reading was taken, never when it was handed out.
		expired = observe(&d, assigned, r.Leaving, seen, ok, at)
	}
	// A reconnect can identify a previously foreign address even between
	// DNS reads. Losing the live assignment must never erase that link.
	changed := false
	for ip, id := range assigned {
		if a, ok := d.Addresses[ip]; ok && a.ServerID != id {
			a.ServerID = id
			d.Addresses[ip] = a
			changed = true
		}
	}
	for _, s := range servers {
		if s.Leaving {
			if end := stopTime(&d, s.ServerId, complete[s.ServerId]); !end.IsZero() {
				s.StopsAt = timestamppb.New(end)
			}
		}
	}
	wasSeen := d.Ever
	path := ownerPath(&d, servers, now)
	path.Ipv6Unchecked = o.Records.IPv6 != nil && !o.Records.IPv6() && slices.ContainsFunc(path.Seen, func(ip string) bool { a, _ := netip.ParseAddr(ip); return a.Is6() })
	if read || changed || wasSeen != d.Ever || int32(path.State) != d.State {
		if int32(path.State) != d.State {
			if !needsRecords(path.State) || !needsRecords(dockwellv1.OwnerDnsState(d.State)) {
				d.Since = now.UnixMilli()
			}
			d.State = int32(path.State)
		}
		err = o.Records.DB.Update(ctx, func(tx *store.Tx) error {
			// Each reading's checked time is its generation: strictly later than
			// the one it takes the place of, so a commit can tell it was read again
			// even within a millisecond (ADR 0147).
			if read {
				was, err := tx.OwnerDNS(ctx, r.Domain)
				if err != nil {
					return err
				}
				if d.Checked <= was.Checked {
					d.Checked = was.Checked + 1
				}
			}
			for _, ip := range expired {
				if err := tx.DeleteOwnerAddress(ctx, r.Domain, ip); err != nil {
					return err
				}
			}
			return tx.PutOwnerDNS(ctx, r.Domain, d)
		})
		if err == nil && read {
			o.answered(r.Domain, d.Checked, taken)
		}
	}
	return path, renewal, d, taken, err
}

// observeDNS reads a domain's public DNS, and when the reading was taken.
func (o *OwnerDNS) observeDNS(ctx context.Context, domain string, fresh bool, now time.Time) Reading {
	if o.Observe == nil {
		seen, ok := o.Read(ctx, domain)
		return Reading{Addresses: seen, Conclusive: ok, At: now}
	}
	r, got := o.Observe(ctx, domain, fresh)
	if !got {
		return Reading{Addresses: map[string]uint32{}, At: now, Authoritative: map[string]bool{}}
	}
	if r.At.IsZero() {
		r.At = now
	}
	return r
}

func observe(d *store.OwnerDNS, assigned map[string]string, leaving map[string]bool, seen map[string]uint32, ok bool, now time.Time) []string {
	ms := now.UnixMilli()
	d.Checked = ms
	if !ok && d.Blind == 0 {
		d.Blind = ms
	}
	interrupted := d.Blind > 0 && now.Sub(time.UnixMilli(d.Blind)) > 2*time.Minute
	for ip := range assigned {
		if _, has := d.Addresses[ip]; !has {
			d.Addresses[ip] = store.OwnerAddress{Family: ipFamily(ip)}
		}
	}
	for ip, ttl := range seen {
		a := d.Addresses[ip]
		a.Family = ipFamily(ip)
		if a.First == 0 {
			a.First = ms
		}
		a.TTL = max(a.TTL, ttl)
		a.Absent = 0
		a.Last = ms
		if ok {
			a.InReading = true
		}
		d.Addresses[ip] = a
	}
	var expired []string
	for ip, a := range d.Addresses {
		if _, found := seen[ip]; found {
			continue
		}
		// A departing server's observed addresses still govern its wait
		// when the hub is empty, even after a long blind stretch.
		waiting := leaving[a.ServerID] && a.First != 0
		if assigned[ip] == "" && !waiting && now.Sub(time.UnixMilli(a.Last)) > max(48*time.Hour, time.Duration(a.TTL)*time.Second) {
			delete(d.Addresses, ip)
			expired = append(expired, ip)
			continue
		}
		if ok {
			a.InReading = false
		}
		if interrupted {
			a.Absent = 0
		}
		if ok && a.Absent == 0 {
			a.Absent = ms
		}
		d.Addresses[ip] = a
	}
	if ok {
		d.Conclusive = ms
		d.Blind = 0
	}
	return expired
}

func ipFamily(ip string) int {
	a, _ := netip.ParseAddr(ip)
	if a.Is6() {
		return 6
	}
	return 4
}

// AddressEnd says, of an address an owner-kept domain's DNS held, whether it
// was ever seen there, whether it's out of DNS, and when caches stop sending
// visitors to it once out: its TTL after it left, at least 60 s, or 48 hours
// where no TTL was seen. The automatic stop's wait and the fleet guard both go
// by it (ADR 0143, ADR 0147).
func AddressEnd(a store.OwnerAddress) (seen, out bool, end time.Time) {
	if a.First == 0 {
		return false, false, time.Time{}
	}
	if a.Absent == 0 {
		return true, false, time.Time{}
	}
	wait := 48 * time.Hour
	if a.TTL != 0 {
		wait = time.Duration(max(60, a.TTL)) * time.Second
	}
	return true, true, time.UnixMilli(a.Absent).Add(wait)
}

func stopTime(d *store.OwnerDNS, server string, complete bool) time.Time {
	var until time.Time
	for _, a := range d.Addresses {
		if a.ServerID != server {
			continue
		}
		seen, out, end := AddressEnd(a)
		if !seen {
			continue
		}
		if !out {
			return time.Time{}
		}
		if end.After(until) {
			until = end
		}
	}
	// Without a published address, absence only counts if both families
	// are accounted for. Otherwise wait for the server to report.
	if until.IsZero() && complete && d.Conclusive != 0 && d.Blind == 0 {
		return time.UnixMilli(d.Conclusive)
	}
	return until
}

func minBlindTime(d *store.OwnerDNS) int64 {
	if d.Conclusive != 0 {
		return d.Conclusive
	}
	return d.Blind
}

// OwnerServer is one route server's row for a domain whose records its owner
// keeps (ADR 0143): leaving, waiting for its certificate's key, getting ready
// (where ready is given), and failing at each address whose family's looks fail,
// counted only once the domain has a certificate. Traffic path and a trace build
// it alike, so what they ask the owner to set agrees.
func OwnerServer(srv *dockwellv1.Server, domain string, leaving bool, keys map[string]map[string]bool, ready func(string, string) bool,
	addrs []netip.Addr, standing func(server, domain string, family Family) (bool, bool), certified bool,
) *dockwellv1.OwnerDnsServer {
	id := srv.GetId()
	s := &dockwellv1.OwnerDnsServer{ServerId: id, Name: srv.GetName(), Leaving: leaving, WaitingForKey: !keys[id][certificate.FleetHolder(domain)]}
	if ready != nil {
		s.GettingReady = !ready(domain, id)
	}
	for _, a := range addrs {
		ip := a.Unmap().String()
		s.Addresses = append(s.Addresses, ip)
		family := IPv4
		if a.Is6() {
			family = IPv6
		}
		if ok, known := standing(id, domain, family); certified && known && !ok {
			s.Failing = append(s.Failing, a.String())
		}
	}
	return s
}

// OwnerRecordEligible says whether the owner should keep a record of a route
// server's address: one with its key, not leaving or getting ready, and not
// failing there (ADR 0143 section 6).
func OwnerRecordEligible(s *dockwellv1.OwnerDnsServer, ip string) bool {
	return !s.GetWaitingForKey() && !s.GetLeaving() && !s.GetGettingReady() && !slices.Contains(s.GetFailing(), ip)
}

func ownerPath(d *store.OwnerDNS, servers []*dockwellv1.OwnerDnsServer, now time.Time) *dockwellv1.TrafficOwnerDns {
	p := &dockwellv1.TrafficOwnerDns{Servers: servers}
	if d.Conclusive != 0 {
		p.CheckedAt = timestamppb.New(time.UnixMilli(d.Conclusive))
	}
	for ip, a := range d.Addresses {
		if d.Conclusive != 0 && a.InReading {
			p.Seen = append(p.Seen, ip)
		}
	}
	slices.Sort(p.Seen)
	route := map[string]bool{}
	for _, s := range servers {
		if s.WaitingForKey {
			continue
		}
		for _, ip := range s.Addresses {
			route[ip] = true
			if !OwnerRecordEligible(s, ip) {
				continue
			}
			typ := "A"
			if ipFamily(ip) == 6 {
				typ = "AAAA"
			}
			p.Records = append(p.Records, &dockwellv1.TrafficRecord{Type: typ, Address: ip, ServerId: s.ServerId, ServerName: s.Name})
			if !slices.Contains(p.Seen, ip) && !slices.Contains(p.Missing, s.Name) {
				p.Missing = append(p.Missing, s.Name)
			}
		}
	}
	anyRoute, failing := false, false
	for _, ip := range p.Seen {
		if !route[ip] {
			p.Stale = append(p.Stale, ip)
		} else {
			anyRoute = true
			d.Ever = true
		}
		for _, s := range servers {
			if slices.Contains(s.Failing, ip) {
				failing = true
			}
		}
	}
	switch {
	case d.Blind != 0 && now.Sub(time.UnixMilli(minBlindTime(d))) >= OwnerSeenFor:
		p.State = dockwellv1.OwnerDnsState_OWNER_DNS_STATE_CANT_TELL
	case !anyRoute && d.Ever:
		p.State = dockwellv1.OwnerDnsState_OWNER_DNS_STATE_GONE
	case !anyRoute:
		p.State = dockwellv1.OwnerDnsState_OWNER_DNS_STATE_NOT_YET_SEEN
	case len(p.Stale) != 0 || failing:
		p.State = dockwellv1.OwnerDnsState_OWNER_DNS_STATE_STALE
	case len(p.Missing) != 0:
		p.State = dockwellv1.OwnerDnsState_OWNER_DNS_STATE_MISSING
	default:
		p.State = dockwellv1.OwnerDnsState_OWNER_DNS_STATE_MATCHES
	}
	return p
}

// Problems evaluates persisted clocks even if nobody has Traffic path open.
func (o *OwnerDNS) Problems(ctx context.Context) ([]string, error) {
	var unused map[string]int64
	if err := o.Records.DB.View(ctx, func(tx *store.Tx) error {
		var err error
		unused, err = tx.OwnerDNSReadings(ctx)
		return err
	}); err != nil {
		return nil, err
	}
	routes, err := o.Routes(ctx)
	if err != nil {
		return nil, err
	}
	for domain := range routes {
		delete(unused, domain)
	}
	o.authMu.Lock()
	for domain := range o.auth {
		if _, ok := routes[domain]; !ok && routes[strings.ToLower(domain)] == nil {
			delete(o.auth, domain)
		}
	}
	o.authMu.Unlock()
	if len(unused) > 0 {
		if err := o.Records.DB.Update(ctx, func(tx *store.Tx) error {
			for domain, checked := range unused {
				if err := tx.DeleteOwnerDNS(ctx, domain, checked); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	var out []string
	for _, r := range routes {
		path, renewal, d, err := o.Check(ctx, r, Scheduled)
		if err != nil {
			return nil, err
		}
		if ownerAlert(path.State, time.UnixMilli(d.Since), renewal, o.Records.now()) {
			out = append(out, r.Domain)
		}
	}
	return out, nil
}

func needsRecords(state dockwellv1.OwnerDnsState) bool {
	return state == dockwellv1.OwnerDnsState_OWNER_DNS_STATE_STALE || state == dockwellv1.OwnerDnsState_OWNER_DNS_STATE_MISSING
}

func ownerAlert(state dockwellv1.OwnerDnsState, since time.Time, renewal *dockwellv1.TrafficCertificateRenewal, now time.Time) bool {
	if renewal.GetWaitingOn() != nil && renewal.GetExpiresAt() != nil && !renewal.GetExpiresAt().AsTime().After(now.Add(14*24*time.Hour)) {
		return true
	}
	switch state {
	case dockwellv1.OwnerDnsState_OWNER_DNS_STATE_GONE:
		return true
	case dockwellv1.OwnerDnsState_OWNER_DNS_STATE_STALE, dockwellv1.OwnerDnsState_OWNER_DNS_STATE_MISSING:
		return now.Sub(since) >= 30*time.Minute
	case dockwellv1.OwnerDnsState_OWNER_DNS_STATE_CANT_TELL:
		return now.Sub(since) >= 6*time.Hour
	default:
		return false
	}
}
