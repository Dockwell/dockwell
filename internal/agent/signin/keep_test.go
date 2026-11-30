// SPDX-License-Identifier: AGPL-3.0-only

package signin

import (
	"bytes"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// A fleet route's servers sign its cookies with the key they're all given, so a
// visitor who signs in on one is signed in on another, and its flow, begun on one,
// ends on another; a new key signs everyone out (ADR 0120, the review's M5).
func TestAVisitorSignedInOnOneServerIsSignedInOnAnother(t *testing.T) {
	signIn := &resourcev1.RouteSignIn{Generation: 1, Filled: &resourcev1.RouteSignInProvider{Issuer: "https://accounts.example.com", ClientId: "app"}}
	key := bytes.Repeat([]byte{7}, KeySize)
	a, b := &Keep{Dir: t.TempDir()}, &Keep{Dir: t.TempDir()}
	for _, k := range []*Keep{a, b} {
		if err := k.PutKey("dockwell.env_a.www", key); err != nil {
			t.Fatal(err)
		}
		if err := k.Put("dockwell.env_a.www", "app.example.com", "", signIn); err != nil {
			t.Fatal(err)
		}
	}
	at, _ := a.Route("dockwell.env_a.www")
	bt, _ := b.Route("dockwell.env_a.www")
	now := time.Now()
	value, err := SealSession(at.Key, Session{Route: "dockwell.env_a.www", Generation: 1, Subject: "1", Email: "mira@example.com", Made: now, Ends: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := OpenSession(bt.Key, "dockwell.env_a.www", 1, value, now); err != nil || got.Email != "mira@example.com" {
		t.Fatalf("a session made on one server doesn't read on the other: %+v, %v", got, err)
	}
	flow, err := SealFlow(at.Key, 1, Flow{Route: "dockwell.env_a.www", State: "s", Nonce: "n", Verifier: "v", Back: "/", Ends: now.Add(flowFor)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OpenFlow(bt.Key, "dockwell.env_a.www", 1, flow, now); err != nil {
		t.Errorf("a flow begun on one server doesn't end on the other: %v", err)
	}
	// Rotated: what was signed with the old key reads nowhere.
	if err := b.PutKey("dockwell.env_a.www", bytes.Repeat([]byte{9}, KeySize)); err != nil {
		t.Fatal(err)
	}
	if err := b.Put("dockwell.env_a.www", "app.example.com", "", signIn); err != nil {
		t.Fatal(err)
	}
	bt, _ = b.Route("dockwell.env_a.www")
	if _, err := OpenSession(bt.Key, "dockwell.env_a.www", 1, value, now); err == nil {
		t.Error("a session reads after the key was rotated")
	}
	if err := a.PutKey("x", []byte("short")); err == nil {
		t.Error("a key that isn't 32 bytes was taken")
	}
}
