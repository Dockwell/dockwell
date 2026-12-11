// SPDX-License-Identifier: AGPL-3.0-only

// Package mesh keeps the last reviewed peer set on the server and applies it
// through Linux WireGuard and nftables.
package mesh

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.zx2c4.com/wireguard/wgctrl/wgtypes"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/netguard"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/seal"
)

const (
	labelScope  = docker.LabelMeshScope
	labelSubnet = docker.LabelMeshSubnet
	keyPurpose  = "fleet mesh WireGuard private key"
)

// Manager reconciles the agent's private network and keeps its key on disk.
type Manager struct {
	Dir    string
	Tools  *hosttool.Runner
	Docker *docker.Client

	// Fake only runs in the end-to-end fixture. It never changes host networking.
	Fake bool
	// IngressCgroup says the ingress proxy's cgroup v2 path, which alone of this
	// server's processes may send on a fleet ingress path, beside the agent's own
	// (ADR 0120). Nil, or empty, opens the paths to neither.
	IngressCgroup func(ctx context.Context) string
	// AgentCgroup is the cgroup v2 path the agent's probes are sent from, as /proc
	// says it. Empty reads the agent's own; a test sets another process's.
	AgentCgroup string
	// IngressLoaded hears that mesh rules loaded, so the proxy lists again what they
	// let it reach. It mustn't block.
	IngressLoaded func()
	// Log reports path trial timings and recovery proof failures. Nil drops them.
	Log *slog.Logger
	// loaded are the cgroups the rules that are loaded resolved, nil while none are.
	loaded         atomic.Pointer[ingressSockets]
	inspected      atomic.Bool
	lastLocal      []network
	mu             sync.Mutex           // Acquire after defaultMu and before the shadow tunnel's mutex.
	desired        *agentv1.MeshDesired // Replace the policy under mu. Probes read it after unlocking, so never edit it in place.
	key            wgtypes.Key
	probeProblem   string
	probed         bool
	running        bool
	volumeSource   volumePath
	volumePull     volumePath
	lastFirewall   string
	firewallHash   [32]byte
	guard          guardKind
	bpfGuard       *bpfGuard
	bpfProbe       *bpfProbeVerdict
	lastProbe      time.Time
	retryAt        time.Time
	retryDelay     time.Duration
	probeRoutes    []string
	applied        []byte
	changed        chan struct{}
	defaultMu      sync.Mutex
	dns            meshDNS
	dnsRetry       bool
	dnsRules       string
	dnsFailures    map[string]uint8
	dnsProbeCancel context.CancelFunc
	dnsLoopback    map[network]bool
	dnsProblem     string
	dnsBlocked     bool
	nextKey        wgtypes.Key
	keys           publicKeys
	nextKeys       publicKeys
	buildPaths     map[buildPath]int
	buildDirty     bool
	endpoints      map[string]endpointReservation
	// bridgesChanged takes in a bridge a fleet range move made, or nil after one
	// that went or was put back: nil refreshes the firewall, routes and DNS, which
	// a test leaves as they are.
	bridgesChanged func(context.Context, *docker.NetworkCreate) error
	// upkeep stands in for Maintain's repair and DNS probes on each tick, which a
	// test leaves out; nil runs them.
	upkeep         func(context.Context)
	pathResults    []*agentv1.MeshPathProbeResult
	pathReceipts   []*agentv1.MeshPathReceipt
	transportRetry *agentv1.MeshDesired
	stopRetry      *string

	trialID        string
	trialPassed    bool
	trialDrops     []trialSource
	trialDropUntil time.Time
	echoPolicy     []byte
	recentEchoes   map[string]time.Time

	// shadow is the open recovery proof (#1031), and steering the probe
	// table elements it refreshes, for a probe table reload to carry.
	shadow   *shadowProof
	steering atomic.Pointer[string]
	// inconclusiveLease failed for a reason that says nothing about its
	// candidate; shadowSteerable says the probe table carries the shadow sets.
	inconclusiveLease string
	shadowSteerable   atomic.Bool

	// keySet is when this agent last asked WireGuard for a new private key
	// on the mesh interface, which drops every session on it (#1086). Zero
	// after a restart.
	keySet time.Time
	// configureWireGuard stands in for configureKernelKeyed in a test; nil
	// runs it.
	configureWireGuard func(desired, previous *agentv1.MeshDesired, key *wgtypes.Key) (time.Time, error)

	// Port paths of links whose database runs on another server (ADR 0134): what
	// the agent knows of the containers on their bridges, the paths as last
	// loaded, with their binding and sets, and a nudge for a read and a check.
	ports     portBook
	portCache portCache
	portPaths []portPath
	portBind  portBinding
	portSets  map[string][]netip.Addr
	portKick  chan struct{}
}

func (m *Manager) file(name string) string { return filepath.Join(m.Dir, name) }

func (m *Manager) readFile(name string) ([]byte, error) {
	root, err := os.OpenRoot(m.Dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	return root.ReadFile(name)
}

func (m *Manager) loadKey() error {
	if m.key != (wgtypes.Key{}) {
		return nil
	}
	key, err := m.loadOrMakeKey("private.sealed")
	if err == nil {
		m.key = key
	}
	return err
}

func (m *Manager) loadOrMakeKey(file string) (wgtypes.Key, error) {
	sealed, err := m.readFile(file)
	switch {
	case err == nil:
		sealer, err := seal.Load(m.file("seal"))
		if err != nil {
			return wgtypes.Key{}, err
		}
		raw, err := sealer.Open(keyPurpose, sealed)
		if err != nil {
			return wgtypes.Key{}, err
		}
		defer clear(raw)
		return wgtypes.NewKey(raw)
	case !errors.Is(err, os.ErrNotExist):
		return wgtypes.Key{}, err
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return wgtypes.Key{}, err
	}
	key, err := wgtypes.GeneratePrivateKey()
	if err != nil {
		return wgtypes.Key{}, err
	}
	if err := m.saveKey(file, key); err != nil {
		clear(key[:])
		return wgtypes.Key{}, err
	}
	return key, nil
}

func (m *Manager) saveKey(file string, key wgtypes.Key) error {
	sealer, err := seal.LoadOrCreate(m.file("seal"))
	if err != nil {
		return err
	}
	return writeFile(m.file(file), sealer.Seal(keyPurpose, key[:]))
}

func (m *Manager) stageKey() error {
	if m.nextKey != (wgtypes.Key{}) {
		return nil
	}
	const staged = "next.sealed"
	key, err := m.loadOrMakeKey(staged)
	if err != nil {
		return err
	}
	if key == m.key {
		// A power loss after committing the new active key can leave a
		// copy in the staging slot. Replace it with the next candidate.
		key, err = wgtypes.GeneratePrivateKey()
		if err != nil {
			return err
		}
		if err := m.saveKey(staged, key); err != nil {
			clear(key[:])
			return err
		}
	}
	m.nextKey = key
	return nil
}

// publicKeys are what a private key advertises: its WireGuard public key and
// its relay key's. A report every 15 s carries them, and each takes an X25519
// multiplication, so they're derived once for each private key (#996).
type publicKeys struct {
	of              [sha256.Size]byte // the SHA-256 of the private key they're of
	public, transit wgtypes.Key
}

func (p *publicKeys) derive(private *wgtypes.Key) (public, transit wgtypes.Key) {
	if sum := sha256.Sum256(private[:]); sum != p.of {
		relay := transitKey(private)
		p.public, p.transit = private.PublicKey(), relay.PublicKey()
		clear(relay[:])
		p.of = sum
	}
	return p.public, p.transit
}

func (m *Manager) selectKey(approved []byte) error {
	if err := m.loadKey(); err != nil {
		return err
	}
	current := m.key.PublicKey()
	if bytes.Equal(current[:], approved) {
		return nil
	}
	if err := m.stageKey(); err != nil {
		return err
	}
	next := m.nextKey.PublicKey()
	if !bytes.Equal(next[:], approved) {
		return errors.New("the server's WireGuard key has changed. Review the mesh plan again")
	}
	if err := m.saveKey("private.sealed", m.nextKey); err != nil {
		return err
	}
	clear(m.key[:])
	m.key = m.nextKey
	clear(m.nextKey[:])
	return nil
}

func writeFile(path string, data []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".mesh-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	err = errors.Join(writeErr, f.Sync(), f.Close())
	if err != nil {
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

// Restore reinstates the last desired state even before the control plane connects.
func (m *Manager) Restore(ctx context.Context) error {
	var cleanup error
	if !m.Fake && m.Tools != nil {
		if _, ok := m.Tools.Find(nftables.Tool); ok {
			if err := m.deletePathRules(ctx); err != nil {
				cleanup = fmt.Errorf("can't clear abandoned mesh probe rules: %w", err)
			}
			if err := clearShadowConntrack(); err != nil {
				cleanup = errors.Join(cleanup, err)
			}
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	body, err := m.readFile("desired.pb")
	if errors.Is(err, os.ErrNotExist) {
		m.inspected.Store(true)
		if !m.Fake {
			cleanup = errors.Join(cleanup, reapIdleBPFGuard())
		}
		return cleanup
	}
	if err != nil {
		return errors.Join(cleanup, err)
	}
	var desired agentv1.MeshDesired
	if err := proto.Unmarshal(body, &desired); err != nil {
		return errors.Join(cleanup, err)
	}
	_ = os.Remove(m.file("transport.pb"))
	settled := settledPolicy(&desired, time.Now())
	if settled.GetPathLease().GetId() != "" {
		// The working policy survives a restart. A new trial starts with a new
		// controller delivery, after stale resources have been removed.
		settled = settled.GetPathLease().GetSettled()
	}
	var previous *agentv1.MeshDesired
	if settled != &desired {
		previous = trialIngress(&desired)
		body, err := proto.Marshal(settled)
		if err == nil {
			err = writeFile(m.file("desired.pb"), body)
		}
		cleanup = errors.Join(cleanup, err)
	}
	applyErr := m.apply(ctx, settled, previous, false)
	if !m.Fake && settled.GetListenPort() == 0 {
		cleanup = errors.Join(cleanup, reapIdleBPFGuard())
	}
	if applyErr == nil {
		m.inspected.Store(true)
	}
	return errors.Join(cleanup, applyErr)
}

// A path-only policy preserves the inner identity, peers and firewall
// permissions. Finish applying it even if its control stream closes mid-call.
func sameInnerPolicy(a, b *agentv1.MeshDesired) bool {
	if a.GetListenPort() == 0 || b.GetListenPort() == 0 || len(a.GetPeers()) != len(b.GetPeers()) {
		return false
	}
	strip := func(d *agentv1.MeshDesired) *agentv1.MeshDesired {
		d = proto.CloneOf(d)
		d.PathMtu, d.Generation, d.Transit, d.DnsRecords, d.PathLease = 0, 0, nil, nil, nil
		for _, peer := range d.GetPeers() {
			peer.Endpoint, peer.OuterAddress, peer.KeepAlive, peer.Roaming = "", "", false, false
			peer.PinEndpoint = false
			peer.AlternateOuterAddresses, peer.RouteMtu = nil, 0
		}
		return d
	}
	return proto.Equal(strip(a), strip(b))
}

// Apply checkpoints the full peer set and then converges the local data plane.
func (m *Manager) Apply(ctx context.Context, desired *agentv1.MeshDesired) error {
	desired = settledPolicy(desired, time.Now())
	if desired.GetPathProbes() != nil {
		desired = proto.CloneOf(desired)
		desired.PathProbes = nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if desired.GetProbe() {
		m.probe(ctx)
		return nil
	}
	if desired.GetPathLease().GetShadow() {
		return m.applyShadowLease(ctx, desired)
	}
	m.closeShadowLocked()
	if desired.GetPathLease().GetTrialStart() {
		return m.applyPathTrial(ctx, desired)
	}
	if lease := desired.GetPathLease(); lease.GetId() != "" && lease.GetId() == m.trialID {
		desired = lease.GetSettled()
	}
	if !m.probed && desired.GetListenPort() == 0 && desired.GetGeneration() == 0 {
		return nil
	}
	if time.Now().Before(m.retryAt) && proto.Equal(m.desired, desired) {
		return nil // a repeated control-plane message must respect the retry delay
	}
	if m.running && proto.Equal(m.desired, desired) {
		return nil
	}
	if lease := desired.GetPathLease(); m.running && lease.GetId() != "" {
		settled := lease.GetSettled()
		// Production revocations take effect even if the optional transport
		// cannot be prepared. A failed prepare can then only restore that policy.
		if !sameInnerPolicy(m.desired, settled) || !transportAuthorityContinues(m.desired, settled) {
			if err := m.applyPolicy(ctx, settled); err != nil {
				return err
			}
		}
	}
	return m.applyPolicy(ctx, desired)
}

func (m *Manager) applyPolicy(ctx context.Context, desired *agentv1.MeshDesired) error {
	if m.running && proto.Equal(m.desired, desired) {
		return nil
	}

	if m.running && sameInnerPolicy(m.desired, desired) && !sameExceptDNS(m.desired, desired) &&
		transportAuthorityContinues(m.desired, desired) &&
		(desired.GetPathLease() != nil || m.desired.GetPathLease() != nil || proto.Equal(m.desired.GetTransit(), desired.GetTransit())) {
		return m.applyTransport(ctx, desired)
	}

	body, err := proto.Marshal(desired)
	if err != nil {
		return err
	}
	err = os.MkdirAll(m.Dir, 0o700)
	if err == nil {
		err = writeFile(m.file("desired.pb"), body)
	}
	if err != nil {
		// Do not leave removed peers live if the checkpoint couldn't be saved.
		block := m.desired.GetContainerBlock()
		if unlinkErr := os.Remove(m.file("desired.pb")); unlinkErr != nil && !errors.Is(unlinkErr, os.ErrNotExist) {
			err = errors.Join(err, unlinkErr)
		}
		m.cancelDNSProbe()
		m.desired, m.running, m.applied = nil, false, nil
		m.dns.install(nil)
		m.resetRetry()
		if !m.Fake {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			err = errors.Join(err, m.stop(cleanup, block))
		}
		return err
	}
	if m.running && sameExceptDNS(m.desired, desired) {
		m.cancelDNSProbe()
		m.desired = desired
		m.dns.install(desired.GetDnsRecords())
		m.applied = fleet.PolicyDigest(desired)
		return nil
	}
	return m.apply(ctx, desired, nil, true)
}

// applyTransport keeps all inner admissions and interfaces live on failure.
// The durable policy advances only after the kernel accepts the path changes.
func (m *Manager) applyTransport(ctx context.Context, desired *agentv1.MeshDesired) error {
	if m.Fake {
		return m.updateTransport(ctx, desired, func(context.Context) error { return nil })
	}
	previous := m.desired
	var release func(context.Context) error
	return m.updateTransport(ctx, desired, func(local context.Context) error {
		if m.desired == previous {
			var cleanupErr error
			if release != nil {
				cleanupErr = release(local)
				release = nil
			}
			return errors.Join(cleanupErr, m.startFrom(local, desired))
		}
		return m.installFrom(local, previous, &release)
	})
}

func (m *Manager) updateTransport(ctx context.Context, desired *agentv1.MeshDesired, install func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	previous := m.desired
	body, err := proto.Marshal(desired)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return err
	}
	stage := m.file("transport.pb")
	if err := writeFile(stage, body); err != nil {
		return err
	}
	defer func() { _ = os.Remove(stage) }()
	m.cancelDNSProbe()
	m.desired = desired
	err = install(ctx)
	if err == nil {
		err = os.Rename(stage, m.file("desired.pb"))
	}
	if err != nil {
		m.desired = previous
		restore, stop := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer stop()
		revertErr := install(restore)
		if revertErr != nil {
			m.transportRetry = desired
		} else {
			m.transportRetry = nil
		}
		return errors.Join(err, revertErr)
	}
	m.transportRetry = nil
	m.desired, m.applied = desired, fleet.PolicyDigest(desired)
	m.dns.install(desired.GetDnsRecords())
	return nil
}

// Forget tears down the peer plane while leaving each container's local NAT.
func (m *Manager) Forget(ctx context.Context) error {
	stopErr := m.Apply(ctx, &agentv1.MeshDesired{})
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.key[:])
	clear(m.nextKey[:])
	m.keys, m.nextKeys = publicKeys{}, publicKeys{}
	m.probed = false
	m.lastProbe = time.Time{}
	for _, file := range []string{"private.sealed", "next.sealed"} {
		if err := os.Remove(m.file(file)); err != nil && !errors.Is(err, os.ErrNotExist) {
			stopErr = errors.Join(stopErr, err)
		}
	}
	return stopErr
}

func (m *Manager) probe(ctx context.Context) {
	m.probed = true
	if time.Since(m.lastProbe) < 5*time.Minute {
		return
	}
	m.lastProbe = time.Now()
	m.probeProblem = ""
	m.probeRoutes = nil
	if !m.Fake {
		m.probeProblem = m.checkCapabilities(ctx)
		if m.probeProblem != "" {
			return
		}
		routes, err := occupied()
		if err != nil {
			m.probeProblem = "the agent couldn't read private IPv4 routes to check for overlap. Give the agent network administration access"
			return
		}
		m.probeRoutes = routes
		if len(m.probeRoutes) > 512 {
			m.probeRoutes = nil
			m.probeProblem = "more than 512 private routes remain, so Dockwell can't verify the mesh ranges. Summarize private routes and try again"
			return
		}
	}
	if err := m.loadKey(); err != nil {
		m.probeProblem = "the agent can't prepare its WireGuard key. Check the agent's data folder and try again"
	}
}

func (m *Manager) checkCapabilities(ctx context.Context) string {
	if err := m.checkDocker(ctx); err != nil {
		return err.Error()
	}
	if err := probeKernel(); err != nil {
		return "the kernel can't create a WireGuard interface. Enable WireGuard and give the agent network administration access"
	}
	if _, err := ownedLink(); err != nil {
		socket, err := net.ListenUDP("udp", &net.UDPAddr{Port: fleet.Port})
		if err != nil {
			return "UDP port 51820 is in use, so WireGuard can't listen. Free the port on this server"
		}
		_ = socket.Close()
	}
	if raw, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err != nil || strings.TrimSpace(string(raw)) != "1" {
		return "IPv4 forwarding is off, so Docker bridges can't route. Check for a sysctl override of net.ipv4.ip_forward"
	}
	if err := m.runNft(ctx, firewall(nil, nil, false, ingressSockets{}, nil), true); err != nil {
		return "the agent can't load the mesh firewall. Install nftables and give the agent network administration access"
	}
	if err := m.checkChain(ctx, iptables, "filter", "DOCKER-USER"); err != nil {
		return "Docker's iptables forwarding chain is unavailable, so this server can't route mesh bridges. Use Docker's iptables firewall backend"
	}
	guard, err := m.checkGuard(ctx)
	if err != nil {
		if m.Log != nil {
			m.Log.WarnContext(ctx, "can't prepare the mesh firewall guard", "error", err)
		}
		return guardReason(err)
	}
	if !m.running || m.guard == guardNone {
		m.guard = guard
	}
	return ""
}

func (m *Manager) checkDocker(ctx context.Context) error {
	if m.Docker == nil || m.Docker.Ping(ctx) != nil {
		return errors.New("the Docker Engine did not answer, so this server can't route mesh bridges. Start Docker Engine")
	}
	_, engine := m.Docker.Version()
	if !m.Docker.AdvertisesAPI("1.50") {
		return fmt.Errorf("the Docker Engine %s can't route protected mesh bridges, so this server can't join. Update Docker Engine to 28.2.0 or later", engine)
	}
	info, err := m.Docker.Info(ctx)
	switch {
	case err != nil:
		return errors.New("the Docker Engine did not report its settings. Check Docker Engine and try again")
	case info.Rootless():
		return errors.New("the Docker Engine is rootless, so the agent can't route its bridges. Use a system Docker Engine for the mesh")
	}
	return nil
}

func (m *Manager) apply(ctx context.Context, desired, previous *agentv1.MeshDesired, release bool) error {
	m.cancelDNSProbe()
	previousBlock := m.desired.GetContainerBlock()
	if !proto.Equal(m.desired, desired) {
		m.transportRetry = nil
		m.resetRetry()
		m.dnsFailures = nil
		m.dns.reach.Store(nil)
	}
	m.desired = desired
	refuseMesh(desired)
	var reverse []netip.Prefix
	for _, raw := range []string{desired.GetOverlayRange(), desired.GetContainerPool()} {
		if prefix, err := netip.ParsePrefix(raw); err == nil && prefix.Addr().Is4() {
			reverse = append(reverse, prefix)
		}
	}
	m.dns.reverse.Store(&reverse)
	m.dns.install(nil)
	m.probed = true
	m.running = false
	m.applied = nil
	m.probeProblem = ""
	if m.Fake {
		m.running = desired.GetListenPort() > 0
		if m.running {
			var err error
			if len(desired.GetPublicKey()) == 0 {
				err = m.loadKey()
			} else {
				err = m.selectKey(desired.GetPublicKey())
			}
			if err != nil {
				return err
			}
		}
		m.applied = fleet.PolicyDigest(desired)
		return nil
	}
	if desired.GetListenPort() == 0 {
		if err := m.stop(ctx, previousBlock); err != nil {
			return err
		}
		_ = m.refreshDNS(ctx)
	} else if err := m.startFrom(ctx, previous); err != nil {
		m.startFailed(time.Now(), err)
		return errors.Join(err, pauseMesh())
	} else {
		m.stopRetry = nil
		m.resetRetry()
		m.running = true
		// A DNS listener failure leaves the mesh and its ingress paths live.
		_ = m.refreshDNS(ctx)
		m.dns.install(desired.GetDnsRecords())
	}
	if release {
		if err := m.reclaim(ctx, desired); err != nil {
			m.probeProblem = "the agent couldn't release an unused mesh subnet. Check that Docker is running and the bridge can be removed"
			return err
		}
	}
	m.applied = fleet.PolicyDigest(desired)
	return nil
}

func (m *Manager) start(ctx context.Context) error {
	return m.startFrom(ctx, nil)
}

func (m *Manager) startFrom(ctx context.Context, previous *agentv1.MeshDesired) error {
	return m.installFrom(ctx, previous, nil)
}

func (m *Manager) installFrom(ctx context.Context, previous *agentv1.MeshDesired, releaseOnCheckpointFailure *func(context.Context) error) (err error) {
	if m.desired.GetListenPort() != fleet.Port {
		return errors.New("unexpected mesh UDP port")
	}
	if err := m.checkDocker(ctx); err != nil {
		return err
	}
	knownKey := m.key != (wgtypes.Key{})
	if knownKey {
		if err := m.restoreGuardAliases(); err != nil {
			return err
		}
	}
	if err := m.selectKey(m.desired.GetPublicKey()); err != nil {
		return err
	}
	if !knownKey {
		if err := m.restoreGuardAliases(); err != nil {
			return err
		}
	}
	if m.desired.GetTransit() != nil {
		created, reserveErr := reserveTransit()
		if reserveErr != nil {
			return reserveErr
		}
		if created {
			oldScript, oldSockets := m.lastFirewall, m.loaded.Load()
			release := func(local context.Context) error {
				if err := pauseTransit(); err != nil {
					return err
				}
				var firewallErr error
				if m.lastFirewall != oldScript {
					if oldSockets != nil {
						firewallErr = m.loadFirewall(local, previous, oldScript, m.dnsRules, *oldSockets)
					} else {
						firewallErr = m.runNft(local, "table "+table+" {}\ndelete table "+table+"\n", false)
						if firewallErr == nil {
							m.lastFirewall, m.firewallHash = "", [32]byte{}
							m.loaded.Store(nil)
						}
					}
				}
				m.forgetTransitDrops()
				if firewallErr != nil {
					m.loaded.Store(nil)
					return firewallErr
				}
				return m.releaseTransit(local)
			}
			defer func() {
				if err == nil {
					if releaseOnCheckpointFailure != nil {
						*releaseOnCheckpointFailure = release
					}
					return
				}
				local, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				defer cancel()
				err = errors.Join(err, release(local))
			}()
		}
	}
	if err := m.installGuard(ctx); err != nil {
		return err
	}
	// The rules and WireGuard must use the same policy even if the lease expires
	// during installation. Maintenance withdraws both after expiry.
	local, err := m.localNetworks(ctx)
	if err != nil {
		return err
	}
	if err := m.applyFirewallFor(ctx, m.desired, local, false, m.dnsRules); err != nil {
		return err
	}
	if err := m.setRule(ctx, iptables, dockerForwardRule(), true); err != nil {
		return fmt.Errorf("can't install Docker's DOCKER-USER mesh rule: %w", err)
	}
	if m.desired.GetTransit() != nil {
		if err := m.setRule(ctx, iptables, interfaceForwardRule(fleet.TransitInterface), true); err != nil {
			return fmt.Errorf("can't configure Docker's relay forwarding rule: %w", err)
		}
	}
	for _, rule := range previousDockerRules(m.desired.GetContainerBlock()) {
		if err := m.setRule(ctx, iptables, rule, false); err != nil {
			return err
		}
	}
	if m.desired.GetTransit() == nil {
		m.forgetTransitDrops()
		if err := m.releaseTransit(ctx); err != nil {
			return err
		}
	}
	return m.configureKernel(m.desired, previous)
}

// configureKernel applies desired to WireGuard with this agent's key, and
// notes when it asked for a new key, even if the rest failed. Under mu.
func (m *Manager) configureKernel(desired, previous *agentv1.MeshDesired) error {
	configure := m.configureWireGuard
	if configure == nil {
		configure = configureKernelKeyed
	}
	keySet, err := configure(desired, previous, &m.key)
	if !keySet.IsZero() {
		m.keySet = keySet
	}
	return err
}

// firstEchoHold says whether a sample's echoes may hold (#1086): for an
// in-step sample, when this agent last asked for a new key, and nil
// otherwise, which sends every echo at once. Under mu.
func (m *Manager) firstEchoHold(echo sampleEcho) *time.Time {
	if echo != echoInStep {
		return nil
	}
	keySet := m.keySet
	return &keySet
}

func (m *Manager) runNft(ctx context.Context, script string, check bool) error {
	if m.Tools == nil {
		return errors.New("no nftables runner is available")
	}
	args := []string{"-f", "-"}
	if check {
		args = append([]string{"-c"}, args...)
	}
	res, err := m.Tools.Run(ctx, nftables.Tool, 10*time.Second, []byte(script), args...)
	if err != nil {
		return err
	}
	if res.Code != 0 {
		return hosttool.Fail("nft", res)
	}
	return nil
}

func (m *Manager) updateFirewall(ctx context.Context) error {
	local, err := m.localNetworks(ctx)
	if err != nil {
		return err
	}
	return m.applyFirewall(ctx, local, false, m.dnsRules)
}

// applyFirewall loads the rules for the bridges here and the cgroups that may send
// on the ingress paths now. nft resolves each cgroup to its ID as it loads, so a
// cgroup made again under the same path, as when Docker restarts the proxy, needs
// the rules loaded again though their text is the same. A cgroup that's gone by
// the time nft looks fails the whole load; the rules then load without the paths
// out, rather than take the mesh down, and the next repair tries again.
func (m *Manager) applyFirewall(ctx context.Context, local []network, force bool, dns string) error {
	return m.applyFirewallFor(ctx, settledPolicy(m.desired, time.Now()), local, force, dns)
}

func (m *Manager) applyFirewallFor(ctx context.Context, policy *agentv1.MeshDesired, local []network, force bool, dns string) error {
	m.lastLocal = local
	sockets := m.ingressSockets(ctx)
	if m.approvesVolumePath(m.volumeSource) {
		sockets.volumeSource = m.volumeSource
	}
	if m.approvesVolumePath(m.volumePull) {
		sockets.volumePull = m.volumePull
	}
	builds := m.activeBuildPaths()
	ports := m.portRulesFor(policy, local)
	script := firewallWith(policy, local, true, sockets, builds, ports)
	if loaded := m.loaded.Load(); !force && script == m.lastFirewall && dns == m.dnsRules && loaded != nil && *loaded == sockets {
		if policy != nil && policy.GetTransit() == nil {
			return pauseTransit()
		}
		return nil
	}
	err := m.loadFirewall(ctx, policy, script, dns, sockets)
	if err == nil || len(sockets.matches()) == 0 {
		return err
	}
	if retry := m.loadFirewall(ctx, policy, firewallWith(policy, local, true, ingressSockets{}, builds, ports), dns, ingressSockets{}); retry != nil {
		return errors.Join(err, retry)
	}
	return nil
}

// IngressInspected reports whether startup has inspected the saved policy.
func (m *Manager) IngressInspected() bool {
	return m != nil && (m.Fake || m.inspected.Load() || m.IngressReady())
}

// IngressReady says this server's ingress proxy can reach a replica on another
// server now, given the replica's path is open: the rules loaded name the proxy's
// cgroup and the agent's, and the proxy's is still the one they resolved. While it
// isn't, the proxy lists no remote replicas (ADR 0120), since a probe the agent
// passes wouldn't mean the proxy could dial.
func (m *Manager) IngressReady() bool {
	if m == nil {
		return false
	}
	if m.Fake {
		return true
	}
	loaded := m.loaded.Load()
	if loaded == nil || !loaded.proxy.known() || !loaded.agent.known() {
		return false
	}
	return loaded.proxy.current() && loaded.agent.current()
}

// Reload restores the mesh rules alongside Dockwell's regular firewall.
func (m *Manager) Reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.Fake || m.lastFirewall == "" {
		return nil
	}
	if err := m.applyFirewall(ctx, m.lastLocal, true, m.dnsRules); err != nil {
		_ = pauseMesh()
		m.trialDrops = nil
		m.running = false
		m.applied = nil
		m.loaded.Store(nil)
		return err
	}
	return nil
}

// Report reads WireGuard counters and the routable Docker network inventory.
func (m *Manager) Report(ctx context.Context) *agentv1.MeshReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	report := m.sampleReportLocked(ctx, true, m.readReportLocked, probePeerEchoesContext)
	m.attachPathReportsLocked(report)
	return report
}

func (m *Manager) sampleReport(ctx context.Context, echo sampleEcho) *agentv1.MeshReport {
	m.mu.Lock()
	defer m.mu.Unlock()
	hold := m.firstEchoHold(echo)
	return m.sampleReportLocked(ctx, echo != noEcho, m.readReportLocked, func(ctx context.Context, desired *agentv1.MeshDesired, rows []*agentv1.MeshHandshake, full bool) {
		exchangePeerEchoes(ctx, desired, rows, full, hold)
	})
}

func (m *Manager) sampleReportLocked(ctx context.Context, echo bool,
	read func(context.Context) (*agentv1.MeshReport, *agentv1.MeshDesired),
	probe func(context.Context, *agentv1.MeshDesired, []*agentv1.MeshHandshake, bool),
) *agentv1.MeshReport {
	if ctx.Err() != nil {
		return nil
	}
	report, desired := read(ctx)
	if report == nil {
		return nil
	}
	if !echo {
		// Omitting peers from a progress report leaves liveness evidence intact.
		report.Peers = nil
	} else if desired != nil {
		probe(ctx, desired, report.GetPeers(), true)
		if ctx.Err() == nil {
			// A completed stream sample supersedes an overlapping DNS sample.
			m.cancelDNSProbe()
			m.rememberPeerProbes(desired, report.GetPeers())
		} else {
			report.Peers = nil
		}
	}
	return report
}

func (m *Manager) attachPathReports(report *agentv1.MeshReport) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.attachPathReportsLocked(report)
}

func (m *Manager) attachPathReportsLocked(report *agentv1.MeshReport) {
	if report == nil {
		return
	}
	report.PathResultsDelta = true
	if n := min(len(m.pathResults), fleet.ProbeBatchSize); n > 0 {
		report.PathResults = slices.Clone(m.pathResults[:n])
		clear(m.pathResults[:n])
		m.pathResults = m.pathResults[n:]
		if len(m.pathResults) != 0 {
			m.signalChange()
		}
	}
	if n := min(len(m.pathReceipts), fleet.ProbeBatchSize); n > 0 {
		report.PathReceipts = slices.Clone(m.pathReceipts[:n])
		clear(m.pathReceipts[:n])
		m.pathReceipts = m.pathReceipts[n:]
		if len(m.pathReceipts) != 0 {
			m.signalChange()
		}
	}
}

func (m *Manager) readReportLocked(ctx context.Context) (*agentv1.MeshReport, *agentv1.MeshDesired) {
	if !m.probed {
		return nil, nil
	}
	out := &agentv1.MeshReport{
		Unavailable: m.probeProblem, Running: m.running,
		Generation: m.desired.GetGeneration(), Applied: bytes.Clone(m.applied),
		DnsProblem:               m.dnsStatus(),
		SupportsPathProbes:       true,
		SupportsPathHandoff:      true,
		SupportsPaddedPathProbes: true,
	}
	if m.running {
		out.FirewallGuard = string(m.guard)
	}
	if m.trialPassed {
		out.TrialPassedLease = m.trialID
	} else {
		out.TrialFailedLease = m.trialID
	}
	m.shadowReport(out)
	if !m.Fake {
		out.TailscaleAddresses = tailscaleAddresses()
	}
	out.SupportsMeshTransitPairs = true
	out.SupportsMeshRestrictedPeers = true
	if m.key != (wgtypes.Key{}) {
		key, relayPublic := m.keys.derive(&m.key)
		out.PublicKey = key[:]
		out.TransitPublicKey = relayPublic[:]
		out.SupportsMeshTransit = true
		if m.stageKey() == nil {
			next, nextRelayPublic := m.nextKeys.derive(&m.nextKey)
			out.NextPublicKey = next[:]
			out.NextTransitPublicKey = nextRelayPublic[:]
		}
	}
	if m.Fake {
		if m.running {
			out.PortPaths = fakePortStates(m.desired)
			for _, p := range m.desired.GetPeers() {
				out.Peers = append(out.Peers, &agentv1.MeshHandshake{ServerId: p.GetServerId(), LastHandshakeUnix: time.Now().Unix(), ReceivedBytes: 128, SentBytes: 128, ProbePassed: true})
			}
		}
		return out, nil
	}
	if m.desired.GetListenPort() == 0 {
		out.Occupied = slices.Clone(m.probeRoutes)
	}
	leases, err := m.allocations()
	if err == nil {
		out.Allocations = advertisedAllocations(leases)
	}
	if !m.running {
		return out, nil
	}
	local, err := m.localNetworks(ctx)
	if err != nil {
		out.Unavailable = "Docker's networks couldn't be read. Check Docker and try again"
	} else {
		block, _ := netip.ParsePrefix(m.desired.GetContainerBlock())
		for _, n := range local {
			if block.Contains(n.subnet.Addr()) {
				out.Networks = append(out.Networks, &agentv1.MeshNetwork{Scope: n.scope, Subnet: n.subnet.String()})
			}
		}
	}
	out.PortPaths = m.ports.portStates(m.portPaths)
	out.Peers, err = readKernel(m.desired)
	if err != nil {
		out.Unavailable = "the WireGuard interface couldn't be read. Check that the mesh interface and its routes are present"
		return out, nil
	}
	return out, m.desired
}

func (m *Manager) localNetworks(ctx context.Context) ([]network, error) {
	if m.Docker == nil {
		return nil, nil
	}
	rows, err := m.Docker.ListCleanupNetworks(ctx, 1200)
	if err != nil {
		return nil, err
	}
	var out []network
	for i := range rows {
		n := &rows[i]
		scope := networkkind.EnvironmentOf(n.Labels[labelScope])
		nw, err := netip.ParsePrefix(n.Labels[labelSubnet])
		if scope == "" || err != nil || !nw.Addr().Is4() || nw != nw.Masked() || nw.Bits() != fleet.NetworkBits ||
			n.Driver != "bridge" || !docker.IsFullID(n.ID) ||
			!slices.ContainsFunc(n.IPAM.Config, func(p docker.IPAMConfig) bool { return p.Subnet == nw.String() }) {
			continue
		}
		out = append(out, network{name: n.Name, id: n.ID, scope: scope, bridge: "br-" + n.ID[:12], subnet: nw})
	}
	slices.SortFunc(out, func(a, b network) int { return a.subnet.Addr().Compare(b.subnet.Addr()) })
	return out, nil
}

// ConfigureNetwork allocates a subnet for a new automatic Dockwell bridge.
// Explicit pools and existing bridges retain their original settings.
func (m *Manager) ConfigureNetwork(ctx context.Context, req *docker.NetworkCreate, scope string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkExplicitPool(req); err != nil {
		return err
	}
	if !m.running || m.Fake || req.IPAM != nil || req.Internal || scope == "" ||
		req.Driver != "" && req.Driver != "bridge" || len(req.Options) != 0 {
		return nil
	}
	pool, err := m.allocate(ctx, req.Name)
	if err != nil {
		return err
	}
	m.leaseRequest(req, scope, pool)
	return nil
}

// leaseRequest makes req the private network's bridge for scope on pool: its
// lease's labels, its subnet, and the bridge options the mesh routes it with,
// over any options req has. Under mu.
func (m *Manager) leaseRequest(req *docker.NetworkCreate, scope string, pool netip.Prefix) {
	if req.Labels == nil {
		req.Labels = map[string]string{}
	}
	req.Labels[labelScope], req.Labels[labelSubnet] = networkkind.EnvironmentOf(scope), pool.String()
	req.IPAM = &docker.IPAM{Config: []docker.IPAMConfig{{Subnet: pool.String()}}}
	mtu := fleet.MTU
	if m.desired.GetPathMtu() == fleet.TailscaleMTU {
		mtu = fleet.TailscaleMTU
	}
	if req.Options == nil {
		req.Options = map[string]string{}
	}
	req.Options["com.docker.network.bridge.gateway_mode_ipv4"] = "nat"
	req.Options["com.docker.network.bridge.trusted_host_interfaces"] = fleet.Interface
	req.Options["com.docker.network.driver.mtu"] = strconv.Itoa(mtu)
}

func (m *Manager) checkExplicitPool(req *docker.NetworkCreate) error {
	if m.desired.GetListenPort() == 0 || req.IPAM == nil {
		return nil
	}
	overlay, pool, err := fleet.Ranges(m.desired.GetOverlayRange(), m.desired.GetContainerPool())
	if err != nil {
		return err
	}
	for _, entry := range req.IPAM.Config {
		if p, err := netip.ParsePrefix(entry.Subnet); err == nil && (overlay.Overlaps(p) || pool.Overlaps(p)) {
			return errors.New("this network overlaps the fleet mesh ranges. Choose a subnet outside the mesh")
		}
	}
	return nil
}

// NetworkCreated makes the routing policy effective before a workload joins.
func (m *Manager) NetworkCreated(ctx context.Context, req *docker.NetworkCreate) error {
	if req.Labels[labelScope] == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running || m.Fake {
		return nil
	}
	err := m.updateFirewall(ctx)
	m.signalChange()
	return err
}

// DefaultBridge returns the mesh bridge for an environment, creating it on first use.
func (m *Manager) DefaultBridge(ctx context.Context, scope string) (string, error) {
	m.defaultMu.Lock()
	defer m.defaultMu.Unlock()
	name := defaultBridgePrefix + scope
	req := &docker.NetworkCreate{Name: name, Driver: "bridge"}
	if err := m.ConfigureNetwork(ctx, req, scope); err != nil || req.IPAM == nil {
		return "", err
	}
	existing, err := m.Docker.NetworkNamed(ctx, name)
	switch {
	case err == nil:
		if networkkind.EnvironmentOf(existing.Labels[labelScope]) != networkkind.EnvironmentOf(scope) || existing.Labels[labelSubnet] != req.Labels[labelSubnet] {
			return "", errors.New("the mesh bridge name is in use by another Docker network. Free the name and try again")
		}
	case docker.IsNotFound(err):
		id, err := m.Docker.CreateNetwork(ctx, req)
		if err != nil {
			return "", err
		}
		if err := m.NetworkCreated(ctx, req); err != nil {
			return "", errors.Join(err, m.Docker.RemoveNetwork(ctx, id))
		}
	default:
		return "", err
	}
	return name, nil
}

// ContainerAddress returns an address on one of the environment's routed bridges.
func (m *Manager) ContainerAddress(ctx context.Context, scope string, c *docker.Container) (string, error) {
	local, err := m.localNetworks(ctx)
	if err != nil {
		return "", err
	}
	m.mu.Lock()
	block, _ := netip.ParsePrefix(m.desired.GetContainerBlock())
	m.mu.Unlock()
	for _, nw := range local {
		if nw.scope != networkkind.EnvironmentOf(scope) || !block.Contains(nw.subnet.Addr()) {
			continue
		}
		for _, ep := range c.NetworkSettings.Networks {
			if ep == nil || len(ep.NetworkID) < 12 || "br-"+ep.NetworkID[:12] != nw.bridge {
				continue
			}
			ip, err := netip.ParseAddr(ep.IPAddress)
			if err == nil && nw.subnet.Contains(ip) {
				return ip.String(), nil
			}
		}
	}
	return "", errors.New("this container has no address on its environment's private network. Redeploy it on a managed mesh bridge and review a new replica plan")
}

// LocalAddress returns this server's WireGuard IPv4 address (without /32) while
// the private network runs, or empty otherwise.
func (m *Manager) LocalAddress() string {
	if m == nil {
		return ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running && !m.Fake {
		return ""
	}
	p, err := netip.ParsePrefix(m.desired.GetAddress())
	if err != nil || !p.Addr().Is4() {
		return ""
	}
	return p.Addr().String()
}

// Block is this server's block of the private network while the mesh runs, the
// zero prefix otherwise: a container's address inside it is what other servers'
// ingress reach it at (ADR 0120).
func (m *Manager) Block() netip.Prefix {
	if m == nil {
		return netip.Prefix{}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.running && !m.Fake {
		return netip.Prefix{}
	}
	p, err := netip.ParsePrefix(m.desired.GetContainerBlock())
	if err != nil {
		return netip.Prefix{}
	}
	return p
}

// refuseMesh has every request a person names refuse the private network's ranges
// as it's dialed, while this server is on it, but this server's own container
// block: its paths admit the agent's cgroup, which is this process's, so nothing
// but the fleet's own probes and proxy may go to another server's (ADR 0120, N22,
// N27).
func refuseMesh(desired *agentv1.MeshDesired) {
	if desired.GetListenPort() == 0 {
		netguard.RefuseMesh(netip.Prefix{})
		return
	}
	overlay, pool, err := fleet.Ranges(desired.GetOverlayRange(), desired.GetContainerPool())
	if err != nil {
		overlay, pool, _ = fleet.Ranges(fleet.DefaultOverlay, fleet.DefaultPool)
	}
	own, _ := netip.ParsePrefix(desired.GetContainerBlock())
	netguard.RefuseMesh(own, overlay, pool)
}

// ingressSockets are what may send on this server's fleet ingress paths now.
func (m *Manager) ingressSockets(ctx context.Context) ingressSockets {
	mount := cgroupMount(mountInfo)
	var s ingressSockets
	if m.IngressCgroup != nil {
		s.proxy = resolveCgroup(nftCgroupRoot, mount, m.IngressCgroup(ctx))
	}
	agent := m.AgentCgroup
	if agent == "" {
		agent = cgroupOfSelf("/proc")
	}
	s.agent = resolveCgroup(nftCgroupRoot, mount, agent)
	return s
}
