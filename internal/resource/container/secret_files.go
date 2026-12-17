// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/variable"
)

const (
	secretFileLabel = docker.OwnPrefix + "secret-files"
	secretFileMode  = 0o444
	secretFileScope = docker.OwnPrefix + "secret-file-scope"
)

// NewSecretFiles keeps each agent's mounts across reboots, under a host path
// that ordinary file tools and sibling applications cannot read or mount.
func NewSecretFiles(agentDir string, client *docker.Client) *Files {
	dir := filepath.Join(agentDir, "secret-files")
	return &Files{Dir: dir, Client: client, secret: true}
}

func validateSecretFile(m *resourcev1.Mount) error {
	f := m.GetSecretFile()
	if err := variable.CheckName("backing secret", f.GetSecret()); err != nil {
		return err
	}
	if env := f.GetEnvironmentName(); env != "" {
		if err := variable.CheckName("environment variable", env); err != nil {
			return err
		}
	}
	if m.GetTarget() == "/" || kernelFolder(m.GetTarget()) || m.GetExternal() || m.GetMakeOwner() != "" ||
		m.GetRelabel() != resourcev1.Relabel_RELABEL_UNSPECIFIED {
		return errors.New("mount the secret file at an ordinary container path, such as /run/secrets/credential")
	}
	m.ReadOnly = true
	return nil
}

// secretFilePath is based on names and a pinned revision. A digest of the bytes
// in an inspectable pathname would let someone test guesses about its contents.
func secretFilePath(dir string, t Target, name string, rev int) string {
	key := t.Project + "\x00" + t.Service + "\x00" + name + "\x00" + strconv.Itoa(rev)
	return filepath.Join(dir, fmt.Sprintf("%x", sha256.Sum256([]byte(key))))
}

// openSecretFilesDir checks the agent's private directory before writing into it.
// A restricted mount source directory lets the file itself be readable for any
// UID the app runs as.
func openSecretFilesDir(dir string, create bool) error {
	if create {
		if err := os.Mkdir(dir, 0o700); err != nil && !os.IsExist(err) {
			return fmt.Errorf("can't create the secret file directory %s: %w. Restore write access to the agent data directory and try again", dir, err)
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.IsDir() || info.Mode().Perm() != 0o700 || int(stat.Uid) != os.Geteuid() {
		return fmt.Errorf("the secret file directory %s must be a directory owned by the agent with mode 0700. Move the entry aside or correct its ownership and permissions, then try again", dir)
	}
	return nil
}

// SecretFilesReady reports whether the agent can write its private mount directory.
func (d *Docker) SecretFilesReady() error {
	if d == nil || d.SecretFiles == nil || d.SecretFiles.Dir == "" {
		return errors.New("this agent can't keep secret files for apps. Install or update the Docker agent")
	}
	return openSecretFilesDir(d.SecretFiles.Dir, true)
}

// CheckSecretFiles proves the directory can accept files before hello advertises
// the capability. A server can recover when the agent next connects.
func (d *Docker) CheckSecretFiles() error {
	if err := d.SecretFilesReady(); err != nil {
		return err
	}
	file, err := os.CreateTemp(d.SecretFiles.Dir, ".checking-*")
	if err != nil {
		return fmt.Errorf("can't write a secret file: %w. Restore write access to the agent data directory", err)
	}
	defer os.Remove(file.Name())
	return file.Close()
}

func (d *Docker) mountSecretFiles(ctx context.Context, t Target, spec *resourcev1.Container, req *docker.CreateRequest) error {
	mounts := binding.SecretFileMounts(spec)
	if len(mounts) == 0 {
		return nil
	}
	if err := d.SecretFilesReady(); err != nil {
		return err
	}
	uses, err := secretFileUses(spec.GetLabels()[binding.LabelKey])
	if err != nil {
		return err
	}
	metadata := make(map[string]string, len(mounts))
	for _, m := range mounts {
		target, file := m.GetTarget(), m.GetSecretFile()
		key := binding.FileUse(target)
		use := uses[key]
		if use.Name != file.GetSecret() || use.Revision <= 0 {
			return fmt.Errorf("the agent received no pinned secret file for %s. Plan the change again", target)
		}
		src := secretFilePath(d.SecretFiles.Dir, t, use.Name, use.Revision)
		if err := d.writeSecretFile(src, resource.ValuesFrom(ctx)[key]); err != nil {
			return fmt.Errorf("can't mount the secret file at %s: %w", target, err)
		}
		if req != nil {
			req.HostConfig.Mounts = append(req.HostConfig.Mounts, docker.Mount{
				Type: "bind", Source: src, Target: target, ReadOnly: true,
			})
			metadata[target] = file.GetEnvironmentName()
		}
	}
	if req != nil {
		meta, err := json.Marshal(metadata)
		if err != nil {
			return err
		}
		req.Labels[secretFileLabel] = string(meta)
		req.Labels[secretFileScope] = t.Scope
	}
	return nil
}

func (d *Docker) writeSecretFile(src, encoded string) error {
	if encoded == "" || len(encoded) > base64.StdEncoding.EncodedLen(resource.MaxSecretFileBytes) {
		return errors.New("the agent received no usable secret file. Apply the app again")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	defer clear(data)
	if err != nil || len(data) == 0 || len(data) > resource.MaxSecretFileBytes {
		return errors.New("the agent received an invalid secret file. Apply the app again")
	}
	if info, err := os.Lstat(src); err == nil && secretFileMatchesMode(info) && info.Size() == int64(len(data)) {
		got, err := os.ReadFile(src) //nolint:gosec // a regular file in the agent's private directory
		same := err == nil && bytes.Equal(got, data)
		clear(got)
		if same {
			// Pruning gives a reused source time to reach Docker.
			now := time.Now()
			return os.Chtimes(src, now, now)
		}
	}
	return d.SecretFiles.write(src, data, secretFileMode)
}

func secretFileMatchesMode(info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == os.Geteuid() && info.Mode().IsRegular() && info.Mode().Perm() == secretFileMode
}

// restoreSecretFiles checks what an existing container was given against the
// sealed record. An older container can never get a newer revision's bytes.
func (d *Docker) restoreSecretFiles(c *docker.Container) error {
	labels := c.Config.Labels
	if labels[secretFileLabel] == "" {
		return nil
	}
	if err := d.SecretFilesReady(); err != nil {
		return err
	}
	missing := errors.New("the agent has no sealed copy of this container's secret files. Apply the app again")
	scope, project, service := labels[secretFileScope], labels[docker.LabelProject], labels[docker.LabelService]
	if scope == "" || docker.Project(scope) != project || service == "" || d.SecretFileValues == nil {
		return missing
	}
	uses, err := secretFileUses(labels[binding.LabelKey])
	if err != nil {
		return missing
	}
	bound, err := d.SecretFileValues(resource.Ref{Kind: "service", Scope: scope, Name: service})
	if err != nil {
		return fmt.Errorf("can't open the sealed copy of this container's secret files: %w. Apply the app again", err)
	}
	t := Target{Project: project, Service: service}
	for _, mount := range c.HostConfig.Mounts {
		key := binding.FileUse(mount.Target)
		use, has := uses[key]
		if !has {
			continue
		}
		if use.Revision <= 0 || mount.Type != "bind" || !mount.ReadOnly ||
			mount.Source != secretFilePath(d.SecretFiles.Dir, t, use.Name, use.Revision) {
			return missing
		}
		if err := d.writeSecretFile(mount.Source, bound[use]); err != nil {
			return fmt.Errorf("can't restore the secret file at %s: %w", mount.Target, err)
		}
		delete(uses, key)
	}
	if len(uses) != 0 {
		return missing
	}
	return nil
}

// StartMountedContainer starts an inspected container after checking its mounted
// secrets. Backup cleanup and rolls back use this even without a plan.
func (d *Docker) StartMountedContainer(ctx context.Context, c *docker.Container) error {
	if err := d.restoreSecretFiles(c); err != nil {
		return err
	}
	return d.Client.StartContainer(ctx, c.ID)
}

// removeMountedContainer removes the files that become unused with an instance.
// The hourly prune retries any cleanup an interrupted apply leaves behind.
func (d *Docker) removeMountedContainer(ctx context.Context, c *docker.Container) error {
	if err := d.Client.RemoveContainer(ctx, c.ID, true); err != nil && !docker.IsNotFound(err) {
		return err
	}
	if d.Unbind != nil {
		d.Unbind(c.ID)
	}
	if err := d.removeUnusedSecretFiles(ctx, c); err != nil {
		d.logger().WarnContext(ctx, "can't remove a secret file after removing its container. The file prune tries again", "error", err)
	}
	return nil
}

func (d *Docker) removeUnusedSecretFiles(ctx context.Context, c *docker.Container) error {
	if d.SecretFiles == nil || c.Config.Labels[secretFileLabel] == "" {
		return nil
	}
	dir := d.SecretFiles.Dir
	if err := openSecretFilesDir(dir, false); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	used, err := d.SecretFiles.used(ctx)
	if err != nil {
		return err
	}
	for _, mount := range c.HostConfig.Mounts {
		src := mount.Source
		if mount.Type == "bind" && filepath.Dir(src) == dir && !used[filepath.Base(src)] {
			if err := os.Remove(src); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func secretFileUses(label string) (map[string]resource.Use, error) {
	uses, err := binding.ParseLabel(label)
	if err != nil {
		return nil, err
	}
	out := map[string]resource.Use{}
	for _, use := range uses {
		if binding.IsFileUse(use.As) && use.Kind == variable.SecretKind {
			out[use.As] = use
		}
	}
	return out, nil
}

// readSecretFiles reconstructs mount references from their metadata. The agent
// never opens these files for an observation. A missing file leaves drift so
// the next start or deploy restores it from its pinned bytes.
func (d *Docker) readSecretFiles(out *resourcev1.Container, labels map[string]string, t Target) {
	if d.SecretFiles == nil || labels[secretFileLabel] == "" {
		return
	}
	var metadata map[string]string
	if json.Unmarshal([]byte(labels[secretFileLabel]), &metadata) != nil {
		return
	}
	uses, err := secretFileUses(labels[binding.LabelKey])
	if err != nil {
		return
	}
	mounts := out.Mounts[:0]
	for _, m := range out.GetMounts() {
		target := m.GetTarget()
		env, managed := metadata[target]
		use := uses[binding.FileUse(target)]
		if !managed || use.Revision <= 0 || !m.GetReadOnly() ||
			m.GetHostPath() != secretFilePath(d.SecretFiles.Dir, t, use.Name, use.Revision) {
			mounts = append(mounts, m)
			continue
		}
		if info, err := os.Lstat(m.GetHostPath()); err == nil && secretFileMatchesMode(info) {
			m.Source = &resourcev1.Mount_SecretFile{SecretFile: &resourcev1.SecretFileMount{Secret: use.Name, EnvironmentName: env}}
			mounts = append(mounts, m)
		}
	}
	out.Mounts = mounts
}
