// SPDX-License-Identifier: AGPL-3.0-only

package identity

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/store/storetest"
)

func TestOwnPreviousSerialLeavesTheCurrentCertificateEligible(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		f := newFixture(t, backend)
		own, err := f.a.EnrollLocal(ctx, csr(t), "own")
		if err != nil {
			t.Fatal(err)
		}
		server := own.Server.ID
		current, err := f.a.CA().SignServer(csr(t), server, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		returned := map[string]ReturnCertificate{
			server: {
				Current: pki.SerialString(current), Previous: own.Server.CertSerial,
				KeyHash: pki.KeyHash(current), NotAfter: current.NotAfter,
			},
		}
		if err := f.db.Update(ctx, func(tx *store.Tx) error {
			return f.a.InstallReturnWindow(ctx, tx, "gen_return", time.Now().Add(time.Hour), returned, server, own.Cert)
		}); err != nil {
			t.Fatal(err)
		}
		a, err := Open(ctx, f.db, f.key, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		if took, err := a.TakeOnce(ctx, server, current); !took || err != nil {
			t.Fatalf("the current certificate was refused after the renewal answer arrived: %t, %v", took, err)
		}
	})
}

func TestCertificateReturnUsesSerialsAcrossLifetimesAndClockChanges(t *testing.T) {
	storetest.Each(t, func(t *testing.T, backend store.Backend) {
		ctx := t.Context()
		f := newFixture(t, backend)
		own, err := f.a.EnrollLocal(ctx, csr(t), "own")
		if err != nil {
			t.Fatal(err)
		}
		joined, err := f.a.EnrollLocal(ctx, csr(t), "joined")
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now()
		server := joined.Server.ID
		// This snapshot came from a build with a longer certificate lifetime.
		if err := f.db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpdateServerCert(ctx, server, store.CertUpdate{
				Serial: joined.Server.CertSerial, KeyHash: pki.KeyHash(joined.Cert), NotAfter: now.Add(90 * 24 * time.Hour),
			})
		}); err != nil {
			t.Fatal(err)
		}
		// B signs behind A's clock and A's clock subsequently steps backwards.
		bTime := now.Add(-4 * time.Minute)
		stale, err := f.a.CA().SignServer(csr(t), server, bTime)
		if err != nil {
			t.Fatal(err)
		}
		current, err := f.a.CA().SignServer(csr(t), server, bTime)
		if err != nil {
			t.Fatal(err)
		}
		returned := map[string]ReturnCertificate{
			own.Server.ID: {Current: own.Server.CertSerial, KeyHash: pki.KeyHash(own.Cert), NotAfter: own.Cert.NotAfter},
			server:        {Current: pki.SerialString(current), KeyHash: pki.KeyHash(current), NotAfter: current.NotAfter},
		}
		if err := f.db.Update(ctx, func(tx *store.Tx) error {
			return f.a.InstallReturnWindow(ctx, tx, "gen_return", now.Add(time.Hour), returned, own.Server.ID, own.Cert)
		}); err != nil {
			t.Fatal(err)
		}
		a, err := Open(ctx, f.db, f.key, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		a.now = func() time.Time { return now.Add(-2 * time.Minute) }
		if took, err := a.TakeOnce(ctx, server, stale); took || err != nil {
			t.Fatalf("a superseded credential took the slot: %t, %v", took, err)
		}
		if _, err := a.CheckConnection(ctx, server, joined.Server.CertSerial); !errors.Is(err, ErrStaleCertificate) {
			t.Fatalf("the invalidated snapshot serial was accepted: %v", err)
		}
		if took, err := a.TakeOnce(ctx, server, current); !took || err != nil {
			t.Fatalf("the attested credential was refused after a clock correction: %t, %v", took, err)
		}
		renewed, err := a.Renew(ctx, server, pki.SerialString(current), csr(t))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := a.Renew(ctx, server, pki.SerialString(renewed), csr(t)); err != nil {
			t.Fatal(err)
		}
		if took, err := a.TakeOnce(ctx, server, current); took || err != nil {
			t.Fatalf("the attested key already replaced locally was taken again: %t, %v", took, err)
		}
		a.now = func() time.Time { return now.Add(2 * time.Hour) }
		a.KeepTakeWindow(ctx)
		if err := f.db.View(ctx, func(tx *store.Tx) error {
			w, err := readTakeWindow(ctx, tx)
			if w != nil {
				t.Error("the expired return window wasn't removed")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	})
}
