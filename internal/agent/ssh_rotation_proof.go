// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"bytes"
	"context"
	"crypto/rsa"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/netip"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	"google.golang.org/protobuf/types/known/timestamppb"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
)

func supportedSSHKey(k ssh.PublicKey) error {
	switch k.Type() {
	case ssh.KeyAlgoED25519, ssh.KeyAlgoECDSA256, ssh.KeyAlgoECDSA384, ssh.KeyAlgoECDSA521, ssh.KeyAlgoSKED25519, ssh.KeyAlgoSKECDSA256:
		return nil
	case ssh.KeyAlgoRSA:
		if pub, ok := k.(ssh.CryptoPublicKey); ok {
			if rsaKey, ok := pub.CryptoPublicKey().(*rsa.PublicKey); ok && rsaKey.N.BitLen() >= 2048 {
				return nil
			}
		}
		return errors.New("RSA keys need at least 2048 bits. Choose a stronger key")
	default:
		return errors.New("DSA, certificates and unknown key types are unsupported. Choose an Ed25519, ECDSA, FIDO or RSA public key")
	}
}

// The SSH client calls Sign only after the server's unsigned PK_OK reply.
// There is deliberately no signing operation or private key here.
type unsignedProbe struct {
	key      ssh.PublicKey
	accepted bool
}

func (p *unsignedProbe) PublicKey() ssh.PublicKey { return p.key }
func (p *unsignedProbe) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	p.accepted = true
	return nil, errors.New("unsigned probe complete")
}

func (p *unsignedProbe) SignWithAlgorithm(r io.Reader, b []byte, _ string) (*ssh.Signature, error) {
	return p.Sign(r, b)
}

func rotationListeners(settings string, port uint32) []string {
	var addresses []string
	for line := range strings.SplitSeq(settings, "\n") {
		if value, ok := strings.CutPrefix(line, "listenaddress "); ok {
			if addr, err := netip.ParseAddrPort(value); err == nil && uint32(addr.Port()) == port {
				addresses = append(addresses, addr.Addr().Unmap().String())
			}
		}
	}
	return addresses
}

func probeListener(ctx context.Context, port uint32) (net.Conn, error) {
	target := net.JoinHostPort("127.0.0.1", strconv.FormatUint(uint64(port), 10))
	conn, err := (&net.Dialer{Timeout: 3 * time.Second}).DialContext(ctx, "tcp", target)
	if err != nil {
		return nil, fmt.Errorf("cannot reach sshd on %s to check the new key. Allow SSH on IPv4 loopback at this port, then review again", target)
	}
	return conn, nil
}

func probeSSHKey(ctx context.Context, account string, port uint32, line []byte) error {
	key, _, _, _, err := ssh.ParseAuthorizedKey(line)
	if err != nil {
		return err
	}
	conn, err := probeListener(ctx, port)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	probe := &unsignedProbe{key: key}
	// Loopback only. No secret is offered, and acceptance never proves a login.
	client, _, _, _ := ssh.NewClientConn(conn, conn.RemoteAddr().String(), &ssh.ClientConfig{User: account, HostKeyCallback: func(string, net.Addr, ssh.PublicKey) error { return nil }, Auth: []ssh.AuthMethod{ssh.PublicKeys(probe)}})
	if client != nil {
		_ = client.Close()
	}
	if !probe.accepted {
		return errors.New("sshd did not accept the public key. Check the listener and the account's login rules")
	}
	return nil
}

func trustedSSHEntry(entry sshJournalEntry) bool {
	pid, err := strconv.ParseInt(entry.PID, 10, 32)
	return err == nil && pid > 1 && entry.UID == "0" && slices.Contains([]string{"sshd", "sshd-session", "sshd-auth"}, entry.Identifier) && !entry.when().IsZero()
}

func (r *sshReader) proofAvailable(ctx context.Context, a sshAccount) error {
	entries, _, err := r.sshJournalLog(ctx, time.Now().Add(-7*24*time.Hour), false)
	if err != nil || !slices.ContainsFunc(entries, func(e sshJournalEntry) bool {
		return trustedSSHEntry(e) && parseSSHLogin(e.when(), e.Message).GetAccepted()
	}) {
		return errors.New("sshd has no verified login records. Enable SSH authentication logging in journald and sign in first")
	}
	settings, err := r.rotationSettings(ctx, a, nil, true)
	if err != nil {
		return err
	}
	return r.secondaryKeys(a, settings, nil)
}

func journalMonitor(proc fs.FS, monitor int, entry sshJournalEntry) bool {
	if !trustedSSHEntry(entry) {
		return false
	}
	pid := entry.PID
	for range 3 {
		if pid == strconv.Itoa(monitor) {
			return true
		}
		name, err := fs.ReadFile(proc, pid+"/comm")
		if err != nil || !slices.Contains([]string{"sshd-session", "sshd-auth"}, strings.TrimSpace(string(name))) {
			return false
		}
		pid = procParent(proc, pid)
	}
	return false
}

func sessionAuthentication(proc fs.FS, s *access.SSHSession, entry sshJournalEntry, trial *access.SSHChange) *v1.SshKeyProof {
	started := procStarted(proc, strconv.Itoa(s.PID))
	var p access.SSHProof
	if s.PID <= 1 || s.PID >= 1<<31 || started.IsZero() || entry.when().Before(started) || entry.when().After(started.Add(2*time.Minute)) || !journalMonitor(proc, s.PID, entry) || !checkSSHAuthentication(trial, s.Peer, entry, &p) {
		return nil
	}
	pid, _ := strconv.ParseInt(entry.PID, 10, 32)
	return &v1.SshKeyProof{Account: s.User, Peer: s.Peer.String(), Listener: s.Local.String(), Monitor: int32(s.PID), Logger: int32(pid), Started: timestamppb.New(started), Authenticated: timestamppb.New(entry.when()), Fingerprint: p.Fingerprint, Inode: s.Inode}
}

func proofFingerprints(u *v1.HostSshKeys) []string {
	keys := []string{u.Kept.GetFingerprint()}
	if u.Restore && u.Mode == "remove" {
		for _, k := range u.AlternativeKeys {
			keys = append(keys, k.Fingerprint)
		}
	}
	return keys
}

// sshd can grant access through the second default file even after the
// reviewed line is gone. Never edit that file or count it as a way in.
func (r *sshReader) secondaryKeys(a sshAccount, settings string, u *v1.HostSshKeys) error {
	if !slices.Contains(strings.Fields(sshValue(settings, "authorizedkeysfile")), ".ssh/authorized_keys2") {
		return nil
	}
	dir, err := r.sshKeyDir(a, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	data, err := readAuthorizedFile(dir, a, "authorized_keys2")
	if err != nil {
		return errors.New("cannot check authorized_keys2. Check its ownership and permissions, then move its keys into authorized_keys")
	}
	const advice = "only Add is available. Move the keys from authorized_keys2 into authorized_keys and review again"
	reviewed := map[string]bool{}
	if u != nil {
		reviewed[u.Removed.GetFingerprint()] = true
		for _, fp := range proofFingerprints(u) {
			reviewed[fp] = true
		}
	}
	for _, k := range parseSSHKeys(data) {
		if k.key != nil && reviewed[k.key.Fingerprint] {
			return fmt.Errorf("authorized_keys2 also contains %s, so %s", k.key.Fingerprint, advice)
		}
	}
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if line = bytes.TrimSpace(line); len(line) > 0 && line[0] != '#' {
			return errors.New(advice)
		}
	}
	return nil
}

func (r *sshReader) rotationProof(ctx context.Context, rec *rotationReceipt) (*v1.SshKeyProof, error) {
	u := rec.Request.Reviewed
	if u.Port == 0 || u.Port > 65535 {
		return nil, errors.New("invalid SSH listener")
	}
	sessions, err := r.sessions(ctx, []uint16{uint16(u.Port)})
	if err != nil {
		return nil, err
	}
	for i := range sessions {
		s := &sessions[i]
		if s.User != u.Account || s.StartTicks <= rec.Ticks || uint32(s.Local.Port()) != u.Port || !matchingSSHAddress(s.Local.Addr(), rec.Addresses) || !sshChallengeRunning(r.proc(), strconv.Itoa(s.PID), u.Challenge) {
			continue
		}
		entries, _, err := r.sshJournalLog(ctx, rec.Started, true)
		if err != nil {
			return nil, err
		}
		trial := &access.SSHChange{Account: u.Account, StartedAt: rec.Started, ProofKeys: proofFingerprints(u)}
		for _, entry := range entries {
			if proof := sessionAuthentication(r.proc(), s, entry, trial); proof != nil {
				return proof, nil
			}
		}
	}
	return nil, nil
}

func (r *sshReader) rotationSettings(ctx context.Context, a sshAccount, proof *v1.SshKeyProof, requireKey bool) (string, error) {
	peer, local := "127.0.0.1", netip.MustParseAddrPort("127.0.0.1:22")
	if proof != nil {
		from, err := netip.ParseAddrPort(proof.Peer)
		if err != nil {
			return "", err
		}
		local, err = netip.ParseAddrPort(proof.Listener)
		if err != nil {
			return "", err
		}
		peer = from.Addr().Unmap().String()
	}
	raw, err := r.sshd(ctx, "-T", "-C", fmt.Sprintf("user=%s,addr=%s,host=%s,laddr=%s,lport=%d", a.name, peer, peer, local.Addr().Unmap(), local.Port()))
	if err != nil {
		return "", err
	}
	values := string(raw)
	paths := strings.Fields(sshValue(values, "authorizedkeysfile"))
	if len(paths) == 0 || !slices.Contains([]string{".ssh/authorized_keys", "%h/.ssh/authorized_keys", path.Join(a.home, ".ssh/authorized_keys")}, paths[0]) || len(paths) > 2 || len(paths) == 2 && paths[1] != ".ssh/authorized_keys2" {
		return "", errors.New("sshd uses a custom authorized_keys path. Rotate the key in the configured file")
	}
	for _, field := range []string{"authorizedkeyscommand", "trustedusercakeys", "authorizedprincipalsfile"} {
		if v := sshValue(values, field); v != "" && v != "none" {
			return "", fmt.Errorf("sshd uses %s. Rotate the key at its source", field)
		}
	}
	if a.uid == 0 && !slices.Contains([]string{"yes", "prohibit-password", "without-password"}, sshValue(values, "permitrootlogin")) {
		return "", errors.New("PermitRootLogin prevents an interactive login. Choose another account")
	}
	for _, match := range readSSHDConfig(r.root, r.changed).writeMatches {
		for _, k := range match.Sets {
			if slices.Contains([]string{"AuthorizedKeysFile", "AuthenticationMethods", "PubkeyAuthentication"}, k) {
				return "", fmt.Errorf("a Match block in %s at line %d sets %s. Review that override first", match.File, match.Line, k)
			}
		}
	}
	if requireKey {
		methods := strings.Fields(sshValue(values, "authenticationmethods"))
		if sshValue(values, "pubkeyauthentication") != "yes" || (!slices.Contains(methods, "any") && !slices.Contains(methods, "publickey")) {
			return "", errors.New("sshd does not allow a public key alone. Add a key or review AuthenticationMethods")
		}
		if proof != nil {
			if err := r.connectionAllowed(a, peer, values); err != nil {
				return "", err
			}
		}
	}
	return values, nil
}

func (r *sshReader) connectionAllowed(a sshAccount, peer, values string) error {
	users := []string{a.name}
	var groups []string
	for _, field := range []string{"denyusers", "allowusers", "denygroups", "allowgroups"} {
		var patterns []string
		for line := range strings.SplitSeq(values, "\n") {
			if tail, ok := strings.CutPrefix(line, field+" "); ok {
				patterns = append(patterns, strings.Fields(tail)...)
			}
		}
		if len(patterns) == 0 {
			continue
		}
		names := users
		if strings.HasSuffix(field, "groups") {
			if groups == nil {
				data, err := readSSHFile(r.rootPath("/etc/group"), maxSSHKeysFile)
				if err != nil {
					return err
				}
				for line := range strings.SplitSeq(string(data), "\n") {
					g := strings.Split(line, ":")
					if len(g) == 4 && (g[2] == strconv.Itoa(a.gid) || slices.Contains(strings.Split(g[3], ","), a.name)) {
						groups = append(groups, g[0])
					}
				}
				if len(groups) == 0 {
					return errors.New("cannot verify SSH group membership. Check the account's groups")
				}
			}
			names = groups
		}
		matched := false
		for _, pattern := range patterns {
			if strings.ContainsAny(pattern, "!,[]\\") {
				return fmt.Errorf("cannot verify the %s pattern. Review SSH login rules", field)
			}
			name, host, hasHost := strings.Cut(pattern, "@")
			if hasHost {
				if prefix, err := netip.ParsePrefix(host); err == nil {
					if !prefix.Contains(netip.MustParseAddr(peer)) {
						continue
					}
				} else if ok, err := path.Match(host, peer); err != nil || !ok {
					if strings.HasPrefix(field, "deny") && strings.ContainsAny(host, "abcdefghijklmnopqrstuvwxyz") {
						return errors.New("cannot verify an SSH host restriction. Review DenyUsers")
					}
					continue
				}
			}
			for _, value := range names {
				if ok, _ := path.Match(name, value); ok {
					matched = true
				}
			}
		}
		if matched != strings.HasPrefix(field, "allow") {
			return fmt.Errorf("%s blocks this connection. Review SSH login rules", field)
		}
	}
	return nil
}
