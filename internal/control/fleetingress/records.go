// SPDX-License-Identifier: AGPL-3.0-only

package fleetingress

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/control/dnswork"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/store"
)

// The record keeper's timings (ADR 0120). A server that stops serving a domain has
// its records of that domain out within 30 s: three looks a RecordsEvery apart,
// then the write. One that serves it again is back after two looks, and not before
// its hold-down ends, so a server that flaps isn't written in and out every look.
const (
	RecordsEvery = 5 * time.Second
	// badLooks and goodLooks are how many looks in a row it takes.
	badLooks  = 3
	goodLooks = 2
	// holdFirst is how long a record taken out stays out at least; it doubles
	// while its server goes on flapping, up to holdMost. flapWithin is how soon a
	// server must fail again after it's back for that to count as flapping.
	holdFirst  = 2 * time.Minute
	holdMost   = 30 * time.Minute
	flapWithin = 10 * time.Minute
	// retryFirst and retryMost bound how often a domain whose records the provider
	// refused is tried again.
	retryFirst = 5 * time.Second
	retryMost  = 5 * time.Minute
	// lookers bounds the probes side by side.
	lookers = 16
)

// Recorder takes a fleet route's record out at the DNS provider, puts it back, and
// points it at a server's new address.
type Recorder interface {
	Withdraw(ctx context.Context, id string) error
	PutBack(ctx context.Context, id string) error
	Readdress(ctx context.Context, id, content string) error
}

// Records keeps each fleet route's DNS records to the servers that serve its
// domain: one that fails three looks in a row for the domain has its records of it
// taken out, and one that passes two in a row, past its hold-down, has them put back
// or written for the first time. A record is kept when every server for its type
// looks down, since a server that's down for some can still answer others. A
// server under admission has its records withdrawn even when it holds the last
// of a type. With the control plane away the records stay as they are.
type Records struct {
	DB       *store.DB
	Decoder  Decoder
	Recorder Recorder
	// Healthy says whether a server serves a domain now on its address of a family,
	// as a visitor finds it: its certificate, and an answer from each of the
	// domain's fleet routes, at their paths. known is false where nothing can be
	// said yet.
	Healthy func(ctx context.Context, server, domain string, paths []string, family Family) (healthy, known bool)
	// Addresses are each server's public addresses, which its records hold.
	Addresses func() map[string][]netip.Addr
	// Excluded are returning servers that the hub hasn't admitted to ingress.
	Excluded func() map[string]bool
	// IPv6 says whether the control server can reach IPv6. Where it can't, no
	// server's IPv6 address is looked at, and AAAA records follow the IPv4 looks,
	// as the control server's own network says nothing of the servers' (N15). Nil
	// says it can.
	IPv6 func() bool
	// Routes reads the fleet routes; nil reads them from DB with Decoder.
	Routes func(ctx context.Context) ([]Route, error)
	// External reports which record families an active provider entry owns.
	// It is read under the same lock as DNS cutover.
	External func(context.Context, string) (ipv4, ipv6 bool, err error)
	dnsMu    sync.Mutex
	Logger   *slog.Logger
	Now      func() time.Time

	// mu guards what follows. Nothing outside the record keeper is called while
	// it's held: no probe, no provider and no store.
	mu       sync.Mutex
	noIPv6   bool
	noRoutes bool
	wake     chan struct{}
	looks    map[lookKey]*looks
	proofs   map[lookKey]*proof
	// peers are other servers' looks over IPv6 (PeerLook).
	peers    map[lookKey]*proof
	holds    map[lookKey]*hold
	troubles map[troubleKey]*Trouble
	retry    map[retryKey]retryAt
}

// Family is an address family: what a server's A records and its AAAA records
// each follow, as a server's IPv6 can be down while its IPv4 works.
type Family int

// The families.
const (
	IPv4 Family = 4
	IPv6 Family = 6
)

// familyOf is the family a record type holds.
func familyOf(recordType string) Family {
	if recordType == "AAAA" {
		return IPv6
	}
	return IPv4
}

// lookKey is a server, as it serves one domain on its address of one family.
type lookKey struct {
	server, domain string
	family         Family
}

type looks struct {
	healthy   bool
	known     bool
	bad, good int
}

// hold is how long a server's records of a domain stay out once taken out.
type hold struct {
	until, back time.Time
	last        time.Duration
}

type retryAt struct {
	at   time.Time
	wait time.Duration
}

// providerScope identifies one (provider, zone) group of a route's records so a
// refusal or outage at one provider never delays failover at the other (ADR 0138).
type providerScope struct {
	provider, zoneID string
}

// retryKey scopes record-keeper retry backoff to one route and (provider, zone)
// group (empty provider/zoneID covers route-level DB or External errors).
type retryKey struct {
	routeID, provider, zoneID string
}

// troubleKey tracks per-(domain, provider, zone) refusal state so alerts name
// the failing provider accurately while keeping one finding per domain.
type troubleKey struct {
	domain, provider, zoneID string
}

// Trouble is a fleet domain whose records the provider wouldn't change, since when,
// in its own words, for an alert; or none, where Problem is empty.
type Trouble struct {
	Domain, Provider, Problem string
	Since                     time.Time
}

func (r *Records) logger() *slog.Logger {
	if r.Logger != nil {
		return r.Logger
	}
	return slog.Default()
}

func (r *Records) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Run looks every RecordsEvery until ctx is done.
func (r *Records) Run(ctx context.Context) {
	for {
		if err := r.Look(ctx); err != nil && ctx.Err() == nil {
			r.logger().WarnContext(ctx, "can't read the fleet routes to keep their DNS records; it tries again in 5 s", slog.String("error", err.Error()))
		}
		wait := RecordsEvery
		r.mu.Lock()
		if r.noRoutes {
			wait = IdleEvery
		}
		r.mu.Unlock()
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-r.wakeChan():
			timer.Stop()
		}
	}
}

// Wake has the record keeper look now, as a change applied, which may have made
// a fleet route: with none, it looks only every IdleEvery.
func (r *Records) Wake() {
	select {
	case r.wakeChan() <- struct{}{}:
	default:
	}
}

func (r *Records) wakeChan() chan struct{} {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wake == nil {
		r.wake = make(chan struct{}, 1)
	}
	return r.wake
}

// Standing says whether a server serves a domain, as the record keeper sees it
// after its looks in a row: on every family it's known on.
func (r *Records) Standing(server, domain string) (healthy, known bool) {
	healthy = true
	for _, f := range []Family{IPv4, IPv6} {
		if h, k := r.standingOf(server, domain, f); k {
			healthy, known = healthy && h, true
		}
	}
	return healthy && known, known
}

// IPv6Unchecked says the control server can't reach IPv6, as of the last look,
// so AAAA records follow the IPv4 looks.
func (r *Records) IPv6Unchecked() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.noIPv6
}

// standingOf is what a server's records of a domain of one family follow.
func (r *Records) standingOf(server, domain string, family Family) (healthy, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if family == IPv6 && r.noIPv6 {
		// A look over IPv6 from another server, while it holds, replaces the
		// standing borrowed from IPv4 (ADR 0147 section 5).
		if r.peerProven(server, domain, r.now()) != nil {
			return true, true
		}
		family = IPv4
	}
	l := r.looks[lookKey{server, domain, family}]
	if l == nil {
		return false, false
	}
	return l.healthy, l.known
}

// Troubles are the fleet domains last looked at, each with what the failing
// provider said if it refused to change their records.
func (r *Records) Troubles() []Trouble {
	r.mu.Lock()
	defer r.mu.Unlock()
	byDomain := map[string]Trouble{}
	for _, t := range r.troubles {
		cur, exists := byDomain[t.Domain]
		switch {
		case !exists:
			byDomain[t.Domain] = *t
		case t.Problem != "" && cur.Problem == "":
			byDomain[t.Domain] = *t
		case t.Problem != "" && cur.Problem != "" && (t.Since.Before(cur.Since) || (t.Since.Equal(cur.Since) && t.Provider < cur.Provider)):
			byDomain[t.Domain] = *t
		}
	}
	out := make([]Trouble, 0, len(byDomain))
	for _, t := range byDomain {
		out = append(out, t)
	}
	slices.SortFunc(out, func(a, b Trouble) int { return strings.Compare(a.Domain, b.Domain) })
	return out
}

// Look looks at each fleet route's servers once, side by side, and takes out, puts
// back, writes or moves their records as they serve its domain. A domain the
// provider refuses holds up no other: it's tried again later, and says why.
func (r *Records) Look(ctx context.Context) error {
	read := r.Routes
	if read == nil {
		read = func(ctx context.Context) ([]Route, error) { return ReadRoutes(ctx, r.DB, r.Decoder) }
	}
	routes, err := read(ctx)
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.noRoutes = len(routes) == 0
	r.mu.Unlock()
	addresses := map[string][]netip.Addr{}
	if r.Addresses != nil {
		addresses = r.Addresses()
	}
	// Whether the control server reaches IPv6 matters, and is asked and said, only
	// once a fleet route's server has an IPv6 address, which its AAAA records hold
	// (N21).
	has6 := false
	for i := range routes {
		for _, srv := range routes[i].Ingress {
			has6 = has6 || slices.ContainsFunc(addresses[srv], func(a netip.Addr) bool { return a.Unmap().Is6() })
		}
	}
	reach6 := !has6 || r.IPv6 == nil || r.IPv6()
	r.mu.Lock()
	if has6 && r.noIPv6 == reach6 {
		if reach6 {
			r.logger().InfoContext(ctx, "the control server reaches IPv6 again, so each server's AAAA records follow a look at its IPv6 address")
		} else {
			r.logger().WarnContext(ctx, "the control server can't reach IPv6, so it looks at no server's IPv6 address, and AAAA records follow the IPv4 looks")
		}
	}
	if has6 {
		r.noIPv6 = !reach6
	}
	r.mu.Unlock()
	// Each server of a domain, on each family it has an address of, for every fleet
	// route of the domain at its path.
	var pairs []lookKey
	paths := map[string][]string{}
	for i := range routes {
		d := routes[i].Domain
		if !slices.Contains(paths[d], routes[i].Path) {
			paths[d] = append(paths[d], routes[i].Path)
		}
		for _, s := range routes[i].Ingress {
			families := []Family{IPv4}
			if reach6 && slices.ContainsFunc(addresses[s], func(a netip.Addr) bool { return a.Unmap().Is6() }) {
				families = append(families, IPv6)
			}
			for _, f := range families {
				if k := (lookKey{s, d, f}); !slices.Contains(pairs, k) {
					pairs = append(pairs, k)
				}
			}
		}
	}
	for d := range paths {
		slices.Sort(paths[d])
	}
	type result struct {
		healthy, known bool
		// at is when this probe finished, which its evidence is stamped with,
		// not when the slowest of the look did (ADR 0147).
		at time.Time
	}
	results := make([]result, len(pairs))
	slots := make(chan struct{}, lookers)
	var wg sync.WaitGroup
	for i, k := range pairs {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			h, kn := r.Healthy(ctx, k.server, k.domain, paths[k.domain], k.family)
			results[i] = result{h, kn, r.now()}
		})
	}
	wg.Wait()
	r.mu.Lock()
	if r.looks == nil {
		r.looks, r.holds, r.troubles, r.retry = map[lookKey]*looks{}, map[lookKey]*hold{}, map[troubleKey]*Trouble{}, map[retryKey]retryAt{}
	}
	active := make(map[lookKey]bool, len(pairs))
	for i, k := range pairs {
		active[k] = true
		r.look(k, results[i].healthy, results[i].known)
		r.prove(k, lookedAt(addresses[k.server], k.family), strings.Join(paths[k.domain], "\n"), results[i].healthy, results[i].known, results[i].at)
	}
	// Evidence of what's no longer looked at, a route or a server gone, or IPv6
	// the control server can't reach any more, goes: the map stays bounded by the
	// live domains times their servers and families.
	for k := range r.proofs {
		if !active[k] {
			delete(r.proofs, k)
		}
	}
	r.forgetPeers(r.now())
	r.mu.Unlock()
	now := r.now()
	seenDomains := map[string]bool{}
	seenRoutes := map[string]bool{}
	seenTroubles := map[troubleKey]bool{}
	type scopeJob struct {
		scope   providerScope
		run     scopeWorker
		started bool
		err     error
	}
	type routeWork struct {
		skipped bool
		wait    retryAt
		waiting bool
		rows    []store.CloudflareRecord
		err     error
		skip    map[providerScope]bool
		jobs    []scopeJob
	}
	work := make([]routeWork, len(routes))
	// Hold the cutover lock for the whole DNS tick. A provider and zone get
	// one independent queue across all domains and one deadline for that queue.
	_ = r.ChangeDNS(func() error {
		queues := map[providerScope][]*scopeJob{}
		for i := range routes {
			rt, w := &routes[i], &work[i]
			r.mu.Lock()
			w.wait, w.waiting = r.retry[retryKey{routeID: rt.ID}]
			r.mu.Unlock()
			if w.waiting && now.Before(w.wait.at) {
				w.skipped = true
				continue
			}
			w.err = r.DB.View(ctx, func(tx *store.Tx) error {
				var err error
				w.rows, err = tx.CloudflareRecordsOf(ctx, rt.ID)
				return err
			})
			if w.err != nil {
				continue
			}
			if r.External != nil {
				ipv4, ipv6, err := r.External(ctx, rt.Domain)
				if err != nil {
					w.err = err
					continue
				}
				w.rows = slices.DeleteFunc(w.rows, func(row store.CloudflareRecord) bool {
					return ipv4 && row.Type == "A" || ipv6 && row.Type == "AAAA"
				})
			}
			w.skip = map[providerScope]bool{}
			r.mu.Lock()
			for j := range w.rows {
				row := &w.rows[j]
				if row.Type != "A" && row.Type != "AAAA" {
					continue
				}
				if wait, ok := r.retry[retryKey{rt.ID, row.Provider, row.ZoneID}]; ok && now.Before(wait.at) {
					w.skip[providerScope{row.Provider, row.ZoneID}] = true
				}
			}
			r.mu.Unlock()
			for scope, run := range r.keep(rt, w.rows, addresses, w.skip) {
				w.jobs = append(w.jobs, scopeJob{scope: scope, run: run})
			}
			for j := range w.jobs {
				job := &w.jobs[j]
				queues[job.scope] = append(queues[job.scope], job)
			}
		}
		var wg sync.WaitGroup
		for _, queue := range queues {
			wg.Go(func() {
				scopeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
				defer cancel()
				pending := &guardedQueue{}

				for _, job := range queue {
					if scopeCtx.Err() != nil {
						break
					}
					job.started = true
					job.err = job.run(scopeCtx, pending)
				}
				if len(pending.intents) > 0 {
					recorder, ok := r.Recorder.(guardedRecorder)
					var err error
					if ok {
						err = recorder.GuardedBatch(scopeCtx, pending.intents)
					} else {
						err = errors.New("the recorder can't make guarded DNS changes")
					}
					if err != nil {
						for _, job := range queue {
							job.err = errors.Join(job.err, err)
						}
					}
				}
			})
		}
		wg.Wait()
		return nil
	})
	for i := range routes {
		rt, w := &routes[i], &work[i]
		seenDomains[rt.Domain] = true
		seenRoutes[rt.ID] = true
		routeKey := retryKey{routeID: rt.ID}
		if w.skipped {
			seenTroubles[troubleKey{domain: rt.Domain}] = true
			continue
		}

		r.mu.Lock()
		if w.err != nil {
			next := retryFirst
			if w.waiting {
				next = min(2*w.wait.wait, retryMost)
			}
			r.retry[routeKey] = retryAt{at: now.Add(next), wait: next}
			tk := troubleKey{domain: rt.Domain}
			seenTroubles[tk] = true
			t := r.troubles[tk]
			if t == nil || t.Problem == "" {
				provider := ""
				if len(w.rows) > 0 {
					provider = w.rows[0].Provider
				}
				t = &Trouble{Domain: rt.Domain, Provider: provider, Since: now}
				r.troubles[tk] = t
				r.warnKeeperFailure(ctx, rt.Domain, provider, w.err)
			}
			t.Problem = w.err.Error()
		} else {
			delete(r.retry, routeKey)
			clearKey := troubleKey{domain: rt.Domain}
			seenTroubles[clearKey] = true
			if t := r.troubles[clearKey]; t == nil || t.Problem != "" {
				r.troubles[clearKey] = &Trouble{Domain: rt.Domain}
			}
			for sc := range w.skip {
				seenTroubles[troubleKey{rt.Domain, sc.provider, sc.zoneID}] = true
			}
			for _, job := range w.jobs {
				sc, err := job.scope, job.err
				rk := retryKey{rt.ID, sc.provider, sc.zoneID}
				tk := troubleKey{rt.Domain, sc.provider, sc.zoneID}
				seenTroubles[tk] = true
				if !job.started {
					continue
				}
				if err != nil {
					prev, had := r.retry[rk]
					next := retryFirst
					if had {
						next = min(2*prev.wait, retryMost)
					}
					r.retry[rk] = retryAt{at: now.Add(next), wait: next}
					t := r.troubles[tk]
					if t == nil || t.Problem == "" {
						t = &Trouble{Domain: rt.Domain, Provider: sc.provider, Since: now}
						r.troubles[tk] = t
						r.warnKeeperFailure(ctx, rt.Domain, sc.provider, err)
					}
					t.Problem = err.Error()
				} else {
					delete(r.retry, rk)
					if t := r.troubles[tk]; t == nil || t.Problem != "" {
						r.troubles[tk] = &Trouble{Domain: rt.Domain, Provider: sc.provider}
					}
				}
			}
		}
		r.mu.Unlock()
	}
	r.mu.Lock()
	for tk := range r.troubles {
		if !seenDomains[tk.domain] || !seenTroubles[tk] {
			delete(r.troubles, tk)
		}
	}
	for rk := range r.retry {
		if !seenRoutes[rk.routeID] {
			delete(r.retry, rk)
		}
	}
	r.mu.Unlock()
	return nil
}

// look counts one look at a server for a domain. The caller holds r.mu.
func (r *Records) look(k lookKey, healthy, known bool) {
	l := r.looks[k]
	if l == nil {
		l = &looks{}
		r.looks[k] = l
	}
	if !known {
		l.bad, l.good = 0, 0
		return
	}
	if healthy {
		l.good, l.bad = l.good+1, 0
	} else {
		l.bad, l.good = l.bad+1, 0
	}
	switch {
	case !l.known && l.good >= goodLooks, !l.known && l.bad >= badLooks:
		l.known, l.healthy = true, healthy
	case l.healthy && l.bad >= badLooks:
		l.healthy = false
	case !l.healthy && l.good >= goodLooks:
		l.healthy = true
	}
}

// held is one row of a route's, with the server it points at.
type held struct {
	row    *store.CloudflareRecord
	server string
	// moved is the server's address now, where the row holds an older one.
	moved string
	// stale says the row points at an address no server of the route has now.
	stale bool
}

// keep takes out the records of a route's servers that don't serve its domain, as
// long as each name keeps one of each type, puts back or writes those of servers
// that do, past their hold-down, and moves a record to its server's new address.
// It queues work by scope so each provider can run independently (ADR 0138).
func (r *Records) keep(rt *Route, rows []store.CloudflareRecord, addresses map[string][]netip.Addr, skipScopes map[providerScope]bool) map[providerScope]scopeWorker {
	var excluded map[string]bool
	if r.Excluded != nil {
		excluded = r.Excluded()
	}
	byAddress := map[netip.Addr]string{}
	for _, s := range rt.Ingress {
		for _, a := range addresses[s] {
			byAddress[a.Unmap()] = s
		}
	}
	type recordGroup struct{ provider, zoneID, name, typ string }
	groups := map[recordGroup][]held{}
	scopeGroups := map[providerScope][]recordGroup{}
	var scopes []providerScope
	for i := range rows {
		row := &rows[i]
		if (row.Type != "A" && row.Type != "AAAA") || (row.Fleet && row.ServerID == "") {
			continue
		}
		sc := providerScope{row.Provider, row.ZoneID}
		if skipScopes[sc] {
			continue
		}
		if _, ok := scopeGroups[sc]; !ok {
			scopeGroups[sc] = nil
			scopes = append(scopes, sc)
		}
		a, err := netip.ParseAddr(row.Content)
		if err != nil {
			continue
		}
		h := held{row: row}
		if s, ok := byAddress[a.Unmap()]; ok {
			h.server = s
		} else if row.ServerID != "" && slices.Contains(rt.Ingress, row.ServerID) {
			// Its server has another address now: the record follows it.
			h.server = row.ServerID
			for _, now := range addresses[row.ServerID] {
				if now.Is4() == a.Is4() {
					h.moved = now.Unmap().String()
				}
			}
			h.stale = h.moved == ""
		} else {
			h.server = row.ServerID
			h.stale = true
		}
		k := recordGroup{row.Provider, row.ZoneID, strings.ToLower(row.Name), row.Type}
		if _, ok := groups[k]; !ok {
			scopeGroups[sc] = append(scopeGroups[sc], k)
		}
		groups[k] = append(groups[k], h)
	}
	now := r.now()
	// During a live DNS provider move (ADR 0138), two provider groups exist for
	// the same (domain, family). Record hold-down transitions at most once per
	// (server, domain, family) per tick so flapping backoff never doubles, and
	// isolate errors per (provider, zone) scope so a failure on one provider
	// never blocks or backs off withdrawing an unhealthy server at the other.
	var holdsMu sync.Mutex
	backDone := map[lookKey]bool{}
	outDone := map[lookKey]bool{}
	keepScope := func(ctx context.Context, keys []recordGroup, q *guardedQueue) error {
		ctx = store.SkipBusyDNSLeases(ctx)
		var result error
	groupLoop:
		for _, k := range keys {
			if ctx.Err() != nil {
				return errors.Join(result, ctx.Err())
			}
			list := groups[k]
			family := familyOf(k.typ)
			// What the record follows: standingOf borrows IPv4's for an AAAA where
			// the control server can't reach IPv6, unless another server's look
			// over IPv6 shows it (ADR 0147 section 5).
			follows := family
			if family == IPv6 && r.IPv6Unchecked() {
				family = IPv4 // its hold-down too, as its looks are the IPv4 ones
			}
			standing := func(h held) (healthy, known bool) {
				if h.stale || excluded[h.server] {
					return false, true
				}
				return r.standingOf(h.server, rt.Domain, follows)
			}
			for _, h := range list {
				if h.moved == "" || excluded[h.server] || h.row.State == store.CloudflareChanged {
					continue
				}
				if dnsprovider.IsGuarded(h.row.ProviderKind) {
					q.intents = append(q.intents, dnswork.Intent{Row: *h.row, Goal: dnswork.Readdress, NextValue: h.moved, Existing: true})
					continue
				}
				if err := r.Recorder.Readdress(ctx, h.row.ID, h.moved); err != nil {
					if errors.Is(err, store.ErrDNSLease) {
						continue groupLoop
					}
					if errors.Is(err, dnswork.ErrRemovalPending) {
						r.logger().WarnContext(ctx, "the DNS provider hasn't confirmed removing a server's old address", "server", h.server, "name", h.row.Name, "provider", k.provider, "address", h.row.Content, "error", err)
						continue
					}
					result = errors.Join(result, err)
					continue groupLoop
				}
				r.logger().InfoContext(ctx, "a server's address changed, so its record of a fleet route follows it", slog.String("server", h.server), slog.String("name", h.row.Name), slog.String("provider", k.provider))
			}
			// Back first, so a name moving from one server to another keeps one.
			// Also reconcile an ambiguous in-progress Hetzner withdrawal (E4) when
			// its server is healthy again so it is never stranded as gone.
			for _, h := range list {
				healthy, known := standing(h)
				withdrawing := h.row.State == store.CloudflareWithdrawing
				if !known || !healthy || (h.row.State != store.CloudflareWithdrawn && !withdrawing) || h.moved != "" {
					continue
				}
				if !withdrawing && r.holding(h.server, rt.Domain, family, now) {
					continue
				}
				if dnsprovider.IsGuarded(h.row.ProviderKind) {
					q.intents = append(q.intents, dnswork.Intent{
						Row: *h.row, Goal: dnswork.Publish, Existing: true,
						Committed: func() { r.back(h.server, rt.Domain, family, now) },
					})
					h.row.State = store.CloudflarePublished
					continue
				}
				if err := r.Recorder.PutBack(ctx, h.row.ID); err != nil {
					if errors.Is(err, store.ErrDNSLease) {
						continue groupLoop
					}
					if errors.Is(err, dnswork.ErrRemovalPending) {
						continue
					}
					if isOwnershipChanged(err) {
						h.row.State = store.CloudflareChanged
						r.warnKeeperFailure(ctx, h.row.Name, k.provider, err)
						continue
					}
					result = errors.Join(result, err)
					continue groupLoop
				}
				if !withdrawing {
					lk := lookKey{h.server, rt.Domain, family}
					holdsMu.Lock()
					if !backDone[lk] {
						r.back(h.server, rt.Domain, family, now)
						backDone[lk] = true
					}
					holdsMu.Unlock()
				}
				h.row.State = store.CloudflarePublished
				r.logger().InfoContext(ctx, "a server serves a fleet route's domain, so its record is in DNS", slog.String("server", h.server), slog.String("name", h.row.Name), slog.String("provider", k.provider))
			}
			// A sibling counts as live only once looks show it serves: one never
			// looked at keeps a failing server's record in DNS. Where the control
			// server has no IPv6, an AAAA's standing is borrowed from the IPv4 looks,
			// and counts as main has it until a real IPv6 look replaces it (ADR 0147).
			borrowed := familyOf(k.typ) == IPv6 && family == IPv4
			live := 0
			for _, h := range list {
				healthy, known := standing(h)
				// Only a published receipt can count as a live sibling.
				if h.row.State == store.CloudflarePublished && (known && healthy || borrowed && !known) {
					live++
				}
			}
			for _, h := range list {
				healthy, known := standing(h)
				if !known || healthy || h.row.State == store.CloudflareWithdrawn {
					continue
				}
				// Never retry an address the owner edited.
				if h.row.State == store.CloudflareChanged {
					continue
				}
				if live == 0 && !excluded[h.server] {
					r.logger().WarnContext(ctx, "no server of a fleet route serves its domain, so its records of that type stay, for clients to try each", slog.String("name", h.row.Name), slog.String("type", h.row.Type), slog.String("provider", k.provider))
					continue
				}
				if dnsprovider.IsGuarded(h.row.ProviderKind) {
					if h.moved != "" || (h.row.State != store.CloudflarePublished && h.row.State != store.CloudflareWithdrawing) {
						continue
					}
					q.intents = append(q.intents, dnswork.Intent{
						Row: *h.row, Goal: dnswork.Withdraw, KeepOne: !excluded[h.server],
						Committed: func() { r.out(h.server, rt.Domain, family, now) },
					})
					continue
				}
				if err := r.Recorder.Withdraw(ctx, h.row.ID); err != nil {
					if errors.Is(err, store.ErrDNSLease) {
						break
					}
					if errors.Is(err, dnswork.ErrRemovalPending) {
						// Only this address is awaiting a provider response.
						continue
					}
					if isLastLiveRecord(err) {
						r.logger().WarnContext(ctx, "the provider holds only one live record of this type, so it stays in DNS", slog.String("name", h.row.Name), slog.String("type", h.row.Type), slog.String("provider", k.provider))
						continue
					}
					if isOwnershipChanged(err) {
						// C4: Dockwell let go of this externally edited record; do
						// not log "out of DNS", do not hold-down, and do not retry.
						continue
					}
					result = errors.Join(result, err)
					break
				}
				if h.server != "" {
					lk := lookKey{h.server, rt.Domain, family}
					holdsMu.Lock()
					if !outDone[lk] {
						r.out(h.server, rt.Domain, family, now)
						outDone[lk] = true
					}
					holdsMu.Unlock()
				}
				r.logger().InfoContext(ctx, "a server doesn't serve a fleet route's domain, so its record is out of DNS until it does", slog.String("server", h.server), slog.String("name", h.row.Name), slog.String("provider", k.provider))
			}
		}
		return result
	}
	jobs := make(map[providerScope]scopeWorker, len(scopes))
	for _, scope := range scopes {
		jobs[scope] = func(ctx context.Context, q *guardedQueue) error {
			return keepScope(ctx, scopeGroups[scope], q)
		}
	}
	return jobs
}

func isLastLiveRecord(err error) bool {
	var target interface{ LastLiveRecord() bool }
	return errors.As(err, &target) && target.LastLiveRecord()
}

func (r *Records) warnKeeperFailure(ctx context.Context, domain, provider string, err error) {
	if isOwnershipChanged(err) {
		r.logger().WarnContext(ctx, "a fleet DNS record changed outside Dockwell. Dockwell left it alone. Review taking it over in Traffic path",
			slog.String("domain", domain), slog.String("provider", provider), slog.String("error", err.Error()))
		return
	}
	r.logger().WarnContext(ctx, "the DNS provider refused a change to a fleet domain's records, so they stay as they are. Other domains go on. Check the provider under Integrations",
		slog.String("domain", domain), slog.String("provider", provider), slog.String("error", err.Error()))
}

func isOwnershipChanged(err error) bool {
	var target interface{ OwnershipChanged() bool }
	return errors.As(err, &target) && target.OwnershipChanged()
}

// holding says whether a server's records of a domain are still in their hold-down.
func (r *Records) holding(server, domain string, family Family, now time.Time) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	h := r.holds[lookKey{server, domain, family}]
	return h != nil && now.Before(h.until)
}

// out starts a hold-down: 2 minutes, or twice the last for a server back less than
// flapWithin ago.
func (r *Records) out(server, domain string, family Family, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := lookKey{server, domain, family}
	h := r.holds[k]
	if h == nil {
		h = &hold{}
		r.holds[k] = h
	}
	next := holdFirst
	if h.last > 0 && !h.back.IsZero() && now.Sub(h.back) < flapWithin {
		next = min(2*h.last, holdMost)
	}
	h.until, h.last = now.Add(next), next
}

// back notes when a server's records of a domain went back in.
func (r *Records) back(server, domain string, family Family, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h := r.holds[lookKey{server, domain, family}]; h != nil {
		h.back = now
	}
}

// ChangeDNS serializes a provider cutover with the direct record keeper.
func (r *Records) ChangeDNS(change func() error) error {
	r.dnsMu.Lock()
	defer r.dnsMu.Unlock()
	return change()
}

// IPv4Standing says whether the public IPv4 ingress serves this domain. A
// returning server the hub hasn't admitted doesn't, whatever its probe says.
func (r *Records) IPv4Standing(server, domain string) (bool, bool) {
	return r.FamilyStanding(server, domain, IPv4)
}

// FamilyStanding is the health of a domain on the given server and address family.
// A returning server under admission counts as down, as it does for the direct
// records, so a provider entry doesn't send visitors to its stale copies. The hub
// is read before r.mu, as everywhere else here.
func (r *Records) FamilyStanding(server, domain string, family Family) (bool, bool) {
	if r.Excluded != nil && r.Excluded()[server] {
		return false, true
	}
	return r.standingOf(server, domain, family)
}

// A queue belongs to the single goroutine handling this zone. Hold-downs
// advance only after the guarded request commits.
type guardedRecorder interface {
	GuardedBatch(context.Context, []dnswork.Intent) error
}
type (
	scopeWorker  func(context.Context, *guardedQueue) error
	guardedQueue struct {
		intents []dnswork.Intent
	}
)

// IPv4Failed reports three consecutive failed looks. A lapse of proof or a
// sticky standing after the first good look cannot take an address away.
func (r *Records) IPv4Failed(server, domain string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	l := r.looks[lookKey{server, domain, IPv4}]
	return l != nil && l.bad >= badLooks
}
