// SPDX-License-Identifier: AGPL-3.0-only

package database

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	"time"

	"golang.org/x/sys/unix"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	fleet "github.com/dockwell/dockwell/internal/mesh"
	"github.com/dockwell/dockwell/internal/seal"
)

// Default automatic failover write-lease timings (ADR 0137).
const (
	FailoverLeaseDuration       = 30 * time.Second
	FailoverRenewInterval       = 5 * time.Second
	FailoverUrgentRenewInterval = time.Second
	FailoverUrgentRemaining     = 10 * time.Second
	FailoverSelfFenceMargin     = 3 * time.Second
	FailoverBarrierMargin       = 5 * time.Second
	FailoverRenewTimeout        = 2 * time.Second
	FailoverSuperviseInterval   = 5 * time.Second
	FailoverWitnessStatusEvery  = 10 * time.Second
	// Give the standby one status interval, one reporting tick and time to read.
	FailoverWitnessStatusDeadline = FailoverWitnessStatusEvery + FailoverRenewInterval + failoverStatusTimeout
	failoverDockerTimeout         = 5 * time.Second
	failoverStatusTimeout         = 3 * time.Second
	failoverLeaseSealPurpose      = "database failover lease state"
	failoverArmedPrimariesFile    = "armed-primaries"
	failoverLocalDisarmDir        = "local-disarmed"
)

type localDisarmMarker struct {
	DatabaseID    string `json:"database_id"`
	Generation    uint64 `json:"generation"`
	LocallyFenced bool   `json:"locally_fenced"`
}

// ErrFailoverLeaseRequired is returned by Docker start guards when an armed
// primary database container cannot start without an active write lease.
var ErrFailoverLeaseRequired = errors.New("this primary database has automatic failover armed and no valid write lease. Wait for the agent to renew its lease or turn off automatic failover")

var errLocallyDisarmed = errors.New("database failover lease was locally disarmed")

// LeaseKernelGuard enforces the Layer 2 Linux kernel nftables expiring-set
// backstop for armed primary databases (ADR 0137).
type LeaseKernelGuard interface {
	Probe(ctx context.Context) error
	Guard(ctx context.Context, addr string, port uint32, ttl time.Duration) error
	Refresh(ctx context.Context, addr string, port uint32, ttl time.Duration) error
	DropActive(ctx context.Context, addr string, port uint32) error
	Unguard(ctx context.Context, addr string, port uint32) error
}

// FailoverLeaseRecord is the sealed on-disk state for one database on an agent.
type FailoverLeaseRecord struct {
	DatabaseID           string             `json:"database_id"`
	Scope                string             `json:"scope"`
	Service              string             `json:"service"`
	Slot                 string             `json:"slot"`
	Role                 string             `json:"role"` // "primary", "standby", or ""
	LastRole             string             `json:"last_role,omitempty"`
	Generation           uint64             `json:"generation"`
	HighestGeneration    uint64             `json:"highest_generation"`
	VetoedGeneration     uint64             `json:"vetoed_generation"`
	LeaseKey             []byte             `json:"lease_key,omitempty"`
	PeerMeshIP           string             `json:"peer_mesh_ip,omitempty"`
	ContainerID          string             `json:"container_id,omitempty"`
	ContainerAddress     string             `json:"container_address,omitempty"`
	ContainerPort        uint32             `json:"container_port,omitempty"`
	PrimaryVolume        string             `json:"primary_volume,omitempty"`
	PrimaryVolumeCreated string             `json:"primary_volume_created,omitempty"`
	Engine               spec.ReplicaEngine `json:"engine"`
	PrimaryAddress       string             `json:"primary_address,omitempty"`
	ReplicaAddress       string             `json:"replica_address,omitempty"`
	FirstUser            string             `json:"first_user,omitempty"`
	SavedRestartPolicy   string             `json:"saved_restart_policy,omitempty"`
	SavedRestartRetries  int                `json:"saved_restart_retries,omitempty"`
	Armed                bool               `json:"armed"`
	LeaseExpired         bool               `json:"lease_expired"`
	LocallyFenced        bool               `json:"locally_fenced"`
	ClearSyncPending     bool               `json:"clear_sync_pending,omitempty"`
	BootID               string             `json:"boot_id,omitempty"`
	PersistedDeadlineNs  int64              `json:"persisted_deadline_ns,omitempty"`
}

type primaryWALSample struct {
	primaryFlushLSN      string
	replicaFlushLSN      string
	flushLagSeconds      *int64
	flushLagBytes        *int64
	syncState            string
	replicaState         string
	liveSyncStandbyNames string
	syncWaiters          int32
	syncSampled          bool
	primaryGTIDs         *string
	cachePendingBytes    *int64
	cacheAckAge          *int64
	cacheBacklog         int64
	cacheReplID          string
	cacheOffset          *int64
	sampledAt            time.Duration
}

type leaseRuntime struct {
	// Primary monotonic state.
	leaseDeadline          time.Duration
	lastControlRenew       time.Duration
	lastControlGrantNonce  [16]byte
	lastPeerRenew          time.Duration
	lastRenewAttempt       time.Duration
	renewInFlight          bool
	selfFencing            bool
	retiredStopGeneration  uint64
	fenceTimer             *time.Timer
	cachedContainerRunning bool
	missedControlRenews    int
	warnedOldControl       bool
	walSample              primaryWALSample
	clearingSync           bool
	warnedPendingSync      bool
	restartBackoff         time.Duration
	nextRestartAttempt     time.Duration
	runningObservedFrom    time.Duration

	// Standby monotonic state.
	lastGrantAt       time.Duration
	hasGranted        bool
	peerStopPending   bool
	lastStatusRead    time.Duration
	lastStatusCycle   time.Duration
	lastStandbyStatus *agentv1.PostgresReplicaResult
}

type controlLeaseWaiter struct {
	ch chan *agentv1.DatabaseLeaseReply
}

// FailoverLeaseManager owns the agent-side write lease, UDP 51827 peer
// renewal, Layer 1 self-fencing, Layer 2 kernel guard coordination, Layer 3
// start gating and M2 Docker restart supervision (ADR 0137).
type FailoverLeaseManager struct {
	Dir                       string
	Runtime                   *ReplicaRuntime
	Kernel                    LeaseKernelGuard
	LocalMeshAddr             func() string
	IsDesiredStopped          func(scope, service string) bool
	IsDesiredStoppedContainer func(containerID string) bool
	Logger                    *slog.Logger

	// Timing overrides for deterministic tests; zero uses ADR 0137 defaults.
	LeaseDuration       time.Duration
	RenewInterval       time.Duration
	UrgentRenewInterval time.Duration
	UrgentRemaining     time.Duration
	SelfFenceMargin     time.Duration
	RenewTimeout        time.Duration
	SuperviseInterval   time.Duration
	WitnessStatusEvery  time.Duration
	MarkerPollInterval  time.Duration
	UDPPort             uint16
	Clock               func() time.Duration
	BootID              func() string
	SamplePrimaryWAL    func(ctx context.Context, rec *FailoverLeaseRecord) (primaryFlushLSN, replicaFlushLSN string, flushLagSec, flushLagBytes *int64, err error)

	mu            sync.Mutex
	diskMu        sync.Mutex
	runCtx        context.Context
	sealer        *seal.Key
	startedAt     time.Duration
	records       map[string]*FailoverLeaseRecord
	state         map[string]*leaseRuntime
	localDisarmed map[string]localDisarmMarker
	probed        bool
	supported     bool
	problem       string
	streamMu      sync.Mutex
	streamSend    func(*agentv1.ConnectRequest) error
	waiters       map[string]controlLeaseWaiter
	udpMu         sync.Mutex
	udpConn       *net.UDPConn
	udpBound      string
	udpStop       context.CancelFunc
	udpDone       chan struct{}
	wakeRenew     chan struct{}
	wakeWitness   chan struct{}
	wakeUDP       chan struct{}
}

// NewFailoverLeaseManager constructs a manager backed by dir and loads any
// persisted sealed lease, veto and generation records from disk.
func NewFailoverLeaseManager(dir string, runtime *ReplicaRuntime) (*FailoverLeaseManager, error) {
	m := &FailoverLeaseManager{
		Dir:           dir,
		Runtime:       runtime,
		records:       make(map[string]*FailoverLeaseRecord),
		state:         make(map[string]*leaseRuntime),
		localDisarmed: make(map[string]localDisarmMarker),
		waiters:       make(map[string]controlLeaseWaiter),
		wakeRenew:     make(chan struct{}, 1),
		wakeWitness:   make(chan struct{}, 1),
		wakeUDP:       make(chan struct{}, 1),
	}
	m.startedAt = m.now()
	if dir != "" {
		if err := m.Load(); err != nil {
			return nil, err
		}
	}
	return m, nil
}

func (m *FailoverLeaseManager) now() time.Duration {
	if m.Clock != nil {
		return m.Clock()
	}
	return boottimeNow()
}

func (m *FailoverLeaseManager) bootID() string {
	if m.BootID != nil {
		return m.BootID()
	}
	return hostBootID()
}

func (m *FailoverLeaseManager) stopFenceTimerLocked(rt *leaseRuntime) {
	if rt != nil && rt.fenceTimer != nil {
		rt.fenceTimer.Stop()
		rt.fenceTimer = nil
	}
}

func (m *FailoverLeaseManager) stopAllFenceTimers() {
	m.mu.Lock()
	for _, rt := range m.state {
		m.stopFenceTimerLocked(rt)
	}
	m.mu.Unlock()
}

// rearmSelfFenceTimerLocked schedules an independent Layer 1 self-fence timer
// at leaseDeadline - selfFenceMargin when using the real host clock so self-
// fencing fires on time even if renewals or Docker calls are delayed (ADR 0137 H5).
func (m *FailoverLeaseManager) rearmSelfFenceTimerLocked(dbID string) {
	rt := m.state[dbID]
	rec := m.records[dbID]
	if rt == nil || rec == nil || !rec.Armed || rec.Role != "primary" || rec.LeaseExpired || rec.LocallyFenced || rt.leaseDeadline <= 0 {
		m.stopFenceTimerLocked(rt)
		return
	}
	if m.Clock != nil {
		// Deterministic fake-clock tests drive self-fencing via stepPrimaries.
		m.stopFenceTimerLocked(rt)
		return
	}
	m.stopFenceTimerLocked(rt)
	now := m.now()
	delay := max(time.Duration(0), rt.leaseDeadline-now-m.selfFenceMargin())
	gen := rec.Generation
	rt.fenceTimer = time.AfterFunc(delay, func() {
		m.fireSelfFenceTimer(dbID, gen)
	})
}

func (m *FailoverLeaseManager) fireSelfFenceTimer(dbID string, gen uint64) {
	now := m.now()
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) {
		m.mu.Unlock()
		return
	}
	rec := m.records[dbID]
	rt := m.state[dbID]
	if rec == nil || rt == nil || !rec.Armed || rec.Role != "primary" || rec.Generation != gen || rec.LeaseExpired || rec.LocallyFenced || rt.selfFencing {
		m.mu.Unlock()
		return
	}
	remaining := rt.leaseDeadline - now
	if rt.leaseDeadline <= 0 || remaining > m.selfFenceMargin() {
		m.rearmSelfFenceTimerLocked(dbID)
		m.mu.Unlock()
		return
	}
	rt.selfFencing = true
	cp := *rec
	cp.LeaseKey = slices.Clone(rec.LeaseKey)
	ctx := m.runCtx
	m.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		m.mu.Lock()
		if curRT := m.state[dbID]; curRT != nil {
			curRT.selfFencing = false
		}
		m.mu.Unlock()
		return
	}
	m.executeSelfFence(ctx, &cp)
}

func (m *FailoverLeaseManager) leaseDuration() time.Duration {
	if m.LeaseDuration > 0 {
		return m.LeaseDuration
	}
	return FailoverLeaseDuration
}

func (m *FailoverLeaseManager) renewInterval() time.Duration {
	if m.RenewInterval > 0 {
		return m.RenewInterval
	}
	return FailoverRenewInterval
}

func (m *FailoverLeaseManager) urgentInterval() time.Duration {
	if m.UrgentRenewInterval > 0 {
		return m.UrgentRenewInterval
	}
	return FailoverUrgentRenewInterval
}

func (m *FailoverLeaseManager) urgentRemaining() time.Duration {
	if m.UrgentRemaining > 0 {
		return m.UrgentRemaining
	}
	return FailoverUrgentRemaining
}

func (m *FailoverLeaseManager) selfFenceMargin() time.Duration {
	if m.SelfFenceMargin > 0 {
		return m.SelfFenceMargin
	}
	return FailoverSelfFenceMargin
}

func (m *FailoverLeaseManager) renewTimeout() time.Duration {
	if m.RenewTimeout > 0 {
		return m.RenewTimeout
	}
	return FailoverRenewTimeout
}

func (m *FailoverLeaseManager) superviseInterval() time.Duration {
	if m.SuperviseInterval > 0 {
		return m.SuperviseInterval
	}
	return FailoverSuperviseInterval
}

func (m *FailoverLeaseManager) witnessStatusEvery() time.Duration {
	if m.WitnessStatusEvery > 0 {
		return m.WitnessStatusEvery
	}
	return FailoverWitnessStatusEvery
}

func (m *FailoverLeaseManager) udpPort() uint16 {
	if m.UDPPort > 0 {
		return m.UDPPort
	}
	return fleet.DatabaseLeasePort
}

func (m *FailoverLeaseManager) markerPollInterval() time.Duration {
	if m.MarkerPollInterval > 0 {
		return m.MarkerPollInterval
	}
	return 250 * time.Millisecond
}

func (m *FailoverLeaseManager) initLocked() {
	if m.records == nil {
		m.records = make(map[string]*FailoverLeaseRecord)
	}
	if m.state == nil {
		m.state = make(map[string]*leaseRuntime)
	}
	if m.localDisarmed == nil {
		m.localDisarmed = make(map[string]localDisarmMarker)
	}
	if m.startedAt == 0 {
		m.startedAt = m.now()
	}
}

func (m *FailoverLeaseManager) runtimeLocked(dbID string) *leaseRuntime {
	rt := m.state[dbID]
	if rt == nil {
		rt = &leaseRuntime{}
		m.state[dbID] = rt
	}
	return rt
}

func (m *FailoverLeaseManager) recordPath(dbID string) string {
	sum := sha256.Sum256([]byte(dbID))
	return filepath.Join(m.Dir, "db-"+hex.EncodeToString(sum[:16])+".sealed")
}

func (m *FailoverLeaseManager) localDisarmPath(dbID string) string {
	sum := sha256.Sum256([]byte(dbID))
	return filepath.Join(m.Dir, failoverLocalDisarmDir, "db-"+hex.EncodeToString(sum[:16])+".json")
}

// lockPrimaryRestart serializes the supervisor's Docker start with the local
// CLI's final inspection and stop, even when they run in separate processes.
func (m *FailoverLeaseManager) lockPrimaryRestart(ctx context.Context, dbID string, wait bool) (func(), error) {
	if m.Dir == "" {
		return func() {}, nil
	}
	file, err := os.OpenFile(m.recordPath(dbID)+".restart-lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for {
		err = unix.Flock(int(file.Fd()), unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if !wait || !errors.Is(err, unix.EWOULDBLOCK) {
			_ = file.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

func (m *FailoverLeaseManager) writeLocalDisarmMarker(dbID string, gen uint64, locallyFenced bool) error {
	if dbID == "" {
		return nil
	}
	marker := localDisarmMarker{
		DatabaseID:    dbID,
		Generation:    gen,
		LocallyFenced: locallyFenced,
	}
	if m.Dir != "" {
		data, err := json.Marshal(marker)
		if err != nil {
			return err
		}
		dir := filepath.Join(m.Dir, failoverLocalDisarmDir)
		if err := writeFileSynced(dir, m.localDisarmPath(dbID), data); err != nil {
			return err
		}
	}
	m.mu.Lock()
	m.initLocked()
	m.localDisarmed[dbID] = marker
	m.mu.Unlock()
	return nil
}

func (m *FailoverLeaseManager) readLocalDisarmMarkerOnDisk(dbID string) (*localDisarmMarker, bool) {
	if m.Dir == "" || dbID == "" {
		return nil, false
	}
	raw, err := os.ReadFile(m.localDisarmPath(dbID))
	if err != nil {
		return nil, false
	}
	var marker localDisarmMarker
	if err := json.Unmarshal(raw, &marker); err != nil || marker.DatabaseID != dbID {
		return nil, false
	}
	return &marker, true
}

func (m *FailoverLeaseManager) clearLocalDisarmMarker(dbID string) error {
	if dbID == "" {
		return nil
	}
	m.mu.Lock()
	delete(m.localDisarmed, dbID)
	m.mu.Unlock()
	if m.Dir == "" {
		return nil
	}
	dir := filepath.Join(m.Dir, failoverLocalDisarmDir)
	if err := os.Remove(m.localDisarmPath(dbID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// SyncLocalDisarmMarkers polls the local-disarm marker folder off the hot lock
// and updates the in-memory marker table so renewal, self-fence, and UDP peer
// hot paths stay strictly memory-only (ADR 0137 E8).
func (m *FailoverLeaseManager) SyncLocalDisarmMarkers() {
	if m == nil || m.Dir == "" {
		return
	}
	dir := filepath.Join(m.Dir, failoverLocalDisarmDir)
	entries, err := os.ReadDir(dir)
	found := make(map[string]localDisarmMarker)
	if err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if !strings.HasPrefix(name, "db-") || !strings.HasSuffix(name, ".json") {
				continue
			}
			raw, rerr := os.ReadFile(filepath.Join(dir, name)) //nolint:gosec // agent-owned marker directory and filename checked above.
			if rerr != nil {
				continue
			}
			var marker localDisarmMarker
			if json.Unmarshal(raw, &marker) == nil && marker.DatabaseID != "" {
				found[marker.DatabaseID] = marker
			}
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return
	}

	// Update the in-memory marker cache and disarm any matching records in
	// memory without ever calling Kernel.Unguard (ADR 0137 F1). Only the CLI
	// removes the kernel guard after confirming the container is stopped, so a
	// CLI failure or interruption after writing the marker leaves Layer 2 in
	// place to fail closed within 30 s.
	m.mu.Lock()
	m.initLocked()
	m.localDisarmed = found
	for id := range m.records {
		m.applyLocalDisarmMarkerLocked(id)
	}
	m.mu.Unlock()
}

func (m *FailoverLeaseManager) runLocalDisarmWatcher(ctx context.Context) {
	tick := time.NewTicker(m.markerPollInterval())
	defer tick.Stop()
	for {
		m.SyncLocalDisarmMarkers()
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// applyLocalDisarmMarkerLocked reconciles a running agent's in-memory record
// against the in-memory local-disarm marker cache populated from disk by
// Load and runLocalDisarmWatcher (ADR 0137 D2, E8). Never performs disk I/O.
func (m *FailoverLeaseManager) applyLocalDisarmMarkerLocked(dbID string) bool {
	rec := m.records[dbID]
	if rec == nil {
		return false
	}
	marker, ok := m.localDisarmed[dbID]
	if !ok {
		return false
	}
	if marker.Generation < rec.Generation {
		return false
	}
	if marker.Generation > rec.HighestGeneration {
		rec.HighestGeneration = marker.Generation
	}
	if rec.Armed {
		rec.Armed = false
		rec.Role = ""
		rec.LeaseKey = nil
		rec.BootID = ""
		rec.PersistedDeadlineNs = 0
		if rt := m.state[dbID]; rt != nil {
			m.stopFenceTimerLocked(rt)
			rt.leaseDeadline = 0
			rt.selfFencing = false
			rt.cachedContainerRunning = false
		}
	}
	if marker.LocallyFenced {
		rec.LocallyFenced = true
		rec.LeaseExpired = true
		rec.SavedRestartPolicy = ""
		rec.SavedRestartRetries = 0
	}
	return true
}

func (m *FailoverLeaseManager) ensureSealerLocked() (*seal.Key, error) {
	if m.sealer != nil {
		return m.sealer, nil
	}
	if m.Dir == "" {
		return nil, errors.New("failover lease directory is not configured")
	}
	if err := os.MkdirAll(m.Dir, 0o700); err != nil {
		return nil, err
	}
	s, err := seal.LoadOrCreate(filepath.Join(m.Dir, "seal"))
	if err != nil {
		return nil, err
	}
	m.sealer = s
	return s, nil
}

// Load reads every sealed lease, veto and generation record from Dir.
func (m *FailoverLeaseManager) Load() error {
	m.SyncLocalDisarmMarkers()
	now := m.now()
	curBootID := m.bootID()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.initLocked()
	if m.Dir == "" {
		return nil
	}
	entries, err := os.ReadDir(m.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	var sealer *seal.Key
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "db-") || !strings.HasSuffix(name, ".sealed") {
			continue
		}
		if sealer == nil {
			sealer, err = seal.Load(filepath.Join(m.Dir, "seal"))
			if err != nil {
				return fmt.Errorf("can't open failover lease seal key: %w", err)
			}
			m.sealer = sealer
		}
		raw, err := os.ReadFile(filepath.Join(m.Dir, name)) //nolint:gosec // agent-owned directory and filename prefix checked above.
		if err != nil {
			return err
		}
		plain, err := sealer.Open(failoverLeaseSealPurpose, raw)
		if err != nil {
			return fmt.Errorf("can't unseal failover lease record %s: %w", name, err)
		}
		var rec FailoverLeaseRecord
		if err := json.Unmarshal(plain, &rec); err != nil {
			return fmt.Errorf("can't decode failover lease record %s: %w", name, err)
		}
		if rec.DatabaseID == "" {
			continue
		}
		m.records[rec.DatabaseID] = &rec
		m.applyLocalDisarmMarkerLocked(rec.DatabaseID)
		rt := m.runtimeLocked(rec.DatabaseID)
		// Same-boot agent restart: preserve unexpired lease deadline so traffic
		// and Layer 1 self-fencing continue seamlessly across restarts (ADR 0137 M3).
		if rec.Armed && rec.Role == "primary" && !rec.LocallyFenced && !rec.LeaseExpired &&
			curBootID != "" && rec.BootID == curBootID && rec.PersistedDeadlineNs > 0 {
			deadline := time.Duration(rec.PersistedDeadlineNs)
			if deadline > now {
				rt.leaseDeadline = deadline
				rt.cachedContainerRunning = true
			}
		}
	}
	return m.writeArmedPrimariesLocked()
}

type preparedSave struct {
	dir        string
	recordPath string
	sealed     []byte
	armedPath  string
	armedNames []string
	databaseID string
	generation uint64
	armed      bool
}

func (m *FailoverLeaseManager) prepareSaveLocked(rec *FailoverLeaseRecord) (*preparedSave, error) {
	if m.Dir == "" {
		return nil, nil
	}
	sealer, err := m.ensureSealerLocked()
	if err != nil {
		return nil, err
	}
	plain, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	sealed := sealer.Seal(failoverLeaseSealPurpose, plain)
	var names []string
	for _, r := range m.records {
		if r.Armed && r.Role == "primary" && !r.LocallyFenced {
			names = append(names, r.Service)
		}
	}
	slices.Sort(names)
	return &preparedSave{
		dir:        m.Dir,
		recordPath: m.recordPath(rec.DatabaseID),
		sealed:     sealed,
		armedPath:  filepath.Join(m.Dir, failoverArmedPrimariesFile),
		armedNames: names,
		databaseID: rec.DatabaseID,
		generation: rec.Generation,
		armed:      rec.Armed,
	}, nil
}

func (m *FailoverLeaseManager) flushPreparedSave(p *preparedSave) error {
	if p == nil {
		return nil
	}
	m.diskMu.Lock()
	defer m.diskMu.Unlock()
	if p.armed {
		if marker, ok := m.readLocalDisarmMarkerOnDisk(p.databaseID); ok && marker.Generation >= p.generation {
			m.mu.Lock()
			m.initLocked()
			m.localDisarmed[p.databaseID] = *marker
			m.applyLocalDisarmMarkerLocked(p.databaseID)
			m.mu.Unlock()
			return errLocallyDisarmed
		}
	}
	if err := writeFileSynced(p.dir, p.recordPath, p.sealed); err != nil {
		return err
	}
	if len(p.armedNames) == 0 {
		if err := os.Remove(p.armedPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return syncDir(p.dir)
	}
	return writeFileSynced(p.dir, p.armedPath, []byte(strings.Join(p.armedNames, "\n")+"\n"))
}

// writeArmedPrimariesLocked keeps an unsealed sentinel listing armed primary
// database service names so scripts/install.sh --uninstall can refuse stopping
// the agent while a primary holds a write lease (ADR 0137 M4).
func (m *FailoverLeaseManager) writeArmedPrimariesLocked() error {
	if m.Dir == "" {
		return nil
	}
	var names []string
	for _, rec := range m.records {
		if rec.Armed && rec.Role == "primary" && !rec.LocallyFenced {
			names = append(names, rec.Service)
		}
	}
	slices.Sort(names)
	path := filepath.Join(m.Dir, failoverArmedPrimariesFile)
	if len(names) == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := syncDir(m.Dir); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return writeFileSynced(m.Dir, path, []byte(strings.Join(names, "\n")+"\n"))
}

func writeFileSynced(dir, path string, data []byte) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := errors.Join(tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	cleanup = false
	return syncDir(dir)
}

func syncDir(dir string) error {
	f, err := os.Open(dir) //nolint:gosec // agent-owned lease directory.
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

// Capability probes kernel nftables lease support once and caches the result
// for Hello.database_failover_lease and Hello.database_failover_lease_problem.
func (m *FailoverLeaseManager) Capability(ctx context.Context) (bool, string) {
	m.mu.Lock()
	if m.probed {
		ok, why := m.supported, m.problem
		m.mu.Unlock()
		return ok, why
	}
	kernel := m.Kernel
	m.mu.Unlock()

	if kernel == nil {
		m.mu.Lock()
		m.probed, m.supported, m.problem = true, true, ""
		m.mu.Unlock()
		return true, ""
	}
	err := kernel.Probe(ctx)
	m.mu.Lock()
	m.probed = true
	if err != nil {
		m.supported = false
		m.problem = err.Error()
	} else {
		m.supported = true
		m.problem = ""
	}
	ok, why := m.supported, m.problem
	m.mu.Unlock()
	return ok, why
}

// HelloStates returns persisted generation, veto, fence, and live synchronous
// setting state for every database seen on this server so a restored control
// plane adopts the maximum generation (ADR 0137 M1) and sees any leftover
// Dockwell synchronous_standby_names setting even on disarmed records (T2).
func (m *FailoverLeaseManager) HelloStates() []*agentv1.DatabaseFailoverAgentState {
	type probeTarget struct {
		dbID             string
		scope            string
		service          string
		containerID      string
		slot             string
		firstUser        string
		armed            bool
		clearSyncPending bool
		hasSample        bool
	}
	m.mu.Lock()
	m.initLocked()
	ids := make([]string, 0, len(m.records))
	for id := range m.records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var probes []probeTarget
	for _, id := range ids {
		m.applyLocalDisarmMarkerLocked(id)
		rec := m.records[id]
		if rec == nil || rec.LocallyFenced || rec.Engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
			continue
		}
		if rec.Role == "standby" || rec.LastRole == "standby" {
			continue
		}
		rt := m.state[id]
		hasSample := rt != nil && rt.walSample.sampledAt > 0
		if rec.ClearSyncPending || !rec.Armed || !hasSample {
			probes = append(probes, probeTarget{
				dbID:             id,
				scope:            rec.Scope,
				service:          rec.Service,
				containerID:      rec.ContainerID,
				slot:             rec.Slot,
				firstUser:        rec.FirstUser,
				armed:            rec.Armed,
				clearSyncPending: rec.ClearSyncPending,
				hasSample:        hasSample,
			})
		}
	}
	m.mu.Unlock()

	sampledLive := make(map[string]string, len(probes))
	if m.Runtime != nil && m.Runtime.Client != nil {
		for _, pt := range probes {
			hctx, hcancel := context.WithTimeout(context.Background(), 2*time.Second)
			if pt.clearSyncPending {
				cleared, live := m.clearPendingSync(hctx, pt.dbID)
				if !cleared && live != "" {
					sampledLive[pt.dbID] = live
				}
				hcancel()
				continue
			}
			c := m.findRunningPrimaryContainer(hctx, pt.containerID, pt.scope, pt.service)
			if c != nil {
				if cur, err := m.Runtime.showSyncStandbyNames(hctx, c.ID, pt.firstUser); err == nil {
					sampledLive[pt.dbID] = cur
				}
			}
			hcancel()
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	m.initLocked()
	ids = ids[:0]
	for id := range m.records {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	out := make([]*agentv1.DatabaseFailoverAgentState, 0, len(ids))
	for _, id := range ids {
		m.applyLocalDisarmMarkerLocked(id)
		rec := m.records[id]
		var liveSync string
		if cur, ok := sampledLive[id]; ok {
			liveSync = cur
			if rt := m.state[id]; rt != nil {
				rt.walSample.liveSyncStandbyNames = cur
			}
		} else if rt := m.state[id]; rt != nil {
			liveSync = rt.walSample.liveSyncStandbyNames
		}
		out = append(out, &agentv1.DatabaseFailoverAgentState{
			DatabaseId:           rec.DatabaseID,
			HighestGeneration:    rec.HighestGeneration,
			VetoedGeneration:     rec.VetoedGeneration,
			LocallyFenced:        rec.LocallyFenced,
			LeaseArmed:           rec.Armed,
			Role:                 rec.Role,
			LiveSyncStandbyNames: liveSync,
		})
	}
	return out
}

// ArmLease arms a primary or standby for automatic failover generation G.
// call.ReplicaAddress carries "primary" or "standby".
func (m *FailoverLeaseManager) ArmLease(ctx context.Context, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p := call.GetReplica()
	scope := call.GetScope()
	role := call.GetReplicaAddress()
	gen := call.GetGeneration()
	key := call.GetLeaseKey()
	peerIP := stripPrefix(call.GetPeerMeshIp())

	if p.GetDatabaseId() == "" || p.GetService() == "" || gen == 0 || len(key) != 32 {
		return nil, errors.New("arming a failover write lease requires a database, generation and 32-byte lease key")
	}
	engine := failoverEngineFor(p.GetEngine())
	if engine == nil {
		return nil, errors.New("this engine does not support automatic failover")
	}
	if role != "primary" && role != "standby" {
		return nil, errors.New("arming a failover write lease requires role primary or standby")
	}
	if peerIP != "" {
		if ip, err := netip.ParseAddr(peerIP); err != nil || !ip.Is4() {
			return nil, errors.New("the failover peer private address must be an IPv4 address")
		}
	}

	m.SyncLocalDisarmMarkers()
	m.mu.Lock()
	m.initLocked()
	if marker, ok := m.localDisarmed[p.GetDatabaseId()]; ok && gen <= marker.Generation {
		m.mu.Unlock()
		return nil, fmt.Errorf("generation %d was locally disarmed on this server (generation %d). Review a new failover plan", gen, marker.Generation)
	}
	existing := m.records[p.GetDatabaseId()]
	if existing != nil {
		if gen <= existing.VetoedGeneration {
			m.mu.Unlock()
			return nil, fmt.Errorf("generation %d was already vetoed on this server (vetoed %d). Review a new failover plan", gen, existing.VetoedGeneration)
		}
		if gen < existing.HighestGeneration {
			m.mu.Unlock()
			return nil, fmt.Errorf("generation %d is older than this server's highest seen generation %d. Review a new failover plan", gen, existing.HighestGeneration)
		}
	}
	m.mu.Unlock()

	var cid, addr, savedPolicy string
	var savedRetries int
	var port uint32
	var clearSyncPending bool
	if role == "primary" {
		if m.Runtime == nil || m.Runtime.Client == nil {
			return nil, errors.New("this agent cannot manage database containers for a failover lease")
		}
		dctx, dcancel := context.WithTimeout(ctx, failoverDockerTimeout)
		c, err := m.Runtime.source(dctx, scope, &spec.PostgresReplica{Service: p.GetService(), Engine: p.GetEngine()})
		dcancel()
		if err != nil {
			return nil, err
		}
		if p.GetPrimaryVolume() != "" && !mountsPrimary(c, p) {
			return nil, errors.New("the primary data volume changed. Review automatic failover again")
		}
		if m.Runtime.Address != nil {
			actx, acancel := context.WithTimeout(ctx, failoverDockerTimeout)
			addr, err = m.Runtime.Address(actx, scope, c)
			acancel()
			if err != nil {
				return nil, err
			}
		}
		if addr == "" {
			addr = p.GetPrimaryAddress()
		}
		cid = c.ID
		port = p.GetPort()
		if port == 0 {
			port = 5432
		}
		if err := engine.checkArm(ctx, m.Runtime, c, p, addr); err != nil {
			return nil, err
		}
		savedPolicy = c.HostConfig.RestartPolicy.Name
		savedRetries = c.HostConfig.RestartPolicy.MaximumRetryCount
		if savedPolicy == "" || savedPolicy == "no" {
			m.mu.Lock()
			if prev := m.records[p.GetDatabaseId()]; prev != nil && prev.SavedRestartPolicy != "" {
				savedPolicy = prev.SavedRestartPolicy
				savedRetries = prev.SavedRestartRetries
			}
			m.mu.Unlock()
		}
		if savedPolicy == "" {
			savedPolicy = "unless-stopped"
		}
		// Layer 3: live Docker restart policy "no" without restarting the container.
		uctx, ucancel := context.WithTimeout(ctx, failoverDockerTimeout)
		err = m.Runtime.Client.UpdateRestartPolicy(uctx, c.ID, docker.RestartPolicy{Name: "no"})
		ucancel()
		if err != nil {
			return nil, fmt.Errorf("set primary container restart policy for failover lease: %w", err)
		}
		// S4 & U1: when arming a PostgreSQL primary in asynchronous mode, clear any
		// leftover Dockwell synchronous_standby_names setting on PostgreSQL so
		// live state matches desired non-synchronous state. If PostgreSQL is still
		// starting or temporarily unreachable, do not fail the arm: persist
		// ClearSyncPending so the supervisor, container-start hook, or next Hello
		// clears it once PostgreSQL accepts connections.
		if !p.GetSynchronous() && p.GetEngine() == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
			if c.State.Running {
				sctx, scancel := context.WithTimeout(ctx, failoverDockerTimeout)
				serr := m.Runtime.resetDockwellSyncStandby(sctx, c.ID, p.GetFirstUser(), p.GetSlot())
				scancel()
				if serr != nil {
					clearSyncPending = true
					if m.Logger != nil {
						m.Logger.WarnContext(ctx, "deferring leftover primary synchronous replication clear until PostgreSQL accepts connections", "database", p.GetService(), "error", serr)
					}
				}
			} else {
				clearSyncPending = true
			}
		}
		// Layer 2: install kernel nftables guard and initial active 30 s lease.
		if m.Kernel != nil && addr != "" && port > 0 {
			if err := m.Kernel.Guard(ctx, addr, port, m.leaseDuration()); err != nil {
				rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), failoverDockerTimeout)
				_ = m.Runtime.Client.UpdateRestartPolicy(rctx, c.ID, docker.RestartPolicy{Name: savedPolicy, MaximumRetryCount: savedRetries})
				rcancel()
				return nil, fmt.Errorf("install kernel failover lease guard: %w", err)
			}
		}
	} else if m.Runtime != nil && m.Runtime.Client != nil {
		sctx, scancel := context.WithTimeout(ctx, failoverDockerTimeout)
		_, err := m.Runtime.standby(sctx, scope, p)
		scancel()
		if err != nil {
			return nil, err
		}
	}

	now := m.now()
	curBootID := m.bootID()
	m.mu.Lock()
	m.initLocked()
	rec := m.records[p.GetDatabaseId()]
	if rec == nil {
		rec = &FailoverLeaseRecord{DatabaseID: p.GetDatabaseId()}
		m.records[p.GetDatabaseId()] = rec
	}
	rec.Scope = scope
	rec.Service = p.GetService()
	rec.Slot = p.GetSlot()
	rec.Role = role
	rec.LastRole = role
	rec.Generation = gen
	rec.HighestGeneration = max(rec.HighestGeneration, gen)
	rec.LeaseKey = slices.Clone(key)
	rec.PeerMeshIP = peerIP
	rec.ContainerID = cid
	rec.ContainerAddress = addr
	rec.ContainerPort = port
	rec.PrimaryVolume = p.GetPrimaryVolume()
	rec.PrimaryVolumeCreated = p.GetPrimaryVolumeCreated()
	rec.Engine = p.GetEngine()
	rec.PrimaryAddress = p.GetPrimaryAddress()
	rec.ReplicaAddress = p.GetReplicaAddress()
	if role == "standby" {
		port = p.GetPort()
		rec.ContainerPort = port
	}
	rec.FirstUser = p.GetFirstUser()
	if role == "primary" {
		rec.SavedRestartPolicy = savedPolicy
		rec.SavedRestartRetries = savedRetries
		rec.BootID = curBootID
		rec.PersistedDeadlineNs = int64(now + m.leaseDuration())
	} else {
		rec.BootID = ""
		rec.PersistedDeadlineNs = 0
	}
	rec.Armed = true
	rec.LeaseExpired = false
	rec.LocallyFenced = false
	rec.ClearSyncPending = clearSyncPending

	rt := m.runtimeLocked(p.GetDatabaseId())
	if role == "primary" {
		rt.leaseDeadline = now + m.leaseDuration()
		rt.lastControlRenew = now
		rt.selfFencing = false
		rt.cachedContainerRunning = true
		rt.missedControlRenews = 0
		rt.warnedOldControl = false
		rt.warnedPendingSync = clearSyncPending
		rt.walSample = primaryWALSample{}
		rt.restartBackoff = 0
		rt.nextRestartAttempt = 0
		m.rearmSelfFenceTimerLocked(p.GetDatabaseId())
	} else {
		m.stopFenceTimerLocked(rt)
		rt.lastGrantAt = 0
		rt.hasGranted = false
		rt.lastStandbyStatus = nil
	}
	prep, err := m.prepareSaveLocked(rec)
	m.mu.Unlock()
	if err == nil {
		err = m.clearLocalDisarmMarker(p.GetDatabaseId())
	}
	if err == nil {
		err = m.flushPreparedSave(prep)
	}
	if err != nil {
		return nil, err
	}
	m.signal(m.wakeUDP)
	m.signal(m.wakeRenew)
	m.signal(m.wakeWitness)
	return &agentv1.PostgresReplicaResult{
		Container:     cid,
		Address:       addr,
		Port:          port,
		AgentUptimeMs: m.uptimeMs(),
	}, nil
}

// DisarmLease disarms a database on this agent while preserving its
// HighestGeneration and VetoedGeneration high-water marks (ADR 0137 M1).
// Clearing LocallyFenced and any local-disarm marker once the control plane
// disarms failover prevents stale fence flags from outliving the failover
// (ADR 0137 E2, E3, P1); Layer 3 container and volume markers continue to
// block any already-fenced container or volume.
//
// For a live PostgreSQL primary, any Dockwell synchronous_standby_names setting
// is cleared BEFORE marking the record disarmed so a transient psql failure
// returns an error and causes a queued disarm job to retry (ADR 0137 Slice 2).
func (m *FailoverLeaseManager) DisarmLease(ctx context.Context, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p := call.GetReplica()
	dbID := p.GetDatabaseId()
	if dbID == "" {
		return nil, errors.New("disarming a failover lease requires a database ID")
	}
	m.SyncLocalDisarmMarkers()
	m.mu.Lock()
	m.initLocked()
	m.applyLocalDisarmMarkerLocked(dbID)
	rec := m.records[dbID]
	var wasPrimary bool
	var wasLocallyFenced bool
	var isStandby bool
	var cid, addr, savedPolicy, slot, firstUser, scope, service string
	var savedRetries int
	var port uint32
	engine := p.GetEngine()
	if rec != nil {
		isStandby = rec.Role == "standby" || (rec.Role == "" && rec.LastRole == "standby")
		wasLocallyFenced = rec.LocallyFenced
		wasPrimary = rec.Role == "primary" && !rec.LocallyFenced
		cid, addr, port = rec.ContainerID, rec.ContainerAddress, rec.ContainerPort
		savedPolicy, savedRetries = rec.SavedRestartPolicy, rec.SavedRestartRetries
		slot = rec.Slot
		firstUser = rec.FirstUser
		scope = rec.Scope
		service = rec.Service
		if engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
			engine = rec.Engine
		}
	}
	m.mu.Unlock()
	if slot == "" {
		slot = p.GetSlot()
	}
	if firstUser == "" {
		firstUser = p.GetFirstUser()
	}
	if firstUser == "" {
		firstUser = "postgres"
	}
	if scope == "" {
		scope = call.GetScope()
	}
	if service == "" {
		service = p.GetService()
	}

	// S4 & T2: compare live synchronous_standby_names with what Dockwell set and
	// clear it BEFORE persisting Armed=false, regardless of desired flags, so a
	// failed reset retries cleanly on queued disarms and clears leftover settings
	// after a control-plane restore. If PostgreSQL is currently stopped, persist
	// ClearSyncPending=true so the setting is cleared as soon as PostgreSQL runs.
	var resolvedPrimaryCID string
	var clearedLiveSync bool
	var deferredPendingSync bool
	if !isStandby && !wasLocallyFenced && engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED && m.Runtime != nil && m.Runtime.Client != nil {
		dctx, dcancel := context.WithTimeout(ctx, failoverDockerTimeout)
		targetID := cid
		var container *docker.Container
		if targetID != "" {
			if c, err := m.Runtime.Client.InspectContainer(dctx, targetID); err == nil {
				container = c
			} else if !docker.IsNotFound(err) {
				dcancel()
				return nil, fmt.Errorf("inspect primary container before disarming synchronous replication: %w", err)
			}
		}
		if container == nil && service != "" && scope != "" {
			if c, err := m.Runtime.Client.ServiceContainer(dctx, docker.Project(scope), service); err == nil {
				container = c
			} else if !docker.IsNotFound(err) {
				dcancel()
				return nil, fmt.Errorf("locate primary container before disarming synchronous replication: %w", err)
			}
		}
		if container != nil {
			resolvedPrimaryCID = container.ID
			if container.State.Running {
				if err := m.Runtime.resetDockwellSyncStandby(dctx, container.ID, firstUser, slot); err != nil {
					if !errors.Is(err, errPostgresStarting) {
						dcancel()
						return nil, fmt.Errorf("clear primary synchronous replication during disarm: %w", err)
					}
					deferredPendingSync = true
					if m.Logger != nil {
						m.Logger.WarnContext(ctx, "deferring primary synchronous replication clear during disarm until PostgreSQL accepts connections", "database", service, "error", err)
					}
				} else {
					clearedLiveSync = true
				}
			}
		}
		dcancel()
	}
	clearSyncPending := !isStandby && !wasLocallyFenced && engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED &&
		m.Runtime != nil && m.Runtime.Client != nil && !clearedLiveSync

	m.mu.Lock()
	m.initLocked()
	m.applyLocalDisarmMarkerLocked(dbID)
	rec = m.records[dbID]
	var clearMarker bool
	if marker, ok := m.localDisarmed[dbID]; ok && (call.GetGeneration() == 0 || call.GetGeneration() >= marker.Generation) {
		clearMarker = true
	}
	if rec == nil && clearSyncPending && (slot != "" || service != "") {
		rec = &FailoverLeaseRecord{
			DatabaseID:    dbID,
			Scope:         scope,
			Service:       service,
			Slot:          slot,
			FirstUser:     firstUser,
			ContainerID:   resolvedPrimaryCID,
			PrimaryVolume: p.GetPrimaryVolume(),
			Engine:        engine,
			LastRole:      "primary",
		}
		m.records[dbID] = rec
	}
	if rec != nil {
		wasPrimary = rec.Role == "primary" && !rec.LocallyFenced
		cid, addr, port = rec.ContainerID, rec.ContainerAddress, rec.ContainerPort
		savedPolicy, savedRetries = rec.SavedRestartPolicy, rec.SavedRestartRetries
		if call.GetGeneration() > rec.HighestGeneration {
			rec.HighestGeneration = call.GetGeneration()
		}
		if rec.Role != "" {
			rec.LastRole = rec.Role
		} else if !isStandby && rec.LastRole == "" {
			rec.LastRole = "primary"
		}
		if rec.Scope == "" {
			rec.Scope = scope
		}
		if rec.Service == "" {
			rec.Service = service
		}
		if rec.Slot == "" {
			rec.Slot = slot
		}
		if rec.FirstUser == "" {
			rec.FirstUser = firstUser
		}
		if resolvedPrimaryCID != "" {
			rec.ContainerID = resolvedPrimaryCID
		}
		rec.Armed = false
		rec.Role = ""
		rec.LeaseKey = nil
		rec.LeaseExpired = false
		rec.ClearSyncPending = clearSyncPending
		if deferredPendingSync {
			m.runtimeLocked(dbID).warnedPendingSync = true
		} else if rt := m.state[dbID]; rt != nil {
			rt.warnedPendingSync = false
		}
		if call.GetGeneration() == 0 || call.GetGeneration() >= rec.HighestGeneration || clearMarker {
			rec.LocallyFenced = false
			clearMarker = true
		}
		rec.BootID = ""
		rec.PersistedDeadlineNs = 0
		rec.SavedRestartPolicy = ""
		rec.SavedRestartRetries = 0
		if rt := m.state[dbID]; rt != nil {
			m.stopFenceTimerLocked(rt)
			rt.leaseDeadline = 0
			rt.selfFencing = false
			rt.missedControlRenews = 0
			rt.warnedOldControl = false
			rt.walSample = primaryWALSample{}
		}
		prep, err := m.prepareSaveLocked(rec)
		m.mu.Unlock()
		if err == nil && clearMarker {
			err = m.clearLocalDisarmMarker(dbID)
		}
		if err == nil {
			err = m.flushPreparedSave(prep)
		}
		if err != nil {
			return nil, err
		}
	} else {
		m.mu.Unlock()
		if clearMarker {
			if err := m.clearLocalDisarmMarker(dbID); err != nil {
				return nil, err
			}
		}
	}

	if wasPrimary {
		if m.Kernel != nil && addr != "" && port > 0 {
			_ = m.Kernel.Unguard(ctx, addr, port)
		}
		if m.Runtime != nil && m.Runtime.Client != nil {
			dctx, dcancel := context.WithTimeout(ctx, failoverDockerTimeout)
			targetID := resolvedPrimaryCID
			if targetID == "" {
				targetID = cid
			}
			if targetID == "" && service != "" && scope != "" {
				if c, err := m.Runtime.Client.ServiceContainer(dctx, docker.Project(scope), service); err == nil {
					targetID = c.ID
				}
			}
			var uerr error
			if targetID != "" {
				if savedPolicy == "" {
					savedPolicy = "unless-stopped"
				}
				uerr = m.Runtime.Client.UpdateRestartPolicy(dctx, targetID, docker.RestartPolicy{Name: savedPolicy, MaximumRetryCount: savedRetries})
			}
			dcancel()
			if uerr != nil && !docker.IsNotFound(uerr) {
				return nil, fmt.Errorf("restore primary container restart policy: %w", uerr)
			}
		}
	}
	m.signal(m.wakeUDP)
	return &agentv1.PostgresReplicaResult{AgentUptimeMs: m.uptimeMs()}, nil
}

// ClearLocallyFenced clears a disarmed database record's LocallyFenced flag
// and local-disarm marker once permanent Layer 3 fence markers are recorded
// (OPERATION_FENCE) or the server is rebuilt as a fresh replica (OPERATION_PREPARE),
// while preserving HighestGeneration and VetoedGeneration (ADR 0137 E2, E3, P1).
func (m *FailoverLeaseManager) ClearLocallyFenced(dbID string) error {
	if m == nil || dbID == "" {
		return nil
	}
	m.SyncLocalDisarmMarkers()
	m.mu.Lock()
	m.initLocked()
	rec := m.records[dbID]
	if rec == nil || rec.Armed {
		m.mu.Unlock()
		return nil
	}
	changed := rec.LocallyFenced
	rec.LocallyFenced = false
	var prep *preparedSave
	var err error
	if changed {
		prep, err = m.prepareSaveLocked(rec)
	}
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.clearLocalDisarmMarker(dbID); err != nil {
		return err
	}
	if prep != nil {
		return m.flushPreparedSave(prep)
	}
	return nil
}

// LocalDisarmResult summarizes one local failover lease released by
// `dockwell agent disarm-failover` when the control server cannot be reached (ADR 0137 C6).
type LocalDisarmResult struct {
	DatabaseID string
	Service    string
	Role       string
	Action     string // "disarmed_standby", "released_fenced_primary", "stopped_and_released_primary"
}

// DisarmLocal safely releases armed automatic-failover leases stored on this
// server without contacting the control plane (ADR 0137 C6):
//   - Standbys are always safe to disarm immediately while keeping HighestGeneration
//     and VetoedGeneration intact.
//   - Primaries that are already locally fenced or whose container is already stopped
//     are safe to release while keeping restart=no and the Layer 3 fence marker.
//   - Live running primaries are refused unless stopPrimary is true; with stopPrimary,
//     the primary container is stopped first (preserving its data volume and restart=no
//     plus the Layer 3 fence marker) before releasing its kernel lease guard so two
//     writable primaries can never result.
func (m *FailoverLeaseManager) DisarmLocal(ctx context.Context, filter string, stopPrimary bool) ([]LocalDisarmResult, error) {
	filter = strings.TrimSpace(filter)
	m.mu.Lock()
	m.initLocked()
	var targets []*FailoverLeaseRecord
	for _, rec := range m.records {
		if !rec.Armed {
			continue
		}
		if filter != "" && rec.DatabaseID != filter && rec.Service != filter {
			continue
		}
		cp := *rec
		cp.LeaseKey = slices.Clone(rec.LeaseKey)
		targets = append(targets, &cp)
	}
	m.mu.Unlock()

	slices.SortFunc(targets, func(a, b *FailoverLeaseRecord) int {
		if a.Service != b.Service {
			return strings.Compare(a.Service, b.Service)
		}
		return strings.Compare(a.DatabaseID, b.DatabaseID)
	})

	if len(targets) == 0 {
		if filter != "" {
			return nil, fmt.Errorf("no armed automatic-failover lease matching %q was found on this server", filter)
		}
		// Clean up any stale sentinel file or leftover lease tables when nothing is armed.
		m.mu.Lock()
		err := m.writeArmedPrimariesLocked()
		m.mu.Unlock()
		if err != nil {
			return nil, err
		}
		if m.Kernel != nil {
			if td, ok := m.Kernel.(interface{ Teardown(context.Context) error }); ok {
				if err := td.Teardown(ctx); err != nil {
					return nil, err
				}
			}
		}
		return nil, nil
	}

	// Preflight every matching primary BEFORE mutating any state so a refusal on
	// a running primary leaves this server cleanly untouched.
	for _, rec := range targets {
		if rec.Role != "primary" {
			continue
		}
		svcName := rec.Service
		if svcName == "" {
			svcName = rec.DatabaseID
		}
		if m.Runtime == nil || m.Runtime.Client == nil {
			return nil, fmt.Errorf("cannot verify whether failover-armed primary %s is stopped because Docker is unreachable. Turn off automatic failover from the control server (`dockwell databases failover %s --enabled=false`) or start Docker before running `dockwell agent disarm-failover`", svcName, svcName)
		}
		c, err := m.inspectPrimaryContainer(ctx, rec)
		if err != nil && !docker.IsNotFound(err) {
			return nil, fmt.Errorf("cannot inspect failover-armed primary %s: %w", svcName, err)
		}
		running := c != nil && (c.State.Running || c.State.Restarting)
		if running && !stopPrimary && !rec.LocallyFenced {
			return nil, fmt.Errorf("%s is still running as a failover-armed primary on this server. Releasing its write lease while it keeps running could allow two writable primaries if the standby is promoted. Turn off automatic failover in the panel or with `dockwell databases failover %s --enabled=false` while the control server is reachable; if the control server cannot be reached, run `dockwell agent disarm-failover --stop-primary` to stop %s safely first (keeping its data volume)", svcName, svcName, svcName)
		}
	}

	// Register any OTHER primaries that will remain armed on this server so
	// Kernel.Unguard removes only the released tuples without tearing down tables
	// still guarding another armed primary.
	if seeder, ok := m.Kernel.(interface{ TrackGuarded(string, uint32) }); ok {
		disarming := make(map[string]bool, len(targets))
		for _, t := range targets {
			disarming[t.DatabaseID] = true
		}
		m.mu.Lock()
		for _, rec := range m.records {
			if rec.Armed && rec.Role == "primary" && !rec.LocallyFenced && !disarming[rec.DatabaseID] && rec.ContainerAddress != "" && rec.ContainerPort > 0 {
				seeder.TrackGuarded(rec.ContainerAddress, rec.ContainerPort)
			}
		}
		m.mu.Unlock()
	}

	results := make([]LocalDisarmResult, 0, len(targets))
	for _, rec := range targets {
		svcName := rec.Service
		if svcName == "" {
			svcName = rec.DatabaseID
		}
		if rec.Role != "primary" {
			// Write the durable local-disarm marker FIRST so any running agent
			// immediately stops granting UDP renewals before we rewrite the
			// sealed lease record (ADR 0137 D2).
			if err := m.writeLocalDisarmMarker(rec.DatabaseID, max(rec.Generation, rec.HighestGeneration), false); err != nil {
				return results, err
			}
			m.mu.Lock()
			cur := m.records[rec.DatabaseID]
			var prep *preparedSave
			var err error
			if cur != nil {
				cur.Armed = false
				cur.Role = ""
				cur.LeaseKey = nil
				cur.LeaseExpired = false
				cur.BootID = ""
				cur.PersistedDeadlineNs = 0
				if rt := m.state[rec.DatabaseID]; rt != nil {
					m.stopFenceTimerLocked(rt)
				}
				prep, err = m.prepareSaveLocked(cur)
			}
			m.mu.Unlock()
			if err == nil {
				err = m.flushPreparedSave(prep)
			}
			if err != nil {
				return results, err
			}
			results = append(results, LocalDisarmResult{
				DatabaseID: rec.DatabaseID,
				Service:    svcName,
				Role:       rec.Role,
				Action:     "disarmed_standby",
			})
			continue
		}

		action, err := m.stopForLocalDisarm(ctx, rec, svcName)
		if err != nil {
			return results, err
		}

		m.mu.Lock()
		cur := m.records[rec.DatabaseID]
		var prep *preparedSave
		if cur != nil {
			cur.Armed = false
			cur.Role = ""
			cur.LeaseKey = nil
			cur.LeaseExpired = true
			cur.LocallyFenced = true
			cur.BootID = ""
			cur.PersistedDeadlineNs = 0
			cur.SavedRestartPolicy = ""
			cur.SavedRestartRetries = 0
			if rt := m.state[rec.DatabaseID]; rt != nil {
				m.stopFenceTimerLocked(rt)
				rt.leaseDeadline = 0
				rt.selfFencing = false
				rt.cachedContainerRunning = false
			}
			prep, err = m.prepareSaveLocked(cur)
		}
		m.mu.Unlock()
		if err == nil {
			err = m.flushPreparedSave(prep)
		}
		if err != nil {
			return results, err
		}

		if m.Kernel != nil && rec.ContainerAddress != "" && rec.ContainerPort > 0 {
			if err := m.Kernel.Unguard(ctx, rec.ContainerAddress, rec.ContainerPort); err != nil {
				return results, fmt.Errorf("remove kernel lease guard for %s: %w", svcName, err)
			}
		}
		results = append(results, LocalDisarmResult{
			DatabaseID: rec.DatabaseID,
			Service:    svcName,
			Role:       "primary",
			Action:     action,
		})
	}

	// If no armed primaries remain on this server, tear down any remaining lease
	// nftables tables even if a record lacked a stored IP:port tuple.
	if m.Kernel != nil && !m.HasArmedPrimary() {
		if td, ok := m.Kernel.(interface{ Teardown(context.Context) error }); ok {
			if err := td.Teardown(ctx); err != nil {
				return results, err
			}
		}
	}
	m.signal(m.wakeUDP)
	return results, nil
}

// Publish the marker first, then wait out a start that passed its last check
// before publication. Inspect under the lock because the preflight may have
// seen a stopped container before that start.
func (m *FailoverLeaseManager) stopForLocalDisarm(ctx context.Context, rec *FailoverLeaseRecord, service string) (string, error) {
	if err := m.writeLocalDisarmMarker(rec.DatabaseID, max(rec.Generation, rec.HighestGeneration), true); err != nil {
		return "", err
	}
	release, err := m.lockPrimaryRestart(ctx, rec.DatabaseID, true)
	if err != nil {
		return "", fmt.Errorf("wait for the restart check on %s: %w", service, err)
	}
	defer release()
	c, err := m.inspectPrimaryContainer(ctx, rec)
	if docker.IsNotFound(err) && m.Runtime != nil && m.Runtime.Client != nil {
		c, err = m.Runtime.Client.LookupServiceContainer(ctx, docker.Project(rec.Scope), rec.Service)
	}
	if err != nil {
		return "", fmt.Errorf("check that primary %s is stopped before releasing its lease: %w", service, err)
	}
	action := "released_fenced_primary"
	if c != nil {
		dctx, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		running := c.State.Running || c.State.Restarting
		if running {
			if m.Kernel != nil && rec.ContainerAddress != "" && rec.ContainerPort > 0 {
				_ = m.Kernel.DropActive(ctx, rec.ContainerAddress, rec.ContainerPort)
			}
		}
		if err := m.Runtime.Client.UpdateRestartPolicy(dctx, c.ID, docker.RestartPolicy{Name: "no"}); err != nil && !docker.IsNotFound(err) {
			return "", fmt.Errorf("keep %s stopped on restart: %w", service, err)
		}
		if running {
			m.quickEngineWriteStop(dctx, c, rec)
			action = "stopped_and_released_primary"
		}
		if err := m.Runtime.Client.StopContainer(dctx, c.ID, 5*time.Second); err != nil && !docker.IsNotFound(err) {
			return "", fmt.Errorf("stop primary container %s before releasing lease: %w", service, err)
		}
	}
	if err := m.Runtime.markLocalLeaseFence(rec); err != nil {
		return "", err
	}
	return action, nil
}

// VetoLease durably persists vetoed_generation >= call.Generation on the
// standby so it will never grant another lease renewal for <= generation, and
// returns monotonic elapsed timing for the promotion barrier (ADR 0137).
// When call.ReleaseVeto is true, it lowers vetoed_generation back to
// call.Generation - 1 only if the standby is still in recovery (unpromoted) and
// the current veto matches call.Generation (ADR 0137 H3).
func (m *FailoverLeaseManager) VetoLease(ctx context.Context, call *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error) {
	p := call.GetReplica()
	dbID := p.GetDatabaseId()
	gen := call.GetGeneration()
	if dbID == "" || gen == 0 {
		return nil, errors.New("vetoing a failover lease requires a database ID and generation")
	}
	if call.GetReleaseVeto() {
		if m.Runtime != nil && m.Runtime.Client != nil && p.GetSlot() != "" {
			sctx, scancel := context.WithTimeout(ctx, failoverStatusTimeout)
			st, err := m.Runtime.status(sctx, call.GetScope(), p)
			scancel()
			if err != nil {
				return nil, fmt.Errorf("verify standby recovery before releasing failover veto: %w", err)
			}
			if !st.GetInRecovery() {
				return nil, errors.New("standby is no longer in recovery; cannot release failover veto")
			}
		}
		m.mu.Lock()
		m.initLocked()
		rec := m.records[dbID]
		var prep *preparedSave
		var err error
		var vetoed uint64
		if rec != nil {
			if rec.VetoedGeneration > gen {
				vetoed = rec.VetoedGeneration
				m.mu.Unlock()
				return nil, fmt.Errorf("cannot release veto for generation %d; newer generation %d is vetoed", gen, vetoed)
			}
			if rec.VetoedGeneration == gen {
				rec.VetoedGeneration = gen - 1
				prep, err = m.prepareSaveLocked(rec)
			}
			vetoed = rec.VetoedGeneration
		}
		m.mu.Unlock()
		if err == nil {
			err = m.flushPreparedSave(prep)
		}
		if err != nil {
			return nil, err
		}
		return m.vetoLeaseReply(dbID, vetoed), nil
	}

	m.mu.Lock()
	m.initLocked()
	rec := m.records[dbID]
	if rec == nil {
		rec = &FailoverLeaseRecord{DatabaseID: dbID, Scope: call.GetScope(), Service: p.GetService()}
		m.records[dbID] = rec
	}
	rec.VetoedGeneration = max(rec.VetoedGeneration, gen)
	rec.HighestGeneration = max(rec.HighestGeneration, gen)
	prep, err := m.prepareSaveLocked(rec)
	vetoed := rec.VetoedGeneration
	m.mu.Unlock()
	if err == nil {
		err = m.flushPreparedSave(prep)
	}
	if err != nil {
		return nil, err
	}
	return m.vetoLeaseReply(dbID, vetoed), nil
}

func (m *FailoverLeaseManager) vetoLeaseReply(dbID string, vetoed uint64) *agentv1.PostgresReplicaResult {
	// The veto already stops new grants. Date the reply after the durable
	// write and lock acquisition so their latency does not make a grant look newer.
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	rt := m.runtimeLocked(dbID)
	lastGrantAge := int64(-1)
	if rt.hasGranted {
		lastGrantAge = max(int64(0), (now - rt.lastGrantAt).Milliseconds())
	}
	return &agentv1.PostgresReplicaResult{
		VetoedGeneration: vetoed,
		LastGrantAgeMs:   lastGrantAge,
		AgentUptimeMs:    m.uptimeMsLocked(now),
	}
}

func (m *FailoverLeaseManager) uptimeMs() int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.uptimeMsLocked(m.now())
}

func (m *FailoverLeaseManager) uptimeMsLocked(now time.Duration) int64 {
	if now <= m.startedAt {
		return 0
	}
	return (now - m.startedAt).Milliseconds()
}

// HasArmedPrimary reports whether this agent currently tracks at least one
// armed primary database (used as an O(1) fast path in Docker start guards).
func (m *FailoverLeaseManager) HasArmedPrimary() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rec := range m.records {
		if m.applyLocalDisarmMarkerLocked(id) {
			continue
		}
		if rec.Armed && rec.Role == "primary" {
			return true
		}
	}
	return false
}

// ArmedRestartPolicy reports the saved container restart policy for a service
// currently armed as an automatic-failover primary on this server, so container
// reconciliation keeps Docker's policy at "no" without reporting drift.
func (m *FailoverLeaseManager) ArmedRestartPolicy(project, service string) (spec.RestartPolicy, uint32, bool) {
	if m == nil || project == "" || service == "" {
		return spec.RestartPolicy_RESTART_POLICY_UNSPECIFIED, 0, false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.records {
		if !rec.Armed || rec.Role != "primary" {
			continue
		}
		if docker.Project(rec.Scope) == project && rec.Service == service {
			pol := spec.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED
			switch rec.SavedRestartPolicy {
			case "no":
				pol = spec.RestartPolicy_RESTART_POLICY_NO
			case "on-failure":
				pol = spec.RestartPolicy_RESTART_POLICY_ON_FAILURE
			case "always":
				pol = spec.RestartPolicy_RESTART_POLICY_ALWAYS
			case "unless-stopped", "":
				pol = spec.RestartPolicy_RESTART_POLICY_UNLESS_STOPPED
			}
			//nolint:gosec // Docker restart retry counts are small non-negative integers.
			return pol, uint32(max(rec.SavedRestartRetries, 0)), true
		}
	}
	return spec.RestartPolicy_RESTART_POLICY_UNSPECIFIED, 0, false
}

// ReapplyKernelGuards re-installs the Layer 2 nftables table for every armed
// primary after an external firewall reload.
func (m *FailoverLeaseManager) ReapplyKernelGuards(ctx context.Context) error {
	if m == nil || m.Kernel == nil {
		return nil
	}
	m.SyncLocalDisarmMarkers()
	now := m.now()
	type entry struct {
		addr string
		port uint32
		ttl  time.Duration
	}
	m.mu.Lock()
	var list []entry
	for id, rec := range m.records {
		if m.applyLocalDisarmMarkerLocked(id) {
			continue
		}
		if !rec.Armed || rec.Role != "primary" || rec.ContainerAddress == "" || rec.ContainerPort == 0 {
			continue
		}
		var ttl time.Duration
		if !rec.LeaseExpired && !rec.LocallyFenced {
			if rt := m.state[id]; rt != nil && rt.leaseDeadline > now {
				ttl = rt.leaseDeadline - now
			}
		}
		list = append(list, entry{addr: rec.ContainerAddress, port: rec.ContainerPort, ttl: ttl})
	}
	m.mu.Unlock()
	var err error
	for _, item := range list {
		err = errors.Join(err, m.Kernel.Guard(ctx, item.addr, item.port, item.ttl))
	}
	return err
}

// CheckStart is invoked by ReplicaRuntime.guardStart before any container start
// on this server (Layer 3 reboot and desired-state guard, ADR 0137).
func (m *FailoverLeaseManager) CheckStart(_ context.Context, c *docker.Container) error {
	if m == nil || c == nil {
		return nil
	}
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, rec := range m.records {
		m.applyLocalDisarmMarkerLocked(id)
		if !rec.Armed || rec.Role != "primary" {
			// A disarmed record that was locally fenced only blocks the specific
			// fenced container ID or primary volume, never a newly created
			// container/volume sharing the same service labels (ADR 0137 E2).
			if rec.LocallyFenced && containerMatchesExactLease(c, rec) {
				return errPrimaryFenced
			}
			continue
		}
		if !containerMatchesLease(c, rec) {
			continue
		}
		if rec.LocallyFenced {
			return errPrimaryFenced
		}
		rt := m.state[rec.DatabaseID]
		if rec.LeaseExpired || rt == nil || rt.leaseDeadline <= now {
			return ErrFailoverLeaseRequired
		}
	}
	return nil
}

func containerMatchesExactLease(c *docker.Container, rec *FailoverLeaseRecord) bool {
	if rec.ContainerID != "" && c.ID == rec.ContainerID {
		return true
	}
	if rec.PrimaryVolume != "" {
		for _, mount := range c.Mounts {
			if mount.Type == "volume" && mount.RW && mount.Name == rec.PrimaryVolume {
				return true
			}
		}
	}
	return false
}

func containerMatchesLease(c *docker.Container, rec *FailoverLeaseRecord) bool {
	if containerMatchesExactLease(c, rec) {
		return true
	}
	if rec.Scope != "" && rec.Service != "" &&
		c.Config.Labels[docker.LabelProject] == docker.Project(rec.Scope) &&
		c.Config.Labels[docker.LabelService] == rec.Service {
		return true
	}
	return false
}

// LeaseValid reports whether databaseID currently holds an unexpired write
// lease on this agent.
func (m *FailoverLeaseManager) LeaseValid(databaseID string) (bool, time.Duration) {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.records[databaseID]
	rt := m.state[databaseID]
	if rec == nil || !rec.Armed || rec.Role != "primary" || rec.LeaseExpired || rec.LocallyFenced || rt == nil || rt.leaseDeadline <= now {
		return false, 0
	}
	return true, rt.leaseDeadline - now
}

// RecordSnapshot returns a copy of databaseID's persisted record for tests and diagnostics.
func (m *FailoverLeaseManager) RecordSnapshot(databaseID string) (FailoverLeaseRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.records[databaseID]
	if rec == nil {
		return FailoverLeaseRecord{}, false
	}
	cp := *rec
	cp.LeaseKey = slices.Clone(rec.LeaseKey)
	return cp, true
}

// AttachStream connects the current control-plane stream sender so primary
// lease renewals and standby witness reports flow while the stream is up.
// Returns a detach function to call when the stream ends.
func (m *FailoverLeaseManager) AttachStream(send func(*agentv1.ConnectRequest) error) func() {
	m.streamMu.Lock()
	m.streamSend = send
	m.streamMu.Unlock()
	m.signal(m.wakeRenew)
	m.signal(m.wakeWitness)
	return func() {
		m.streamMu.Lock()
		m.streamSend = nil
		waiters := m.waiters
		m.waiters = make(map[string]controlLeaseWaiter)
		m.streamMu.Unlock()
		for _, w := range waiters {
			close(w.ch)
		}
	}
}

// HandleControlReply delivers a DatabaseLeaseReply from the control plane
// stream to a waiting primary renewal, or processes an unsolicited revocation.
func (m *FailoverLeaseManager) HandleControlReply(ctx context.Context, reply *agentv1.DatabaseLeaseReply) {
	if reply == nil {
		return
	}
	nonceKey := hex.EncodeToString(reply.GetNonce())
	m.streamMu.Lock()
	w, ok := m.waiters[nonceKey]
	if ok {
		delete(m.waiters, nonceKey)
	}
	m.streamMu.Unlock()
	if ok {
		select {
		case w.ch <- reply:
		default:
		}
		return
	}
	if reply.GetRevoked() && reply.GetDatabaseId() != "" {
		m.handleRevoked(ctx, reply.GetDatabaseId(), reply.GetCurrentGeneration())
	}
}

// Run executes the agent's autonomous failover loops (primary lease renewal
// and 27 s self-fence watchdog, standby UDP 51827 responder, witness reporter,
// and M2 Docker restart supervision) until ctx is cancelled.
func (m *FailoverLeaseManager) Run(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	defer m.stopAllFenceTimers()

	m.reinstallGuardsOnStart(ctx)
	var wg sync.WaitGroup
	wg.Add(5)
	go func() {
		defer wg.Done()
		m.runPrimaryLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		m.runWitnessLoop(ctx)
	}()
	go func() {
		defer wg.Done()
		m.runUDPManager(ctx)
	}()
	go func() {
		defer wg.Done()
		m.SuperviseDocker(ctx)
	}()
	go func() {
		defer wg.Done()
		m.runLocalDisarmWatcher(ctx)
	}()
	wg.Wait()
	m.closeUDP()
}

// reinstallGuardsOnStart restores kernel guards and Layer 1 self-fence timers
// for armed primaries loaded from disk on agent start. Within the same Linux
// boot, an unexpired persisted lease keeps its remaining kernel TTL (zero
// dropped packets across agent restarts) and rearms Layer 1; a lease that
// already expired during this boot self-fences immediately; after a host reboot
// (different boot ID), the kernel guard starts fail-closed with TTL 0 (ADR 0137 M3).
func (m *FailoverLeaseManager) reinstallGuardsOnStart(ctx context.Context) {
	now := m.now()
	curBootID := m.bootID()
	type startupGuard struct {
		rec       FailoverLeaseRecord
		ttl       time.Duration
		selfFence bool
	}
	m.mu.Lock()
	var primaries []startupGuard
	for _, rec := range m.records {
		if !rec.Armed || rec.Role != "primary" || rec.LocallyFenced {
			continue
		}
		rt := m.runtimeLocked(rec.DatabaseID)
		cp := *rec
		cp.LeaseKey = slices.Clone(rec.LeaseKey)
		sameBoot := curBootID != "" && rec.BootID == curBootID && rec.PersistedDeadlineNs > 0
		switch {
		case sameBoot && !rec.LeaseExpired:
			deadline := time.Duration(rec.PersistedDeadlineNs)
			if deadline > now {
				remaining := deadline - now
				rt.leaseDeadline = deadline
				rt.cachedContainerRunning = true
				if remaining <= m.selfFenceMargin() {
					rt.selfFencing = true
					primaries = append(primaries, startupGuard{rec: cp, ttl: 0, selfFence: true})
				} else {
					m.rearmSelfFenceTimerLocked(rec.DatabaseID)
					primaries = append(primaries, startupGuard{rec: cp, ttl: remaining})
				}
			} else {
				// Lease expired on this boot while the agent was down: fail closed
				// and stop the container immediately so in-container writers halt too.
				rt.leaseDeadline = 0
				rt.selfFencing = true
				primaries = append(primaries, startupGuard{rec: cp, ttl: 0, selfFence: true})
			}
		default:
			rt.leaseDeadline = 0
			m.stopFenceTimerLocked(rt)
			primaries = append(primaries, startupGuard{rec: cp, ttl: 0})
		}
	}
	m.mu.Unlock()
	for i := range primaries {
		g := &primaries[i]
		if m.Kernel != nil && g.rec.ContainerAddress != "" && g.rec.ContainerPort > 0 {
			if err := m.Kernel.Guard(ctx, g.rec.ContainerAddress, g.rec.ContainerPort, g.ttl); err != nil && m.Logger != nil {
				m.Logger.WarnContext(ctx, "can't restore failover kernel lease guard on startup", "database", g.rec.Service, "error", err)
			}
		}
		if g.selfFence {
			m.executeSelfFence(ctx, &g.rec)
		}
	}
	m.clearAllPendingSync(ctx)
}

func (m *FailoverLeaseManager) runPrimaryLoop(ctx context.Context) {
	tick := time.NewTicker(250 * time.Millisecond)
	defer tick.Stop()
	for {
		m.dispatchPrimaries(ctx, nil)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-m.wakeRenew:
		}
	}
}

// stepPrimaries runs one parallel dispatch cycle and waits for the dispatched
// per-database goroutines to finish (used by deterministic unit tests).
func (m *FailoverLeaseManager) stepPrimaries(ctx context.Context) {
	var wg sync.WaitGroup
	m.dispatchPrimaries(ctx, &wg)
	wg.Wait()
}

// dispatchPrimaries launches Layer 1 self-fencing and lease renewals in
// parallel per armed primary so multiple databases never block each other
// (ADR 0137 H5). When wg is non-nil, spawned goroutines register with wg.
func (m *FailoverLeaseManager) dispatchPrimaries(ctx context.Context, wg *sync.WaitGroup) {
	now := m.now()
	var toRenew []*FailoverLeaseRecord
	var toSelfFence []*FailoverLeaseRecord

	m.mu.Lock()
	for id, rec := range m.records {
		if m.applyLocalDisarmMarkerLocked(id) {
			continue
		}
		if !rec.Armed || rec.Role != "primary" || rec.LocallyFenced {
			continue
		}
		rt := m.runtimeLocked(rec.DatabaseID)
		remaining := rt.leaseDeadline - now
		// Layer 1 self-fence at L - 3 s (27 s into a 30 s lease).
		if !rec.LeaseExpired && rt.leaseDeadline > 0 && remaining <= m.selfFenceMargin() && !rt.selfFencing {
			rt.selfFencing = true
			m.stopFenceTimerLocked(rt)
			cp := *rec
			cp.LeaseKey = slices.Clone(rec.LeaseKey)
			toSelfFence = append(toSelfFence, &cp)
			continue
		}
		if rt.renewInFlight {
			continue
		}
		interval := m.renewInterval()
		if rec.LeaseExpired || remaining <= m.urgentRemaining() {
			interval = m.urgentInterval()
		}
		if rt.lastRenewAttempt == 0 || now-rt.lastRenewAttempt >= interval {
			rt.lastRenewAttempt = now
			rt.renewInFlight = true
			cp := *rec
			cp.LeaseKey = slices.Clone(rec.LeaseKey)
			toRenew = append(toRenew, &cp)
		}
	}
	m.mu.Unlock()

	for _, rec := range toSelfFence {
		if wg != nil {
			wg.Add(1)
		}
		go func(r *FailoverLeaseRecord) {
			if wg != nil {
				defer wg.Done()
			}
			m.executeSelfFence(ctx, r)
		}(rec)
	}
	for _, rec := range toRenew {
		if wg != nil {
			wg.Add(1)
		}
		go func(r *FailoverLeaseRecord) {
			defer func() {
				m.mu.Lock()
				if rt := m.state[r.DatabaseID]; rt != nil {
					rt.renewInFlight = false
				}
				m.mu.Unlock()
				if wg != nil {
					wg.Done()
				}
			}()
			m.renewPrimary(ctx, r)
		}(rec)
	}
}

// renewPrimary sends a pre-send-anchored renewal concurrently to the control
// plane (over mTLS stream) and to the standby (over WireGuard UDP 51827).
// It never calls Docker or performs disk I/O before sending (ADR 0137 H5, E8).
func (m *FailoverLeaseManager) renewPrimary(ctx context.Context, rec *FailoverLeaseRecord) {
	tReqSent := m.now()
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return
	}

	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(rec.DatabaseID) {
		m.mu.Unlock()
		return
	}
	curCheck := m.records[rec.DatabaseID]
	if curCheck == nil || !curCheck.Armed || curCheck.Role != "primary" || curCheck.Generation != rec.Generation || curCheck.LocallyFenced {
		m.mu.Unlock()
		return
	}
	rt := m.runtimeLocked(rec.DatabaseID)
	remainingMs := max(int64(0), (rt.leaseDeadline - tReqSent).Milliseconds())
	peerRecent := rt.lastPeerRenew > 0 && tReqSent-rt.lastPeerRenew <= m.leaseDuration()/2
	containerRunning := rt.cachedContainerRunning
	stopPending := curCheck.LeaseExpired
	wal := rt.walSample
	acknowledgedGrant := rt.lastControlGrantNonce
	m.mu.Unlock()

	walAgeMs := int64(-1)
	if wal.sampledAt > 0 && tReqSent >= wal.sampledAt {
		walAgeMs = (tReqSent - wal.sampledAt).Milliseconds()
	}

	type outcome struct {
		source     string
		granted    bool
		revoked    bool
		currentGen uint64
	}
	results := make(chan outcome, 2)
	var wg sync.WaitGroup

	// 1. Control plane renewal over mTLS stream.
	wg.Add(1)
	go func() {
		defer wg.Done()
		reply, sent := m.renewControl(ctx, rec, nonce[:], tReqSent, acknowledgedGrant, remainingMs, peerRecent, containerRunning, stopPending, wal, walAgeMs)
		if reply == nil {
			if sent {
				m.noteMissedControlRenew(ctx, rec.DatabaseID, rec.Service)
			}
			return
		}
		m.clearMissedControlRenew(rec.DatabaseID)
		if reply.GetClearSynchronous() {
			m.scheduleClearLiveSyncStandby(ctx, rec.DatabaseID)
		}
		results <- outcome{
			source:     "control",
			granted:    reply.GetGranted(),
			revoked:    reply.GetRevoked(),
			currentGen: reply.GetCurrentGeneration(),
		}
	}()

	// 2. Peer standby renewal over WireGuard UDP 51827.
	if rec.PeerMeshIP != "" && len(rec.LeaseKey) == 32 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			pkt, ok := m.renewPeerUDP(ctx, rec, nonce, stopPending)
			if !ok {
				return
			}
			results <- outcome{
				source:     "standby",
				granted:    pkt.Granted,
				revoked:    pkt.Revoked,
				currentGen: pkt.Generation,
			}
		}()
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	var anyGranted bool
	var controlGranted, peerGranted bool
	for res := range results {
		if res.revoked {
			m.handleRevoked(ctx, rec.DatabaseID, res.currentGen)
			return
		}
		if res.granted {
			// Pre-send anchoring: reject replies whose RTT exceeded renewTimeout.
			if m.now()-tReqSent <= m.renewTimeout() {
				anyGranted = true
				if res.source == "control" {
					controlGranted = true
				} else {
					peerGranted = true
				}
			}
		}
	}

	if !anyGranted {
		return
	}

	newDeadline := tReqSent + m.leaseDuration()
	curBootID := m.bootID()
	var recovered bool
	var addr string
	var port uint32
	var prep *preparedSave
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(rec.DatabaseID) {
		m.mu.Unlock()
		return
	}
	cur := m.records[rec.DatabaseID]
	if cur != nil && cur.Armed && cur.Role == "primary" && cur.Generation == rec.Generation && !cur.LocallyFenced {
		rt := m.runtimeLocked(rec.DatabaseID)
		if newDeadline > rt.leaseDeadline {
			rt.leaseDeadline = newDeadline
			cur.BootID = curBootID
			cur.PersistedDeadlineNs = int64(newDeadline)
		}
		if controlGranted {
			rt.lastControlRenew = tReqSent
			rt.lastControlGrantNonce = nonce
		}
		if peerGranted {
			rt.lastPeerRenew = tReqSent
		}
		recovered = cur.LeaseExpired
		if !recovered {
			m.rearmSelfFenceTimerLocked(rec.DatabaseID)
			addr, port = cur.ContainerAddress, cur.ContainerPort
		}
		prep, _ = m.prepareSaveLocked(cur)
	}
	m.mu.Unlock()

	if m.Kernel != nil && addr != "" && port > 0 {
		remaining := max(time.Second, newDeadline-m.now())
		if err := m.Kernel.Refresh(ctx, addr, port, remaining); err != nil {
			_ = m.Kernel.Guard(ctx, addr, port, remaining)
		}
	}
	// Persist updated deadline (and cleared LeaseExpired) AFTER refreshing the
	// kernel and without holding m.mu so slow disk never delays other renewals.
	// If a local-disarm marker appeared on disk during this in-flight renewal,
	// fail closed with DropActive (NEVER Unguard, ADR 0137 F1), sync the
	// marker cache so renewals stop, and skip restart.
	if err := m.flushPreparedSave(prep); errors.Is(err, errLocallyDisarmed) {
		if m.Kernel != nil && addr != "" && port > 0 {
			_ = m.Kernel.DropActive(ctx, addr, port)
		}
		m.SyncLocalDisarmMarkers()
		return
	}
	if recovered {
		m.retryExpiredPrimary(ctx, rec.DatabaseID)
	}
}

func (m *FailoverLeaseManager) noteMissedControlRenew(ctx context.Context, dbID, service string) {
	var warn bool
	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.missedControlRenews++
		if rt.missedControlRenews >= 3 && !rt.warnedOldControl {
			rt.warnedOldControl = true
			warn = true
		}
	}
	m.mu.Unlock()
	if warn && m.Logger != nil {
		m.Logger.WarnContext(ctx, "control server is not answering failover write-lease renewals while connected; check control-plane version", "database", service)
	}
}

func (m *FailoverLeaseManager) clearMissedControlRenew(dbID string) {
	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.missedControlRenews = 0
		rt.warnedOldControl = false
	}
	m.mu.Unlock()
}

func (m *FailoverLeaseManager) renewControl(ctx context.Context, rec *FailoverLeaseRecord, nonce []byte, sentAt time.Duration, acknowledgedGrant [16]byte, remainingMs int64, peerRecent, running, stopPending bool, wal primaryWALSample, walAgeMs int64) (*agentv1.DatabaseLeaseReply, bool) {
	m.streamMu.Lock()
	send := m.streamSend
	if send == nil {
		m.streamMu.Unlock()
		return nil, false
	}
	nonceKey := hex.EncodeToString(nonce)
	ch := make(chan *agentv1.DatabaseLeaseReply, 1)
	m.waiters[nonceKey] = controlLeaseWaiter{ch: ch}
	m.streamMu.Unlock()

	defer func() {
		m.streamMu.Lock()
		delete(m.waiters, nonceKey)
		m.streamMu.Unlock()
	}()

	req := &agentv1.DatabaseLeaseRenew{
		DatabaseId:           rec.DatabaseID,
		Generation:           rec.Generation,
		Nonce:                nonce,
		LeaseRemainingMs:     remainingMs,
		PeerRenewedRecently:  peerRecent,
		ContainerRunning:     running,
		PrimaryStopPending:   stopPending,
		PrimaryFlushLsn:      wal.primaryFlushLSN,
		ReplicaFlushLsn:      wal.replicaFlushLSN,
		FlushLagSeconds:      wal.flushLagSeconds,
		FlushLagBytes:        wal.flushLagBytes,
		WalSampleAgeMs:       walAgeMs,
		SyncState:            wal.syncState,
		ReplicaState:         wal.replicaState,
		LiveSyncStandbyNames: wal.liveSyncStandbyNames,
		SyncWaiters:          wal.syncWaiters,
		SyncSampled:          wal.syncSampled,
		SentBoottimeMs:       new(sentAt.Milliseconds()),
	}
	if acknowledgedGrant != ([16]byte{}) {
		req.AcknowledgedGrantNonce = acknowledgedGrant[:]
	}
	if rec.Engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		wal.reportEngineSample(req, walAgeMs)
	}
	err := send(&agentv1.ConnectRequest{
		Message: &agentv1.ConnectRequest_DatabaseLeaseRenew{
			DatabaseLeaseRenew: req,
		},
	})
	if err != nil {
		return nil, false
	}
	timer := time.NewTimer(m.renewTimeout())
	defer timer.Stop()
	select {
	case reply, ok := <-ch:
		if !ok {
			return nil, false
		}
		return reply, true
	case <-timer.C:
		return nil, true
	case <-ctx.Done():
		return nil, false
	}
}

func (m *FailoverLeaseManager) renewPeerUDP(ctx context.Context, rec *FailoverLeaseRecord, nonce [16]byte, stopPending bool) (leasePacket, bool) {
	peerAddr, err := netip.ParseAddr(stripPrefix(rec.PeerMeshIP))
	if err != nil || !peerAddr.Is4() {
		return leasePacket{}, false
	}
	reqBytes, err := encodeLeasePacket(leasePacket{
		Kind:        leaseKindRequest,
		StopPending: stopPending,
		Generation:  rec.Generation,
		DurationMs:  uint64(m.leaseDuration().Milliseconds()), //nolint:gosec // positive duration.
		DBHash:      hashDatabaseID(rec.DatabaseID),
		Nonce:       nonce,
	}, rec.LeaseKey)
	if err != nil {
		return leasePacket{}, false
	}
	var localUDP *net.UDPAddr
	if m.LocalMeshAddr != nil {
		if raw := stripPrefix(m.LocalMeshAddr()); raw != "" {
			if ip, err := netip.ParseAddr(raw); err == nil && ip.Is4() {
				localUDP = net.UDPAddrFromAddrPort(netip.AddrPortFrom(ip, 0))
			}
		}
	}
	remoteUDP := net.UDPAddrFromAddrPort(netip.AddrPortFrom(peerAddr, m.udpPort()))
	conn, err := net.DialUDP("udp4", localUDP, remoteUDP)
	if err != nil {
		return leasePacket{}, false
	}
	defer conn.Close()

	deadline := time.Now().Add(m.renewTimeout())
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = conn.SetDeadline(deadline)
	if _, err := conn.Write(reqBytes); err != nil {
		return leasePacket{}, false
	}
	var buf [leasePacketSize + 16]byte
	n, err := conn.Read(buf[:])
	if err != nil || n != leasePacketSize {
		return leasePacket{}, false
	}
	raw := buf[:n]
	if !verifyLeasePacketMAC(raw, rec.LeaseKey) {
		return leasePacket{}, false
	}
	pkt, err := decodeLeasePacketHeader(raw)
	if err != nil || pkt.Kind != leaseKindReply || pkt.Nonce != nonce || pkt.DBHash != hashDatabaseID(rec.DatabaseID) {
		return leasePacket{}, false
	}
	return pkt, true
}

// executeSelfFence runs Layer 1 self-fencing at L - 3 s (27 s): drops the
// kernel active entry FIRST (before any disk fsync), stops the primary
// container before the 30 s hard lease deadline, and persists lease-expired
// (ADR 0137 H5).
func (m *FailoverLeaseManager) executeSelfFence(ctx context.Context, rec *FailoverLeaseRecord) {
	defer func() {
		m.mu.Lock()
		if rt := m.state[rec.DatabaseID]; rt != nil {
			rt.selfFencing = false
		}
		m.mu.Unlock()
	}()
	if m.Logger != nil {
		m.Logger.WarnContext(ctx, "failover write lease expired; self-fencing primary database", "database", rec.Service, "generation", rec.Generation)
	}
	var prep *preparedSave
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(rec.DatabaseID) {
		m.mu.Unlock()
		return
	}
	if cur := m.records[rec.DatabaseID]; cur != nil && cur.Generation == rec.Generation {
		cur.LeaseExpired = true
		cur.PersistedDeadlineNs = 0
		if rt := m.state[rec.DatabaseID]; rt != nil {
			m.stopFenceTimerLocked(rt)
			rt.leaseDeadline = 0
			rt.cachedContainerRunning = false
		}
		prep, _ = m.prepareSaveLocked(cur)
	}
	m.mu.Unlock()

	fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if m.Kernel != nil && rec.ContainerAddress != "" && rec.ContainerPort > 0 {
		_ = m.Kernel.DropActive(fenceCtx, rec.ContainerAddress, rec.ContainerPort)
	}
	// Begin persisting the expired lease before touching the engine. A
	// stalled disk must not use up the deadline for stopping the container.
	saved := make(chan struct{})
	go func() {
		_ = m.flushPreparedSave(prep)
		close(saved)
	}()
	select {
	case <-saved:
	case <-time.After(100 * time.Millisecond):
	}
	m.stopPrimaryContainer(fenceCtx, rec)
}

// handleRevoked permanently fences a primary whose generation was superseded
// by a promotion on the standby.
func (m *FailoverLeaseManager) handleRevoked(ctx context.Context, dbID string, newerGen uint64) {
	m.mu.Lock()
	rec := m.records[dbID]
	if rec == nil || rec.Role != "primary" {
		m.mu.Unlock()
		return
	}
	rec.HighestGeneration = max(rec.HighestGeneration, newerGen)
	rec.LeaseExpired = true
	rec.LocallyFenced = true
	rec.Armed = false
	rec.LeaseKey = nil
	rec.BootID = ""
	rec.PersistedDeadlineNs = 0
	if rt := m.state[dbID]; rt != nil {
		m.stopFenceTimerLocked(rt)
		rt.leaseDeadline = 0
		rt.cachedContainerRunning = false
	}
	prep, _ := m.prepareSaveLocked(rec)
	cp := *rec
	m.mu.Unlock()

	if m.Logger != nil {
		m.Logger.WarnContext(ctx, "failover lease revoked; permanently fencing retired primary", "database", cp.Service, "newer_generation", newerGen)
	}
	fenceCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if m.Kernel != nil && cp.ContainerAddress != "" && cp.ContainerPort > 0 {
		_ = m.Kernel.DropActive(fenceCtx, cp.ContainerAddress, cp.ContainerPort)
	}
	m.stopPrimaryContainer(fenceCtx, &cp)
	_ = m.flushPreparedSave(prep)
	if m.Runtime != nil {
		_ = m.Runtime.markLocalLeaseFence(&cp)
	}
}

func (m *FailoverLeaseManager) inspectPrimaryContainer(ctx context.Context, rec *FailoverLeaseRecord) (*docker.Container, error) {
	if m.Runtime == nil || m.Runtime.Client == nil {
		return nil, nil
	}
	dctx, cancel := context.WithTimeout(ctx, failoverDockerTimeout)
	defer cancel()
	if rec.ContainerID != "" {
		c, err := m.Runtime.Client.InspectContainer(dctx, rec.ContainerID)
		if err == nil {
			return c, nil
		}
		if !docker.IsNotFound(err) || rec.LocallyFenced {
			return nil, err
		}
	}
	if rec.Scope != "" && rec.Service != "" {
		return m.Runtime.Client.ServiceContainer(dctx, docker.Project(rec.Scope), rec.Service)
	}
	return nil, nil
}

func (m *FailoverLeaseManager) stopPrimaryContainer(ctx context.Context, rec *FailoverLeaseRecord) {
	if m.Runtime == nil || m.Runtime.Client == nil {
		return
	}
	c, err := m.inspectPrimaryContainer(ctx, rec)
	if err != nil || c == nil {
		return
	}
	if c.HostConfig.RestartPolicy.Name != "no" {
		restartCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		_ = m.Runtime.Client.UpdateRestartPolicy(restartCtx, c.ID, docker.RestartPolicy{Name: "no"})
		cancel()
	}
	if !c.State.Running && !c.State.Restarting {
		return
	}
	// Best-effort 1 s engine write-stop before stopping the container with a 2 s timeout.
	m.quickEngineWriteStop(ctx, c, rec)
	if err := m.Runtime.Client.StopContainer(ctx, c.ID, 2*time.Second); err != nil {
		killCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
		defer cancel()
		_ = m.Runtime.Client.SignalContainer(killCtx, c.ID, "SIGKILL")
	}
}

func (m *FailoverLeaseManager) quickEngineWriteStop(ctx context.Context, c *docker.Container, rec *FailoverLeaseRecord) {
	engine := failoverEngineFor(rec.Engine)
	if m.Runtime == nil || engine == nil {
		return
	}
	qctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	engine.lockWrites(qctx, m.Runtime, c, rec)
}

// runUDPManager lazily opens and keeps UDP 51827 bound whenever at least one
// standby record exists on this server, and closes it when none does.
func (m *FailoverLeaseManager) runUDPManager(ctx context.Context) {
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		m.reconcileUDP(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-m.wakeUDP:
		}
	}
}

func (m *FailoverLeaseManager) needsUDPListener() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	need := false
	for _, rec := range m.records {
		if rec.Role == "standby" && (rec.Armed || rec.VetoedGeneration > 0) && len(rec.LeaseKey) == 32 {
			need = true
			break
		}
	}
	if !need {
		return "", false
	}
	host := ""
	if m.LocalMeshAddr != nil {
		host = stripPrefix(m.LocalMeshAddr())
	}
	if host == "" {
		return "", false
	}
	return net.JoinHostPort(host, strconv.Itoa(int(m.udpPort()))), true
}

func (m *FailoverLeaseManager) reconcileUDP(ctx context.Context) {
	want, ok := m.needsUDPListener()
	m.udpMu.Lock()
	if !ok {
		m.udpMu.Unlock()
		m.closeUDP()
		return
	}
	if m.udpConn != nil && m.udpBound == want {
		m.udpMu.Unlock()
		return
	}
	m.udpMu.Unlock()
	m.closeUDP()

	addr, err := net.ResolveUDPAddr("udp4", want)
	if err != nil {
		return
	}
	conn, err := net.ListenUDP("udp4", addr)
	if err != nil {
		if m.Logger != nil {
			m.Logger.WarnContext(ctx, "can't listen on failover UDP lease port", "address", want, "error", err)
		}
		return
	}
	lctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	m.udpMu.Lock()
	m.udpConn = conn
	m.udpBound = want
	m.udpStop = cancel
	m.udpDone = done
	m.udpMu.Unlock()

	go func() {
		defer close(done)
		m.serveUDP(lctx, conn)
	}()
}

// BoundUDPAddr returns the actual local address bound by the standby UDP
// listener (useful when tests bind port 0).
func (m *FailoverLeaseManager) BoundUDPAddr() string {
	m.udpMu.Lock()
	defer m.udpMu.Unlock()
	if m.udpConn == nil {
		return ""
	}
	return m.udpConn.LocalAddr().String()
}

func (m *FailoverLeaseManager) closeUDP() {
	m.udpMu.Lock()
	conn := m.udpConn
	stop := m.udpStop
	done := m.udpDone
	m.udpConn, m.udpBound, m.udpStop, m.udpDone = nil, "", nil, nil
	m.udpMu.Unlock()
	if stop != nil {
		stop()
	}
	if conn != nil {
		_ = conn.Close()
	}
	if done != nil {
		<-done
	}
}

func (m *FailoverLeaseManager) serveUDP(ctx context.Context, conn *net.UDPConn) {
	var buf [leasePacketSize + 16]byte
	for {
		n, remote, err := conn.ReadFromUDPAddrPort(buf[:])
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			continue
		}
		if n != leasePacketSize {
			continue
		}
		raw := buf[:n]
		pkt, err := decodeLeasePacketHeader(raw)
		if err != nil || pkt.Kind != leaseKindRequest {
			continue
		}
		reply, ok := m.handlePeerRequest(raw, pkt, remote.Addr())
		if !ok {
			continue
		}
		_, _ = conn.WriteToUDPAddrPort(reply, remote)
	}
}

func (m *FailoverLeaseManager) handlePeerRequest(raw []byte, req leasePacket, from netip.Addr) ([]byte, bool) {
	now := m.now()
	m.mu.Lock()
	var matched *FailoverLeaseRecord
	for _, rec := range m.records {
		if rec.Role != "standby" || len(rec.LeaseKey) != 32 {
			continue
		}
		if hashDatabaseID(rec.DatabaseID) != req.DBHash {
			continue
		}
		if rec.PeerMeshIP != "" {
			if expected, err := netip.ParseAddr(stripPrefix(rec.PeerMeshIP)); err == nil && expected != from {
				continue
			}
		}
		if !verifyLeasePacketMAC(raw, rec.LeaseKey) {
			continue
		}
		matched = rec
		break
	}
	if matched == nil {
		m.mu.Unlock()
		return nil, false
	}
	if m.applyLocalDisarmMarkerLocked(matched.DatabaseID) {
		m.mu.Unlock()
		return nil, false
	}

	reply := leasePacket{
		Kind:       leaseKindReply,
		DBHash:     req.DBHash,
		Nonce:      req.Nonce,
		DurationMs: uint64(m.leaseDuration().Milliseconds()), //nolint:gosec // positive duration.
	}
	key := slices.Clone(matched.LeaseKey)
	switch {
	case req.Generation <= matched.VetoedGeneration || req.Generation < matched.HighestGeneration:
		reply.Revoked = true
		reply.Generation = max(matched.VetoedGeneration, matched.HighestGeneration)
	case matched.Armed && req.Generation == matched.Generation:
		// Record grant timestamp BEFORE transmitting reply so last_grant_age_ms
		// never underestimates when P could have received a lease.
		rt := m.runtimeLocked(matched.DatabaseID)
		rt.lastGrantAt = now
		rt.hasGranted = true
		rt.peerStopPending = req.StopPending
		reply.Granted = true
		reply.Generation = matched.Generation
	default:
		m.mu.Unlock()
		return nil, false
	}
	m.mu.Unlock()

	encoded, err := encodeLeasePacket(reply, key)
	if err != nil {
		return nil, false
	}
	return encoded, true
}

func (m *FailoverLeaseManager) runWitnessLoop(ctx context.Context) {
	tick := time.NewTicker(m.renewInterval())
	defer tick.Stop()
	for {
		m.sendWitnessReports(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-m.wakeWitness:
		}
	}
}

func (m *FailoverLeaseManager) sendWitnessReports(ctx context.Context) {
	m.streamMu.Lock()
	send := m.streamSend
	m.streamMu.Unlock()
	if send == nil {
		return
	}

	now := m.now()
	type item struct {
		rec         FailoverLeaseRecord
		needStatus  bool
		lastGrant   int64
		uptime      int64
		cached      *agentv1.PostgresReplicaResult
		statusAt    time.Duration
		stopPending bool
	}
	var list []item
	m.mu.Lock()
	for _, rec := range m.records {
		if !rec.Armed || rec.Role != "standby" {
			continue
		}
		rt := m.runtimeLocked(rec.DatabaseID)
		lastGrant := int64(-1)
		if rt.hasGranted {
			lastGrant = max(int64(0), (now - rt.lastGrantAt).Milliseconds())
		}
		needStatus := rt.lastStandbyStatus == nil || now-rt.lastStatusCycle >= m.witnessStatusEvery()
		cp := *rec
		cp.LeaseKey = nil
		list = append(list, item{
			rec:         cp,
			needStatus:  needStatus,
			lastGrant:   lastGrant,
			uptime:      m.uptimeMsLocked(now),
			cached:      rt.lastStandbyStatus,
			statusAt:    rt.lastStatusRead,
			stopPending: rt.hasGranted && rt.peerStopPending,
		})
	}
	m.mu.Unlock()

	for i := range list {
		it := &list[i]
		st, statusAt := it.cached, it.statusAt
		if it.needStatus && m.Runtime != nil && m.Runtime.Client != nil {
			readAt := m.now()
			sctx, cancel := context.WithTimeout(ctx, failoverStatusTimeout)
			got, err := m.Runtime.statusWithFailoverPosition(sctx, it.rec.Scope, &spec.PostgresReplica{
				DatabaseId:     it.rec.DatabaseID,
				Service:        it.rec.Service,
				Slot:           it.rec.Slot,
				Engine:         it.rec.Engine,
				FirstUser:      it.rec.FirstUser,
				PrimaryAddress: it.rec.PrimaryAddress,
				Port:           it.rec.ContainerPort,
			}, true)
			cancel()
			// A failed read cannot refresh the last confirmed recovery state.
			st = nil
			if err == nil && got != nil {
				st, statusAt = got, readAt
				m.mu.Lock()
				if rt := m.state[it.rec.DatabaseID]; rt != nil && m.records[it.rec.DatabaseID].Generation == it.rec.Generation {
					rt.lastStandbyStatus = got
					rt.lastStatusRead = readAt
					rt.lastStatusCycle = now
				}
				m.mu.Unlock()
			}
		}
		reportAt := m.now()
		elapsed := max(int64(0), (reportAt - now).Milliseconds())
		if it.lastGrant >= 0 {
			it.lastGrant += elapsed
		}
		report := &agentv1.DatabaseWitnessReport{
			DatabaseId:         it.rec.DatabaseID,
			Generation:         it.rec.Generation,
			LastGrantAgeMs:     it.lastGrant,
			AgentUptimeMs:      it.uptime + elapsed,
			VetoedGeneration:   it.rec.VetoedGeneration,
			PrimaryStopPending: it.stopPending,
		}
		if st != nil {
			report.InRecovery = st.GetInRecovery()
			report.ReplicationState = st.GetState()
			report.LagSeconds = st.LagSeconds
			report.LagBytes = st.LagBytes
			report.ReceivedLsn = st.GetReceivedLsn()
			report.ReplayUnix = st.GetReplayUnix()
			report.ReceivedGtids = st.ReceivedGtids
			report.CacheReplId = st.GetCacheReplId()
			report.StatusAgeMs = new(max(int64(0), (reportAt - statusAt).Milliseconds()))
		}
		_ = send(&agentv1.ConnectRequest{
			Message: &agentv1.ConnectRequest_DatabaseWitnessReport{
				DatabaseWitnessReport: report,
			},
		})
	}
}

// SuperviseDocker watches Docker lifecycle events and reconciles on Docker
// daemon reconnects so an armed primary container with restart policy "no"
// restarts automatically after a Docker daemon restart or crash while its
// write lease is valid (ADR 0137 M2).
func (m *FailoverLeaseManager) SuperviseDocker(ctx context.Context) {
	if m.Runtime == nil || m.Runtime.Client == nil {
		<-ctx.Done()
		return
	}
	kick := make(chan struct{}, 1)
	trigger := func() {
		select {
		case kick <- struct{}{}:
		default:
		}
	}
	// Watch Docker events in a background goroutine; reconnect with backoff if
	// Docker restarts.
	go func() {
		backoff := 500 * time.Millisecond
		for ctx.Err() == nil {
			err := m.Runtime.Client.InventoryEvents(ctx, func() {
				backoff = 500 * time.Millisecond
				trigger()
			}, func(e docker.Event) {
				if e.Type == "container" && (e.Action == "die" || e.Action == "stop") {
					trigger()
				}
			})
			if ctx.Err() != nil {
				return
			}
			_ = err
			timer := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, 5*time.Second)
		}
	}()

	tick := time.NewTicker(m.superviseInterval())
	defer tick.Stop()
	for {
		m.superviseOnce(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-kick:
		}
	}
}

func (m *FailoverLeaseManager) mergeLocalDisarmMarkerFromDisk(dbID string) {
	if m == nil || m.Dir == "" || dbID == "" {
		return
	}
	marker, ok := m.readLocalDisarmMarkerOnDisk(dbID)
	if !ok {
		return
	}
	m.mu.Lock()
	m.initLocked()
	if cur, exists := m.localDisarmed[dbID]; !exists || marker.Generation >= cur.Generation {
		m.localDisarmed[dbID] = *marker
	}
	m.applyLocalDisarmMarkerLocked(dbID)
	m.mu.Unlock()
}

func (m *FailoverLeaseManager) superviseOnce(ctx context.Context) {
	m.mu.Lock()
	var ids, expired []string
	var pendingSyncIDs []string
	for id, rec := range m.records {
		if m.applyLocalDisarmMarkerLocked(id) {
			continue
		}
		switch {
		case rec.Role == "primary" && rec.LeaseExpired && (rec.Armed || rec.LocallyFenced && rec.ContainerID != "" && m.runtimeLocked(id).retiredStopGeneration != rec.Generation):
			expired = append(expired, id)
		case rec.Armed && rec.Role == "primary" && !rec.LocallyFenced:
			ids = append(ids, id)
		case !rec.Armed && pendingSyncClearEligible(rec):
			pendingSyncIDs = append(pendingSyncIDs, id)
		}
	}
	m.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func(dbID string) {
			defer wg.Done()
			m.ensurePrimaryRunning(ctx, dbID)
		}(id)
	}
	for _, id := range expired {
		wg.Go(func() { m.retryExpiredPrimary(ctx, id) })
	}
	for _, id := range pendingSyncIDs {
		wg.Add(1)
		go func(dbID string) {
			defer wg.Done()
			m.clearPendingSync(ctx, dbID)
		}(id)
	}
	wg.Wait()
}

// Reapply the write lock and retry Docker while expired. A renewed lease
// reopens the gate only after the fenced process stopped, so SQL restarts
// without transient read-only flags and caches restart without a write pause.
func (m *FailoverLeaseManager) retryExpiredPrimary(ctx context.Context, dbID string) {
	m.mergeLocalDisarmMarkerFromDisk(dbID)
	m.mu.Lock()
	rec, rt := m.records[dbID], m.state[dbID]
	if m.applyLocalDisarmMarkerLocked(dbID) || rec == nil || rt == nil || rec.Role != "primary" ||
		!rec.LeaseExpired || !rec.Armed && (!rec.LocallyFenced || rec.ContainerID == "") || rt.selfFencing {
		m.mu.Unlock()
		return
	}
	rt.selfFencing = true
	cp := *rec
	m.mu.Unlock()
	stopping := true
	defer func() {
		if !stopping {
			return
		}
		m.mu.Lock()
		if m.state[dbID] == rt {
			rt.selfFencing = false
		}
		m.mu.Unlock()
	}()

	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	m.stopPrimaryContainer(dctx, &cp)
	c, err := m.inspectPrimaryContainer(dctx, &cp)
	if err != nil && !docker.IsNotFound(err) || c != nil && (c.State.Running || c.State.Restarting) {
		return
	}
	if cp.LocallyFenced {
		m.mu.Lock()
		if cur := m.records[dbID]; cur == rec && cur.LocallyFenced && cur.Generation == cp.Generation {
			rt.retiredStopGeneration = cp.Generation
		}
		m.mu.Unlock()
		return
	}

	m.mergeLocalDisarmMarkerFromDisk(dbID)
	m.mu.Lock()
	remaining := rt.leaseDeadline - m.now()
	if m.applyLocalDisarmMarkerLocked(dbID) || m.records[dbID] != rec || rec.Generation != cp.Generation || !rec.Armed ||
		!rec.LeaseExpired || rec.LocallyFenced || remaining <= m.selfFenceMargin() {
		m.mu.Unlock()
		return
	}
	addr, port := rec.ContainerAddress, rec.ContainerPort
	m.mu.Unlock()

	if m.Kernel != nil && addr != "" && port > 0 {
		if err := m.Kernel.Refresh(dctx, addr, port, remaining); err != nil {
			if err := m.Kernel.Guard(dctx, addr, port, remaining); err != nil {
				return
			}
		}
	}
	m.mergeLocalDisarmMarkerFromDisk(dbID)
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) || m.records[dbID] != rec || rec.Generation != cp.Generation || !rec.Armed ||
		rec.LocallyFenced || rt.leaseDeadline-m.now() <= m.selfFenceMargin() {
		m.mu.Unlock()
		m.dropExpiredGuard(ctx, addr, port)
		return
	}
	rec.LeaseExpired = false
	// The stop is complete. Let the new lease timer fence independently
	// while the recovered record is saved or Docker is starting the primary.
	rt.selfFencing = false
	stopping = false
	m.rearmSelfFenceTimerLocked(dbID)
	prep, _ := m.prepareSaveLocked(rec)
	m.mu.Unlock()
	if err := m.flushPreparedSave(prep); errors.Is(err, errLocallyDisarmed) {
		m.dropExpiredGuard(ctx, addr, port)
		m.SyncLocalDisarmMarkers()
		return
	}
	m.ensurePrimaryRunning(ctx, dbID)
}

func (m *FailoverLeaseManager) dropExpiredGuard(ctx context.Context, address string, port uint32) {
	if m.Kernel != nil && address != "" && port > 0 {
		_ = m.Kernel.DropActive(ctx, address, port)
	}
}

func (m *FailoverLeaseManager) ensurePrimaryRunning(ctx context.Context, dbID string) {
	if m.Runtime == nil || m.Runtime.Client == nil {
		if m.SamplePrimaryWAL != nil {
			m.refreshPrimaryWAL(ctx, dbID)
		}
		return
	}
	now := m.now()
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) {
		m.mu.Unlock()
		return
	}
	rec := m.records[dbID]
	rt := m.state[dbID]
	if rec == nil || !rec.Armed || rec.Role != "primary" || rec.LeaseExpired || rec.LocallyFenced || rt == nil || rt.leaseDeadline <= now {
		m.mu.Unlock()
		return
	}
	if rt.nextRestartAttempt > now {
		m.mu.Unlock()
		return
	}
	cp := *rec
	m.mu.Unlock()

	if m.IsDesiredStopped != nil && m.IsDesiredStopped(cp.Scope, cp.Service) {
		return
	}
	c, err := m.inspectPrimaryContainer(ctx, &cp)
	if err != nil || c == nil {
		return
	}
	if m.IsDesiredStoppedContainer != nil && m.IsDesiredStoppedContainer(c.ID) {
		return
	}
	m.syncPrimaryContainer(ctx, dbID, c)
	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.cachedContainerRunning = c.State.Running
	}
	m.mu.Unlock()
	if c.State.Running {
		m.mu.Lock()
		if rt := m.state[dbID]; rt != nil {
			if rt.runningObservedFrom == 0 {
				rt.runningObservedFrom = now
			} else if now-rt.runningObservedFrom >= 10*time.Second {
				rt.restartBackoff = 0
				rt.nextRestartAttempt = 0
			}
		}
		m.mu.Unlock()
		if cp.ClearSyncPending {
			m.clearPendingSync(ctx, dbID)
		}
		m.refreshPrimaryWAL(ctx, dbID)
		return
	}
	if c.State.Paused {
		return
	}
	// Local disarm either publishes its marker before this check or waits for
	// the start to finish and stops the primary before releasing the lease.
	release, err := m.lockPrimaryRestart(ctx, dbID, false)
	if err != nil {
		return
	}
	defer release()
	m.mergeLocalDisarmMarkerFromDisk(dbID)
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) {
		m.mu.Unlock()
		return
	}
	curRec := m.records[dbID]
	curRT := m.state[dbID]
	if curRec == nil || !curRec.Armed || curRec.Role != "primary" || curRec.LeaseExpired || curRec.LocallyFenced || curRT == nil || curRT.leaseDeadline <= m.now() {
		m.mu.Unlock()
		return
	}
	m.mu.Unlock()
	// StartContainer goes through GuardStart, which re-verifies LeaseValid.
	startCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	err = m.Runtime.Client.StartContainer(startCtx, c.ID)
	cancel()

	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.runningObservedFrom = 0
		if err != nil {
			if rt.restartBackoff == 0 {
				rt.restartBackoff = time.Second
			} else {
				rt.restartBackoff = min(rt.restartBackoff*2, 15*time.Second)
			}
			rt.nextRestartAttempt = m.now() + rt.restartBackoff
		} else {
			rt.cachedContainerRunning = true
			rt.nextRestartAttempt = 0
		}
	}
	m.mu.Unlock()
	if err != nil && m.Logger != nil {
		m.Logger.WarnContext(ctx, "can't restart failover-armed primary container yet", "database", cp.Service, "error", err)
	}
	if err == nil && cp.ClearSyncPending {
		m.clearPendingSync(ctx, dbID)
	}
}

// InvalidateWALSample clears the cached primary WAL and synchronous replication
// sample so the next supervisor/renewal cycle reads fresh PostgreSQL state.
func (m *FailoverLeaseManager) InvalidateWALSample(dbID string) {
	if m == nil || dbID == "" {
		return
	}
	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.walSample.sampledAt = 0
	}
	m.mu.Unlock()
	m.signal(m.wakeRenew)
}

// scheduleClearLiveSyncStandby clears a leftover Dockwell synchronous_standby_names
// setting asynchronously off the renewal hot path when the control plane reports
// desired state is not synchronous (ADR 0137 Slice 2, S4).
func (m *FailoverLeaseManager) scheduleClearLiveSyncStandby(ctx context.Context, dbID string) {
	if m == nil || m.Runtime == nil || dbID == "" {
		return
	}
	m.mu.Lock()
	rec := m.records[dbID]
	rt := m.state[dbID]
	if rec == nil || rt == nil || rec.Role != "primary" || rec.LocallyFenced || rec.Engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED || rt.clearingSync {
		m.mu.Unlock()
		return
	}
	rt.clearingSync = true
	cp := *rec
	runCtx := m.runCtx
	m.mu.Unlock()
	if runCtx == nil {
		runCtx = ctx
	}
	go func() {
		defer func() {
			m.mu.Lock()
			if curRT := m.state[dbID]; curRT != nil {
				curRT.clearingSync = false
			}
			m.mu.Unlock()
		}()
		cctx, cancel := context.WithTimeout(runCtx, failoverDockerTimeout)
		defer cancel()
		cid := cp.ContainerID
		if cid == "" && m.Runtime.Client != nil {
			if c, err := m.Runtime.Client.ServiceContainer(cctx, docker.Project(cp.Scope), cp.Service); err == nil && c.State.Running {
				cid = c.ID
			}
		}
		if cid == "" {
			return
		}
		if err := m.Runtime.resetDockwellSyncStandby(cctx, cid, cp.FirstUser, cp.Slot); err != nil {
			if m.Logger != nil {
				m.Logger.WarnContext(cctx, "can't clear leftover primary synchronous replication setting", "database", cp.Service, "error", err)
			}
			return
		}
		m.InvalidateWALSample(dbID)
		m.refreshPrimaryWAL(cctx, dbID)
	}()
}

// SamplePrimaryWALNow forces a fresh primary WAL and synchronous replication
// sample for dbID and returns the resulting DatabaseLeaseRenew payload.
func (m *FailoverLeaseManager) SamplePrimaryWALNow(ctx context.Context, dbID string) (*agentv1.DatabaseLeaseRenew, error) {
	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.walSample.sampledAt = 0
	}
	m.mu.Unlock()
	m.refreshPrimaryWAL(ctx, dbID)
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	rec := m.records[dbID]
	rt := m.state[dbID]
	if rec == nil || rt == nil {
		return nil, errors.New("no primary failover lease record for database")
	}
	wal := rt.walSample
	walAgeMs := int64(-1)
	if wal.sampledAt > 0 && now >= wal.sampledAt {
		walAgeMs = (now - wal.sampledAt).Milliseconds()
	}
	out := &agentv1.DatabaseLeaseRenew{
		DatabaseId:           rec.DatabaseID,
		Generation:           rec.Generation,
		ContainerRunning:     true,
		PrimaryFlushLsn:      wal.primaryFlushLSN,
		ReplicaFlushLsn:      wal.replicaFlushLSN,
		FlushLagSeconds:      wal.flushLagSeconds,
		FlushLagBytes:        wal.flushLagBytes,
		WalSampleAgeMs:       walAgeMs,
		SyncState:            wal.syncState,
		ReplicaState:         wal.replicaState,
		LiveSyncStandbyNames: wal.liveSyncStandbyNames,
		SyncWaiters:          wal.syncWaiters,
		SyncSampled:          wal.syncSampled,
	}
	if rec.Engine != spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED {
		wal.reportEngineSample(out, walAgeMs)
	}
	return out, nil
}

func pendingSyncClearEligible(rec *FailoverLeaseRecord) bool {
	return rec != nil &&
		rec.ClearSyncPending &&
		!rec.LocallyFenced &&
		rec.Engine == spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED &&
		rec.Role != "standby" &&
		rec.LastRole != "standby"
}

// MarkPendingSyncClear persists ClearSyncPending on the database's lease record
// when OPERATION_SET_SYNC(false) could not clear PostgreSQL's synchronous
// setting immediately (for example while PostgreSQL was stopped), so the agent
// clears it as soon as PostgreSQL runs (ADR 0137 Slice 2, T2).
func (m *FailoverLeaseManager) MarkPendingSyncClear(dbID, scope, service, slot, firstUser, containerID string) error {
	if m == nil || dbID == "" {
		return nil
	}
	m.mu.Lock()
	m.initLocked()
	rec := m.records[dbID]
	if rec == nil {
		rec = &FailoverLeaseRecord{
			DatabaseID: dbID,
			LastRole:   "primary",
			Engine:     spec.ReplicaEngine_REPLICA_ENGINE_UNSPECIFIED,
		}
		m.records[dbID] = rec
	}
	if rec.Scope == "" {
		rec.Scope = scope
	}
	if rec.Service == "" {
		rec.Service = service
	}
	if slot != "" {
		rec.Slot = slot
	}
	if firstUser != "" {
		rec.FirstUser = firstUser
	}
	if containerID != "" {
		rec.ContainerID = containerID
	}
	if rec.LastRole == "" {
		rec.LastRole = "primary"
	}
	rec.ClearSyncPending = true
	prep, err := m.prepareSaveLocked(rec)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	return m.flushPreparedSave(prep)
}

// LogDeferredPendingSyncOnce logs a deferred pending sync clear warning at
// most once per pending cycle so supervisor ticks do not spam while PostgreSQL
// finishes starting up (ADR 0137 Slice 2, U1).
func (m *FailoverLeaseManager) LogDeferredPendingSyncOnce(ctx context.Context, dbID, service string, err error) {
	if m == nil || dbID == "" {
		return
	}
	m.mu.Lock()
	rt := m.runtimeLocked(dbID)
	shouldLog := !rt.warnedPendingSync
	rt.warnedPendingSync = true
	m.mu.Unlock()
	if shouldLog && m.Logger != nil {
		m.Logger.WarnContext(ctx, "deferring primary synchronous replication clear until PostgreSQL accepts connections", "database", service, "error", err)
	}
}

// ClearPendingSyncFlag clears a persisted ClearSyncPending flag once an
// explicit OPERATION_SET_SYNC has applied desired state live on PostgreSQL.
func (m *FailoverLeaseManager) ClearPendingSyncFlag(dbID string) {
	if m == nil || dbID == "" {
		return
	}
	m.mu.Lock()
	if rt := m.state[dbID]; rt != nil {
		rt.warnedPendingSync = false
	}
	rec := m.records[dbID]
	if rec == nil || !rec.ClearSyncPending {
		m.mu.Unlock()
		return
	}
	rec.ClearSyncPending = false
	prep, err := m.prepareSaveLocked(rec)
	m.mu.Unlock()
	if err == nil {
		_ = m.flushPreparedSave(prep)
	}
}

// HasPendingSyncClear reports whether any primary record on this server is
// waiting for PostgreSQL to run so Dockwell can clear a leftover
// synchronous_standby_names setting (ADR 0137 Slice 2, T2).
func (m *FailoverLeaseManager) HasPendingSyncClear() bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, rec := range m.records {
		if pendingSyncClearEligible(rec) {
			return true
		}
	}
	return false
}

// OnContainerStarted runs after Docker starts container cid and clears any
// pending leftover synchronous_standby_names setting for that database once
// PostgreSQL accepts queries (ADR 0137 Slice 2, T2).
func (m *FailoverLeaseManager) OnContainerStarted(cid string) {
	if m == nil || cid == "" || m.Runtime == nil || m.Runtime.Client == nil {
		return
	}
	m.mu.Lock()
	var matched []string
	var fallback []string
	for id, rec := range m.records {
		if !pendingSyncClearEligible(rec) {
			continue
		}
		if rec.ContainerID == cid {
			matched = append(matched, id)
		} else {
			fallback = append(fallback, id)
		}
	}
	runCtx := m.runCtx
	m.mu.Unlock()

	if len(matched) == 0 && len(fallback) > 0 {
		ictx, icancel := context.WithTimeout(context.Background(), 2*time.Second)
		c, err := m.Runtime.Client.InspectContainer(ictx, cid)
		icancel()
		if err == nil && c != nil {
			m.mu.Lock()
			for _, id := range fallback {
				if rec := m.records[id]; rec != nil && containerMatchesLease(c, rec) {
					matched = append(matched, id)
				}
			}
			m.mu.Unlock()
		}
	}
	if len(matched) == 0 {
		return
	}
	if runCtx == nil {
		// Synchronous test path without Run(): run one bounded attempt immediately.
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		for _, id := range matched {
			m.clearPendingSync(cctx, id)
		}
		return
	}
	go func() {
		for _, id := range matched {
			for attempt := range 10 {
				if cleared, _ := m.clearPendingSync(runCtx, id); cleared {
					break
				}
				if attempt == 9 {
					break
				}
				t := time.NewTimer(time.Second)
				select {
				case <-runCtx.Done():
					t.Stop()
					return
				case <-t.C:
				}
			}
		}
	}()
}

func (m *FailoverLeaseManager) findRunningPrimaryContainer(ctx context.Context, cid, scope, service string) *docker.Container {
	if m == nil || m.Runtime == nil || m.Runtime.Client == nil {
		return nil
	}
	if cid != "" {
		if c, err := m.Runtime.Client.InspectContainer(ctx, cid); err == nil && c != nil && c.State.Running {
			return c
		}
	}
	if scope != "" && service != "" {
		if c, err := m.Runtime.Client.ServiceContainer(ctx, docker.Project(scope), service); err == nil && c != nil && c.State.Running {
			return c
		}
	}
	return nil
}

func (m *FailoverLeaseManager) clearAllPendingSync(ctx context.Context) {
	if m == nil || m.Runtime == nil || m.Runtime.Client == nil {
		return
	}
	m.mu.Lock()
	var ids []string
	for id, rec := range m.records {
		if pendingSyncClearEligible(rec) {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		m.clearPendingSync(ctx, id)
	}
}

func (m *FailoverLeaseManager) clearPendingSync(ctx context.Context, dbID string) (bool, string) {
	if m == nil || m.Runtime == nil || m.Runtime.Client == nil || dbID == "" {
		return false, ""
	}
	m.mu.Lock()
	rec := m.records[dbID]
	if !pendingSyncClearEligible(rec) {
		m.mu.Unlock()
		return true, ""
	}
	rt := m.runtimeLocked(dbID)
	if rt.clearingSync {
		live := rt.walSample.liveSyncStandbyNames
		m.mu.Unlock()
		return false, live
	}
	rt.clearingSync = true
	cp := *rec
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		if curRT := m.state[dbID]; curRT != nil {
			curRT.clearingSync = false
		}
		m.mu.Unlock()
	}()

	cctx, cancel := context.WithTimeout(ctx, failoverDockerTimeout)
	defer cancel()
	c := m.findRunningPrimaryContainer(cctx, cp.ContainerID, cp.Scope, cp.Service)
	if c == nil {
		return false, ""
	}
	if err := m.Runtime.resetDockwellSyncStandby(cctx, c.ID, cp.FirstUser, cp.Slot); err != nil {
		live, _ := m.Runtime.showSyncStandbyNames(cctx, c.ID, cp.FirstUser)
		m.LogDeferredPendingSyncOnce(cctx, dbID, cp.Service, err)
		return false, live
	}

	m.mu.Lock()
	curRec := m.records[dbID]
	if curRec != nil && curRec.ClearSyncPending {
		curRec.ClearSyncPending = false
		if c.ID != "" {
			curRec.ContainerID = c.ID
		}
		if curRT := m.state[dbID]; curRT != nil {
			curRT.warnedPendingSync = false
			curRT.walSample.liveSyncStandbyNames = ""
			if curRec.Armed {
				curRT.walSample.sampledAt = 0
			}
		}
		prep, err := m.prepareSaveLocked(curRec)
		m.mu.Unlock()
		if err == nil {
			_ = m.flushPreparedSave(prep)
		}
		return true, ""
	}
	m.mu.Unlock()
	return true, ""
}

// refreshPrimaryWAL samples the primary's flushed WAL position, standby slot
// flush lag, and live synchronous replication status every witnessStatusEvery
// off the renewal hot path (ADR 0137 H2, Slice 2).
func (m *FailoverLeaseManager) refreshPrimaryWAL(ctx context.Context, dbID string) {
	now := m.now()
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) {
		m.mu.Unlock()
		return
	}
	rec := m.records[dbID]
	rt := m.state[dbID]
	if rec == nil || rt == nil || !rec.Armed || rec.Role != "primary" || rec.LocallyFenced {
		m.mu.Unlock()
		return
	}
	if rt.walSample.sampledAt > 0 && now-rt.walSample.sampledAt < m.witnessStatusEvery() {
		m.mu.Unlock()
		return
	}
	cp := *rec
	m.mu.Unlock()

	wctx, cancel := context.WithTimeout(ctx, failoverStatusTimeout)
	defer cancel()
	var sample primaryWALSample
	var err error
	switch {
	case m.SamplePrimaryWAL != nil:
		sample.primaryFlushLSN, sample.replicaFlushLSN, sample.flushLagSeconds, sample.flushLagBytes, err = m.SamplePrimaryWAL(wctx, &cp)
	case m.Runtime != nil && failoverEngineFor(cp.Engine) != nil:
		sample, err = failoverEngineFor(cp.Engine).sample(wctx, m.Runtime, &cp)
	default:
		return
	}
	if err != nil || sample.primaryFlushLSN == "" && sample.primaryGTIDs == nil && sample.cacheBacklog == 0 {
		return
	}
	sample.sampledAt = now
	m.mu.Lock()
	if curRT := m.state[dbID]; curRT != nil && m.records[dbID].Generation == cp.Generation {
		curRT.walSample = sample
	}
	m.mu.Unlock()
}

func (m *FailoverLeaseManager) syncPrimaryContainer(ctx context.Context, dbID string, c *docker.Container) {
	if c == nil || m.Runtime == nil {
		return
	}
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) {
		m.mu.Unlock()
		return
	}
	rec := m.records[dbID]
	if rec == nil || !rec.Armed || rec.Role != "primary" || rec.LocallyFenced {
		m.mu.Unlock()
		return
	}
	oldID, oldAddr, port, scope := rec.ContainerID, rec.ContainerAddress, rec.ContainerPort, rec.Scope
	m.mu.Unlock()

	newAddr := oldAddr
	if m.Runtime.Address != nil {
		actx, acancel := context.WithTimeout(ctx, failoverDockerTimeout)
		if a, err := m.Runtime.Address(actx, scope, c); err == nil && a != "" {
			newAddr = a
		}
		acancel()
	}
	if c.ID == oldID && newAddr == oldAddr {
		return
	}
	now := m.now()
	var ttl time.Duration
	var prep *preparedSave
	m.mu.Lock()
	if m.applyLocalDisarmMarkerLocked(dbID) {
		m.mu.Unlock()
		return
	}
	rec = m.records[dbID]
	if rec != nil && rec.Armed && rec.Role == "primary" && !rec.LocallyFenced {
		rec.ContainerID = c.ID
		rec.ContainerAddress = newAddr
		prep, _ = m.prepareSaveLocked(rec)
		if rt := m.state[dbID]; rt != nil && !rec.LeaseExpired && rt.leaseDeadline > now {
			ttl = rt.leaseDeadline - now
		}
	}
	m.mu.Unlock()
	if err := m.flushPreparedSave(prep); errors.Is(err, errLocallyDisarmed) {
		return
	}
	if m.Kernel != nil && port > 0 && newAddr != "" && newAddr != oldAddr {
		if oldAddr != "" {
			_ = m.Kernel.Unguard(ctx, oldAddr, port)
		}
		_ = m.Kernel.Guard(ctx, newAddr, port, ttl)
	}
}

func (m *FailoverLeaseManager) signal(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

func stripPrefix(raw string) string {
	if p, err := netip.ParsePrefix(raw); err == nil {
		return p.Addr().String()
	}
	return strings.TrimSpace(raw)
}
