// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
)

// Image is Caddy's image, by the digest of its multi-platform index, so
// whatever serves it, Docker checks it is this one (ADR 0024). Pin a new one
// to a release at least 14 days old. The tag is what the digest was read from,
// and not part of the reference, as Docker needs only one of them.
const (
	Repository = "caddy"
	Tag        = "2.11.7-alpine"
	Digest     = "sha256:e70b164da81ef698b3ad19af799ea6086ce6d9e48ed4079eb9fe26f6fbf14ee5"
	Image      = Repository + "@" + Digest
)

// ownLabel marks Caddy's container as Dockwell's, and versionLabel says which
// version it runs, for people, as a digest doesn't.
const (
	ownLabel     = docker.LabelIngress
	versionLabel = docker.OwnPrefix + "ingress.version"
)

// memoryLimit is the most memory Caddy's container may use, with no swap. It
// reads 153 MB at the most routes a server may have (ingress.MaxRoutes), so this
// is far past what it needs: what it stops is a Caddy that runs away taking the
// server with it. Docker starts it again if it goes past this.
const memoryLimit = 1 << 30

// Where Caddy's directories are in its container: the image's own, and one for
// sockets.
const (
	containerData   = "/data"
	containerConfig = "/config"
	containerRun    = "/run/dockwell"
	containerBoot   = "/etc/dockwell"
)

// stopWait is how long Caddy gets to finish what it is doing as it stops,
// before Docker kills it.
const stopWait = 30 * time.Second

// Container runs Caddy as a container on the server's own network, which gives
// it the real address of every client, on IPv4 and IPv6, and HTTP/3 with
// nothing in between (ADR 0024).
type Container struct {
	Client *docker.Client
	// Dir is the ingress's directory on the server.
	Dir string
	// Mirror is the repository to pull from instead of Docker Hub's, such as
	// registry.example.com/library/caddy. Only the repository changes: the
	// digest is pinned, and Docker checks it.
	Mirror string
	// Proc is where the server's processes are; empty is /proc.
	Proc string
	// StableCgroup gives the managed proxy a dedicated parent on real hosts.
	StableCgroup bool

	mu sync.Mutex
	// pastMemory is what Docker's events said of the restart memoryAsked counts to.
	memoryAsked int
	pastMemory  bool
}

var _ Runtime = (*Container)(nil)

// Paths are Caddy's directories in its container.
func (*Container) Paths() Paths {
	return Paths{Data: containerData, Config: containerConfig, Run: containerRun, Boot: containerBoot}
}

// Reference is what to run: Caddy's image, by its digest, from the mirror if
// there is one.
func (c *Container) Reference() string {
	if c.Mirror != "" {
		return strings.TrimSuffix(c.Mirror, "/") + "@" + Digest
	}
	return Image
}

// found is Caddy's container, or nil. One of the name that isn't Dockwell's is
// refused, and left alone.
func (c *Container) found(ctx context.Context) (*docker.Container, error) {
	got, err := c.Client.ContainerNamed(ctx, ingress.ContainerName)
	switch {
	case docker.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if got.Config.Labels[ownLabel] == "" {
		return nil, fmt.Errorf("a container named %[1]s is on this server, and Dockwell didn't make it, so the ingress can't run. Rename or remove it with docker rename %[1]s or docker rm %[1]s", ingress.ContainerName)
	}
	return got, nil
}

// Status says whether Caddy's container exists and runs.
func (c *Container) Status(ctx context.Context) (ingress.Status, error) {
	got, err := c.found(ctx)
	if err != nil || got == nil {
		return ingress.Status{}, err
	}
	outOfMemory, unread := c.restartedForMemory(ctx, got)
	return ingress.Status{
		Exists: true, Running: got.State.Running && !got.State.Restarting,
		Outdated:        !strings.HasSuffix(got.Config.Image, "@"+Digest),
		CgroupMigration: c.StableCgroup && cgroupV2Mount() != "" && persistentProxyCgroup(got.HostConfig.CgroupParent) == "",
		Version:         got.Config.Labels[versionLabel], Pinned: Tag, Image: got.Config.Image,
		Restarts: got.RestartCount, OutOfMemory: outOfMemory, RestartUnread: unread,
	}, nil
}

// restartWait is more than Docker waits between restarts of a container, which it
// doubles up to a minute, so a kill that led to a start comes within this of it.
const restartWait = 2 * time.Minute

// eventSettle is how long after a start finding no event of why it stopped says
// nothing yet. Docker can show a container running again before it has the event:
// CI's real Docker read none just as the restart showed, then found it.
const eventSettle = 30 * time.Second

// restartedForMemory says whether what stopped Caddy last was its memory limit. Docker
// says so itself until it starts it again, and from then on only in its events, which
// are read until they say, or a while has passed. Not being able to tell yet isn't a
// failure of anything: unread says so, and it's asked again next time.
func (c *Container) restartedForMemory(ctx context.Context, got *docker.Container) (outOfMemory, unread bool) {
	if got.State.OOMKilled {
		return true, false
	}
	if got.RestartCount == 0 {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.memoryAsked == got.RestartCount {
		return c.pastMemory, false
	}
	went, err := c.Client.WentPastMemory(ctx, got.ID, got.State.StartedAt.Add(-restartWait), time.Now())
	if err != nil || (!went && time.Since(got.State.StartedAt) < eventSettle) {
		return false, true
	}
	c.memoryAsked, c.pastMemory = got.RestartCount, went
	return went, false
}

// Pull gets Caddy's image, by its digest, if the server hasn't it. Docker
// checks what it gets against the digest, whatever serves it.
func (c *Container) Pull(ctx context.Context) error {
	ref := c.Reference()
	_, err := c.Client.InspectImage(ctx, ref)
	if !docker.IsNotFound(err) {
		return err
	}
	resource.Progress(ctx, "pulling Caddy")
	err = c.Client.PullImage(ctx, ref, func(p string) { resource.Progress(ctx, "pulling Caddy, "+p) })
	if err != nil && !docker.IsUnavailable(err) && ctx.Err() == nil {
		return fmt.Errorf("can't pull Caddy from %s: %w. If this server can't reach it, set registry-mirrors in /etc/docker/daemon.json, or DOCKWELL_INGRESS_IMAGE to a registry that has it", ref, err)
	}
	return err
}

// Run makes Caddy's container and starts it, replacing any there is.
func (c *Container) Run(ctx context.Context, config string) error {
	if err := c.Pull(ctx); err != nil {
		return err
	}
	ref := c.Reference()
	req := c.request(ref, config)
	if c.StableCgroup {
		parent, err := c.prepareCgroup(ctx)
		if err != nil {
			return err
		}
		req.HostConfig.CgroupParent = parent
	}
	old, err := c.found(ctx)
	if err != nil {
		return err
	}
	if old != nil {
		resource.Progress(ctx, "stopping the old Caddy")
		if err := c.Client.StopContainer(ctx, old.ID, stopWait); err != nil && !docker.IsNotFound(err) {
			return fmt.Errorf("can't stop the old Caddy: %w", err)
		}
		if err := c.Client.RemoveContainer(ctx, old.ID, true); err != nil && !docker.IsNotFound(err) {
			return fmt.Errorf("can't remove the old Caddy: %w", err)
		}
	}
	id, err := c.Client.CreateContainer(ctx, ingress.ContainerName, req)
	if err != nil {
		return fmt.Errorf("docker can't create %s: %w", ingress.ContainerName, err)
	}
	resource.Progress(ctx, "starting Caddy")
	if err := c.Client.StartContainer(ctx, id); err != nil {
		return fmt.Errorf("docker can't start %s: %w", ingress.ContainerName, err)
	}
	return nil
}

// request is Caddy's container: on the server's own network, as a user that
// isn't root, with only the capability to bind low ports, and nothing writable
// but its own directories.
func (c *Container) request(ref, config string) *docker.CreateRequest {
	uid, gid, _ := proxyUser()
	// Docker takes an absolute path alone, and --data-dir may not be one.
	dir, err := filepath.Abs(c.Dir)
	if err != nil {
		dir = c.Dir
	}
	bind := func(name, target, options string) string {
		return filepath.Join(dir, name) + ":" + target + ":" + options
	}
	req := &docker.CreateRequest{Config: docker.Config{
		Image:  ref,
		Cmd:    []string{"caddy", "run", "--config", config, "--resume"},
		User:   strconv.Itoa(uid) + ":" + strconv.Itoa(gid),
		Labels: map[string]string{ownLabel: "caddy", versionLabel: Tag},
		Env:    []string{"XDG_DATA_HOME=" + containerData, "XDG_CONFIG_HOME=" + containerConfig, AdminEnv(c.Paths())},
	}}
	req.HostConfig = docker.HostConfig{
		NetworkMode:   "host",
		RestartPolicy: docker.RestartPolicy{Name: "unless-stopped"},
		Binds: []string{
			bind("data", containerData, "Z"), bind("config", containerConfig, "Z"), bind("run", containerRun, "Z"),
			bind(bootDirName, containerBoot, "ro,Z"),
		},
		CapDrop: []string{"ALL"},
		CapAdd:  []string{"NET_BIND_SERVICE"},
		// The image gives its binary that capability as a file capability, which
		// no-new-privileges ignores, and a daemon can set that for every container.
		// A container can say otherwise for itself (Moby's parseSecurityOpt, in
		// daemon_unix.go), so a hardened daemon stays hardened for all the rest.
		SecurityOpt:    []string{"no-new-privileges=false"},
		ReadonlyRootfs: true,
		Tmpfs:          map[string]string{"/tmp": "rw,noexec,nosuid,size=16m"},
		LogConfig:      &docker.LogConfig{Type: "json-file", Config: map[string]string{"max-size": "10m", "max-file": "3"}},
		Memory:         memoryLimit,
		MemorySwap:     memoryLimit,
		// An engine with userns-remap refuses the host network otherwise, and
		// nothing here is any use inside a user namespace.
		UsernsMode: "host",
	}
	return req
}

// Abandon stops a Caddy that failed to start from trying again, and leaves it
// for docker logs to say why.
func (c *Container) Abandon(ctx context.Context) error {
	got, err := c.found(ctx)
	if err != nil || got == nil {
		return err
	}
	if err := c.Client.UpdateRestartPolicy(ctx, got.ID, docker.RestartPolicy{Name: "no"}); err != nil && !docker.IsNotFound(err) {
		return err
	}
	if err := c.Client.StopContainer(ctx, got.ID, time.Second); err != nil && !docker.IsNotFound(err) {
		return err
	}
	return nil
}

// AdaptCaddyfile runs a short-lived, network-isolated Caddy container to adapt a
// Caddyfile when the ingress container isn't running yet (e.g., creating a server's
// first website).
func (c *Container) AdaptCaddyfile(ctx context.Context, caddyfile []byte) ([]byte, error) {
	if c.Client == nil {
		return nil, errors.New("docker isn't available to run Caddy's adapter")
	}
	if err := c.Pull(ctx); err != nil {
		return nil, err
	}
	uid, gid, _ := proxyUser()
	name := fmt.Sprintf("dockwell-caddy-adapt-%d", time.Now().UnixNano())
	req := &docker.CreateRequest{
		Config: docker.Config{
			Image:      c.Reference(),
			Entrypoint: []string{"/bin/sh", "-c", `printf '%s\n' "$1" >/tmp/Caddyfile && exec caddy adapt --config /tmp/Caddyfile --adapter caddyfile`, "adapt"},
			Cmd:        []string{string(caddyfile)},
			User:       strconv.Itoa(uid) + ":" + strconv.Itoa(gid),
			Labels:     map[string]string{docker.OwnPrefix + "helper": "caddy-adapt"},
		},
		HostConfig: docker.HostConfig{
			NetworkMode:    "none",
			CapDrop:        []string{"ALL"},
			ReadonlyRootfs: true,
			Tmpfs:          map[string]string{"/tmp": "rw,noexec,nosuid,size=4m"},
			Memory:         128 << 20,
			MemorySwap:     128 << 20,
		},
	}
	id, err := c.Client.CreateContainer(ctx, name, req)
	if err != nil {
		return nil, fmt.Errorf("can't create Caddy validator container: %w", err)
	}
	defer func() {
		_ = c.Client.RemoveContainer(context.WithoutCancel(ctx), id, true)
	}()
	if err := c.Client.StartContainer(ctx, id); err != nil {
		return nil, fmt.Errorf("can't start Caddy validator container: %w", err)
	}
	exitCode, err := c.Client.WaitContainer(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("waiting for Caddy validator: %w", err)
	}
	logs, err := c.Client.ContainerLogs(ctx, id, false, docker.LogOptions{})
	if err != nil {
		return nil, fmt.Errorf("reading Caddy validator output: %w", err)
	}
	defer logs.Close()
	var stdout, stderr bytes.Buffer
	for {
		entry, lerr := logs.Next()
		if errors.Is(lerr, io.EOF) {
			break
		}
		if lerr != nil {
			return nil, fmt.Errorf("reading Caddy validator output: %w", lerr)
		}
		if entry.Stream == docker.Stderr {
			if stderr.Len() < 64<<10 {
				stderr.Write(entry.Text)
				stderr.WriteByte('\n')
			}
		} else if stdout.Len() < 512<<10 {
			stdout.Write(entry.Text)
			stdout.WriteByte('\n')
		}
	}
	if exitCode != 0 {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(stdout.String())
		}
		if msg == "" {
			msg = fmt.Sprintf("caddy adapt exited with status %d", exitCode)
		}
		return nil, &adminError{Status: 400, Message: msg}
	}
	return stdout.Bytes(), nil
}

// Remove stops Caddy gracefully and removes its container, and its data stays.
func (c *Container) Remove(ctx context.Context) error {
	got, err := c.found(ctx)
	if err != nil || got == nil {
		return err
	}
	if err := c.Client.StopContainer(ctx, got.ID, stopWait); err != nil && !docker.IsNotFound(err) {
		return fmt.Errorf("can't stop Caddy: %w", err)
	}
	if err := c.Client.RemoveContainer(ctx, got.ID, true); err != nil && !docker.IsNotFound(err) {
		return fmt.Errorf("can't remove Caddy: %w", err)
	}
	return nil
}

// Cgroup is the running proxy's cgroup v2 path, as /proc says it of its first
// process, such as "/system.slice/docker-0123….scope", or empty while it doesn't
// run: what the private network lets alone of this server's processes send on a
// fleet ingress path (ADR 0120).
func (c *Container) Cgroup(ctx context.Context) string {
	group, _ := c.FleetCgroup(ctx)
	return group
}

// FleetCgroup reads the cgroup used by the fleet firewall, distinguishing an
// absent proxy from an unavailable Docker Engine.
func (c *Container) FleetCgroup(ctx context.Context) (string, error) {
	got, err := c.found(ctx)
	if err != nil || got == nil {
		return "", err
	}
	parent := persistentProxyCgroup(got.HostConfig.CgroupParent)
	if !got.State.Running || got.State.Pid <= 0 {
		return parent, nil
	}
	path := cgroupOf(c.proc(), got.State.Pid)
	if path == "" && cgroupV2Mount() != "" {
		return "", errors.New("could not read Caddy's running cgroup. Check its process and retry")
	}
	if parent != "" && strings.HasPrefix(path, parent+"/") {
		return parent, nil
	}
	return path, nil
}

const (
	cgroupfsParent = "dockwellproxy"
	systemdParent  = "dockwellproxy.slice"
	proxySliceUnit = "[Unit]\nDescription=Dockwell ingress proxy cgroup\nStopWhenUnneeded=no\n"
	proxySlicePath = "/etc/systemd/system/" + systemdParent
)

var systemctlTool = hosttool.Tool{Name: "systemctl", Paths: []string{"/usr/bin/systemctl", "/bin/systemctl"}}

func persistentProxyCgroup(parent string) string {
	switch parent {
	case "/" + cgroupfsParent:
		return parent
	case systemdParent:
		return "/" + parent
	}
	return ""
}

func cgroupV2Mount() string {
	mount := "/sys/fs/cgroup"
	if _, err := os.Stat(filepath.Join(mount, "cgroup.controllers")); err != nil {
		mount = filepath.Join(mount, "unified")
		if _, err := os.Stat(filepath.Join(mount, "cgroup.controllers")); err != nil {
			return ""
		}
	}
	return mount
}

func (c *Container) prepareCgroup(ctx context.Context) (string, error) {
	mount := cgroupV2Mount()
	if mount == "" {
		return "", nil // cgroup v1 hosts can still run all local routes
	}
	info, err := c.Client.Info(ctx)
	if err != nil {
		return "", err
	}
	if info.Rootless() {
		return "", nil
	}
	switch info.CgroupDriver {
	case "cgroupfs":
		if err := os.MkdirAll(filepath.Join(mount, cgroupfsParent), 0o750); err != nil {
			return "", fmt.Errorf("could not create Caddy's cgroup parent: %w", err)
		}
		return "/" + cgroupfsParent, nil
	case "systemd":
		old, err := os.ReadFile(proxySlicePath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			f, err := os.OpenFile(proxySlicePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return "", err
			}
			_, writeErr := f.WriteString(proxySliceUnit)
			if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
				return "", err
			}
		case err != nil:
			return "", err
		case string(old) != proxySliceUnit:
			return "", fmt.Errorf("systemd unit %s is already in use. Free the Dockwell ingress slice and retry", systemdParent)
		}
		runner := &hosttool.Runner{}
		for _, args := range [][]string{{"daemon-reload"}, {"start", systemdParent}} {
			res, err := runner.Run(ctx, systemctlTool, 15*time.Second, nil, args...)
			if err != nil {
				return "", err
			}
			if res.Code != 0 {
				return "", hosttool.Fail("systemctl", res)
			}
		}
		return systemdParent, nil
	default:
		return "", nil
	}
}

// RemoveEmptyParent removes the dedicated parent after its proxy is gone.
func RemoveEmptyParent(ctx context.Context, runner *hosttool.Runner) error {
	mount := cgroupV2Mount()
	if mount == "" {
		return nil
	}
	if err := os.Remove(filepath.Join(mount, cgroupfsParent)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("could not remove the fleet proxy cgroup: %w", err)
	}
	body, err := os.ReadFile(proxySlicePath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if string(body) != proxySliceUnit {
		return nil
	}
	events, err := os.ReadFile(filepath.Join(mount, systemdParent, "cgroup.events")) //nolint:gosec // fixed kernel mount and slice
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if strings.Contains(string(events), "populated 1") {
		return errors.New("the Dockwell proxy slice still has processes. Remove its ingress container and retry")
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		result, err := runner.Run(ctx, systemctlTool, 15*time.Second, nil, "stop", systemdParent)
		if err != nil || result.Code != 0 {
			return errors.Join(err, hosttool.Fail("systemctl", result))
		}
	}
	if err := os.Remove(proxySlicePath); err != nil {
		return err
	}
	if _, err := os.Stat("/run/systemd/system"); err == nil {
		result, err := runner.Run(ctx, systemctlTool, 15*time.Second, nil, "daemon-reload")
		if err != nil || result.Code != 0 {
			return errors.Join(err, hosttool.Fail("systemctl", result))
		}
	}
	return nil
}

// proc is where the server's processes are.
func (c *Container) proc() string {
	if c.Proc != "" {
		return c.Proc
	}
	return "/proc"
}

// cgroupOf reads a process's cgroup v2 path, the "0::" line of its cgroup file.
func cgroupOf(proc string, pid int) string {
	b, err := os.ReadFile(filepath.Join(proc, strconv.Itoa(pid), "cgroup")) //nolint:gosec // the kernel's own table, or a test's
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if path, ok := strings.CutPrefix(line, "0::"); ok && strings.HasPrefix(path, "/") && path != "/" {
			return path
		}
	}
	return ""
}
