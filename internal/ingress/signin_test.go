// SPDX-License-Identifier: AGPL-3.0-only

package ingress

import (
	"slices"
	"strings"
	"sync"
	"testing"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
)

// askingProxy is the fake proxy, able to ask an agent who signed in.
type askingProxy struct{ *fakeProxy }

const askAt = "unix//run/dockwell/signin.sock"

func (askingProxy) SignInDial() string { return askAt }

// keptSignIns is what an agent keeps of the routes that sign people in.
type keptSignIns struct {
	mu     sync.Mutex
	kept   map[string]*resourcev1.RouteSignIn
	at     map[string]string
	setups map[string]*resourcev1.RouteSetup
	keys   map[string][]byte
}

func (k *keptSignIns) PutKey(id string, key []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.keys == nil {
		k.keys = map[string][]byte{}
	}
	k.keys[id] = append([]byte(nil), key...)
	return nil
}

func (k *keptSignIns) PutSetup(id, _, _ string, s *resourcev1.RouteSetup) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.setups == nil {
		k.setups = map[string]*resourcev1.RouteSetup{}
	}
	k.setups[id] = proto.CloneOf(s)
	return nil
}

func (k *keptSignIns) DropSetup(id string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.setups, id)
}

func (k *keptSignIns) GetSetup(id string) *resourcev1.RouteSetup {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s, ok := k.setups[id]; ok {
		return proto.CloneOf(s)
	}
	return nil
}

func (k *keptSignIns) Put(id, domain, path string, s *resourcev1.RouteSignIn) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.kept == nil {
		k.kept, k.at = map[string]*resourcev1.RouteSignIn{}, map[string]string{}
	}
	k.kept[id], k.at[id] = proto.CloneOf(s), domain+path
	return nil
}

func (k *keptSignIns) Drop(id string) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.kept, id)
	return nil
}

func (k *keptSignIns) Get(id string) *resourcev1.RouteSignIn {
	k.mu.Lock()
	defer k.mu.Unlock()
	if s, ok := k.kept[id]; ok {
		return proto.CloneOf(s)
	}
	return nil
}

func signingIn() *resourcev1.Route {
	r := spec("app.example.net", "/admin", "web", 80)
	r.Access = &resourcev1.RouteAccess{SignIn: &resourcev1.RouteSignIn{
		Provider: "ours", Emails: []string{"mira@example.com"},
		Filled: &resourcev1.RouteSignInProvider{Issuer: "https://auth.example.com/", ClientId: "dockwell", ClientSecret: "s3cret", Revision: 3},
	}}
	return r
}

func TestRestoreSignInOnlyChangesTheMissingVerifier(t *testing.T) {
	s := newSetup(t)
	kept := &keptSignIns{}
	s.Proxy, s.SignIns = askingProxy{s.proxy}, kept
	spec, ref := signingIn(), routeRef("admin")
	spec.RateLimit = &resourcev1.RouteRateLimit{RequestsPerMinute: 10}
	s.apply(t, ref.Name, spec)
	if err := kept.Drop(RouteID(ref)); err != nil {
		t.Fatal(err)
	}
	s.proxy.log = nil
	effect := &resource.IngressEffect{Change: resource.IngressRestoresSignIn}
	for _, drift := range []struct {
		name string
		edit func(*Route)
	}{
		{"rate limit", func(r *Route) { r.RateLimit = &RateLimit{RequestsPerMinute: 5, Dial: askAt} }},
		{"hand edit", func(r *Route) { r.Edited = true }},
		{"sign-in socket", func(r *Route) { r.SignIn = "unix//run/elsewhere/signin.sock" }},
		{"rate-limit socket", func(r *Route) {
			r.RateLimit = &RateLimit{RequestsPerMinute: 10, Dial: "unix//run/elsewhere/signin.sock"}
		}},
	} {
		t.Run(drift.name, func(t *testing.T) {
			r := &s.proxy.routes[0]
			original := *r
			drift.edit(r)
			defer func() { *r = original }()
			if err := s.Apply(t.Context(), ref, spec, effect); err == nil {
				t.Fatal("restored the verifier on a route with other drift")
			}
			if got := kept.Get(RouteID(ref)); got != nil {
				t.Fatal("installed a verifier on a route with other drift")
			}
		})
	}
	for range 2 {
		if err := s.Apply(t.Context(), ref, spec, effect); err != nil {
			t.Fatal(err)
		}
	}
	if got := kept.Get(RouteID(ref)); !proto.Equal(got, spec.GetAccess().GetSignIn()) {
		t.Fatal("the approved verifier was not restored")
	}
	if len(s.proxy.log) != 0 {
		t.Fatalf("restoring the verifier changed the proxy: %v", s.proxy.log)
	}
}

// A route that signs people in has the proxy ask the agent, and the agent keeps who
// may sign in before the proxy asks; it reads back as the agent keeps it, so a
// route the agent has forgotten, as after it started again, reads as a difference.
// Taking sign-in off, or the route, forgets it (ADR 0087).
func TestARouteThatSignsInIsTheAgentsToAnswer(t *testing.T) {
	s := newSetup(t)
	keep := &keptSignIns{}
	s.Proxy, s.SignIns = askingProxy{s.proxy}, keep
	want := signingIn()
	s.apply(t, "admin", want)
	id := RouteID(routeRef("admin"))
	routes, _ := s.proxy.Routes(t.Context())
	if len(routes) != 1 || routes[0].SignIn != askAt {
		t.Fatalf("the proxy has %+v, want it to ask at %s", routes, askAt)
	}
	if got := keep.Get(id); !proto.Equal(got, want.GetAccess().GetSignIn()) || keep.at[id] != "app.example.net/admin" {
		t.Errorf("the agent keeps %v at %s", got, keep.at[id])
	}
	observed, err := s.Observe(t.Context(), routeRef("admin"))
	if err != nil || !proto.Equal(observed.GetAccess().GetSignIn(), want.GetAccess().GetSignIn()) {
		t.Errorf("it reads back as %v, %v", observed.GetAccess(), err)
	}

	s.SignIns = &keptSignIns{}
	observed, err = s.Observe(t.Context(), routeRef("admin"))
	if err != nil || observed.GetAccess().GetSignIn() == nil || proto.Equal(observed.GetAccess().GetSignIn(), want.GetAccess().GetSignIn()) {
		t.Errorf("forgotten by the agent, it reads back as %v, %v, want a difference", observed.GetAccess(), err)
	}
	s.SignIns = keep

	s.apply(t, "admin", spec("app.example.net", "/admin", "web", 80))
	if keep.Get(id) != nil {
		t.Error("taking sign-in off leaves it with the agent")
	}
	if routes, _ := s.proxy.Routes(t.Context()); routes[0].SignIn != "" {
		t.Error("taking sign-in off leaves the proxy asking")
	}
	s.apply(t, "admin", want)
	s.apply(t, "admin", nil)
	if keep.Get(id) != nil {
		t.Error("removing the route leaves its sign-in with the agent")
	}
}

// A server that can't ask its agent, and a route with nothing of its provider, are
// refused, as either would leave no one able to sign in.
func TestARouteThatCantSignAnyoneInIsRefused(t *testing.T) {
	s := newSetup(t)
	ref := routeRef("admin")
	effect, _, err := s.Judge(t.Context(), ref, signingIn(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Apply(t.Context(), ref, signingIn(), effect); err == nil || !strings.Contains(err.Error(), "Update the agent") {
		t.Errorf("a server that can't ask its agent says %v", err)
	}
	s.Proxy, s.SignIns = askingProxy{s.proxy}, &keptSignIns{}
	bare := signingIn()
	bare.Access.SignIn.Filled = nil
	if err := s.Apply(t.Context(), ref, bare, effect); err == nil || !strings.Contains(err.Error(), "nothing of that provider") {
		t.Errorf("a route with nothing of its provider says %v", err)
	}
}

// Applying a route that signs people in writes the other routes of its host again,
// so each takes Dockwell's cookies out, as one written before every route did may
// not; routes of another host stay as they are (#598's review, M4).
func TestARouteThatSignsInRewritesItsHostsOtherRoutes(t *testing.T) {
	s := newSetup(t)
	s.Proxy, s.SignIns = askingProxy{s.proxy}, &keptSignIns{}
	s.apply(t, "home", spec("app.example.net", "", "web", 80))
	s.apply(t, "other", spec("other.example.net", "", "web", 80))
	s.proxy.log = nil
	s.apply(t, "admin", signingIn())
	if !slices.Contains(s.proxy.log, "put "+RouteID(routeRef("home"))) {
		t.Errorf("signing in on app.example.net did %v, want its public route written again", s.proxy.log)
	}
	if slices.Contains(s.proxy.log, "put "+RouteID(routeRef("other"))) {
		t.Errorf("signing in on app.example.net wrote another host's route: %v", s.proxy.log)
	}
}

// A route on the host edited by hand isn't written again, and a plan to sign in on
// that host names it, as it may pass the cookies on (#598's review, New 4).
func TestARouteEditedByHandBesideSignInIsNamed(t *testing.T) {
	s := newSetup(t)
	s.Proxy, s.SignIns = askingProxy{s.proxy}, &keptSignIns{}
	s.apply(t, "legacy", spec("app.example.net", "/legacy", "web", 80))
	s.apply(t, "home", spec("app.example.net", "", "web", 80))
	s.proxy.mu.Lock()
	for i := range s.proxy.routes {
		if s.proxy.routes[i].ID == RouteID(routeRef("legacy")) {
			s.proxy.routes[i].Edited = true
		}
	}
	s.proxy.mu.Unlock()
	if got := s.HandEditedBeside(t.Context(), routeRef("admin"), signingIn()); !slices.Equal(got, []string{"app.example.net/legacy"}) {
		t.Errorf("a plan to sign in names %v, want the route edited by hand", got)
	}
	if got := s.HandEditedBeside(t.Context(), routeRef("admin"), spec("app.example.net", "/admin", "web", 80)); got != nil {
		t.Errorf("a route that doesn't sign in names %v", got)
	}
	s.proxy.log = nil
	s.apply(t, "admin", signingIn())
	if slices.Contains(s.proxy.log, "put "+RouteID(routeRef("legacy"))) || !slices.Contains(s.proxy.log, "put "+RouteID(routeRef("home"))) {
		t.Errorf("signing in wrote %v, want the public route again and not the one edited by hand", s.proxy.log)
	}
}
