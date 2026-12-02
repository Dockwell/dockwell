// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"errors"
	"net"
	"time"

	"github.com/vishvananda/netlink"
	"golang.zx2c4.com/wireguard/wgctrl"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const (
	verificationLink  = "dwmesh-verify"
	verificationAlias = "dockwell path verification"
)

func settledPolicy(desired *agentv1.MeshDesired, now time.Time) *agentv1.MeshDesired {
	lease := desired.GetPathLease()
	if lease != nil && (now.Unix() >= lease.GetExpiresUnix() || lease.GetExpiresUnix() > now.Add(2*time.Minute).Unix()) {
		return lease.GetSettled()
	}
	return desired
}

// The verification link has neither addresses nor routes. An authenticated
// keepalive forces a handshake at the candidate's actual WireGuard listener.
func configureVerification(lease *agentv1.MeshPathLease) error {
	if len(lease.GetVerifyPeers()) == 0 {
		err := removeMeshLink(verificationLink, verificationAlias)
		if errors.Is(err, errForeignMeshLink) {
			return nil
		}
		return err
	}
	link, err := ownedMeshLink(verificationLink, verificationAlias)
	if errors.As(err, &netlink.LinkNotFoundError{}) {
		link = &netlink.GenericLink{LinkAttrs: netlink.LinkAttrs{Name: verificationLink}, LinkType: "wireguard"}
		if err := netlink.LinkAdd(link); err != nil {
			return err
		}
		if err := netlink.LinkSetAlias(link, verificationAlias); err != nil {
			_ = netlink.LinkDel(link)
			return err
		}
	} else if err != nil {
		return err
	}
	key, err := wgtypes.NewKey(lease.GetVerifyPrivateKey())
	if err != nil {
		return err
	}
	c, err := wgctrl.New()
	if err != nil {
		return err
	}
	defer c.Close()
	device, err := c.Device(verificationLink)
	if err != nil {
		return err
	}
	config := wgtypes.Config{PrivateKey: &key, ReplacePeers: true}
	changed := device.PublicKey != key.PublicKey() || len(device.Peers) != len(lease.GetVerifyPeers())
	keepalive := time.Second
	for _, target := range lease.GetVerifyPeers() {
		pub, err := wgtypes.NewKey(target.GetPublicKey())
		if err != nil {
			return err
		}
		endpoint, err := fleet.Endpoint(target.GetEndpoint())
		if err != nil {
			return err
		}
		config.Peers = append(config.Peers, wgtypes.PeerConfig{PublicKey: pub, Endpoint: net.UDPAddrFromAddrPort(endpoint), PersistentKeepaliveInterval: &keepalive})
		found := false
		for i := range device.Peers {
			peer := &device.Peers[i]
			if peer.PublicKey == pub && peer.Endpoint != nil && peer.Endpoint.String() == target.GetEndpoint() {
				found = true
				break
			}
		}
		changed = changed || !found
	}
	if changed {
		if err := c.ConfigureDevice(verificationLink, config); err != nil {
			return err
		}
	}
	return netlink.LinkSetUp(link)
}

func verifiedPathLease(lease *agentv1.MeshPathLease, now time.Time) string {
	if len(lease.GetVerifyPeers()) == 0 || now.Unix() >= lease.GetExpiresUnix() {
		return ""
	}
	c, err := wgctrl.New()
	if err != nil {
		return ""
	}
	defer c.Close()
	device, err := c.Device(verificationLink)
	key, keyErr := wgtypes.NewKey(lease.GetVerifyPrivateKey())
	if err != nil || keyErr != nil || device.PublicKey != key.PublicKey() {
		return ""
	}
	for _, target := range lease.GetVerifyPeers() {
		pub, err := wgtypes.NewKey(target.GetPublicKey())
		if err != nil {
			return ""
		}
		proven := false
		for i := range device.Peers {
			peer := &device.Peers[i]
			if peer.PublicKey == pub && peer.Endpoint != nil && peer.Endpoint.String() == target.GetEndpoint() &&
				!peer.LastHandshakeTime.IsZero() && now.Sub(peer.LastHandshakeTime) < 30*time.Second {
				proven = true
				break
			}
		}
		if !proven {
			return ""
		}
	}
	return lease.GetId()
}
