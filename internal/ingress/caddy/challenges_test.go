// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/ingress"
)

func TestChallengeSweepOnRealCaddy(t *testing.T) {
	c := startPlain(t)
	const domain = "app.example.com"
	put(t, c, plainRoute("dockwell.env.app", domain, backend(t, "web")))
	ctx := t.Context()
	install := func(token string) {
		t.Helper()
		if err := c.PutChallenge(ctx, ingress.Challenge{Domain: domain, Token: token, Answer: token + ".key", Expires: time.Now().Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
	}
	serves := func(token string) bool {
		return string(c.plainGet(t, domain, "/.well-known/acme-challenge/"+token, nil).body) == token+".key"
	}
	install("one")
	clean, err := c.installHTTP01ChallengeRoute(ctx, domain, "forced", "forced.key")
	if err != nil {
		t.Fatal(err)
	}
	if !serves("one") || !serves("forced") {
		t.Fatal("challenge shadowed by a route or another token")
	}
	clean()
	if !serves("one") || serves("forced") {
		t.Fatal("forced cleanup removed the wrong challenge")
	}
	raw, err := readIn(c.Dir, challengeFile, maxCertFile)
	if err != nil {
		t.Fatal(err)
	}
	var open map[string]ingress.Challenge
	if err = json.Unmarshal(raw, &open); err != nil {
		t.Fatal(err)
	}
	ch := open["one"]
	if ch.Expires.After(time.Now().Add(10*time.Minute)) || len(open) != 1 {
		t.Fatal(open)
	}
	c.challengeTimer.Stop()
	ch.Expires = time.Now().Add(-time.Minute)
	open["one"] = ch
	raw, err = json.Marshal(open)
	if err != nil {
		t.Fatal(err)
	}
	if err = writeIn(c.Dir, challengeFile, raw, 0o600, agentOwns); err != nil {
		t.Fatal(err)
	}
	if _, err = c.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	if serves("one") {
		t.Fatal("expired token survived agent restart")
	}
	if got := c.plainGet(t, domain, "/who", nil).who(t)["name"]; got != "web" {
		t.Fatal(got)
	}
}
