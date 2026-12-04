// SPDX-License-Identifier: AGPL-3.0-only

package fleetaddr

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
)

// Status gives the target's current state. Open is read live from its namespace.
type Status struct {
	Target  Target
	Stamped bool
	Problem string
	// Reason is what Problem says, as a code the panel words. Unspecified for a
	// problem with no code of its own, such as a stamp that failed to sync.
	Reason dockwellv1.FleetAddressReason
	// Conflict is what the fleet range conflicts with, for a range conflict.
	Conflict *dockwellv1.FleetRangeConflict
	// Networks are the networks a replica on no Docker bridge is on (#1060).
	Networks      []*dockwellv1.FleetReplicaNetwork
	Open          int
	PeerAddresses []string
	Fence         string
}

// Kernel reconciles fleet addresses and fences. Only the kernel and Caddy
// serve visitors after setup. Dir holds the instance ownership checkpoint.
type Kernel struct {
	Client *docker.Client
	Tools  *hosttool.Runner
	Dir    string
	// ProxyGroup reads the managed proxy's host cgroup. A failed read leaves
	// installed packet classification alone until the next reconciliation.
	ProxyGroup func(context.Context) (string, error)
	// MeshAdmissions supplies the verified incoming legacy mesh tuples.
	MeshAdmissions func(context.Context) ([]*agentv1.MeshIngress, error)

	ready          sync.Once
	supportProblem string
	supportReason  dockwellv1.FleetAddressReason
	mu             sync.Mutex
	loaded         bool
	owned          bool
	stamps         map[string]Stamp
	pending        map[string]Stamp
	allocated      map[netip.Prefix]bool
	priorities     map[netip.Prefix]int
	markRanges     []string
	ports          map[string][]uint32
	blocked        []string
	proxy          string
	localGroups    []string
	legacy         map[string][]legacyPath
	history        map[string][]legacyPath
	retained       bool
	boot           string
	issues         map[string]string
	// bridgeless are the networks of each target whose issue is that it's on no
	// Docker bridge, by its address.
	bridgeless   map[string][]*dockwellv1.FleetReplicaNetwork
	fence        string
	fenceHash    string
	fenceWitness string
	ranges       map[netip.Prefix]bool
	rangeProblem string
	// rangeConflicts is what rangeProblem says, sorted by range, when it's a range
	// conflict rather than a failure to install the range's routes.
	rangeConflicts []*dockwellv1.FleetRangeConflict
}

// Reserved reports whether this server successfully reserved the range before
// offering a local address to the proxy.
func (k *Kernel) Reserved(addr netip.Addr) bool {
	if k == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.ranges[netip.PrefixFrom(addr, 26).Masked()]
}

// Retained reports whether a withdrawn stamp still carries live connections.
func (k *Kernel) Retained() bool {
	if k == nil {
		return false
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.retained
}

// Supported checks whether this host can select the direct routing table.
func (k *Kernel) Supported() bool { return k.Problem() == "" }

// The words each support problem has, for the CLI and panels older than the codes.
const (
	problemCgroupV1          = "Fleet replica addresses need cgroup v2. Enable cgroup v2 and restart the Dockwell service"
	problemNoAgentCgroup     = "Fleet replica addresses need the Dockwell service in a cgroup of its own. Run it as the installed service and restart it"
	problemNetworkPrivileges = "This server cannot configure fleet replica addresses. Check its network namespace and route privileges"
	problemSocketMatching    = "The kernel cannot classify fleet sockets. Enable nftables cgroup v2 socket matching and restart Dockwell"
	problemFenceUnverified   = "The kernel fleet drain fence could not be verified. Check nftables and retry"
	problemEndpointsChanged  = "The replica's Docker endpoints changed during the drain. Wait for the fence to reconcile and retry"
)

// rangeConflict is a fleet range that overlaps a route, a rule or a Docker network
// on its server: its words, for the CLI and older panels, and what conflicts, for
// a panel to word in its reader's language (#1041).
type rangeConflict struct {
	conflict *dockwellv1.FleetRangeConflict
	words    string
}

func (e *rangeConflict) Error() string { return e.words }

// describeConflict says that p conflicts with what description names, which
// conflict gives in parts.
func describeConflict(p netip.Prefix, description string, conflict *dockwellv1.FleetRangeConflict) error {
	conflict.Range = p.String()
	return &rangeConflict{
		conflict: conflict,
		words:    fmt.Sprintf("fleet range %s conflicts with %s. Use a fleet range outside that policy or move the conflicting rule or route", p, description),
	}
}

// leasedBridge reports whether n is a bridge the private network gave subnet, its
// own lease, which a reviewed plan moves out of the fleet range (#1060), rather
// than one a person or another tool made.
func leasedBridge(n *docker.Network, subnet string) bool {
	p, err := netip.ParsePrefix(subnet)
	return err == nil && n.Driver == "bridge" && p.Bits() == 26 && p.Addr().Is4() &&
		n.Labels[docker.LabelMeshScope] != "" && n.Labels[docker.LabelMeshSubnet] == p.String()
}

// The words a replica on no Docker bridge has, for the CLI and panels older than
// its code (#1060).
const problemNoBridge = "the fleet replica has no suitable Docker bridge"

// noBridge is a replica on no Docker bridge network, as on macvlan, ipvlan or an
// overlay alone: its words, and the networks it's on, for a panel to word in its
// reader's language (#1060).
type noBridge struct {
	networks []*dockwellv1.FleetReplicaNetwork
}

func (*noBridge) Error() string { return problemNoBridge }

// clearIssues forgets what the last sync's stamps failed with, as a sync begins.
func (k *Kernel) clearIssues() { k.issues, k.bridgeless = make(map[string]string), nil }

// noteIssue records what syncing target's stamp failed with, for Status: its words,
// and, for a replica on no bridge, the networks it's on.
func (k *Kernel) noteIssue(address string, err error) {
	k.issues[address] = err.Error()
	if nb, ok := errors.AsType[*noBridge](err); ok {
		if k.bridgeless == nil {
			k.bridgeless = make(map[string][]*dockwellv1.FleetReplicaNetwork)
		}
		k.bridgeless[address] = nb.networks
	}
}

// noteRanges records what sync found of its ranges, for Status: the conflicts
// checkRangeConflicts gave, in words and in parts; or, with none, the error that
// installing the ranges' routes gave, in words alone; or, with neither, nothing,
// which clears what it found before.
func (k *Kernel) noteRanges(conflicts []error, installErr error) {
	switch {
	case len(conflicts) > 0:
		k.rangeProblem, k.rangeConflicts = errors.Join(conflicts...).Error(), conflictsOf(conflicts)
	case installErr != nil:
		k.rangeProblem, k.rangeConflicts = installErr.Error(), nil
	default:
		k.rangeProblem, k.rangeConflicts = "", nil
	}
}

// conflictsOf is what each of errs that's a range conflict conflicts with, sorted
// by range.
func conflictsOf(errs []error) []*dockwellv1.FleetRangeConflict {
	var out []*dockwellv1.FleetRangeConflict
	for _, err := range errs {
		if c, ok := errors.AsType[*rangeConflict](err); ok {
			out = append(out, c.conflict)
		}
	}
	slices.SortFunc(out, func(a, b *dockwellv1.FleetRangeConflict) int { return cmp.Compare(a.GetRange(), b.GetRange()) })
	return out
}

// conflictFor is the range conflict a target hears of: its own range's, or, as
// one conflict stops every range on the server, the first.
func conflictFor(conflicts []*dockwellv1.FleetRangeConflict, address string) *dockwellv1.FleetRangeConflict {
	if len(conflicts) == 0 {
		return nil
	}
	if a, err := netip.ParseAddr(address); err == nil {
		own := netip.PrefixFrom(a, 26).Masked().String()
		for _, c := range conflicts {
			if c.GetRange() == own {
				return c
			}
		}
	}
	return conflicts[0]
}

// cgroupProblem says what stops the agent marking its own sockets by cgroup: no
// cgroup v2 hierarchy at base, or none of its own in it, as at the root or in a
// path it can't find. body is /proc/self/cgroup, which readErr says couldn't be read.
func cgroupProblem(base, body string, readErr error) (string, dockwellv1.FleetAddressReason) {
	switch {
	case readErr != nil || base == "":
		return problemCgroupV1, dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_CGROUP_V1
	case agentGroup(base, body) == "":
		return problemNoAgentCgroup, dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_AGENT_CGROUP
	}
	return "", dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED
}

// kernelProblem says what stops fleet addresses once the agent has a cgroup of its
// own: it can't set up addresses and routes in a scratch network namespace
// (probes), or nft can't check a rule that matches sockets by cgroup v2 (classifies).
func kernelProblem(probes, classifies bool) (string, dockwellv1.FleetAddressReason) {
	switch {
	case !probes:
		return problemNetworkPrivileges, dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NETWORK_PRIVILEGES
	case !classifies:
		return problemSocketMatching, dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_SOCKET_MATCHING
	}
	return "", dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED
}

// Reason is what Problem says, as a code the panel words.
func (k *Kernel) Reason() dockwellv1.FleetAddressReason {
	if k == nil {
		return dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_UNSPECIFIED
	}
	k.Problem()
	return k.supportReason
}

// Problem gives the operator a reason to keep using the legacy path.
func (k *Kernel) Problem() string {
	if k == nil {
		return "Fleet replica addresses are unavailable on this agent"
	}
	k.ready.Do(func() {
		body, err := os.ReadFile("/proc/self/cgroup")
		base := groupRoot()
		if problem, reason := cgroupProblem(base, string(body), err); problem != "" {
			k.supportProblem, k.supportReason = problem, reason
			return
		}
		if k.Tools == nil || Probe() != nil {
			k.supportProblem, k.supportReason = kernelProblem(false, false)
			return
		}
		probe := &Kernel{
			markRanges: []string{"192.0.2.0/26"}, ports: map[string][]uint32{"192.0.2.1": {8080}},
			localGroups: []string{agentGroup(base, string(body))},
		}
		script := probe.renderRoutingAndLegacy(fenceRules("dockwell_fleet_probe", nil, nil))
		result, err := k.Tools.Run(context.Background(), nftables.Tool, 5*time.Second, []byte(script), "--check", "-f", "-")
		k.supportProblem, k.supportReason = kernelProblem(true, err == nil && result.Code == 0)
	})
	return k.supportProblem
}

func (k *Kernel) checkpoint() string {
	return filepath.Join(k.Dir, "fleet-stamps.json")
}

// Sync restores targets from desired state and withdraws ones no route needs.
func (k *Kernel) Sync(ctx context.Context, targets []Target) error {
	return k.sync(ctx, targets, false)
}

// Uninstall removes the journaled fleet resources after ingress is withdrawn.
func (k *Kernel) Uninstall(ctx context.Context) error {
	return k.sync(ctx, nil, true)
}

func (k *Kernel) sync(ctx context.Context, targets []Target, uninstall bool) error {
	if k == nil {
		return nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if len(targets) == 0 && !k.loaded {
		if _, err := os.Stat(k.checkpoint()); errors.Is(err, os.ErrNotExist) {
			if _, err := os.Stat(k.fenceCheckpoint()); errors.Is(err, os.ErrNotExist) {
				return nil
			}
		}
	}
	if len(targets) > 0 && !k.Supported() {
		return fmt.Errorf("the fleet address policy could not be installed: %s", k.Problem())
	}
	if !k.loaded {
		boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
		if err != nil {
			return fmt.Errorf("could not identify the fleet routing host boot: %w", err)
		}
		k.boot = strings.TrimSpace(string(boot))
		raw, err := os.ReadFile(k.checkpoint())
		k.stamps, k.pending, k.allocated = map[string]Stamp{}, map[string]Stamp{}, map[netip.Prefix]bool{}
		k.priorities = map[netip.Prefix]int{}
		k.ports = map[string][]uint32{}
		k.history = map[string][]legacyPath{}
		if err == nil {
			var saved stampCheckpoint
			if err := json.Unmarshal(raw, &saved); err != nil {
				return err
			}
			if saved.Version == 1 && (saved.Boot == k.boot || saved.Boot == "") {
				maps.Copy(k.stamps, saved.Applied)
				maps.Copy(k.pending, saved.Pending)
				maps.Copy(k.allocated, saved.Ranges)
				maps.Copy(k.priorities, saved.Priorities)
				maps.Copy(k.ports, saved.Ports)
				maps.Copy(k.history, saved.Legacy)
			}
			k.owned = true
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if raw, err := os.ReadFile(k.fenceCheckpoint()); err == nil {
			var saved fenceCheckpoint
			if json.Unmarshal(raw, &saved) == nil {
				k.fence, k.fenceWitness, k.fenceHash = saved.Script, saved.Witness, saved.Hash
				k.owned = k.owned || saved.Witness != ""
			}
		}
		k.loaded = true
	}
	// Record ownership even when the service has no running namespace yet. After
	// a restart, an empty desired set can still withdraw the range and rules.
	if len(targets) > 0 && !k.owned {
		if err := k.save(true); err != nil {
			return err
		}
	}

	if len(targets) == 0 && !k.owned {
		return nil
	}
	wanted, err := targetRanges(targets)
	if err != nil {
		return err
	}
	in, err := readInventory(ctx, k.Client)
	if err != nil {
		return err
	}
	var localGroups []string
	var proxy string
	var legacy map[string][]legacyPath
	if !uninstall {
		localGroups, proxy, err = k.cgroups(ctx)
		if err != nil {
			return err
		}
		legacy, err = k.reconcileLegacy(ctx, targets)
		if err != nil {
			return err
		}
	}

	// Keep classifying marked traffic until an owned range has actually
	// withdrawn. On collision the reject hook must be live before a lookup
	// can fall through to the administrator's route.
	checked := maps.Clone(wanted)
	maps.Copy(checked, k.allocated)
	var blocked []string
	var conflicts []error
	var conflicting []netip.Prefix
	for p := range checked {
		if uninstall {
			continue
		}
		err := k.checkRangeConflicts(in, p)
		if err != nil {
			conflicting = append(conflicting, p)
			conflicts = append(conflicts, err)
		}
		want := rangeRule(p, k.priorities[p])
		if err != nil || !in.hasRule(want) {
			blocked = append(blocked, p.String())
		}
	}
	for i := range targets {
		t := &targets[i]
		next := slices.Compact(slices.Sorted(slices.Values(slices.Concat(k.ports[t.Address], t.Ports))))
		if !slices.Equal(k.ports[t.Address], next) {
			k.ports[t.Address] = next
			if err := k.save(true); err != nil {
				return err
			}
		}
	}
	k.markRanges = prefixStrings(checked)
	k.localGroups, k.legacy, k.blocked = localGroups, legacy, blocked
	k.proxy = proxy
	slices.Sort(k.blocked)
	if len(conflicts) > 0 {
		k.noteRanges(conflicts, nil)
		if err := k.installFence(ctx, targets, nil); err != nil {
			return errors.Join(errors.Join(conflicts...), err)
		}
		for _, p := range conflicting {
			delete(k.ranges, p)
			conflicts = append(conflicts, k.deleteRangeRule(p))
		}
		return errors.Join(conflicts...)
	}

	// Read all removal inventories before changing the installed policy.
	pending := make(map[string]stampRemoval, len(k.pending))
	removing := make(map[string]stampRemoval, len(k.stamps))
	defer func() {
		for _, r := range pending {
			r.close()
		}
		for _, r := range removing {
			r.close()
		}
	}()
	for address, stamp := range k.pending {
		r, err := readStampRemoval(ctx, k.Client, address, stamp)
		if err != nil {
			return err
		}
		pending[address] = r
	}
	staying := map[string]bool{}
	for i := range targets {
		t := &targets[i]
		staying[t.Address] = len(t.Ports) > 0
	}
	var withdrawing []string
	for address := range k.stamps {
		if !staying[address] {
			withdrawing = append(withdrawing, address)
		}
	}
	slices.Sort(withdrawing)
	for _, address := range withdrawing {
		r, err := readStampRemoval(ctx, k.Client, address, k.stamps[address])
		if err != nil {
			return err
		}
		removing[address] = r
	}
	if err := k.installFence(ctx, targets, withdrawing); err != nil {
		return err
	}
	var held []string
	reserved := slices.Clone(targets)
	for _, address := range withdrawing {
		if uninstall {
			break
		}
		open, err := openConnections(ctx, k.Client, Target{Address: address}, k.stamps[address], nil)
		if err != nil && !errors.Is(err, errNamespaceChanged) {
			return err
		}
		if open.count > 0 {
			held = append(held, address)
			reserved = append(reserved, Target{Address: address})
			staying[address] = true
		}
	}
	k.retained = len(held) > 0
	for address, r := range pending {
		if err := r.remove(); err != nil {
			return err
		}
		delete(k.pending, address)
		if err := k.save(true); err != nil {
			k.pending[address] = r.stamp
			return err
		}
	}
	wanted, err = targetRanges(reserved)
	if err != nil {
		return err
	}
	if err := k.installRangeRoutes(in, wanted); err != nil {
		k.noteRanges(nil, err)
		return err
	}
	k.noteRanges(nil, nil)
	for addr, r := range removing {
		if staying[addr] {
			continue
		}
		if err := r.remove(); err != nil {
			return err
		}
		delete(k.stamps, addr)
		delete(k.history, addr)
		if err := k.save(true); err != nil {
			k.stamps[addr] = r.stamp
			return err
		}
	}
	k.clearIssues()
	changedStamp := false
	for i := range targets {
		t := targets[i]
		if len(t.Ports) == 0 {
			continue
		}
		was := k.stamps[t.Address]
		if err := k.syncStamp(ctx, t); err != nil {
			k.noteIssue(t.Address, err)
		}
		changedStamp = changedStamp || k.stamps[t.Address] != was
	}
	// Observe the old admissions in the same reconcile that first makes the
	// direct address available. The next Caddy load can retire them at once.
	if changedStamp {
		k.legacy, err = k.reconcileLegacy(ctx, targets)
		if err != nil {
			return err
		}
	}
	for address, ports := range k.ports {
		if !staying[address] {
			delete(k.ports, address)
			if err := k.save(true); err != nil {
				k.ports[address] = ports
				return err
			}
		}
	}
	k.markRanges, k.blocked = prefixStrings(wanted), nil
	if err := k.installFence(ctx, targets, held); err != nil {
		return err
	}
	if len(reserved) == 0 {
		return k.save(false)
	}
	return nil
}

type stampCheckpoint struct {
	Version    int
	Boot       string
	Applied    map[string]Stamp
	Pending    map[string]Stamp
	Ranges     map[netip.Prefix]bool
	Priorities map[netip.Prefix]int
	Ports      map[string][]uint32
	Legacy     map[string][]legacyPath
}

func (k *Kernel) syncStamp(ctx context.Context, t Target) error {
	address, old := netip.MustParseAddr(t.Address), k.stamps[t.Address]
	stamp, ns, err := inspectStamp(ctx, k.Client, t, old)
	if err != nil {
		if old.Container == "" {
			return err
		}
		c, inspectErr := k.Client.InspectContainer(ctx, old.Container)
		if docker.IsNotFound(inspectErr) || inspectErr == nil && !c.State.Running {
			if removeErr := removeStamp(ctx, k.Client, t.Address, old); removeErr != nil {
				return errors.Join(err, removeErr)
			}
			delete(k.stamps, t.Address)
			if saveErr := k.save(true); saveErr != nil {
				k.stamps[t.Address] = old
				return errors.Join(err, saveErr)
			}
		}
		return err
	}
	defer ns.Close()
	if err := checkStamp(address, stamp, old, ns); err != nil {
		return err
	}
	if stamp == old {
		return ensureStamp(address, stamp, ns)
	}
	if old.Namespace == stamp.Namespace && old.Device == stamp.Device && old.Bridge != stamp.Bridge {
		open, err := openConnections(ctx, k.Client, Target{Address: t.Address}, old, nil)
		if err != nil {
			return err
		}
		if open.count > 0 {
			return nil // established traffic still uses the old bridge
		}
	}
	k.pending[t.Address] = stamp
	if err := k.save(true); err != nil {
		delete(k.pending, t.Address)
		return err
	}
	if err := removeStamp(ctx, k.Client, t.Address, old); err != nil {
		return err
	}
	if err := ensureStamp(address, stamp, ns); err != nil {
		return errors.Join(err, removeStamp(ctx, k.Client, t.Address, stamp))
	}
	return k.commitStamp(t.Address, old, stamp)
}

// Keep the pending journal entry until an applied record has reached disk.
func (k *Kernel) commitStamp(address string, old, next Stamp) error {
	k.stamps[address] = next
	history := k.history[address]
	if old.Namespace != next.Namespace || old.Device != next.Device {
		delete(k.history, address)
	}
	delete(k.pending, address)
	if err := k.save(true); err != nil {
		if old.Container == "" {
			delete(k.stamps, address)
		} else {
			k.stamps[address] = old
		}
		if history != nil {
			k.history[address] = history
		}
		k.pending[address] = next
		return err
	}
	return nil
}

func (k *Kernel) save(active bool) error {
	if !active {
		if err := os.Remove(k.checkpoint()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		k.owned = false
		return nil
	}
	raw, err := json.Marshal(stampCheckpoint{Version: 1, Boot: k.boot, Applied: k.stamps, Pending: k.pending, Ranges: k.allocated, Priorities: k.priorities, Ports: k.ports, Legacy: k.history})
	if err != nil {
		return err
	}
	if err := writeCheckpoint(k.checkpoint(), raw); err != nil {
		return err
	}
	k.owned = true
	return nil
}

func writeCheckpoint(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".fleet-state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(raw)
	if err := errors.Join(writeErr, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

type fenceCheckpoint struct {
	Script, Witness, Hash string
}

func (k *Kernel) fenceCheckpoint() string {
	return filepath.Join(k.Dir, "fleet-fence.json")
}

func (k *Kernel) installFence(ctx context.Context, targets []Target, held []string) error {
	const table = "inet dockwell_fleet"
	var elements []string
	for i := range targets {
		t := &targets[i]
		if !t.Draining {
			continue
		}
		a, err := netip.ParseAddr(t.Address)
		if err != nil || !a.Is4() || !a.IsPrivate() {
			return errors.New("the drain has no private IPv4 address")
		}
		for _, p := range t.Ports {
			if p == 0 || p > 65535 {
				return errors.New("the drain has no valid application port")
			}
			elements = append(elements, fmt.Sprintf("%s . %d", a, p))
		}
	}
	after := fmt.Sprintf("table %s {}\ndelete table %s\n", table, table)
	active := len(targets)+len(held)+len(k.markRanges) > 0
	if active {
		base := fenceRules("dockwell_fleet", elements, held)
		after += k.renderRoutingAndLegacy(base)
	}
	if after == k.fence && (!active || k.fenceHash != "" && k.readFence(ctx) == k.fenceHash) {
		return nil
	}
	k.fenceHash, k.fenceWitness = "", ""
	installed := after
	if active {
		// A restored table gets a new witness even if its rules are identical.
		var witness [16]byte
		rand.Read(witness[:])
		k.fenceWitness = hex.EncodeToString(witness[:])
		installed = strings.ReplaceAll(installed, "reject with tcp reset\n", "reject with tcp reset comment \""+k.fenceWitness+"\"\n")
	}
	result, err := k.Tools.Run(ctx, nftables.Tool, 10*time.Second, []byte(installed), "-f", "-")
	if err != nil || result.Code != 0 {
		return fmt.Errorf("the kernel did not install the fleet drain fence: %w. Check nftables", errors.Join(err, errors.New(result.Errs)))
	}
	k.fence = after
	if active {
		hash := k.readFence(ctx)
		if hash == "" {
			return errors.New("the fleet firewall could not be read back. Check nftables and retry")
		}
		raw, err := json.Marshal(fenceCheckpoint{Script: after, Witness: k.fenceWitness, Hash: hash})
		if err != nil {
			return err
		}
		if err := writeCheckpoint(k.fenceCheckpoint(), raw); err != nil {
			return err
		}
		k.fenceHash = hash
		return nil
	}
	if err := os.Remove(k.fenceCheckpoint()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func (k *Kernel) readFence(ctx context.Context) string {
	result, err := k.Tools.Run(ctx, nftables.Tool, 2*time.Second, nil, "-j", "-a", "list", "table", "inet", "dockwell_fleet")
	if err != nil || result.Code != 0 || k.fenceWitness == "" || !bytes.Contains(result.Out, []byte(k.fenceWitness)) {
		return ""
	}
	sum := sha256.Sum256(result.Out)
	return hex.EncodeToString(sum[:])
}

func fenceRules(table string, elements, held []string) string {
	var script strings.Builder
	fmt.Fprintf(&script, "table inet %s {\n", table)
	script.WriteString("set draining { type ipv4_addr . inet_service;\n")
	if len(elements) > 0 {
		fmt.Fprintf(&script, "elements = { %s }\n", strings.Join(elements, ", "))
	}
	script.WriteString("}\nset withdrawn { type ipv4_addr;\n")
	if len(held) > 0 {
		fmt.Fprintf(&script, "elements = { %s }\n", strings.Join(held, ", "))
	}
	script.WriteString("}\n")
	for _, hook := range []string{"forward", "output"} {
		fmt.Fprintf(&script, "chain %s { type filter hook %s priority filter - 1; policy accept;\n", hook, hook)
		script.WriteString("ct state new ip daddr . tcp dport @draining reject with tcp reset\n")
		script.WriteString("ct state new ip daddr @withdrawn meta l4proto tcp reject with tcp reset\n}\n")
	}
	script.WriteString("}\n")
	return script.String()
}

// Status checks target connections afresh, including after a previous zero.
func (k *Kernel) Status(ctx context.Context, targets []Target) ([]Status, error) {
	if k == nil || len(targets) == 0 {
		return nil, nil
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []Status
	for i := range targets {
		target := targets[i]
		stamp, stamped := k.stamps[target.Address]
		problem := cmp.Or(k.rangeProblem, k.issues[target.Address])
		status := Status{Target: target, Stamped: stamped && problem == "", Problem: problem}
		if k.rangeProblem != "" && len(k.rangeConflicts) > 0 {
			status.Reason = dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_RANGE_CONFLICT
			status.Conflict = conflictFor(k.rangeConflicts, target.Address)
		} else if networks, ok := k.bridgeless[target.Address]; ok && k.rangeProblem == "" {
			status.Reason, status.Networks = dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_NO_BRIDGE, networks
		}
		if target.Draining {
			status.Target.Draining = false
			proof := k.fenceHash
			if !status.Stamped || proof == "" || k.readFence(ctx) != proof || !k.fencesTarget(target) {
				if status.Problem == "" {
					status.Problem, status.Reason = problemFenceUnverified, dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_FENCE_UNVERIFIED
				}
				out = append(out, status)
				continue
			}
			aliases, err := k.drainAliases(ctx, target, stamp)
			needsProxy := slices.ContainsFunc(aliases, func(p legacyPath) bool { return !p.Peer.IsValid() })
			if err != nil || !slices.Equal(aliases, k.legacy[target.Address]) || needsProxy && k.proxy == "" {
				status.Problem, status.Reason = problemEndpointsChanged, dockwellv1.FleetAddressReason_FLEET_ADDRESS_REASON_ENDPOINTS_CHANGED
				out = append(out, status)
				continue
			}
			isLegacy, err := k.legacySocketMatcher(ctx, target)
			if err != nil {
				return nil, err
			}
			open, err := openConnections(ctx, k.Client, target, stamp, isLegacy)
			if err != nil {
				return nil, err
			}
			status.Open, status.PeerAddresses = open.count, open.peers
			aliases, err = k.drainAliases(ctx, target, stamp)
			if err == nil && slices.Equal(aliases, k.legacy[target.Address]) && k.readFence(ctx) == proof {
				status.Target.Draining, status.Fence = true, proof
			}
		}
		out = append(out, status)
	}
	return out, nil
}

func (k *Kernel) fencesTarget(target Target) bool {
	if len(target.Ports) == 0 {
		return false
	}
	_, elements, _ := strings.Cut(k.fence, "elements = { ")
	elements, _, _ = strings.Cut(elements, " }")
	installed := strings.Split(elements, ", ")
	for _, port := range target.Ports {
		if !slices.Contains(installed, fmt.Sprintf("%s . %d", target.Address, port)) {
			return false
		}
	}
	return true
}
