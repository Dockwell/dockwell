// SPDX-License-Identifier: AGPL-3.0-only

package signin

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
)

// Keep holds the routes this server signs people in to, by their proxy IDs, as the
// ingress puts them when it applies a route, for Server to answer the proxy. Each
// route's cookie key is 32 random bytes in Dir, readable by root alone, made the
// first time the route signs anyone in here; it never leaves the server, so a route
// moved to another signs everyone out (ADR 0087).
type Keep struct {
	// Dir holds the routes' cookie keys.
	Dir string

	// policyWrites serializes key and fingerprint changes without making
	// visitor checks wait for disk I/O.
	policyWrites sync.Mutex
	mu           sync.Mutex
	routes       map[string]kept
	// setups are held routes' setup links (ADR 0105), by the same IDs.
	setups map[string]keptSetup
	// used are setup links' keys used already, by hash, where there's no Dir.
	used map[string]time.Time
	// rateLimits tracks per-route visitor buckets so DropRateLimit frees them.
	rateLimits *RateLimiter
	// Now is the clock, time.Now unless set.
	Now func() time.Time
}

// RateLimiter returns the shared per-route rate limiter for this server.
func (k *Keep) RateLimiter() *RateLimiter {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.rateLimits == nil {
		k.rateLimits = &RateLimiter{}
	}
	return k.rateLimits
}

// DropRateLimit frees the rate-limit buckets for a route whose rate limit or route
// was removed.
func (k *Keep) DropRateLimit(id string) {
	k.mu.Lock()
	rl := k.rateLimits
	k.mu.Unlock()
	if rl != nil {
		rl.Drop(id)
	}
}

// kept is a route as Put was given it, and as Server reads it.
type kept struct {
	spec  *resourcev1.RouteSignIn
	route Route
}

// Put keeps a route's sign-in, at its domain and path.
func (k *Keep) Put(id, domain, path string, s *resourcev1.RouteSignIn) error {
	return k.put(id, domain, path, s, replaceSecretFile)
}

func (k *Keep) put(id, domain, path string, s *resourcev1.RouteSignIn, persist func(dir, path string, data []byte) error) error {
	k.policyWrites.Lock()
	defer k.policyWrites.Unlock()
	raw, err := k.key(id)
	if err != nil {
		return err
	}
	r, mark, err := routePolicy(id, domain, path, s, raw)
	if err != nil {
		return err
	}
	filename := k.policyPath(id)
	if had, err := os.ReadFile(filename); err != nil || !hmac.Equal(had, mark) { //nolint:gosec // the agent's own directory and a hashed route ID
		if err := persist(k.Dir, filename, mark); err != nil {
			return fmt.Errorf("can't keep the route's sign-in policy fingerprint: %w", err)
		}
	}
	k.keep(r, s)
	return nil
}

// Restore takes a sign-in policy from sealed desired state only if this agent
// installed it. A change that failed after updating sign-in can leave an older
// record in desired state. It must never restore the older policy.
func (k *Keep) Restore(id, domain, path string, s *resourcev1.RouteSignIn) error {
	k.policyWrites.Lock()
	defer k.policyWrites.Unlock()
	if k.Dir == "" {
		return errors.New("this agent has nowhere to keep a route's sign-in policy fingerprint")
	}
	mark, err := os.ReadFile(k.policyPath(id))
	if err != nil {
		return fmt.Errorf("can't read the route's sign-in policy fingerprint: %w", err)
	}
	raw, err := os.ReadFile(k.keyPath(id))
	if err != nil {
		return fmt.Errorf("can't read the route's sign-in key: %w", err)
	}
	if len(raw) != KeySize {
		return errors.New("the route's sign-in key has the wrong size")
	}
	r, want, err := routePolicy(id, domain, path, s, raw)
	if err != nil {
		return err
	}
	if !hmac.Equal(mark, want) {
		return errors.New("the saved sign-in policy differs from the agent's last policy")
	}
	k.keep(r, s)
	return nil
}

func (k *Keep) keep(r Route, s *resourcev1.RouteSignIn) {
	spec := proto.CloneOf(s)
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.routes == nil {
		k.routes = map[string]kept{}
	}
	k.routes[r.ID] = kept{spec: spec, route: r}
}

func routePolicy(id, domain, path string, s *resourcev1.RouteSignIn, raw []byte) (Route, []byte, error) {
	f := s.GetFilled()
	key, err := bound(raw, f.GetIssuer(), f.GetClientId())
	if err != nil {
		return Route{}, nil, err
	}
	hours := int(s.GetSessionHours())
	if hours == 0 {
		hours = 24
	}
	r := Route{
		ID: id, Domain: domain, Path: path,
		Issuer: f.GetIssuer(), ClientID: f.GetClientId(), ClientSecret: f.GetClientSecret(),
		Scopes: slices.Clone(f.GetScopes()), GroupsClaim: f.GetGroupsClaim(), AnyAccount: f.GetAnyAccount(),
		Emails: slices.Clone(s.GetEmails()), EmailDomains: slices.Clone(s.GetEmailDomains()), Groups: slices.Clone(s.GetGroups()),
		SessionHours: hours, Generation: s.GetGeneration(), Key: key,
	}
	if r.GroupsClaim == "" {
		r.GroupsClaim = "groups"
	}
	spec, err := proto.MarshalOptions{Deterministic: true}.Marshal(s)
	if err != nil {
		return Route{}, nil, err
	}
	mac := hmac.New(sha256.New, raw)
	fmt.Fprintf(mac, "dockwell sign-in policy v1\n%s\n%s\n%s\n", id, domain, path)
	mac.Write(spec)
	return r, mac.Sum(nil), nil
}

// Drop forgets a route's sign-in. Its key stays, so the route signing people in
// here again keeps who had signed in, until its generation says otherwise.
func (k *Keep) Drop(id string) error {
	k.policyWrites.Lock()
	defer k.policyWrites.Unlock()
	if k.Dir != "" {
		if err := os.Remove(k.policyPath(id)); err == nil {
			if err := syncDirectory(k.Dir); err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	k.mu.Lock()
	delete(k.routes, id)
	k.mu.Unlock()
	return nil
}

// Get returns a route's sign-in as Put was given it, or nil.
func (k *Keep) Get(id string) *resourcev1.RouteSignIn {
	k.mu.Lock()
	defer k.mu.Unlock()
	r, ok := k.routes[id]
	if !ok {
		return nil
	}
	return proto.CloneOf(r.spec)
}

// Route is what Server reads of a route, by its proxy ID.
func (k *Keep) Route(id string) (Route, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	r, ok := k.routes[id]
	return r.route, ok
}

// PutKey keeps a route's cookie key as given, in place of one this server made, as
// a fleet route's every server signs with the same (ADR 0120). Changing it signs
// everyone out of the route.
func (k *Keep) PutKey(id string, key []byte) error {
	if len(key) != KeySize {
		return fmt.Errorf("a route's cookie key is %d bytes, not %d", KeySize, len(key))
	}
	if k.Dir == "" {
		return errors.New("this agent has nowhere to keep a route's cookie key")
	}
	k.policyWrites.Lock()
	defer k.policyWrites.Unlock()
	if had, err := k.key(id); err == nil && hmac.Equal(had, key) {
		return nil
	}
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return fmt.Errorf("can't make the folder for routes' cookie keys: %w", err)
	}
	return replaceSecretFile(k.Dir, k.keyPath(id), key)
}

func replaceSecretFile(dir, path string, data []byte) error {
	tmp, err := os.CreateTemp(dir, ".signin-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	return syncDirectory(dir)
}

func syncDirectory(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // the agent's own directory
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (k *Keep) policyPath(id string) string {
	return k.keyPath(id) + ".policy"
}

// keyPath is where a route's cookie key is kept.
func (k *Keep) keyPath(id string) string {
	sum := sha256.Sum256([]byte(id))
	return filepath.Join(k.Dir, hex.EncodeToString(sum[:12])+".key")
}

// key reads a route's cookie key, or makes it.
func (k *Keep) key(id string) ([]byte, error) {
	if k.Dir == "" {
		return nil, errors.New("this agent has nowhere to keep a route's cookie key")
	}
	path := k.keyPath(id)
	b, err := os.ReadFile(path) //nolint:gosec // Dir and a hash of the route's ID, nothing anyone sends
	switch {
	case err == nil && len(b) == KeySize:
		return b, nil
	case err == nil:
		return nil, fmt.Errorf("the cookie key at %s isn't %d bytes. Remove it, which signs everyone out of the route, and apply the route again", path, KeySize)
	case !errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("can't read a route's cookie key: %w", err)
	}
	if err := os.MkdirAll(k.Dir, 0o700); err != nil {
		return nil, fmt.Errorf("can't make the folder for routes' cookie keys: %w", err)
	}
	b = make([]byte, KeySize)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	// Written whole or not at all, so a crash leaves no short key behind.
	tmp, err := os.CreateTemp(k.Dir, ".key-*")
	if err != nil {
		return nil, fmt.Errorf("can't keep a route's cookie key: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("can't keep a route's cookie key: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return nil, fmt.Errorf("can't keep a route's cookie key: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return nil, fmt.Errorf("can't keep a route's cookie key: %w", err)
	}
	// Another Put made it first: that one counts.
	if err := os.Link(tmp.Name(), path); errors.Is(err, fs.ErrExist) {
		return k.key(id)
	} else if err != nil {
		return nil, fmt.Errorf("can't keep a route's cookie key: %w", err)
	}
	return b, nil
}

// bound is a route's cookie key at an issuer and a client: another issuer or client
// signs everyone out, as its accounts are another's to say (#598's review, L5).
func bound(key []byte, issuer, client string) ([]byte, error) {
	return hkdf.Key(sha256.New, key, nil, "dockwell sign-in at "+issuer+" as "+client, KeySize)
}
