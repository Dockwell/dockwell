// SPDX-License-Identifier: AGPL-3.0-only

package identity

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/store"
)

// settingTakeAfter holds, once a control plane went back to an older store, as
// an undone move does, the window in which a certificate the CA signed after
// that store's time is taken once for its server (ADR 0073, ADR 0126).
const settingTakeAfter = "identity.take_certificates_after"

// settingTookPrefix closes the window for a server after its first take or
// local renewal. A renewal records this even if the signing clock went back.
const settingTookPrefix = "identity.took_certificate."

type takeWindow struct {
	After time.Time `json:"after"`
	// Before is when the store led again. A take can only replace a current
	// certificate from before then. Zero leaves that check out, as for the
	// old control server's own agent before the store leads.
	Before time.Time `json:"before,omitzero"`
	Until  time.Time `json:"until"`
}

// TakeCertificatesAfter has a store that went back to how it was at after take,
// once for each server and until until, a certificate the install's CA signed
// for it after then, while the current certificate in this store predates
// before. This also takes certificates signed by the other control plane
// during a pending undo. Renewals in this store close the window for their
// server, so a copy of a key they replaced stays refused.
func TakeCertificatesAfter(ctx context.Context, tx *store.Tx, after, before, until time.Time) error {
	raw, err := json.Marshal(takeWindow{After: after.UTC(), Before: before.UTC(), Until: until.UTC()})
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, settingTakeAfter, raw)
}

// dropTakeWindow forgets a window that ended, and which servers it took a
// certificate for, so a bundle or a later move doesn't carry it.
func dropTakeWindow(ctx context.Context, tx *store.Tx) error {
	if err := tx.DeleteSetting(ctx, settingTakeAfter); err != nil {
		return err
	}
	servers, err := tx.ListServers(ctx)
	if err != nil {
		return err
	}
	for i := range servers {
		if err := tx.DeleteSetting(ctx, settingTookPrefix+servers[i].ID); err != nil {
			return err
		}
	}
	return nil
}

// KeepTakeWindow forgets the window in which certificates are taken once it
// ends, while the control plane runs.
func (a *Authority) KeepTakeWindow(ctx context.Context) {
	w := a.take.Load()
	if w == nil {
		return
	}
	timer := time.NewTimer(max(0, w.Until.Sub(a.now())))
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return
	case <-timer.C:
	}
	a.take.Store(nil)
	if err := a.db.Update(ctx, func(tx *store.Tx) error { return dropTakeWindow(ctx, tx) }); err != nil {
		a.logger.WarnContext(ctx, "can't forget the window in which certificates signed while another control plane led were taken; it's forgotten at the next start",
			slog.String("error", err.Error()))
	}
}

func readTakeWindow(ctx context.Context, tx *store.Tx) (*takeWindow, error) {
	raw, err := tx.GetSetting(ctx, settingTakeAfter)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var w takeWindow
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("can't read %s: %w", settingTakeAfter, err)
	}
	return &w, nil
}

// TakesCertificates reports whether the store takes, once, certificates signed
// after it went back.
func (a *Authority) TakesCertificates() bool {
	w := a.take.Load()
	return w != nil && a.now().Before(w.Until)
}

// TakeOnce takes cert as serverID's current certificate when the store went
// back to before the CA signed it, and hasn't taken one for that server yet: an
// unexpired certificate the install's CA signed for serverID, a server this
// store knows and hasn't revoked, after the time the store went back to. It
// reports whether the server's current certificate is cert now. Activity says
// so.
func (a *Authority) TakeOnce(ctx context.Context, serverID string, cert *x509.Certificate) (bool, error) {
	w := a.take.Load()
	if w == nil || cert == nil || !a.now().Before(w.Until) {
		return false, nil
	}
	var took bool
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		var err error
		took, err = a.takeIn(ctx, tx, serverID, cert, *w, true)
		return err
	})
	if err != nil || !took {
		return false, err
	}
	a.logger.InfoContext(ctx, "took a server's certificate signed while another control plane of the install led, as the control plane went back to an older store",
		slog.String("server", serverID), slog.String("serial", pki.SerialString(cert)))
	return true, nil
}

// TakeOwn takes cert as serverID's current certificate in tx, as an undone move
// does for the old control server's own agent before it starts: it checks the
// certificate as TakeOnce does.
func (a *Authority) TakeOwn(ctx context.Context, tx *store.Tx, serverID string, cert *x509.Certificate, after time.Time) (bool, error) {
	return a.takeIn(ctx, tx, serverID, cert, takeWindow{After: after}, false)
}

// signedFor reports whether the install's CA signed cert for serverID, as a
// client certificate valid at now.
func (a *Authority) signedFor(cert *x509.Certificate, serverID string, now time.Time) bool {
	pool := x509.NewCertPool()
	pool.AddCert(a.ca.Certificate())
	_, err := cert.Verify(x509.VerifyOptions{Roots: pool, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth}})
	id, idErr := a.ca.ServerID(cert)
	return err == nil && idErr == nil && id == serverID
}

func (a *Authority) takeIn(ctx context.Context, tx *store.Tx, serverID string, cert *x509.Certificate, w takeWindow, once bool) (bool, error) {
	now := a.now()
	if once && !now.Before(w.Until) {
		return false, nil
	}
	if !pki.IssuedAfter(cert, w.After) || !now.Before(cert.NotAfter) {
		return false, nil
	}
	if !a.signedFor(cert, serverID, now) {
		return false, nil
	}
	s, err := a.checkServer(ctx, tx, serverID)
	if errors.Is(err, ErrUnknownServer) || errors.Is(err, ErrRevoked) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	serial := pki.SerialString(cert)
	if serial == s.CertSerial {
		return true, nil
	}
	if once {
		if !w.Before.IsZero() && !s.CertNotAfter.Add(-pki.ServerLifetime).Before(w.Before) {
			return false, nil
		}
		if _, err := tx.GetSetting(ctx, settingTookPrefix+serverID); err == nil {
			return false, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return false, err
		}
	}
	if err := tx.UpdateServerCert(ctx, serverID, store.CertUpdate{
		Serial: serial, KeyHash: pki.KeyHash(cert), NotAfter: cert.NotAfter, PrevSerial: s.CertSerial,
	}); err != nil {
		return false, err
	}
	if err := tx.PutSetting(ctx, settingTookPrefix+serverID, []byte(serial)); err != nil {
		return false, err
	}
	return true, a.audit(ctx, tx, "system", store.SurfaceAutomatic, "server.certificate_taken", serverID, serverID,
		fmt.Sprintf("Took certificate %s, signed on %s while another control plane of the install led", serial, cert.NotBefore.UTC().Format(time.DateTime)))
}
