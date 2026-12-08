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

type streamSampler interface {
	sampleReport(context.Context, sampleEcho) *agentv1.MeshReport
	attachPathReports(*agentv1.MeshReport)
}

// sampleEcho says whether a health sample sends inner echoes, and whether
// the other end may be sampling at the same moment.
type sampleEcho uint8

const (
	// noEcho reads WireGuard without echoes, as a fallback's report does.
	noEcho sampleEcho = iota
	// echoOwn echoes on this agent's own clock: the stream's start and its
	// 4 s and 15 s ticks.
	echoOwn
	// echoInStep echoes after a policy push or any change signal. A policy
	// push reaches both ends at once, and so does a probe's change signal: a
	// result here and its receipt there. Local change signals, such as a
	// Docker network created or removed, the DNS probe's verdict, a repair
	// or a shadow proof's progress, hold the same way. Its first echoes to a
	// peer without a session may be held (#1086).
	echoInStep
)

// RunStream applies policies and reports health for one authenticated stream.
func RunStream(ctx context.Context, manager streamManager, log *slog.Logger, desired <-chan *agentv1.MeshDesired, send func(*agentv1.MeshReport) error) error {
	return runStream(ctx, manager, log, desired, send, 15*time.Second, fleet.PathEchoInterval)
}

// runStream is RunStream with its two sample intervals, which a test
// shortens: every, and pathEvery for sized peers with an endpoint.
func runStream(ctx context.Context, manager streamManager, log *slog.Logger, desired <-chan *agentv1.MeshDesired, send func(*agentv1.MeshReport) error,
	every, pathEvery time.Duration,
) error {
	sample := time.NewTicker(every)
	defer sample.Stop()
	pathSample := time.NewTicker(pathEvery)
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
	sampler, canSample := manager.(streamSampler)
	readSample := func(work context.Context, _ sampleEcho) *agentv1.MeshReport { return manager.Report(work) }
	if canSample {
		readSample = sampler.sampleReport
	}
	var sent time.Time
	report := func(now *agentv1.MeshReport, force bool) error {
		if canSample {
			sampler.attachPathReports(now)
		}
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
	var sampled <-chan *agentv1.MeshReport
	var cancelSample context.CancelFunc
	var forceSample bool
	startSample := func(force bool, echo sampleEcho) {
		work, cancel := context.WithCancel(ctx)
		result := make(chan *agentv1.MeshReport, 1)
		sampled, cancelSample, forceSample = result, cancel, force
		go func() {
			defer cancel()
			result <- readSample(work, echo)
		}()
	}
	stopSample := func() {
		if sampled != nil {
			cancelSample()
			<-sampled
			sampled = nil
		}
	}
	finishSample := func(next *agentv1.MeshReport) error {
		sampled = nil
		return report(next, forceSample)
	}
	defer stopSample()
	startSample(true, echoOwn)
	for {
		var updates <-chan struct{}
		var ticks, pathTicks <-chan time.Time
		if sampled == nil {
			updates, ticks, pathTicks = changed, sample.C, pathSample.C
		}
		select {
		case <-ctx.Done():
			return nil
		case next := <-sampled:
			if err := finishSample(next); err != nil {
				return err
			}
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
			lease := next.GetPathLease()
			fallback := lease.GetId() != "" && !lease.GetShadow()
			if sampled != nil {
				// Routine policies wait so churn cannot starve liveness sampling.
				// Even a fallback publishes a sample that has already finished.
				if !fallback {
					if err := finishSample(<-sampled); err != nil {
						return err
					}
				} else {
					select {
					case ready := <-sampled:
						if err := finishSample(ready); err != nil {
							return err
						}
					default:
						started := time.Now()
						stopSample()
						log.DebugContext(ctx, "interrupted mesh health sampling for fallback", "lease", lease.GetId(), "activation", lease.GetTrialStart(), "wait", time.Since(started))
					}
				}
			}
			policy = next
			if err := manager.Apply(ctx, policy); err != nil {
				log.WarnContext(ctx, "can't configure the private network", "error", err)
			}
			if fallback && canSample {
				// Send the prepared digest or the verdict after restoration
				// without starting another echo on the failed path.
				if err := report(sampler.sampleReport(ctx, noEcho), true); err != nil {
					return err
				}
			} else {
				startSample(true, echoInStep)
			}
		case <-updates:
			startSample(false, echoInStep)
		case <-pathTicks:
			if !slices.ContainsFunc(policy.GetPeers(), func(peer *agentv1.MeshPeer) bool {
				return peer.GetEndpoint() != "" && peer.GetRouteMtu() != 0
			}) {
				continue
			}
			startSample(true, echoOwn) // Consecutive liveness misses can have identical reports.
		case <-ticks:
			// The controller needs consecutive samples during the rollback window,
			// even when each sample reports the same failure.
			lease := policy.GetPathLease()
			startSample(lease.GetId() == "" && lease.GetExpiresUnix() > time.Now().Unix(), echoOwn)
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
