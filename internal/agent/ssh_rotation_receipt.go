// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
}

func (rec *rotationReceipt) finished() bool {
	return slices.Contains([]string{"removed", "done", "expired", "cancelled", "failed"}, rec.Progress.Phase)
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
		if !rec.finished() && rec.Request.Change != change && (account == "" || rec.Request.Reviewed.Account == account) {
			return fmt.Errorf("SSH keys for %s are reserved by change %s. Finish that change first", rec.Request.Reviewed.Account, rec.Request.Change)
		}
		return nil
	})
}

func (r *sshReader) expiredWarning(account string, keys []authorizedKey) string {
	var warning string
	_ = r.eachRotation(func(rec *rotationReceipt) error {
		if rec.Progress.Phase == "expired" && rec.Request.Reviewed.Account == account && rec.Progress.Problem != "" && slices.ContainsFunc(keys, func(k authorizedKey) bool {
			return k.key != nil && bytes.Contains(rec.Pending, k.raw)
		}) {
			warning = rec.Progress.Problem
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
			if rec.expired(time.Now()) || rec.Progress.Phase == "committed" || rec.Progress.Phase == "permanent" {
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
	if u.Removed != nil && !u.PasswordRoute {
		rec.Ticks, err = (&sshSettings{reader: r}).Started()
		if err != nil {
			return nil, err
		}
		for line := range strings.SplitSeq(settings, "\n") {
			if listener, ok := strings.CutPrefix(line, "listenaddress "); ok {
				host, port, err := net.SplitHostPort(listener)
				if err == nil && port == strconv.FormatUint(uint64(u.Port), 10) {
					rec.Addresses = append(rec.Addresses, host)
				}
			}
		}
		rec.Progress.Expiry = timestamppb.New(rec.Started.Add(24 * time.Hour).UTC().Truncate(time.Second))
		q.Expiry = rec.Progress.Expiry.Seconds
	}
	if u.Mode == "replace" {
		if !supportsExpiry(r.version(ctx)) || len(q.Add) == 0 || !u.Restore && len(q.Add) != 1 || rec.Progress.Expiry == nil {
			return nil, errors.New("replacing a key requires OpenSSH 8.2 and a pending public key")
		}
		// Undo can restore several lines with distinct restrictions. Bound every
		// temporary grant in sshd, then restore the sealed bytes at commit.
		expiry := rec.Progress.Expiry.AsTime().Format("20060102150405Z")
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

func removeReviewed(data []byte, q *wire.SshKeyRotation) ([]byte, error) {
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
		if k.unrestricted() && k.key.Fingerprint == q.Reviewed.Kept.GetFingerprint() {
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
	if !u.PasswordRoute && (rec.Progress.Proof == nil || rec.Progress.Proof.Fingerprint != u.Kept.GetFingerprint()) {
		return nil, errors.New("a fresh login with the kept key is required")
	}
	out, err := removeReviewed(data, rec.Request)
	if err != nil {
		return nil, err
	}
	if _, err := r.rotationSettings(ctx, a, rec.Progress.Proof, !u.PasswordRoute); err != nil {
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
			if rec.finished() {
				return rec.Progress, nil
			}
			observed = rec.Progress.Phase
			if !rec.expired(time.Now()) && q.Operation != "cancel" && rec.Intent == "" {
				switch observed {
				case "added":
					if len(q.Add) > 0 && (!q.Reviewed.Restore || q.Reviewed.Mode == "replace" && q.Reviewed.Added.GetFingerprint() == q.Reviewed.Kept.GetFingerprint()) {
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
		release()
		if err != nil || progress != nil {
			return progress, err
		}
	}
}

func (r *sshReader) advanceLocked(ctx context.Context, q *wire.SshKeyRotation, observed string, proof *v1.SshKeyProof, rejection error) (*v1.SshKeyProgress, error) {
	u := q.Reviewed
	a, err := r.rotationAccount(u.Account)
	if err != nil {
		return nil, err
	}
	rec, err := r.readRotation(r.receiptPath(q.Change))
	if errors.Is(err, os.ErrNotExist) {
		if q.Operation == "cancel" {
			return &v1.SshKeyProgress{Phase: "cancelled"}, nil
		}
		rec, err = r.startRotation(ctx, q, a)
	} else if err == nil && rec.Progress.Phase != observed {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	p := rec.Progress
	dir, err := r.sshKeyDir(a, len(q.Add) > 0)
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
	expired := rec.expired(time.Now())
	if hash != p.Hash {
		if expired {
			p.Phase = "expired"
			if len(rec.Pending) > 0 && bytes.Contains(data, bytes.TrimPrefix(rec.Pending, []byte{'\n'})) {
				p.Problem = fmt.Sprintf("An expired key Dockwell added is still in %s's authorized_keys. Review the file", a.name)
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
	if p.Phase != "committed" && p.Phase != "permanent" && (expired || q.Operation == "cancel" || rejection != nil || backingOut) {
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
			p.Command = fmt.Sprintf("ssh -F none -o ControlPath=none -o ClearAllForwardings=yes -o PreferredAuthentications=publickey -o IdentitiesOnly=yes -i ~/.ssh/id_ed25519 -p %d -l '%s' -- '%s' \"exec /bin/sh -c '%s' %s\"", u.Port, u.Account, u.Host, sshProofScript, u.Challenge)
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
		permanent := permanentKeys(rec, data)
		if !bytes.Equal(permanent, data) {
			return nil, r.rotationWrite(rec, dir, a, data, permanent, "permanent")
		}
		p.Phase = "permanent"
	case "permanent":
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
