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

// settingTakeAfter keeps the return window from the receiving control server.
const settingTakeAfter = "identity.take_certificates_after"

// settingTookPrefix records the generation of the window closed for a server.
const settingTookPrefix = "identity.took_certificate."

// ReturnCertificate is the certificate state frozen on the receiving server.
type ReturnCertificate struct {
	Current  string    `json:"current"`
	Previous string    `json:"previous,omitempty"`
	KeyHash  []byte    `json:"key_hash"`
	NotAfter time.Time `json:"not_after"`
}

type takeEntry struct {
	Snapshot string `json:"snapshot"`
	Current  string `json:"current"`
}

type takeWindow struct {
	ID      string               `json:"id"`
	Until   time.Time            `json:"until"`
	Servers map[string]takeEntry `json:"servers"`
}

// InstallReturnWindow invalidates snapshot credentials the receiver superseded.
// Only the receiver's renewal retry serial is carried forward. A changed
// current certificate has to be presented over TLS before A takes it.
func (a *Authority) InstallReturnWindow(ctx context.Context, tx *store.Tx, generation string, until time.Time, returned map[string]ReturnCertificate, own string, cert *x509.Certificate) error {
	servers, err := tx.ListServers(ctx)
	if err != nil {
		return err
	}
	w := takeWindow{ID: generation, Until: until.UTC(), Servers: make(map[string]takeEntry, len(servers))}
	for i := range servers {
		s := &servers[i]
		r := returned[s.ID]
		serial := s.CertSerial
		if r.Current != serial {
			w.Servers[s.ID] = takeEntry{Snapshot: serial, Current: r.Current}
			serial = ""
		}
		hash := r.KeyHash
		if hash == nil {
			hash = []byte{}
		}
		if err := tx.UpdateServerCert(ctx, s.ID, store.CertUpdate{
			Serial: serial, KeyHash: hash, NotAfter: r.NotAfter, PrevSerial: r.Previous,
		}); err != nil {
			return err
		}
	}
	s, err := a.checkServer(ctx, tx, own)
	if err != nil {
		return err
	}
	serial := pki.SerialString(cert)
	switch {
	case serial == s.CertSerial:
		if err := tx.PutSetting(ctx, settingTookPrefix+own, []byte(generation)); err != nil {
			return err
		}
	case serial == s.PrevCertSerial:
		// A renewal answer may still be on its way to this agent. Leave
		// the current serial eligible to be taken when it connects.
	case w.Servers[own].Current == serial && a.signedFor(cert, own, a.now()):
		if err := a.recordTake(ctx, tx, own, cert, s.PrevCertSerial, generation); err != nil {
			return err
		}
	default:
		return errors.New("this server's own certificate was replaced on the receiving control server. Use its current server identity to finish the undo")
	}
	raw, err := json.Marshal(w)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, settingTakeAfter, raw)
}

// RecoverLocalCertificate issues a fresh certificate for the original control
// server during offline recovery. The restored store has no attestation for
// returning certificates, so any earlier take window is discarded.
func (a *Authority) RecoverLocalCertificate(ctx context.Context, tx *store.Tx, server string, csr []byte) (*x509.Certificate, error) {
	if _, err := a.checkServer(ctx, tx, server); err != nil {
		return nil, err
	}
	cert, err := a.ca.SignServer(csr, server, a.now())
	if err != nil {
		return nil, err
	}
	if err := dropTakeWindow(ctx, tx); err != nil {
		return nil, err
	}
	if err := tx.UpdateServerCert(ctx, server, store.CertUpdate{
		Serial: pki.SerialString(cert), KeyHash: pki.KeyHash(cert), NotAfter: cert.NotAfter,
	}); err != nil {
		return nil, err
	}
	return cert, nil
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

// TakesCertificates reports whether an attested return window is active.
func (a *Authority) TakesCertificates() bool {
	w := a.take.Load()
	return w != nil && w.ID != "" && a.now().Before(w.Until)
}

// TakeOnce accepts the receiving control server's frozen current certificate
// once, while the restored store has not renewed or taken one in this window.
func (a *Authority) TakeOnce(ctx context.Context, serverID string, cert *x509.Certificate) (bool, error) {
	w := a.take.Load()
	if w == nil || w.ID == "" || cert == nil || !a.now().Before(w.Until) {
		return false, nil
	}
	entry, ok := w.Servers[serverID]
	serial := pki.SerialString(cert)
	if !ok || serial != entry.Current || !a.signedFor(cert, serverID, a.now()) {
		return false, nil
	}
	var took bool
	err := a.db.Update(ctx, func(tx *store.Tx) error {
		if !a.now().Before(w.Until) {
			return nil
		}
		s, err := a.checkServer(ctx, tx, serverID)
		if errors.Is(err, ErrUnknownServer) || errors.Is(err, ErrRevoked) {
			return nil
		}
		if err != nil {
			return err
		}
		if serial == s.CertSerial {
			took = true
			return nil
		}
		marker, err := tx.GetSetting(ctx, settingTookPrefix+serverID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if string(marker) == w.ID || s.CertSerial != "" && s.CertSerial != entry.Snapshot {
			return nil
		}
		took = true
		return a.recordTake(ctx, tx, serverID, cert, s.PrevCertSerial, w.ID)
	})
	if err == nil && took {
		a.logger.InfoContext(ctx, "took a server's certificate from the receiving control server's signed return record",
			slog.String("server", serverID), slog.String("serial", serial))
	}
	return took && err == nil, err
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

func (a *Authority) recordTake(ctx context.Context, tx *store.Tx, serverID string, cert *x509.Certificate, previous, generation string) error {
	serial := pki.SerialString(cert)
	if err := tx.UpdateServerCert(ctx, serverID, store.CertUpdate{
		Serial: serial, KeyHash: pki.KeyHash(cert), NotAfter: cert.NotAfter, PrevSerial: previous,
	}); err != nil {
		return err
	}
	if err := tx.PutSetting(ctx, settingTookPrefix+serverID, []byte(generation)); err != nil {
		return err
	}
	return a.audit(ctx, tx, "system", store.SurfaceAutomatic, "server.certificate_taken", serverID, serverID,
		fmt.Sprintf("Took certificate %s from the receiving control server's signed return record", serial))
}
