// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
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
	m.trialID, m.trialPassed = lease.GetId(), false
	ctx = context.WithoutCancel(ctx)
	settled := lease.GetSettled()
	var trialErr error
	if m.Fake {
		m.trialPassed = true
	} else {
		var sockets ingressSockets
		if loaded := m.loaded.Load(); loaded != nil {
			sockets = *loaded
		}
		restore := m.lastFirewall
		active := firewall(trialIngress(prepared), m.lastLocal, true, sockets, m.activeBuildPaths())
		deadline := time.Now().Add(2500 * time.Millisecond)
		load := func(script string) error {
			local, cancel := context.WithTimeout(ctx, 180*time.Millisecond)
			defer cancel()
			return m.runNft(local, script+m.dnsRules, false)
		}
		if trialErr = load(active); trialErr == nil {
			m.trialPassed, trialErr = tryPath(prepared, lease, deadline, func() error { return load(restore) })
		}
	}
	revert, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := m.expirePathLease(revert, settled); err != nil {
		m.trialPassed = false
		return errors.Join(trialErr, err)
	}
	return trialErr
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
	if !outcome {
		small := make(map[netip.Addr]int, len(sizes))
		for addr := range sizes {
			small[addr] = 56
		}
		probeEchoes(local.Addr(), fleet.Interface, time.Now().Add(150*time.Millisecond), small, func(netip.Addr) {})
	}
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
	for _, endpoint := range endpoints {
		if !time.Now().Before(deadline) {
			return false, nil
		}
		if endpoint.initiate && endpoint.candidate != endpoint.settled {
			if err := endpoint.set(c, endpoint.candidate); err != nil {
				return false, err
			}
		}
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
		if !passed && onCandidate() {
			count := 0
			probeEchoes(local, fleet.Interface, minTime(deadline, time.Now().Add(180*time.Millisecond)), sizes, func(netip.Addr) { count++ })
			passed = count == len(sizes) && onCandidate()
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
