// SPDX-License-Identifier: AGPL-3.0-only

package container

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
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
	// MongoFirstStartRetries is how many times Dockwell starts a MongoDB container again
	// when its first start ends with exit code 48.
	MongoFirstStartRetries = 2
)

// mongoExitLogLines is how many lines from the end of a MongoDB container's
// log mongoInitExited48 reads. The init banner is ~45 lines before exit code 48,
// and a Docker restart policy may append another ~50 startup lines before the
// next health poll.
const mongoExitLogLines = 250

// IsMongoServer reports whether a container running image with entrypoint and cmd
// runs the official MongoDB server (mongod) through the image's entrypoint.
func IsMongoServer(image string, entrypoint, cmd []string) bool {
	if mongoRepository(image) != "mongo" {
		return false
	}
	if len(entrypoint) > 0 {
		name := path.Base(entrypoint[0])
		if len(entrypoint) != 1 || (name != "docker-entrypoint.sh" && name != "docker-entrypoint") {
			return false
		}
	}
	if len(cmd) == 0 || strings.HasPrefix(cmd[0], "-") {
		return true
	}
	if shell := path.Base(cmd[0]); (shell == "sh" || shell == "bash") && len(cmd) >= 3 && cmd[1] == "-c" {
		words := strings.Fields(cmd[2])
		if len(words) > 0 && words[0] == "exec" {
			words = words[1:]
		}
		return len(words) > 0 && path.Base(words[0]) == "mongod"
	}
	return path.Base(cmd[0]) == "mongod"
}

// mongoRepository is an image's Docker Hub repository without tag, digest,
// default registry host or library/ prefix.
func mongoRepository(image string) string {
	repo, _, _ := strings.Cut(image, "@")
	if i := strings.LastIndex(repo, ":"); i > strings.LastIndex(repo, "/") {
		repo = repo[:i]
	}
	for _, host := range []string{"docker.io/", "index.docker.io/", "registry-1.docker.io/"} {
		repo = strings.TrimPrefix(repo, host)
	}
	return strings.TrimPrefix(repo, "library/")
}

// MongoInitExited48 reports whether a MongoDB container's log lines show the
// first-start entrypoint race: the image's init script finished ("MongoDB init
// process complete") and the real mongod then failed to bind its listener or
// shut down with exit code 48.
func MongoInitExited48(lines []string) bool {
	sawInit := false
	for _, line := range lines {
		if strings.Contains(line, "MongoDB init process complete") {
			sawInit = true
			continue
		}
		if !sawInit {
			continue
		}
		if strings.Contains(line, "Address already in use") && strings.Contains(line, "Error setting up listener") {
			return true
		}
		if mongoLogExitCode(line) == MongoFirstStartExitCode {
			return true
		}
	}
	return false
}

// mongoLogExitCode reads attr.exitCode from a MongoDB structured JSON log line,
// or 0 when the line is not one or carries no exit code.
func mongoLogExitCode(line string) int {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" || trimmed[0] != '{' {
		return 0
	}
	var entry struct {
		Attr struct {
			ExitCode int `json:"exitCode"`
		} `json:"attr"`
	}
	if json.Unmarshal([]byte(trimmed), &entry) != nil {
		return 0
	}
	return entry.Attr.ExitCode
}

// mongoFirstStart tracks automatic recovery when an official MongoDB container's
// first start hits the entrypoint race and exits with code 48
// (docker-library/mongo#730).
type mongoFirstStart struct {
	eligible   bool
	retries    int
	reported   int
	absorbedAt time.Time
}

func newMongoFirstStart(c *docker.Container) mongoFirstStart {
	return mongoFirstStart{
		eligible: IsMongoServer(c.Config.Image, c.Config.Entrypoint, c.Config.Cmd),
	}
}

// checkAlreadyRestarted notes when Docker's restart policy already restarted a
// freshly created MongoDB container after a first-start exit 48 before
// waitHealthy's first inspect.
func (m *mongoFirstStart) checkAlreadyRestarted(ctx context.Context, d *Docker, t Target, c *docker.Container) {
	s := c.State
	if !m.eligible || s.Restarting || !s.Running || c.RestartCount <= 0 || c.RestartCount > MongoFirstStartRetries {
		return
	}
	if !c.Created.IsZero() && time.Since(c.Created) >= settled {
		return
	}
	if !d.mongoInitExited48(ctx, c) {
		return
	}
	m.retries = c.RestartCount
	m.absorbedAt = s.FinishedAt
	m.report(ctx, t.Service)
}

// recoverRestarting absorbs up to MongoFirstStartRetries restarts caused by
// MongoDB's first-start exit 48 when Docker's restart policy is restarting or
// has already restarted the container.
func (m *mongoFirstStart) recoverRestarting(ctx context.Context, d *Docker, t Target, c *docker.Container, restarts *int, passedAt time.Time) bool {
	if !m.eligible || !passedAt.IsZero() {
		return false
	}
	s := c.State
	if s.Restarting {
		if s.ExitCode != MongoFirstStartExitCode && (s.ExitCode != 0 || !d.mongoInitExited48(ctx, c)) {
			return false
		}
		if c.RestartCount > *restarts {
			delta := c.RestartCount - *restarts
			if m.retries+delta > MongoFirstStartRetries {
				return false
			}
			m.retries += delta
			*restarts = c.RestartCount
			m.absorbedAt = s.FinishedAt
			m.report(ctx, t.Service)
			return true
		}
		// Still in the same restart backoff we already counted.
		if m.retries > 0 && (s.FinishedAt.IsZero() && m.absorbedAt.IsZero() || !s.FinishedAt.IsZero() && s.FinishedAt.Equal(m.absorbedAt)) {
			return true
		}
		if m.retries >= MongoFirstStartRetries {
			return false
		}
		m.retries++
		m.absorbedAt = s.FinishedAt
		m.report(ctx, t.Service)
		return true
	}
	// Docker already finished restarting the container between two polls.
	delta := c.RestartCount - *restarts
	if delta <= 0 {
		return false
	}
	// Same exit already counted while s.Restarting was true, before RestartCount bumped.
	if delta == 1 && m.retries > 0 && !s.FinishedAt.IsZero() && s.FinishedAt.Equal(m.absorbedAt) {
		*restarts = c.RestartCount
		return true
	}
	if m.retries+delta > MongoFirstStartRetries {
		return false
	}
	// Once Docker starts the container again it clears State.ExitCode to 0, so
	// confirm from the container's log that the restart followed a first-start exit 48.
	if s.ExitCode != MongoFirstStartExitCode && !d.mongoInitExited48(ctx, c) {
		return false
	}
	m.retries += delta
	*restarts = c.RestartCount
	m.absorbedAt = s.FinishedAt
	m.report(ctx, t.Service)
	return true
}

// recoverExited starts a stopped MongoDB container again when its first start
// exited with code 48 (for example with restart: no).
func (m *mongoFirstStart) recoverExited(ctx context.Context, d *Docker, t Target, c *docker.Container, passedAt time.Time) (bool, error) {
	if !m.eligible || !passedAt.IsZero() || c.State.ExitCode != MongoFirstStartExitCode || m.retries >= MongoFirstStartRetries {
		return false, nil
	}
	m.retries++
	resource.Stage(ctx, resource.PhaseStarting, fmt.Sprintf("Starting %s again after MongoDB exited with code 48 on its first start", t.Service))
	if err := d.Client.StartContainer(ctx, c.ID); err != nil {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		return false, fmt.Errorf("docker can't start %s again after MongoDB exited with code 48 on its first start: %w", t.Name, hideIn(err, valuesInContainer(c)))
	}
	m.report(ctx, t.Service)
	return true, nil
}

func (m *mongoFirstStart) report(ctx context.Context, service string) {
	for m.reported < m.retries {
		m.reported++
		resource.Stage(ctx, resource.PhaseStarting, fmt.Sprintf("Starting %s again after MongoDB exited with code 48 on its first start", service))
		resource.Report(ctx, resource.Outcome{
			FirstStartRetry: &resource.FirstStartRetry{
				ExitCode: MongoFirstStartExitCode,
				Attempt:  m.reported,
				Reason:   "MongoDB exited with code 48 on its first start because its port was still busy after setup, so Dockwell started it again",
			},
		})
	}
}

// mongoInitExited48 reads the end of c's log to check whether MongoDB's
// entrypoint finished its first-start init and then exited with code 48.
func (d *Docker) mongoInitExited48(ctx context.Context, c *docker.Container) bool {
	reading, cancel := context.WithTimeout(ctx, logRefusalWait)
	defer cancel()
	r, err := d.Client.ContainerLogs(reading, c.ID, c.Config.Tty, docker.LogOptions{Tail: mongoExitLogLines})
	if err != nil {
		return false
	}
	defer r.Close()
	var lines []string
	for {
		line, err := r.Next()
		if err != nil {
			break
		}
		lines = append(lines, string(line.Text))
	}
	return MongoInitExited48(lines)
}
