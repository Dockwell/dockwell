// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

// Intent bridges a crash between replacing authorized_keys and recording the
// result. Only the two exact hashes can advance an interrupted write.
type rotationReceipt struct {
	Request       *wire.SshKeyRotation
	Progress      *v1.SshKeyProgress
	Started       time.Time
	Ticks         uint64
	Addresses     []string
	Intent, After string
	Pending       []byte
	// Held requires an explicit decision. Keep every completed removal visible
	// until control confirms that it recorded the removal and its audit.
	Held bool
}

func (rec *rotationReceipt) finished() bool {
	return slices.Contains([]string{"removed", "done", "expired", "cancelled", "failed", "released"}, rec.Progress.Phase)
}

func (r *sshReader) receiptPath(change string) string {
	return filepath.Join(r.rotations, keysHash([]byte(change))+".json")
}

func (r *sshReader) readRotation(file string) (*rotationReceipt, error) {
	data, err := os.ReadFile(file) //nolint:gosec // agent-owned receipt directory
	if err != nil {
		return nil, err
	}
	rec := new(rotationReceipt)
	if json.Unmarshal(data, rec) != nil || rec.Request.GetReviewed().GetAccount() == "" || r.receiptPath(rec.Request.Change) != file || rec.Progress.GetHash() == "" {
		return nil, errors.New("an SSH key receipt is unreadable. Check the agent data folder")
	}
	return rec, nil
}

func (r *sshReader) saveRotation(rec *rotationReceipt) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeDockerCleanupFile(r.receiptPath(rec.Request.Change), raw)
}

func (r *sshReader) eachRotation(fn func(*rotationReceipt) error) error {
	entries, err := os.ReadDir(r.rotations)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, file := range entries {
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		rec, err := r.readRotation(filepath.Join(r.rotations, file.Name()))
		if err != nil {
			return err
		}
		if err := fn(rec); err != nil {
			return err
		}
	}
	return nil
}

// Read through to disk under the access mutex, including on the first trial
// after a restart. An unreadable reservation fails closed.
func (r *sshReader) settingsReservation() error { return r.reserved("", "") }

func (r *sshReader) reserved(account, change string) error {
	return r.eachRotation(func(rec *rotationReceipt) error {
		if (!rec.finished() || rec.Held) && rec.Request.Change != change && (account == "" || rec.Request.Reviewed.Account == account) {
			return fmt.Errorf("SSH keys for %s are reserved by change %s. Finish that change first", rec.Request.Reviewed.Account, rec.Request.Change)
		}
		return nil
	})
}

func (r *sshReader) holdKeyFiles(accounts []string) (func(), error) {
	r.edits.Lock()
	for _, account := range accounts {
		if err := r.reserved(account, ""); err != nil {
			r.edits.Unlock()
			return nil, err
		}
	}
	return r.edits.Unlock, nil
}

func (r *sshReader) expiredWarning(account string, keys []authorizedKey) string {
	var warning string
	_ = r.eachRotation(func(rec *rotationReceipt) error {
		p := rec.Progress
		if rec.Request.Reviewed.Account != account || len(rec.Pending) == 0 {
			return nil
		}
		var problem string
		switch {
		case p.Phase == "expired" || p.Phase == "cancelled":
			problem = p.Problem
		case p.Phase == "released" && p.RecoveryPhase == "committed":
			problem = "The temporary key remains in authorized_keys with its original expiry. Remove its line before planning another replacement"
		}
		if problem != "" && slices.ContainsFunc(keys, func(k authorizedKey) bool {
			return k.key != nil && bytes.Contains(rec.Pending, k.raw)
		}) {
			warning = problem
		}
		return nil
	})
	return warning
}

func (r *sshReader) cleanRotations(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		_ = r.eachRotation(func(rec *rotationReceipt) error {
			if rec.expired(time.Now()) {
				_, _ = r.advanceRotation(ctx, rec.Request)
			}
			return nil
		})
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (rec *rotationReceipt) expired(now time.Time) bool {
	return !rec.finished() && rec.Progress.Phase != "committed" && rec.Progress.Phase != "permanent" && rec.Progress.Expiry != nil && !now.Before(rec.Progress.Expiry.AsTime())
}

func (r *sshReader) lockRotation(account, change string) (func(), error) {
	unlock := func() {}
	if r.access != nil {
		var err error
		unlock, err = r.access.HoldSSHKeys()
		if err != nil {
			return nil, err
		}
	}
	r.edits.Lock()
	release := func() { r.edits.Unlock(); unlock() }
	if err := r.reserved(account, change); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// OpenSSH before 8.7 parses local expiry-time with tm_isdst set to zero.
// During daylight saving time, use the adjacent standard offset for that instant.
func sshExpiryTime(version string, expiry time.Time) string {
	const layout = "20060102150405"
	if openSSHAtLeast8(version, 7) {
		return expiry.UTC().Format(layout + "Z")
	}
	if expiry.IsDST() {
		start, end := expiry.ZoneBounds()
		for _, standard := range []time.Time{start.Add(-time.Second), end} {
			if !standard.IsZero() && !standard.IsDST() {
				_, offset := standard.Zone()
				return expiry.In(time.FixedZone("", offset)).Format(layout)
			}
		}
	}
	return expiry.Format(layout)
}

func (r *sshReader) startRotation(ctx context.Context, q *wire.SshKeyRotation, a sshAccount) (*rotationReceipt, error) {
	u := q.Reviewed
	if err := os.MkdirAll(r.rotations, 0o700); err != nil {
		return nil, err
	}
	if err := syncCleanupDir(filepath.Dir(r.rotations)); err != nil {
		return nil, err
	}
	settings, err := r.rotationSettings(ctx, a, nil, u.Removed != nil && !u.PasswordRoute)
	if err != nil {
		return nil, err
	}
	rec := &rotationReceipt{Request: q, Started: time.Now(), Progress: &v1.SshKeyProgress{Hash: u.BeforeHash, Phase: "prepared"}}
	if u.Removed != nil {
		if err := r.secondaryKeys(a, settings, u); err != nil {
			return nil, err
		}
	}
	rec.Progress.Expiry = timestamppb.New(rec.Started.Add(24 * time.Hour).Truncate(time.Second))
	q.Expiry = rec.Progress.Expiry.Seconds
	if u.Removed != nil && !u.PasswordRoute {
		rec.Ticks, err = (&sshSettings{reader: r}).Started()
		if err != nil {
			return nil, err
		}
		rec.Addresses = rotationListeners(settings, u.Port)
	}
	if u.Mode == "replace" {
		version := r.version(ctx)
		if !supportsExpiry(version) || len(q.Add) == 0 || !u.Restore && len(q.Add) != 1 || rec.Progress.Expiry == nil {
			return nil, errors.New("replacing a key requires OpenSSH 8.2 and a pending public key")
		}
		// Undo can restore several lines with distinct restrictions. Bound every
		// temporary grant in sshd, then restore the sealed bytes at commit.
		expiry := sshExpiryTime(version, rec.Progress.Expiry.AsTime().Local())
		for _, line := range q.Add {
			k := parseSSHKeys(line)[0]
			if k.key == nil {
				return nil, errors.New("invalid pending SSH public key")
			}
			sep := " "
			if len(k.options) > 0 {
				sep = ","
			}
			rec.Pending = fmt.Appendf(rec.Pending, "expiry-time=\"%s\"%s%s", expiry, sep, bytes.TrimLeft(line, " \t"))
		}
	} else {
		rec.Pending = bytes.Join(q.Add, nil)
	}
	return rec, nil
}

func (rec *rotationReceipt) advanceIntent() {
	p := rec.Progress
	p.Phase, p.Hash = rec.Intent, rec.After
	if p.Phase == "removed" {
		rec.Held = true
	}
	p.WriteHashes = append(p.WriteHashes, p.Hash)
	rec.Intent, rec.After = "", ""
}

func (r *sshReader) rotationWrite(rec *rotationReceipt, dir *os.File, a sshAccount, before, after []byte, phase string) error {
	if len(after) > maxSSHKeysFile {
		return errors.New("authorized_keys would exceed the size limit")
	}
	if keysHash(before) != rec.Progress.Hash {
		return errors.New("authorized_keys changed. Review the file and plan again")
	}
	rec.Intent, rec.After = phase, keysHash(after)
	if err := r.saveRotation(rec); err != nil {
		return err
	}
	if err := replaceAuthorized(dir, a, before, after); err != nil {
		return err
	}
	rec.advanceIntent()
	return r.saveRotation(rec)
}

func removeReviewed(data []byte, q *wire.SshKeyRotation, keep string) ([]byte, error) {
	var out []byte
	count := 0
	kept := false
	for _, k := range parseSSHKeys(data) {
		if k.key != nil && k.key.Fingerprint == q.Reviewed.Removed.GetFingerprint() {
			if count >= len(q.Remove) || !bytes.Equal(bytes.TrimSuffix(k.raw, []byte{'\n'}), bytes.TrimSuffix(q.Remove[count], []byte{'\n'})) {
				return nil, errors.New("the SSH key line changed. Plan the rotation again")
			}
			count++
			continue
		}
		if !kept && k.key != nil && k.key.Fingerprint == keep {
			if !k.unrestricted() {
				return nil, errors.New("the first line for the kept key has restrictions. Choose an unrestricted key")
			}
			kept = true
		}
		out = append(out, k.raw...)
	}
	if !kept || count == 0 || count != len(q.Remove) {
		return nil, errors.New("the exact old key and an unrestricted kept key must both be present. Check authorized_keys")
	}
	return out, nil
}

func (r *sshReader) checkRemoval(ctx context.Context, a sshAccount, rec *rotationReceipt, data []byte) ([]byte, error) {
	u := rec.Request.Reviewed
	keep := u.Kept.GetFingerprint()
	if !u.PasswordRoute {
		keep = rec.Progress.Proof.GetFingerprint()
		if keep == "" || !slices.Contains(proofFingerprints(u), keep) {
			return nil, errors.New("a fresh login with the kept key is required")
		}
	}
	out, err := removeReviewed(data, rec.Request, keep)
	if err != nil {
		return nil, err
	}
	settings, err := r.rotationSettings(ctx, a, rec.Progress.Proof, !u.PasswordRoute)
	if err != nil {
		return nil, err
	}
	if err := r.secondaryKeys(a, settings, u); err != nil {
		return nil, err
	}
	if u.PasswordRoute {
		if err := r.checkKeyRemoval(ctx, a); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// One dispatch advances through cheap local phases, returning while a person
// signs in. Neither the network probe nor the proof wait holds the access lock.
func (r *sshReader) advanceRotation(ctx context.Context, q *wire.SshKeyRotation) (*v1.SshKeyProgress, error) {
	if q.Change == "" || q.Step == "" || !safeSSHAccount(q.Reviewed.GetAccount()) || strings.ContainsAny(q.Reviewed.Host, "\r\n'") || !safeSSHAccount(q.Reviewed.Challenge) {
		return nil, errors.New("missing SSH rotation identity")
	}
	for {
		rec, err := r.readRotation(r.receiptPath(q.Change))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		var proof *v1.SshKeyProof
		var rejection error
		var observed string
		if rec != nil {
			if !sameRotation(rec.Request, q) {
				return nil, errors.New("SSH rotation does not match its original receipt")
			}
			if rec.finished() && (q.Operation != "ack" || rec.Progress.Phase == "removed" && !rec.Held) {
				return rec.Progress, nil
			}
			observed = rec.Progress.Phase
			if !rec.expired(time.Now()) && q.Operation != "cancel" && q.Operation != "abort" && rec.Intent == "" {
				switch observed {
				case "added":
					if needsProbe(q.Reviewed) {
						probe := r.precheck
						if probe == nil {
							probe = probeSSHKey
						}
						rejection = probe(ctx, q.Reviewed.Account, q.Reviewed.Port, q.Add[0])
					}
				case "waiting":
					proof, err = r.rotationProof(ctx, rec)
					if err != nil {
						return nil, err
					}
				}
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		release, err := r.lockRotation(q.Reviewed.Account, q.Change)
		if err != nil {
			return nil, err
		}
		progress, err := r.advanceLocked(ctx, q, observed, proof, rejection)
		if err != nil && rec != nil {
			if current, readErr := r.readRotation(r.receiptPath(q.Change)); readErr == nil && !current.finished() {
				switch {
				case current.Progress.Phase == "committed" || current.Progress.Phase == "permanent":
					// Latch a failed final check before the next poll or restart.
					current.Held = true
					current.Progress.RecoveryPhase = ""
					err = errors.Join(err, r.saveRotation(current))
				case current.expired(time.Now()) || q.Operation == "abort" || q.Operation == "cancel":
					// An unsafe or inaccessible file must never be rewritten
					// to clean up a failed step. Leave a visible warning.
					progress = current.Progress
					phase := "cancelled"
					if current.expired(time.Now()) {
						phase = "expired"
					}
					progress.Phase, progress.Command = phase, ""
					progress.Problem = "Dockwell could not verify cleanup. A pending key may remain. Review authorized_keys on the server"
					err = r.saveRotation(current)
				}
			}
		}
		release()
		if err != nil || progress != nil {
			return progress, err
		}
	}
}

func (r *sshReader) advanceLocked(ctx context.Context, q *wire.SshKeyRotation, observed string, proof *v1.SshKeyProof, rejection error) (*v1.SshKeyProgress, error) {
	u := q.Reviewed
	rec, err := r.readRotation(r.receiptPath(q.Change))
	if errors.Is(err, os.ErrNotExist) {
		if q.Operation == "cancel" || q.Operation == "abort" {
			return &v1.SshKeyProgress{Phase: "cancelled"}, nil
		}
		if q.Operation == "retry" || q.Operation == "release" || q.Operation == "ack" {
			return nil, errors.New("the SSH key receipt is missing. Check the agent data folder")
		}
		a, accountErr := r.rotationAccount(u.Account)
		if accountErr != nil {
			return nil, accountErr
		}
		rec, err = r.startRotation(ctx, q, a)
	} else if err == nil && rec.Progress.Phase != observed {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := rec.Progress
	committed := p.Phase == "committed" || p.Phase == "permanent"
	switch q.Operation {
	case "ack":
		if p.Phase != "removed" {
			return nil, errors.New("the removal has not completed")
		}
		rec.Held = false
		return p, r.saveRotation(rec)
	case "retry", "release":
		if !rec.Held || !committed {
			return nil, errors.New("the SSH key change is not waiting for recovery")
		}
		if q.Operation == "retry" && p.RecoveryPhase == "" {
			p.RecoveryPhase = p.Phase
		}
	case "abort":
		if committed {
			rec.Held = true
			return p, r.saveRotation(rec)
		}
	default:
		if rec.Held {
			return p, nil
		}
	}
	// Reconcile a crash during either write before reporting what Release kept.
	if q.Operation == "release" && rec.Intent == "" {
		return r.releaseRotation(rec)
	}
	expired := rec.expired(time.Now())
	cancel := q.Operation == "cancel" || q.Operation == "abort"
	if !committed && (expired || cancel) && len(rec.Pending) == 0 {
		p.Phase, p.Command = "cancelled", ""
		if expired {
			p.Phase = "expired"
		}
		return p, r.saveRotation(rec)
	}
	a, err := r.rotationAccount(u.Account)
	if err != nil {
		return nil, err
	}
	dir, err := r.sshKeyDir(a, len(q.Add) > 0 && !cancel && !expired)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	// Read the hash before interpreting a new management header. An
	// outside writer may have added one since the pending line expired.
	data, err := readAuthorized(dir, a)
	if err != nil {
		return nil, err
	}
	hash := keysHash(data)
	if rec.Intent != "" && hash == rec.After {
		rec.advanceIntent()
		return nil, r.saveRotation(rec)
	}
	if q.Operation == "release" {
		return r.releaseRotation(rec)
	}
	if hash != p.Hash {
		if expired || cancel && !committed {
			p.Phase, p.Command = "cancelled", ""
			if expired {
				p.Phase = "expired"
			}
			if len(rec.Pending) > 0 && bytes.Contains(data, bytes.TrimPrefix(rec.Pending, []byte{'\n'})) {
				p.Problem = fmt.Sprintf("A pending key Dockwell added is still in %s's authorized_keys. Review the file", a.name)
			}
			return p, r.saveRotation(rec)
		}
		return nil, errors.New("authorized_keys changed since review. Check the file before continuing")
	}
	if err := checkRotationFile(dir, a, data); err != nil {
		return nil, err
	}
	// A crash before the rename must retry the recorded backout, even if
	// the next dispatch is a normal resume or the probe would now pass.
	backingOut := rec.Intent == "failed" || rec.Intent == "cancelled"
	if !committed && (expired || cancel || rejection != nil || backingOut) {
		phase := "cancelled"
		switch {
		case expired:
			phase = "expired"
		case backingOut:
			phase = rec.Intent
		case rejection != nil:
			phase = "failed"
			p.Problem = rejection.Error()
		}
		p.Command = ""
		if p.Phase != "prepared" && len(rec.Pending) > 0 {
			if !bytes.HasSuffix(data, rec.Pending) {
				return nil, errors.New("the pending SSH key changed. Check authorized_keys")
			}
			return p, r.rotationWrite(rec, dir, a, data, bytes.TrimSuffix(data, rec.Pending), phase)
		}
		p.Phase = phase
		return p, r.saveRotation(rec)
	}
	switch p.Phase {
	case "prepared":
		if len(rec.Pending) > 0 {
			if len(data) > 0 && data[len(data)-1] != '\n' && rec.Pending[0] != '\n' {
				rec.Pending = append([]byte{'\n'}, rec.Pending...)
			}
			return nil, r.rotationWrite(rec, dir, a, data, append(slices.Clone(data), rec.Pending...), "added")
		}
		p.Phase = "added"
	case "added":
		if u.Removed == nil {
			p.Phase = "done"
			return p, r.saveRotation(rec)
		}
		if u.PasswordRoute {
			p.Phase = "proven"
		} else {
			p.Phase = "waiting"
			addr, err := netip.ParseAddr(u.Address)
			if err != nil || addr.Zone() != "" || addr.IsUnspecified() {
				return nil, errors.New("the SSH address is missing. Check the server’s address and plan again")
			}
			p.Command = fmt.Sprintf("ssh -F none -o HostName=%s -o ControlPath=none -o ClearAllForwardings=yes -o PreferredAuthentications=publickey -o IdentitiesOnly=yes -i ~/.ssh/id_ed25519 -p %d -l '%s' -- '%s' \"exec /bin/sh -c '%s' %s\"", addr, u.Port, u.Account, u.Host, sshProofScript, u.Challenge)
			return p, r.saveRotation(rec)
		}
	case "waiting":
		if proof == nil {
			return p, nil
		}
		p.Proof = proof
		p.Command = ""
		p.Phase = "proven"
	case "proven":
		permanent := permanentKeys(rec, data)
		if _, err := r.checkRemoval(ctx, a, rec, permanent); err != nil {
			return nil, err
		}
		if rec.expired(time.Now()) {
			return nil, nil
		}
		p.Phase = "committed"
	case "committed":
		if u.Mode == "replace" && (p.Expiry == nil || !time.Now().Before(p.Expiry.AsTime())) {
			return nil, errors.New("the temporary SSH key expired. Release the reservation, remove the expired line and plan a replacement to prove a fresh login")
		}
		permanent := permanentKeys(rec, data)
		if !bytes.Equal(permanent, data) {
			return nil, r.rotationWrite(rec, dir, a, data, permanent, "permanent")
		}
		p.Phase = "permanent"
	case "permanent":
		if q.Operation == "retry" && u.Mode == "replace" && (p.Expiry == nil || !time.Now().Before(p.Expiry.AsTime())) {
			return nil, errors.New("the login proof expired. Release the reservation and plan removal again to prove a fresh login with the permanent key")
		}
		after, err := r.checkRemoval(ctx, a, rec, data)
		if err != nil {
			return nil, err
		}
		return p, r.rotationWrite(rec, dir, a, data, after, "removed")
	default:
		return nil, errors.New("unknown SSH receipt phase. Check the agent data folder")
	}
	return nil, r.saveRotation(rec)
}

func (r *sshReader) releaseRotation(rec *rotationReceipt) (*v1.SshKeyProgress, error) {
	rec.Progress.RecoveryPhase = rec.Progress.Phase
	rec.Progress.Phase, rec.Held, rec.Intent, rec.After = "released", false, "", ""
	return rec.Progress, r.saveRotation(rec)
}

func permanentKeys(rec *rotationReceipt, data []byte) []byte {
	if u := rec.Request.Reviewed; u.Mode != "replace" || !bytes.HasSuffix(data, rec.Pending) {
		return data
	}
	prefix := bytes.TrimSuffix(data, rec.Pending)
	if bytes.HasPrefix(rec.Pending, []byte{'\n'}) {
		prefix = append(slices.Clone(prefix), '\n')
	}
	return append(slices.Clone(prefix), bytes.Join(rec.Request.Add, nil)...)
}
