// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"bytes"
	"errors"
	"net/netip"
	"slices"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	verificationLink       = "dwmesh-verify"
	verificationAlias      = "dockwell path verification"
	verificationRelay      = "dwmesh-vrelay"
	verificationRelayAlias = "dockwell relay path verification"
	verificationPort       = 51826
	verificationRelayPort  = 51827
)

func settledPolicy(desired *agentv1.MeshDesired, now time.Time) *agentv1.MeshDesired {
	lease := desired.GetPathLease()
	if lease != nil && (now.Unix() >= lease.GetExpiresUnix() || lease.GetExpiresUnix() > now.Add(2*time.Minute).Unix() ||
		len(lease.GetVerifyPeers()) != 0 && lease.GetVerifyAddress() == "" || len(lease.GetReceiveKeys()) != 0 || len(lease.GetTransitReceiveKeys()) != 0) {
		return lease.GetSettled()
	}
	return desired
}

func removeVerification(name, alias string) error {
	err := removeMeshLink(name, alias)
	if errors.Is(err, errForeignMeshLink) {
		return nil
	}
	return err
}

// Scratch keys and routes keep candidate tests off the production peers. The
// responder uses its real inner listener and allows only the trial's echo /32.
func configureVerification(lease *agentv1.MeshPathLease) error {
	if len(lease.GetVerifyPeers()) == 0 {
		return errors.Join(removeVerification(verificationLink, verificationAlias), removeVerification(verificationRelay, verificationRelayAlias))
	}
	if transit := lease.GetVerifyTransit(); len(transit.GetPeers()) != 0 {
		key, err := wgtypes.NewKey(lease.GetVerifyTransitKey())
		if err != nil {
			return err
		}
		if err := configureMeshLink(verificationRelay, verificationRelayAlias, fleet.TransitMTU, verificationRelayPort, transit.GetAddress(), "",
			transit.GetPeers(), nil, transit.GetForward(), nil, &key); err != nil {
			return err
		}
	} else if err := removeVerification(verificationRelay, verificationRelayAlias); err != nil {
		return err
	}
	key, err := wgtypes.NewKey(lease.GetVerifyPrivateKey())
	if err != nil {
		return err
	}
	var peers []*agentv1.MeshPeer
	for _, target := range lease.GetVerifyPeers() {
		peers = append(peers, &agentv1.MeshPeer{
			PublicKey: target.GetPublicKey(), Endpoint: target.GetEndpoint(), Address: target.GetEchoAddress(), RouteMtu: target.GetMtu(),
		})
	}
	return configureMeshLink(verificationLink, verificationAlias, fleet.PathMTUIPv4, verificationPort, lease.GetVerifyAddress(), "", peers, nil, nil, nil, &key)
}

func verifiedPathLease(lease *agentv1.MeshPathLease, now time.Time) string {
	if len(lease.GetVerifyPeers()) == 0 || now.Unix() >= lease.GetExpiresUnix() {
		return ""
	}
	local, err := netip.ParsePrefix(lease.GetVerifyAddress())
	if err != nil {
		return ""
	}
	sizes := make(map[netip.Addr]int, len(lease.GetVerifyPeers()))
	for _, target := range lease.GetVerifyPeers() {
		remote, err := netip.ParsePrefix(target.GetEchoAddress())
		if err != nil || target.GetMtu() < 576 || target.GetMtu() > fleet.PathMTUIPv4 {
			return ""
		}
		sizes[remote.Addr()] = int(target.GetMtu())
	}
	passed := 0
	probeEchoes(local.Addr(), sizes, func(netip.Addr) { passed++ })
	if passed != len(sizes) || time.Now().Unix() >= lease.GetExpiresUnix() {
		return ""
	}
	c, err := wgctrl.New()
	if err != nil {
		return ""
	}
	defer c.Close()
	device, err := c.Device(verificationLink)
	if err != nil {
		return ""
	}
	for _, target := range lease.GetVerifyPeers() {
		if endpointOf(device, target.GetPublicKey()) != target.GetEndpoint() {
			return ""
		}
	}
	if len(lease.GetVerifyTransit().GetPeers()) != 0 {
		relay, err := c.Device(verificationRelay)
		peer := lease.GetVerifyTransit().GetPeers()[0]
		if err != nil || endpointOf(relay, peer.GetPublicKey()) != peer.GetEndpoint() {
			return ""
		}
	}
	return lease.GetId()
}

func endpointOf(device *wgtypes.Device, key []byte) string {
	if i := slices.IndexFunc(device.Peers, func(p wgtypes.Peer) bool { return bytes.Equal(p.PublicKey[:], key) }); i >= 0 && device.Peers[i].Endpoint != nil {
		return device.Peers[i].Endpoint.String()
	}
	return ""
}
