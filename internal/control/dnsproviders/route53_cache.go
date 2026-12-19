// SPDX-License-Identifier: AGPL-3.0-only

package dnsproviders

import (
	"sync"
	"time"
)

// A fixed IAM access key cannot change accounts. Keep the STS answer for
// its fingerprint until the next admin check, eviction or restart. Neither
// the key nor an SDK client is retained. Draft checks can use arbitrary
// keys, so bound the number of entries as well as the zones per entry.
type route53Cache struct {
	mu         sync.Mutex
	identities map[string]*route53Identity
	throttles  map[string]time.Duration
}

type route53Identity struct {
	mu           sync.Mutex
	account, arn string
	zones        map[string]route53Delegation
}

type route53Delegation struct {
	zone    Zone
	expires time.Time
}

const maxRoute53Entries = 256

func (cache *route53Cache) identity(fp string) *route53Identity {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if cache.identities == nil {
		cache.identities = make(map[string]*route53Identity)
	}
	if saved := cache.identities[fp]; saved != nil {
		return saved
	}
	entry := &route53Identity{}
	cacheRoute53(cache.identities, fp, entry)
	return entry
}

// The gate serializes each scope. A success resets its exponential
// backoff. The database holds the deadline across restarts.
func (cache *route53Cache) backoff(scope string, throttled bool) time.Duration {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	if !throttled {
		delete(cache.throttles, scope)
		return 0
	}
	if cache.throttles == nil {
		cache.throttles = make(map[string]time.Duration)
	}
	after := min(8*time.Second, max(2*time.Second, 2*cache.throttles[scope]))
	cacheRoute53(cache.throttles, scope, after)
	return after
}

// Eviction only loses a cached answer or the backoff multiplier. It
// cannot shorten an active hold, which is kept in the store.
func cacheRoute53[T any](entries map[string]T, key string, value T) {
	if _, exists := entries[key]; !exists && len(entries) >= maxRoute53Entries {
		for k := range entries {
			delete(entries, k)
			break
		}
	}
	entries[key] = value
}
