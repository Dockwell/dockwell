// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

type streamManager interface {
	Apply(context.Context, *agentv1.MeshDesired) error
	Report(context.Context) *agentv1.MeshReport
}

// RunStream applies policies and reports health for one authenticated stream.
func RunStream(ctx context.Context, manager streamManager, log *slog.Logger, desired <-chan *agentv1.MeshDesired, send func(*agentv1.MeshReport) error) error {
	sample := time.NewTicker(15 * time.Second)
	defer sample.Stop()
	pathSample := time.NewTicker(fleet.PathEchoInterval)
	defer pathSample.Stop()
	var changed <-chan struct{}
	if source, ok := manager.(interface{ Changed() <-chan struct{} }); ok {
		changed = source.Changed()
	}
	var last *agentv1.MeshReport
	var policy *agentv1.MeshDesired
	var lastProbes *agentv1.MeshPathProbeConfig
	var probes chan *agentv1.MeshPathProbeConfig
	prober, canProbe := manager.(interface {
		RunPathProbes(context.Context, <-chan *agentv1.MeshPathProbeConfig)
	})
	probeCtx, stopProbes := context.WithCancel(ctx)
	var probesDone chan struct{}
	defer func() {
		stopProbes()
		if probesDone != nil {
			<-probesDone
		}
	}()
	var sent time.Time
	report := func(read func(context.Context) *agentv1.MeshReport, force bool) error {
		now := read(ctx)
		if now == nil || !force && time.Since(sent) < time.Minute && sameMeshState(last, now) {
			return nil
		}
		last, sent = now, time.Now()
		err := send(now)
		if errors.Is(err, io.EOF) {
			return nil // the receiver reports why the stream ended
		}
		return err
	}
	if err := report(manager.Report, true); err != nil {
		return err
	}
	for {
		force := false
		read := manager.Report
		select {
		case <-ctx.Done():
			return nil
		case next := <-desired:
			if ctx.Err() != nil {
				return nil
			}
			config := next.GetPathProbes()
			if config != nil {
				next = proto.CloneOf(next)
				next.PathProbes = nil
			}
			probesChanged := !proto.Equal(lastProbes, config)
			if canProbe && probesChanged {
				if probes == nil {
					probes = make(chan *agentv1.MeshPathProbeConfig, 1)
					probesDone = make(chan struct{})
					go func() {
						defer close(probesDone)
						prober.RunPathProbes(probeCtx, probes)
					}()
				}
				select {
				case <-probes:
				default:
				}
				probes <- config
			}
			lastProbes = config
			if probesChanged && proto.Equal(policy, next) {
				continue
			}
			policy = next
			if err := manager.Apply(ctx, policy); err != nil {
				log.WarnContext(ctx, "can't configure the private network", "error", err)
			}
			lease := policy.GetPathLease()
			if progress, ok := manager.(interface {
				reportPreparedPath(context.Context) *agentv1.MeshReport
			}); ok && lease.GetId() != "" && !lease.GetShadow() && !lease.GetTrialStart() {
				read = progress.reportPreparedPath
			}
			force = true
		case <-changed:
		case <-pathSample.C:
			if !slices.ContainsFunc(policy.GetPeers(), func(peer *agentv1.MeshPeer) bool {
				return peer.GetEndpoint() != "" && peer.GetRouteMtu() != 0
			}) {
				continue
			}
			force = true // Consecutive liveness misses can have identical reports.
		case <-sample.C:
			// The controller needs consecutive samples during the rollback window,
			// even when each sample reports the same failure.
			lease := policy.GetPathLease()
			force = lease.GetId() == "" && lease.GetExpiresUnix() > time.Now().Unix()
		}
		if err := report(read, force); err != nil {
			return err
		}
	}
}

func sameMeshState(a, b *agentv1.MeshReport) bool {
	if a == nil || b == nil {
		return false
	}
	strip := func(r *agentv1.MeshReport) *agentv1.MeshReport {
		r = proto.CloneOf(r)
		for _, p := range r.Peers {
			p.LastHandshakeUnix, p.ReceivedBytes, p.SentBytes = 0, 0, 0
		}
		return r
	}
	return proto.Equal(strip(a), strip(b))
}
