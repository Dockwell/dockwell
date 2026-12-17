// SPDX-License-Identifier: AGPL-3.0-only

package apicli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
)

func TestRotationLocalIdentity(t *testing.T) {
	const public = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOo8aYl+Fb2y0L53TbVo7kP1E9qnqqVxYz8SSpBBt+/G workstation"
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	t.Setenv("SSH_LOG", filepath.Join(dir, "offered"))
	for tool, script := range map[string]string{
		"ssh-keygen": `test "$1 $2 $3" = "-t ed25519 -f"
echo '` + public + `' >"$4.pub"`,
		"ssh-add": `test "$1" = -L
echo '` + public + `'`,
		"ssh": `echo "$@" >"$SSH_LOG"`,
	} {
		if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\nset -e\n"+script+"\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "identity.pub")
	r := &runner{env: &Env{}}
	line, err := r.publicKey(t.Context(), sshOptions{file: file, generate: true})
	if err != nil || line != public {
		t.Fatalf("local generation: %q, %v", line, err)
	}
	if _, err := r.publicKey(t.Context(), sshOptions{file: file, generate: true}); err == nil {
		t.Fatal("would overwrite existing key")
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	u := &v1.HostSshKeys{Account: "deploy", Host: "web-1", Address: "2001:db8::7", Port: 2222, Challenge: "dockwell-key-test", Kept: &v1.SshKey{Fingerprint: ssh.FingerprintSHA256(key)}}
	for _, identity := range []string{file, ""} {
		if err := r.proveSSH(t.Context(), u, identity); err != nil {
			t.Fatal(err)
		}
		args, err := os.ReadFile(os.Getenv("SSH_LOG"))
		if err != nil || !strings.Contains(string(args), "-F none -o IdentitiesOnly=yes -o HostName=2001:db8::7") || strings.Count(string(args), " -i ") != 1 || !strings.Contains(string(args), " -p 2222 -l deploy -- web-1 exec /bin/sh -c 'sleep 65; :' dockwell-key-test") {
			t.Fatalf("proof args %s: %v", args, err)
		}
	}
	u.Kept.Fingerprint = "SHA256:other"
	if err := r.proveSSH(t.Context(), u, file); err == nil {
		t.Fatal("used the wrong local key")
	}
	u.Mode, u.Restore, u.AlternativeKeys = "remove", true, []*v1.SshKey{{Fingerprint: ssh.FingerprintSHA256(key)}}
	for _, identity := range []string{file, ""} {
		if err := r.proveSSH(t.Context(), u, identity); err != nil {
			t.Fatal(err)
		}
	}
	u.Address = "192.0.2.1 -o ProxyCommand=bad"
	if _, err := proofArguments(u, file); err == nil {
		t.Fatal("accepted an unsafe HostName")
	}
	u.Address = "192.0.2.1"
	u.Host = "-ProxyCommand=test"
	if _, err := proofArguments(u, file); err == nil {
		t.Fatal("accepted an option as a host")
	}
	for _, bad := range []string{"-----BEGIN OPENSSH PRIVATE KEY-----", public + "\n" + public, "restrict " + public, public + " PRIVATE KEY"} {
		if _, err := publicLine(bad); err == nil {
			t.Fatal("unsafe public key")
		}
	}
}
