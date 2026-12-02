// SPDX-License-Identifier: AGPL-3.0-only

package identity

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

// The window in which a store taken back takes certificates another control
// plane signed ends where the store leads again: one it signed itself after
// that is never taken, so a copy of a key it replaced since stays refused. And
// once the window ends, it's forgotten, with which servers it took one for, so
// a bundle or a later move doesn't carry it (#1003's re-check, N1).
func TestTheTakeWindowEndsWhereTheStoreLeadsAgain(t *testing.T) {
	storetest.Each(t, testTheTakeWindowEndsWhereTheStoreLeadsAgain)
}

func testTheTakeWindowEndsWhereTheStoreLeadsAgain(t *testing.T, backend store.Backend) {
	ctx := t.Context()
	f := newFixture(t, backend)
	joined, err := f.a.EnrollLocal(ctx, csr(t), "joined")
	if err != nil {
		t.Fatal(err)
	}
	server := joined.Server.ID
	// The store went back to a minute ago, and led again a moment ago.
	after := time.Now().Add(-time.Minute)
	before := time.Now()
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return TakeCertificatesAfter(ctx, tx, after, before, before.Add(time.Hour))
	}); err != nil {
		t.Fatal(err)
	}
	a, err := Open(ctx, f.db, f.key, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	// The server renews three times with this store after it leads again,
	// with a signing clock that has moved back past the undo.
	a.now = func() time.Time { return before.Add(-2 * time.Second) }
	s2, err := a.Renew(ctx, server, pki.SerialString(joined.Cert), csr(t))
	if err != nil {
		t.Fatal(err)
	}
	s3, err := a.Renew(ctx, server, pki.SerialString(s2), csr(t))
	if err != nil {
		t.Fatal(err)
	}
	s4, err := a.Renew(ctx, server, pki.SerialString(s3), csr(t))
	if err != nil {
		t.Fatal(err)
	}
	// A copy of its first post-undo key isn't taken, and the genuine agent's
	// newest still renews.
	if took, err := a.TakeOnce(ctx, server, s2); err != nil || took {
		t.Fatalf("a copy of a certificate the store signed once it led again = %v, %v; want it refused", took, err)
	}
	if _, err := a.CheckConnection(ctx, server, pki.SerialString(s2)); !errors.Is(err, ErrStaleCertificate) {
		t.Fatalf("connecting with the copy = %v, want stale", err)
	}
	if _, err := a.Renew(ctx, server, pki.SerialString(s4), csr(t)); err != nil {
		t.Fatalf("the genuine agent's newest certificate doesn't renew: %v", err)
	}

	// Once the window ends, it's forgotten: at the next start, and while the
	// control plane runs.
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		return tx.PutSetting(ctx, settingTookPrefix+server, []byte("x"))
	}); err != nil {
		t.Fatal(err)
	}
	ended := func() bool {
		t.Helper()
		var gone bool
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			_, errWindow := tx.GetSetting(ctx, settingTakeAfter)
			_, errTook := tx.GetSetting(ctx, settingTookPrefix+server)
			gone = errors.Is(errWindow, store.ErrNotFound) && errors.Is(errTook, store.ErrNotFound)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return gone
	}
	keep, stop := context.WithCancel(ctx)
	defer stop()
	a.now = func() time.Time { return before.Add(2 * time.Hour) }
	done := make(chan struct{})
	go func() { a.KeepTakeWindow(keep); close(done) }()
	<-done
	if !ended() || a.TakesCertificates() {
		t.Fatal("the window wasn't forgotten once it ended, while the control plane ran")
	}
	if err := f.db.Update(ctx, func(tx *store.Tx) error {
		if err := tx.PutSetting(ctx, settingTookPrefix+server, []byte("x")); err != nil {
			return err
		}
		return TakeCertificatesAfter(ctx, tx, after, before, time.Now().Add(-time.Second))
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, f.db, f.key, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if !ended() {
		t.Fatal("a window that ended while the control plane was stopped wasn't forgotten at its start")
	}
}
