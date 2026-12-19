// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"context"
	"errors"
	"fmt"
	"net/http"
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

// meter says which windows a request counts in, and which scopes a 429 for it
// holds until its Retry-After.
type meter func(ctx context.Context, share Share, r request) (count []store.QuotaLimit, refused []string, err error)

// gate is the only way a deSEC or DigitalOcean client reaches its provider
// (ADR 0143, section 3). For each request, in order, it takes the share the
// caller is spending (the request's context, or the share the client was
// opened under at its entry point), counts the request in every window of
// every scope it could count against, sends it, and keeps a 429's Retry-After
// for its scopes before returning, so nothing else goes to them until then.
//
// The HTTP side (rest.do) sends only a request whose context carries the
// gate's mark, which only send sets: a request that skips the gate fails.
type gate struct {
	http    rest
	budget  *Budget
	share   Share
	meter   meter
	display string
}

// gateMark is set on a request's context by gate.send alone.
type gateMark struct{}

// errUngated is a request that didn't go through the gate.
var errUngated = errors.New("a DNS provider request skipped its request budget. Dockwell didn't send it. Report this")

func (g *gate) shareFor(ctx context.Context) Share {
	if s, ok := ctx.Value(shareKey{}).(Share); ok {
		return s
	}
	return g.share
}

func (g *gate) send(ctx context.Context, r request) (answer, error) {
	share := g.shareFor(ctx)
	count, refused, err := g.meter(ctx, share, r)
	if err != nil {
		return answer{}, err
	}
	if err := g.budget.Spend(ctx, g.display, r.zone, count); err != nil {
		return answer{}, err
	}
	a, err := g.http.do(context.WithValue(ctx, gateMark{}, true), r.method, r.path, r.body)
	if err != nil {
		return a, err
	}
	switch a.status {
	case http.StatusTooManyRequests:
		after := a.retryAfter()
		g.budget.Refused(ctx, refused, after)
		return a, &BudgetError{Provider: g.display, Zone: r.zone, Until: time.Now().Add(max(after, time.Second)), Refused: true}
	case http.StatusUnauthorized:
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
