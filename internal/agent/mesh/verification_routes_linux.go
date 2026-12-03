// SPDX-License-Identifier: AGPL-3.0-only

package mesh

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"reflect"

	"github.com/vishvananda/netlink"
	"golang.org/x/sys/unix"
	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"

	fleet "github.com/dockwell/dockwell/internal/mesh"
)

const trialRoutesFile = "trial-routes.json"

type trialRouteJournal struct {
	path   string
	routes []netlink.Route
}

func (m *Manager) readTrialRoutes() (*trialRouteJournal, error) {
	journal := &trialRouteJournal{path: m.file(trialRoutesFile)}
	body, err := m.readFile(trialRoutesFile)
	if errors.Is(err, os.ErrNotExist) {
		return journal, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(body, &journal.routes); err != nil {
		return nil, err
	}
	for i := range journal.routes {
		route := &journal.routes[i]
		if route.Protocol != verificationRouteProtocol || route.Family != unix.AF_INET || route.Table != unix.RT_TABLE_MAIN ||
			route.Priority < 1<<30 || route.LinkIndex == 0 || !inTrialBlock(route) {
			return nil, errors.New("invalid WireGuard trial route journal")
		}
	}
	return journal, nil
}

func exactTrialRoute(a, b *netlink.Route) bool {
	if a.Dst == nil || b.Dst == nil || a.Dst.String() != b.Dst.String() {
		return false
	}
	x, y := *a, *b
	x.Dst, y.Dst = nil, nil
	return reflect.DeepEqual(x, y)
}

func (j *trialRouteJournal) owns(route *netlink.Route) bool {
	for i := range j.recorded() {
		if exactTrialRoute(&j.routes[i], route) {
			return true
		}
	}
	return false
}

func (j *trialRouteJournal) recorded() []netlink.Route {
	if j == nil {
		return nil
	}
	return j.routes
}

// When the peer journal is missing, an exactly scoped AllowedIP on an owned
// WireGuard link identifies the receiver of a journaled trial route.
func (j *trialRouteJournal) ownsPeer(index int, peer *wgtypes.Peer) bool {
	if len(peer.AllowedIPs) != 1 {
		return false
	}
	for i := range j.recorded() {
		r := &j.routes[i]
		if r.LinkIndex == index && r.Dst.String() == peer.AllowedIPs[0].String() {
			return true
		}
	}
	return false
}

// Write the complete identity before exclusive creation. The private metric
// distinguishes even a concurrently added route with the same prefix and
// protocol. A crash on either side of RouteAdd is then safe to reconcile.
func (j *trialRouteJournal) add(route *netlink.Route) error {
	var nonce [4]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	route.Priority = int(binary.BigEndian.Uint32(nonce[:])&0x3fffffff) | 1<<30
	route.Table, route.Type, route.Family = unix.RT_TABLE_MAIN, unix.RTN_UNICAST, unix.AF_INET
	j.routes = append(j.routes, *route)
	if err := j.save(); err != nil {
		return err
	}
	err := netlink.RouteAdd(route)
	if errors.Is(err, unix.EEXIST) {
		j.routes = j.routes[:len(j.routes)-1]
		err = errors.Join(err, j.save())
	}
	return err
}

func (j *trialRouteJournal) save() error {
	body, err := json.Marshal(j.routes)
	if err != nil {
		return err
	}
	return writeFile(j.path, body)
}

func (j *trialRouteJournal) remove() error {
	if j == nil || len(j.routes) == 0 {
		return nil
	}
	current, err := netlink.RouteList(nil, netlink.FAMILY_V4)
	if err != nil {
		return err
	}
	for i := range current {
		if route := &current[i]; j.owns(route) {
			err = errors.Join(err, netlink.RouteDel(route))
		}
	}
	return err
}

// Shared WireGuard links also carry trial routes. Their reserved destinations
// are outside production convergence and can only be deleted by the journal.
func inTrialBlock(route *netlink.Route) bool {
	if route.Dst == nil {
		return false
	}
	prefix, err := netip.ParsePrefix(route.Dst.String())
	if err != nil || !prefix.Addr().Is4() || prefix.Bits() < fleet.BlockBits {
		return false
	}
	pool := netip.PrefixFrom(prefix.Addr(), 12).Masked()
	block := netip.PrefixFrom(fleet.VerificationAddress(pool, 0, fleet.VerificationSource).Addr(), fleet.BlockBits)
	return block.Contains(prefix.Addr())
}

func trialRouteMatchesInstall(installed, desired *netlink.Route) bool {
	proposed := *desired
	proposed.Table, proposed.Type, proposed.Family, proposed.Priority = unix.RT_TABLE_MAIN, unix.RTN_UNICAST, unix.AF_INET, installed.Priority
	return exactTrialRoute(installed, &proposed)
}

func installTrialRoute(journal *trialRouteJournal, current, desired *netlink.Route) error {
	if journal == nil {
		return errors.New("missing WireGuard trial route journal")
	}
	if current == nil {
		return journal.add(desired)
	}
	if !journal.owns(current) || !trialRouteMatchesInstall(current, desired) {
		return fmt.Errorf("WireGuard trial route %s is already in use", desired.Dst)
	}
	return nil
}
