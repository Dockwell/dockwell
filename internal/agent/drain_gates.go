// SPDX-License-Identifier: AGPL-3.0-only

package agent

import (
	"context"
	"os"
	"slices"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/drain"
)

// The gates every path of a server's own sources goes through (ADR 0141
// slice 4a), each failing closed where it can't tell:
//   - approvalOf (B): a source is read on a server only with its own approval
//     there; none is no grant. It's the one place approvals are read.
//   - startOf (C): a source's first position, written with the grant in one
//     checkpoint, is only where reading starts: every record read of a
//     file, as of the journal, is compared with the grant's time, at every
//     read (collectFile).

// approvalOf is the revision that began source's run on server under drain
// spec, or 0: the source not sent, the server not named, or no approval there.
func approvalOf(spec *r.DrainSpec, server, source string) int64 {
	if server == "" || !slices.Contains(spec.GetSources(), source) {
		return 0
	}
	for _, s := range spec.GetServers() {
		if s.GetServer() == server {
			return max(s.GetSourceApprovals()[drain.ApprovalKey(source)], 0)
		}
	}
	return 0
}

// granted reports a source read on server under drain spec: its server named,
// with an approval for that source. One with no approval isn't granted, and
// nothing is read for it.
func granted(spec *r.DrainSpec, server, source string) bool {
	return approvalOf(spec, server, source) > 0
}

// serverSources are the drain's sources read from this server itself and
// granted here.
func (d *drainManager) serverSources(spec *r.DrainSpec) []drainSource {
	var out []drainSource
	for _, src := range drain.ServerSources(spec.GetSources()) {
		// Unmanaged containers each get a position by Docker ID, after listing.
		if src == drain.SourceUnmanagedLogs || !granted(spec, d.server, src) {
			continue
		}
		key := drain.ServerKey(src)
		out = append(out, drainSource{drainBinding: drainBinding{Container: key, Server: d.server, Service: key}, kind: src})
	}
	return out
}

// fileEnd is where a file source's file ended before its grant's time was
// taken: the most a first position may skip.
type fileEnd struct {
	spot fileSpot
	size int64
}

// fileEnds notes where each file source granted here ends now, before the
// grant's time is taken and before the access log is turned on, so a first
// position at one skips only what's before the grant.
func (x *exportRun) fileEnds() map[string]fileEnd {
	out := map[string]fileEnd{}
	own := x.d.serverSources(x.g.Spec)
	for i := range own {
		src := &own[i]
		path := ""
		switch {
		case src.kind == drain.SourceSystemLog && !x.d.system.HasJournal():
			path = x.d.system.MessagesFile()
		case src.kind == drain.SourceAccessLogs && x.d.access != nil:
			path = x.d.access.AccessLogFile()
		}
		if path == "" {
			continue
		}
		if f, err := os.Open(path); err == nil {
			if spot, size, err := spotOf(f, -1); err == nil {
				out[src.kind] = fileEnd{spot: spot, size: size}
			}
			_ = f.Close()
		}
	}
	return out
}

// startOf is gate C: a source's first position, a function of its grant's
// time alone, so preparing it again after any stop gives the same answer. It's
// only where reading starts: every record is compared with the grant's time as
// it's read. The journal's is the grant's time. A file's is where it ended
// before the grant's time was taken, in the run that took it; any other file,
// one not there then or unreadable, or a grant an earlier run wrote, is read
// from its start, its rotations first.
func (x *exportRun) startOf(src drainSource) logs.Position {
	grant := x.p.Since[src.Service]
	pos := logs.Position{Identity: drain.Identity{Time: grant}}
	switch src.kind {
	case drain.SourceSystemLog, drain.SourceAccessLogs:
		if src.kind == drain.SourceSystemLog && x.d.system.HasJournal() {
			return pos
		}
		pos.File = sinceGrant
		if end, ok := x.ends[src.kind]; ok && grant >= x.opened {
			pos.File, pos.Offset = end.spot.String(), end.size
		}
	}
	return pos
}

// prepare gives each server source granted here that has no position its
// startOf, in the checkpoint its grant is written in: the caller saves the two
// in one write, and only then turns on what they read (turnOn), so a stop in
// between loses nothing written once it's on.
func (x *exportRun) prepare() {
	own := x.d.serverSources(x.g.Spec)
	for i := range own {
		src := own[i]
		if x.p.Sources[src.Container] != nil || x.p.Since[src.Service] == 0 {
			continue
		}
		x.cursor(src)
	}
}

// turnOn turns on what the server sources granted here need written, as the
// access log, once their first positions are saved.
func (x *exportRun) turnOn(ctx context.Context) {
	if x.d.access != nil && granted(x.g.Spec, x.d.server, drain.SourceAccessLogs) {
		_, _ = x.d.accessLog(ctx)
	}
}
