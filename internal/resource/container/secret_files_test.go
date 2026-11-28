// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/docker/dockertest"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/variable"
)

func secretFileSpec(target string) *resourcev1.Container {
	return &resourcev1.Container{
		Image: "example.com/app:1",
		Mounts: []*resourcev1.Mount{{
			Target: target, ReadOnly: true,
			Source: &resourcev1.Mount_SecretFile{SecretFile: &resourcev1.SecretFileMount{Secret: "KEY"}},
		}},
		Labels: map[string]string{binding.LabelKey: binding.FileUse(target) + "=secret:KEY@1"},
	}
}

func TestSecretFileWriterRejectsBadDelivery(t *testing.T) {
	t.Parallel()
	const target = "/run/secrets/key"
	for _, test := range []struct {
		name, label, encoded string
		noFiles              bool
	}{
		{name: "no writer", noFiles: true},
		{name: "missing use"},
		{name: "wrong name", label: "=secret:OTHER@1", encoded: "YQ=="},
		{name: "no revision", label: "=secret:KEY@0", encoded: "YQ=="},
		{name: "no value", label: "=secret:KEY@1"},
		{name: "bad base64", label: "=secret:KEY@1", encoded: "%%%"},
		{name: "empty decode", label: "=secret:KEY@1", encoded: "\r\n"},
		{name: "too much encoded", label: "=secret:KEY@1", encoded: strings.Repeat("A", 90_000)},
		{name: "too many decoded bytes", label: "=secret:KEY@1", encoded: base64.StdEncoding.EncodeToString(make([]byte, resource.MaxSecretFileBytes+1))},
	} {
		t.Run(test.name, func(t *testing.T) {
			spec := secretFileSpec(target)
			spec.Labels[binding.LabelKey] = binding.FileUse(target) + test.label
			if test.label == "" {
				spec.Labels = nil
			}
			d := &Docker{}
			if !test.noFiles {
				d.SecretFiles = NewSecretFiles(t.TempDir(), nil)
			}
			ctx := resource.WithValues(t.Context(), map[string]string{binding.FileUse(target): test.encoded})
			if err := d.mountSecretFiles(ctx, Target{}, spec, nil); err == nil {
				t.Fatal("accepted invalid file delivery")
			}
		})
	}
}

func TestSecretFileDirectoryReadiness(t *testing.T) {
	t.Parallel()
	parent := t.TempDir()
	d := &Docker{SecretFiles: NewSecretFiles(parent, nil)}
	if err := d.CheckSecretFiles(); err != nil {
		t.Fatal(err)
	}
	dir := d.SecretFiles.Dir
	mustReject := func() {
		t.Helper()
		if err := d.CheckSecretFiles(); err == nil || !strings.Contains(err.Error(), "try again") {
			t.Fatalf("readiness should refuse with a fix: %v", err)
		}
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	mustReject()
	if os.Geteuid() == 0 {
		if err := os.Chmod(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(dir, 65534, 65534); err != nil {
			t.Fatal(err)
		}
		mustReject()
	}
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(parent, dir); err != nil {
		t.Fatal(err)
	}
	mustReject()
	d.SecretFiles.Dir = filepath.Join(parent, "missing", "secret-files")
	mustReject()
}

func TestSecretFilesAreRewrittenAndPruned(t *testing.T) {
	t.Parallel()
	const target = "/run/secrets/key"
	e := dockertest.New(t)
	client := e.Client()
	dir := NewSecretFiles(t.TempDir(), client)
	use := resource.Use{As: binding.FileUse(target), Kind: variable.SecretKind, Name: "KEY", Revision: 1}
	content := []byte{0, 0xff, 'x'}
	encoded := base64.StdEncoding.EncodeToString(content)
	d := &Docker{
		Client: client, SecretFiles: dir,
		SecretFileValues: func(ref resource.Ref) (map[resource.Use]string, error) {
			if ref.Scope != "env_Example" || ref.Name != "app" {
				t.Errorf("wrong service on read: %v", ref)
			}
			return map[resource.Use]string{use: encoded}, nil
		},
	}
	at := Target{Project: "env_example", Scope: "env_Example", Service: "app", Scoped: true}
	spec := secretFileSpec(target)
	req := &docker.CreateRequest{Config: docker.Config{Labels: Labels(at, spec)}}
	ctx := resource.WithValues(t.Context(), map[string]string{use.As: encoded})
	if err := d.mountSecretFiles(ctx, at, spec, req); err != nil {
		t.Fatal(err)
	}
	src := req.HostConfig.Mounts[0].Source
	c := e.AddContainer(docker.Container{Name: "/example", Config: req.Config, HostConfig: req.HostConfig})
	observed := func(want bool) {
		t.Helper()
		out := &resourcev1.Container{Mounts: []*resourcev1.Mount{{
			Target: target, ReadOnly: true, Source: &resourcev1.Mount_HostPath{HostPath: src},
		}}}
		d.readSecretFiles(out, c.Config.Labels, at)
		got := len(out.GetMounts()) == 1 && out.GetMounts()[0].GetSecretFile().GetSecret() == "KEY"
		if got != want {
			t.Errorf("projected file binding: %t, want %t", got, want)
		}
	}
	observed(true)
	if err := os.Chmod(src, 0o400); err != nil {
		t.Fatal(err)
	}
	observed(false)
	if err := os.RemoveAll(dir.Dir); err != nil {
		t.Fatal(err)
	}
	observed(false)
	if err := d.restoreSecretFiles(c); err != nil {
		t.Fatal(err)
	}
	assertBytes := func() {
		t.Helper()
		got, err := os.ReadFile(src)
		if err != nil || !bytes.Equal(got, content) {
			t.Errorf("wrong mounted bytes: %v", err)
		}
	}
	assertBytes()
	if err := os.Chmod(src, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src, []byte("bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(src, secretFileMode); err != nil {
		t.Fatal(err)
	}
	if err := d.restoreSecretFiles(c); err != nil {
		t.Fatal(err)
	}
	assertBytes()
	observed(true)

	old := time.Now().Add(-2 * fileGrace)
	orphan := filepath.Join(dir.Dir, "orphan")
	if err := os.WriteFile(orphan, []byte("orphan"), secretFileMode); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{orphan, src} {
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := dir.Prune(t.Context()); err != nil {
		t.Fatal(err)
	}
	assertBytes()
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("the hourly prune left the orphan: %v", err)
	}
	other := e.AddContainer(docker.Container{Name: "/another", Config: req.Config, HostConfig: req.HostConfig})
	if err := d.removeMountedContainer(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	assertBytes()
	if err := d.removeMountedContainer(t.Context(), other); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("removing the last container left its file: %v", err)
	}
}

func TestStandaloneContainerCannotMountASecretFile(t *testing.T) {
	t.Parallel()
	if err := (&Driver{}).Validate(secretFileSpec("/run/secrets/key")); err == nil {
		t.Fatal("a standalone container accepted a service secret mount")
	}
}
