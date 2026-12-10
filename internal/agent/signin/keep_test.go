// SPDX-License-Identifier: AGPL-3.0-only

package signin

import (
	"bytes"
	"testing"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

func TestVisitorChecksCanReadWhileThePolicyIsWritten(t *testing.T) {
	const id, domain = "dockwell.env_a.www", "app.example.com"
	k := &Keep{Dir: t.TempDir()}
	current := &resourcev1.RouteSignIn{Generation: 1, Filled: &resourcev1.RouteSignInProvider{Issuer: "https://auth.example.com", ClientId: "app"}}
	if err := k.Put(id, domain, "", current); err != nil {
		t.Fatal(err)
	}
	next := proto.CloneOf(current)
	next.Generation++
	writing, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- k.put(id, domain, "", next, func(dir, name string, mark []byte) error {
			close(writing)
			<-release
			return replaceSecretFile(dir, name, mark)
		})
	}()
	t.Cleanup(func() {
		if release != nil {
			close(release)
			if err := <-done; err != nil {
				t.Error(err)
			}
		}
	})
	select {
	case <-writing:
	case <-time.After(2 * time.Second):
		t.Error("the policy write did not start")
		return
	}
	read := make(chan Route, 1)
	go func() {
		route, _ := k.Route(id)
		read <- route
	}()
	select {
	case route := <-read:
		if route.Generation != current.Generation {
			t.Errorf("the visitor saw generation %d during the write", route.Generation)
		}
	case <-time.After(2 * time.Second):
		t.Error("the visitor check waited for the policy write")
	}
	close(release)
	if err := <-done; err != nil {
		t.Error(err)
	}
	release = nil
	if route, _ := k.Route(id); route.Generation != next.Generation {
		t.Errorf("the visitor saw generation %d after the write", route.Generation)
	}
}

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

func TestRestoreRequiresTheLastInstalledSignInPolicy(t *testing.T) {
	const id, domain = "dockwell.env_a.www", "app.example.com"
	dir := t.TempDir()
	before := &resourcev1.RouteSignIn{Emails: []string{"mira@example.com", "ci@example.com"}}
	after := &resourcev1.RouteSignIn{Emails: []string{"mira@example.com"}, Generation: 1}
	keep := &Keep{Dir: dir}
	if err := keep.Put(id, domain, "", before); err != nil {
		t.Fatal(err)
	}
	if err := keep.Put(id, domain, "", after); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name   string
		domain string
		policy *resourcev1.RouteSignIn
	}{
		{"outdated record", domain, before},
		{"another host", "other.example.com", after},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			restarted := &Keep{Dir: dir}
			if err := restarted.Restore(id, tc.domain, "", tc.policy); err == nil {
				t.Fatal("restored a policy that was never installed or was replaced")
			}
			if _, ok := restarted.Route(id); ok {
				t.Fatal("the policy became available despite the mismatch")
			}
		})
	}
	restarted := &Keep{Dir: dir}
	if err := restarted.Restore(id, domain, "", after); err != nil {
		t.Fatal(err)
	}
	if err := restarted.Drop(id); err != nil {
		t.Fatal(err)
	}
	if err := (&Keep{Dir: dir}).Restore(id, domain, "", after); err == nil {
		t.Fatal("restored a deleted policy")
	}
}
