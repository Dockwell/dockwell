// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dockwell/dockwell/internal/ingress"
)

const (
	challengePrefix   = "dockwell.acme.http01."
	challengeFile     = "challenges.json"
	challengeFallback = "dockwell.acme.redirect"
)

var challengeToken = regexp.MustCompile("^[A-Za-z0-9_-]{1,256}$")

func challengesFirst(routes []json.RawMessage) []json.RawMessage {
	var front, rest, tail []json.RawMessage
	for _, r := range routes {
		switch rid := routeID(r); {
		case strings.HasPrefix(rid, challengePrefix):
			front = append(front, r)
		case rid == challengeFallback:
			tail = append(tail, r)
		default:
			rest = append(rest, r)
		}
	}
	return slices.Concat(front, rest, tail)
}

// PutChallenge journals before installing. One timer per ingress, even if a
// disconnected control plane never sends any of the removals.
func (c *Caddy) PutChallenge(ctx context.Context, ch ingress.Challenge) error {
	if !challengeToken.MatchString(ch.Token) {
		return errors.New("invalid HTTP-01 token")
	}
	if !ch.Remove {
		if err := ingress.CheckDomainName(ch.Domain); err != nil {
			return err
		}
		if !ch.Expires.After(time.Now()) || !strings.HasPrefix(ch.Answer, ch.Token+".") || !challengeToken.MatchString(strings.TrimPrefix(ch.Answer, ch.Token+".")) {
			return errors.New("invalid or expired HTTP-01 answer")
		}
		if maxExpiry := time.Now().Add(10 * time.Minute); ch.Expires.After(maxExpiry) {
			ch.Expires = maxExpiry
		}
	}
	return c.updateChallenges(ctx, ch)
}

func (c *Caddy) sweepChallenges(ctx context.Context) {
	_ = c.updateChallenges(ctx, ingress.Challenge{})
}

func (c *Caddy) updateChallenges(ctx context.Context, ch ingress.Challenge) error {
	c.challengeMu.Lock()
	defer c.challengeMu.Unlock()
	open := map[string]ingress.Challenge{}
	b, err := readIn(c.Dir, challengeFile, maxCertFile)
	if err == nil {
		if err = json.Unmarshal(b, &open); err != nil {
			return fmt.Errorf("read HTTP-01 answers: %w", err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if open == nil {
		open = map[string]ingress.Challenge{}
	}
	changed := ch.Token != ""
	if ch.Remove {
		delete(open, ch.Token)
	} else if changed {
		if len(open) >= 128 && open[ch.Token].Token == "" {
			return errors.New("too many HTTP-01 answers at once")
		}
		open[ch.Token] = ch
	}
	var next time.Time
	now := time.Now()
	for k, v := range open {
		if !v.Expires.After(now) {
			delete(open, k)
			changed = true
			continue
		}
		if next.IsZero() || v.Expires.Before(next) {
			next = v.Expires
		}
	}
	if changed {
		data, err := json.Marshal(open)
		if err != nil {
			return err
		}
		if err := writeIn(c.Dir, challengeFile, data, 0o600, agentOwns); err != nil {
			return err
		}
	}
	if c.challengeTimer != nil {
		c.challengeTimer.Stop()
	}
	err = c.syncChallenges(ctx, open)
	if err != nil && (next.IsZero() || time.Until(next) > time.Second*10) {
		next = time.Now().Add(time.Second * 10)
	}
	if !next.IsZero() {
		c.challengeTimer = time.AfterFunc(time.Until(next), func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			c.sweepChallenges(ctx)
		})
	}
	return err
}

func (c *Caddy) syncChallenges(ctx context.Context, open map[string]ingress.Challenge) error {
	for attempt := 0; ; attempt++ {
		servers, etag, up, err := c.readServers(ctx)
		if err != nil {
			return err
		}
		if !up || servers == nil {
			if len(open) == 0 {
				return nil
			}
			return errors.New("Caddy isn't serving routes right now")
		}
		srv := map[string]json.RawMessage{}
		if err := unmarshalIf(servers[httpServerName], &srv); err != nil {
			return err
		}
		routes, err := decodeRoutes(srv["routes"])
		if err != nil {
			return err
		}
		var kept []json.RawMessage
		var fallback json.RawMessage
		for _, raw := range routes {
			id := routeID(raw)
			switch {
			case id == challengeFallback:
				fallback = raw
			case strings.HasPrefix(id, challengePrefix):
			default:
				kept = append(kept, raw)
			}
		}
		if len(open) == 0 && len(kept) == len(routes) {
			return nil
		}
		if len(open) == 0 && len(kept) == 0 && fallback != nil {
			delete(servers, httpServerName)
		} else {
			if len(srv["listen"]) == 0 {
				srv["listen"], err = json.Marshal(c.httpListenAddrs())
				if err != nil {
					return err
				}
				_, https := c.ports()
				port := ""
				if https != 443 {
					port = fmt.Sprintf(":%d", https)
				}
				fallback, err = json.Marshal(map[string]any{"@id": challengeFallback, "handle": []any{map[string]any{"handler": "static_response", "status_code": 308, "headers": map[string][]string{"Location": {"https://{http.request.host}" + port + "{http.request.uri}"}}}}})
				if err != nil {
					return err
				}
			}
			var tokens []string
			for k := range open {
				tokens = append(tokens, k)
			}
			slices.Sort(tokens)
			var next []json.RawMessage
			for _, token := range tokens {
				v := open[token]
				raw, err := json.Marshal(map[string]any{"@id": challengePrefix + token, "terminal": true, "match": []any{map[string][]string{"host": {v.Domain}, "path": {"/.well-known/acme-challenge/" + token}}}, "handle": []any{map[string]any{"handler": "static_response", "status_code": 200, "body": v.Answer}}})
				if err != nil {
					return err
				}
				next = append(next, raw)
			}
			next = append(next, kept...)
			if fallback != nil && len(open) > 0 {
				next = append(next, fallback)
			}
			srv["routes"], err = json.Marshal(next)
			if err != nil {
				return err
			}
			servers[httpServerName], err = json.Marshal(srv)
			if err != nil {
				return err
			}
		}
		body, err := json.Marshal(servers)
		if err != nil {
			return err
		}
		headers := http.Header{}
		if etag != "" {
			headers.Set("If-Match", etag)
		}
		_, _, err = c.call(ctx, http.MethodPatch, serversPath, body, headers)
		var ae *adminError
		if errors.As(err, &ae) && ae.Status == http.StatusPreconditionFailed && attempt < 3 {
			continue
		}
		return err
	}
}
