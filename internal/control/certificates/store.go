// SPDX-License-Identifier: AGPL-3.0-only

package certificates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/dockwell/dockwell/internal/store"
)

// What the control plane keeps of certificates by DNS, in the store's settings. The
// ACME account's key and each certificate's key are sealed as a spec is (ADR 0022);
// what's left says nothing secret.
const (
	accountSetting = "certificates.account"
	stateSetting   = "certificates.state"
	journalSetting = "certificates.journal"
	// ordersSetting is the timestamp-only ledger, also read by older versions.
	ordersSetting = "certificates.orders"
	// caOrdersSetting includes the names in each order.
	caOrdersSetting = "certificates.ca_orders"
	// givenSetting keeps each key servers were given, by its certificate's serial,
	// until the certificate ends: which servers had it, so each goes on its timeline
	// once, whatever restarts, and so it's revoked if one of them goes.
	givenSetting = "certificates.given"
	// sealedKind is what a sealed blob here is bound to, beside its holder and its
	// generation.
	sealedKind = "certificate.issued"
	// accountHolder is the ACME account's holder, for its sealing.
	accountHolder = "acme-account"
)

func issuedSetting(holder string) string { return "certificates.issued." + holder }

// retiredSetting is where a certificate servers were given is kept once its holder
// has another, or is gone, until it ends or is revoked: sealed as it was.
func retiredSetting(serial string) string { return "certificates.retired." + serial }

// account is the install's ACME account: its key, and its URL once registered.
type account struct {
	Key []byte `json:"key"`
	URL string `json:"url,omitempty"`
	Gen int    `json:"gen"`
}

// issued is a certificate the CA issued, with its key.
type issued struct {
	Chain string `json:"chain"`
	// Key is the private key in PEM, kept as bytes to be cleared after use.
	Key   []byte   `json:"key"`
	Names []string `json:"names"`
	// Serial is the leaf's serial number, in hex, which tells one key from
	// another whatever holds it.
	Serial   string    `json:"serial"`
	NotAfter time.Time `json:"not_after"`
	IssuedAt time.Time `json:"issued_at"`
}

// held is where one holder's certificate stands: nothing secret.
type held struct {
	// Gen is the generation of what's issued, which its sealing is bound to.
	Gen   int      `json:"gen,omitempty"`
	Names []string `json:"names,omitempty"`
	// Wanted are the names last asked for, which Names may be fewer than where one
	// failed and was Dropped.
	Wanted   []string  `json:"wanted,omitempty"`
	Dropped  []string  `json:"dropped,omitempty"`
	Serial   string    `json:"serial,omitempty"`
	NotAfter time.Time `json:"not_after,omitzero"`
	IssuedAt time.Time `json:"issued_at,omitzero"`
	// RenewAt is when it renews: in the CA's window where it gives one (RFC 9773).
	RenewAt time.Time `json:"renew_at,omitzero"`
	// WindowNext is when the CA is next asked for its renewal window.
	WindowNext time.Time `json:"window_next,omitzero"`
	// LastOrder is when it was last ordered, which the next order waits on.
	LastOrder time.Time `json:"last_order,omitzero"`
	// Rekey says a server that had its key is gone, so it's ordered again at once,
	// with a new key, and the old one revoked.
	Rekey bool `json:"rekey,omitempty"`
	// Message says why the last try failed, in the provider's or the CA's words.
	Message    string      `json:"message,omitempty"`
	WeeklyWait *WeeklyWait `json:"weekly_wait,omitempty"`
	Failures   int         `json:"failures,omitempty"`
	Next       time.Time   `json:"next,omitzero"`
	// FailedProviders records, by name, each DNS provider that has failed since
	// the holder's last full success, so RetryDomain only bypasses a wait when
	// moving to a side that hasn't failed in this streak (ADR 0138, part d1, K1).
	FailedProviders map[string][]string `json:"failed_providers,omitempty"`
	// RecentOrders records this holder's order attempts in the last hour so a
	// side-change bypass never exceeds backoff's 5-tries-per-hour promise (K1).
	RecentOrders []time.Time `json:"recent_orders,omitempty"`
	// RetryClearedAt is when RetryDomain last bypassed a wait for this holder,
	// acting as a 1-hour per-holder backstop in addition to FailedProviders.
	RetryClearedAt time.Time `json:"retry_cleared_at,omitzero"`
	// RenewID is the identifier of the latest RenewDomainNow request applied to
	// this holder, so a tick starting between saving and queuing never applies
	// the same manual renewal twice (K4).
	RenewID string `json:"renew_id,omitempty"`
}

// given is a key servers were given, kept until its certificate ends (ADR 0088).
type given struct {
	Holder   string    `json:"holder"`
	Gen      int       `json:"gen"`
	Names    []string  `json:"names"`
	NotAfter time.Time `json:"not_after"`
	// Servers are those that have it, or were sent it and may: each is on record
	// before the key is sent (ADR 0090).
	Servers []string `json:"servers"`
	// Delivered are those whose agents said they took it, each on its timeline once.
	Delivered []string `json:"delivered,omitempty"`
	// Retired says its sealed copy is at retiredSetting, as its holder has another
	// or is gone.
	Retired bool `json:"retired,omitempty"`
	// Gone are the servers that had it and went, which revoke it once its holder
	// has another key.
	Gone []string `json:"gone,omitempty"`
	// Compromised says one of them went as a server that may be compromised, so it's
	// revoked at once, while its holder may still serve it until it has another
	// (ADR 0090): a key someone else may hold matters more than that gap.
	Compromised bool `json:"compromised,omitempty"`
	// Message says why revoking it failed, in the CA's words, Failures how often,
	// since FailingSince, and Next when it's tried again.
	Message      string    `json:"message,omitempty"`
	Failures     int       `json:"failures,omitempty"`
	FailingSince time.Time `json:"failing_since,omitzero"`
	Next         time.Time `json:"next,omitzero"`
}

// noted is a challenge record about to be written, or written, which a crash
// mid-order would leave in a zone: the control plane deletes what's noted as it
// starts (ADR 0088).
type noted struct {
	Provider string    `json:"provider"`
	ZoneID   string    `json:"zone_id"`
	Zone     string    `json:"zone"`
	Name     string    `json:"name"`
	Value    string    `json:"value"`
	ID       string    `json:"id,omitempty"`
	At       time.Time `json:"at"`
}

func getJSON(ctx context.Context, tx *store.Tx, key string, into any) error {
	b, err := tx.GetSetting(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(b, into); err != nil {
		return fmt.Errorf("can't read %s: %w", key, err)
	}
	return nil
}

func putJSON(ctx context.Context, tx *store.Tx, key string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, key, b)
}

// states reads every holder's state.
func states(ctx context.Context, tx *store.Tx) (map[string]*held, error) {
	out := map[string]*held{}
	err := getJSON(ctx, tx, stateSetting, &out)
	return out, err
}

// countedOrder is one order sent to the CA, with the names under this registered domain.
type countedOrder struct {
	At    time.Time `json:"at"`
	Names []string  `json:"names,omitempty"`
}

// orders reads the weekly ledger. The old ledger has no record of which
// attempts reached the CA, so retain its timestamps until they expire.
func orders(ctx context.Context, tx *store.Tx) (map[string][]countedOrder, error) {
	out := map[string][]countedOrder{}
	if err := getJSON(ctx, tx, caOrdersSetting, &out); err != nil {
		return nil, err
	}
	// Read the legacy ledger too, since a previous binary may have issued an
	// order during a rollback. Match by timestamp and multiplicity.
	legacy := map[string][]time.Time{}
	if err := getJSON(ctx, tx, ordersSetting, &legacy); err != nil {
		return nil, err
	}
	for domain, times := range legacy {
		seen := map[time.Time]int{}
		for _, o := range out[domain] {
			seen[o.At.UTC()]++
		}
		for _, at := range times {
			key := at.UTC()
			if seen[key] > 0 {
				seen[key]--
			} else {
				out[domain] = append(out[domain], countedOrder{At: at})
			}
		}
	}
	return out, nil
}

func saveOrders(ctx context.Context, tx *store.Tx, ordered map[string][]countedOrder) error {
	if err := putJSON(ctx, tx, caOrdersSetting, ordered); err != nil {
		return err
	}
	legacy := make(map[string][]time.Time, len(ordered))
	for domain, entries := range ordered {
		for _, entry := range entries {
			legacy[domain] = append(legacy[domain], entry.At)
		}
	}
	return putJSON(ctx, tx, ordersSetting, legacy)
}

// givenKeys reads the keys servers were given, by serial.
func givenKeys(ctx context.Context, tx *store.Tx) (map[string]*given, error) {
	out := map[string]*given{}
	err := getJSON(ctx, tx, givenSetting, &out)
	return out, err
}

// retire keeps holder's sealed certificate apart, as it is, where servers were given
// it, before it's replaced or deleted: no new sealing, so no new data key.
func retire(ctx context.Context, tx *store.Tx, gv map[string]*given, holder, serial string) error {
	g := gv[serial]
	if g == nil || g.Retired || g.Holder != holder {
		return nil
	}
	b, err := tx.GetSetting(ctx, issuedSetting(holder))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := tx.PutSetting(ctx, retiredSetting(serial), b); err != nil {
		return err
	}
	g.Retired = true
	return nil
}

// journal reads what challenge records are noted.
func journal(ctx context.Context, tx *store.Tx) ([]noted, error) {
	var out []noted
	err := getJSON(ctx, tx, journalSetting, &out)
	return out, err
}

// sealTo seals v for holder at gen, where tx keeps its data key.
func (m *Manager) sealTo(ctx context.Context, tx *store.Tx, holder string, gen int, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	defer clear(b)
	return m.Keeper.Seal(ctx, tx, store.SpecAt{ResourceID: holder, Kind: sealedKind, Revision: gen}, b)
}

// openFrom opens what sealTo sealed for holder at gen into into.
func (m *Manager) openFrom(ctx context.Context, tx *store.Tx, holder string, gen int, sealed []byte, into any) error {
	b, err := m.Keeper.Open(ctx, tx, store.SpecAt{ResourceID: holder, Kind: sealedKind, Revision: gen}, sealed)
	if err != nil {
		return err
	}
	defer clear(b)
	return json.Unmarshal(b, into)
}

// loadIssued opens holder's issued certificate, if it has one.
func (m *Manager) loadIssued(ctx context.Context, tx *store.Tx, holder string, gen int) (*issued, error) {
	if gen == 0 {
		return nil, nil
	}
	b, err := tx.GetSetting(ctx, issuedSetting(holder))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out issued
	if err := m.openFrom(ctx, tx, holder, gen, b, &out); err != nil {
		return nil, fmt.Errorf("can't open the certificate of %s: %w", holder, err)
	}
	return &out, nil
}
