// SPDX-License-Identifier: AGPL-3.0-only

package resource

import (
	"context"
	"errors"
	"strings"
	"time"

	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"

	"google.golang.org/protobuf/proto"
)

// ErrAlreadySo is what a driver's Apply returns when it found nothing to do,
// which only it could find out, as a pull that finds nothing newer does. It
// changed nothing, and what runs is still verified, as a step that reads done
// says it runs, and is healthy.
var ErrAlreadySo = errors.New("already as asked")

// Outcome is what a step found out on its server, for the record.
type Outcome struct {
	PreviewSeedResult   string
	DockerReceipts      []*v1.DockerReceipt
	DockerImageReceipts []*v1.DockerImageReceipt
	// Digest is the image the step leaves running, as its registry knows it.
	// Empty for one no registry knows.
	Digest string
	// LocalImageID identifies the exact image on this Engine, including builds
	// and imported images that have no registry digest.
	LocalImageID string
	// Previous is the digest of the image it replaces, where a pull found a newer
	// one.
	Previous string
	// Replacing says a pull found a newer image, and the step is about to replace
	// what runs with it.
	Replacing bool
	// Note says, for people, what the step did where its usual words wouldn't be
	// true, as when it did nothing.
	Note string
	// Untouched says the step failed before it changed anything on the server,
	// as a pull that can't reach its registry does, so what ran there still runs.
	Untouched bool
	// Did is what the step did in the end, where that isn't what its plan says.
	Did *Action
	// Backup is the backup the step took.
	Backup *BackupTaken
	// Waits is what the step waits for, once a change to the firewall has loaded
	// and waits for its confirmation (ADR 0052).
	Waits *AccessWait
	// FirstStartRetry is set when a step started a container again after a
	// transient first-start exit (such as MongoDB's entrypoint exiting with
	// code 48), so the control plane records it in the app's history.
	FirstStartRetry *FirstStartRetry
}

// FirstStartRetry describes one automatic restart after a newly created
// container's first start exited with a verified transient startup failure.
type FirstStartRetry struct {
	ExitCode int `json:"exit_code"`
	Attempt  int `json:"attempt"`
}

// AccessVerdict is what came of a change to who reaches a server that waited for
// its confirmation.
type AccessVerdict int

// SSHKeepError explains an agent's refusal to keep an SSH trial.
type SSHKeepError struct{ Message string }

func (e *SSHKeepError) Error() string { return e.Message }

// Verdicts.
const (
	// AccessKept is a change confirmed in time, which the server keeps.
	AccessKept AccessVerdict = iota + 1
	// AccessRolledBack is a change whose time ran out, or whose agent restarted,
	// first: the server put back what it had.
	AccessRolledBack
	// AccessNotWaiting is a change the server knows nothing waiting of.
	AccessNotWaiting
	// AccessNotKept is a change that still waits: the server couldn't keep it
	// just now, as it couldn't write what its revert would load once kept, and
	// a kept change must never have a stale revert behind it. Its timer goes
	// on, and a confirmation may be tried again.
	AccessNotKept
	// AccessNotProved means a fresh SSH connection has yet to prove access.
	AccessNotProved
)

// AccessWait is a change to who reaches a server that waits for the person who
// applied it to confirm they still can, before the server puts back what it had.
type AccessWait struct {
	// Deadline is when the server puts back what it had, unless confirmed first,
	// by the clock of whoever says it.
	Deadline time.Time `json:"deadline"`
	// Left is how long there was until the deadline as it was said, so the
	// control plane reads the deadline by its own clock, whatever the agent's.
	Left time.Duration `json:"left,omitempty"`
	// SSHPorts are the ports SSH listens on now, for the test the person runs:
	// a new SSH session, from where they are, with their key.
	SSHPorts   []uint32 `json:"ssh_ports,omitempty"`
	SSHAccount string   `json:"ssh_account,omitempty"`
}

// Did is what Outcome.Did holds.
func Did(a Action) *Action { return &a }

type outcomeKey struct{}

// WithOutcome returns a context whose step reports what it finds out to fn, in
// order, before the step ends.
func WithOutcome(ctx context.Context, fn func(Outcome)) context.Context {
	return context.WithValue(ctx, outcomeKey{}, fn)
}

// OutcomeFunc returns what ctx reports outcomes to, or nil.
func OutcomeFunc(ctx context.Context) func(Outcome) {
	fn, _ := ctx.Value(outcomeKey{}).(func(Outcome))
	return fn
}

// Report tells whoever applies the step what it found out.
func Report(ctx context.Context, o Outcome) {
	if fn := OutcomeFunc(ctx); fn != nil {
		fn(o)
	}
}

// UserNamer is a Type whose spec says which user it runs as, who writes to the
// server paths it mounts.
type UserNamer interface {
	// UserOf is the user a spec runs as, as it is written. Empty is its image's.
	UserOf(spec proto.Message) string
}

// ImageNamer is a Type whose spec names an image, so a rollback can say which
// image it means by digest.
type ImageNamer interface {
	// ImageOf is the image a spec runs, as it is written.
	ImageOf(spec proto.Message) string
	// SetImage changes the image a spec runs.
	SetImage(spec proto.Message, image string)
	WhatRunner
}

// WhatRunner is a kind that runs code with what its spec reaches, as a service or a
// scheduled task does, so a change to the code it runs counts as gaining that
// access again (ADR 0032).
type WhatRunner interface {
	// WhatRuns is a copy of a spec to compare what runs in it: all of it but what
	// runs nothing, such as limits or a schedule, so what's added to a spec later
	// counts until someone says it doesn't.
	WhatRuns(spec proto.Message) proto.Message
}

// BareImage is an image without the digest it may be pinned to.
func BareImage(image string) string {
	bare, _, _ := strings.Cut(image, "@")
	return bare
}

// PinnedImage is an image pinned to a digest, keeping its tag to say what it was.
func PinnedImage(image, digest string) string {
	return BareImage(image) + "@" + digest
}

// DockerProtection names the references kept by desired state, backups and retained deployments.
type DockerProtection struct {
	Images, Networks, Volumes, BackupVolumes, RollbackVolumes []string
}

type dockerProtectionKey struct{}

// WithDockerProtection supplies current dependencies to a Docker cleanup call.
func WithDockerProtection(ctx context.Context, held DockerProtection) context.Context {
	return context.WithValue(ctx, dockerProtectionKey{}, held)
}

// DockerProtectionOf reads the protection snapshot for a Docker cleanup call.
func DockerProtectionOf(ctx context.Context) (DockerProtection, bool) {
	held, ok := ctx.Value(dockerProtectionKey{}).(DockerProtection)
	return held, ok
}
