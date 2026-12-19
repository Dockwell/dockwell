// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/store"
)

// request is one deSEC or DigitalOcean request, as the gate counts it.
type request struct {
	method, path string
	body         any
	// zone is the domain the request is for, or "" for the account.
	zone string
	// kind is what deSEC limits it as: a read, an RRset write or account
	// management. DigitalOcean counts every kind alike.
	kind desecKind
	// discovery is deSEC asking which account a token is in: it counts as an
	// unknown account's, as the account isn't known until it answers.
	discovery bool
}

// meter is how a provider counts its requests.
type meter struct {
	// resolve finds, before the gate's lane is taken, what planning needs that
	// takes a request of its own: deSEC's account, asked through the gate.
	resolve func(ctx context.Context, r request) (account string, err error)
	// plan says, inside the transaction that checks and counts, which windows
	// the request counts in and which scopes a 429 for it holds.
	plan func(ctx context.Context, tx *store.Tx, share Share, account string, r request) (count []store.QuotaLimit, refused []string, err error)
	// lane names every request whose scopes can overlap: they go one at a time.
	lane string
}

// gate is the only way a counted client reaches its provider
// (ADR 0143, section 3). Requests whose scopes can overlap share a lane, and
// go through it one at a time: in one write transaction the gate chooses the
// scopes, checks every window and counts the request; then it sends; and on a
// 429 it saves the hold from the headers, before the body is read and before
// the lane is free, in a context the request's cancellation doesn't reach. A
// pacing wait isn't spent in the lane: the gate lets it go, waits, and takes it
// again to plan from scratch, counting and sending nothing meanwhile. So no other request can be planned on scopes
// that are about to change, counted between another's check and count, or
// sent before a 429 it would run into is kept.
//
// The HTTP side (rest.do) sends only a request whose context carries the
// gate's mark, which send sets: a request that skips the gate fails.
type gate struct {
	http    rest
	budget  *Budget
	share   Share
	meter   meter
	display string
}

// gateMark is set on a request's context by gate.send or awsCall after gate.enter.
type gateMark struct{}

// errUngated is a request that didn't go through the gate.
var errUngated = errors.New("a DNS provider request skipped its request budget. Dockwell didn't send it. Report this")

// Count holders and waiters so a draft's STS fingerprint (and any other
// transient scope) leaves no lane behind once the last caller is gone.
type requestLane struct {
	token chan struct{}
	users int
}

var (
	lanesMu sync.Mutex
	lanes   = map[string]*requestLane{}
)

func takeLane(ctx context.Context, name string) (func(), error) {
	lanesMu.Lock()
	l := lanes[name]
	if l == nil {
		l = &requestLane{token: make(chan struct{}, 1)}
		lanes[name] = l
	}
	l.users++
	lanesMu.Unlock()
	drop := func() {
		lanesMu.Lock()
		l.users--
		if l.users == 0 {
			delete(lanes, name)
		}
		lanesMu.Unlock()
	}
	select {
	case l.token <- struct{}{}:
		return func() { <-l.token; drop() }, nil
	case <-ctx.Done():
		drop()
		return nil, ctx.Err()
	}
}

func (g *gate) shareFor(ctx context.Context) Share {
	if s, ok := ctx.Value(shareKey{}).(Share); ok {
		return s
	}
	return g.share
}

func (g *gate) enter(ctx context.Context, r request) (func(), []string, error) {
	share := g.shareFor(ctx)
	account := ""
	if g.meter.resolve != nil {
		var err error
		if account, err = g.meter.resolve(ctx, r); err != nil {
			return nil, nil, err
		}
	}
	// Plan, check and count with the lane held. Where only pacing stands in
	// the way, let the lane go while waiting, so other domains' requests (the
	// keeper's withdrawals, DNS-01) aren't held behind this one, then take it
	// again and plan from scratch: nothing is counted or sent meanwhile.
	var release func()
	var refused []string
	for {
		var err error
		if release, err = takeLane(ctx, g.meter.lane); err != nil {
			return nil, nil, err
		}
		wait, err := g.budget.spendPlan(ctx, g.display, r.zone, func(ctx context.Context, tx *store.Tx) ([]store.QuotaLimit, error) {
			count, held, err := g.meter.plan(ctx, tx, share, account, r)
			refused = held
			return count, err
		})
		if err != nil {
			release()
			return nil, nil, err
		}
		if wait == 0 {
			break
		}
		release()
		if err := pause(ctx, wait); err != nil {
			return nil, nil, err
		}
	}
	return release, refused, nil
}

func (g *gate) send(ctx context.Context, r request) (answer, error) {
	release, refused, err := g.enter(ctx, r)
	if err != nil {
		return answer{}, err
	}
	defer release()
	limited := false
	var after time.Duration
	a, err := g.http.do(context.WithValue(ctx, gateMark{}, true), r.method, r.path, r.body, func(status int, h http.Header) error {
		if status != http.StatusTooManyRequests {
			return nil
		}
		limited, after = true, retryAfter(h)
		return g.budget.Refused(ctx, refused, after)
	})
	if limited {
		// The hold is kept, or saying it couldn't be is the error, whatever the body.
		if err != nil && !errors.Is(err, errBodyCut) {
			return a, err
		}
		return a, &BudgetError{Provider: g.display, Zone: r.zone, Until: time.Now().Add(after), Refused: true}
	}
	if err != nil {
		return a, err
	}
	if a.status == http.StatusUnauthorized {
		return a, fmt.Errorf("%s doesn't take this token. Make a new one and paste it: %w", g.display, ErrBadToken)
	}
	return a, nil
}

// EnsureShare names the share a call spends, unless its caller named one: an
// entry point's default, such as plans and checks spending ShareOther.
func EnsureShare(ctx context.Context, s Share) context.Context {
	if _, ok := ctx.Value(shareKey{}).(Share); ok {
		return ctx
	}
	return WithShare(ctx, s)
}

// openShare is the share a client opened at an entry point spends by default.
// A test that opens a counted client without naming one fails, so an entry
// point that forgets is found, not silently spending another share.
func openShare(ctx context.Context) (Share, error) {
	if s, ok := ctx.Value(shareKey{}).(Share); ok {
		return s, nil
	}
	if isTestProcess() {
		return "", errors.New("a guarded DNS client was opened with no share named. Name one with WithShare or EnsureShare at the entry point")
	}
	return ShareOther, nil
}
