// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"strings"
	"sync"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

// MongoDB's official image runs a temporary mongod on 127.0.0.1:27017 during its
// first start, then stops it with mongod --shutdown and immediately execs the real
// mongod on 0.0.0.0:27017. Because mongod --shutdown waits only for mongod.lock to
// clear while FTDC and process teardown still hold the socket (docker-library/mongo#730),
// the real mongod can fail to bind and exit with code 48 (Address already in use).
// Because the init banner only appears on a fresh volume, this race can happen at
// most once per container.
const (
	// MongoFirstStartExitCode is mongod's exit code when its listening address is in use.
	MongoFirstStartExitCode = 48
	// MongoFirstStartRetries is how many times Dockwell recovers a MongoDB container
	// when its first start ends with verified exit code 48 bind evidence.
	MongoFirstStartRetries = 1

	mongoStockEntrypoint = "/usr/local/bin/docker-entrypoint.sh"
	mongoDefaultPath     = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

	// Local streaming bounds when inspecting the newly created container's log in
	// O(1) memory. Sized above a stock MongoDB 8.0/9.0 fresh-volume startup while
	// capping CPU and I/O on noisy containers or drivers that ignore bounds.
	mongoMaxLogLines = 2000
	mongoMaxLogBytes = 1 << 20
)

var (
	mongoInitBanner     = []byte("MongoDB init process complete; ready for start up.")
	mongoListenerErr    = []byte("Error setting up listener")
	mongoAddrInUse      = []byte("Address already in use")
	mongoTempServerPort = []byte(":27017")
)

// IsMongoInitEntrypoint reports whether the container's effective entrypoint
// resolves to the official image's stock /usr/local/bin/docker-entrypoint.sh
// (without a shadowing mount or custom PATH prefix) and enters the initdb
// branch (empty command, an option "-...", or "mongod").
func IsMongoInitEntrypoint(entrypoint, cmd []string, img *docker.Image, containerEnv []string, mounts []docker.MountPoint) bool {
	if len(entrypoint) != 1 {
		return false
	}
	if len(cmd) > 0 && !strings.HasPrefix(cmd[0], "-") && cmd[0] != "mongod" {
		return false
	}
	exe := entrypoint[0]
	switch {
	case strings.HasPrefix(exe, "/"):
		if path.Clean(exe) != mongoStockEntrypoint {
			return false
		}
		return !mountShadowsPath(mounts, mongoStockEntrypoint)
	case exe == "docker-entrypoint.sh":
		// A bare entrypoint name is only trusted when the image config itself
		// declares the stock entrypoint and PATH resolves it directly to
		// /usr/local/bin/docker-entrypoint.sh with no shadowing mounts.
		if img == nil || img.Config == nil || len(img.Config.Entrypoint) != 1 {
			return false
		}
		imgExe := img.Config.Entrypoint[0]
		if imgExe != "docker-entrypoint.sh" && path.Clean(imgExe) != mongoStockEntrypoint {
			return false
		}
		pathEnv := envValue(containerEnv, "PATH")
		if pathEnv == "" {
			pathEnv = envValue(img.Config.Env, "PATH")
		}
		if pathEnv == "" {
			pathEnv = mongoDefaultPath
		}
		foundBin := false
		for _, rawDir := range strings.Split(pathEnv, ":") {
			dir := path.Clean(rawDir)
			if dir == "/usr/local/bin" {
				if mountShadowsPath(mounts, mongoStockEntrypoint) {
					return false
				}
				foundBin = true
				break
			}
			// Only the stock /usr/local/sbin prefix ahead of /usr/local/bin is
			// accepted, and it must not be shadowed by a mount.
			if dir != "/usr/local/sbin" || mountShadowsPath(mounts, dir) {
				return false
			}
		}
		return foundBin
	default:
		return false
	}
}

func envValue(env []string, key string) string {
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			return v
		}
	}
	return ""
}

func mountShadowsPath(mounts []docker.MountPoint, target string) bool {
	cleanTarget := path.Clean(target)
	for _, m := range mounts {
		if m.Destination == "" {
			continue
		}
		cleanMount := path.Clean(m.Destination)
		if cleanMount == "/" || cleanMount == cleanTarget || strings.HasPrefix(cleanTarget, cleanMount+"/") {
			return true
		}
	}
	return false
}

// inspectOfficialMongoImage checks that c's image has provenance from the
// official Docker Hub mongo repository (including a pinned workload's kept
// reference label and a matching registry RepoDigest).
//
// Note: Docker's containerd image store can synthesize a RepoDigest from a
// locally tagged or archive-loaded image named "mongo". If such a local image
// also resolves to /usr/local/bin/docker-entrypoint.sh and emits the
// init-complete banner followed by a port-27017 bind failure, Dockwell recovers
// it at most once; that is acceptable because recovery grants only one restart
// and the container's health checks must still pass afterwards.
func (d *Docker) inspectOfficialMongoImage(ctx context.Context, c *docker.Container) (*docker.Image, bool) {
	ref := workloadImageRef(c)
	if docker.Repository(ref) != "mongo" {
		return nil, false
	}
	if d.Client == nil || c.Image == "" {
		return nil, false
	}
	img, err := d.Client.InspectImage(ctx, c.Image)
	if err != nil {
		return nil, false
	}
	for _, known := range img.RepoDigests {
		if repo, digest, ok := strings.Cut(known, "@"); ok && digest != "" && docker.Repository(repo) == "mongo" {
			return img, true
		}
	}
	return nil, false
}

// isSharedNetworkMode reports network modes that share ports outside the
// container's own network namespace (host or another container's namespace).
func isSharedNetworkMode(mode string) bool {
	return mode == "host" || strings.HasPrefix(mode, "container:")
}

// MongoInitBindFailure streams r (capped in lines and wire bytes) and reports
// whether the official entrypoint's init-complete banner appeared followed by
// the final server's port-27017 "Address already in use" listener bind failure,
// exactly once. Truncated, oversized, or errored streams fail closed.
func MongoInitBindFailure(r *docker.LogReader) bool {
	sawInit := false
	matches := 0
	var lines int
	var wireBytes int64
	for {
		entry, err := r.Next()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return matches == 1
			}
			return false
		}
		lines++
		wireBytes += int64(entry.Size)
		if lines > mongoMaxLogLines || wireBytes > mongoMaxLogBytes {
			return false
		}
		if bytes.Contains(entry.Text, mongoInitBanner) {
			sawInit = true
			continue
		}
		if sawInit && isMongoPort27017BindFailure(entry.Text) {
			matches++
			sawInit = false
			if matches > 1 {
				return false
			}
		}
	}
}

func isMongoPort27017BindFailure(line []byte) bool {
	return bytes.Contains(line, mongoListenerErr) &&
		bytes.Contains(line, mongoAddrInUse) &&
		bytes.Contains(line, mongoTempServerPort)
}

// mongoFirstStartState holds per-container first-start recovery state scoped to
// the single revision rollout step that created the container.
type mongoFirstStartState struct {
	mu             sync.Mutex
	stepToken      any
	baseline       int
	absorbed       int
	retries        int
	reported       int
	policy         string
	pendingRestart bool
	latchedReady   bool
}

func (s *mongoFirstStartState) hasRestartPolicy() bool {
	return s.policy != "" && s.policy != "no"
}

// armFirstStart registers a newly created container before its first start when
// it is running inside an active revision rollout (outcome callback present,
// not offline reconcile, not a paused or stopped create) and matches the
// official MongoDB image, stock entrypoint, and isolated network requirements.
// Arming is scoped to the step and cleared automatically on step end or abort.
func (d *Docker) armFirstStart(ctx context.Context, c *docker.Container, spec *resourcev1.Container) {
	if c == nil || resource.OutcomeFunc(ctx) == nil || resource.DeployOf(ctx).Reconcile != "" {
		return
	}
	step := resource.StepToken(ctx)
	if step == nil {
		return
	}
	if spec != nil && (spec.GetDesiredRunState() == paused || IsStopped(spec)) {
		return
	}
	if isSharedNetworkMode(c.HostConfig.NetworkMode) {
		return
	}
	img, ok := d.inspectOfficialMongoImage(ctx, c)
	if !ok {
		return
	}
	if !IsMongoInitEntrypoint(c.Config.Entrypoint, c.Config.Cmd, img, c.Config.Env, c.Mounts) {
		return
	}
	state := &mongoFirstStartState{
		stepToken: step,
		baseline:  c.RestartCount,
		absorbed:  c.RestartCount,
		policy:    c.HostConfig.RestartPolicy.Name,
	}
	d.firstStarts.Store(c.ID, state)
	resource.OnStepEnd(ctx, func() { d.clearFirstStart(c.ID, state) })
}

func (d *Docker) clearFirstStart(id string, expected *mongoFirstStartState) {
	d.firstStarts.CompareAndDelete(id, expected)
}

func (d *Docker) firstStartOf(ctx context.Context, id string) *mongoFirstStartState {
	step := resource.StepToken(ctx)
	if step == nil {
		return nil
	}
	if v, ok := d.firstStarts.Load(id); ok {
		if s := v.(*mongoFirstStartState); s.stepToken == step {
			return s
		}
	}
	return nil
}

// markReady permanently latches readiness so a later failure or verification
// wait can never trigger first-start recovery.
func (s *mongoFirstStartState) markReady() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.latchedReady = true
	s.mu.Unlock()
}

// initialRestarts returns the restart baseline captured before the container's
// first start (or the already-absorbed count on a repeated wait in the same
// step), so an over-limit restart count before the first inspect fails
// immediately instead of becoming the baseline.
func (s *mongoFirstStartState) initialRestarts(observed int) int {
	if s == nil {
		return observed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.absorbed
}

// recoverRestarting absorbs at most one restart (RestartCount == baseline+1)
// under a Docker restart policy when the newly created container's log shows
// the init-complete banner followed by the port-27017 bind failure once.
func (s *mongoFirstStartState) recoverRestarting(ctx context.Context, d *Docker, t Target, c *docker.Container, restarts *int) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latchedReady || !s.hasRestartPolicy() {
		return false
	}
	st := c.State
	if c.RestartCount-s.baseline > MongoFirstStartRetries {
		return false
	}
	if st.Restarting && c.RestartCount == s.absorbed {
		// Already absorbed this restart and still waiting for Docker's backoff.
		if s.absorbed > s.baseline || s.pendingRestart {
			return true
		}
		// Docker entered Restarting before incrementing RestartCount.
		if st.ExitCode != MongoFirstStartExitCode || s.retries >= MongoFirstStartRetries {
			return false
		}
		if !s.verifyWholeLogLocked(ctx, d, c) {
			return false
		}
		s.pendingRestart = true
		s.retries++
		s.reportLocked(ctx, t.Service)
		return true
	}

	delta := c.RestartCount - s.absorbed
	if delta != 1 {
		return false
	}
	if s.pendingRestart {
		s.absorbed = c.RestartCount
		*restarts = s.absorbed
		s.pendingRestart = false
		return true
	}
	if s.retries >= MongoFirstStartRetries {
		return false
	}
	if !s.verifyWholeLogLocked(ctx, d, c) {
		return false
	}
	s.retries++
	s.absorbed = c.RestartCount
	*restarts = s.absorbed
	s.reportLocked(ctx, t.Service)
	return true
}

// recoverExited starts a stopped MongoDB container once when its first start
// exited with code 48 under restart: no, after verifying the newly created
// container's log shows the init-complete banner followed by the port-27017
// bind failure once. Containers with a restart policy are never started here.
func (s *mongoFirstStartState) recoverExited(ctx context.Context, d *Docker, t Target, c *docker.Container) (bool, error) {
	if s == nil {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	st := c.State
	if s.latchedReady || s.hasRestartPolicy() || st.ExitCode != MongoFirstStartExitCode || s.retries >= MongoFirstStartRetries {
		return false, nil
	}
	if !s.verifyWholeLogLocked(ctx, d, c) {
		return false, nil
	}
	attempt := s.retries + 1
	resource.Stage(ctx, resource.PhaseStarting, fmt.Sprintf("Restarting %s after MongoDB's setup left its port busy (attempt %d)", t.Service, attempt))
	if err := d.Client.StartContainer(ctx, c.ID); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, fmt.Errorf("docker can't start %s again after MongoDB's setup left its port busy: %w", t.Name, hideIn(err, valuesInContainer(c)))
	}
	s.retries = attempt
	s.reportLocked(ctx, t.Service)
	return true, nil
}

func (s *mongoFirstStartState) reportLocked(ctx context.Context, service string) {
	for s.reported < s.retries {
		s.reported++
		resource.Stage(ctx, resource.PhaseStarting, fmt.Sprintf("Restarting %s after MongoDB's setup left its port busy (attempt %d)", service, s.reported))
		resource.Report(ctx, resource.Outcome{
			FirstStartRetry: &resource.FirstStartRetry{
				ExitCode: MongoFirstStartExitCode,
				Attempt:  s.reported,
			},
		})
	}
}

// verifyWholeLogLocked streams the newly created container's whole log with a
// pre-decode wire byte cap and checks for a single init-complete + port-27017
// bind failure match.
func (s *mongoFirstStartState) verifyWholeLogLocked(ctx context.Context, d *Docker, c *docker.Container) bool {
	reading, cancel := context.WithTimeout(ctx, logRefusalWait)
	defer cancel()
	r, err := d.Client.ContainerLogs(reading, c.ID, c.Config.Tty, docker.LogOptions{MaxBytes: mongoMaxLogBytes})
	if err != nil {
		return false
	}
	defer r.Close()
	return MongoInitBindFailure(r)
}
