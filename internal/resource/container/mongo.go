// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"bytes"
	"context"
	"fmt"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/resource"
)

// MongoDB's official image runs a temporary mongod on 127.0.0.1:27017 during its
// first start, then stops it with mongod --shutdown and immediately execs the real
// mongod on 0.0.0.0:27017. Because mongod --shutdown waits only for mongod.lock to
// clear while FTDC and process teardown still hold the socket (docker-library/mongo#730),
// the real mongod can fail to bind and exit with code 48 (Address already in use).
const (
	// MongoFirstStartExitCode is mongod's exit code when its listening address is in use.
	MongoFirstStartExitCode = 48
	// MongoFirstStartRetries is how many times Dockwell recovers a MongoDB container
	// when its first start ends with verified exit code 48 bind evidence.
	MongoFirstStartRetries = 2
	// Local streaming bounds when inspecting one failed run's log in O(1) memory.
	// Sized above a stock MongoDB 8.0 fresh-volume startup (~200-400 lines) while
	// capping CPU and I/O on noisy containers or drivers that ignore Docker bounds.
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
// and command enter the official mongo image's docker-entrypoint.sh initdb
// branch: entrypoint is docker-entrypoint.sh and the first command argument is
// either empty, an option ("-..."), or "mongod".
func IsMongoInitEntrypoint(entrypoint, cmd []string) bool {
	if len(entrypoint) != 1 || path.Base(entrypoint[0]) != "docker-entrypoint.sh" {
		return false
	}
	if len(cmd) == 0 || strings.HasPrefix(cmd[0], "-") {
		return true
	}
	return cmd[0] == "mongod"
}

// isOfficialMongoImage checks that c's image has provenance from the official
// Docker Hub mongo repository (including a pinned workload's kept reference
// label and a matching registry RepoDigest). Custom local images tagged "mongo"
// or renamed repositories without established provenance stay out.
func (d *Docker) isOfficialMongoImage(ctx context.Context, c *docker.Container) bool {
	ref := workloadImageRef(c)
	if docker.Repository(ref) != "mongo" {
		return false
	}
	if d.Client == nil || c.Image == "" {
		return false
	}
	img, err := d.Client.InspectImage(ctx, c.Image)
	if err != nil {
		return false
	}
	for _, known := range img.RepoDigests {
		if repo, digest, ok := strings.Cut(known, "@"); ok && digest != "" && docker.Repository(repo) == "mongo" {
			return true
		}
	}
	return false
}

// isSharedNetworkMode reports network modes that share ports outside the
// container's own network namespace (host or another container's namespace).
func isSharedNetworkMode(mode string) bool {
	return mode == "host" || strings.HasPrefix(mode, "container:")
}

// MongoInitBindFailure streams r (capped in lines and bytes) and reports
// whether the official entrypoint's init-complete banner appeared, followed by
// the final server's port-27017 "Address already in use" listener bind failure.
func MongoInitBindFailure(r *docker.LogReader) bool {
	sawInit := false
	var lines, totalBytes int
	for lines < mongoMaxLogLines && totalBytes < mongoMaxLogBytes {
		entry, err := r.Next()
		if err != nil {
			break
		}
		lines++
		totalBytes += len(entry.Text)
		if !sawInit {
			if bytes.Contains(entry.Text, mongoInitBanner) {
				sawInit = true
			}
			continue
		}
		if isMongoPort27017BindFailure(entry.Text) {
			return true
		}
	}
	return false
}

// MongoInitBindFailureLines checks MongoInitBindFailure against an in-memory
// slice of lines (used by unit tests).
func MongoInitBindFailureLines(lines []string) bool {
	sawInit := false
	var count, totalBytes int
	for _, line := range lines {
		if count >= mongoMaxLogLines || totalBytes >= mongoMaxLogBytes {
			break
		}
		b := []byte(line)
		count++
		totalBytes += len(b)
		if !sawInit {
			if bytes.Contains(b, mongoInitBanner) {
				sawInit = true
			}
			continue
		}
		if isMongoPort27017BindFailure(b) {
			return true
		}
	}
	return false
}

func isMongoPort27017BindFailure(line []byte) bool {
	return bytes.Contains(line, mongoListenerErr) &&
		bytes.Contains(line, mongoAddrInUse) &&
		bytes.Contains(line, mongoTempServerPort)
}

type exitKey struct {
	startNano int64
	endNano   int64
}

// mongoFirstStartState holds per-container first-start recovery state across
// repeated waits for the same rollout step (e.g. startFirst followed by Healthy).
// Only containers newly created by a non-restart rollout are armed.
type mongoFirstStartState struct {
	mu           sync.Mutex
	baseline     int
	absorbed     int
	retries      int
	reported     int
	policy       string
	armedAt      time.Time
	latchedReady bool
	pendingExit  exitKey
	checkedExits map[exitKey]bool
}

func (s *mongoFirstStartState) hasRestartPolicy() bool {
	return s.policy != "" && s.policy != "no"
}

// armFirstStart registers a newly created container before its first start when
// it meets all eligibility criteria: official MongoDB image with verified
// provenance, official docker-entrypoint.sh init branch, and isolated network.
func (d *Docker) armFirstStart(ctx context.Context, c *docker.Container) {
	if c == nil || isSharedNetworkMode(c.HostConfig.NetworkMode) {
		return
	}
	if !IsMongoInitEntrypoint(c.Config.Entrypoint, c.Config.Cmd) {
		return
	}
	if !d.isOfficialMongoImage(ctx, c) {
		return
	}
	armedAt := c.Created
	if armedAt.IsZero() {
		armedAt = time.Now()
	}
	armedAt = armedAt.Add(-time.Second)
	d.firstStarts.Store(c.ID, &mongoFirstStartState{
		baseline:     c.RestartCount,
		absorbed:     c.RestartCount,
		policy:       c.HostConfig.RestartPolicy.Name,
		armedAt:      armedAt,
		checkedExits: map[exitKey]bool{},
	})
}

func (d *Docker) firstStartOf(id string) *mongoFirstStartState {
	if v, ok := d.firstStarts.Load(id); ok {
		return v.(*mongoFirstStartState)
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
// rollout), so an over-limit restart count before the first inspect fails
// immediately instead of becoming the baseline.
func (s *mongoFirstStartState) initialRestarts(observed int) int {
	if s == nil {
		return observed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.absorbed
}

type containerRun struct {
	start, end  time.Time
	exitCode    int
	hasExitCode bool
}

// pairContainerRuns matches container start events with their following die
// events in chronological order, producing the bounded time window and exit
// code for each completed run.
func pairContainerRuns(events []docker.ContainerEvent) []containerRun {
	var runs []containerRun
	var currentStart time.Time
	for _, ev := range events {
		switch ev.Action {
		case "start":
			currentStart = ev.At
		case "die":
			runs = append(runs, containerRun{
				start:       currentStart,
				end:         ev.At,
				exitCode:    ev.ExitCode,
				hasExitCode: ev.HasExitCode,
			})
			currentStart = time.Time{}
		}
	}
	return runs
}

// recoverRestarting absorbs up to MongoFirstStartRetries restarts under a
// Docker restart policy, requiring exit code 48 and bounded run-log evidence
// for every unobserved exit since the baseline.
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
		if s.absorbed > s.baseline {
			return true
		}
		// Docker entered Restarting before incrementing RestartCount.
		if st.ExitCode != MongoFirstStartExitCode || s.retries >= MongoFirstStartRetries {
			return false
		}
		if st.StartedAt.IsZero() || st.FinishedAt.IsZero() || st.FinishedAt.Before(st.StartedAt) {
			return false
		}
		key := exitKey{startNano: st.StartedAt.UnixNano(), endNano: st.FinishedAt.UnixNano()}
		if s.pendingExit == key {
			return true
		}
		if !s.verifyRunLogLocked(ctx, d, c, st.StartedAt, st.FinishedAt) {
			return false
		}
		s.pendingExit = key
		s.retries++
		s.reportLocked(ctx, t.Service)
		return true
	}

	delta := c.RestartCount - s.absorbed
	if delta <= 0 {
		return false
	}
	// Same exit already verified while Restarting was true before RestartCount bumped.
	if delta == 1 && s.pendingExit.endNano != 0 && !st.FinishedAt.IsZero() && st.FinishedAt.UnixNano() == s.pendingExit.endNano {
		s.absorbed = c.RestartCount
		*restarts = s.absorbed
		s.pendingExit = exitKey{}
		return true
	}
	if s.retries+delta > MongoFirstStartRetries {
		return false
	}
	// Verify every unobserved exit between s.absorbed and c.RestartCount using
	// Docker's start/die events and each exit's bounded log window.
	until := time.Now()
	if st.StartedAt.After(until) {
		until = st.StartedAt
	}
	if st.FinishedAt.After(until) {
		until = st.FinishedAt
	}
	events, err := d.Client.ContainerEvents(ctx, c.ID, s.armedAt, until.Add(2*time.Second))
	if err != nil {
		return false
	}
	runs := pairContainerRuns(events)
	prevIdx := s.absorbed - s.baseline
	needTotal := c.RestartCount - s.baseline
	if len(runs) < needTotal {
		return false
	}
	for k := prevIdx; k < needTotal; k++ {
		run := runs[k]
		if !run.hasExitCode || run.exitCode != MongoFirstStartExitCode {
			return false
		}
		if run.start.IsZero() || run.end.IsZero() || run.end.Before(run.start) {
			return false
		}
		if !s.verifyRunLogLocked(ctx, d, c, run.start, run.end) {
			return false
		}
	}
	s.retries += delta
	s.absorbed = c.RestartCount
	*restarts = s.absorbed
	s.pendingExit = exitKey{}
	s.reportLocked(ctx, t.Service)
	return true
}

// recoverExited starts a stopped MongoDB container again when its first start
// exited with code 48 under restart: no, after verifying that exact failed
// run's log shows the init-complete banner followed by the port-27017 bind
// failure. Containers with a restart policy are never started manually here.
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
	if st.StartedAt.IsZero() || st.FinishedAt.IsZero() || st.FinishedAt.Before(st.StartedAt) {
		return false, nil
	}
	if !s.verifyRunLogLocked(ctx, d, c, st.StartedAt, st.FinishedAt) {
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

// verifyRunLogLocked streams the container log bounded to [runStart, runEnd]
// and caches the verdict per identified exit so backoff polls never reread it.
func (s *mongoFirstStartState) verifyRunLogLocked(ctx context.Context, d *Docker, c *docker.Container, runStart, runEnd time.Time) bool {
	key := exitKey{startNano: runStart.UnixNano(), endNano: runEnd.UnixNano()}
	if matched, ok := s.checkedExits[key]; ok {
		return matched
	}
	reading, cancel := context.WithTimeout(ctx, logRefusalWait)
	defer cancel()
	r, err := d.Client.ContainerLogs(reading, c.ID, c.Config.Tty, docker.LogOptions{Since: runStart, Until: runEnd})
	if err != nil {
		// Transient log read failure is not cached as a permanent negative when
		// the parent context was canceled; otherwise cache for this exit.
		if ctx.Err() == nil {
			s.checkedExits[key] = false
		}
		return false
	}
	defer r.Close()
	matched := MongoInitBindFailure(r)
	s.checkedExits[key] = matched
	return matched
}
