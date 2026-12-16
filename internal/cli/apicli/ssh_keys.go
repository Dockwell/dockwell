// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"connectrpc.com/connect"
	"golang.org/x/crypto/ssh"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

type sshOptions struct {
	file, change    string
	generate, prove bool
}

func (r *runner) publicKey(ctx context.Context, o sshOptions) (string, error) {
	if !strings.HasSuffix(o.file, ".pub") {
		return "", usage(errors.New("--key needs a public key file ending in .pub"))
	}
	if o.generate {
		base := strings.TrimSuffix(o.file, ".pub")
		for _, name := range []string{base, o.file} {
			if _, err := os.Lstat(name); !errors.Is(err, os.ErrNotExist) {
				return "", errors.New("the key path already exists or cannot be checked. Choose a new filename")
			}
		}
		cmd := exec.CommandContext(ctx, "ssh-keygen", "-t", "ed25519", "-f", base) //nolint:gosec // fixed command and flags, local path is the value of -f
		cmd.Stdin, cmd.Stdout, cmd.Stderr = r.env.In, r.env.Out, r.env.Err
		if err := cmd.Run(); err != nil {
			return "", fmt.Errorf("ssh-keygen: %w", err)
		}
	}
	f, err := os.Open(o.file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	if err != nil {
		return "", err
	}
	return publicLine(string(data))
}

func publicLine(raw string) (string, error) {
	line := strings.TrimSpace(raw)
	_, _, opts, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(opts) > 0 || len(raw) > 16384 || strings.ContainsAny(line, "\r\n\x00") || strings.Contains(line, "PRIVATE KEY") {
		return "", usage(errors.New("choose one OpenSSH public key without options"))
	}
	return line, nil
}

func (r *runner) rotateSSH(ctx context.Context, m *v1.PlanSshKeyRotationRequest, o sshOptions) error {
	if o.change == "" && ((len(m.ServerIds) == 0) == (m.Selector == "") || m.Account == "") {
		return usage(errors.New("pass --account and either --server-ids or --selector"))
	}
	if o.generate && (o.file == "" || o.change != "" || m.Remove != "") {
		return usage(errors.New("use --new with --key path.pub for Add or Replace"))
	}
	if o.file != "" {
		line, err := r.publicKey(ctx, o)
		if err != nil {
			return err
		}
		if m.Remove == "" {
			m.PublicKey = line
		}
	}
	if o.change == "" {
		if m.PublicKey != "" {
			if _, err := publicLine(m.PublicKey); err != nil {
				return err
			}
		}
		w := m.Rollout
		if w.GetNoCanary() && (m.Replace != "" || m.Remove != "") {
			return usage(errors.New("use a canary for Replace and Remove"))
		}
		query := url.Values{"action": {"ssh"}, "account": {m.Account}}
		for name, value := range map[string]string{"servers": strings.Join(m.ServerIds, ","), "selector": m.Selector, "key": m.PublicKey, "replace": m.Replace, "remove": m.Remove, "keep": m.Keep, "summary": m.Summary} {
			if value != "" {
				query.Set(name, value)
			}
		}
		if w.GetBatchSize() > 0 {
			query.Set("batch", strconv.FormatUint(uint64(w.BatchSize), 10))
		}
		if d := w.GetPause().AsDuration(); d > 0 {
			query.Set("pause", strconv.FormatFloat(d.Minutes(), 'f', -1, 64))
		}
		for name, on := range map[string]bool{"keepGoing": w.GetKeepGoing(), "noCanary": w.GetNoCanary(), "missing": m.AddWhereMissing, "password": m.PasswordRoute} {
			if on {
				query.Set(name, "true")
			}
		}
		settings := r.opts.settings
		settings.Locate = true
		c, err := r.env.Connect(ctx, settings)
		if err != nil {
			return err
		}
		link := c.PanelURL("/fleet-actions?" + query.Encode())
		if !r.env.interactive() || !o.prove || m.PasswordRoute || m.Remove == "" && m.Replace == "" {
			return ExitError{ExitNeedsPerson, fmt.Errorf("review and approve the SSH key plan with a passkey at %s. To prove a login, run dockwell servers rotate-ssh-key --change ID --prove", link)}
		}
		fmt.Fprintf(r.env.Err, "Review and approve the SSH key plan with a passkey at %s\nChange ID: ", link)
		o.change, err = r.env.readLine()
		if err != nil {
			return err
		}
	}
	if !o.prove || o.change == "" {
		return usage(errors.New("pass --change ID and --prove to follow an approved rotation"))
	}
	if err := r.connect(ctx); err != nil {
		return err
	}
	seen := map[string]bool{}
	for {
		response, err := r.client.Changes().GetChange(ctx, connect.NewRequest(&v1.GetChangeRequest{Id: o.change}))
		if err != nil {
			return err
		}
		c := response.Msg.Change
		if c.GetState() == v1.ChangeState_CHANGE_STATE_APPLIED {
			return nil
		}
		if c.GetState() != v1.ChangeState_CHANGE_STATE_APPLYING {
			return errors.New("choose a running SSH key rotation after approving its plan")
		}
		for _, s := range c.Steps {
			if s.SshKeys.GetPhase() != "waiting" || seen[s.ServerId] {
				continue
			}
			for _, server := range c.GetPlan().GetServers() {
				if server.ServerId != s.ServerId {
					continue
				}
				for _, step := range server.Steps {
					if u := step.SshKeys; u != nil {
						if m.Account != "" && m.Account != u.Account {
							return errors.New("the change is for a different SSH account")
						}
						if err := r.proveSSH(ctx, u, o.file); err != nil {
							return err
						}
						seen[s.ServerId] = true
					}
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
}

func proofArguments(u *v1.HostSshKeys, file string) ([]string, error) {
	valid := regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]*$`)
	address, err := netip.ParseAddr(u.Address)
	if err != nil || address.Zone() != "" || address.IsUnspecified() || !valid.MatchString(u.Account) || !valid.MatchString(u.Host) || !valid.MatchString(u.Challenge) || u.Port == 0 || u.Port > 65535 {
		return nil, errors.New("invalid SSH proof destination. Review the plan")
	}
	return []string{"-F", "none", "-o", "IdentitiesOnly=yes", "-o", "HostName=" + address.String(), "-o", "ControlPath=none", "-o", "ClearAllForwardings=yes", "-o", "PreferredAuthentications=publickey", "-i", file, "-p", strconv.FormatUint(uint64(u.Port), 10), "-l", u.Account, "--", u.Host, "exec /bin/sh -c 'sleep 65; :' " + u.Challenge}, nil
}

func reviewedIdentity(u *v1.HostSshKeys, k ssh.PublicKey) bool {
	fp := ssh.FingerprintSHA256(k)
	return fp == u.Kept.GetFingerprint() || u.Restore && u.Mode == "remove" && slices.ContainsFunc(u.AlternativeKeys, func(key *v1.SshKey) bool { return key.Fingerprint == fp })
}

func (r *runner) proveSSH(ctx context.Context, u *v1.HostSshKeys, file string) error {
	if file == "" {
		keys, err := exec.CommandContext(ctx, "ssh-add", "-L").Output()
		if err != nil {
			return errors.New("no SSH agent identities. Pass --key path.pub")
		}
		dir, err := os.MkdirTemp("", "dockwell-public-*")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		for line := range strings.SplitSeq(string(keys), "\n") {
			if k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil && reviewedIdentity(u, k) {
				file = filepath.Join(dir, "identity.pub")
				if err := os.WriteFile(file, ssh.MarshalAuthorizedKey(k), 0o600); err != nil {
					return err
				}
				break
			}
		}
		if file == "" {
			return errors.New("the kept key is missing from your SSH agent. Pass --key path.pub")
		}
	} else {
		line, err := r.publicKey(ctx, sshOptions{file: file})
		if err != nil {
			return err
		}
		k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
		if err != nil || !reviewedIdentity(u, k) {
			return errors.New("the selected public key differs from the reviewed key")
		}
		if identity := strings.TrimSuffix(file, ".pub"); identity != "" {
			if _, err := os.Stat(identity); err == nil {
				file = identity
			}
		}
	}
	args, err := proofArguments(u, file)
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "ssh", args...) //nolint:gosec // proofArguments validates the destination and fixes the remote command
	cmd.Stdin, cmd.Stdout, cmd.Stderr = r.env.In, r.env.Out, r.env.Err
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("SSH proof on %s: %w", u.Host, err)
	}
	return nil
}
