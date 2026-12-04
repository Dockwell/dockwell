// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

func settledPolicy(desired *agentv1.MeshDesired, now time.Time) *agentv1.MeshDesired {
	lease := desired.GetPathLease()
	if lease != nil && (now.Unix() >= lease.GetExpiresUnix() || lease.GetExpiresUnix() > now.Add(2*time.Minute).Unix()) {
		return lease.GetSettled()
	}
	return desired
}

func endpointOf(device *wgtypes.Device, key []byte) string {
	if i := slices.IndexFunc(device.Peers, func(p wgtypes.Peer) bool { return bytes.Equal(p.PublicKey[:], key) }); i >= 0 && device.Peers[i].Endpoint != nil {
		return device.Peers[i].Endpoint.String()
	}
	return ""
}

// A trial always returns to the settled transport, even with passing echoes.
// The controller can commit independently after collecting both proofs.
func (m *Manager) applyPathTrial(ctx context.Context, desired *agentv1.MeshDesired) error {
	lease := desired.GetPathLease()
	if m.trialID == lease.GetId() {
		return m.applyPolicy(ctx, lease.GetSettled())
	}
	prepared := proto.CloneOf(desired)
	prepared.PathLease.TrialStart = false
	if lease.GetId() == "" || !m.running || !proto.Equal(m.desired, prepared) || len(lease.GetTrialPeers()) == 0 {
		m.trialID, m.trialPassed = lease.GetId(), false
		return m.applyPolicy(ctx, lease.GetSettled())
	}
	m.cancelDNSProbe()
	m.trialID, m.trialPassed = lease.GetId(), false
	ctx = context.WithoutCancel(ctx)
	settled := lease.GetSettled()
	started := time.Now()
	alive := m.settledTrialAlive(settled, lease.GetTrialPeers())
	checked := time.Now()
	var trialErr error
	switch {
	case alive:
		trialErr = errors.New("the settled WireGuard path answered a pinned echo, so the trial was refused")
	case m.Fake:
		m.trialPassed = true
	default:
		sources, usable := trialSources(prepared)
		if usable {
			deadline := time.Now().Add(2450 * time.Millisecond)
			load := func(script string) error {
				local, cancel := context.WithTimeout(ctx, 180*time.Millisecond)
				defer cancel()
				return m.runNft(local, script, false)
			}
			if trialErr = load(trialElements(sources, false, 2700*time.Millisecond)); trialErr == nil {
				m.trialPassed, trialErr = tryPath(prepared, lease, deadline, func() error {
					m.trialDrops, m.trialDropUntil = sources, time.Now().Add(trialDropTime)
					return load(closeTrialSources(sources))
				})
			}
		}
	}
	finished := time.Now()
	revert, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	err := m.expirePathLease(revert, settled)
	if m.Log != nil {
		m.Log.DebugContext(ctx, "finished fallback trial", "lease", lease.GetId(), "settled_check", checked.Sub(started),
			"live_trial", finished.Sub(checked), "restore", time.Since(finished))
	}
	if err != nil {
		m.trialPassed = false
		return errors.Join(trialErr, err)
	}
	return trialErr
}

func pinnedSettledEcho(settled *agentv1.MeshDesired, row *agentv1.MeshHandshake) bool {
	return (row.GetProbePassed() || row.GetFullProbePassed()) && measuredSettledPath(settled, row)
}

func measuredSettledPath(settled *agentv1.MeshDesired, row *agentv1.MeshHandshake) bool {
	if row.GetProbeEndpoint() == "" || row.GetProbeGeneration() != settled.GetGeneration() {
		return false
	}
	for _, peer := range settled.GetPeers() {
		if peer.GetServerId() != row.GetServerId() || peer.GetEndpoint() != row.GetProbeEndpoint() {
			continue
		}
		relay := ""
		ep, err := fleet.Endpoint(peer.GetEndpoint())
		if err == nil && slices.Contains(settled.GetTransit().GetForward(), netip.PrefixFrom(ep.Addr(), 32).String()) && len(settled.GetTransit().GetPeers()) == 1 {
			relay = settled.GetTransit().GetPeers()[0].GetEndpoint()
		}
		return relay == row.GetProbeRelayEndpoint()
	}
	return false
}

func (m *Manager) settledTrialAlive(settled *agentv1.MeshDesired, trial []*agentv1.MeshPathTrialPeer) bool {
	if bytes.Equal(m.echoPolicy, fleet.PolicyDigest(settled)) && slices.ContainsFunc(trial, func(p *agentv1.MeshPathTrialPeer) bool {
		return time.Since(m.recentEchoes[p.GetServerId()]) <= 5*time.Second
	}) {
		return true
	}
	if m.Fake {
		return false
	}
	// Check only the affected peers on the installed endpoint, before opening
	// candidate ingress or writing an endpoint to the production device.
	policy := proto.CloneOf(settled)
	policy.Peers = slices.DeleteFunc(policy.Peers, func(p *agentv1.MeshPeer) bool {
		return !slices.ContainsFunc(trial, func(row *agentv1.MeshPathTrialPeer) bool { return row.GetServerId() == p.GetServerId() })
	})
	rows, err := readKernel(policy)
	if err != nil {
		return false
	}
	probePeerEchoes(policy, rows, false)
	return slices.ContainsFunc(rows, func(row *agentv1.MeshHandshake) bool { return pinnedSettledEcho(policy, row) })
}

const trialDropTime = 3 * time.Second

type trialSource struct {
	addr netip.Addr
	port int
}

func trialAllowed(d *agentv1.MeshDesired, source trialSource) bool {
	peers := d.GetPeers()
	if source.port == fleet.TransitPort {
		peers = transitPeers(d.GetTransit())
	}
	return slices.ContainsFunc(peers, func(p *agentv1.MeshPeer) bool {
		return p.GetRoaming() || p.GetOuterAddress() == source.addr.String() ||
			slices.Contains(p.GetAlternateOuterAddresses(), source.addr.String())
	})
}

// A temporary address must be exclusive to the trial on its UDP listener.
// WireGuard peers sharing wildcard admission cannot be separated by nft.
func trialSources(prepared *agentv1.MeshDesired) ([]trialSource, bool) {
	lease := prepared.GetPathLease()
	settled := lease.GetSettled()
	var sources []trialSource
	add := func(old, candidate string, port int) bool {
		if old == candidate || candidate == "" {
			return true
		}
		ep, err := fleet.Endpoint(candidate)
		if err != nil {
			return false
		}
		row := trialSource{ep.Addr(), port}
		if trialAllowed(settled, row) {
			return false
		}
		if !slices.Contains(sources, row) {
			sources = append(sources, row)
		}
		return true
	}
	for _, row := range lease.GetTrialPeers() {
		matched := false
		for _, peer := range settled.GetPeers() {
			if peer.GetServerId() == row.GetServerId() {
				matched = true
				if !add(peer.GetEndpoint(), row.GetEndpoint(), fleet.Port) {
					return nil, false
				}
				break
			}
		}
		if !matched {
			return nil, false
		}
		var oldRelay string
		if prior := settled.GetTransit().GetPeers(); len(prior) == 1 {
			oldRelay = prior[0].GetEndpoint()
		}
		if !add(oldRelay, row.GetRelayEndpoint(), fleet.TransitPort) {
			return nil, false
		}
	}
	return sources, true
}

func writeTrialSets(b *strings.Builder) {
	for _, family := range []string{"4", "6"} {
		for _, purpose := range []string{"allow", "block"} {
			fmt.Fprintf(b, "set trial_%s%s { type ipv%s_addr . inet_service; flags timeout; }\n", purpose, family, family)
		}
	}
}

func writeTrialIngress(b *strings.Builder, desired *agentv1.MeshDesired) {
	for i, family := range []string{"ip", "ip6"} {
		fmt.Fprintf(b, "%s saddr . udp dport @trial_block%d drop\n", family, i*2+4)
		fmt.Fprintf(b, "%s saddr . udp dport @trial_allow%d meta mark set meta mark | %#x accept\n",
			family, i*2+4, nftables.MeshIngressMark)
	}
	// Prepared relay forwarding may already accept the candidate inside the
	// transit tunnel. Keep that ingress closed until this agent activates.
	if sources, ok := trialSources(desired); ok {
		for _, source := range sources {
			family := "ip"
			if source.addr.Is6() {
				family = "ip6"
			}
			fmt.Fprintf(b, "%s saddr %s udp dport %d drop\n", family, source.addr, source.port)
		}
	}
}

func trialElements(sources []trialSource, block bool, remaining time.Duration) string {
	if remaining <= 0 {
		return ""
	}
	purpose := "allow"
	if block {
		purpose = "block"
	}
	var b strings.Builder
	for _, source := range sources {
		family := "4"
		if source.addr.Is6() {
			family = "6"
		}
		fmt.Fprintf(&b, "add element %s trial_%s%s { %s . %d timeout %dms }\n", table, purpose, family,
			source.addr, source.port, max(1, remaining.Milliseconds()))
	}
	return b.String()
}

func closeTrialSources(sources []trialSource) string {
	return "flush set " + table + " trial_allow4\nflush set " + table + " trial_allow6\n" +
		trialElements(sources, true, trialDropTime)
}

// A participant accepts traffic at the candidate address only while its own
// trial is running. A lost activation cannot leave the other agent roaming.
func trialIngress(prepared *agentv1.MeshDesired) *agentv1.MeshDesired {
	active := proto.CloneOf(prepared)
	arm := func(peer *agentv1.MeshPeer, raw string) {
		if ep, err := fleet.Endpoint(raw); err == nil {
			peer.Endpoint = ep.String()
			if ip := ep.Addr().String(); ip != peer.GetOuterAddress() && !slices.Contains(peer.GetAlternateOuterAddresses(), ip) {
				peer.AlternateOuterAddresses = append(peer.AlternateOuterAddresses, ip)
			}
		}
	}
	for _, row := range active.GetPathLease().GetTrialPeers() {
		for _, peer := range active.GetPeers() {
			if peer.GetServerId() == row.GetServerId() {
				arm(peer, row.GetEndpoint())
			}
		}
		if peers := active.GetTransit().GetPeers(); len(peers) == 1 {
			arm(peers[0], row.GetRelayEndpoint())
		}
	}
	return active
}

type trialEndpoint struct {
	link               string
	key                []byte
	candidate, settled string
	initiate           bool
}

func (e trialEndpoint) set(c *wgctrl.Client, raw string) error {
	ep, err := fleet.Endpoint(raw)
	if err != nil {
		return err
	}
	key, err := wgtypes.NewKey(e.key)
	if err != nil {
		return err
	}
	return c.ConfigureDevice(e.link, wgtypes.Config{Peers: []wgtypes.PeerConfig{{
		PublicKey: key, UpdateOnly: true, Endpoint: net.UDPAddrFromAddrPort(ep),
	}}})
}

func tryPath(prepared *agentv1.MeshDesired, lease *agentv1.MeshPathLease, deadline time.Time, closeIngress func() error) (bool, error) {
	c, err := wgctrl.New()
	if err != nil {
		return false, err
	}
	defer c.Close()
	local, err := netip.ParsePrefix(prepared.GetAddress())
	if err != nil {
		return false, err
	}
	primary, err := c.Device(fleet.Interface)
	if err != nil {
		return false, err
	}
	var relay trialEndpoint
	var targets []trialEndpoint
	sizes := make(map[netip.Addr]int, len(lease.GetTrialPeers()))
	settled := lease.GetSettled()
	for _, row := range lease.GetTrialPeers() {
		i := slices.IndexFunc(prepared.GetPeers(), func(p *agentv1.MeshPeer) bool { return p.GetServerId() == row.GetServerId() })
		j := slices.IndexFunc(settled.GetPeers(), func(p *agentv1.MeshPeer) bool { return p.GetServerId() == row.GetServerId() })
		if i < 0 || j < 0 || row.GetMtu() < 576 || row.GetMtu() > prepared.GetPeers()[i].GetRouteMtu() {
			return false, errors.New("the WireGuard trial does not match a prepared peer and route")
		}
		peer, old := prepared.GetPeers()[i], settled.GetPeers()[j]
		ip, err := netip.ParsePrefix(peer.GetAddress())
		if err != nil {
			return false, err
		}
		before := old.GetEndpoint()
		if before == "" {
			before = endpointOf(primary, peer.GetPublicKey())
		}
		if before == "" || row.GetEndpoint() == "" {
			return false, errors.New("the WireGuard trial needs a known endpoint in both directions")
		}
		targets = append(targets, trialEndpoint{fleet.Interface, peer.GetPublicKey(), row.GetEndpoint(), before, row.GetInitiate()})
		sizes[ip.Addr()] = int(row.GetMtu())
		if row.GetRelayEndpoint() != "" {
			next, prior := prepared.GetTransit().GetPeers(), settled.GetTransit().GetPeers()
			if len(next) != 1 || relay.candidate != "" && relay.candidate != row.GetRelayEndpoint() {
				return false, errors.New("the WireGuard trial needs one prepared relay endpoint")
			}
			if relay.candidate == "" {
				old := next[0].GetEndpoint()
				if len(prior) == 1 {
					old = prior[0].GetEndpoint()
				}
				relay = trialEndpoint{fleet.TransitInterface, next[0].GetPublicKey(), row.GetRelayEndpoint(), old, true}
			}
		}
	}
	endpoints := targets
	if relay.candidate != "" {
		endpoints = append([]trialEndpoint{relay}, targets...)
	}
	outcome, err := runPathEchoTrial(c, local.Addr(), endpoints, sizes, deadline, closeIngress)
	// Send on the restored leg even after a pass. The other participant may
	// have died after its echo and need a settled packet to roam back.
	for addr := range sizes {
		sizes[addr] = 56
	}
	probeEchoes(local.Addr(), time.Now().Add(150*time.Millisecond), sizes, func(netip.Addr) {})
	return outcome, err
}

func runPathEchoTrial(c *wgctrl.Client, local netip.Addr, endpoints []trialEndpoint, sizes map[netip.Addr]int, deadline time.Time, closeIngress func() error) (passed bool, err error) {
	defer func() {
		err = errors.Join(err, closeIngress())
		for _, endpoint := range endpoints {
			if endpoint.candidate != endpoint.settled {
				err = errors.Join(err, endpoint.set(c, endpoint.settled))
			}
		}
		passed = passed && err == nil
	}()
	move := func() error {
		for _, endpoint := range endpoints {
			if !time.Now().Before(deadline) {
				break
			}
			if endpoint.initiate && endpoint.candidate != endpoint.settled {
				if err := endpoint.set(c, endpoint.candidate); err != nil {
					return err
				}
			}
		}
		return nil
	}
	onCandidate := func() bool {
		var primary, relay *wgtypes.Device
		for _, endpoint := range endpoints {
			device := &primary
			if endpoint.link == fleet.TransitInterface {
				device = &relay
			}
			if *device == nil {
				read, err := c.Device(endpoint.link)
				if err != nil {
					return false
				}
				*device = read
			}
			if endpointOf(*device, endpoint.key) != endpoint.candidate {
				return false
			}
		}
		return true
	}
	for time.Now().Before(deadline) {
		if !passed {
			if !onCandidate() {
				if err := move(); err != nil {
					return false, err
				}
			}
			if onCandidate() {
				count := 0
				probeEchoes(local, minTime(deadline, time.Now().Add(180*time.Millisecond)), sizes, func(netip.Addr) { count++ })
				passed = count == len(sizes) && onCandidate()
			}
		}
		// Keep the trial open for the other end's own independently bound echo.
		time.Sleep(min(25*time.Millisecond, time.Until(deadline)))
	}
	return passed, nil
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
