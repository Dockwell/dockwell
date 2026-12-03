// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"net"
	"slices"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

type probeJobKey struct{ server, kind, address string }

const (
	pathRetryInterval = 1500 * time.Millisecond
	pathRetryChecks   = 3
)

type probeJob struct {
	peer    *agentv1.MeshPathProbePeer
	target  *agentv1.MeshPathProbeEndpoint
	key     probeJobKey
	due     time.Time
	last    time.Time
	retries int
	cancel  context.CancelFunc
}

type probeSchedule struct {
	jobs    map[probeJobKey]*probeJob
	ordered []*probeJob
}

func (s *probeSchedule) update(config *agentv1.MeshPathProbeConfig, now time.Time) {
	jobs := make(map[probeJobKey]*probeJob)
	s.ordered = s.ordered[:0]
	for _, peer := range config.GetPeers()[:min(len(config.GetPeers()), fleet.MaxServers-1)] {
		targets := peer.GetEndpoints()
		for _, target := range targets[:min(len(targets), fleet.MaxProbeCandidates)] {
			key := probeJobKey{peer.GetServerId(), target.GetKind(), target.GetAddress()}
			if jobs[key] != nil {
				continue
			}
			job := s.jobs[key]
			if job == nil || job.peer.GetGrantId() != peer.GetGrantId() {
				job = &probeJob{key: key, due: now.Add(time.Second)}
			}
			if peer.GetFastRetry() && !job.peer.GetFastRetry() {
				job.retries = pathRetryChecks
				job.due = now
				if next := job.last.Add(pathRetryInterval); next.After(now) {
					job.due = next
				}
			} else if !peer.GetFastRetry() && job.retries > 0 {
				job.retries = 0
				job.due = job.last.Add(pathRefresh)
			}
			job.peer, job.target = peer, target
			jobs[key] = job
			s.ordered = append(s.ordered, job)
		}
	}
	for key, job := range s.jobs {
		if jobs[key] != job && job.cancel != nil {
			job.cancel()
		}
	}
	s.jobs = jobs
}

func (s *probeSchedule) next(now time.Time) *probeJob {
	var first *probeJob
	for _, job := range s.ordered {
		if job.cancel != nil || job.due.After(now) {
			continue
		}
		if first == nil || job.retries > 0 && first.retries == 0 ||
			(job.retries > 0) == (first.retries > 0) && job.due.Before(first.due) {
			first = job
		}
	}
	if first != nil {
		first.last = now
		first.due = now.Add(pathRefresh)
		if first.retries > 0 {
			first.retries--
			if first.retries > 0 {
				first.due = now.Add(pathRetryInterval)
			}
		}
	}
	return first
}

type completedProbe struct {
	job  *probeJob
	rows [2]*agentv1.MeshPathProbeResult
}

// RunPathProbes keeps grants and per-direction schedules on the authenticated
// stream. Replacing a key keeps dispatch deadlines and jobs still in flight.
func (m *Manager) RunPathProbes(ctx context.Context, configs <-chan *agentv1.MeshPathProbeConfig) {
	var config *agentv1.MeshPathProbeConfig
	var sockets []*net.UDPConn
	var families []string
	var schedule probeSchedule
	var tail []string
	receipts := make(chan *agentv1.MeshPathReceipt, fleet.ProbeBatchSize*4)
	listener := &pathListener{receipt: func(receipt *agentv1.MeshPathReceipt) {
		select {
		case receipts <- receipt:
		default:
		}
	}}

	ticks := time.NewTicker(time.Second / pathRate)
	defer ticks.Stop()
	leases := time.NewTicker(20 * time.Second)
	defer leases.Stop()
	batches := time.NewTicker(time.Second)
	defer batches.Stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan completedProbe, pathRate)
	var pending []*agentv1.MeshPathProbeResult
	active := 0

	closeListener := func() {
		listener.install(nil)
		for _, socket := range sockets {
			_ = socket.Close()
		}
		if len(sockets) != 0 {
			sockets, families = nil, nil
			cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer stop()
			_ = m.deletePathRules(cleanup)
		}
	}
	defer closeListener()
	defer func() {
		m.mu.Lock()
		m.pathResults, m.pathReceipts = nil, nil
		m.mu.Unlock()
	}()
	serve := func() {
		if m.Fake {
			return
		}
		tail = tailscaleAddresses()
		if len(sockets) == 0 {
			for _, family := range [][2]string{{"udp4", "ipv4"}, {"udp6", "ipv6"}} {
				if socket, err := listenPath(ctx, family[0], fleet.ProbePort, listener); err == nil {
					sockets = append(sockets, socket)
					families = append(families, family[1])
				}
			}
		}
		if len(sockets) != 0 && m.runNft(ctx, pathRules(families, pathLease), false) == nil {
			listener.install(config)
		} else {
			listener.install(nil)
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case config = <-configs:
			now := time.Now()
			until := time.Unix(config.GetExpiresUnix(), 0).Sub(now)
			if len(config.GetPeers()) == 0 || until <= 0 || until > fleet.ProbeLifetime {
				config = nil
				schedule.update(nil, now)
				closeListener()
				continue
			}
			schedule.update(config, now)
			serve()
		case now := <-leases.C:
			if config != nil && now.Unix() < config.GetExpiresUnix() {
				serve()
			} else {
				config = nil
				schedule.update(nil, now)
				closeListener()
			}
		case now := <-ticks.C:
			if active == pathRate || now.Unix() >= config.GetExpiresUnix() {
				continue
			}
			if job := schedule.next(now); job != nil {
				work, stop := context.WithCancel(ctx)
				job.cancel = stop
				active++
				peer, target, local := job.peer, job.target, tail
				go func() { done <- completedProbe{job, testPathPair(work, peer, target, local, m.Fake)} }()
			}
		case result := <-done:
			active--
			result.job.cancel()
			result.job.cancel = nil
			if schedule.jobs[result.job.key] == result.job {
				for _, row := range result.rows {
					if row != nil {
						pending = append(pending, row)
					}
				}
			}
		case <-batches.C:
			n := len(receipts)
			if len(pending) != 0 || n != 0 {
				m.mu.Lock()
				for range n {
					m.pathReceipts = append(m.pathReceipts, <-receipts)
				}
				if limit := fleet.ProbeBatchSize * 4; len(m.pathReceipts) > limit {
					m.pathReceipts = slices.Clone(m.pathReceipts[len(m.pathReceipts)-limit:])
				}
				m.pathResults = append(m.pathResults, pending...)
				if len(m.pathResults) > (fleet.MaxServers-1)*fleet.MaxProbeCandidates {
					m.pathResults = m.pathResults[len(m.pathResults)-(fleet.MaxServers-1)*fleet.MaxProbeCandidates:]
				}
				m.signalChange()
				m.mu.Unlock()
				pending = pending[:0]
			}
		}
	}
}
