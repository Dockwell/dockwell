// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	repairInterval = 5 * time.Second
	// probeInterval is how often private DNS is probed, on a repair tick.
	probeInterval  = 15 * time.Second
	maxRepairDelay = 2 * time.Minute
)

// loadFirewall loads the mesh and bridge DNS rules in one nft transaction. Until it commits,
// the rules in force are the old ones, and what they let the proxy reach stays
// ready: a load never reads as the paths closing (N17). Once it's loaded, the
// proxy is told to look at its fleet lists again.
func (m *Manager) loadFirewall(ctx context.Context, script, dns string, sockets ingressSockets) error {
	if err := m.runNft(ctx, script+dns, false); err != nil {
		return err
	}
	m.loaded.Store(&sockets)
	if m.IngressLoaded != nil {
		m.IngressLoaded()
	}
	m.lastFirewall = script
	m.buildDirty = false
	// A failed read doesn't undo the load. Repair will check the rules again.
	m.firewallHash, _ = m.firewallState(ctx)
	return nil
}

func (m *Manager) firewallState(ctx context.Context) ([32]byte, error) {
	if m.Tools == nil {
		return [32]byte{}, errors.New("no nftables runner is available")
	}
	res, err := m.Tools.Run(ctx, nftables.Tool, 5*time.Second, nil, "-nn", "list", "table", "inet", "dockwell_mesh")
	if err != nil {
		return [32]byte{}, err
	}
	if res.Code != 0 {
		return [32]byte{}, hosttool.Fail("nft", res)
	}
	return sha256.Sum256(res.Out), nil
}

func (m *Manager) stop(ctx context.Context, previousBlock string) error {
	if err := errors.Join(removeLink(), configureVerification(nil)); err != nil {
		return err
	}
	m.lastFirewall, m.firewallHash = "", [32]byte{}
	m.loaded.Store(nil)
	err := m.runNft(ctx, "table "+table+" {}\ndelete table "+table+"\n", false)
	for _, rule := range append(previousDockerRules(previousBlock), dockerForwardRule(), interfaceForwardRule(fleet.TransitInterface)) {
		err = errors.Join(err, m.setRule(ctx, iptables, rule, false))
	}
	for _, rule := range append(meshGuardRules(), interfaceGuardRules(fleet.TransitInterface)...) {
		err = errors.Join(err, m.setRule(ctx, iptablesLegacy, rule, false))
	}
	return err
}

// Maintain checks the checkpointed mesh even while the control plane is away.
func (m *Manager) Maintain(ctx context.Context) {
	if m.Fake {
		return
	}
	tick := time.NewTicker(repairInterval)
	defer tick.Stop()
	defer func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		_ = m.dns.listeners(ctx, nil)
	}()
	// Private DNS is probed every 15 s from the repair timer, so a server with
	// no mesh wakes no more often than repair needs (#996). The time, not a
	// count of ticks, keeps that pace when a repair outlasts its tick.
	probed := time.Now()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-tick.C:
			m.repair(ctx)
			if now.Sub(probed) >= probeInterval-repairInterval/2 {
				probed = now
				m.probeDNS()
				m.probeDNSBridges(ctx)
			}
		}
	}
}

func (m *Manager) repair(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if settled := settledPolicy(m.desired, time.Now()); settled != m.desired {
		if m.running && settled.GetListenPort() != 0 {
			// An expired checkpoint is safe to read again because Restore
			// also settles it. Disk pressure must not extend the live lease.
			pending := m.desired
			m.desired = settled
			if err := m.start(ctx); err != nil {
				m.desired = pending
				m.startFailed(time.Now(), err)
			} else {
				m.applied = fleet.PolicyDigest(settled)
				if body, err := proto.Marshal(settled); err == nil {
					_ = writeFile(m.file("desired.pb"), body)
				}
			}
		} else {
			_ = m.apply(ctx, settled, false)
		}
		m.signalChange()
		return
	}
	m.maintainDNS(ctx)
	if m.desired.GetListenPort() == 0 || time.Now().Before(m.retryAt) {
		return
	}
	if m.transportRetry {
		if err := m.start(ctx); err != nil {
			m.startFailed(time.Now(), err)
		} else {
			m.transportRetry = false
			m.resetRetry()
		}
		return
	}
	if m.running {
		_, linkErr := ownedLink()
		if m.desired.GetTransit() != nil {
			_, transitErr := ownedMeshLink(fleet.TransitInterface, fleet.TransitAlias)
			linkErr = errors.Join(linkErr, transitErr)
		}
		if sum, err := m.firewallState(ctx); err == nil && linkErr == nil && sum == m.firewallHash && m.guardPresent(ctx) {
			if err := m.setRule(ctx, iptables, dockerForwardRule(), true); err == nil {
				if m.desired.GetTransit() == nil || m.setRule(ctx, iptables, interfaceForwardRule(fleet.TransitInterface), true) == nil {
					// A proxy made again is in another cgroup, or one with another ID,
					// which the rules name.
					if len(m.desired.GetIngress()) > 0 || len(m.buildPaths) > 0 || m.buildDirty {
						if m.updateFirewall(ctx) == nil {
							m.buildDirty = false
						}
					}
					return
				}
			}
		}
		m.running, m.applied = false, nil
		m.dns.install(nil)
	}
	// Take the interface down before rebuilding either layer of policy.
	m.lastFirewall = ""
	m.loaded.Store(nil)
	if err := removeLink(); err != nil {
		m.startFailed(time.Now(), fmt.Errorf("can't pause the mesh for repair: %w", err))
		return
	}
	if err := m.start(ctx); err != nil {
		_ = removeLink()
		m.startFailed(time.Now(), err)
		return
	}
	m.resetRetry()
	m.running, m.applied, m.probeProblem = true, fleet.PolicyDigest(m.desired), ""
	_ = m.refreshDNS(ctx)
	m.dns.install(m.desired.GetDnsRecords())
	m.signalChange()
}

func (m *Manager) startFailed(now time.Time, err error) {
	m.retryDelay = min(maxRepairDelay, max(repairInterval, m.retryDelay*2))
	m.retryAt = now.Add(m.retryDelay)
	// Keep the reason when a command prints several lines. Reports have a
	// bounded diagnostic field, so truncate without breaking UTF-8.
	problem := strings.Join(strings.Fields(err.Error()), " ")
	m.probeProblem = strings.ToValidUTF8(problem[:min(len(problem), 240)], "")
	m.signalChange()
}

func (m *Manager) resetRetry() {
	m.retryDelay, m.retryAt = 0, time.Time{}
}
