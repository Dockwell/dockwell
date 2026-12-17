// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/sys/unix"
	"google.golang.org/protobuf/proto"

	wire "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
)

func (c *calls) rotationCall(ctx context.Context, ask *wire.SshKeyRotation, write bool) *wire.CallResult {
	r := c.cfg.ssh
	if r == nil || r.rotations == "" || write != (ask.Change != "") {
		return callFailed(errors.New("upgrade the agent before rotating SSH keys"))
	}
	result := &wire.SshKeyResult{}
	var err error
	if write {
		result.Progress, err = r.advanceRotation(ctx, ask)
	} else {
		result.Rotation, err = r.previewRotation(ctx, ask)
	}
	if err != nil {
		return callFailed(err)
	}
	return &wire.CallResult{Result: &wire.CallResult_SshKeys{SshKeys: result}}
}

func keysHash(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

func (r *sshReader) rotationAccount(name string) (sshAccount, error) {
	accounts, err := r.accounts()
	if err != nil {
		return sshAccount{}, err
	}
	a, ok := accountNamed(accounts, name)
	if !ok {
		return a, fmt.Errorf("no local account named %q. Choose an account on this server", name)
	}
	return a, nil
}

func rotationFile(dir *os.File, a sshAccount) ([]byte, error) {
	data, err := readAuthorized(dir, a)
	if err != nil {
		return nil, err
	}
	return data, checkRotationFile(dir, a, data)
}

func checkRotationFile(dir *os.File, a sshAccount, data []byte) error {
	if dir != nil {
		fd, err := unix.Openat(int(dir.Fd()), "authorized_keys", unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		if errors.Is(err, unix.ENOENT) {
			return nil
		}
		if err != nil {
			return err
		}
		defer unix.Close(fd)
		var st unix.Stat_t
		if err := unix.Fstat(fd, &st); err != nil {
			return err
		}
		if int(st.Uid) != a.uid {
			return errors.New("authorized_keys belongs to another user. Check the file owner")
		}
		flags, err := unix.IoctlGetInt(fd, unix.FS_IOC_GETFLAGS)
		if err != nil && !errors.Is(err, unix.ENOTTY) && !errors.Is(err, unix.EOPNOTSUPP) {
			return err
		}
		if flags&0x10 != 0 {
			return errors.New("authorized_keys is immutable. Review its file attributes")
		}
	}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if !bytes.HasPrefix(bytes.TrimSpace(line), []byte("#")) {
			continue
		}
		for _, manager := range []string{"Ansible", "Puppet", "Chef", "Salt"} {
			if strings.Contains(strings.ToLower(string(line)), strings.ToLower(manager)) {
				return fmt.Errorf("authorized_keys is managed by %s. Rotate the key in %s instead", manager, manager)
			}
		}
	}
	return nil
}

func supportsExpiry(version string) bool { return openSSHAtLeast8(version, 2) }

func openSSHAtLeast8(version string, minMinor int) bool {
	var major, minor int
	n, _ := fmt.Sscanf(version, "OpenSSH_%d.%d", &major, &minor)
	return n == 2 && (major > 8 || major == 8 && minor >= minMinor)
}

func (r *sshReader) previewRotation(ctx context.Context, ask *wire.SshKeyRotation) (*wire.SshKeyRotation, error) {
	m := ask.Request
	if m == nil {
		return nil, errors.New("choose an account and a public key")
	}
	a, err := r.rotationAccount(m.Account)
	if err != nil {
		return nil, err
	}
	if err := r.reserved(a.name, ""); err != nil {
		return nil, err
	}
	values, err := r.rotationSettings(ctx, a, nil, false)
	if err != nil {
		return nil, err
	}
	dir, err := r.sshKeyDir(a, false)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if dir != nil {
		defer dir.Close()
	}
	data, err := rotationFile(dir, a)
	if err != nil {
		return nil, err
	}
	port, _ := strconv.ParseUint(sshValue(values, "port"), 10, 16)
	u := &v1.HostSshKeys{Account: a.name, BeforeHash: keysHash(data), Mode: "add", Port: uint32(port), PasswordRoute: m.PasswordRoute, Challenge: "dockwell-key-" + rand.Text()}
	q := &wire.SshKeyRotation{Reviewed: u}
	keys := parseSSHKeys(data)
	if ask.Operation == "undo" {
		if ask.Reviewed.GetBeforeHash() != u.BeforeHash {
			return nil, errors.New("authorized_keys changed after rotation. Review the file before undoing")
		}
		q.Add = ask.Add
		u.Restore = true
	} else if m.PublicKey != "" {
		line, _, err := parsePastedSSHKey(m.PublicKey)
		if err != nil {
			return nil, err
		}
		q.Add = [][]byte{append(line, '\n')}
	}
	for i, line := range q.Add {
		k := parseSSHKeys(line)[0]
		if k.key == nil || bytes.Contains(bytes.TrimSuffix(line, []byte{'\n'}), []byte{'\n'}) {
			return nil, errors.New("invalid SSH key line")
		}
		if slices.ContainsFunc(keys, func(old authorizedKey) bool { return old.key.GetFingerprint() == k.key.Fingerprint }) {
			return nil, errors.New("the key is already authorized. Choose another key")
		}
		u.Added = k.key
		if i == 0 && k.unrestricted() {
			u.Kept = k.key
		}
	}
	old := m.Remove
	if m.Replace != "" {
		old = m.Replace
	}
	seen := map[string]bool{}
	for _, k := range keys {
		if k.key == nil {
			continue
		}
		if k.key.Fingerprint == old {
			q.Remove = append(q.Remove, k.raw)
			u.Removed = k.key
			if cloud, err := readSSHFile(r.rootPath("/var/lib/cloud/instance/user-data.txt"), maxSSHKeysFile); err == nil {
				pub, _, _, _, err := ssh.ParseAuthorizedKey(k.raw)
				if err == nil {
					u.CloudInit = u.CloudInit || bytes.Contains(cloud, bytes.Fields(ssh.MarshalAuthorizedKey(pub))[1])
				}
			}
			continue
		}
		fp := k.key.Fingerprint
		if seen[fp] {
			continue
		}
		seen[fp] = true
		if !k.unrestricted() {
			continue
		}
		switch {
		case m.Keep == fp || (u.Restore || m.PasswordRoute) && u.Kept == nil:
			u.Kept = k.key
		case u.Restore && u.Added == nil:
			u.AlternativeKeys = append(u.AlternativeKeys, k.key)
		}
	}
	u.NewAccess = u.Removed == nil && m.Replace != "" && m.AddWhereMissing
	if old != "" && u.Removed == nil && (!m.AddWhereMissing || m.Replace == "") {
		return nil, errors.New("this account does not have the old key. Check the fingerprint")
	}
	if u.Removed == nil && u.Added == nil {
		return nil, errors.New("choose a key to add or remove")
	}
	if u.Removed != nil {
		u.Mode = "remove"
		if u.Added != nil {
			u.Mode = "replace"
			if !supportsExpiry(r.version(ctx)) {
				return nil, errors.New("replacing a key needs OpenSSH 8.2 or later for expiry-time. Upgrade OpenSSH or choose Add")
			}
		}
		if err := r.secondaryKeys(a, values, u); err != nil {
			return nil, err
		}
		if u.Kept == nil {
			return nil, errors.New("removal needs an unrestricted key that stays. Choose a key whose first line has no options")
		}
		if u.PasswordRoute {
			if u.Added != nil || u.Restore {
				return nil, errors.New("only single-server Remove can use a password")
			}
			if err := r.checkKeyRemoval(ctx, a); err != nil {
				return nil, err
			}
		} else if err := r.proofAvailable(ctx, a); err != nil {
			return nil, err
		}
	} else if err := r.proofAvailable(ctx, a); err != nil {
		u.AddOnly = err.Error()
	}
	if u.Removed != nil && !u.PasswordRoute && u.Port == 0 {
		return nil, errors.New("cannot identify the SSH port. Check the listener")
	}
	listeners := rotationListeners(values, u.Port)
	if needsProbe(u) && !matchingSSHAddress(netip.MustParseAddr("127.0.0.1"), listeners) {
		return nil, fmt.Errorf("sshd does not listen on IPv4 loopback at port %d. Add 127.0.0.1 to ListenAddress for this port and review again", u.Port)
	}
	if needsProbe(u) && r.precheck == nil {
		conn, err := probeListener(ctx, u.Port)
		if err != nil {
			return nil, err
		}
		_ = conn.Close()
	}
	sessions, _ := r.sessions(ctx, nil)
	var newest uint64
	if len(sessions) > 0 {
		log, _, _ := r.sshJournalLog(ctx, time.Now().Add(-7*24*time.Hour), true)
		for i := range sessions {
			s := &sessions[i]
			if s.User != a.name {
				continue
			}
			if local := s.Local.Addr().Unmap(); uint32(s.Local.Port()) == u.Port && local.IsGlobalUnicast() && matchingSSHAddress(local, listeners) && s.StartTicks >= newest {
				u.Address, newest = local.String(), s.StartTicks
			}
			session := &v1.SshKeySession{Peer: s.Peer.String()}
			for _, entry := range log {
				if p := sessionAuthentication(r.proc(), s, entry, &access.SSHChange{Account: a.name}); p != nil {
					session.Fingerprint = p.Fingerprint
					break
				}
			}
			u.Sessions = append(u.Sessions, session)
		}
	}
	return q, nil
}

func needsProbe(u *v1.HostSshKeys) bool {
	return u.Added != nil && (!u.Restore || u.Mode == "replace" && u.Added.Fingerprint == u.Kept.GetFingerprint())
}

func sameRotation(a, b *wire.SshKeyRotation) bool {
	return a.Change == b.Change && a.Step == b.Step && proto.Equal(a.Reviewed, b.Reviewed) && slices.EqualFunc(a.Add, b.Add, bytes.Equal) && slices.EqualFunc(a.Remove, b.Remove, bytes.Equal)
}
