// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"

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
func (m *Manager) loadFirewall(ctx context.Context, policy *agentv1.MeshDesired, script, dns string, sockets ingressSockets) error {
	if policy != nil && policy.GetTransit() == nil {
		if err := pauseTransit(); err != nil {
			return err
		}
	}
	if err := m.runNft(ctx, script+dns+trialElements(m.pendingTrialDrops(policy), true, time.Until(m.trialDropUntil))+shadowAdmission(policy), false); err != nil {
		return err
	}
	m.loaded.Store(&sockets)
	if m.IngressLoaded != nil {
		m.IngressLoaded()
	}
	m.lastFirewall = script
	m.buildDirty = false
	// The readers' sets this load holds: the resolver answers them now.
	m.publishPortNames()
	// A failed read doesn't undo the load. Repair will check the rules again.
	m.firewallHash, _ = m.firewallState(ctx)
	return nil
}

func (m *Manager) pendingTrialDrops(policy *agentv1.MeshDesired) []trialSource {
	if !time.Now().Before(m.trialDropUntil) {
		m.trialDrops = nil
		return nil
	}
	var drops []trialSource
	for _, source := range m.trialDrops {
		if policy.GetListenPort() != 0 && (source.port != fleet.TransitPort || policy.GetTransit() != nil) &&
			!trialAllowed(policy.GetPathLease().GetSettled(), source) && !trialAllowed(policy, source) {
			drops = append(drops, source)
		}
	}
	return drops
}

func (m *Manager) forgetTransitDrops() {
	m.trialDrops = slices.DeleteFunc(m.trialDrops, func(source trialSource) bool { return source.port == fleet.TransitPort })
}

func (m *Manager) firewallState(ctx context.Context) ([32]byte, error) {
	if m.Tools == nil {
		return [32]byte{}, errors.New("no nftables runner is available")
	}
	res, err := m.Tools.Run(ctx, nftables.Tool, 5*time.Second, nil, "-nn", "-t", "list", "table", "inet", "dockwell_mesh")
	if err != nil {
		return [32]byte{}, err
	}
	if res.Code != 0 {
		return [32]byte{}, hosttool.Fail("nft", res)
	}
	bind, err := m.portBindState(ctx)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(append(res.Out, bind...)), nil
}

func (m *Manager) stop(ctx context.Context, previousBlock string) error {
	m.stopRetry = &previousBlock
	if err := m.restoreGuardAliases(); err != nil {
		m.startFailed(time.Now(), err)
		return err
	}
	linkErr := removeMeshLink(fleet.Interface, fleet.InterfaceAlias)
	err := linkErr
	m.trialDrops = nil
	m.lastFirewall, m.firewallHash = "", [32]byte{}
	m.portPaths, m.portBind, m.portSets = nil, portBinding{}, nil
	m.dns.ports.Store(nil)
	m.loaded.Store(nil)
	if transitErr := pauseTransit(); transitErr != nil {
		err = errors.Join(err, transitErr)
	} else if firewallErr := m.runNft(ctx, "table "+table+" {}\ndelete table "+table+"\n"+bindingTable(portBinding{}), false); firewallErr != nil {
		err = errors.Join(err, firewallErr)
	} else {
		transitErr := m.releaseTransit(ctx)
		err = errors.Join(err, transitErr)
		if linkErr == nil && transitErr == nil {
			err = errors.Join(err, m.removeGuard(ctx))
		}
	}
	for _, rule := range append(previousDockerRules(previousBlock), dockerForwardRule()) {
		err = errors.Join(err, m.setRule(ctx, iptables, rule, false))
	}
	if err == nil {
		m.guard, m.bpfGuard = guardNone, nil
		m.stopRetry = nil
		m.resetRetry()
	} else {
		m.startFailed(time.Now(), err)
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
	// A network move the agent journaled and didn't see through, as when it
	// restarted mid-move, is finished or put back as it starts, then retried
	// while it stays unfinished (#1060's review, H1).
	var resumed time.Time
	m.resumeMoveIfDue(ctx, &resumed)
	// Port paths follow Docker's events, read their bridges whole every 30 s and
	// check each link every 60 s, as soon as their policy changes too (ADR 0134).
	m.mu.Lock()
	if m.portKick == nil {
		m.portKick = make(chan struct{}, 1)
	}
	kick := m.portKick
	m.mu.Unlock()
	ask := m.askPorts
	m.dns.portRead.Store(&ask)
	go m.watchPorts(ctx)
	// They run on a goroutine of their own, one at a time, so a slow read or a
	// database that doesn't answer never holds repair, DNS upkeep or lease expiry
	// (the review's M3). A kick while one runs runs again once it ends.
	var portsRead, portsChecked time.Time
	var portsBusy, portsAgain atomic.Bool
	var portsRun func(read, check bool)
	portsRun = func(read, check bool) {
		defer func() {
			portsBusy.Store(false)
			if portsAgain.Swap(false) && ctx.Err() == nil {
				if portsBusy.CompareAndSwap(false, true) {
					go portsRun(true, true)
				} else {
					portsAgain.Store(true) // the run that took the slot takes it on
				}
			}
		}()
		if read {
			m.readPorts(ctx, "")
		}
		if check {
			m.checkPorts(ctx)
		}
	}
	ports := func(now time.Time, kicked bool) {
		read := kicked || now.Sub(portsRead) >= portReadEvery
		check := kicked || now.Sub(portsChecked) >= portCheckEvery
		if !read && !check {
			return
		}
		if !portsBusy.CompareAndSwap(false, true) {
			if kicked {
				portsAgain.Store(true)
			}
			return
		}
		if read {
			portsRead = now
		}
		if check {
			portsChecked = now
		}
		go portsRun(read, check)
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-kick:
			if m.upkeep == nil {
				ports(time.Now(), true)
			}
		case now := <-tick.C:
			m.resumeMoveIfDue(ctx, &resumed)
			if m.upkeep != nil {
				m.upkeep(ctx)
				continue
			}
			m.repair(ctx)
			ports(now, false)
			if now.Sub(probed) >= probeInterval-repairInterval/2 {
				probed = now
				m.probeDNS(ctx)
				if ctx.Err() == nil {
					m.probeDNSBridges(ctx)
				}
			}
		}
	}
}

// resumeMoveIfDue finishes a journaled network move, at most every moveRetry, on a
// goroutine of its own, and never waits: while a move or a resume holds the lock,
// it finishes the move itself, and repair, DNS upkeep and lease expiry go on
// meanwhile (#1060's re-check, N1).
func (m *Manager) resumeMoveIfDue(ctx context.Context, last *time.Time) {
	if time.Since(*last) < moveRetry {
		return
	}
	if _, err := os.Stat(m.file(moveJournalFile)); err != nil {
		return
	}
	if !m.defaultMu.TryLock() {
		return
	}
	*last = time.Now()
	go func() {
		defer m.defaultMu.Unlock()
		if err := m.resumeLocked(ctx); err != nil && m.Log != nil {
			m.Log.WarnContext(ctx, "can't finish moving a network out of the fleet range yet; the agent tries again", "error", err)
		}
	}()
}

func (m *Manager) repair(ctx context.Context) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if settled := settledPolicy(m.desired, time.Now()); settled != m.desired {
		settled = m.selfRestore(m.desired.GetPathLease(), settled)
		if err := m.expirePathLease(ctx, settled); err != nil {
			m.startFailed(time.Now(), err)
		}
		m.signalChange()
		return
	}
	m.maintainDNS(ctx)
	if time.Now().Before(m.retryAt) {
		return
	}
	if m.desired.GetListenPort() == 0 {
		if m.stopRetry != nil {
			_ = m.stop(ctx, *m.stopRetry)
		}
		return
	}
	if m.transportRetry != nil {
		if err := m.startFrom(ctx, m.transportRetry); err != nil {
			m.startFailed(time.Now(), err)
		} else {
			m.transportRetry = nil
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
					if err := repinOverlap(m.desired); err != nil && m.Log != nil {
						m.Log.WarnContext(ctx, "can't restore the selected mesh endpoint", "error", err)
					}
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
	if err := m.restoreGuardAliases(); err != nil {
		// The mesh stays paused while its guard can't be trusted (#978's re-check, N6).
		_ = pauseMesh()
		m.repairFailed(ctx, err)
		return
	}
	if err := pauseMesh(); err != nil {
		m.startFailed(time.Now(), fmt.Errorf("can't pause the mesh for repair: %w", err))
		return
	}
	if err := m.start(ctx); err != nil {
		_ = pauseMesh()
		m.repairFailed(ctx, err)
		return
	}
	m.resetRetry()
	m.stopRetry = nil
	m.running, m.applied, m.probeProblem = true, fleet.PolicyDigest(m.desired), ""
	_ = m.refreshDNS(ctx)
	m.dns.install(m.desired.GetDnsRecords())
	m.signalChange()
}

// Lease cleanup uses the installed rules, routes and WireGuard key. An
// unavailable Docker daemon or broken production installer cannot extend it.
func (m *Manager) expirePathLease(ctx context.Context, settled *agentv1.MeshDesired) error {
	if m.running && settled.GetListenPort() != 0 && !m.Fake {
		var sockets ingressSockets
		if loaded := m.loaded.Load(); loaded != nil {
			sockets = *loaded
		}
		builds := m.activeBuildPaths()
		ports := m.portRulesFor(settled, m.lastLocal)
		script := firewallWith(settled, m.lastLocal, true, sockets, builds, ports)
		if err := m.loadFirewall(ctx, settled, script, m.dnsRules, sockets); err != nil {
			if len(sockets.matches()) == 0 {
				return err
			}
			if retry := m.loadFirewall(ctx, settled, firewallWith(settled, m.lastLocal, true, ingressSockets{}, builds, ports), m.dnsRules, ingressSockets{}); retry != nil {
				return errors.Join(err, retry)
			}
		}
		if settled.GetTransit() == nil && m.desired.GetTransit() != nil {
			m.forgetTransitDrops()
			if err := m.releaseTransit(ctx); err != nil {
				return err
			}
		}
		previous := m.desired
		if len(previous.GetPathLease().GetTrialPeers()) != 0 {
			// Re-pin affected peers even when the trial's first restore write failed.
			previous = trialIngress(previous)
		}
		if err := m.configureKernel(settled, previous); err != nil {
			return err
		}
		m.desired, m.applied, m.transportRetry = settled, fleet.PolicyDigest(settled), nil
		m.resetRetry()
	} else if err := m.apply(ctx, settled, m.desired, false); err != nil {
		return err
	}
	body, err := proto.Marshal(settled)
	if err == nil {
		err = writeFile(m.file("desired.pb"), body)
	}
	return err
}

// repairFailed records a repair that failed, with its cause in the agent's
// log, which the reason points to (#978's re-check, N2).
func (m *Manager) repairFailed(ctx context.Context, err error) {
	if m.Log != nil {
		m.Log.WarnContext(ctx, "can't repair the mesh, so it stays paused and retries", "error", err)
	}
	m.startFailed(time.Now(), err)
}

func (m *Manager) startFailed(now time.Time, err error) {
	m.retryDelay = min(maxRepairDelay, max(repairInterval, m.retryDelay*2))
	m.retryAt = now.Add(m.retryDelay)
	// Keep the reason when a command prints several lines. Reports have a
	// bounded diagnostic field, so truncate without breaking UTF-8.
	problem := strings.Join(strings.Fields(guardReason(err)), " ")
	m.probeProblem = strings.ToValidUTF8(problem[:min(len(problem), 240)], "")
	m.signalChange()
}

func (m *Manager) resetRetry() {
	m.retryDelay, m.retryAt = 0, time.Time{}
}
