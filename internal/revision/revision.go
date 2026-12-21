// SPDX-License-Identifier: AGPL-3.0-only

// Package revision is the one path every change to managed state takes:
// propose edits, plan them against the servers, apply the plan, and undo
// it later. Applying writes immutable revisions and deploys them where they
// are placed; undo and rollback write new ones. It also finds drift, where
// a server no longer matches its latest revision. It is the only package
// that writes managed state (store.DB.Revise). See
// docs/adr/0009-resources-revisions-and-plans.md and
// docs/adr/0014-object-model-and-store.md.
package revision

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/singleflight"
	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/compose"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// UndoWindow is how long a change can be undone, as the plan sheet
// promises.
const UndoWindow = 7 * 24 * time.Hour

// SystemActor makes the changes Dockwell makes on its own, such as
// rollbacks.
const SystemActor = "dockwell"

// ActionFirstStartRetried is the timeline's word for a service whose first
// start exited transiently (such as MongoDB's entrypoint race with code 48)
// and was started again automatically. Its subject is the service and its
// target is the server.
const ActionFirstStartRetried = "service.first_start_retried"

// Errors callers can act on.
var (
	// ErrStale means a resource changed after the plan was made; plan
	// again.
	ErrStale = errors.New("the plan is out of date")
	// ErrPlanChanged means the servers no longer match the plan; review it
	// again.
	ErrPlanChanged = errors.New("the servers changed since this plan was made")
	// ErrNotPlanned means the change was already applied, or failed.
	ErrNotPlanned = errors.New("the change isn't waiting to be applied")
	// ErrCantUndo means the change can't be undone safely.
	ErrCantUndo = errors.New("the change can't be undone")
	// ErrOffline means a server the plan touches isn't connected.
	ErrOffline = errors.New("a server in the plan isn't connected")
	// ErrUnavailable means what the plan needs to know isn't known yet, as a server
	// that hasn't reported its architecture, and a plan made again shortly may go
	// ahead; an automatic update tries again within its window (#771).
	ErrUnavailable = errors.New("what the plan needs isn't known yet")
	// ErrInvalid means an edit doesn't make sense.
	ErrInvalid = errors.New("the change isn't valid")
	// ErrAlreadyExists means an edit asked to create a resource whose name is
	// already taken (Edit.MustCreate).
	ErrAlreadyExists = errors.New("the resource already exists")
	// ErrNotFound means there's no such change.
	ErrNotFound = errors.New("there's no such change")
	// ErrBusy means another change is running steps on a resource the
	// change touches; apply it once that one ends.
	ErrBusy = errors.New("a resource in the change is being applied")
	// ErrStopping means the control plane is stopping, so it starts no
	// change; apply it again once the control plane is back.
	ErrStopping = errors.New("the control plane is stopping")
	// ErrInterrupted ends a run the engine stopped partway, as the control
	// plane stopped. The change stays applying, and Resume finishes it
	// when the control plane starts again.
	ErrInterrupted = errors.New("the control plane stopped partway through the change")
	// ErrLiveProviderMove means a domain already has DNS receipts in one
	// provider/zone scope and cannot be moved to a different scope directly
	// (issue #1156, ADR 0138).
	ErrLiveProviderMove = errors.New("moving a domain between DNS providers directly is not supported")
	// ErrMoveDestinationConflict means the destination DNS provider of a live
	// move already holds conflicting records that require admin takeover
	// consent before Start can replace them (ADR 0138).
	ErrMoveDestinationConflict = errors.New("the destination DNS provider already holds conflicting records")
)

// BlockingChangeID returns the applying change that made the requested change busy.
func BlockingChangeID(err error) string {
	var busy *busyChangeError
	if errors.As(err, &busy) {
		return busy.changeID
	}
	return ""
}

type busyChangeError struct {
	changeID string
	error
}

func (e *busyChangeError) Unwrap() error { return e.error }

func busyChange(changeID, format string, args ...any) error {
	return &busyChangeError{changeID: changeID, error: fault.New(ErrBusy, format, args...)}
}

// LiveProviderMoveError carries the structured domain and provider names when a
// plan is refused because the domain already holds receipts in another scope,
// so the panel can localize the refusal from its stable code (E5, #1156).
type LiveProviderMoveError struct {
	Domain       string
	FromProvider string
	FromKind     string
	ToProvider   string
	ToKind       string
	IsFleet      bool
	// SubReason distinguishes specialized refusals: "same_nameservers",
	// "cloud_entry", "cloud_entry_cleanup", "cloud_entry_proxy",
	// "same_connection_different_zone", or "".
	SubReason string
	Message   string
}

func (e *LiveProviderMoveError) Error() string { return e.Message }
func (e *LiveProviderMoveError) Unwrap() error { return ErrLiveProviderMove }

// MoveConflictRecord describes one unconsented record at a live move's
// destination provider so the panel can present it for admin takeover consent.
type MoveConflictRecord struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Content string `json:"content"`
	Proxied bool   `json:"proxied,omitempty"`
}

// MoveDestinationConflictError is returned when Move Start finds address-like
// records at the destination that do not match the fleet's servers and lack
// admin takes_over consent (ADR 0138).
type MoveDestinationConflictError struct {
	Domain     string
	ToProvider string
	ToKind     string
	Records    []MoveConflictRecord
	Message    string
}

func (e *MoveDestinationConflictError) Error() string { return e.Message }
func (e *MoveDestinationConflictError) Unwrap() error { return ErrMoveDestinationConflict }

// UnreadyCertificateError is returned when a move off Cloudflare's proxy to
// DNS-only records starts before the domain's automatic certificate is issued
// (for example right after switching away from a custom certificate) (ADR 0138, C5).
type UnreadyCertificateError struct {
	Domain  string
	Failed  bool
	Message string
}

func (e *UnreadyCertificateError) Error() string { return e.Message }

// Surfaces a change can come from, as the store and the audit log record
// them.
const (
	ViaPanel     = store.SurfacePanel
	ViaAPI       = store.SurfaceAPI
	ViaCLI       = store.SurfaceCLI       // the dockwell CLI, with an API token
	ViaAutomatic = store.SurfaceAutomatic // Dockwell on its own, such as a rollback
)

// By is who does something to a change, and from where.
type By struct {
	Actor string
	Via   string // ViaPanel, ViaAPI, ViaCLI or ViaAutomatic
	// AcceptsFleetOutage says the person typed the plan's code to stop serving
	// anyway: the fleet guard lets through the outage its plan states, as long
	// as it hasn't grown (ADR 0147).
	AcceptsFleetOutage bool
}

// system is Dockwell acting on its own.
var system = By{Actor: SystemActor, Via: ViaAutomatic}

// Sealer keeps the specs of kinds that may hold secrets encrypted at rest,
// so revisions and change items never hold one in the clear, and digests
// them for fingerprints with a key of its own (ADR 0022). secrets.Keeper
// is one.
type Sealer interface {
	// Seal encrypts a spec's encoding for where it will be stored, in tx,
	// so it opens there alone: a revision, or a change's item.
	Seal(ctx context.Context, tx *store.Tx, at store.SpecAt, encoded []byte) ([]byte, error)
	// Open decrypts what Seal made for where it is stored. A spec of a kind
	// that holds no secret comes back as it is, and one of a kind that may
	// hold a secret must be sealed.
	Open(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) ([]byte, error)
	// OpenAll is Open for many specs, in order, in a few reads however many
	// there are.
	OpenAll(ctx context.Context, tx *store.Tx, specs []store.StoredSpec) ([][]byte, error)
	// Digest is a keyed hash of a spec's encoding for one change's
	// fingerprint, which says nothing of it without the install's key, and
	// differs from change to change.
	Digest(changeID string, encoded []byte) []byte
}

// Agents finds each server's agent.
type Agents interface {
	// Agent returns a server's agent, and whether it is connected now.
	Agent(server string) (resource.Agent, bool)
}

// Engine plans, applies and undoes changes.
type Engine struct {
	// fleetProver is the control plane's side of the fleet guard, and refusals
	// the automatic changes it keeps refusing (ADR 0147).
	fleetProver          FleetProver
	refusals             fleetRefusals
	ownerDNSIngress      func(string) (string, []string, bool)
	exportChanged        func(context.Context)
	drainInventory       drainInventory
	controlProbe         ControlProbe
	drainHistory         drainHistoryCache
	dockerProbe          func(context.Context, string, string, []string) bool
	dockerRestored       func(context.Context, resource.Ref, string) bool
	lossAdmissionChecked atomic.Bool
	lossAdmissionNeeded  atomic.Bool
	// lossEvery is how often RunFleetLoss looks where a test set it.
	lossEvery              atomic.Int64
	fleetJoiningMu         sync.Mutex
	fleetJoining           map[string]int
	cacheReplicaACL        func(context.Context, string, string) error
	postgresReplica        func(context.Context, string, *resourcev1.PostgresReplica, *resourcev1.PostgresReplica) (string, error)
	checkPostgresPromotion func(context.Context, string, *resourcev1.PostgresReplica) error
	checkPostgresSyncStall func(context.Context, string, string) error
	postgresFenceReady     func(context.Context, *resourcev1.PostgresReplica) bool
	checkCloudProject      func(context.Context, resource.Ref, *resourcev1.CloudProject) (func(*store.Tx) error, error)
	checkCloudResolve      func(context.Context, CloudResolve) (func(*store.Tx) error, error)
	// controlServer is the server the control plane runs on, whose reboot stops it.
	controlServer string
	// firewallProxyPorts are the configured TCP ports new firewall plans except on the control server.
	firewallProxyPorts []uint32
	// release is what the control plane upgrades agents to, or nil for none.
	release *AgentRelease
	// onBackup hears of each backup a step takes.
	onBackup func(context.Context, BackupStep)
	// onUnit hears of each step that acted on a server's system service, by the
	// server's ID.
	onUnit        func(server string)
	meshDNSDrain  func(context.Context, resource.Ref, string) (func(bool), error)
	meshPeerPath  func(string, string) bool
	meshWake      func()
	meshPathCheck func(*resourcev1.FleetMesh, *resourcev1.FleetMesh, bool) error
	// meshAddress is a service's address on its environment's bridge on a server,
	// as that server's agent reports it serving there, or "" (ADR 0134).
	meshAddress func(server, env, service string) string
	// keepsPortPaths says a server's agent keeps port paths (Hello.port_paths, ADR
	// 0134); nil reads as every agent does.
	keepsPortPaths            func(server string) bool
	sameEnvironmentPortChecks func(server string) bool
	cacheSessionRevocation    func(server string) bool
	previewSanitizedSeed      func(server string) bool
	previewStorage            func(server string) bool
	previewSealer             *seal.Key
	previewCreds              PreviewCredentialManager
	previewRevocations        singleflight.Group
	onSourceProtected         func(ctx context.Context, sourceEnvID string)
	// publisher plans and takes steps at Cloudflare (ADR 0104); nil takes none.
	publisher Publisher
	cloud     CloudProvider
	// onRemoved hears of each server a change took out of the fleet (ADR 0090).
	onRemoved func(server string)
	// liveServers is what the scheduler reads of each server now (SetLive), and
	// replicaHealth how a service is on a server (SetReplicaHealth), both under
	// pmu (ADR 0118).
	liveServers  func() map[string]Live
	imageVolumes ImageVolumes
	volumesRead  map[string]volumesRead
	// drainsRead is what each change drains, by its ID, read once (ADR 0118).
	drainsRead map[string][]string
	// gated are the changes waiting, before a server restarts, for a
	// replacement to serve and its source to come off (ADR 0147).
	gated         map[string]bool
	replicaHealth ReplicaHealth
	// replicaDrain takes a replica out of every ingress before a step stops it
	// (SetReplicaDrain, ADR 0120), under pmu.
	replicaDrain ReplicaDrain
	// gateWait is how long the gate waits to hear a replica healthy (DefaultGateWait
	// when zero); tests set it shorter.
	gateWait time.Duration
	// Tests shorten the post-upgrade health window. Zero uses the full window.
	dockerHealthWait time.Duration
	// panelURL returns the panel's base URL (e.g. https://panel.example.com) for
	// linking CI deploy statuses back to /changes/<id> (ADR 0111).
	panelURL func() string
	// onCIStatus wakes the CI status outbox worker after a transition commits.
	onCIStatus func()
	// editHook adjusts every proposal's edits (SetEditHook).
	editHook EditHook
	// sources reads what a build's branch or tag names now, and detector how its
	// commit builds (ADR 0046).
	sources  Sources
	detector Detector
	// roles has a person's change without a caller in its context refused
	// (RequireRoles).
	roles bool
	// features says what a service's database last said of the features its data
	// uses, by the service's ID, or nothing.
	features func(serviceID string) string
	db       *store.DB
	kinds    *resource.Registry
	agents   Agents
	sealer   Sealer
	logger   *slog.Logger
	now      func() time.Time
	// namesAsGiven keeps a build server as a change names it, as an engine before
	// ADR 0128 did, for tests of what such an engine left behind.
	namesAsGiven bool
	// clock is SetClock's, which now reads, or nil for the system's.
	clock atomic.Pointer[func() time.Time]
	// fills holds, for each server, a *sync.Mutex its fills take turns on, so
	// one never reads what an agent holds while another is changing it.
	fills sync.Map
	// signInRepairs keeps one worker and its retry times for each server.
	signInRepairs sync.Map
	// mu makes commits take turns: checking again that nothing moved since
	// the plan, and committing the revisions, happen together. Planning
	// asks agents, so it happens outside mu, and so do the steps: a slow
	// server holds up only the changes that touch it (ADR 0009, ADR 0017).
	mu sync.Mutex

	// life guards stopping, and counts the runs under way: applies, and
	// Resume's. Stop and Wait wait for them.
	life     sync.Mutex
	stopping bool
	active   int
	idle     chan struct{} // closed while no run is under way
	// halted is done once Stop cancels the calls of the steps under way.
	halted context.Context
	halt   context.CancelFunc

	// pmu guards the progress of the changes running in this process, who
	// watches which change, which changes it holds, and whether to resume.
	pmu      sync.Mutex
	live     map[string]*Progress
	watchers map[string]map[chan Update]chan struct{} // each watcher's channel, and one closed when it is dropped
	// owned are the changes this process holds: being committed, resumed,
	// or running their steps.
	owned map[string]bool
	// busy names, for each resource an owned change touches, that change.
	// A change claims its resources before it plans, so two changes never
	// run steps on one resource at once.
	busy map[string]string
	// on names the servers each owned change runs steps on, and dockerFor the
	// change whose install restarts Docker on a server, so neither runs beside
	// the other there (ADR 0064, Holds).
	on           map[string][]string
	dockerFor    map[string]string
	cleanupFor   map[string]string
	cleanupRetry map[string]bool
	// waiters are the owned changes Resume waits on: it skipped a change
	// because one of these held it or one of its resources, or a rollback
	// ended its first run waiting for a server that is back. Once one lets
	// go, Resume runs again. Only the change waited on wakes it, so a
	// change that lets go having done nothing can't wake Resume for
	// another, and Resume can't go round on its own. waking says the
	// engine's own Resume is running, and rerun that it goes round again.
	waiters       map[string]bool
	waking, rerun bool
}

// New returns an engine over db, using kinds to read and check specs,
// agents to reach servers, and sealer to keep the specs of kinds that may
// hold secrets encrypted. Projects and environments are always among the
// kinds.
func New(db *store.DB, kinds *resource.Registry, agents Agents, sealer Sealer, logger *slog.Logger) *Engine {
	idle := make(chan struct{})
	close(idle)
	halted, halt := context.WithCancel(context.Background())
	e := &Engine{
		db: db, kinds: kinds.With(scope.Types()...), agents: agents, sealer: sealer, logger: logger,
		idle: idle, halted: halted, halt: halt,
		live: map[string]*Progress{}, watchers: map[string]map[chan Update]chan struct{}{}, owned: map[string]bool{}, busy: map[string]string{},
		waiters: map[string]bool{},
	}
	e.now = e.clockNow
	return e
}

// SetClock has the engine read the time from now, as a test moves it past a
// limit rather than wait for one; nil goes back to the system's clock. It may be
// called while the engine runs.
func (e *Engine) SetClock(now func() time.Time) {
	if now == nil {
		e.clock.Store(nil)
		return
	}
	e.clock.Store(&now)
}

// clockNow is the time by SetClock's clock, or the system's.
func (e *Engine) clockNow() time.Time {
	if c := e.clock.Load(); c != nil {
		return (*c)()
	}
	return time.Now()
}

// EditHook adjusts a proposal's edits before the engine works anything out from
// them, in the transaction it reads in, and says what it did as notes.
type EditHook func(ctx context.Context, tx *store.Tx, edits []Edit) ([]Edit, []Note, error)

// SetEditHook has every proposal's edits go through fn, undos and rollbacks
// planned anew among them. Set it before the engine plans anything.
func (e *Engine) SetEditHook(fn EditHook) { e.editHook = fn }

// SetPanelURL tells the engine how to build panel links to changes for CI
// deploy status entries (ADR 0111).
func (e *Engine) SetPanelURL(fn func() string) { e.panelURL = fn }

// OnCIStatus registers a non-blocking wakeup callback invoked after a CI status
// outbox transition commits.
func (e *Engine) OnCIStatus(fn func()) { e.onCIStatus = fn }

func (e *Engine) changeURL(changeID string) string {
	if e.panelURL == nil || changeID == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(e.panelURL()), "/")
	if base == "" {
		return ""
	}
	return base + "/changes/" + changeID
}

func (e *Engine) notifyCIStatus() {
	if e.onCIStatus != nil {
		e.onCIStatus()
	}
}

// ChainEditHooks is one hook that runs each of hooks in turn, each on the edits the
// one before it left, with every hook's notes.
func ChainEditHooks(hooks ...EditHook) EditHook {
	return func(ctx context.Context, tx *store.Tx, edits []Edit) ([]Edit, []Note, error) {
		var notes []Note
		for _, h := range hooks {
			var more []Note
			var err error
			if edits, more, err = h(ctx, tx, edits); err != nil {
				return nil, nil, err
			}
			notes = append(notes, more...)
		}
		return edits, notes, nil
	}
}

// Kinds is the registry the engine reads and checks specs with.
func (e *Engine) Kinds() *resource.Registry { return e.kinds }

// RestartTarget pins a restart to the Engine identity on one placed server.
type RestartTarget struct {
	Server    string
	Container string
}

// Edit sets one resource's desired spec; a nil Spec deletes it.
type Edit struct {
	SSHKeys             *SSHKeyEdit
	DockerUpgrade       *dockwellv1.HostDockerUpgrade
	recoverPromotion    bool
	previewOwned        bool
	credentialRef       string
	Toolbox             *dockwellv1.HostToolboxOperation
	DockerStorageGuard  *dockwellv1.DockerStorageGuard
	DockerStorageCreate bool
	DockerMaintenance   *dockwellv1.DockerMaintenance
	DockerLoggingTarget *DockerLoggingTarget
	Ref                 resource.Ref
	Spec                proto.Message

	// endsDatabaseSessions is set by the compromise plan for its password edit.
	endsDatabaseSessions bool
	// Unholds says the edit may lift a catalog install's hold, as an applied
	// OpenCatalogInstall does, which no other write of its pin may (ADR 0105).
	Unholds bool
	// Owner says the edit is the catalog's own write of an app's owner, as an
	// install's or SetCatalogOwnerEmail's, which no other write may make (ADR 0105).
	Owner bool
	// Pin says the edit is the catalog's own write of a project's pin, as an
	// install's or an upgrade's, which alone may change what the pin says the install
	// runs and where it's reached (ADR 0105).
	Pin bool
	// SetsUp says the edit is SetUpCatalogInstall's or RetryCatalogOwner's write of a
	// held route's setup link, which alone may write or clear it (ADR 0105).
	SetsUp bool
	// Restart asks for the resource to restart, with its spec as it is.
	Restart       bool
	RestartTarget *RestartTarget
	// Restore asks for the resource's data to come back from a backup, with its
	// spec as it is, on the server that holds the backup (ADR 0033).
	Restore *resource.RestoreSource
	// For is the link, in another environment, the edit is made for: a restore of
	// one app's database alone, on a server it shares, needs a role where the app's
	// link is, not where the server is, and the link has to meet that server (ADR
	// 0084).
	For resource.Ref
	// Backup backs up the resource's data on each server that has it, as a step that
	// comes before what uses it. A resource the change makes has nothing to back up.
	Backup bool
	// BackupOne is the one database that backup dumps alone, an app's, for the link
	// For names (ADR 0084), and BackupAlso more on the same server, each dumped alone
	// under a backup ID of its own, for the links that read them.
	BackupOne  string
	BackupAlso []OneBackup
	// Install installs its server's updates, for a server's host: a step its agent
	// simulates as it plans and runs in a unit of its own, which makes no revision
	// (ADR 0064). Install, Reboot and Unit keep the host as it is, so an edit with
	// one of them leaves Spec out (ADR 0091).
	Install *resource.InstallAsked
	// Reboot reboots its server, for a server's host: a step that passes once the
	// server's agent connects from another boot, which makes no revision (ADR 0064).
	Reboot bool
	// UpgradeAgent upgrades its server's agent, for a server's host: a step that
	// passes once the agent connects at the version asked, which makes no revision
	// (ADR 0094). Its Version and ScriptSHA256 are the control plane's release.
	UpgradeAgent *resource.AgentUpgradeAsked
	// Forget takes no step for it on the server a removal takes out of the fleet:
	// what it left there stays as it is, and the control plane lets go of it
	// (ADR 0090).
	Forget bool
	// keepUnplaced keeps a resource in desired state with empty placement when
	// removing an armed failover primary's server in leave/stop/compromised mode,
	// so the database stays on the panel and its standby can be promoted (ADR 0137 D1).
	keepUnplaced bool
	// Unit acts on one of its server's system services, for a server's host: a step
	// that makes no revision (ADR 0082). Its Change is filled in as it's proposed.
	Unit *resource.UnitAsked
	// Panel stops or starts the own containers of the panel an import came from,
	// for a server's host: a step that makes no revision (ADR 0089). Its Change is
	// filled in as it's proposed.
	Panel *resource.PanelAsked
	// MoveFrom is the volume, of another environment on the same servers, whose
	// data this one, a volume, takes as the change makes it, as moving an app to
	// another project does (ADR 0084, #572). The change deletes MoveFrom too, and
	// what mounts it first; undoing it moves the data back. The volume's backups on
	// each server are this one's once its data has moved there. For a link, MoveFrom
	// is the link of another environment this one is, moved, whose backups are this
	// one's once the change is applied.
	MoveFrom resource.Ref
	// Servers places a resource of an environment-level kind, such as a
	// service, by server ID. Nil keeps it where it runs now, on the
	// servers still in the fleet; a new one runs on the only server when
	// there is one, and must say where when there are several. A removed
	// server is never one of them. Other kinds ignore it: a host-level
	// resource is on its server, and projects and environments run on none.
	Servers []string
	// ID is what a new resource is called, so another edit in the change can
	// live in it (NewProject). Empty gets it a new one. A resource that has
	// been made before keeps the one it has.
	ID string
	// Base is the revision Spec was made from, for an edit that read a spec,
	// changed it and proposes the rest as it read it. If that is no longer the
	// latest the edit is stale, as it would quietly undo what came between.
	// Zero is an edit that says the whole spec itself.
	Base int
	// MustCreate requires the resource to not exist yet (it.current == nil) when
	// loaded during proposal; if a live resource already holds the name, proposing
	// fails with ErrAlreadyExists.
	MustCreate bool
	// MadeForRoute says the edit is Dockwell's own make, change or removal of the
	// check of a route the change writes, as the control plane's edit hook adds it
	// (#835). Only such an edit takes the route's role in place of its own, and only
	// for that route's one check (resource.MadeForRoute). No API request sets it.
	MadeForRoute bool
	// KeepEnv names a service's own environment variables to keep as they are,
	// for a client that can't read their values back (resource.EnvKeeper).
	KeepEnv []string
	// EnvToSecrets names a service's own environment variables to make secrets of
	// its environment, by the same name, with the values it has now, which it then
	// uses in their place (resource.ValueMover, ADR 0081). The change makes each
	// secret, so nobody reads a value to move it.
	EnvToSecrets []string
	// WithContents, with a deletion of a project or an environment, deletes
	// everything that lives in it too, in the same change (ADR 0074), so its
	// plan lists each item, each is checked as any edit is, and undoing the
	// change brings them all back.
	WithContents bool
	// KeepSharedIn, with WithContents, names the project each database server an app
	// of another project links to goes to, as a move takes it, so that app keeps
	// working; empty makes each a project of its own, named for it. DeleteShared
	// deletes those servers too, dumping each linked database alone first (ADR
	// 0084, #572).
	KeepSharedIn string
	DeleteShared bool
	// Pull asks the server for the resource's image again as this applies, as a
	// deploy of the tag it already names does: the plan can't know what the tag
	// points at now, so a revision comes only if it finds a newer image.
	Pull bool
	// Run says this change asks the resource to run, so one that's there and isn't
	// running is started and verified: a person's own request, as a deploy or a
	// rollback is. It's per resource, so a change that deploys one service and
	// carries another unchanged leaves the other as it is, in the change and in its
	// rollback. A stop by hand isn't drift (ADR 0021), so nothing else starts it, but
	// for a change that replaces it anyway.
	Run bool
	// Observed says Spec is what a server has, as adopting drift reads it, and not
	// what a caller said, so nothing is kept of what's stored (resource.Keeper).
	Observed bool
	// Reverses says Spec is the revision a change replaced, going back to the servers
	// that revision ran on, as an undo and a failed change's rollback put it, and not
	// what a caller said. So nothing is kept of what's stored (resource.Keeper): it
	// holds what those servers were given, and nothing goes anywhere it hasn't been.
	Reverses bool
	// Restores says Spec is an earlier revision put back as it was recorded, as a
	// rollback to it does: what Dockwell recorded of who chose it stays as it was
	// (resource.SaverStamper), as an undo's does.
	Restores bool
	// Leaving are servers the edit's service must leave, as a drain's are: the
	// scheduler moves its replicas there to other servers that may take them, and
	// places none there (ADR 0118). Servers, when set, says where it goes instead.
	Leaving []string
	// NamesBuilder says the edit only names a service's build server by its ID
	// where it named it by its name, as a server's rename does (ADR 0128): the
	// same server builds, so its build settings read as unchanged and nothing is
	// built again.
	NamesBuilder bool
	// SetsPlacement says the edit sets a service's placement, so leaving it out
	// clears it, as pinning a service to servers named does; any other edit that
	// leaves it out keeps it (ADR 0118).
	SetsPlacement bool
	// SetsDatabaseFailover says the edit sets a service's automatic database
	// failover policy; any other edit that leaves it out keeps it (ADR 0137).
	SetsDatabaseFailover bool
	// SetsArchitectures says the edit sets where its service runs, as a catalog
	// install and upgrade do from their entry, so an empty list clears it; any other
	// edit that leaves it out keeps it (resource.Holder, ADR 0102).
	SetsArchitectures bool
	// Adopt takes on this container, by its full ID, as what the resource runs, in
	// place of making one, and AdoptName is what it is called. Bringing a container
	// in brings its environment, so a person applies it (resource.AccessTakesOn).
	Adopt, AdoptName string
	// Public are the ports a container's edit makes public on purpose, as its
	// catalog entry declares, such as "80" or "443/udp": each is host access a person
	// approves (resource.AccessPublicPort). Only a catalog install or upgrade says
	// it, for a port the service doesn't publish on every address already, so any
	// other app's public port is as it was (ADR 0101).
	Public []string
}

// Note is something a person should know before applying a plan that no step
// says, as it is about what stays as it is or what can be read. It never stops
// anyone applying it.
type Note struct {
	// Reason says what it is about, for a surface with words of its own.
	Reason   string
	MeshPath *dockwellv1.MeshPathEvidence `json:",omitempty"`
	// Message says it, for people.
	Message string
	// Ref is the resource it is about.
	Ref resource.Ref
	// Names are what it is about, as the API's PlanNote says.
	Names     []string `json:",omitempty"`
	ServerIDs []string `json:",omitempty"`
	// Deleted is what it says would be deleted, and Named says that and Names hold
	// all Message does, as the API's PlanNote says.
	Deleted []string `json:",omitempty"`
	Named   bool     `json:",omitempty"`
	// From is where a value came from, as the API's PlanNote says.
	From string `json:",omitempty"`
	// IfItChanges is for what's true only of a plan that does something: a plan
	// that comes to nothing leaves it out.
	IfItChanges bool `json:"-"`
	// AddressSummary is a server-derived description of a domain that moves an installed app.
	AddressSummary *dockwellv1.ChangeSummary `json:"-"`
}

// Proposal is a set of edits someone wants to make.
type Proposal struct {
	SendCertificate string
	// Join is the server a join adds to fleet domains (ADR 0145): its plan holds
	// only a join's own steps, checked here, and again as it commits.
	Join string
	// preflight plans it and stores nothing (Engine.Preflight).
	preflight                bool
	promotionRecovery        *promotionRecovery
	previewProvenance        *previewProvenanceMeta
	previewTeardown          *previewTeardownPlan
	previewDeployGuard       *PreviewDeployGuard
	previewShareOp           *previewShareOp
	previewStripSharedValues bool
	LossMove                 *LossMove
	FleetMove                *FleetMove
	// Replaces are the replacements it adds beside their sources, which its
	// commit tracks for the change that takes each source off (ADR 0147).
	Replaces []Replacement
	// Finishes is the drain whose source this change takes off, its second
	// step, which an undo of the drain takes back with it (ADR 0147).
	Finishes       string
	Summary        string // what it is for, in the actor's words
	SummaryMessage *dockwellv1.ChangeSummary
	// ClientSummaryMessage describes an API proposal and is checked against its edits.
	ClientSummaryMessage *dockwellv1.ChangeSummary
	// ClientSummaryRefs identifies the edits the client requested before server hooks add their own.
	ClientSummaryRefs []resource.Ref
	Actor             string
	Via               string // where it comes from, such as ViaPanel
	Edits             []Edit
	Notes             []Note // what the plan should say beside its steps
	// Removes is the server the change takes out of the fleet, if it does
	// (ADR 0090).
	Removes *Removal
	// CloudResolve is the create whose answer was lost that the change resolves,
	// and the candidates it deletes (ADR 0146).
	CloudResolve *CloudResolve
	// Drains are the servers the change drains, by ID (ADR 0118): while it
	// applies, each reads as draining.
	Drains []string
	// Rollout is how the change runs over its servers, wave by wave, when it
	// rolls out over several (ADR 0094).
	Rollout *Rollout
	// RollsBackTo is the revision it puts back, for RollBackTo to record.
	RollsBackTo int
	// NamesAt is when the specs an undo or a roll-back puts back were current, so
	// a build server named by its name there is the one that had that name then
	// (ADR 0128). Zero is now.
	NamesAt time.Time
	// IfNothing refuses the proposal when its plan would do nothing, on the
	// record and on every server: for someone asking for what is already so.
	// That takes asking the servers, as a record can match what no server runs.
	IfNothing error
	// Unpinned is this proposal without the image digest it pins, to plan instead
	// if a server has no way to get that image.
	Unpinned *Proposal
	// Intent is what it is for, when the method that proposed it knows.
	Intent *Intent
	// SkipBackup leaves out the backup a database's move to a release it can't come
	// back from takes first (ADR 0038).
	SkipBackup bool
	// BackUp names volumes to back up before anything else, as an update's are
	// (ADR 0080): one no edit names is kept as it is, with its backup. Edit.Backup
	// says the same of an edit's own resource.
	BackUp []resource.Ref
	// BackUpOne names apps' databases to dump alone before anything else, each on
	// a server the app may share, made for its link (ADR 0084).
	BackUpOne []OneBackup
	// Empties is the app the change starts on an empty database of another engine,
	// its data left on the one before, as no dump reads across engines (ADR 0084).
	// No step deletes anything, but the app's data is out of its reach once it's
	// applied, so it counts as destroying data: applying takes the typed
	// fingerprint (ADR 0028).
	Empties string
	// Records are what else goes on the activity log with the planned change, in the
	// same transaction, by its ID, as a restore into a new database records each
	// secret it copies into the plan (ADR 0106).
	Records func(change string) []store.Event
	// PinDockerArchive holds the reviewed bytes before this plan becomes visible.
	PinDockerArchive func(ctx context.Context, change string) error
	// OnceSetting records the ID of a one-time maintenance plan with the plan
	// itself, so a restarted worker can resume without offering another copy.
	OnceSetting string
	// CatalogOrigin is the source a catalog pin repair restores.
	CatalogOrigin *CatalogOrigin
}

// OneBackup is an app's database dumped alone before its update: the server's
// volume, the database, and the app's link it's taken for (ADR 0084).
type OneBackup struct {
	Volume   resource.Ref
	Database string
	For      resource.Ref
}

// Place is where a plan's resources live, as far as anyone has a choice: Project
// is empty while there's one project, and Environment while that project has one
// environment (ADR 0014).
type Place struct {
	Project     string `json:",omitempty"`
	Environment string `json:",omitempty"`
}

// What a change can be for.
const (
	IntentDeploy      = "deploy"       // it runs another image
	IntentPublishPort = "publish_port" // it publishes one more port
	IntentRollBack    = "roll_back"    // a person takes it back to an earlier revision
	IntentRepull      = "repull"       // it pulls its image again, and replaces it only if that is newer
	IntentUpgrade     = "upgrade"      // it updates an app to a newer version of what it runs (ADR 0080)
)

// Intent is what a change is for, in a person's terms. A plan says what happens
// to resources, which for a deploy or a new port is that a container is made
// again: this says what that comes to. It isn't in the fingerprint.
type Intent struct {
	Kind     string
	Resource string // the ID of the resource it is about
	Image    string `json:",omitempty"` // the image a deploy runs
	Port     int    `json:",omitempty"` // the server's port that publishing opens
	Revision int    `json:",omitempty"` // the revision a rollback puts back
	// DeployOrigin is the provenance and digest of an externally built image.
	DeployOrigin *dockwellv1.DeployOrigin `json:"-"`
	// TokenID and AllowedRepository capture the deploy token's bound status
	// repository when a CI deploy is proposed.
	TokenID           string `json:"-"`
	AllowedRepository string `json:"-"`
	CI                bool   `json:",omitempty"`

	// Commit and Ref are what a deploy builds, for a service that builds from Git.
	Commit string `json:",omitempty"`
	Ref    string `json:",omitempty"`
	// FromImage and FromDigest are what an update leaves, and FromRelease and
	// Release the releases a catalog install's update leaves and goes to.
	FromImage   string `json:",omitempty"`
	FromDigest  string `json:",omitempty"`
	FromRelease string `json:",omitempty"`
	Release     string `json:",omitempty"`
	// FromCatalogRelease and CatalogRelease are the catalog entry's releases a catalog
	// install's update leaves and goes to, which can keep the app's version.
	FromCatalogRelease uint32 `json:",omitempty"`
	CatalogRelease     uint32 `json:",omitempty"`
	// ToDigest is the build a registry check found for a same-tag update.
	ToDigest      string    `json:",omitempty"`
	FromBuildTime time.Time `json:",omitzero"`
	ToBuildTime   time.Time `json:",omitzero"`
	ToPushTime    time.Time `json:",omitzero"`
}

// Plan is what applying a change would do.
type Plan struct {
	// FleetOutage is what applying it would cost fleet domains, as reviewed: the
	// families it leaves with no server shown to serve them, and the records of
	// servers it takes off them (ADR 0147). It describes live state, not what the
	// change does, so the fingerprint doesn't cover it; applying compares it.
	FleetOutage     *FleetOutage `json:",omitempty"`
	SendCertificate string       `json:",omitempty"`
	// Join is the server a join adds to fleet domains (ADR 0145), whose commit
	// checks the plan again for a join's own steps.
	Join string `json:",omitempty"`
	// JoinUndone is the server a rollback of a join takes back off its routes,
	// whose plan holds no step for any other server's records (ADR 0145).
	JoinUndone        string                       `json:",omitempty"`
	WaveRules         uint32                       `json:",omitempty"`
	WaveConstraints   []*dockwellv1.WaveConstraint `json:",omitempty"`
	PromotionRecovery *promotionRecovery           `json:",omitempty"`
	GitHook           *GitHookEdit                 `json:",omitempty"`
	CatalogOrigin     *CatalogOrigin               `json:",omitempty"`
	FleetBuilds       []resource.FleetBuild        `json:",omitempty"`
	LossMove          *LossMove                    `json:",omitempty"`
	FleetMove         *FleetMove                   `json:",omitempty"`
	// Replaces are the replacements it adds beside their sources, and
	// Finishes the drain whose source it takes off (ADR 0147).
	Replaces       []Replacement `json:",omitempty"`
	Finishes       string        `json:",omitempty"`
	Change         string        // the planned change's ID, to apply or discard
	Summary        string
	SummaryMessage *dockwellv1.ChangeSummary `json:",omitempty"`
	Reverts        string                    // the change this undoes or rolls back, if any
	// Because says why Dockwell made this change on its own: for a rollback,
	// what failed in the change it rolls back.
	Because string `json:",omitempty"`
	// Resources says what the change does to each resource as a whole, in
	// proposal order.
	Resources []ResourcePlan
	// Servers lists each server with something to do, in proposal order,
	// then each removed server the change takes resources off.
	Servers []ServerPlan
	// Revisions is how many resources get a new revision. A plan can have
	// revisions without steps, such as adopting drift or making an
	// environment.
	Revisions   int
	Fingerprint string
	// plain is the fingerprint as an earlier version made it, hashing
	// every spec as it is, for a change it planned (fingerprintPlain).
	plain string
	// Notes are what a person should know before applying it. They aren't in
	// the fingerprint: they say nothing about what it does.
	Notes []Note `json:",omitempty"`
	// Places are where its resources live, once there's a choice. They aren't
	// in the fingerprint: its items say it already, by ID.
	Places []Place `json:",omitempty"`
	// RollsBackTo is the revision it puts back, for a plan RollBackTo made.
	RollsBackTo int `json:",omitempty"`
	// Intent is what it is for, when the method that proposed it knows. It
	// isn't in the fingerprint: it says nothing about what the plan does.
	Intent *Intent `json:",omitempty"`
	// Removes is the server it takes out of the fleet, if it does (ADR 0090).
	// Its fingerprint covers it.
	Removes *Removal `json:",omitempty"`
	// CloudResolve is the lost create it resolves and the candidates it deletes,
	// by ID (ADR 0146). Its fingerprint covers it.
	CloudResolve *CloudResolve `json:",omitempty"`
	// Drains are the servers it drains, by ID (ADR 0118). Its edits say what that
	// does, so the fingerprint needs nothing more of it.
	Drains []string `json:",omitempty"`
	// Gains are the servers it gives a service a new replica on, as they stood when
	// it was planned, which applying checks again (ADR 0118).
	Gains []Gain `json:",omitempty"`
	// DrainSaw are the services placed on the servers it drains, by ID, as it was
	// planned: one placed there since is one it doesn't move, so applying refuses it
	// (ADR 0118).
	DrainSaw []string `json:",omitempty"`
	// Defers are the servers a deletion takes a service off that a drain was still
	// to, which it waits for while they're away, as the drain did (ADR 0118).
	Defers []string `json:",omitempty"`
	// Waves is how it runs over its servers, wave by wave (ADR 0094). Its
	// fingerprint covers them, so what's applied is the order reviewed.
	Waves *Waves `json:",omitempty"`
	// Empties is the app it starts on an empty database of another engine, as
	// Proposal.Empties says, which makes it destructive. Its fingerprint covers it.
	Empties string `json:",omitempty"`
	// Unholds says it lifts a catalog install's hold, as OpenCatalogInstall's does,
	// which a person applies with a passkey, never a token alone (ADR 0105).
	Unholds bool `json:",omitempty"`
	// PreviewTeardown is true when this plan tears down a preview environment
	// whose deletions passed engine-written provenance verification (ADR 0139).
	PreviewTeardown          bool                      `json:",omitempty"`
	PreviewTeardownInfo      *previewTeardownPlan      `json:",omitempty"`
	PreviewProvenance        *previewProvenanceMeta    `json:",omitempty"`
	PreviewDeployGuard       *PreviewDeployGuard       `json:",omitempty"`
	PreviewShareOp           *previewShareOp           `json:",omitempty"`
	PreviewStripCredentials  []previewRevokeCredential `json:",omitempty"`
	PreviewStripSharedValues bool                      `json:",omitempty"`
	// ExtraKeyPairs lists (server -> cert IDs) confirmed by control-plane-only
	// edits that carry no server step of their own (such as preview policies,
	// post-policy wildcard certificates, and route proof-only edits) (ADR 0088, ADR 0139).
	ExtraKeyPairs map[string][]string `json:",omitempty"`
}

// How a change's fingerprint is made, as its record says (ADR 0022).
const (
	// fingerprintPlain hashed every spec as it is, before ADR 0022. A
	// change planned then is checked against plain.
	fingerprintPlain = 1
	// fingerprintKeyed digests the spec of a kind that may hold secrets
	// with a key derived from the install's key, bound to the change, and
	// says which items rotate their values.
	fingerprintKeyed = 2
)

// ResourcePlan is what a plan does to one resource as a whole.
type ResourcePlan struct {
	SSHKeys            *dockwellv1.HostSshKeys          `json:",omitempty"`
	SealedSSHKeys      []byte                           `json:",omitempty"`
	DockerUpgrade      *dockwellv1.HostDockerUpgrade    `json:",omitempty"`
	SignInRepairServer string                           `json:",omitempty"`
	UpdateSchedule     *dockwellv1.UpdateScheduleReview `json:",omitempty"`
	// MeshPathsOnly identifies path changes covered by existing endpoint approval.
	MeshPathsOnly bool `json:",omitempty"`
	// FleetIngress is "on" for a route that serves from every server and didn't, new
	// ones included, and "off" for one that did and doesn't, from the route's fleet
	// mode itself: a fleet route needs no field set, so its fields can't say it
	// (ADR 0130). It isn't in the fingerprint: the specs say it already.
	FleetIngress           string                        `json:",omitempty"`
	StalePostgresPromotion bool                          `json:",omitempty"`
	PromotesPostgres       bool                          `json:",omitempty"`
	ArmsDatabaseFailover   bool                          `json:",omitempty"`
	Toolbox                *resource.ToolboxPlan         `json:",omitempty"`
	DockerStorageGuard     *resource.DockerStorageGuard  `json:",omitempty"`
	DockerDaemon           *dockwellv1.DockerDaemonPlan  `json:",omitempty"`
	DockerMaintenance      *dockwellv1.DockerMaintenance `json:",omitempty"`
	DockerLoggingTarget    *DockerLoggingTarget          `json:",omitempty"`
	ID                     string
	Ref                    resource.Ref
	// Restart says the change restarts it, which makes no revision.
	Restart       bool           `json:",omitempty"`
	RestartTarget *RestartTarget `json:",omitempty"`
	// Install is what the change installs on its server, for a server's host:
	// the agent's simulation of the exact command. It makes no revision, and
	// can't be undone (ADR 0064).
	Install *resource.Install `json:",omitempty"`
	// Reboot says the change reboots its server, for a server's host, which makes
	// no revision and can't be undone (ADR 0064).
	Reboot *resource.Reboot `json:",omitempty"`
	// AgentUpgrade says the change upgrades its server's agent, for a server's
	// host, which makes no revision and can't be undone (ADR 0094).
	AgentUpgrade *resource.AgentUpgrade `json:",omitempty"`
	// Forget says the change takes no step for it on the server it removes: what
	// it left there stays (ADR 0090).
	Forget bool `json:",omitempty"`
	// KeepUnplaced keeps the resource in desired state with no placed servers,
	// used when removing an armed failover primary's server so the database stays
	// on the panel for standby promotion (ADR 0137 D1).
	KeepUnplaced bool `json:",omitempty"`
	// Unit says what the change does to one of its server's system services, for
	// a server's host, which makes no revision (ADR 0082). Undoing it plans the
	// action that puts back how the unit stood.
	Unit *resource.Unit `json:",omitempty"`
	// Panel says what the change does to the panel an import came from, for a
	// server's host, which makes no revision (ADR 0089). Undoing a stop plans
	// starting each part again as it stood.
	Panel *resource.Panel `json:",omitempty"`
	// NoUndo says why undoing the change can't put this back, and what to do
	// instead, for a kind whose changes act beside the servers, as a GitHub App's
	// on GitHub (ADR 0098). Such a change offers no undo.
	NoUndo string `json:",omitempty"`
	// MovesFrom is the volume whose data the change moves into it, or the link it
	// is, moved (Edit.MoveFrom).
	MovesFrom *resource.Ref `json:",omitempty"`
	// DeleteShared says this deletion of a scope takes what other projects' apps use
	// too (Edit.DeleteShared), so applying it holds to that.
	DeleteShared bool `json:",omitempty"`
	// Restore says what the change brings its data back from, which makes no
	// revision either, and For the link it does that for (Edit.For).
	Restore *resource.RestoreSource `json:",omitempty"`
	For     *resource.Ref           `json:",omitempty"`
	// Backups are the backups the change takes of it, by server ID.
	Backups map[string]string `json:",omitempty"`
	// BackupOne is the one database those backups dump alone (Edit.BackupOne), and
	// BackupAlso more on the same server, each dumped alone, by server ID.
	BackupOne  string                             `json:",omitempty"`
	BackupAlso map[string][]resource.DatabaseDump `json:",omitempty"`
	// AlsoFor is the link each of BackupAlso's databases is dumped for, by database.
	AlsoFor map[string]resource.Ref `json:",omitempty"`
	// Move is the database the change moves to a newer release, by a dump into a
	// new volume (ADR 0080).
	Move *resource.MoveAsked `json:",omitempty"`
	// Action is what its steps on every server add up to (see
	// item.resourcePlan), or for a kind that runs on no server, what its
	// revision does: create, update or delete. None means nothing changes.
	Action resource.Action
	Base   int // the revision it starts from; 0 if new
	// Changes are the fields that differ from the latest revision.
	Changes []resource.Change
	// Servers is where it runs once applied, and Previous where it runs
	// now, by server ID.
	Servers, Previous []string
	// HostAccess is what the change lets it reach on its servers that it
	// couldn't before, from its specs (resource.HostAccesser). A plan with
	// any needs a person to apply it.
	HostAccess []resource.Access `json:",omitempty"`
	// Keeps is the access ADR 0048 makes an admin's that it already has and
	// keeps while the change has it run something else: under what's as good
	// as root, any change to what runs, another tag of its image included;
	// under other such access, another repository, command or entrypoint.
	// Whoever changes what runs there gets what it reaches, so applying is an
	// admin's (ADR 0049). It asks no passkey and no warning: who may apply is
	// all it decides.
	Keeps []resource.Access `json:",omitempty"`
	// Storage is where a link to a connection keeps the app's files once applied,
	// and StorageBefore where it kept them, by the connection's label as the plan
	// was made (ADR 0099), so history reads as it did.
	Storage       *LinkStorage `json:",omitempty"`
	StorageBefore *LinkStorage `json:",omitempty"`
	// Reads is what a variable or a secret reads from a connection once applied,
	// and ReadsBefore what it read, by the connection's label as the plan was made.
	Reads       *ConnectionRead `json:",omitempty"`
	ReadsBefore *ConnectionRead `json:",omitempty"`
	// Sets and SetsBefore are a link's sets whole, where they change.
	Sets       []LinkSetWords `json:",omitempty"`
	SetsBefore []LinkSetWords `json:",omitempty"`
	// Needs and NeedsBefore are where a catalog install's needs come from, for a
	// project's row, where they change.
	Needs       []NeedStorage `json:",omitempty"`
	NeedsBefore []NeedStorage `json:",omitempty"`
	// RootDevices are the devices it reaches that its agent found the same as root
	// as it was planned (ADR 0097): what a person approved as root, which the next
	// plan compares what an agent finds with, as a device can come to be a disk.
	RootDevices []string `json:",omitempty"`
}

// ServerPlan is the part of a plan on one server.
type ServerPlan struct {
	Availability []*dockwellv1.PlanNote `json:",omitempty"`
	Server       string
	Name         string // the server's name, for people
	// Offline means the server isn't connected, so the plan is based on
	// its last known desired state.
	Offline          bool
	WaitForReconnect bool `json:",omitempty"`
	// Removed means the server was removed from the fleet. Nothing runs
	// there any more, so the plan has no steps on it: what the change
	// takes off it is only recorded.
	Removed bool
	// Unplanned, in a rollback's plan, is why the server's agent couldn't
	// plan its part, though the server is connected. That part is planned
	// from its last known desired state too, and waits for Resume to plan
	// it against the server.
	Unplanned string `json:",omitempty"`
	// Downtime adds up the steps' downtime, as they run one at a time.
	Downtime time.Duration
	// UntilHealthy adds up how long until each step's resource is healthy
	// again, at most, where a health check may take longer than the
	// downtime; zero when Downtime says it all.
	UntilHealthy time.Duration `json:",omitempty"`
	Steps        []resource.Step
}

// Empty reports whether applying would change nothing at all.
func (p *Plan) Empty() bool { return len(p.Servers) == 0 && p.Revisions == 0 }

// Steps lists every step, server by server.
func (p *Plan) Steps() []resource.Step {
	var out []resource.Step
	for _, s := range p.Servers {
		out = append(out, s.Steps...)
	}
	return out
}

// Counts is how many resources a plan creates, changes, replaces and
// destroys. A replace is counted on its own, never among the changes.
type Counts struct {
	Create, Change, Replace, Destroy int
}

// Counts sums up the plan by resource.
func (p *Plan) Counts() Counts {
	var c Counts
	for i := range p.Resources {
		switch p.Resources[i].Action {
		case resource.ActionNone:
		case resource.ActionCreate:
			c.Create++
		case resource.ActionUpdate:
			c.Change++
		case resource.ActionReplace:
			c.Replace++
		case resource.ActionDelete:
			c.Destroy++
		}
	}
	return c
}

// HasDockerMaintenance reports whether applying the plan needs an exact cleanup approval.
func (p *Plan) HasDockerMaintenance() bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
		if life := r.DockerMaintenance.GetLifecycle(); life != nil {
			return life.GetRemoveAnonymousVolumes() || slices.ContainsFunc(life.GetTargets(), (*dockwellv1.DockerContainerTarget).GetHostAccess)
		}
		return r.DockerMaintenance != nil && r.DockerMaintenance.GetImageAction() == nil ||
			resource.DockerImageNeedsPasskey(r.DockerMaintenance.GetImageAction())
	})
}

// ChangesRegistryPushPermission requires an exact passkey for a login's push grant.
func (p *Plan) ChangesRegistryPushPermission() bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
		return r.Ref.Kind == "registry.login" && slices.ContainsFunc(r.Changes, func(c resource.Change) bool {
			return c.Path == "allow_push"
		})
	})
}

// HasDockerLifecycle identifies direct external container operations.
func (p *Plan) HasDockerLifecycle() bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.DockerMaintenance.GetLifecycle() != nil })
}

// HasDockerImageAction identifies the install's reviewed image operations.
func (p *Plan) HasDockerImageAction() bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool { return r.DockerMaintenance.GetImageAction() != nil })
}

// HostAccess reports a plan that lets a resource reach more of its server
// than it could, which a person approves (ADR 0021).
func (p *Plan) HostAccess() bool {
	// An install of updates reaches the whole server, as root, which a person approves.
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
		return r.Ref.Kind == "updates.schedule" && r.Action != resource.ActionNone || r.Toolbox != nil || len(r.HostAccess) > 0 || r.Install != nil || r.Reboot != nil || r.Unit != nil || r.Panel != nil || r.DockerUpgrade != nil || r.SSHKeys != nil || r.AgentUpgrade != nil || r.DockerMaintenance != nil
	})
}

// AsGoodAsRoot reports a plan that lets something reach as much as root can on a
// server. Whoever applies one could keep a way back in, so it takes a fresh
// passkey as well as a person (ADR 0032).
func (p *Plan) AsGoodAsRoot() bool {
	return slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
		// A package's maintainer scripts run as root, as an install of updates does,
		// and a reboot is root's to ask. So is an agent's upgrade, which runs the
		// install script as root (ADR 0094).
		// An action on a system service is when its guard says so, as restarting SSH
		// or Docker is (ADR 0082).
		return r.Ref.Kind == "updates.schedule" && r.Action != resource.ActionNone || r.Toolbox != nil || r.Install != nil || r.Reboot != nil || r.DockerUpgrade != nil || r.SSHKeys != nil || r.AgentUpgrade != nil || r.Unit != nil && r.Unit.Passkey() || slices.ContainsFunc(r.HostAccess, resource.Access.AsGoodAsRoot)
	})
}

// SendsKeys reports a plan that sends a certificate's key by DNS to a server for the
// first time, which an admin confirms with a passkey (ADR 0088).
func (p *Plan) SendsKeys() bool { return len(p.KeyPairs()) > 0 }

// Proofs are how each route left automatic in the plan is proven, by its scope and
// name: "dns" or "http" (ADR 0088).
func (p *Plan) Proofs() map[string]string {
	out := map[string]string{}
	for si := range p.Servers {
		for i := range p.Servers[si].Steps {
			if s := &p.Servers[si].Steps[i]; s.Proof != "" {
				out[s.Ref.Scope+"/"+s.Ref.Name] = s.Proof
			}
		}
	}
	return out
}

// KeyPairs are, for each server, the certificates whose keys a plan sends it for the
// first time: the server's own by its ID, a shared one by its own.
func (p *Plan) KeyPairs() map[string][]string {
	out := map[string][]string{}
	for si := range p.Servers {
		sp := &p.Servers[si]
		for i := range sp.Steps {
			for j := range sp.Steps[i].HostAccess {
				a := &sp.Steps[i].HostAccess[j]
				if a.Kind == resource.AccessCertificateKey && !slices.Contains(out[sp.Server], a.Address) {
					out[sp.Server] = append(out[sp.Server], a.Address)
				}
			}
		}
	}
	for server, holders := range p.ExtraKeyPairs {
		for _, h := range holders {
			if !slices.Contains(out[server], h) {
				out[server] = append(out[server], h)
			}
		}
	}
	return out
}

// Destructive reports a plan with a step that destroys data, may cut off access,
// or lets two containers write to one place, as a spec chose: two writers can
// corrupt a database, and applying can't undo that.
func (p *Plan) Destructive() bool {
	// A removal cuts a server off, which nothing puts back (ADR 0090), and an app
	// moved onto an empty database of another engine leaves its data behind (ADR 0084).
	if p.Removes != nil || p.Empties != "" || p.DeletesDatabaseRetiredCopy() {
		return true
	}
	steps := p.Steps()
	for i := range steps {
		if steps[i].Destroys || len(steps[i].Warnings) > 0 || steps[i].Rollout.TwoWriters() {
			return true
		}
	}
	return false
}

// item is one edit with what it starts from.
type item struct {
	sshKeys            *SSHKeyEdit
	dockerUpgrade      *dockwellv1.HostDockerUpgrade
	recoveryTargets    []string
	resumeDNSMove      bool
	signInRepairServer string
	replicaRetired     string
	replicaCarried     bool
	replicaDeferred    string
	replicaFence       *resourcev1.PostgresReplica
	ciDeploy           bool // a CI deploy records a revision even when it reuses the same image
	toolbox            *dockwellv1.HostToolboxPlan
	dockerStorageGuard *resource.DockerStorageGuard
	dockerMaintenance  *dockwellv1.DockerMaintenance
	storageIdentity    string
	// reverses says this item undoes a change, so it takes what that change made
	// and no more.
	reverses bool
	// deleteShared says this deletion of a scope takes what other projects' apps use
	// too (Edit.DeleteShared).
	deleteShared bool
	// withContents says this deletion of a scope takes what lives in it (Edit.WithContents).
	withContents bool
	// observed says its spec is what a server has (Edit.Observed).
	observed bool
	ref      resource.Ref
	level    resource.Level
	// runs says the item's kind runs on servers: a host-level or
	// environment-level kind that isn't a valuer, such as a service.
	runs bool
	// namesBuilder says the edit only names its build server by its ID (Edit.NamesBuilder).
	namesBuilder bool
	// sealed says its kind's specs may hold secrets, so the store keeps
	// them encrypted, and the fingerprint digests them with a key.
	sealed bool
	// rotates says the edit sets the value of a kind that holds values and
	// keeps them sealed, a secret, which plans as changed whatever it holds
	// (resource.DiffRotating). Setting one is a rotation: it makes a
	// revision and restarts what uses it, even when the value is the one
	// there, so no plan confirms a guess at it. Only what someone asks for
	// rotates, and what Dockwell puts back (undo and rollback). A workload's
	// own sensitive fields, such as a container's environment, compare as
	// any field does: edits carry whole specs, so applying the same thing
	// twice must change nothing (ADR 0022).
	rotates bool
	// kept is what the edit's spec kept of the resource as it is, whatever the edit
	// said of it, such as a volume's password (resource.Keeper), for the plan to say
	// so.
	kept resource.Kept
	// pull says the change asks the server for its image again (Edit.Pull).
	pull bool
	// pulled are the servers a run of the change stopped partway had already
	// pulled on, as its revision's deployments say.
	pulled []string
	// run says the change asks it to run (Edit.Run).
	run bool
	// adopt and adoptName are what it takes on (Edit.Adopt).
	adopt, adoptName string
	// public are the ports it makes public on purpose (Edit.Public).
	public []string
	// madeOn are the servers a run of the change stopped partway had a step on that
	// makes its container, which may not have got as far as starting it. That isn't
	// a stop by hand.
	madeOn []string
	// unfinished are the steps a run of the change stopped partway had planned on each
	// server and didn't see end. One that now has nothing left to do still has its
	// check to pass.
	unfinished map[string]*resource.Step
	// id names the resource. A new one gets its ID when the change is
	// planned, so another item in the change can live in it.
	id      string
	base    int           // the latest revision now; 0 if none
	current proto.Message // the latest spec; nil if none or deleted
	spec    proto.Message // what is wanted; nil deletes
	encoded []byte
	// placed is where the base revision is deployed, and servers where the
	// new one goes, by server ID and sorted. Both are empty for kinds that
	// run on no server.
	placed, servers []string
	// gone are the servers among those that were removed from the fleet.
	// The item takes no steps there.
	gone []string
	// rev is the revision applying runs toward: the new one, once
	// committed, or base when the item makes none.
	rev int
	// rollback says a rollback is what plans it.
	rollback bool
	// restart names the restart the item is to have: the change's ID. It makes
	// no revision, so it isn't a difference between specs, and what a step makes
	// carries it, so planning again finds it done or not.
	restart             string
	restartTarget       *RestartTarget
	dockerLoggingTarget *DockerLoggingTarget
	// restore is what its data comes back from, as a restart is, on one server.
	restore *resource.RestoreSource
	// forLink is the link the edit is made for (Edit.For), and backupOne the one
	// database its backups dump alone (Edit.BackupOne).
	forLink   resource.Ref
	backupOne string
	// backupAlso are more databases its backups dump alone, each under an ID of its
	// own, by server ID, and alsoFor the link each is for, by database.
	backupAlso map[string][]resource.DatabaseDump
	alsoFor    map[string]resource.Ref
	// backups are the backups the change takes of it first, by server ID.
	backups map[string]string
	// move is the database it moves to a newer release, by a dump into a new
	// volume, on one server (ADR 0080).
	move *resource.MoveAsked
	// install is the install of updates the change asks of a server's host.
	install *resource.InstallAsked
	// reboot names the reboot the change asks of a server's host: the change's ID.
	reboot string
	// upgrade is the upgrade of its agent the change asks of a server's host.
	upgrade *resource.AgentUpgradeAsked
	// removal is the server the change takes out of the fleet, forget says
	// the item takes no step there (ADR 0090), and keepUnplaced keeps its spec
	// in desired state with no placed servers (ADR 0137 D1).
	removal      *Removal
	forget       bool
	keepUnplaced bool
	// unit is the action the change asks of one of a server's system services.
	unit *resource.UnitAsked
	// panel is stopping or starting the panel an import came from, on a server's
	// host.
	panel *resource.PanelAsked
	// moveFrom is the volume whose data this one takes, or the link this one is,
	// moved (Edit.MoveFrom).
	moveFrom resource.Ref
	// follows says the change took it in because it uses a value the change
	// changes, as an app restarts with its database user's new password: Dockwell's
	// own item, not the person's edit, which may be in another project, through a
	// link (ADR 0084).
	follows bool
	// madeForRoute says the edit hook made this edit for a route the change writes
	// (Edit.MadeForRoute, #835).
	madeForRoute bool
	// scheduled is where the scheduler put its replicas, and why, when it placed
	// them (ADR 0118), and movedTo the servers a route followed its replica to.
	scheduled *scheduler.Result
	movedTo   []string
	// apart says why a link this change gives its database's private name takes
	// it: a reader the change puts on a server its database doesn't run on (ADR
	// 0134).
	apart         *linkApart
	partAgain     []linkApart
	cacheLinkEdit Note
	// together says why a link network joins the change: a reader it puts beside
	// its database (ADR 0134).
	together *linkTogether
	// networksOn are, for a service that names a network not placed on each of its
	// servers, the networks it joins on each: a link network stays on its
	// database's server (ADR 0134). Nil joins every one everywhere.
	networksOn map[string][]string
	// deferred are servers a deletion takes the service off beyond its latest
	// placement, as a drain that waits on them left it running there (ADR 0118).
	deferred      []string
	previewOwned  bool
	credentialRef string
}

func reviewsDaemonFile(spec proto.Message) bool {
	daemon, _ := spec.(*resourcev1.DockerDaemon)
	return daemon.GetReviewCurrentFile()
}

// noRevision reports an item that acts on a resource as it is, so it has nothing
// to roll back, and what goes wrong leaves its revision as it was. A restore into a
// new database isn't one: it makes its service (ADR 0106).
func (it item) noRevision() bool {
	return it.toolbox != nil || it.dockerMaintenance != nil || reviewsDaemonFile(it.spec) || it.restart != "" || it.restore != nil && !it.restore.IntoNew() || it.moveFrom != (resource.Ref{}) && !it.changes() || it.install != nil && !it.changes() || it.reboot != "" && !it.changes() || it.dockerUpgrade != nil || it.sshKeys != nil || it.upgrade != nil && !it.changes() || it.unit != nil && !it.changes() || it.panel != nil && !it.changes() || len(it.backups) > 0 && !it.changes()
}

// backupOn is the backup the item takes on a server first, if any.
func (it item) backupOn(server string) *resource.BackupAsked {
	if backup := it.backups[server]; backup != "" {
		return &resource.BackupAsked{ID: backup, Database: it.backupOne, Also: it.backupAlso[server]}
	}
	return nil
}

// moveOn is the database move the item makes on a server, if any.
func (it item) moveOn(server string) *resource.MoveAsked {
	if it.move == nil || it.move.Server != server {
		return nil
	}
	return it.move
}

// moveFromOn is the Docker volume whose data the item takes on a server, if any.
func (it item) moveFromOn(server string) string {
	if it.moveFrom.Kind != volumeKind || it.spec == nil || !slices.Contains(it.servers, server) {
		return ""
	}
	return docker.ScopedName(docker.Project(it.moveFrom.Scope), it.moveFrom.Name)
}

// restoreOn is what the item restores on a server, if anything.
func (it item) restoreOn(server string) *resource.RestoreSource {
	if it.restore == nil || it.restore.Server != server {
		return nil
	}
	return it.restore
}

// changes reports whether the item makes a new revision: its spec, or
// where it runs, differs from the latest revision.
func (it item) changes() bool {
	if it.toolbox != nil || it.dockerMaintenance != nil || it.dockerUpgrade != nil || it.sshKeys != nil || reviewsDaemonFile(it.spec) {
		return false
	}
	if it.rotates || it.ciDeploy {
		return true
	}
	cur, err := encodeOrNil(it.current)
	return err != nil || it.base == 0 || !bytes.Equal(cur, it.encoded) || (it.current == nil) != (it.spec == nil) ||
		!slices.Equal(it.placed, it.servers)
}

// targets are the servers applying the item takes steps on: where it is
// and where it goes, less the servers that were removed.
func (it item) targets() []string {
	if it.recoveryTargets != nil {
		return slices.DeleteFunc(slices.Clone(it.recoveryTargets), func(s string) bool { return slices.Contains(it.gone, s) })
	}
	if it.signInRepairServer != "" {
		return []string{it.signInRepairServer}
	}
	if it.replicaCarried {
		return nil
	}
	if it.restartTarget != nil {
		return []string{it.restartTarget.Server}
	}
	if was := it.replicaRemoval(); was != nil {
		if slices.Contains(it.gone, was.GetPrimaryServer()) {
			if was.GetServer() != "" && !slices.Contains(it.gone, was.GetServer()) {
				return []string{was.GetServer()}
			}
			return nil
		}
		return []string{was.GetPrimaryServer()}
	}
	out := slices.Concat(it.placed, it.servers)
	slices.Sort(out)
	return slices.DeleteFunc(slices.Compact(out), func(s string) bool { return s == it.replicaRetired || slices.Contains(it.gone, s) })
}

// runsOn says the change asks the item to run on a server.
func (it item) runsOn(server string) bool {
	return it.run || slices.Contains(it.madeOn, server)
}

// desiredOn is what the item wants on a server: its spec where it is
// placed, and nothing elsewhere.
func (it item) desiredOn(server string) proto.Message {
	if slices.Contains(it.servers, server) {
		return it.joinsOn(it.spec, server)
	}
	return nil
}

// currentOn is what the latest revision has on a server.
func (it item) currentOn(server string) proto.Message {
	if slices.Contains(it.placed, server) {
		return it.joinsOn(it.current, server)
	}
	return nil
}

// joinsOn is a service's spec as it runs on a server, joining only the networks
// of its environment that are placed there: a link network stays on its
// database's server, and a reader elsewhere reaches it through a port path (ADR
// 0134).
func (it item) joinsOn(spec proto.Message, server string) proto.Message {
	keep, ok := it.networksOn[server]
	svc, isService := spec.(*resourcev1.Service)
	if !ok || !isService || svc.GetApp() == nil {
		return spec
	}
	shaped := proto.CloneOf(svc)
	shaped.GetApp().Networks = slices.DeleteFunc(shaped.GetApp().Networks, func(n string) bool { return !slices.Contains(keep, n) })
	return shaped
}

// Propose plans a proposal and records it as a planned change, ready to
// apply. A new resource gets its ID now. A project the change brings to
// life gets its first environment in the same change: production, unless
// the change makes one in it.
func (e *Engine) Propose(ctx context.Context, p Proposal) (*Plan, error) {
	return e.propose(ctx, p, "", true)
}

// propose plans and records a change. With rotate, an edit that sets a
// secret's value rotates it (item.rotates).
func (e *Engine) propose(ctx context.Context, p Proposal, reverts string, rotate bool) (*Plan, error) {
	// A removal of a server with nothing on it edits nothing: the server leaving is the change.
	if len(p.Edits) == 0 && p.Removes == nil {
		return nil, fault.New(ErrInvalid, "the change has no edits. Add one for each resource to change")
	}
	if slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.Ref.Kind == "docker.daemon" }) && (len(p.Edits) != 1 || p.Removes != nil) {
		return nil, fault.New(ErrInvalid, "review Docker settings separately from other resources")
	}
	if p.Removes != nil {
		if err := removerRole(ctx, planning, p.Removes); err != nil {
			return nil, err
		}
	}
	var ci *store.CIDeployOrigin
	if intent := p.Intent; intent != nil && intent.DeployOrigin != nil {
		o := intent.DeployOrigin
		ci = &store.CIDeployOrigin{
			CIDeployKey: store.CIDeployKey{Service: intent.Resource, Digest: o.GetDigest(), Commit: o.GetCommit()},
			Provider:    int32(o.GetProvider()), Repository: o.GetRepository(), Ref: o.GetRef(),
			RunURL: o.GetRunUrl(), CommitURL: o.GetCommitUrl(), Image: o.GetImage(),
		}
		intent.CI = true
	}

	edits, err := e.hostsAsIs(ctx, p.Edits)
	if err != nil {
		return nil, err
	}
	if edits, err = e.withMovedValues(ctx, edits); err != nil {
		return nil, err
	}
	// What the control plane keeps whatever an edit says, such as a held catalog
	// install's hold (ADR 0105), before anything is worked out from the edits.
	if e.editHook != nil {
		var notes []Note
		if err := e.db.View(ctx, func(tx *store.Tx) (err error) {
			edits, notes, err = e.editHook(ctx, tx, edits)
			return err
		}); err != nil {
			return nil, err
		}
		p.Notes = slices.Concat(p.Notes, notes)
	}
	// The caller reaches what they asked for before anything is worked out from it,
	// as what's worked out may name what's elsewhere; and again below, with what it
	// adds.
	if err := e.db.View(ctx, func(tx *store.Tx) error { return e.reachFirst(ctx, tx, p.Actor, edits) }); err != nil {
		return nil, err
	}
	// A project going keeps what apps of other projects use, unless it says not to.
	var kept, broken []Note
	if edits, kept, err = e.keepShared(ctx, edits); err != nil {
		return nil, err
	}
	// Or, asked to take that too, says what breaks, and dumps it first.
	if edits, broken, err = e.breaksShared(ctx, edits); err != nil {
		return nil, err
	}
	p.Edits, p.Notes = e.withFirewallProxyPorts(edits), slices.Concat(p.Notes, kept, broken)
	if err := e.db.View(ctx, func(tx *store.Tx) error { return e.reachFirst(ctx, tx, p.Actor, p.Edits) }); err != nil {
		return nil, err
	}
	items, err := e.itemsWithRemoval(ctx, p.Edits, rotate, p.Removes)
	if err != nil {
		return nil, err
	}
	droppedSummary := false
	if p.ClientSummaryMessage != nil {
		if p.SummaryMessage == nil {
			p.SummaryMessage = checkedSummary(p.Summary, p.ClientSummaryMessage, p.ClientSummaryRefs, items, p.Notes)
		}
		droppedSummary = p.SummaryMessage == nil || !proto.Equal(p.ClientSummaryMessage, p.SummaryMessage)
	}
	if ci != nil {
		for i := range items {
			items[i].ciDeploy = items[i].id == ci.Service
		}
	}

	// Before the check of roles, so that covers a volume this adds to back up, and
	// before planning, which pulls what the servers don't have: a move that skips
	// a release is refused without one. A move that raises a database's features
	// backs up its volume first, unless the proposal says not to.
	moves, backUp, err := databaseMoves(items, p.SkipBackup, e.features)
	if err != nil {
		return nil, err
	}
	if err := e.checkClickHouseBackupAgents(items, moves); err != nil {
		return nil, err
	}
	for _, ref := range p.BackUp {
		if !slices.Contains(backUp, ref) {
			backUp = append(backUp, ref)
		}
	}
	// A database whose data goes back to a volume it moved away from is refused
	// where a later release would take that old data, and said otherwise.
	back, err := e.goingBack(ctx, items)
	if err != nil {
		return nil, err
	}
	moves = append(moves, back...)
	// A database that moves by a dump into a new volume takes that dump as its
	// backup, so its volume isn't backed up again, whatever was asked.
	dumped, err := e.dumpMoves(ctx, &p, items)
	if err != nil {
		return nil, err
	}
	backUp = slices.DeleteFunc(backUp, func(ref resource.Ref) bool {
		return slices.ContainsFunc(dumped, func(d dumpMove) bool { return d.volume == ref })
	})
	if len(backUp) > 0 {
		if p.Edits, err = e.withBackups(ctx, p.Edits, backUp); err != nil {
			return nil, err
		}
	}
	if len(p.BackUpOne) > 0 {
		if p.Edits, err = e.withOneBackups(ctx, p.Edits, p.BackUpOne); err != nil {
			return nil, err
		}
	}
	if len(backUp) > 0 || len(dumped) > 0 || len(p.BackUpOne) > 0 {
		if items, err = e.itemsWithRemoval(ctx, p.Edits, rotate, p.Removes); err != nil {
			return nil, err
		}
	}
	for i := range items {
		if j := slices.IndexFunc(dumped, func(d dumpMove) bool { return d.service == items[i].ref }); j >= 0 {
			items[i].move = dumped[j].asked
		}
		// What's done for an app's link takes its role where the link is (ADR 0084).
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.For != (resource.Ref{}) && ed.Ref == items[i].ref }); j >= 0 {
			items[i].forLink = p.Edits[j].For
		}
		// A restore's roles are checked as it's planned too, before it has its change.
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Restore != nil && ed.Ref == items[i].ref }); j >= 0 {
			restore := *p.Edits[j].Restore
			items[i].restore = &restore
		}
	}
	if p.promotionRecovery != nil {
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			return e.configurePromotionRecovery(ctx, tx, p.promotionRecovery, items)
		}); err != nil {
			return nil, err
		}
	}
	// What Dockwell makes or removes for a route this change writes is taken in, as
	// a value's users are: the route's edit takes the role (#835).
	e.markMadeForRoute(items)
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		if err := e.checkRoles(ctx, tx, p.Actor, nil, nil, items, planning); err != nil {
			return err
		}
		if err := e.capsHeld(ctx, tx, items); err != nil {
			return err
		}
		if err := e.portsOutOfReach(ctx, tx, items); err != nil {
			return err
		}
		return intoNew(ctx, tx, items)
	}); err != nil {
		return nil, err
	}
	changeID := id.New(id.Change)
	for i := range items {
		if items[i].move != nil {
			items[i].move.Change = changeID
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Restart && ed.Ref == items[i].ref }); j >= 0 {
			it := &items[i]
			it.restart, it.restartTarget = changeID, p.Edits[j].RestartTarget
			if it.restartTarget != nil && (it.changes() || !slices.Contains(it.placed, it.restartTarget.Server)) {
				return nil, fault.New(ErrStale, "the workload's revision or placement changed. Review the current instance again")
			}
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.DockerLoggingTarget != nil && ed.Ref == items[i].ref }); j >= 0 {
			items[i].dockerLoggingTarget = p.Edits[j].DockerLoggingTarget
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Backup && ed.Ref == items[i].ref }); j >= 0 && items[i].current != nil {
			items[i].backups = make(map[string]string, len(items[i].placed))
			for _, server := range items[i].placed {
				items[i].backups[server] = id.New(id.Backup)
			}
			items[i].backupOne = p.Edits[j].BackupOne
			if p.Edits[j].For != (resource.Ref{}) {
				items[i].forLink = p.Edits[j].For
			}
			for _, also := range p.Edits[j].BackupAlso {
				if items[i].backupAlso == nil {
					items[i].backupAlso, items[i].alsoFor = map[string][]resource.DatabaseDump{}, map[string]resource.Ref{}
				}
				for _, server := range items[i].placed {
					items[i].backupAlso[server] = append(items[i].backupAlso[server], resource.DatabaseDump{ID: id.New(id.Backup), Database: also.Database})
				}
				items[i].alsoFor[also.Database] = also.For
			}
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Restore != nil && ed.Ref == items[i].ref }); j >= 0 {
			restore := *p.Edits[j].Restore
			restore.Change = changeID
			items[i].restore = &restore
			items[i].forLink = p.Edits[j].For
		}
		if slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.Reboot && ed.Ref == items[i].ref }) {
			items[i].reboot = changeID
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.SSHKeys != nil && ed.Ref == items[i].ref }); j >= 0 {
			step, err := e.sealSSHKeys(ctx, changeID, items[i].ref.Scope, p.Edits[j].SSHKeys)
			if err != nil {
				return nil, err
			}
			items[i].sshKeys = step
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.DockerUpgrade != nil && ed.Ref == items[i].ref }); j >= 0 {
			items[i].dockerUpgrade = proto.CloneOf(p.Edits[j].DockerUpgrade)
			items[i].dockerUpgrade.ChangeId = changeID
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.UpgradeAgent != nil && ed.Ref == items[i].ref }); j >= 0 {
			u := p.Edits[j].UpgradeAgent
			items[i].upgrade = &resource.AgentUpgradeAsked{Change: changeID, Version: u.Version, ScriptSHA256: u.ScriptSHA256}
		}
		items[i].removal = p.Removes
		items[i].forget = slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.Forget && ed.Ref == items[i].ref })
		items[i].keepUnplaced = slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.keepUnplaced && ed.Ref == items[i].ref })
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Unit != nil && ed.Ref == items[i].ref }); j >= 0 {
			items[i].unit = &resource.UnitAsked{Change: changeID, Name: p.Edits[j].Unit.Name, Action: p.Edits[j].Unit.Action}
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool {
			return ed.Ref == items[i].ref && (ed.DockerStorageGuard != nil || ed.DockerStorageCreate)
		}); j >= 0 {
			items[i].dockerStorageGuard = storageGuardOf(&p.Edits[j], changeID)
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Toolbox != nil && ed.Ref == items[i].ref }); j >= 0 {
			items[i].toolbox = &dockwellv1.HostToolboxPlan{Operation: p.Edits[j].Toolbox, ChangeId: changeID}
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.DockerMaintenance != nil && ed.Ref == items[i].ref }); j >= 0 {
			items[i].dockerMaintenance = proto.CloneOf(p.Edits[j].DockerMaintenance)
			items[i].dockerMaintenance.ChangeId = changeID
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Panel != nil && ed.Ref == items[i].ref }); j >= 0 {
			asked := *p.Edits[j].Panel
			asked.Change = changeID
			items[i].panel = &asked
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.Install != nil && ed.Ref == items[i].ref }); j >= 0 {
			items[i].install = &resource.InstallAsked{Change: changeID, All: p.Edits[j].Install.All, Names: p.Edits[j].Install.Names}
		}
		if j := slices.IndexFunc(p.Edits, func(ed Edit) bool { return ed.MoveFrom != (resource.Ref{}) && ed.Ref == items[i].ref }); j >= 0 {
			items[i].moveFrom = p.Edits[j].MoveFrom
		}
	}
	if err := movesWhole(items); err != nil {
		return nil, err
	}
	if err := e.nameBuilders(ctx, items, p.NamesAt); err != nil {
		return nil, err
	}
	if err := e.pinBuilds(ctx, items, changeID); err != nil {
		return nil, err
	}
	if err := e.markDistributed(ctx, items, changeID); err != nil {
		return nil, err
	}
	if p.previewProvenance != nil {
		previewServiceStorageIdentities(items, p.previewProvenance)
	}
	if p.previewTeardown != nil {
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			rows, err := tx.ListPreviewResources(ctx, p.previewTeardown.EnvironmentID, p.previewTeardown.Generation)
			if err != nil {
				return err
			}
			previewTeardownStorageIdentities(items, previewProvenanceByID(rows))
			return nil
		}); err != nil {
			return nil, err
		}
	}
	plan, err := e.plan(ctx, changeID, items, false, planWith{join: p.Join, sendCertificate: p.SendCertificate, drains: p.Drains, loss: p.LossMove, fleetMove: p.FleetMove, removal: p.Removes, cloudResolve: p.CloudResolve, rollout: p.Rollout, empties: p.Empties, unholds: slices.ContainsFunc(p.Edits, func(ed Edit) bool { return ed.Unholds }), reverts: reverts, rollsBackTo: p.RollsBackTo, previewProvenance: p.previewProvenance, previewTeardown: p.previewTeardown, previewDeployGuard: p.previewDeployGuard, previewShareOp: p.previewShareOp, previewStripSharedValues: p.previewStripSharedValues})
	if err != nil {
		return nil, err
	}
	if err := e.validateFleetMoveSteps(ctx, plan); err != nil {
		return nil, err
	}
	if err := e.detectBuilds(ctx, plan, items); err != nil {
		return nil, err
	}
	if err := e.checkRestores(ctx, plan, items, false); err != nil {
		return nil, err
	}
	// What it would cost fleet domains, as reviewed: a plan that leaves one with no
	// server shown to serve it in a family applies only with that accepted (ADR 0147).
	if plan.FleetOutage, err = e.planFleetOutage(ctx, items, p.Removes); err != nil {
		return nil, err
	}
	plan.Notes = append(plan.Notes, plan.FleetOutage.notes()...)
	// What planning noted itself, such as a route proven by DNS that gets no key.
	p.Notes = append(slices.Clone(p.Notes), plan.Notes...)
	for i := range items {
		it := &items[i]
		paused := resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED
		if resource.RunIntent(it.current) == paused && resource.RunIntent(it.spec) == paused {
			p.Notes = append(p.Notes, Note{
				Reason: "stays_paused", Ref: it.ref, IfItChanges: true,
				Message: it.ref.Name + " stays paused. Use Unpause to run it.",
			})
		}
		before, _ := it.current.(*resourcev1.FirewallRule)
		after, _ := it.spec.(*resourcev1.FirewallRule)
		if before.GetPort() != 0 && after != nil && after.GetPort() == 0 {
			note := Note{
				Reason: "firewall_all_ports", Ref: it.ref,
				Message: it.ref.Name + " now covers every port for its selected protocols and addresses",
			}
			if excepted := after.GetExceptedProxyPorts(); len(excepted) > 0 {
				note.Reason = "firewall_all_ports_except_proxy"
				for _, port := range excepted {
					note.Names = append(note.Names, fmt.Sprintf("%d/tcp", port))
				}
				note.Message = it.ref.Name + " now covers every port except " + strings.Join(note.Names, ", ") + " for its selected protocols and addresses"
			}
			p.Notes = append(p.Notes, note)
		} else if before != nil && after != nil && firewall.CanExceptProxy(after) &&
			(firewall.CanExceptProxy(before) || len(before.GetExceptedProxyPorts()) > 0) &&
			!slices.Equal(before.GetExceptedProxyPorts(), after.GetExceptedProxyPorts()) {
			var closed, opened []string
			for _, port := range before.GetExceptedProxyPorts() {
				if !slices.Contains(after.GetExceptedProxyPorts(), port) {
					closed = append(closed, fmt.Sprintf("%d/tcp", port))
				}
			}
			for _, port := range after.GetExceptedProxyPorts() {
				if !slices.Contains(before.GetExceptedProxyPorts(), port) {
					opened = append(opened, fmt.Sprintf("%d/tcp", port))
				}
			}
			if len(closed) > 0 {
				ports := strings.Join(closed, ", ")
				p.Notes = append(p.Notes, Note{
					Reason: "firewall_proxy_ports_closed", Ref: it.ref, Names: closed,
					Message: fmt.Sprintf("%s no longer keeps %s open. The blocked addresses can't reach %s. Add an allow rule for any port you want to keep open.", it.ref.Name, ports, ports),
				})
			}
			if len(opened) > 0 {
				ports := strings.Join(opened, ", ")
				p.Notes = append(p.Notes, Note{
					Reason: "firewall_proxy_ports_opened", Ref: it.ref, Names: opened,
					Message: fmt.Sprintf("%s now keeps %s open.", it.ref.Name, ports),
				})
			}
		}
	}
	// What the change leaves behind it, such as a redirect left landing on nothing,
	// or a database deletion where Dockwell can't verify every app reaching its engine.
	var across []Note
	if err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		across, err = e.noteAcross(ctx, tx, items)
		if err != nil {
			return err
		}
		dbNotes, err := e.databaseDeleteNotes(ctx, tx, items)
		if err != nil {
			return err
		}
		across = append(across, dbNotes...)
		return nil
	}); err != nil {
		return nil, err
	}
	p.Notes = append(p.Notes, across...)
	// A caller that backs up first, or was asked not to, says so once for the plan.
	moves = slices.DeleteFunc(moves, func(n Note) bool {
		return (n.Reason == "backup_first" || n.Reason == "no_backup") && slices.ContainsFunc(p.Notes, func(m Note) bool { return m.Reason == n.Reason })
	})
	p.Notes = moveNotes(plan, append(p.Notes, moves...))
	if p.Unpinned != nil && plan.imageGone() {
		return e.propose(ctx, *p.Unpinned, reverts, rotate)
	}
	if p.IfNothing != nil && plan.Empty() {
		return nil, e.nothingToDo(ctx, items, p.IfNothing)
	}
	if plan.Empty() {
		p.Notes = slices.DeleteFunc(slices.Clone(p.Notes), func(n Note) bool { return n.IfItChanges })
	}
	if p.Notes, err = e.placementNotes(ctx, plan, items, p.Notes); err != nil {
		return nil, err
	}
	p.Notes = unmeasuredNotes(plan, sharedNameNotes(plan, elsewhereNotes(plan, e.keptRootNotes(plan, items, e.keptNotes(items, e.confinedNotes(items, e.textNotes(items, e.dataNotes(plan, items, startingNotes(plan, p.Notes)))))))))
	if p.Notes, err = e.workloadNotes(ctx, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.taskNotes(ctx, plan, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.providerLinkNotes(ctx, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.keptLogsNotes(ctx, plan, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.gitHookNotes(ctx, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.controlOnlyNotes(ctx, plan, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.meshNotes(ctx, plan, items, p.Notes); err != nil {
		return nil, err
	}
	if p.Notes, err = e.syncStandbyMaintenanceNotes(ctx, p, items, p.Notes); err != nil {
		return nil, err
	}
	if plan.Places, err = e.places(ctx, items); err != nil {
		return nil, err
	}
	plan.Change, plan.Summary, plan.Reverts, plan.Notes, plan.RollsBackTo, plan.Intent = changeID, p.Summary, reverts, p.Notes, p.RollsBackTo, p.Intent
	plan.SummaryMessage = p.SummaryMessage
	plan.CatalogOrigin = p.CatalogOrigin
	plan.PromotionRecovery = p.promotionRecovery
	plan.Drains = slices.Clone(p.Drains)
	plan.Replaces, plan.Finishes = slices.Clone(p.Replaces), p.Finishes
	if plan.Gains, err = e.gainsOf(ctx, items); err != nil {
		return nil, err
	}
	if plan.DrainSaw, err = e.drainSaw(ctx, plan.Drains); err != nil {
		return nil, err
	}
	for i := range items {
		for _, s := range items[i].deferred {
			if !slices.Contains(plan.Defers, s) {
				plan.Defers = append(plan.Defers, s)
			}
		}
	}
	if p.preflight {
		// Planned in full, kept nowhere: a join asks of each domain whether it would
		// plan on its own before one change holds them all (ADR 0145).
		return plan, nil
	}
	if p.PinDockerArchive != nil {
		if err := p.PinDockerArchive(ctx, changeID); err != nil {
			return nil, err
		}
	}
	record, err := json.Marshal(plan)
	if err != nil {
		return nil, err
	}
	c := store.Change{
		ID: plan.Change, Summary: p.Summary, Actor: p.Actor, State: store.ChangePlanned, Reverts: reverts,
		Fingerprint: plan.Fingerprint, Plan: record, CreatedAt: e.now(), ProposedVia: p.Via, Servers: serversOf(plan),
		ActsFor: actsFor(ctx, p.Actor), Fleet: FleetOf(plan),
	}
	raced := errors.New("another request already planned this change")
	var existing string
	enqueuedCI := false
	err = e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := verifyPreviewTarget(ctx, tx.Tx, p.previewDeployGuard, p.previewProvenance); err != nil {
			return err
		}
		if err := p.CatalogOrigin.Check(ctx, tx.Tx); err != nil {
			return err
		}
		if p.OnceSetting != "" {
			planned, err := tx.GetSetting(ctx, p.OnceSetting)
			if err == nil {
				existing = string(planned)
				return raced
			}
			if !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if err := tx.PutSetting(ctx, p.OnceSetting, []byte(c.ID)); err != nil {
				return err
			}
		}
		if ci != nil {
			var err error
			existing, err = e.reusableCIDeploy(ctx, tx.Tx, ci.CIDeployKey)
			if err != nil {
				return err
			}
			if existing != "" {
				return raced
			}
			if err := e.unmoved(ctx, tx.Tx, c, items); err != nil {
				return err
			}
		}
		if err := e.recordPlanned(ctx, tx, c, items); err != nil {
			return err
		}
		if ci != nil {
			// If a stale planned attempt still held this CI deploy key, mark its
			// status discarded before overwriting the key with the new attempt.
			if prevID, err := tx.CIDeployChange(ctx, ci.CIDeployKey); err == nil && prevID != "" && prevID != c.ID {
				if prevChange, err := tx.GetChange(ctx, prevID); err == nil && prevChange.State == store.ChangePlanned {
					if disc, err := tx.EnqueueCIStatusForChange(ctx, prevID, store.CIStatusDiscarded, store.CIStatusEnqueueOpts{
						ChangeURL: e.changeURL(prevID),
						Summary:   "Superseded by " + c.ID,
					}, c.CreatedAt); err != nil {
						return err
					} else if disc {
						enqueuedCI = true
					}
				}
			}
			if err := tx.RecordCIDeploy(ctx, *ci, c.ID); err != nil {
				return err
			}
			svcName := ""
			for i := range items {
				if items[i].id == ci.Service {
					svcName = items[i].ref.Name
					break
				}
			}
			enqueued, err := tx.EnqueueCIStatusForChange(ctx, c.ID, store.CIStatusQueued, store.CIStatusEnqueueOpts{
				ServiceName:       svcName,
				TokenID:           p.Intent.TokenID,
				AllowedRepository: p.Intent.AllowedRepository,
				ChangeURL:         e.changeURL(c.ID),
				Summary:           c.Summary,
			}, c.CreatedAt)
			if err != nil {
				return err
			}
			enqueuedCI = enqueuedCI || enqueued
		}
		if p.Records == nil {
			return nil
		}
		records := p.Records(c.ID)
		for i := range records {
			if err := tx.RecordEvent(ctx, records[i]); err != nil {
				return err
			}
		}
		return nil
	})
	if errors.Is(err, raced) {
		r, err := e.Change(ctx, existing)
		if err != nil {
			return nil, err
		}
		return r.Plan, nil
	}
	if err != nil {
		return nil, err
	}
	if enqueuedCI {
		e.notifyCIStatus()
	}
	if droppedSummary {
		e.logger.WarnContext(ctx, "Dropped summary message that did not match the change", slog.String("change", c.ID))
	}
	return plan, nil
}

// keptLogsNotes are a plan's notes, saying which servers that hold what a deleted
// service left can't be told now. No request reads it from the moment of the deletion,
// but it stays on such a server's disk until the server is back. A revoked server isn't
// coming back, so nothing is said of it: what it holds is outside what Dockwell reaches.
func (e *Engine) keptLogsNotes(ctx context.Context, plan *Plan, items []item, notes []Note) ([]Note, error) {
	hides := map[resource.Ref]bool{}
	for i := range plan.Servers {
		steps := plan.Servers[i].Steps
		for j := range steps {
			if steps[j].HidesLogs {
				hides[steps[j].Ref] = true
			}
		}
	}
	out := slices.Clone(notes)
	for i := range items {
		it := &items[i]
		if !hides[it.ref] {
			continue
		}
		var away []string
		err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			away, err = e.awayServers(ctx, tx, it.id)
			return err
		})
		if err != nil {
			return nil, err
		}
		for _, name := range away {
			out = append(out, Note{
				Reason: "kept_logs_offline", Ref: it.ref, Names: []string{name},
				Message: fmt.Sprintf("%s is offline, so what it kept of %s stays on its disk until it's back, and goes then if its 7 days are up. It can't be read meanwhile.", name, it.ref.Name),
			})
		}
	}
	return out, nil
}

// taskNotes are a plan's notes, naming the tasks that run in an app this makes
// reach what's as good as root on its server, each with its command: they run in
// what it runs, so they reach it too (ADR 0053).
func (e *Engine) taskNotes(ctx context.Context, plan *Plan, items []item, notes []Note) ([]Note, error) {
	out := slices.Clone(notes)
	for i := range items {
		it := &items[i]
		if it.ref.Kind != "service" || it.spec == nil || !slices.ContainsFunc(plan.Resources, func(r ResourcePlan) bool {
			return r.Ref == it.ref && slices.ContainsFunc(r.HostAccess, resource.Access.AsGoodAsRoot)
		}) {
			continue
		}
		commands := map[string]string{}
		err := e.db.View(ctx, func(tx *store.Tx) error {
			stored, err := tx.ListResources(ctx, it.ref.Scope, taskKind)
			if err != nil {
				return err
			}
			for _, r := range stored {
				spec, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
				if err != nil {
					return err
				}
				if app := appTask(spec); app.GetService() == it.ref.Name {
					commands[r.Name] = app.GetCommand()
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		// What this change does to a task in the same scope is what counts.
		for j := range items {
			other := &items[j]
			if other.ref.Kind != taskKind || other.ref.Scope != it.ref.Scope {
				continue
			}
			delete(commands, other.ref.Name)
			if app := appTask(other.spec); app.GetService() == it.ref.Name {
				commands[other.ref.Name] = app.GetCommand()
			}
		}
		if len(commands) == 0 {
			continue
		}
		var names, said []string
		for _, name := range slices.Sorted(maps.Keys(commands)) {
			names = append(names, name, commands[name])
			said = append(said, name+" runs "+commands[name])
		}
		out = append(out, Note{
			Reason: "tasks_as_root", Ref: it.ref, Names: names, Named: true,
			Message: fmt.Sprintf("%s's tasks run in what it runs, so they reach what it reaches on its server too: %s.", it.ref.Name, strings.Join(said, "; ")),
		})
	}
	return out, nil
}

// taskKind is the scheduled tasks' kind (ADR 0053).
const taskKind = "task"

// appTask is what a task runs in an app, or nil for a task that runs anything else.
func appTask(spec proto.Message) *resourcev1.TaskApp {
	t, ok := spec.(*resourcev1.Task)
	if !ok {
		return nil
	}
	return t.GetApp()
}

// awayServers names each server a resource was ever placed on that isn't connected and
// can still come back.
func (e *Engine) awayServers(ctx context.Context, tx *store.Tx, resourceID string) ([]string, error) {
	deps, err := tx.Deployments(ctx, resourceID, 0)
	if err != nil {
		return nil, err
	}
	var away []string
	seen := map[string]bool{}
	for i := range deps {
		server := deps[i].Server
		if seen[server] {
			continue
		}
		seen[server] = true
		if _, online := e.agents.Agent(server); online {
			continue
		}
		s, err := tx.GetServer(ctx, server)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if s.RevokedAt == nil {
			away = append(away, s.Name)
		}
	}
	return away, nil
}

// dataNotes are a plan's notes, saying what stays of what it replaces: the volumes
// and server paths a service writes to, and what its image keeps. A rollback puts
// back a spec, not data, so code that has been rolled back can meet data migrated
// forward, which is for a person to know. The control plane reads it from the spec,
// so it says so for a server that isn't connected too, and what the image keeps
// comes from a server that is. A restart changes no spec, and has nothing to roll
// back.
func (e *Engine) dataNotes(plan *Plan, items []item, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range items {
		it := &items[i]
		var names []string
		replaces := false
		for s := range plan.Servers {
			step := plan.step(plan.Servers[s].Server, it.ref)
			if step == nil || step.Action != resource.ActionReplace || it.noRevision() {
				continue
			}
			replaces = true
			names = append(names, e.kinds.KeptData(it.ref, it.desiredOn(plan.Servers[s].Server))...)
			if step.Rollout != nil {
				names = append(names, step.Rollout.ImageData...)
			}
		}
		slices.Sort(names)
		names = slices.Compact(names)
		if !replaces || len(names) == 0 {
			continue
		}
		out = append(out, Note{
			Reason: "volumes_stay", Ref: it.ref, Names: names,
			Message: fmt.Sprintf("%s keeps what is in %s as it is. A rollback puts back its spec, not its data, so if a newer version changed that data, such as with a migration, the older one may not read it. Check before you apply, and restore a backup if it won't",
				it.ref.Name, human.List(names)),
		})
	}
	return out
}

// textNotes are a plan's notes, saying where a spec it makes writes ${NAME} as text
// for a name it has a value for, as in a command that doesn't list itself in
// references. That runs as the words ${NAME}: a password anyone who reads the plan
// knows, and not the one it has. Older specs mean what they did, so this says so
// rather than refuse.
func (e *Engine) textNotes(items []item, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range items {
		it := &items[i]
		named := e.kinds.NamedAsText(it.ref.Kind, it.spec)
		for _, field := range slices.Sorted(maps.Keys(named)) {
			names := named[field]
			spelled := make([]string, len(names))
			for j, n := range names {
				spelled[j] = "${" + n + "}"
			}
			out = append(out, Note{
				Reason: "named_as_text", Ref: it.ref, Names: append([]string{field}, names...),
				Message: fmt.Sprintf("%s's %s has %s as text, as references doesn't list %s, so it runs with those words and not the value of %s. To have it name the value, list %s in its references",
					it.ref.Name, field, human.List(spelled), field, human.List(names), field),
			})
		}
	}
	return out
}

// keeper is kind's resource.Keeper, if it is one.
func (e *Engine) keeper(kind resource.Kind) (resource.Keeper, bool) {
	t, err := e.kinds.Type(kind)
	if err != nil {
		return nil, false
	}
	k, ok := t.(resource.Keeper)
	return k, ok
}

// confinedNotes are a plan's notes, saying what a change takes away that neither
// spec says (resource.Confiner), as SELinux confining an app again once it's no
// longer privileged.
func (e *Engine) confinedNotes(items []item, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range items {
		if words := e.kinds.ConfinedAgain(items[i].ref.Kind, items[i].current, items[i].spec); words != "" {
			out = append(out, Note{Reason: "confined_again", Ref: items[i].ref, Message: items[i].ref.Name + " " + words})
		}
	}
	return out
}

// keptNotes are a plan's notes, saying what an edit's resource kept of what it
// was made with, whatever the edit said (resource.Keeper). Each says the same
// whatever the edit gave there, so a plan never says whether a guess at a
// volume's password is right.
//
// A kind whose change reaches no reader where nothing read changes says nothing of
// what it kept there: that plan restates nothing and restarts nothing, so the note
// would tell of something that didn't happen (resource.ReadChanger, the review's L3).
func (e *Engine) keptNotes(items []item, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range items {
		if !items[i].rotates && !e.changesWhatsRead(&items[i]) {
			continue
		}
		if k := items[i].kept; k.Reason != "" {
			out = append(out, Note{Reason: k.Reason, Ref: items[i].ref, Message: items[i].ref.Name + " " + k.Words})
		}
	}
	return out
}

// unmeasuredNotes are a plan's notes, saying which volumes nothing could measure in
// time, with no backup before to go by, so the time a backup of each gets is a guess.
func unmeasuredNotes(plan *Plan, notes []Note) []Note {
	out := slices.Clone(notes)
	said := map[resource.Ref]bool{}
	for i := range plan.Servers {
		for j := range plan.Servers[i].Steps {
			s := &plan.Servers[i].Steps[j]
			if s.BackupFirst == nil || !s.BackupFirst.Unmeasured || said[s.Ref] {
				continue
			}
			said[s.Ref] = true
			out = append(out, Note{
				Reason: "backup_unmeasured", Ref: s.Ref,
				Message: s.Ref.Name + " took too long to measure, so the hour its backup gets is a guess. If that's too short, this stops there, with nothing else done. Back it up once from Backups, and the next plan goes by how large that was",
			})
		}
	}
	return out
}

// startingNotes are a plan's notes, saying what it starts that isn't running. That
// happens whatever a pull finds, so that plan doesn't say it replaces only if that's
// newer.
func startingNotes(plan *Plan, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range plan.Servers {
		s := &plan.Servers[i]
		where := ""
		if len(plan.Servers) > 1 {
			where = " on " + s.Name
		}
		for j := range s.Steps {
			step := &s.Steps[j]
			word := ""
			for _, c := range step.Changes {
				if resource.IsStateChange(c) {
					word = "is stopped"
					if c.From == "paused" || c.From == "restarting" {
						word = "is " + c.From
					}
				}
			}
			// A deploy of what someone removed makes it again.
			if word == "" && step.Pull && step.Action == resource.ActionCreate {
				word = "isn't there"
			}
			if word == "" {
				continue
			}
			out = slices.DeleteFunc(out, func(n Note) bool { return n.Reason == "pulls_again" && n.Ref == step.Ref })
			out = append(out, Note{
				Reason: "starts_stopped", Ref: step.Ref, Names: []string{s.Name},
				Message: fmt.Sprintf("%s %s%s, so this starts it", step.Ref.Name, word, where),
			})
		}
	}
	return out
}

// imageGone reports a step whose pinned image a server has no way to get.
func (p *Plan) imageGone() bool {
	return slices.ContainsFunc(p.Servers, func(s ServerPlan) bool {
		return slices.ContainsFunc(s.Steps, func(st resource.Step) bool { return st.ImageGone })
	})
}

// nothingToDo says why a plan that does nothing was refused. A server that isn't
// connected was planned from what it last reported, so nothing says it still runs
// that, and it takes asking it again.
func (e *Engine) nothingToDo(ctx context.Context, items []item, refusal error) error {
	var offline []string
	for i := range items {
		for _, s := range items[i].targets() {
			if _, online := e.agents.Agent(s); !online && !slices.Contains(offline, s) {
				offline = append(offline, s)
			}
		}
	}
	if len(offline) == 0 {
		return refusal
	}
	names, err := e.serverNames(ctx, offline)
	if err != nil {
		return err
	}
	return fault.New(ErrOffline, "%s isn't connected, so Dockwell can't tell what runs there. Try again once it reconnects", names[offline[0]])
}

// places says where a plan's resources live, for each project and environment
// that has others beside it. What the change makes counts, as it will be there.
func (e *Engine) places(ctx context.Context, items []item) ([]Place, error) {
	var tree scope.Tree
	err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		tree, err = scope.Load(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	type envAt struct{ project, name string }
	projects := map[string]string{} // by ID, to its name
	environments := map[string]envAt{}
	inProject := map[string]int{}
	for _, p := range tree.Projects {
		projects[p.ID] = p.Name
		for _, env := range p.Environments {
			environments[env.ID] = envAt{p.ID, env.Name}
			inProject[p.ID]++
		}
	}
	for i := range items {
		it := &items[i]
		if it.spec == nil {
			continue
		}
		switch it.ref.Kind {
		case scope.ProjectKind:
			projects[it.id] = it.ref.Name
		case scope.EnvironmentKind:
			if _, known := environments[it.id]; !known {
				environments[it.id] = envAt{it.ref.Scope, it.ref.Name}
				inProject[it.ref.Scope]++
			}
		}
	}
	var out []Place
	for i := range items {
		it := &items[i]
		env, ok := environments[it.ref.Scope]
		if !ok || it.level != resource.LevelEnvironment {
			continue
		}
		var place Place
		if len(projects) > 1 {
			place.Project = projects[env.project]
		}
		if inProject[env.project] > 1 {
			place.Environment = env.name
		}
		if place != (Place{}) && !slices.Contains(out, place) {
			out = append(out, place)
		}
	}
	return out, nil
}

// changeItems are what the change changeID asks of each item, as the store
// keeps it: sealed, for a kind that may hold secrets, for that item of that
// change.
func (e *Engine) changeItems(ctx context.Context, tx *store.Tx, changeID string, items []item) ([]store.ChangeItem, error) {
	out := make([]store.ChangeItem, len(items))
	for i := range items {
		it := &items[i]
		var spec []byte
		if it.signInRepairServer == "" {
			var err error
			spec, err = e.stored(ctx, tx, it, store.InChange(it.id, string(it.ref.Kind), changeID, i))
			if err != nil {
				return nil, err
			}
		}
		out[i] = store.ChangeItem{
			ResourceID: it.id, Kind: string(it.ref.Kind), Scope: it.ref.Scope, Name: it.ref.Name, BaseRevision: it.base, Spec: spec,
			Servers: it.servers, Rotates: it.rotates, Pull: it.pull, Run: it.run, Adopts: it.adopt, AdoptsName: it.adoptName, Follows: it.follows,
			Public: it.public,
		}
	}
	return out, nil
}

// stored is the item's spec as the store keeps it at at: sealed for there,
// for a kind that may hold secrets, and nil for a deletion.
func (e *Engine) stored(ctx context.Context, tx *store.Tx, it *item, at store.SpecAt) ([]byte, error) {
	encoded := it.encoded
	// What a change asks for once stays in the change, where a plan made again reads
	// it, and out of the revision, so no later edit asks for it again.
	if at.Revision > 0 && encoded != nil && it.spec != nil {
		if t, err := e.kinds.Type(it.ref.Kind); err == nil {
			if tr, ok := t.(resource.Transient); ok {
				if kept := tr.StripTransient(it.spec); kept != it.spec {
					if encoded, err = resource.Encode(kept); err != nil {
						return nil, err
					}
				}
			}
		}
	}
	if encoded == nil || !it.sealed {
		return encoded, nil
	}
	if e.sealer == nil {
		return nil, fmt.Errorf("can't store %s without the install's key, which keeps it encrypted", it.ref)
	}
	return e.sealer.Seal(ctx, tx, at, encoded)
}

func (e *Engine) composeSource(ctx context.Context, tx *store.Tx, it *item, number int) ([]byte, error) {
	if !it.sealed || it.spec == nil {
		return nil, nil
	}
	projection := compose.TemplateProjection(it.spec)
	if projection == nil {
		return nil, nil
	}
	encoded, err := resource.Encode(projection)
	if err != nil {
		return nil, err
	}
	return e.sealer.Seal(ctx, tx, store.InComposeSource(it.id, string(it.ref.Kind), number), encoded)
}

// open reads the encoding of a spec stored at at: opened, if it is sealed.
func (e *Engine) open(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) ([]byte, error) {
	if stored == nil || e.sealer == nil {
		return stored, nil
	}
	return e.sealer.Open(ctx, tx, at, stored)
}

// decodeAll reads specs as stored, in order, in a few reads however many there
// are.
func (e *Engine) decodeAll(ctx context.Context, tx *store.Tx, specs []store.StoredSpec) ([]proto.Message, error) {
	plain := make([][]byte, len(specs))
	if e.sealer == nil {
		for i := range specs {
			plain[i] = specs[i].Spec
		}
	} else {
		var err error
		if plain, err = e.sealer.OpenAll(ctx, tx, specs); err != nil {
			return nil, fmt.Errorf("can't read the stored specs: %w", err)
		}
	}
	out := make([]proto.Message, len(specs))
	for i := range specs {
		var err error
		if out[i], err = e.kinds.Decode(resource.Kind(specs[i].At.Kind), plain[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// decode reads a spec stored at at.
func (e *Engine) decode(ctx context.Context, tx *store.Tx, at store.SpecAt, stored []byte) (proto.Message, error) {
	plain, err := e.open(ctx, tx, at, stored)
	if err != nil {
		return nil, fmt.Errorf("can't read the stored spec of %s %s: %w", at.Kind, at.ResourceID, err)
	}
	return e.kinds.Decode(resource.Kind(at.Kind), plain)
}

func acceptedDomains(rules []*dockwellv1.WaveConstraint) []string {
	var names []string
	for _, rule := range rules {
		if rule.GetKind() == "fleet" && rule.AcceptedDowntime {
			names = append(names, rule.Name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// Keep the operator's summary intact. Record their decision from the frozen
// plan, even when applying fails or the plan is later discarded.
func changeAuditDetail(c store.Change) string {
	if !bytes.Contains(c.Plan, []byte(`"accepted_downtime"`)) {
		return c.Summary
	}
	var plan struct{ WaveConstraints []*dockwellv1.WaveConstraint }
	if json.Unmarshal(c.Plan, &plan) == nil {
		if names := acceptedDomains(plan.WaveConstraints); len(names) > 0 {
			return c.Summary + " · Downtime accepted for " + strings.Join(names, ", ")
		}
	}
	return c.Summary
}

// recordPlanned puts a planned change on record, with its items, and
// audits it.
func (e *Engine) recordPlanned(ctx context.Context, tx *store.RevisionTx, c store.Change, items []item) error {
	c.FingerprintScheme = fingerprintKeyed
	var err error
	if c.Items, err = e.changeItems(ctx, tx.Tx, c.ID, items); err != nil {
		return err
	}
	if err := tx.CreateChange(ctx, c); err != nil {
		return err
	}
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: c.CreatedAt, Actor: c.Actor, Action: "change.planned", Subject: c.ID, Detail: changeAuditDetail(c), Surface: c.ProposedVia,
	})
}

// othersThan are what a change's edits are of, but the one at i.
func othersThan(edits []Edit, i int) []resource.Ref {
	out := make([]resource.Ref, 0, len(edits)-1)
	for j := range edits {
		if j != i {
			out = append(out, edits[j].Ref)
		}
	}
	return out
}

// items reads where each edit's resource stands and what the edit wants of
// it, gives new resources their IDs, and checks the edits as a whole. With
// rotate, an edit that sets a secret's value rotates it.
func (e *Engine) items(ctx context.Context, edits []Edit, rotate bool) ([]item, error) {
	return e.itemsWithRemoval(ctx, edits, rotate, nil)
}

func (e *Engine) itemsWithRemoval(ctx context.Context, edits []Edit, rotate bool, removes *Removal) ([]item, error) {
	ctx = withProposedLinks(ctx, edits)
	// Where the scheduler needs to know what a service keeps on its servers and
	// nobody has read it, it's read here, outside the transaction, through those
	// servers, and the items are read again (ADR 0118).
	for range 3 {
		items, err := e.itemsOnce(ctx, edits, rotate, removes)
		var unread *volumesUnread
		if !errors.As(err, &unread) {
			return items, err
		}
		e.volumesOf(ctx, unread.ref, unread.servers, unread.image, true)
	}
	return e.itemsOnce(ctx, edits, rotate, removes)
}

// itemsOnce is items, with what the scheduler hasn't read said as a *volumesUnread.
func (e *Engine) itemsOnce(ctx context.Context, edits []Edit, rotate bool, removes *Removal) ([]item, error) {
	items := make([]item, 0, len(edits))
	seen := map[resource.Ref]bool{}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for i := range edits {
			ed := &edits[i]
			if seen[ed.Ref] {
				return fault.New(ErrInvalid, "the change edits %s twice. Combine the edits into one", ed.Ref)
			}
			seen[ed.Ref] = true
			it, err := e.load(ctx, tx, ed.Ref)
			if err != nil {
				return err
			}
			if err := e.checkEnginePreviewFields(ctx, tx, ed, &it); err != nil {
				return err
			}
			it.pull, it.run, it.adopt, it.adoptName, it.reverses, it.observed = ed.Pull, ed.Run, ed.Adopt, ed.AdoptName, ed.Reverses, ed.Observed
			it.previewOwned, it.credentialRef = ed.previewOwned, ed.credentialRef
			it.namesBuilder = ed.NamesBuilder
			it.public = ed.Public
			it.madeForRoute = ed.MadeForRoute
			if ed.WithContents && (ed.Spec != nil || (ed.Ref.Kind != scope.ProjectKind && ed.Ref.Kind != scope.EnvironmentKind)) {
				return fault.New(ErrInvalid, "%s asks to take what lives in it, which only deleting a project or an environment can. Leave with_contents out", ed.Ref)
			}
			it.withContents, it.deleteShared = ed.WithContents, ed.DeleteShared
			if (ed.DeleteShared || ed.KeepSharedIn != "") && !ed.WithContents {
				return fault.New(ErrInvalid, "%s says what happens to what other projects' apps use, which only deleting a project or an environment with what's in it does. Leave keep_shared_in and delete_shared out", ed.Ref)
			}
			if ed.Base != 0 && it.base != ed.Base {
				return fault.New(ErrStale, "%s changed while this was being planned, and planning from what was read would undo that. Try again, to plan it from the latest", ed.Ref)
			}
			if ed.recoverPromotion {
				// A recovery deploys the committed spec on its original placement.
				// Servers that left the fleet are dropped from its targets only.
				it.spec, it.servers = it.current, it.placed
				it.recoveryTargets = []string{}
				if it.encoded, err = encodeOrNil(it.spec); err != nil {
					return err
				}
				items = append(items, it)
				continue
			}
			if ed.MustCreate && it.current != nil {
				return fault.New(ErrAlreadyExists, "there's already a %s named %s. Pick another name", ed.Ref.Kind, ed.Ref.Name)
			}
			stored := it.id != ""
			if it.id == "" {
				it.id = cmp.Or(ed.ID, e.newID(ed.Ref.Kind))
			}
			switch {
			case ed.Spec != nil:
				if err := e.checkName(ed.Ref, stored); err != nil {
					return err
				}
				it.spec = proto.Clone(ed.Spec)
				if d, ok := it.spec.(*resourcev1.DrainSpec); ok {
					if err := e.prepareDrain(ctx, tx, &it, d); err != nil {
						return err
					}
				}
				if user, ok := it.spec.(*resourcev1.DatabaseUser); ok {
					user.EndsSessions = ed.endsDatabaseSessions
				}
				// As with a push-permission edit, an administrator can change a
				// key without reading back the other credentials. The base revision
				// above pins the exact destination the administrator reviewed.
				if c, ok := it.spec.(*resourcev1.ConnectionSpec); ok && ed.Base > 0 && !ed.Observed && !ed.Reverses && !ed.Restores && installAdmin(ctx) {
					if saved, ok := it.current.(*resourcev1.ConnectionSpec); ok {
						it.spec = withDrainKey(saved, c)
					}
				}
				registryPushOnly := false
				if login, ok := it.spec.(*resourcev1.RegistryLogin); ok && login.AllowPush != nil &&
					proto.Equal(login, &resourcev1.RegistryLogin{AllowPush: login.AllowPush}) {
					current, ok := it.current.(*resourcev1.RegistryLogin)
					if !ok {
						return fault.New(ErrInvalid, "%s needs an existing login to change push permission", ed.Ref)
					}
					updated := proto.CloneOf(current)
					updated.AllowPush = login.AllowPush
					it.spec = updated
					registryPushOnly = true
					it.kept = resource.Kept{Reason: "kept_password", Words: "keeps the login it was saved with"}
				}
				// What the edit keeps is in the spec before anything checks it.
				if len(ed.KeepEnv) > 0 {
					if it.kept, err = e.keepEnv(it, ed.KeepEnv); err != nil {
						return err
					}
				}
				// What a route that signs people in needs of its provider is the provider's
				// as it's saved now, whatever the edit says, before anything checks it, as
				// who must be named depends on it (ADR 0087).
				if rt, ok := it.spec.(*resourcev1.Route); ok {
					if err := e.fillSignIn(ctx, tx, items, ed.Ref, rt); err != nil {
						return fault.New(ErrInvalid, "%s: %w", ed.Ref, err)
					}
				}
				if d, ok := it.spec.(*resourcev1.BackupDestination); ok && !ed.Observed && !ed.Reverses && !ed.Restores {
					if saved, ok := it.current.(*resourcev1.BackupDestination); ok {
						backuppolicy.KeepSFTPCredentials(saved.GetSftp(), d.GetSftp())
					}
				}
				if err := e.kinds.Validate(ed.Ref.Kind, it.spec); err != nil {
					return fault.New(ErrInvalid, "%s isn't valid: %w", ed.Ref, err)
				}
				// Who chose it is Dockwell's to record, not the edit's, from the spec as
				// Validate wrote it out, and an undo or a rollback puts back what was
				// recorded then (#710).
				if t, err := e.kinds.Type(ed.Ref.Kind); err == nil && !ed.Reverses && !ed.Restores && !ed.Observed {
					if s, ok := t.(resource.SaverStamper); ok {
						s.StampSaver(it.current, it.spec, installAdmin(ctx))
					}
				}
				// Before anything compares it with what is there.
				if k, ok := e.keeper(ed.Ref.Kind); ok && it.current != nil && !ed.Observed && !ed.Reverses && !registryPushOnly {
					if it.kept, err = k.Keep(it.current, it.spec); err != nil {
						return fault.New(ErrInvalid, "%s: %w", ed.Ref, err)
					}
				}
				if t, err := e.kinds.Type(ed.Ref.Kind); err == nil && it.current != nil && !ed.Observed && !ed.Reverses && !ed.Restores && !ed.SetsArchitectures {
					if h, ok := t.(resource.Holder); ok {
						h.HoldUnset(it.current, it.spec)
					}
				}
				// A service's placement stays as it is unless the edit sets it (ADR 0118).
				if !ed.SetsPlacement && !ed.Observed && !ed.Reverses && !ed.Restores {
					holdPlacement(it.current, it.spec)
				}
				// Automatic database failover stays as it is unless the edit sets it (ADR 0137).
				if !ed.SetsDatabaseFailover && !ed.Observed && !ed.Reverses && !ed.Restores {
					holdDatabaseFailover(it.current, it.spec)
				}
				if t, err := e.kinds.Type(ed.Ref.Kind); it.current == nil && err == nil && !ed.Reverses {
					if d, ok := t.(resource.NewDefaulter); ok {
						d.DefaultNew(ed.Ref, it.spec)
					}
				}
				if t, err := e.kinds.Type(ed.Ref.Kind); it.current == nil && err == nil {
					if c, ok := t.(resource.NewChecker); ok {
						if err := c.CheckNew(it.spec); err != nil {
							return fault.New(ErrInvalid, "%s isn't valid: %w", ed.Ref, err)
						}
					}
				}
				if t, err := e.kinds.Type(ed.Ref.Kind); err == nil && !ed.Observed && !ed.Reverses {
					if c, ok := t.(resource.ChangeChecker); ok {
						if err := c.CheckInChange(it.current, it.spec, othersThan(edits, i)); err != nil {
							return fault.New(ErrInvalid, "%s: %w", ed.Ref, err)
						}
					}
				}
				if it.encoded, err = resource.Encode(it.spec); err != nil {
					return err
				}
				if vol, ok := it.spec.(*resourcev1.Volume); ok && vol.GetStorageIdentity() != "" {
					it.storageIdentity = vol.GetStorageIdentity()
				}
				// An edit that left its sensitive values out, which the update kept, and
				// changes nothing else a reader reads, restates nothing: it rotates nothing,
				// and reaches no reader (resource.ReadChanger). An undo's values come from a
				// stored revision, not from a person, so there's no guess to hide: it rotates
				// only where what's read changes, as the edit it undoes did (the review's M1).
				restated := it.kept.Reason == "" && !ed.Reverses
				it.rotates = rotate && !registryPushOnly && e.rotating(ed.Ref.Kind) && resource.SetsSensitive(it.spec) &&
					(restated || e.changesWhatsRead(&it))
			case it.current == nil && (!stored || !cloudKind(it.ref.Kind)):
				return fault.New(ErrInvalid, "there's no %s to delete. Check its kind, name and scope", ed.Ref)
			case it.current != nil:
				if err := e.deletesEverywhere(ctx, tx, &it); err != nil {
					return err
				}
				if vol, ok := it.current.(*resourcev1.Volume); ok && vol.GetStorageIdentity() != "" {
					it.storageIdentity = vol.GetStorageIdentity()
				}
			}
			it.keepUnplaced = ed.keepUnplaced
			want, err := e.schedule(ctx, tx, &it, ed)
			if err != nil {
				return err
			}
			if it.servers, err = e.place(ctx, tx, it, want); err != nil {
				return err
			}
			// What a removal lets go of, as withTiesGoing reads it.
			it.forget = ed.Forget
			items = append(items, it)
		}
		var err error
		if items, err = e.withFirstEnvironments(ctx, tx, items); err != nil {
			return err
		}
		if items, err = e.withEnvironmentsGoing(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withContentsGoing(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withTiesGoing(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withExternalAccessFollowing(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withNetworksFollowing(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withRoutesFollowing(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withLinksApart(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withLinksTogether(ctx, tx, items, seen); err != nil {
			return err
		}
		if items, err = e.withRoutesSigningIn(ctx, tx, items, seen); err != nil {
			return err
		}
		// What uses a value the change changes joins it, and once pinned, what uses
		// that, as a value written from another (ADR 0084) changes with what it names,
		// until nothing more joins.
		for range maxUseChain {
			n := len(items)
			if items, err = e.withUsers(ctx, tx, items); err != nil {
				return err
			}
			if err := e.pinAll(ctx, tx, items); err != nil {
				return err
			}
			if len(items) == n {
				break
			}
		}
		items = e.orderByReference(items)
		if err := e.networksPlaced(ctx, tx, items); err != nil {
			return err
		}
		if removes != nil {
			for i := range items {
				items[i].removal = removes
			}
		}
		if len(stripOpenPreviewSharedOnProtection(ctx, tx, items)) > 0 {
			for i := range items {
				if items[i].ref.Kind == scope.EnvironmentKind && items[i].spec != nil {
					if items[i].encoded, err = resource.Encode(items[i].spec); err != nil {
						return err
					}
				}
			}
		}
		return e.check(ctx, tx, items)
	})
	if err != nil {
		return items, err
	}
	return items, e.checkKept(ctx, items)
}

// keepEnv puts the values an edit names to keep into its spec, from what's there.
func (e *Engine) keepEnv(it item, names []string) (resource.Kept, error) {
	t, err := e.kinds.Type(it.ref.Kind)
	if err != nil {
		return resource.Kept{}, fault.New(ErrInvalid, "%w", err)
	}
	k, ok := t.(resource.EnvKeeper)
	_, keeper := t.(resource.Keeper)
	switch {
	case keeper:
		// Both would say what they kept in it.kept, and one would drop the other's word.
		return resource.Kept{}, fmt.Errorf("%s is a kind that keeps what it was made with, so it can't keep environment variables too", it.ref.Kind)
	case !ok:
		return resource.Kept{}, fault.New(ErrInvalid, "%s keeps environment variables, which only a service has. Leave keep_env out", it.ref)
	case it.current == nil:
		return resource.Kept{}, fault.New(ErrInvalid, "%s keeps environment variables, but there's no %s yet to keep them from. Set them in the spec", it.ref, it.ref.Kind)
	}
	kept, err := k.KeepEnv(it.current, it.spec, names)
	if err != nil {
		return resource.Kept{}, fault.New(ErrInvalid, "%s: %w", it.ref, err)
	}
	return kept, nil
}

// checkKept refuses an edit that would take what it kept to a server that hasn't got
// it. A plan sends a spec to every server it would run on, before anyone applies it,
// so what a Keeper put in an edit would reach that server's agent on a proposal
// alone (ADR 0022). Whether it refuses depends only on what the edit gave and where it
// places the resource, never on whether what it gave is the same as what's kept.
func (e *Engine) checkKept(ctx context.Context, items []item) error {
	for i := range items {
		it := &items[i]
		if it.kept.Reason == "" {
			continue
		}
		added := slices.DeleteFunc(slices.Clone(it.servers), func(s string) bool { return slices.Contains(it.placed, s) })
		if len(added) == 0 {
			continue
		}
		names, err := e.serverNames(ctx, added)
		if err != nil {
			return err
		}
		list := make([]string, len(added))
		for j, s := range added {
			list[j] = names[s]
		}
		return fault.New(ErrInvalid, "%s can't go on %s: %s", it.ref.Name, human.List(list), it.kept.Stays)
	}
	return nil
}

// load reads where a resource stands now.
func (e *Engine) load(ctx context.Context, tx *store.Tx, ref resource.Ref) (item, error) {
	t, err := e.kinds.Type(ref.Kind)
	if err != nil {
		return item{}, fault.New(ErrInvalid, "%w", err)
	}
	it := item{ref: ref, level: t.Level(), runs: t.Level().RunsOnServers() && !resource.RunsOnNoServer(t), sealed: resource.Sealed(t)}
	if ref.Kind == "drain" && strings.HasPrefix(ref.Scope, "org_") {
		it.level = resource.LevelOrganization
	}
	r, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return it, nil
	case err != nil:
		return it, err
	}
	it.id, it.base, it.rev = r.ID, r.Revision, r.Revision
	if r.Spec != nil {
		if it.current, err = e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec); err != nil {
			return it, err
		}
		if it.placed, err = e.placement(ctx, tx, it, r.Revision); err != nil {
			return it, err
		}
		if err := markGone(ctx, tx, &it); err != nil {
			return it, err
		}
	}
	return it, nil
}

// markGone notes which of the servers the item touches were removed from
// the fleet. Nothing runs on them any more, so the item takes no steps
// there.
func markGone(ctx context.Context, tx *store.Tx, it *item) error {
	it.gone = nil
	candidates := it.targets()
	if was := it.replicaRemoval(); was != nil && was.GetServer() != "" && !slices.Contains(candidates, was.GetServer()) {
		candidates = append(candidates, was.GetServer())
	}
	for _, s := range candidates {
		gone, err := serverGone(ctx, tx, s)
		if err != nil {
			return err
		}
		if gone {
			it.gone = append(it.gone, s)
		}
	}
	return nil
}

// serverGone reports a server that was removed from the fleet, or never
// was in it.
func serverGone(ctx context.Context, tx *store.Tx, server string) (bool, error) {
	s, err := tx.GetServer(ctx, server)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return true, nil
	case err != nil:
		return false, err
	}
	return s.RevokedAt != nil, nil
}

// placement is where a revision of the item's resource is deployed.
func (e *Engine) placement(ctx context.Context, tx *store.Tx, it item, revision int) ([]string, error) {
	switch {
	case it.level == resource.LevelServer:
		return []string{it.ref.Scope}, nil
	case !it.runs || it.id == "" || revision == 0:
		return nil, nil
	}
	servers, err := tx.Placement(ctx, it.id, revision)
	slices.Sort(servers)
	return servers, err
}

// place decides where the item's new revision goes. A host-level resource
// is on its server. An environment-level one goes where it was asked to,
// or stays where it is, on the servers still in the fleet; a new one, or
// one whose servers were all removed, goes on the only server, and must be
// told where when there is a choice (PRD principle 4). Nothing is placed
// on a removed server.
func (e *Engine) place(ctx context.Context, tx *store.Tx, it item, want []string) ([]string, error) {
	out, err := e.placeOn(ctx, tx, it, want)
	if err != nil {
		return nil, err
	}
	// A service runs only on a server of an architecture it says it runs on, which
	// its server reports, wherever it's placed: as it's made, moved, upgraded or
	// undone (ADR 0102).
	if err := runsThere(ctx, tx, it, out); err != nil {
		return nil, err
	}
	return out, nil
}

// placeOn is where place puts the item, before its architectures are checked.
func (e *Engine) placeOn(ctx context.Context, tx *store.Tx, it item, want []string) ([]string, error) {
	switch {
	case it.spec == nil || !it.runs || it.keepUnplaced:
		return nil, nil
	case it.level == resource.LevelServer:
		return []string{it.ref.Scope}, nil
	}
	// removed says why a service that ran only on removed servers is
	// placed like a new one.
	var removed string
	if want == nil && it.current != nil {
		kept := slices.DeleteFunc(slices.Clone(it.placed), func(s string) bool { return slices.Contains(it.gone, s) })
		if len(kept) > 0 {
			return kept, nil
		}
		if len(it.gone) > 0 {
			removed = fmt.Sprintf("%s ran on %s, which %s removed from the fleet, and ", it.ref.Name, strings.Join(it.gone, ", "), wasOrWere(len(it.gone)))
		} else {
			removed = it.ref.Name + " has no server in the fleet, and "
		}
	}
	active, err := tx.ListServers(ctx)
	if err != nil {
		return nil, err
	}
	if want == nil {
		switch len(active) {
		case 1:
			return []string{active[0].ID}, nil
		case 0:
			return nil, fault.New(ErrInvalid, "%sthere's no server to run %s on. Add a server first", removed, it.ref.Name)
		}
		names := make([]string, len(active))
		for i := range active {
			names[i] = active[i].Name
		}
		return nil, fault.New(ErrInvalid, "%sthere are %d servers, %s, so say which %s runs on", removed, len(active), human.List(names), it.ref.Name)
	}
	if len(want) == 0 {
		return nil, fault.New(ErrInvalid, "%s needs a server to run on. To stop it everywhere, delete it", it.ref.Name)
	}
	out := slices.Clone(want)
	slices.Sort(out)
	out = slices.Compact(out)
	for _, s := range out {
		if !slices.ContainsFunc(active, func(a store.Server) bool { return a.ID == s }) {
			return nil, notInFleet(ctx, tx, s, it.ref.Name)
		}
	}
	return out, nil
}

// notInFleet explains why a resource can't be placed on a server.
func notInFleet(ctx context.Context, tx *store.Tx, server, name string) error {
	if _, err := tx.GetServer(ctx, server); err == nil {
		return fault.New(ErrInvalid, "%s was removed from the fleet, so %s can't run there. Choose a server that is still in it", server, name)
	}
	return fault.New(ErrInvalid, "there's no server %s to run %s on. Choose one in the fleet", server, name)
}

func wasOrWere(n int) string {
	if n == 1 {
		return "was"
	}
	return "were"
}

// checkName refuses a name its kind doesn't accept, and one it takes only from
// what is stored already, for a resource that isn't.
func (e *Engine) checkName(ref resource.Ref, stored bool) error {
	if strings.TrimSpace(ref.Name) == "" {
		return fault.New(ErrInvalid, "a %s needs a name. Give it one", ref.Kind)
	}
	t, err := e.kinds.Type(ref.Kind)
	if err != nil {
		return err
	}
	if c, ok := t.(resource.NameChecker); ok {
		if err := c.CheckName(ref.Name); err != nil {
			return fault.New(ErrInvalid, "%w", err)
		}
	}
	if c, ok := t.(resource.NewNameChecker); ok && !stored {
		if err := c.CheckNewName(ref.Name); err != nil {
			return fault.New(ErrInvalid, "%w", err)
		}
	}
	return nil
}

// check refuses a change that would leave the model broken once it
// applies. It looks at the change as a whole: what is stored, plus what the
// change makes and deletes. So it refuses
//   - an item whose scope isn't there, or goes in the same change;
//   - an item placed on a server that was removed;
//   - a project that would come to life with no environment;
//   - deleting a scope that would still hold something, or the last
//     environment of a project that stays, or the organization's last
//     project;
//   - a resource naming one that isn't there, or isn't on its servers,
//     such as a service mounting a volume (checkReferences);
//   - a resource claiming what another holds, such as a domain and a path
//     (checkClaims);
//   - a resource of a kind that runs on one server placed on several.
//
// It runs when proposing, and again in the transaction that applies, so a
// change planned before the world moved can't slip through.
func (e *Engine) check(ctx context.Context, tx *store.Tx, items []item) error {
	if err := e.checkDrains(ctx, tx, items); err != nil {
		return err
	}
	if err := e.refuseLinkedGoing(ctx, tx, items); err != nil {
		return err
	}
	if err := e.checkPreviewZones(ctx, tx, items); err != nil {
		return err
	}
	byID := make(map[string]*item, len(items))
	for i := range items {
		byID[items[i].id] = &items[i]
	}
	for i := range items {
		it := &items[i]
		if err := e.checkConnectionLinks(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkDatabaseLinks(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkConnectionDestinations(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkConnectionAlertChannels(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkUnsharing(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkCustomOwnership(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkPrefixHeld(ctx, tx, items, it); err != nil {
			return err
		}
		if it.spec == nil {
			continue
		}
		if err := e.checkScope(ctx, tx, it, byID); err != nil {
			return err
		}
		if err := e.checkNames(ctx, tx, items, it); err != nil {
			return err
		}
		if err := e.checkReaches(ctx, tx, items, it); err != nil {
			return err
		}
		if it.level == resource.LevelEnvironment {
			for _, s := range it.servers {
				gone, err := serverGone(ctx, tx, s)
				if err != nil {
					return err
				}
				if gone && (it.recoveryTargets == nil || !slices.Contains(it.placed, s)) {
					return notInFleet(ctx, tx, s, it.ref.Name)
				}
			}
			if err := e.checkOneServer(ctx, tx, it); err != nil {
				return err
			}
		}
		if it.ref.Kind == scope.ProjectKind && it.current == nil {
			envs, err := liveIn(ctx, tx, items, it.id, scope.EnvironmentKind)
			if err != nil {
				return err
			}
			if len(envs) == 0 {
				return fault.New(ErrInvalid, "project %s would have no environment. Make one in it in the same change, such as %s",
					it.ref.Name, scope.DefaultEnvironment)
			}
		}
	}
	for i := range items {
		it := &items[i]
		if it.spec != nil || it.current == nil || it.ref.Kind != scope.ProjectKind && it.ref.Kind != scope.EnvironmentKind {
			continue
		}
		// Its parent keeps a place for things to go, unless it goes too: a
		// project keeps an environment, and the organization a project. A
		// project going says what its environments hold, all at once.
		if parent, ok := byID[it.ref.Scope]; ok && parent.spec == nil {
			continue
		}
		if err := waitForApplying(ctx, tx, it); err != nil {
			return err
		}
		// A scope goes only once what lives in it has gone, in this change
		// or an earlier one.
		if it.ref.Kind == scope.ProjectKind {
			if err := refuseWhatsHeld(ctx, tx, items, it); err != nil {
				return err
			}
		} else {
			left, err := liveIn(ctx, tx, items, it.id, "")
			if err != nil {
				return err
			}
			if len(left) > 0 {
				return fault.New(ErrInvalid, "%s %s still holds %s. Delete %s first, or in the same change", it.ref.Kind, it.ref.Name,
					strings.Join(left, ", "), itOrThem(len(left)))
			}
		}
		siblings, err := liveIn(ctx, tx, items, it.ref.Scope, it.ref.Kind)
		if err != nil {
			return err
		}
		if len(siblings) == 0 {
			where := "the organization"
			if it.ref.Kind == scope.EnvironmentKind {
				project, err := tx.GetResourceByID(ctx, it.ref.Scope)
				if err != nil {
					return err
				}
				where = "project " + project.Name
			}
			return fault.New(ErrInvalid, "%s is the last %s in %s, which needs one. Make another first, or in the same change",
				it.ref.Name, it.ref.Kind, where)
		}
	}
	if err := e.checkClaims(ctx, tx, items); err != nil {
		return err
	}
	if err := e.checkAcross(ctx, tx, items); err != nil {
		return err
	}
	if err := e.checkExternalAccess(ctx, tx, items); err != nil {
		return err
	}
	if err := e.checkCacheReadLinks(ctx, tx, items); err != nil {
		return err
	}
	if err := e.checkReferences(ctx, tx, items); err != nil {
		return err
	}
	return e.checkAnswers(ctx, tx, items)
}

// liveIn names what lives in a scope once the change applies, of one kind
// or of every kind when kind is empty: what is stored there, less what the
// change deletes, plus what it makes.
func liveIn(ctx context.Context, tx *store.Tx, items []item, scopeID string, kind resource.Kind) ([]string, error) {
	stored, err := tx.ListResources(ctx, scopeID, string(kind))
	if err != nil {
		return nil, err
	}
	live := make(map[string]string, len(stored)) // ID → name
	for _, r := range stored {
		live[r.ID] = r.Name
	}
	for i := range items {
		it := &items[i]
		switch {
		case it.ref.Scope != scopeID || kind != "" && it.ref.Kind != kind:
		case it.spec == nil:
			delete(live, it.id)
		default:
			live[it.id] = it.ref.Name
		}
	}
	return slices.Sorted(maps.Values(live)), nil
}

// checkScope refuses an item whose scope isn't there once the change
// applies, or isn't the kind of thing its level lives in.
func (e *Engine) checkScope(ctx context.Context, tx *store.Tx, it *item, byID map[string]*item) error {
	missing := func(what string) error {
		return fault.New(ErrInvalid, "there's no %s %s for %s %s to live in", what, it.ref.Scope, it.ref.Kind, it.ref.Name)
	}
	var want resource.Kind
	switch it.level {
	case resource.LevelServer:
		s, err := tx.GetServer(ctx, it.ref.Scope)
		if errors.Is(err, store.ErrNotFound) || err == nil && s.RevokedAt != nil {
			return missing("server")
		}
		return err
	case resource.LevelOrganization:
		org, err := tx.Organization(ctx)
		if errors.Is(err, store.ErrNotFound) || err == nil && org.ID != it.ref.Scope {
			return missing("organization")
		}
		return err
	case resource.LevelEnvironment:
		want = scope.EnvironmentKind
	case resource.LevelProject:
		want = scope.ProjectKind
	}
	// The change may make its scope, or delete it.
	if in, ok := byID[it.ref.Scope]; ok && in.ref.Kind == want {
		if in.spec != nil {
			return nil
		}
		fix := "delete " + it.ref.Name + " too"
		if it.current == nil {
			fix = "leave " + it.ref.Name + " out"
		}
		return fault.New(ErrInvalid, "this change deletes %s %s, so %s %s has nowhere to live. Keep %s, or %s",
			in.ref.Kind, in.ref.Name, it.ref.Kind, it.ref.Name, in.ref.Name, fix)
	}
	r, err := tx.GetResourceByID(ctx, it.ref.Scope)
	if err == nil && r.Kind == string(want) && r.Spec == nil {
		return scopeWent(ctx, tx, &r, it)
	}
	if errors.Is(err, store.ErrNotFound) || err == nil && r.Kind != string(want) {
		return missing(string(want))
	}
	return err
}

// scopeWent says that what an item lives in was deleted, by its name, and what brings
// it back. An undo is how what a deletion kept comes back, so that's what it points at.
func scopeWent(ctx context.Context, tx *store.Tx, r *store.Resource, it *item) error {
	what := r.Kind + " " + r.Name
	if r.Kind == string(scope.EnvironmentKind) {
		project, err := tx.GetResourceByID(ctx, r.Scope)
		if err != nil {
			return err
		}
		what += " of project " + project.Name
	}
	return fault.New(ErrInvalid, "%s went in %s, so %s %s has nowhere to live. Undo %s first, then this", what, r.ChangeID, it.ref.Kind, it.ref.Name, r.ChangeID)
}

// notWaitingFor holds the changes a scope's deletion doesn't wait for: the change
// itself, and the one it rolls back, which are applying while it's checked.
type notWaitingFor struct{}

func waitsForNone(ctx context.Context, changes ...string) context.Context {
	return context.WithValue(ctx, notWaitingFor{}, changes)
}

// waitForApplying refuses deleting a scope while a change to what's in it is still
// applying. Its revisions are in, so nothing reads as left, but its steps may fail,
// and its rollback would have nowhere to put things back: what it was deleting would
// stay on the server with nothing managing it.
func waitForApplying(ctx context.Context, tx *store.Tx, it *item) error {
	scopes := map[string]bool{it.id: true}
	if it.ref.Kind == scope.ProjectKind {
		envs, err := tx.ListResources(ctx, it.id, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		for i := range envs {
			scopes[envs[i].ID] = true
		}
	}
	applying, err := tx.ChangesIn(ctx, store.ChangeApplying)
	if err != nil {
		return err
	}
	skip, _ := ctx.Value(notWaitingFor{}).([]string)
	for _, id := range applying {
		if slices.Contains(skip, id) {
			continue
		}
		c, err := tx.GetChange(ctx, id)
		if err != nil {
			return err
		}
		if slices.ContainsFunc(c.Items, func(ci store.ChangeItem) bool { return scopes[ci.Scope] || scopes[ci.ResourceID] }) {
			return busyChange(c.ID, "%s %s can't go yet: %s, %q, is still applying what's in it, and if that fails it would have nowhere to put things back. Wait for it to end, then try again",
				it.ref.Kind, it.ref.Name, c.ID, c.Summary)
		}
	}
	return nil
}

// NewProject is the edits that bring a project to life with an environment,
// for a change that puts something in it at once, and the environment's ID
// for that something's scope. One made before, and deleted, continues its
// history, as it would through a change of its own (ADR 0014).
func (e *Engine) NewProject(ctx context.Context, tx *store.Tx, org, name, environment string) (edits []Edit, environmentID string, err error) {
	project := resource.Ref{Kind: scope.ProjectKind, Scope: org, Name: name}
	projectID, err := e.knownID(ctx, tx, project)
	if err != nil {
		return nil, "", err
	}
	env := resource.Ref{Kind: scope.EnvironmentKind, Scope: projectID, Name: cmp.Or(environment, scope.DefaultEnvironment)}
	environmentID, err = e.knownID(ctx, tx, env)
	if err != nil {
		return nil, "", err
	}
	return []Edit{
		{Ref: project, Spec: &resourcev1.Project{}, ID: projectID},
		{Ref: env, Spec: &resourcev1.Environment{}, ID: environmentID},
	}, environmentID, nil
}

// ManagedElsewhere is what a plan says of a container from a Compose project, as
// something else may run that yet, and Dockwell taking it on doesn't stop that. It
// says it when it's taken on and on the first plan that replaces it, which is when it
// starts to matter. It warns and doesn't refuse, as a project someone ran by hand is
// fine to take on.
//
// Each word of what's safe is read from what the tool does, as a plan is what someone
// follows. 1Panel's are from its source, and ADR 0031 says which: its uninstall runs
// docker compose down, then deletes the app's folder, with no way to keep it, and that
// folder holds what its apps bind. Coolify's and Dokploy's deletes are from theirs, as
// ADR 0089 says. No other tool's remove has been read, so a plan says to find out, and
// tells no one to use it.
func ManagedElsewhere(e resource.Elsewhere) Note {
	folder := cmp.Or(e.Folder, "the folder it runs from")
	var message string
	switch e.Manager {
	case "":
		message = fmt.Sprintf("%s came from the Compose project %s, and something may still run that. Until Dockwell changes its image, whatever runs that acts on this container. After that, starting the project again starts a second copy, on the same folders and under the same name. If a panel or a script runs it, find out what its remove does to %s before you use it, as it may delete what this service mounts. If you ran docker compose yourself, don't run that file again",
			e.Container, e.Project, folder)
	case "1Panel":
		message = fmt.Sprintf("1Panel still manages %s, through the Compose project %s. Until Dockwell changes its image, anything done to it in 1Panel acts on this container. After that, 1Panel shows it in error, as it can't find the container. Leave that as it is: Start, Rebuild, Upgrade or editing its settings there starts a second copy, on the same folders and under the same name. Don't uninstall it in 1Panel, at either point: that deletes %s, which holds what this service mounts",
			e.Container, e.Project, folder)
	case "Coolify":
		message = fmt.Sprintf("Coolify still manages %s, through the Compose project %s. Until Dockwell changes its image, what you do to it in Coolify acts on this container. After that, redeploying or restarting it there starts a second copy, on the same volumes. Where it deploys from Git, turn off Auto deploy for it in Coolify first, or a push can replace it or start a second copy. Coolify's scheduled backups of a database stop at that first image change, as they run in its container by name: back it up with Dockwell's backups instead. Don't delete it in Coolify: its delete removes the resource's volumes unless you clear that box, and %s, which holds what this service binds",
			e.Container, e.Project, folder)
	case "Dokploy":
		message = fmt.Sprintf("Dokploy still manages %s, through the Compose project %s. Until Dockwell changes its image, what you do to it in Dokploy acts on this container. After that, deploying it there starts a second copy, on the same volumes. Where it deploys from Git, turn off Autodeploy for it in Dokploy first, or a push can replace it or start a second copy. Don't delete it in Dokploy: its delete runs docker compose down, with --volumes when that box is ticked, and removes %s, which holds what this service binds",
			e.Container, e.Project, folder)
	default:
		message = fmt.Sprintf("%[1]s still manages %[2]s, through the Compose project %[3]s. Until Dockwell changes its image, what you do to it in %[1]s acts on this container. After that, starting or redeploying it there can start a second copy, on the same folders and under the same name. Before you remove it there, find out what that does to %[4]s, as it may delete what this service mounts",
			e.Manager, e.Container, e.Project, folder)
	}
	return Note{Reason: "managed_elsewhere", Message: message, Names: []string{e.Manager, e.Container, e.Project, e.Folder}}
}

// elsewhereNotes are a plan's notes, saying again what else may run what it replaces.
func elsewhereNotes(plan *Plan, notes []Note) []Note {
	out := slices.Clone(notes)
	seen := map[resource.Ref]bool{}
	for i := range plan.Servers {
		steps := plan.Servers[i].Steps
		for j := range steps {
			if e := steps[j].Elsewhere; e != nil && !seen[steps[j].Ref] {
				seen[steps[j].Ref] = true
				n := ManagedElsewhere(*e)
				n.Ref = steps[j].Ref
				out = append(out, n)
			}
		}
	}
	return out
}

// sharedNameNotes are a plan's notes, saying which names what it takes on keeps beside
// others on a network, and what that means. Taking one on changes nothing about it.
func sharedNameNotes(plan *Plan, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range plan.Servers {
		steps := plan.Servers[i].Steps
		for j := range steps {
			for _, n := range steps[j].SharedNames {
				out = append(out, Note{
					Reason: "shares_a_name", Ref: steps[j].Ref, Names: append([]string{n.Name, n.Network}, n.Others...),
					Message: fmt.Sprintf("More than one container answers to %s on the network %s, as they do now: this one and %s. What asks for %s there can reach either, so point what uses it at a name only one of them has",
						n.Name, n.Network, human.List(n.Others), n.Name),
				})
			}
		}
	}
	return out
}

// rootByAgent is list with each device in root marked the same as root, as an agent
// found it (ADR 0097).
func rootByAgent(list []resource.Access, root map[string]bool) []resource.Access {
	if len(root) == 0 {
		return list
	}
	out := slices.Clone(list)
	for i := range out {
		if out[i].Kind == resource.AccessDevice && root[out[i].Path] {
			out[i].SameAsRoot = true
		}
	}
	return out
}

// devicesIn are the devices list reaches that are in root.
func devicesIn(list []resource.Access, root map[string]bool) []string {
	var out []string
	for i := range list {
		if list[i].Kind == resource.AccessDevice && root[list[i].Path] {
			out = append(out, list[i].Path)
		}
	}
	return out
}

// approvedRootDevices are the devices the change that made its latest revision
// found the same as root, which a person approved as such: none for what's new, or
// for a change from before plans said so.
func (e *Engine) approvedRootDevices(ctx context.Context, it *item) (map[string]bool, error) {
	if it.current == nil || it.base == 0 {
		return nil, nil
	}
	out := map[string]bool{}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResource(ctx, string(it.ref.Kind), it.ref.Scope, it.ref.Name)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil
		case err != nil:
			return err
		case r.ChangeID == "":
			return nil
		}
		c, err := tx.GetChange(ctx, r.ChangeID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		var p struct {
			Resources []struct {
				ID          string
				RootDevices []string
			}
		}
		// A plan that can't be read approved nothing, so each device the same as root
		// reads as gained, which is the louder way to be wrong.
		if json.Unmarshal(c.Plan, &p) != nil {
			p.Resources = nil
		}
		for _, rp := range p.Resources {
			if rp.ID == r.ID {
				for _, d := range rp.RootDevices {
					out[d] = true
				}
			}
		}
		return nil
	})
	return out, err
}

// asRoot is what of list is as good as root on a server, by where its agent says each
// path leads.
func asRoot(list []resource.Access, leads map[string]string) []resource.Access {
	var out []resource.Access
	for i := range list {
		if a := list[i].Leading(leads[list[i].Path]); a.AsGoodAsRoot() {
			out = append(out, list[i])
		}
	}
	return out
}

// knownID is the ID a resource has from before, or a new one.
func (e *Engine) knownID(ctx context.Context, tx *store.Tx, ref resource.Ref) (string, error) {
	r, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return e.newID(ref.Kind), nil
	case err != nil:
		return "", err
	}
	return r.ID, nil
}

// withFirstEnvironments gives each project the change brings to life an
// environment in the same change, so no project is ever without one:
// production, as the install's first project has (PRD principle 4), unless
// the change makes one in it. A project deleted before keeps its history,
// and so does its production.
func (e *Engine) withFirstEnvironments(ctx context.Context, tx *store.Tx, items []item) ([]item, error) {
	for i := range items {
		p := items[i]
		if p.ref.Kind != scope.ProjectKind || p.spec == nil || p.current != nil {
			continue
		}
		envs, err := liveIn(ctx, tx, items, p.id, scope.EnvironmentKind)
		if err != nil {
			return items, err
		}
		if len(envs) > 0 {
			continue
		}
		env, err := e.load(ctx, tx, resource.Ref{Kind: scope.EnvironmentKind, Scope: p.id, Name: scope.DefaultEnvironment})
		if err != nil {
			return items, err
		}
		if env.id == "" {
			env.id = e.newID(scope.EnvironmentKind)
		}
		env.spec = &resourcev1.Environment{Protection: scope.DefaultProtection(scope.DefaultEnvironment)}
		if env.encoded, err = resource.Encode(env.spec); err != nil {
			return items, err
		}
		items = append(items, env)
	}
	return items, nil
}

// withEnvironmentsGoing takes a project's environments with it when the change
// deletes it, so deleting a project is one edit, and undoing that brings them back.
// A project can't be left without one, and the last can't go alone (ADR 0036). check
// refuses it if anything would be left in them. An undo takes what its change made and
// no more, so what a later change made in the project stays, and keeps it.
func (e *Engine) withEnvironmentsGoing(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool) ([]item, error) {
	for i := range items {
		if items[i].ref.Kind != scope.ProjectKind || items[i].spec != nil || items[i].current == nil || items[i].reverses {
			continue
		}
		project := items[i].id
		envs, err := tx.ListResources(ctx, project, string(scope.EnvironmentKind))
		if err != nil {
			return items, err
		}
		for j := range envs {
			ref := resource.Ref{Kind: scope.EnvironmentKind, Scope: project, Name: envs[j].Name}
			if named[ref] {
				continue
			}
			env, err := e.load(ctx, tx, ref)
			if err != nil {
				return items, err
			}
			items = append(items, env)
		}
	}
	return items, nil
}

// withContentsGoing takes what lives directly in a scope and, for a project,
// in each of its environments. Each resource is a deletion in the same plan,
// checked and ordered as an edit a person names one by one (ADR 0074).
func (e *Engine) withContentsGoing(ctx context.Context, tx *store.Tx, items []item, named map[resource.Ref]bool) ([]item, error) {
	n := len(items)
	for i := range n {
		if !items[i].withContents || items[i].spec != nil || items[i].current == nil {
			continue
		}
		scopes := []string{items[i].id}
		if items[i].ref.Kind == scope.ProjectKind {
			envs, err := tx.ListResources(ctx, items[i].id, string(scope.EnvironmentKind))
			if err != nil {
				return items, err
			}
			for j := range envs {
				scopes = append(scopes, envs[j].ID)
			}
		}
		for _, parent := range scopes {
			inside, err := tx.ListResources(ctx, parent, "")
			if err != nil {
				return items, err
			}
			for j := range inside {
				ref := resource.Ref{Kind: resource.Kind(inside[j].Kind), Scope: parent, Name: inside[j].Name}
				// withEnvironmentsGoing already added each environment itself.
				if named[ref] || ref.Kind == scope.EnvironmentKind {
					continue
				}
				named[ref] = true
				it, err := e.load(ctx, tx, ref)
				if err != nil {
					return items, err
				}
				if it.servers, err = e.place(ctx, tx, it, nil); err != nil {
					return items, err
				}
				items = append(items, it)
			}
		}
	}
	return items, nil
}

// refuseWhatsHeld refuses deleting a project while something would stay in it: what
// stays in it, and what stays in each environment going with it, and where. Each is
// named by its kind, and with the command that deletes it, as that's what differs.
func refuseWhatsHeld(ctx context.Context, tx *store.Tx, items []item, project *item) error {
	going := make(map[string]bool, len(items))
	for i := range items {
		if items[i].spec == nil {
			going[items[i].id] = true
		}
	}
	stored, err := tx.ListResources(ctx, project.id, "")
	if err != nil {
		return err
	}
	environments := 0
	for i := range stored {
		if stored[i].Kind == string(scope.EnvironmentKind) {
			environments++
		}
	}
	var words, commands []string
	hasTemplates := false
	held := func(r *store.Resource, env string) string {
		if r.Kind == string(compose.TemplateKind) {
			hasTemplates = true
			return "Compose template " + r.Name
		}
		command := fmt.Sprintf("dockwell %ss delete %s --project %s", r.Kind, r.Name, project.ref.Name)
		if env != "" && environments > 1 {
			command += " --environment " + env
		}
		commands = append(commands, command)
		return r.Kind + " " + r.Name
	}
	for i := range stored {
		if !going[stored[i].ID] {
			words = append(words, held(&stored[i], ""))
			continue
		}
		inside, err := tx.ListResources(ctx, stored[i].ID, "")
		if err != nil {
			return err
		}
		var here []string
		for j := range inside {
			if !going[inside[j].ID] {
				here = append(here, held(&inside[j], stored[i].Name))
			}
		}
		if len(here) > 0 {
			words = append(words, human.List(here)+" in "+stored[i].Name)
		}
	}
	if hasTemplates {
		return fault.New(ErrInvalid, "project %s still holds %s, so it stays. Open Compose templates in that project to review deleting a template, or use Delete in Projects to review deleting the project and everything in it",
			project.ref.Name, human.List(words))
	}
	if len(commands) == 0 {
		return nil
	}
	return fault.New(ErrInvalid, "project %s still holds %s, so it stays. Delete %s first, with %s, or in the same change, or take %s with it: dockwell projects delete %s --with-contents",
		project.ref.Name, human.List(words), itOrThem(len(commands)), human.List(commands), itOrThem(len(commands)), project.ref.Name)
}

func itOrThem(n int) string {
	if n == 1 {
		return "it"
	}
	return "them"
}

// plan asks each server's agent what the items would take there. A server
// that isn't connected is planned from its last known desired state, and
// one that was removed has no steps. Items that run on no server make
// revisions without steps.
//
// Planning changes nothing on any server, and the same items against the
// same state give the same plan. They give the same fingerprint too, for
// the change changeID: the fingerprint leaves out the IDs given to new
// resources, which differ every time. A kind that may hold secrets is
// digested for that change alone, so two changes' fingerprints never say
// they set the same value.
//
// A rollback's plan never fails for an agent: one that can't plan now is
// planned from its server's last known desired state, like an offline
// one, and its steps wait for Resume to plan them against the server.
func (e *Engine) planItems(ctx context.Context, changeID string, items []item, rollback bool, with planWith) (*Plan, error) {
	if len(items) == 1 && items[0].signInRepairServer != "" {
		return e.planSignInRepair(ctx, changeID, &items[0])
	}
	markReplicaRetired(items)
	carryFleetMoveAccounts(items, with.fleetMove, with.reverts != "")
	if err := validateLossPlacement(with.loss, items); err != nil {
		return nil, err
	}
	lossNotes, err := reviewLossPolicies(items)
	if err != nil {
		return nil, err
	}
	ufwNotes, err := reviewUFW(items, with.reverts != "")
	if err != nil {
		return nil, err
	}
	lossNotes = append(lossNotes, ufwNotes...)
	// What each service's steps wait for before it starts: the port paths of links
	// to a database on another server it reads there (ADR 0134).
	var portPaths map[resource.Ref]map[string][]string
	if slices.ContainsFunc(items, func(it item) bool { return it.ref.Kind == serviceKind && len(it.servers) > 0 }) {
		if err := e.db.View(ctx, func(tx *store.Tx) (err error) {
			var unchecked []Note
			portPaths, unchecked, err = e.portPathKeys(ctx, tx, items)
			if err != nil {
				return err
			}
			lossNotes = append(lossNotes, unchecked...)
			waits, err := e.portPathNotes(ctx, tx, items, portPaths)
			lossNotes = append(lossNotes, waits...)
			return err
		}); err != nil {
			return nil, err
		}
	}
	for i := range ufwNotes {
		note := &ufwNotes[i]
		if note.Reason != "ufw_restore" {
			continue
		}
		traffic, err := e.ufwRestoreTrafficNote(ctx, note.Ref, with.reverts)
		if err != nil {
			return nil, err
		}
		if traffic != nil {
			lossNotes = append(lossNotes, *traffic)
		}
	}
	removal := with.removal
	// Which certificate's key a route proven by DNS takes where, read once (ADR 0088).
	var keys *keyContext
	var keyNotes []Note
	if err := e.checkCertificates(ctx, items); err != nil {
		return nil, err
	}
	// The server a removal takes out takes no step for what it leaves there.
	removal = leaving(items, removal)
	if slices.ContainsFunc(items, func(it item) bool {
		return it.ref.Kind == volumeKind && it.current != nil || cloudKind(it.ref.Kind) && it.spec == nil
	}) {
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			notes, err := e.retiredCopyDeleteNotes(ctx, tx, items, removal)
			lossNotes = append(lossNotes, notes...)
			return err
		}); err != nil {
			return nil, err
		}
	}
	var servers, removed []string
	byServer := map[string][]*item{}
	for i := range items {
		it := &items[i]
		for _, s := range it.targets() {
			if _, ok := byServer[s]; !ok {
				servers = append(servers, s)
			}
			byServer[s] = append(byServer[s], it)
		}
		for _, s := range it.gone {
			if !slices.Contains(removed, s) {
				removed = append(removed, s)
			}
		}
	}
	// A server a removal takes steps on for some items, and lets go of others, is one
	// with steps (ADR 0090).
	removed = slices.DeleteFunc(removed, func(s string) bool { return slices.Contains(servers, s) })
	for _, server := range servers {
		var ssh, otherAccess bool
		for _, it := range byServer[server] {
			ssh = ssh || it.ref.Kind == "ssh.config"
			otherAccess = otherAccess || it.ref.Kind == "fail2ban.jail" || (it.ref.Kind != "ssh.config" && e.guardsAccess(it.ref.Kind))
		}
		if ssh && otherAccess {
			return nil, fault.New(ErrInvalid, "plan SSH settings separately from other access edits on the same server")
		}
	}
	// The server leaving is on the plan as one, steps or not, as one with nothing on it has none.
	if removal != nil && !slices.Contains(servers, removal.Server) && !slices.Contains(removed, removal.Server) {
		removed = append(removed, removal.Server)
	}
	names, err := e.serverNames(ctx, slices.Concat(servers, removed))
	if err != nil {
		return nil, err
	}

	// A new resource's ID is given when it is planned, so planning again
	// gives another. The fingerprint names it by its place in the change.
	fresh := map[string]string{}
	for i := range items {
		if items[i].base == 0 {
			fresh[items[i].id] = fmt.Sprintf("new#%d", i)
		}
	}
	stable := func(s string) string {
		if v, ok := fresh[s]; ok {
			return v
		}
		return s
	}
	ref := func(r resource.Ref) string { return fmt.Sprintf("%s|%s|%s", r.Kind, stable(r.Scope), r.Name) }

	plan := &Plan{LossMove: with.loss, FleetMove: with.fleetMove, Removes: removal, CloudResolve: with.cloudResolve, Empties: with.empties, Unholds: with.unholds, Notes: lossNotes, PreviewProvenance: with.previewProvenance, PreviewTeardownInfo: with.previewTeardown, PreviewDeployGuard: with.previewDeployGuard, PreviewShareOp: with.previewShareOp, PreviewStripSharedValues: with.previewStripSharedValues}
	if !rollback {
		for i := range items {
			it := &items[i]
			if it.ref.Kind != scope.EnvironmentKind || it.current == nil || it.spec == nil {
				continue
			}
			before, okB := it.current.(*resourcev1.Environment)
			after, okA := it.spec.(*resourcev1.Environment)
			if !okB || !okA || scope.Protected(it.ref.Name, before) || !scope.Protected(it.ref.Name, after) {
				continue
			}
			dropped := len(before.GetPreviews().GetSharedValueIds()) - len(after.GetPreviews().GetSharedValueIds())
			if dropped > 0 {
				plan.Notes = append(plan.Notes, Note{
					Reason:  "preview_shared_values_revoked",
					Ref:     it.ref,
					Names:   []string{it.ref.Name},
					Message: fmt.Sprintf("Protecting %s stops %d preview sharing mark(s) made while it was open and plans removing shared values from active previews.", it.ref.Name, dropped),
				})
			}
		}
	}
	// fp is the fingerprint, and plain the one an earlier version would
	// have made, which differ only in how they digest a spec.
	keyed, plain := sha256.New(), sha256.New()
	fp := io.MultiWriter(keyed, plain)
	if with.previewShareOp != nil {
		var createID string
		if with.previewShareOp.Create != nil {
			createID = with.previewShareOp.Create.ID
		}
		fmt.Fprintf(fp, "preview share %s|%s\n", createID, with.previewShareOp.RevokeID)
	}
	for i := range lossNotes {
		note := &lossNotes[i]
		if note.Reason == "ufw_restore_traffic" {
			fmt.Fprintf(fp, "ufw restore traffic %s|%q\n", ref(note.Ref), note.Names)
		}
		if note.Reason == retiredCopyDelete || note.Reason == retiredCopyCloudDelete {
			fmt.Fprintf(fp, "%s %s|%q\n", note.Reason, ref(note.Ref), retiredCopyNoteNames(note))
		}
	}
	if with.loss != nil {
		fmt.Fprintf(fp, "lost replica %s|%s|%s|%d|%d\n", with.loss.Source, with.loss.Target, with.loss.ServiceID, with.loss.Bound, with.loss.Since.UnixMilli())
	}
	if with.fleetMove != nil {
		data, err := json.Marshal(with.fleetMove)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(fp, "fleet move %s\n", data)
	}
	if with.empties != "" {
		fmt.Fprintf(fp, "empties %s\n", with.empties)
	}
	if removal != nil {
		fmt.Fprintf(fp, "removes %s|%t\n", removal.Server, removal.Compromised)
		for i := range items {
			if items[i].forget {
				fmt.Fprintf(fp, "forget %s\n", ref(items[i].ref))
			}
			if items[i].keepUnplaced {
				fmt.Fprintf(fp, "keep_unplaced %s\n", ref(items[i].ref))
			}
		}
	}
	for i := range items {
		it := &items[i]
		if it.changes() {
			plan.Revisions++
		}
		item := func(digest []byte) string {
			return fmt.Sprintf("item %s|%s|%d|%t|%x|%s", stable(it.id), ref(it.ref), it.base, it.spec != nil, digest, strings.Join(it.servers, " "))
		}
		if target := it.restartTarget; target != nil {
			fmt.Fprintf(fp, "pinned restart %s|%s|%s\n", ref(it.ref), target.Server, target.Container)
		}
		if target := it.dockerLoggingTarget; target != nil {
			fmt.Fprintf(fp, "pinned logging %s|%s|%s\n", ref(it.ref), target.Server, target.Container)
		}
		sum := sha256.Sum256(it.encoded)
		_, _ = fmt.Fprintf(keyed, "%s|%t\n", item(e.digest(changeID, it)), it.rotates)
		_, _ = io.WriteString(plain, item(sum[:])+"\n")
	}
	actions := map[string][]resource.Action{}       // each item's steps, on every server
	access := map[string][]resource.Access{}        // what each item gains on its servers
	installs := map[string]*resource.Install{}      // what each server's host installs
	reboots := map[string]*resource.Reboot{}        // which servers' hosts reboot
	upgrades := map[string]*resource.AgentUpgrade{} // which servers' agents upgrade
	units := map[string]*resource.Unit{}            // what each server's host does to a unit
	panels := map[string]*resource.Panel{}          // what each server's host does to a panel
	keeps := map[string][]resource.Access{}         // what each keeps while it runs something else
	rootDevicesOf := map[string][]string{}          // which of each's devices its agent finds the same as root
	var before, after map[resource.Ref]proto.Message
	var takes map[resource.Ref][]resource.Access
	if len(servers) > 0 {
		if before, after, err = e.named(ctx, items); err != nil {
			return nil, err
		}
		if takes, err = e.takeovers(ctx, items); err != nil {
			return nil, err
		}
	}
	// Each route's steps at Cloudflare, which the control plane takes (ADR 0104).
	provided, err := e.publishing(ctx, changeID, items, with.reverts, removal, with.cloudResolve)
	if err != nil {
		return nil, err
	}
	// A DNS provider's steps at Cloudflare, as setting a zone's mode or putting a
	// record back, belong to no server: the control plane takes them, so they go on
	// its own server's plan, and its agent plans nothing for them (ADR 0104).
	var controlOnly []*item
	for i := range items {
		if it := &items[i]; (it.ref.Kind == dnsProviderKind || cloudKind(it.ref.Kind)) && len(provided[it.ref]) > 0 {
			controlOnly = append(controlOnly, it)
		}
	}
	control := ""
	if len(controlOnly) > 0 {
		if control = e.ControlServer(); control == "" {
			return nil, fault.New(ErrInvalid, "this control plane doesn't know its own server, so it can't take %s's provider steps", controlOnly[0].ref.Name)
		}
		if !slices.Contains(servers, control) {
			servers = append(servers, control)
			more, err := e.serverNames(ctx, []string{control})
			if err != nil {
				return nil, err
			}
			maps.Copy(names, more)
		}
	}
	// A key approval is bound to an unchanged route, its current placement
	// and exactly one destination. Rebuild the same step at apply time.
	plan.SendCertificate = with.sendCertificate
	if with.reviewed != nil {
		plan.SendCertificate = with.reviewed.SendCertificate
	}
	if server := plan.SendCertificate; server != "" {
		if len(items) != 1 || items[0].changes() || !slices.Contains(items[0].placed, server) {
			return nil, fault.New(ErrInvalid, "the route changed. Plan the certificate delivery again")
		}
		it := &items[0]
		rt, ok := it.spec.(*resourcev1.Route)
		if !ok || !rt.GetFleet().GetOwnerDns() {
			return nil, fault.New(ErrInvalid, "the route no longer uses owner-kept DNS")
		}
		a, _, err := e.keyFor(ctx, e.keys(ctx), rt, it.ref, server)
		if err != nil {
			return nil, err
		}
		if a == nil {
			return nil, fault.New(ErrInvalid, "this server has already been approved for the certificate")
		}
		access[it.id] = []resource.Access{*a}
		actions[it.id] = []resource.Action{resource.ActionUpdate}
		plan.Servers = []ServerPlan{{Server: server, Name: names[server], Steps: []resource.Step{{Ref: it.ref, Action: resource.ActionUpdate, HostAccess: access[it.id]}}}}
		fmt.Fprintf(fp, "deliver certificate %s|%s|%s\n", server, ref(it.ref), a.Address)
		servers = nil
	}
	seenUnproxy := map[resource.Ref]bool{}
	for _, server := range servers {
		its := byServer[server]
		sp := ServerPlan{Server: server, Name: names[server]}
		var steps []resource.Step
		agent, online := e.agents.Agent(server)
		// A server whose plan holds only the control plane's steps at Cloudflare needs
		// nothing of its agent (the review's L8).
		sp.Offline = !online && len(its) > 0
		sp.WaitForReconnect = sp.Offline && !slices.ContainsFunc(its, func(it *item) bool {
			return it.replicaDeferred != server && (it.removal == nil || it.replicaRemoval() == nil)
		})
		agentItems := slices.DeleteFunc(slices.Clone(its), func(it *item) bool { return it.ref.Kind == pgreplica.Kind })
		firewallPositions := firewallOrder(its, server, false)
		orderFirewall(agentItems, firewallPositions, func(it *item) resource.Ref { return it.ref })
		if online && len(agentItems) > 0 {
			var err error
			steps, err = e.planOn(ctx, agent, server, sp.Name, agentItems, with.reverts)
			if resource.ReasonOf(err) == firewall.ReasonStepWouldCutAccess {
				widerFirst := firewallOrder(its, server, true)
				if !maps.Equal(firewallPositions, widerFirst) {
					orderFirewall(agentItems, widerFirst, func(it *item) resource.Ref { return it.ref })
					if reordered, retryErr := e.planOn(ctx, agent, server, sp.Name, agentItems, with.reverts); retryErr == nil {
						steps, err, firewallPositions = reordered, nil, widerFirst
					}
				}
			}
			if err != nil {
				if !rollback && !with.moveCleanup {
					return nil, err
				}
				e.logger.WarnContext(ctx, "using a server's last known state because its agent can't plan the remaining steps now",
					slog.String("server", sp.Name), slog.String("error", err.Error()))
				sp.Unplanned = couldntPlan(err)
			}
		}
		if sp.Offline || sp.Unplanned != "" {
			for _, it := range its {
				if it.ref.Kind == pgreplica.Kind {
					continue
				}
				if it.restartTarget != nil {
					return nil, fault.New(ErrOffline, "%s must be connected to verify the instance to restart", sp.Name)
				}
				if it.restoreOn(server) != nil || it.backups[server] != "" {
					// Nothing but its server can say what a restore or a backup would
					// stop, or whether it still has what a restore brings back.
					return nil, fault.New(ErrOffline, "%s isn't connected, and only its agent can plan a backup or restore of %s. Try again once it reconnects", sp.Name, it.ref.Name)
				}
				d, err := e.kinds.Driver(it.ref.Kind)
				if err != nil {
					return nil, err
				}
				step, err := resource.PlanStep(d, it.ref, it.currentOn(server), it.desiredOn(server))
				if err != nil {
					return nil, err
				}
				// Only the server can say what its tag names now, so a pull is a
				// step there whatever the specs say, and the change waits for it
				// as it does for any step there.
				if it.pull && it.desiredOn(server) != nil {
					if step.Action == resource.ActionNone {
						if step.Decision, err = d.Plan(it.currentOn(server), it.desiredOn(server), []resource.Change{{Path: "image"}}); err != nil {
							return nil, err
						}
					}
					step.Pull = step.Action != resource.ActionNone
				}
				if it.restart != "" && step.Action == resource.ActionNone {
					// As the agent would, were it there to say, at the most it
					// could cost: a plan from a last known state can't tell.
					if step.Decision, err = d.Plan(it.currentOn(server), it.desiredOn(server), nil); err != nil {
						return nil, err
					}
				}
				step.Restart = it.restart
				steps = append(steps, step)
			}
		}
		ids := map[resource.Ref]string{}
		// Where the agent says each server path leads, which only it can read.
		leads := map[string]string{}
		// Which devices the agent says are the same as root, which only it can tell.
		rootDevices := map[string]bool{}
		moved := map[string]bool{}
		var alongside []resource.Unmanaged
		via := map[string][]string{}
		for i := range steps {
			maps.Copy(leads, steps[i].Leads)
			maps.Copy(via, steps[i].Via)
			for _, p := range steps[i].DeviceRoot {
				rootDevices[p] = true
			}
			steps[i].DeviceRoot = nil
			for _, p := range steps[i].LeadsMoved {
				moved[p] = true
			}
			if alongside == nil {
				alongside = steps[i].Alongside
			}
			steps[i].Leads, steps[i].LeadsMoved, steps[i].Alongside, steps[i].Via = nil, nil, nil, nil
		}
		// A person approves the plan as a whole, so each step goes by where every path
		// in it leads: a service and the bind volume it mounts are two steps.
		for i := range steps {
			if len(leads) > 0 {
				steps[i].PlannedLeads = maps.Clone(leads)
			}
		}
		// What each item reaches on this server that it couldn't, from its
		// specs: the control plane decides it, whatever the agent says. What a
		// backup says it came from is the agent's, and can only make a plan louder.
		gains := map[resource.Ref][]resource.Access{}
		mounts, err := e.holdingsOn(ctx, server, its, before, after, paths{leads: leads, via: via}, alongside)
		if err != nil {
			return nil, err
		}
		backupOf := map[resource.Ref][]string{}
		for i := range steps {
			if r := steps[i].Restore; r != nil {
				backupOf[steps[i].Ref] = r.Reached
			}
		}
		for _, it := range its {
			ids[it.ref] = it.id
			// A device is as root as its agent finds it now, and was as root as the
			// change that made the latest revision found it: one that's root now but
			// wasn't then is new access, which a person approves (ADR 0097).
			approved, err := e.approvedRootDevices(ctx, it)
			if err != nil {
				return nil, err
			}
			// What the agent finds can only make it louder: one that plans no step
			// there says nothing, and what was approved as root stays so.
			found := maps.Clone(approved)
			if found == nil {
				found = map[string]bool{}
			}
			maps.Copy(found, rootDevices)
			now := e.reach(it.ref, it.desiredOn(server), after)
			rootDevicesOf[it.id] = append(rootDevicesOf[it.id], devicesIn(now, found)...)
			gained := resource.NewAccess(rootByAgent(e.reach(it.ref, it.currentOn(server), before), approved), rootByAgent(now, found))
			if desired := it.desiredOn(server); desired != nil {
				gained = append(gained, takes[it.ref]...)
				if it.adopt != "" {
					gained = append(gained, resource.Access{Kind: resource.AccessTakesOn, Path: it.adoptName})
				}
				for _, port := range it.public {
					gained = append(gained, resource.Access{Kind: resource.AccessPublicPort, Path: port, Detail: it.ref.Name})
				}
				reaches := append(rootByAgent(e.reach(it.ref, desired, after), found), mounts.holderOf(it.ref)...)
				gained = append(gained, resource.NewAccess(gained, mounts.gained(it.ref))...)
				// What runs has all a resource reaches, so where that's as good as
				// root, running something else is as much as reaching it anew.
				if e.runsSomethingElse(it, server) {
					gained = append(gained, resource.NewAccess(gained, asRoot(reaches, leads))...)
				}
				// What a person approved was where a path led then.
				gained = append(gained, resource.NewAccess(gained, movedOff(reaches, moved))...)
				if kept := resource.NewAccess(gained, e.keptWhileRunningElse(it, server, reaches, leads)); len(kept) > 0 {
					keeps[it.id] = append(keeps[it.id], resource.NewAccess(keeps[it.id], kept)...)
					fmt.Fprintf(fp, "keeps %s|%s|%v\n", server, ref(it.ref), kept)
				}
				// What a backup holds came from what its volume reached then, and a
				// volume of that name now may reach far less.
				if len(asRoot(reaches, leads)) == 0 {
					was := backupOf[it.ref]
					if src := it.restoreOn(server); src != nil && src.Backup != "" && len(was) == 0 {
						if was, err = e.reachedThen(ctx, src.Backup); err != nil {
							return nil, err
						}
					}
					for _, p := range was {
						gained = append(gained, resource.Access{Kind: resource.AccessBackupOf, Path: p})
					}
				}
			} else {
				// Deleting a private route can leave what it served to a public one
				// above it (openings).
				gained = append(gained, takes[it.ref]...)
			}
			for j := range gained {
				gained[j] = gained[j].Leading(leads[gained[j].Path])
				if gained[j].Kind == resource.AccessDevice && rootDevices[gained[j].Path] {
					gained[j].SameAsRoot = true
				}
			}
			if len(gained) > 0 {
				gains[it.ref] = gained
				access[it.id] = append(access[it.id], resource.NewAccess(access[it.id], gained)...)
				fmt.Fprintf(fp, "access %s|%s|%v\n", server, ref(it.ref), gained)
			}
		}
		if len(firewallPositions) > 1 {
			proposalPositions := make(map[resource.Ref]int, len(firewallPositions))
			for i, it := range its {
				if firewallStep(it.ref) {
					proposalPositions[it.ref] = i + 1
				}
			}
			orderFirewall(steps, proposalPositions, func(step resource.Step) resource.Ref { return step.Ref })
		}
		steps = fleetCacheCleanupSteps(with.fleetMove, with.reverts != "", server, steps, its)
		steps = e.deletesBeforeMoves(e.insideGoesAfter(order(steps), its), its)
		orderUFWSteps(steps, its)
		if len(firewallPositions) > 1 {
			var beforeOrder []resource.Ref
			for i := range steps {
				step := &steps[i]
				if step.Action != resource.ActionNone && firewallStep(step.Ref) {
					beforeOrder = append(beforeOrder, step.Ref)
				}
			}
			orderFirewall(steps, firewallPositions, func(step resource.Step) resource.Ref { return step.Ref })
			if !slices.IsSortedFunc(beforeOrder, func(a, b resource.Ref) int {
				return cmp.Compare(firewallPositions[a], firewallPositions[b])
			}) {
				plan.Notes = append(plan.Notes, Note{
					Reason: "firewall_access_order", Names: []string{sp.Name},
					Message: "Firewall edits on " + sp.Name + " that widen access run first to keep the server reachable.",
				})
			}
		}
		for i := range steps {
			s := &steps[i]
			// The fingerprint covers what an install installs, so a person never
			// applies a list they didn't see.
			if in := s.Install; in != nil {
				// The pins are fixed, but live-restore can change between
				// review and apply. Never silently lose a reviewed exemption.
				if prior := cmp.Or(with.reviewed, with.resumed); prior != nil {
					if was := prior.step(server, s.Ref); was != nil && was.Install != nil {
						if with.reviewed != nil && was.Install.DockerRestarts && was.Install.KeepsRunning && !in.KeepsRunning {
							if a, ok := agent.(interface{ ChecksInstallLiveRestore() bool }); ok && !a.ChecksInstallLiveRestore() {
								return nil, fault.New(ErrPlanChanged, "Upgrade the agent on %s to apply this", sp.Name)
							}
							return nil, fault.New(ErrPlanChanged, "Docker live-restore is off or could not be verified on %s. Containers may stop. Plan again", sp.Name)
						}
						in.KeepsRunning = was.Install.KeepsRunning
					}
				}
				installs[ids[s.Ref]] = in
				for _, p := range in.Packages {
					fmt.Fprintf(fp, "install %s|%s|%s|%s|%s\n", server, ref(s.Ref), p.Name, p.From, p.To)
				}
				fmt.Fprintf(fp, "install-after %s|%t|%t\n", server, in.Reboot, in.DockerRestarts)
			}
			// What the agent plans of a reboot is that it reboots; the control plane says
			// which server it is, and how long its last reboot took.
			if s.Reboot != nil {
				s.Reboot = e.rebootOf(ctx, server)
				reboots[ids[s.Ref]] = s.Reboot
				fmt.Fprintf(fp, "reboot %s|%s|%t\n", server, ref(s.Ref), s.Reboot.ControlServer)
			}
			// What an agent's upgrade runs is the control plane's install script, by
			// its SHA-256, which the plan says and the agent checks (ADR 0094).
			if u := s.AgentUpgrade; u != nil {
				if it := itemOf(its, s.Ref); it != nil && it.upgrade != nil {
					u.To, u.ScriptSHA256 = it.upgrade.Version, it.upgrade.ScriptSHA256
				}
				upgrades[ids[s.Ref]] = u
				fmt.Fprintf(fp, "agent-upgrade %s|%s|%s|%s|%s\n", server, ref(s.Ref), u.From, u.To, u.ScriptSHA256)
			}
			// What an action on a unit does is what the agent read of it: a unit that
			// moved since makes the plan stale.
			if g := s.DockerStorageGuard; g != nil {
				data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(g.Proto())
				if err != nil {
					return nil, err
				}
				fmt.Fprintf(fp, "docker-storage %s|%x\n", server, data)
			}
			if d := s.DockerDaemon; d != nil {
				fmt.Fprintf(fp, "docker-daemon %s|%s|%s\n", server, ref(s.Ref), d.GetEvidence())
			}
			if m := s.Toolbox; m != nil {
				fmt.Fprintf(fp, "host-toolbox %s|%s|%s\n", server, ref(s.Ref), m.Proto().GetEvidence())
			}
			if m := s.DockerMaintenance; m != nil {
				data, err := (proto.MarshalOptions{Deterministic: true}).Marshal(m)
				if err != nil {
					return nil, err
				}
				fmt.Fprintf(fp, "docker-maintenance %s|%x\n", server, data)
			}
			if u := s.Unit; u != nil {
				units[ids[s.Ref]] = u
				fmt.Fprintf(fp, "unit %s|%s|%s|%s|%t|%s|%s|%s|%d|%t\n", server, ref(s.Ref), u.Name, u.Action, u.WasRunning, u.WasAtBoot,
					strings.Join(u.With, ","), strings.Join(u.Triggers, ","), u.Guard, u.DockerRestarts)
			}
			// What stopping a panel stops is what the agent read of each part: one that
			// moved since makes the plan stale (ADR 0089).
			if p := s.Panel; p != nil {
				panels[ids[s.Ref]] = p
				// A handover's chosen domains and the digest of what was checked of them
				// are in it too, so the plan a person confirmed is what the agent checks.
				fmt.Fprintf(fp, "panel %s|%s|%s|%t|%t|%t|%s|%s|%s", server, ref(s.Ref), p.Kind, p.Start, p.Proxy, p.Apps, p.Stays, strings.Join(p.Domains, ","), p.Evidence)
				for _, part := range p.Parts {
					fmt.Fprintf(fp, "|%s,%t,%t,%s,%d", part.Name, part.Swarm, part.WasRunning, part.WasRestart, part.WasReplicas)
					// What a start puts back of a Swarm service is in it too.
					for _, port := range part.WasPorts {
						fmt.Fprintf(fp, ",%s:%d:%d:%s", port.Protocol, port.Target, port.Published, port.Mode)
					}
					fmt.Fprintf(fp, ",%q", part.WasNetworks)
				}
				fmt.Fprintln(fp)
			}
			// Which login a pull signs in with is the control plane's pick: a login
			// added or removed since makes the plan stale (ADR 0086).
			if s.RegistryLogin != "" {
				fmt.Fprintf(fp, "login %s|%s|%s|%s\n", server, ref(s.Ref), s.RegistryLogin, s.RegistryLoginVersion)
			}
			if len(s.BuildLogins) > 0 {
				fmt.Fprintf(fp, "build-logins %s|%s|%s|%s\n", server, ref(s.Ref), strings.Join(s.BuildLogins, ","), strings.Join(s.BuildLoginVersions, ","))
			}
			if s.Action == resource.ActionNone {
				was := unfinishedOn(its, s.Ref, server)
				if was == nil {
					continue
				}
				*s = *was
				s.Finishing = true
			}
			gained := gains[s.Ref]
			// A value both sides show holds no secret, so the plan says it, as only the
			// control plane knows which those are (ADR 0081).
			if it := itemOf(its, s.Ref); it != nil {
				resource.ShowChanges(s.Changes, e.kinds.Shown(s.Ref.Kind, it.current), e.kinds.Shown(s.Ref.Kind, it.spec))
			}
			// The panel's domain moving behind a proxy is the agent's to know,
			// as only it sees what holds the ports. A person approves it: a
			// token can't cut off what it can't approve (ADR 0016).
			if i := s.Ingress; i != nil && i.Change == resource.IngressStarts && i.PanelDomain != "" {
				a := resource.Access{Kind: resource.AccessPanelDomain, Path: i.PanelDomain, Detail: i.Proxy}
				gained = append(gained, a)
				access[ids[s.Ref]] = append(access[ids[s.Ref]], resource.NewAccess(access[ids[s.Ref]], []resource.Access{a})...)
			}
			// A route left automatic is proven by DNS where HTTP can't reach its
			// server; a route proven by DNS on a server that has never had its
			// certificate's key has an admin confirm it, with a passkey (ADR 0088).
			if it := itemOf(its, s.Ref); it != nil && s.Action != resource.ActionDelete {
				if rt, ok := it.spec.(*resourcev1.Route); ok && rt.GetTls() == "" {
					if keys == nil {
						keys = e.keysWith(ctx, items)
					}
					proof := rt.GetProof()
					switch {
					case proof == "" && rt.GetFleet() != nil:
						// Every server serves it, so none can prove it alone: the control
						// plane does, by DNS (ADR 0120).
						proof, s.Proof = "dns", "dns"
					case proof == "":
						var note *Note
						proof, note = e.autoProof(ctx, keys, rt, s.Ref, s.Domain)
						s.Proof = proof
						if note != nil {
							keyNotes = append(keyNotes, *note)
						}
					}
					if proof == "dns" {
						a, note, err := e.keyFor(ctx, keys, rt, s.Ref, server)
						if err != nil {
							return nil, err
						}
						// A later addition awaits its own reviewed delivery. An automatic
						// return can never grant itself a key.
						if old, _ := it.current.(*resourcev1.Route); rt.GetFleet().GetOwnerDns() && old.GetFleet().GetOwnerDns() {
							a = nil
						}
						if a != nil {
							gained = append(gained, *a)
							access[ids[s.Ref]] = append(access[ids[s.Ref]], resource.NewAccess(access[ids[s.Ref]], []resource.Access{*a})...)
						}
						if note != nil {
							keyNotes = append(keyNotes, *note)
						}
					}
				}
			}
			// How the data moves, and from where; what a copy copies stays out, as a
			// backup's cost does: a file that grew is no reason to review it again.
			if m := s.VolumeMove; m != nil {
				fmt.Fprintf(fp, "volume move %s|%s|%s\n", server, m.From, m.How)
			}
			if s.Proof != "" {
				fmt.Fprintf(fp, "proof %s|%s|%s\n", server, ref(s.Ref), s.Proof)
			}
			if s.Stays != nil && len(s.Stays.ExceptedProxyPorts) > 0 {
				fmt.Fprintf(fp, "firewall proxy ports %s|%v\n", ref(s.Ref), s.Stays.ExceptedProxyPorts)
			}
			if move := s.SSHPortMove; move != nil {
				fmt.Fprintf(fp, "ssh port move %s|%d|%d|%q|%t\n", server, move.GetFromPort(), move.GetToPort(), move.GetFirewallRules(), move.GetFail2Ban())
			}
			if s.UpdateScheduleEvidence != "" {
				fmt.Fprintf(fp, "  automatic update schedule %s\n", s.UpdateScheduleEvidence)
			}
			s.HostAccess = gained
			if s.Action == resource.ActionCreate || s.Action == resource.ActionReplace {
				if s.PortPaths = portPaths[s.Ref][server]; len(s.PortPaths) > 0 {
					fmt.Fprintf(fp, "  port paths %v\n", s.PortPaths)
				}
			}
			sp.Steps = append(sp.Steps, *s)
			sp.Downtime += s.Downtime
			sp.UntilHealthy += max(s.Downtime, s.UntilHealthy)
			actions[ids[s.Ref]] = append(actions[ids[s.Ref]], s.Action)
			downtime := s.Downtime
			if s.BackupFirst != nil || s.VolumeMove != nil && s.VolumeMove.How == resource.MoveCopy {
				// A backup's cost, or a copy's, can change as its volume grows (ADR 0033).
				downtime = 0
			}
			fmt.Fprintf(fp, "step %t|%s|%s|%s|%d|%d|%d|%t|%v|%d|%v|%t|%t|%t\n", s.Pull, server, ref(s.Ref), s.Action, s.Effect, downtime, len(s.Changes), s.Destroys, s.Warnings,
				s.UntilHealthy, s.Kept, s.Restores, s.HealthUnknown, s.HidesLogs)
			if s.Adopts != "" || s.Releases {
				fmt.Fprintf(fp, "  adopts %s|%t\n", s.Adopts, s.Releases)
			}
			for _, c := range s.Changes {
				fmt.Fprintf(fp, "  %s|%d|%s|%s|%t\n", c.Path, c.Op, c.From, c.To, c.Sensitive)
			}
			if r := s.Restore; r != nil {
				// The selected backup is fixed. A preview can fall back to empty
				// on a newer plan if its agent or available space changed.
				if r.IntoNew && with.previewProvenance != nil {
					fmt.Fprintf(fp, "  preview seed %s\n", r.Backup)
				} else {
					fmt.Fprintf(fp, "  restore %s|%s|%s|%s|%d|%d|%v|%s|%s\n", r.Backup, r.Undoes, r.Method, r.Database, r.Taken.UnixNano(), r.Size, r.Stops, r.WrittenBy, r.RunsOn)
				}
				name, err := e.stoppedRestoreDatabase(ctx, server, s)
				if err != nil {
					return nil, err
				}
				if name != "" {
					if a, ok := agent.(interface{ DockerWorkloadControls() bool }); ok && !a.DockerWorkloadControls() {
						return nil, &AgentError{Server: sp.Name, Doing: "plan", Err: fmt.Errorf("%w: update the agent to restore a database saved as stopped", resource.ErrAgentTooOld)}
					}
					s.NeedsRunControl = true
					fmt.Fprintf(fp, "  restore-stopped %s\n", name)
					plan.Notes = append(plan.Notes, Note{
						Reason: "restore_stopped_database", Ref: s.Ref, Names: []string{name},
						Message: name + " runs only while the dump loads, then stops again.",
					})
				}
			}
			// What it will cost stays out: a file that grew is no reason to review this again.
			if b := s.BackupFirst; b != nil {
				fmt.Fprintf(fp, "  backup %s|%s|%s|%v|%s|%v\n", b.ID, b.Method, b.Database, b.Stops, b.One, b.Also)
			}
			// What DNS says, s.Domain, stays out, as people often set it after.
			if i := s.Ingress; i != nil {
				fmt.Fprintf(fp, "  ingress %d|%s|%v|%s\n", i.Change, i.Proxy, i.Ports, i.PanelDomain)
			}
			if r := s.Rollout; r != nil {
				fmt.Fprintf(fp, "  rollout %t|%v|%v|%v|%v|%t|%d|%d|%d|%v|%v|%v|%v|%v|%d|%v|%t\n", r.Rolling, r.Ports, r.Volumes, r.Paths, r.ImageData, r.Chosen,
					r.Drain, r.StopGrace, r.HealthyWithin, r.Others, r.CantTell, r.EditedRoutes, r.EarlyNetworks, r.Dropped, r.Soak, r.EarlyNames, r.HostNetwork)
			}
		}
		// A route whose only edit is setting proof to "dns" (control-plane-only)
		// still needs its certificate key checked and confirmed on its servers.
		steppedOnServer := map[resource.Ref]bool{}
		for i := range sp.Steps {
			steppedOnServer[sp.Steps[i].Ref] = true
		}
		for _, it := range its {
			if steppedOnServer[it.ref] || it.spec == nil {
				continue
			}
			rt, ok := it.spec.(*resourcev1.Route)
			if !ok || rt.GetTls() != "" || rt.GetProof() != "dns" {
				continue
			}
			if cur, ok := it.current.(*resourcev1.Route); ok && cur.GetProof() == "dns" {
				continue
			}
			if keys == nil {
				keys = e.keysWith(ctx, items)
			}
			a, note, err := e.keyFor(ctx, keys, rt, it.ref, server)
			if err != nil {
				return nil, err
			}
			if a != nil {
				access[it.id] = append(access[it.id], resource.NewAccess(access[it.id], []resource.Access{*a})...)
				if plan.ExtraKeyPairs == nil {
					plan.ExtraKeyPairs = map[string][]string{}
				}
				if !slices.Contains(plan.ExtraKeyPairs[server], a.Address) {
					plan.ExtraKeyPairs[server] = append(plan.ExtraKeyPairs[server], a.Address)
				}
				fmt.Fprintf(fp, "proof %s|%s|dns\n", server, ref(it.ref))
			}
			if note != nil {
				keyNotes = append(keyNotes, *note)
			}
		}
		for _, it := range its {
			if it.ref.Kind != pgreplica.Kind || sp.Offline && (it.removal == nil || it.replicaRemoval() == nil) {
				continue
			}
			if step, ok := replicaStep(it, server); ok {
				sp.Steps = append(sp.Steps, step)
				actions[it.id] = append(actions[it.id], step.Action)
				fmt.Fprintf(fp, "replica %s|%s|%d|%t\n", server, ref(step.Ref), step.Action, step.Destroys)
			}
		}
		// A route's steps at Cloudflare come first on its server, and the ones that take
		// something away last, after the route is gone from it (ADR 0104, section 7).
		var pre, post []resource.Step
		withSteps := its
		if server == control {
			withSteps = slices.Concat(its, controlOnly)
		}
		for _, it := range withSteps {
			steps := provided[it.ref]
			// A fleet route runs on several servers, and its steps at Cloudflare are
			// taken once: on the last of them, so the others serve the route by the
			// time its records are written (ADR 0120).
			if one := publishingServer(it); one != "" && one != server {
				continue
			}
			for j := range steps {
				st := &steps[j]
				p := st.Provider
				fmt.Fprintf(fp, "provider %s|%s|%d|%s|%s|%s|%s|%s|%s\n", server, ref(st.Ref), p.Action, p.Provider, p.Target, p.Name, p.Was, p.To, p.Routing)
				if p.CertificateUnverified {
					fmt.Fprintln(fp, "  unverified certificate renewal", p.DelegationConfirmedAt)
				}
				for k := range st.HostAccess {
					a := &st.HostAccess[k]
					fmt.Fprintf(fp, "  access %d|%s|%s|%s\n", a.Kind, a.Path, a.Detail, a.Address)
					if a.Kind == resource.AccessDNSUnproxy && !seenUnproxy[it.ref] {
						seenUnproxy[it.ref] = true
						toLabel := cmp.Or(dnsprovider.DisplayName(a.Type), a.Address)
						if a.Type == dnsprovider.Cloudflare && a.Address != "" {
							toLabel = fmt.Sprintf("%s (%s)", dnsprovider.DisplayName(a.Type), a.Address)
						}
						rt, _ := it.spec.(*resourcev1.Route)
						if rt.GetFleet() != nil {
							plan.Notes = append(plan.Notes, Note{
								Reason:  "dns_move_unproxy",
								Ref:     it.ref,
								Names:   []string{a.Path, toLabel, "fleet"},
								Message: fmt.Sprintf("%s leaves Cloudflare's proxy for DNS-only records at %s. Anyone can look up the servers' addresses at %s from now on, and the proxy no longer protects them. Undo cancels the move while public DNS still points at Cloudflare, but the addresses stay known. This also covers address changes on those servers while the move runs", a.Path, toLabel, toLabel),
							})
						} else {
							plan.Notes = append(plan.Notes, Note{
								Reason:  "dns_move_unproxy",
								Ref:     it.ref,
								Names:   []string{a.Path, toLabel},
								Message: fmt.Sprintf("%s leaves Cloudflare's proxy for DNS-only records at %s. Anyone can look up the server's address at %s from now on, and the proxy no longer protects it. Undo cancels the move while public DNS still points at Cloudflare, but the address stays known", a.Path, toLabel, toLabel),
							})
						}
					}
				}
				access[it.id] = append(access[it.id], resource.NewAccess(access[it.id], st.HostAccess)...)
				if st.Action == resource.ActionDelete {
					post = append(post, *st)
				} else {
					pre = append(pre, *st)
				}
			}
		}
		if len(pre)+len(post) > 0 {
			sp.Steps = append(append(pre, sp.Steps...), post...)
		}
		if sp.UntilHealthy == sp.Downtime {
			sp.UntilHealthy = 0
		}
		if len(sp.Steps) > 0 {
			plan.Servers = append(plan.Servers, sp)
		}
	}
	for _, s := range removed {
		plan.Servers = append(plan.Servers, ServerPlan{Server: s, Name: names[s], Removed: true})
		fmt.Fprintf(fp, "removed %s\n", s)
	}
	// A name that moves between a variable and a secret, either way, as a
	// switch does, its undo, or a rollback of it: the value may have been a
	// secret all along, so the plan shows it on neither side.
	masked := e.switchSides(items)
	storage, err := e.linkStorages(ctx, items)
	if err != nil {
		return nil, err
	}
	shared, err := e.sharingNotes(ctx, items)
	if err != nil {
		return nil, err
	}
	keyNotes = append(keyNotes, shared...)
	exports, err := e.drainNotes(ctx, items)
	if err != nil {
		return nil, err
	}
	keyNotes = append(keyNotes, exports...)
	e.planPreviewZoneKeys(ctx, &keys, items, plan, access, fp)
	for i := range items {
		rp := items[i].resourcePlan(actions[items[i].id])
		rp.MeshPathsOnly = meshPathsOnly(items[i].current, items[i].spec) && !meshReviewedSwitch(items[i].current, items[i].spec)
		rp.FleetIngress = fleetIngressOf(items[i].ref, items[i].current, items[i].spec)
		w := storage[items[i].id]
		rp.Storage, rp.StorageBefore, rp.Reads, rp.ReadsBefore = w.storage[1], w.storage[0], w.reads[1], w.reads[0]
		rp.Sets, rp.SetsBefore = w.sets[1], w.sets[0]
		rp.Needs, rp.NeedsBefore = w.needs[1], w.needs[0]
		rp.HostAccess, rp.Keeps, rp.Install, rp.Reboot, rp.Unit, rp.Panel = access[items[i].id], keeps[items[i].id], installs[items[i].id], reboots[items[i].id], units[items[i].id], panels[items[i].id]
		if root := rootDevicesOf[items[i].id]; len(root) > 0 {
			rp.RootDevices = slices.Compact(slices.Sorted(slices.Values(root)))
		}
		if k := items[i].sshKeys; k != nil {
			rp.SSHKeys, rp.SealedSSHKeys = k.Plan, k.Sealed
			if err := json.NewEncoder(fp).Encode(k); err != nil {
				return nil, err
			}
		}
		rp.DockerUpgrade = items[i].dockerUpgrade
		rp.AgentUpgrade = upgrades[items[i].id]
		if items[i].ref.Kind == "docker.daemon" {
			for _, server := range plan.Servers {
				for j := range server.Steps {
					step := &server.Steps[j]
					if step.Ref == rp.Ref && step.DockerDaemon != nil {
						rp.DockerDaemon = &dockwellv1.DockerDaemonPlan{Impact: step.DockerDaemon.GetImpact(), FileChanges: step.DockerDaemon.GetFileChanges()}
					}
				}
			}
			if rp.DockerDaemon != nil {
				rp.HostAccess = append(rp.HostAccess, resource.Access{Kind: resource.AccessDockerDaemon, Path: items[i].ref.Scope, SameAsRoot: true})
			}
		}
		rp.Forget = items[i].forget
		rp.KeepUnplaced = items[i].keepUnplaced
		if next, ok := items[i].spec.(*resourcev1.PostgresReplica); ok && next.GetPromoted() {
			was, _ := items[i].current.(*resourcev1.PostgresReplica)
			rp.PromotesPostgres = !was.GetPromoted()
			rp.StalePostgresPromotion = rp.PromotesPostgres && next.GetStaleConfirm()
		}
		if next, ok := items[i].spec.(*resourcev1.Service); ok {
			was, _ := items[i].current.(*resourcev1.Service)
			if armsDatabaseFailover(was.GetDatabaseFailover(), next.GetDatabaseFailover()) {
				rp.ArmsDatabaseFailover = true
			}
		}
		if rp.Ref.Kind == "updates.schedule" {
			rp.Changes = nil
			for _, server := range plan.Servers {
				for j := range server.Steps {
					step := &server.Steps[j]
					if step.Ref == rp.Ref && step.UpdateSchedule != nil {
						rp.UpdateSchedule, rp.Changes = step.UpdateSchedule, step.Changes
					}
				}
			}
			plan.Notes = append(plan.Notes, scheduleNotes(rp)...)
		}
		if rp.Action != resource.ActionNone {
			rp.NoUndo = e.kinds.ActsElsewhere(items[i].ref.Kind, items[i].current, items[i].spec)
		}
		if rp.DockerUpgrade != nil {
			rp.NoUndo = "Docker cannot safely downgrade an upgraded data store. Check the engine before changing versions again."
		}
		if reviewsDaemonFile(items[i].spec) {
			rp.Changes = nil
			rp.NoUndo = "Activating the local file does not change Dockwell's desired settings."
		}
		if items[i].toolbox != nil {
			for _, server := range plan.Servers {
				for i := range server.Steps {
					step := &server.Steps[i]
					if step.Ref == rp.Ref && step.Toolbox != nil {
						rp.Toolbox = step.Toolbox
					}
				}
			}
			if rp.Toolbox == nil {
				return nil, fault.New(ErrInvalid, "the host toolbox needs a connected agent that supports it")
			}
			rp.NoUndo = "This host operation makes no revision. Review a new plan to change the settings again."
			if rp.Toolbox.Proto().GetOperation().GetCleanup() != nil {
				rp.NoUndo = "Host cleanup permanently removes the files listed in the plan."
			}
		}
		rp.DockerStorageGuard = items[i].dockerStorageGuard
		if rp.DockerMaintenance = items[i].dockerMaintenance; rp.DockerMaintenance != nil {
			rp.NoUndo = "Docker cleanup removes the selected artifacts permanently."
			if rp.DockerMaintenance.GetLifecycle() != nil {
				rp.NoUndo = "External container actions do not make a revision."
			}
			if rp.DockerMaintenance.GetNetworkMove() != nil {
				rp.NoUndo = "Moving a network out of the fleet range makes no revision."
			}
			if rp.DockerMaintenance.GetImageAction() != nil {
				rp.NoUndo = "This image action does not make a revision."
			}
			if push := rp.DockerMaintenance.GetImageAction().GetPush(); push != nil {
				rp.HostAccess = append(rp.HostAccess, resource.Access{Kind: resource.AccessDockerImagePush, Path: push.GetDestination()})
			}
			if rp.DockerMaintenance.GetResumeCleanupToken() != "" {
				rp.NoUndo = "Re-enabling Docker cleanup clears a safety pause."
			}
		}
		if masked[items[i].ref] {
			for j := range rp.Changes {
				rp.Changes[j].Sensitive, rp.Changes[j].From, rp.Changes[j].To = true, "", ""
			}
		}
		plan.Resources = append(plan.Resources, rp)
	}
	// The waves, as the order applied is the order reviewed (ADR 0094). A server
	// that takes no step is in none, and the plan says so, once some server does.
	var idle []string
	plan.Waves, idle = with.wavesOf(plan, e.ControlServer())
	if with.resumed != nil {
		plan.WaveRules, plan.WaveConstraints = with.resumed.WaveRules, with.resumed.WaveConstraints
	} else if (with.reviewed == nil || with.reviewed.WaveRules != 0) && len(plan.disruptiveServers()) > 0 {
		if err := e.freezeDocker(ctx, plan, with); err != nil {
			return nil, err
		}
		if err := json.NewEncoder(fp).Encode([]any{plan.WaveRules, plan.disruptiveServers(), plan.WaveConstraints, plan.Waves}); err != nil {
			return nil, err
		}
		for i := range plan.Resources {
			if plan.Resources[i].DockerUpgrade == nil {
				continue
			}
			if err := json.NewEncoder(fp).Encode(plan.Resources[i].DockerUpgrade); err != nil {
				return nil, err
			}
		}
	}
	fmt.Fprint(fp, plan.Waves.fingerprint())
	if len(idle) > 0 && len(plan.Servers) > 0 {
		said := make([]string, 0, len(idle))
		for _, s := range idle {
			said = append(said, cmp.Or(names[s], s))
		}
		message := human.List(said) + " need nothing, so they take no step"
		if len(said) == 1 {
			message = said[0] + " needs nothing, so it takes no step"
		}
		plan.Notes = append(plan.Notes, Note{Reason: "servers_unchanged", Names: said, Named: true, Message: message})
	}
	if with.resumed != nil {
		plan.FleetBuilds = with.resumed.FleetBuilds
	} else if plan.FleetBuilds, err = e.fleetBuildPlans(ctx, items, changeID, with.reverts != "" || with.rollsBackTo > 0); err != nil {
		return nil, err
	}
	for i := range plan.FleetBuilds {
		b := plan.FleetBuilds[i]
		fmt.Fprintf(fp, "fleet build %s\n", buildFingerprint(b))
		plan.Notes = append(plan.Notes, fleetBuildNotes(b)...)
	}
	if with.previewStripSharedValues && with.previewProvenance != nil && !rollback {
		var creds []previewRevokeCredential
		if with.resumed != nil {
			creds = with.resumed.PreviewStripCredentials
		} else {
			var err error
			creds, err = e.previewStripCredentials(ctx, with.previewProvenance, items)
			if err != nil {
				return nil, err
			}
		}
		plan.PreviewStripCredentials = creds
		for _, rc := range creds {
			fmt.Fprintf(fp, "preview revoke %s|%s|%s\n", rc.ResourceID, rc.ConnectionName, rc.CredentialRef)
		}
	}
	if td := with.previewTeardown; td != nil && !rollback {
		if with.resumed != nil && with.resumed.PreviewTeardownInfo != nil {
			// Preserve provenance credential revocations across resume (L3).
			info := *with.resumed.PreviewTeardownInfo
			plan.PreviewTeardown = with.resumed.PreviewTeardown
			plan.PreviewTeardownInfo = &info
		} else {
			var prov map[string]store.PreviewResource
			var allProv map[string]store.PreviewResource
			var verifyErr error
			if err := e.db.View(ctx, func(tx *store.Tx) error {
				if rows, lerr := tx.ListPreviewResources(ctx, td.EnvironmentID, td.Generation); lerr == nil {
					allProv = previewProvenanceByID(rows)
				}
				prov, verifyErr = e.verifyPreviewTeardown(ctx, tx, td.EnvironmentID, td.Generation, items, plan)
				return nil
			}); err != nil {
				return nil, err
			}
			if verifyErr == nil {
				applyPreviewTeardownSuppression(plan, items, prov)
			} else {
				plan.PreviewTeardown = false
				info := *td
				info.BlockedReason = verifyErr.Error()
				// Always record provenance credentials to revoke even on blocked teardowns
				// so a human applying the blocked plan still revokes them (L3).
				info.RevokeCredentials = previewProvenanceRevocations(allProv)
				plan.PreviewTeardownInfo = &info
				plan.Notes = append(plan.Notes, Note{
					Reason:  "preview_teardown_blocked",
					Message: verifyErr.Error(),
				})
			}
		}
		fmt.Fprintf(fp, "preview teardown %t|%s|%d\n", plan.PreviewTeardown, td.EnvironmentID, td.Generation)
		if plan.PreviewTeardownInfo != nil {
			for _, rc := range plan.PreviewTeardownInfo.RevokeCredentials {
				fmt.Fprintf(fp, "preview revoke %s|%s|%s\n", rc.ResourceID, rc.ConnectionName, rc.CredentialRef)
			}
		}
	}
	if r := plan.CloudResolve; r != nil {
		fmt.Fprintf(fp, "cloud resolve %s|%d|%s|%s\n", r.Receipt, r.Version, strings.Join(r.Delete, ","), strings.Join(r.Shown, ","))
	}
	plan.Fingerprint = hex.EncodeToString(keyed.Sum(nil)[:16])
	plan.plain = hex.EncodeToString(plain.Sum(nil)[:16])
	plan.Notes = append(plan.Notes, keyNotes...)
	reachNotes, err := e.providerReachNotes(ctx, items)
	if err != nil {
		return nil, err
	}
	plan.Notes = append(plan.Notes, reachNotes...)
	return plan, nil
}

// unfinishedOn is the step of a resource that a run stopped partway didn't see end on
// a server, if it is still to be there.
func unfinishedOn(its []*item, ref resource.Ref, server string) *resource.Step {
	for _, it := range its {
		if it.ref == ref && it.desiredOn(server) != nil {
			return it.unfinished[server]
		}
	}
	return nil
}

// itemOf is the item of a resource among its, or nil.
func itemOf(its []*item, ref resource.Ref) *item {
	for _, it := range its {
		if it.ref == ref {
			return it
		}
	}
	return nil
}

// reach lists what a resource reaches on its server, from its spec: what
// its kind says of it, and what the resources it names reach, as a volume
// it mounts does, read-only where it uses them read-only. So mounting a
// volume that binds a server path reaches that path. named holds the specs
// of what it names, as they stand before or after the change.
func (e *Engine) reach(ref resource.Ref, spec proto.Message, named map[resource.Ref]proto.Message) []resource.Access {
	out := e.kinds.HostAccess(ref.Kind, spec)
	for _, use := range e.kinds.References(ref.Kind, spec) {
		if use.Apart {
			continue
		}
		access := e.kinds.HostAccess(use.Kind, named[resource.Ref{Kind: use.Kind, Scope: ref.Scope, Name: use.Name}])
		for i := range access {
			a := access[i]
			a.ReadOnly = a.ReadOnly || use.ReadOnly
			out = append(out, a)
		}
	}
	e.writtenAs(ref.Kind, spec, out)
	return out
}

// writtenAs says who writes to what's read-write in list: a server path, an
// external volume or a mount. A person approves one for what runs there. Any image
// can hold a program that runs as root, as Docker leaves set-uid programs working,
// so code from another repository counts as new whatever the user; another tag of the
// same repository is how CI deploys, and doesn't (#247). Root writes what anyone
// owns there, so a move to root, or to a user that only the image can say isn't
// root, counts too. What's as good as root already asks for anything new that runs
// (runsSomethingElse).
func (e *Engine) writtenAs(kind resource.Kind, spec proto.Message, list []resource.Access) {
	t, err := e.kinds.Type(kind)
	if err != nil || spec == nil {
		return
	}
	users, ok := t.(resource.UserNamer)
	images, named := t.(resource.ImageNamer)
	if !ok || !named {
		return
	}
	writer, detail, user := docker.Repository(images.ImageOf(spec)), "", ""
	// A service that builds its image, or runs from a folder, is named by its code,
	// which its image's repository doesn't say (ADR 0046, ADR 0058).
	if w, ok := t.(resource.WriterNamer); ok {
		if named := w.WriterOf(spec); named != "" {
			writer = named
		}
	}
	switch as, name := docker.UserRunsAs(users.UserOf(spec)); as {
	case docker.RunsAsOther:
	case docker.RunsAsRoot:
		detail = resource.WrittenAsRoot
	case docker.RunsAsNamed:
		detail, user = resource.WrittenAsNamed, name
	case docker.RunsAsImage:
		detail = resource.WrittenAsImage
	}
	for i := range list {
		a := &list[i]
		if !resource.Written(a.Kind) || a.ReadOnly || a.SameAsRoot || a.Kind == resource.AccessMount && a.Type == "tmpfs" {
			continue
		}
		a.Writer, a.Detail, a.User = writer, detail, user
	}
}

// Reaches is what each of a page of resources reaches on its servers as its
// spec says, through what it mounts too, as a plan reads it (reach), but for where
// a path leads, which only an agent says. So ListServices can tell an editor that
// a passkey is coming before it plans, from the same rule the plan's gate uses.
// What they mount is read by kind and scope, once each, so a page costs the same
// few queries however many it holds. specs[i] is refs[i]'s.
func (e *Engine) Reaches(ctx context.Context, tx *store.Tx, refs []resource.Ref, specs []proto.Message) ([][]resource.Access, error) {
	type group struct {
		scope string
		kind  resource.Kind
	}
	var groups []group
	for i := range refs {
		for _, use := range e.kinds.References(refs[i].Kind, specs[i]) {
			if g := (group{refs[i].Scope, use.Kind}); !use.Apart && !slices.Contains(groups, g) {
				groups = append(groups, g)
			}
		}
	}
	named := map[resource.Ref]proto.Message{}
	for _, g := range groups {
		list, err := tx.ListResources(ctx, g.scope, string(g.kind))
		if err != nil {
			return nil, err
		}
		stored := make([]store.StoredSpec, len(list))
		for k := range list {
			stored[k] = store.StoredSpec{At: store.InRevision(list[k].ID, list[k].Kind, list[k].Revision), Spec: list[k].Spec}
		}
		decoded, err := e.decodeAll(ctx, tx, stored)
		if err != nil {
			return nil, fmt.Errorf("reading the %ss of %s: %w", g.kind, g.scope, err)
		}
		for k := range list {
			named[resource.Ref{Kind: g.kind, Scope: g.scope, Name: list[k].Name}] = decoded[k]
		}
	}
	out := make([][]resource.Access, len(refs))
	for i := range refs {
		out[i] = e.reach(refs[i], specs[i], named)
	}
	return out, nil
}

// named reads what the items name (resource.Referrer), as it stands
// before the change, and as the change leaves it.
func (e *Engine) named(ctx context.Context, items []item) (before, after map[resource.Ref]proto.Message, err error) {
	before, after = map[resource.Ref]proto.Message{}, map[resource.Ref]proto.Message{}
	var wanted []resource.Ref
	for i := range items {
		it := &items[i]
		for _, spec := range []proto.Message{it.current, it.spec} {
			for _, use := range e.kinds.References(it.ref.Kind, spec) {
				if r := (resource.Ref{Kind: use.Kind, Scope: it.ref.Scope, Name: use.Name}); !slices.Contains(wanted, r) {
					wanted = append(wanted, r)
				}
			}
		}
	}
	if len(wanted) == 0 {
		return before, after, nil
	}
	err = e.db.View(ctx, func(tx *store.Tx) error {
		for _, r := range wanted {
			it, err := e.load(ctx, tx, r)
			if err != nil {
				return err
			}
			before[r], after[r] = it.current, it.current
		}
		return nil
	})
	for i := range items {
		if _, ok := after[items[i].ref]; ok {
			after[items[i].ref] = items[i].spec
		}
	}
	return before, after, err
}

// sealedKind reports a kind whose specs may hold secrets.
func (e *Engine) sealedKind(kind resource.Kind) bool {
	t, err := e.kinds.Type(kind)
	return err == nil && resource.Sealed(t)
}

// digest is what the fingerprint of the change changeID says of an item's
// spec: a hash, keyed for a kind that may hold secrets and bound to the
// change, so neither a fingerprint on record nor one compared with another
// change's can confirm a guess at one.
func (e *Engine) digest(changeID string, it *item) []byte {
	if it.sealed && e.sealer != nil {
		return e.sealer.Digest(changeID, it.encoded)
	}
	sum := sha256.Sum256(it.encoded)
	return sum[:]
}

// planOn asks a server's agent what the items would take there.
func (e *Engine) planOn(ctx context.Context, agent resource.Agent, server, name string, its []*item, reverts string) ([]resource.Step, error) {
	// Docker has its own planning RPC. A drain can also have ordinary
	// resource steps on this host, which still need the agent's plan.
	for i, it := range its {
		if k := it.sshKeys; k != nil {
			if len(its) != 1 {
				return nil, errors.New("review SSH keys separately")
			}
			return []resource.Step{{Ref: it.ref, Decision: resource.Decision{Action: resource.ActionUpdate, SSHKeys: k.Plan}}}, nil
		}
		if u := it.dockerUpgrade; u != nil {
			var steps []resource.Step
			if len(its) > 1 {
				var err error
				steps, err = e.planOn(ctx, agent, server, name, slices.Delete(slices.Clone(its), i, i+1), reverts)
				if err != nil {
					return nil, err
				}
			}
			return append(steps, resource.Step{Ref: it.ref, Decision: resource.Decision{Action: resource.ActionUpdate, DockerUpgrade: u}}), nil
		}
	}
	if len(its) == 1 {
		if approved := its[0].unfinished[server]; approved != nil && (approved.DockerDaemon != nil || approved.Toolbox != nil) {
			// The daemon can be down during recovery. Resume the frozen step;
			// its worker checks the transaction without repeating the write.
			return []resource.Step{*approved}, nil
		}
	}
	desired := make([]resource.Desired, len(its))
	exact := make(map[resource.Ref]string)
	guards := make(map[resource.Ref]*resource.DockerStorageGuard)
	retrying := make(map[resource.Ref]bool)
	for i, it := range its {
		if guard := it.dockerStorageGuard; guard != nil {
			guards[it.ref] = guard
			retrying[it.ref] = it.unfinished[server] != nil
		}
		undoes := ""
		if it.reverses || it.rollback {
			undoes = reverts
		}
		desired[i] = resource.Desired{Ref: it.ref, Toolbox: it.toolbox, DockerMaintenance: it.dockerMaintenance, Spec: it.desiredOn(server), Pull: it.pull, Run: it.runsOn(server), Restart: it.restart, Rollback: it.rollback, Undoes: undoes, Adopt: it.adopt, Restore: it.restoreOn(server), Backup: it.backupOn(server), Move: it.moveOn(server), Install: it.install, Reboot: it.rebootAsked(), Unit: it.unit, Panel: it.panel, Upgrade: it.upgrade, MoveVolumeFrom: it.moveFromOn(server), StorageIdentity: it.storageIdentity}
		desired[i].NeedsRunControl = resource.RunIntent(it.currentOn(server)) != 0
		desired[i].NeedsPauseControl = resource.RunIntent(it.currentOn(server)) == resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED
		desired[i].DockerStorageGuard = guards[it.ref]
		desired[i].RetryDockerAttachment = retrying[it.ref] && guards[it.ref].GetAttachment() != nil
		if target := it.restartTarget; target != nil && target.Container != "" {
			desired[i].ExactRestart = target.Container
			exact[it.ref] = target.Container
		}
	}
	// An agent from before would make the volume empty, and the data would stay
	// behind in one the change deletes (ADR 0084, #572).
	if slices.ContainsFunc(desired, func(d resource.Desired) bool { return d.MoveVolumeFrom != "" }) && !movesVolumes(agent) {
		return nil, &AgentError{Server: name, Doing: "plan", Err: fault.New(ErrInvalid,
			"its agent is too old to move a volume's data into another, and would make the new one empty. Update the agent to the control plane's version, then plan this again")}
	}
	ctx, done := e.calling(ctx)
	defer done()
	for _, it := range its {
		if it.unfinished[server] == nil {
			if err := checkDockerLoggingTarget(ctx, agent, it.dockerLoggingTarget, server); err != nil {
				return nil, &AgentError{Server: name, Doing: "plan", Err: err}
			}
		}
	}
	steps, err := agent.Plan(ctx, desired)
	if err != nil {
		return nil, &AgentError{Server: name, Doing: "plan", Err: err}
	}
	if len(steps) != len(desired) {
		return nil, fmt.Errorf("can't plan on %s: its agent judged %d steps for %d resources", name, len(steps), len(desired))
	}
	for i := range steps {
		step := &steps[i]
		step.DockerStorageGuard = guards[step.Ref]
		if step.DockerStorageGuard.GetCreate() != nil && step.Action != resource.ActionCreate {
			if !retrying[step.Ref] ||
				step.Action != resource.ActionNone && (step.Ref.Kind != network.Kind || step.Action != resource.ActionUpdate) {
				return nil, fault.New(ErrStale, "%s already exists on %s. Review the create again", step.Ref.Name, name)
			}
			step.Action = resource.ActionCreate
		}
		steps[i].ExactRestart = exact[steps[i].Ref]
		if steps[i].ExactRestart != "" {
			steps[i].Restart = resourceRestart(its, steps[i].Ref)
		}
	}
	return steps, nil
}

// runsSomethingElse says an item changes what runs in a resource that's there on
// server: anything in its spec but a limit, which runs nothing, other than another
// tag or digest of the same image repository, which is how CI deploys. That one is the
// same code by the same hand, and everything else can be any code at all, with
// whatever the resource reaches: a command, an entrypoint, a health check, a user or
// an environment. A restore counts too, spec or no spec: it writes over all that's
// there, so a backup of /etc brings back whoever could get in when it was taken.
func (e *Engine) runsSomethingElse(it *item, server string) bool {
	if it.restoreOn(server) != nil {
		return true
	}
	current, desired := it.currentOn(server), it.desiredOn(server)
	if current == nil || desired == nil {
		return false
	}
	n, ok := e.imageNamer(it.ref.Kind)
	if !ok {
		// A kind that runs code with no image, as a scheduled task's shell command.
		w, ok := e.whatRunner(it.ref.Kind)
		return ok && !proto.Equal(w.WhatRuns(current), w.WhatRuns(desired))
	}
	before, after := n.WhatRuns(current), n.WhatRuns(desired)
	if now := n.ImageOf(desired); docker.Repository(n.ImageOf(current)) == docker.Repository(now) {
		n.SetImage(before, now)
	}
	return !proto.Equal(before, after)
}

// keptWhileRunningElse is what of the access an item reaches on a server, by
// where its paths lead, ADR 0048 makes an admin's and the change has it keep
// while it runs something else (ResourcePlan.Keeps). Under what's as good as
// root, that's any change to what runs, another tag of the same repository
// included, as whoever can push to it would get root. Under other such access,
// it's another repository, command or entrypoint: a new tag of the same
// repository is the ordinary deploy, of what an admin trusted with that access.
// Pulling a mutable tag can run a newer image without changing the spec.
func (e *Engine) keptWhileRunningElse(it *item, server string, reaches []resource.Access, leads map[string]string) []resource.Access {
	current, desired := it.currentOn(server), it.desiredOn(server)
	n, ok := e.imageNamer(it.ref.Kind)
	if !ok || current == nil || desired == nil {
		return nil // what's new there gains what it reaches, and what goes runs nothing
	}
	var root, other []resource.Access
	for i := range reaches {
		switch led := reaches[i].Leading(leads[reaches[i].Path]); {
		case led.AsGoodAsRoot():
			root = append(root, led)
		case installWide(led) != "":
			other = append(other, led)
		}
	}
	switch {
	case len(root) > 0 && (it.pull || it.restoreOn(server) != nil || !proto.Equal(n.WhatRuns(current), n.WhatRuns(desired))):
		return append(root, other...)
	case len(other) > 0 && startsSomethingElse(n.ImageOf(current), n.ImageOf(desired), current, desired):
		return other
	}
	return nil
}

// startsSomethingElse reports a spec that starts another program than before:
// another repository, an image built from another one (buildsSomethingElse),
// command (including an exec health check) or entrypoint.
// A kind whose spec isn't a container's counts any change to what it runs.
func startsSomethingElse(imageBefore, imageAfter string, before, after proto.Message) bool {
	if docker.Repository(imageBefore) != docker.Repository(imageAfter) || buildsSomethingElse(before, after) {
		return true
	}
	was, now := runs(before), runs(after)
	if was == nil || now == nil {
		return !proto.Equal(before, after)
	}
	return !slices.Equal(was.GetCommand(), now.GetCommand()) || !slices.Equal(was.GetEntrypoint(), now.GetEntrypoint()) ||
		was.GetNoEntrypoint() != now.GetNoEntrypoint() ||
		!slices.Equal(was.GetHealthcheck().GetTest(), now.GetHealthcheck().GetTest())
}

// buildsSomethingElse reports a service whose image is built from another
// program than before (ADR 0046): another Git repository, or another build or
// start command, as a built image keeps its service's own name whatever it is
// built from. Another commit, branch or Dockerfile of the same repository is
// the ordinary deploy, as another tag is.
func buildsSomethingElse(before, after proto.Message) bool {
	was, ok := before.(*resourcev1.Service)
	now, also := after.(*resourcev1.Service)
	if !ok || !also {
		return false
	}
	b, a := was.GetBuild(), now.GetBuild()
	if b == nil || a == nil {
		return (b == nil) != (a == nil)
	}
	return b.GetGit().GetUrl() != a.GetGit().GetUrl() || b.GetBuildCommand() != a.GetBuildCommand() || b.GetStartCommand() != a.GetStartCommand()
}

// runs is the container a spec runs: a container's own, or a service's app.
func runs(spec proto.Message) *resourcev1.Container {
	switch s := spec.(type) {
	case *resourcev1.Container:
		return s
	case *resourcev1.Service:
		return s.GetApp()
	}
	return nil
}

// movedOff is what of list is a server path that doesn't lead where it did.
func movedOff(list []resource.Access, moved map[string]bool) []resource.Access {
	var out []resource.Access
	for i := range list {
		if moved[list[i].Path] {
			out = append(out, list[i])
		}
	}
	return out
}

// keptRootNotes are a plan's notes, saying why what keeps its access still asks.
func (e *Engine) keptRootNotes(plan *Plan, items []item, notes []Note) []Note {
	out := slices.Clone(notes)
	for i := range items {
		it := &items[i]
		for j := range plan.Resources {
			r := &plan.Resources[j]
			if r.Ref != it.ref || !slices.ContainsFunc(r.HostAccess, resource.Access.AsGoodAsRoot) {
				continue
			}
			if slices.ContainsFunc(it.servers, func(s string) bool { return e.runsSomethingElse(it, s) }) {
				then := "whatever else runs in it has that reach too"
				if it.restore != nil {
					then = "what a backup brings back has that reach too"
				}
				message := it.ref.Name + " reaches what's as good as root on its server, so " + then
				if slices.ContainsFunc(r.HostAccess, func(a resource.Access) bool { return a.Kind == resource.AccessBackupOf }) {
					message = "This backup was taken when " + it.ref.Name + " reached what's as good as root on its server, so whatever mounts it can read what comes back"
				}
				out = append(out, Note{Reason: "new_code_as_root", Ref: it.ref, Message: message + ". Applying this takes a person and their passkey"})
			}
		}
	}
	return out
}

// resourcePlan says what the change does to the item as a whole, from its
// steps on every server:
//   - a replace on any server makes it a replace;
//   - deleting it, which takes it off every server it runs on, a delete;
//   - a new resource that every step creates, a create;
//   - anything else that changes it, its spec or where it runs, an update.
//
// A kind that runs on no server has no steps, and takes what its revision
// does. The plan's counts, which PlanDiff shows, follow from these.
func (it item) resourcePlan(steps []resource.Action) ResourcePlan {
	diff := resource.Diff
	if it.rotates {
		diff = resource.DiffRotating
	}
	rp := ResourcePlan{
		SignInRepairServer: it.signInRepairServer,
		ID:                 it.id, Ref: it.ref, Base: it.base, Changes: diff(it.current, it.spec),
		DockerLoggingTarget: it.dockerLoggingTarget,
		Servers:             slices.Clone(it.servers), Previous: slices.Clone(it.placed), Restart: it.restart != "", RestartTarget: it.restartTarget, Restore: it.restore, Backups: it.backups, Move: it.move,
		BackupOne: it.backupOne, BackupAlso: it.backupAlso, AlsoFor: it.alsoFor,
	}
	if it.moveFrom != (resource.Ref{}) {
		from := it.moveFrom
		rp.MovesFrom = &from
	}
	rp.DeleteShared = it.deleteShared
	if it.forLink != (resource.Ref{}) {
		link := it.forLink
		rp.For = &link
	}
	switch {
	case slices.Contains(steps, resource.ActionReplace):
		rp.Action = resource.ActionReplace
	case it.spec == nil:
		rp.Action = resource.ActionDelete
	case it.current == nil && !slices.ContainsFunc(steps, func(a resource.Action) bool { return a != resource.ActionCreate }):
		rp.Action = resource.ActionCreate
	case len(steps) > 0 || it.changes():
		// Making it on a new server, or taking it off one, changes where
		// it runs: an update of the resource as a whole.
		rp.Action = resource.ActionUpdate
	}
	return rp
}

// serverNames reads the names of servers, removed ones included.
func (e *Engine) serverNames(ctx context.Context, servers []string) (map[string]string, error) {
	if len(servers) == 0 {
		return map[string]string{}, nil
	}
	var names map[string]string
	err := e.db.View(ctx, func(tx *store.Tx) (err error) {
		names, err = serverNamesIn(ctx, tx, servers)
		return err
	})
	return names, err
}

func serverNamesIn(ctx context.Context, tx *store.Tx, servers []string) (map[string]string, error) {
	names := make(map[string]string, len(servers))
	for _, id := range servers {
		s, err := tx.GetServer(ctx, id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			names[id] = id
		case err != nil:
			return names, err
		default:
			names[id] = s.Name
		}
	}
	return names, nil
}

// insideGoesAfter moves the deletion of what lives inside another resource, as a
// database user lives in its database server, after that resource's own deletion,
// when the steps delete both: the server is gone by then, so deleting the user
// takes nothing with it, and its database stays in the server's volume, kept as
// that volume is. Deleted the other way round, the user's step would drop its
// database first, and the data would go before anything kept it (ADR 0074).
func (e *Engine) insideGoesAfter(steps []resource.Step, its []*item) []resource.Step {
	current := make(map[resource.Ref]proto.Message, len(its))
	for i := range its {
		current[its[i].ref] = its[i].current
	}
	at := func(ref resource.Ref) int {
		return slices.IndexFunc(steps, func(s resource.Step) bool { return s.Ref == ref && s.Action == resource.ActionDelete })
	}
	for i := 0; i < len(steps); i++ {
		s := steps[i]
		if s.Action != resource.ActionDelete {
			continue
		}
		for _, use := range e.kinds.References(s.Ref.Kind, current[s.Ref]) {
			if !use.Inside {
				continue
			}
			t := at(resource.Ref{Kind: use.Kind, Scope: s.Ref.Scope, Name: use.Name})
			if t < 0 {
				continue
			}
			s.Destroys = false
			steps[i] = s
			if t > i {
				steps = slices.Insert(slices.Delete(steps, i, i+1), t, s)
				i--
			}
			break
		}
	}
	return steps
}

// order runs creates, updates and replaces in proposal order, then deletes
// in reverse, so what is built comes first and is taken down last. Starting a
// panel's proxy again comes after all of them: the routes it takes back ports 80
// and 443 from go first (ADR 0089).
func order(steps []resource.Step) []resource.Step {
	var out, deletes, last []resource.Step
	for i := range steps {
		switch {
		case steps[i].Panel != nil && steps[i].Panel.Start:
			last = append(last, steps[i])
		case steps[i].Action == resource.ActionDelete:
			deletes = append(deletes, steps[i])
		default:
			out = append(out, steps[i])
		}
	}
	slices.Reverse(deletes)
	return append(append(out, deletes...), last...)
}

// AgentError is a server's agent failing a call, or refusing one, as for
// a kind it has no driver for. Its message is for people.
type AgentError struct {
	Server string // the server's name
	Doing  string // such as "plan"
	Err    error
}

func (e *AgentError) Error() string {
	return fmt.Sprintf("can't %s on %s: %s", e.Doing, e.Server, e.reason())
}

// reason is why the call failed, without the server's name when the
// agent's own failure gives it.
func (e *AgentError) reason() string {
	if se, ok := e.Err.(*resource.ServerError); ok && se.Server == e.Server { //nolint:errorlint // only the agent's own failure, unwrapped
		return se.Err.Error()
	}
	return e.Err.Error()
}

// couldntPlan says why an agent couldn't plan, for a step's message.
func couldntPlan(err error) string {
	if agent := (*AgentError)(nil); errors.As(err, &agent) {
		return agent.reason()
	}
	return err.Error()
}

func (e *AgentError) Unwrap() error { return e.Err }

// FailedError reports a change whose apply failed, and what was done about
// it.
type FailedError struct {
	Change string
	Step   resource.Ref
	Err    error
	// Rollback is the change that puts the applied steps back, if one was
	// made.
	Rollback    string
	RollbackErr error
}

func (e *FailedError) Error() string {
	switch {
	case e.Rollback == "" && e.RollbackErr == nil:
		return fmt.Sprintf("%s failed at %s: %v", e.Change, e.Step, e.Err)
	case errors.Is(e.RollbackErr, ErrPending):
		return fmt.Sprintf("%s failed at %s: %v. It is being rolled back in %s, which finishes when %v", e.Change, e.Step, e.Err, e.Rollback, e.RollbackErr)
	case errors.Is(e.RollbackErr, ErrInterrupted):
		return fmt.Sprintf("%s failed at %s: %v. It is being rolled back in %s, which finishes when the control plane starts again", e.Change, e.Step, e.Err, e.Rollback)
	case e.RollbackErr != nil:
		return fmt.Sprintf("%s failed at %s: %v. Rolling back failed too: %v. Check the servers, then undo or fix it by hand", e.Change, e.Step, e.Err, e.RollbackErr)
	default:
		return fmt.Sprintf("%s failed at %s: %v. It was rolled back in %s", e.Change, e.Step, e.Err, e.Rollback)
	}
}

func (e *FailedError) Unwrap() error { return e.Err }

// ErrPending means a rollback is on record but waits for a server to
// reconnect; Resume finishes it. Its message names the servers, as
// "hz-1 reconnects".
var ErrPending = errors.New("a server it touches reconnects")

// reconnects is ErrPending for the servers, by name.
func reconnects(names []string) error {
	if len(names) == 1 {
		return fault.New(ErrPending, "%s reconnects", names[0])
	}
	return fault.New(ErrPending, "%s reconnect", human.List(names))
}

// noSuchChange is ErrNotFound for a change.
func noSuchChange(changeID string) error {
	return fault.New(ErrNotFound, "there's no change %s. Check its ID, or list the changes to find it", changeID)
}

// notPlanned is ErrNotPlanned for applying a change in state: it says
// why the change can't be applied, and what to do instead.
func notPlanned(changeID, state string) error {
	switch state {
	case store.ChangeApplying:
		return fault.New(ErrNotPlanned, "%s is applying already, so it can't be applied again. Watch it to follow its steps", changeID)
	case store.ChangeApplied:
		return fault.New(ErrNotPlanned, "%s is applied already, so it can't be applied again. Undo it, or propose a new change", changeID)
	case store.ChangeDiscarded:
		return fault.New(ErrNotPlanned, "%s was discarded, so it can't be applied. Propose the change again", changeID)
	}
	return fault.New(ErrNotPlanned, "%s failed, so it can't be applied again. Propose the change again", changeID)
}

// IsRollback reports a change Dockwell made to roll another back. A
// rollback isn't refused for an offline server, and isn't rolled back in
// turn when it fails: that would re-apply what failed in the first place.
func IsRollback(c store.Change) bool { return c.Actor == SystemActor && c.Reverts != "" }

// Apply carries out a planned change on behalf of whoever proposed it: it
// checks that nothing moved since the plan, commits the revisions and
// places them on their servers, then runs the steps, and returns once they
// have run to an end. If a step fails, the steps already done are rolled
// back in a change of their own, and the error is a *FailedError.
func (e *Engine) Apply(ctx context.Context, changeID string) error {
	return e.ApplyBy(ctx, changeID, By{})
}

// ApplyBy is Apply on behalf of by. A zero By applies as the proposer.
func (e *Engine) ApplyBy(ctx context.Context, changeID string, by By) error {
	if !e.enter() {
		return stopping(changeID)
	}
	defer e.exit()
	r, err := e.commit(ctx, changeID, by)
	if err != nil {
		e.releaseStaleCIDeploy(ctx, changeID, err)
		return err
	}
	// From here the change is on record, so it runs to an end even if the
	// caller goes away: a change left half applied is worse than one that
	// finishes late.
	return e.run(context.WithoutCancel(ctx), r)
}

// Start is ApplyBy that returns once the revisions are committed and the
// change is applying, and runs its steps in the background. Follow them
// with Watch; Wait waits for every run to end.
func (e *Engine) Start(ctx context.Context, changeID string, by By) error {
	if !e.enter() {
		return stopping(changeID)
	}
	r, err := e.commit(ctx, changeID, by)
	if err != nil {
		e.releaseStaleCIDeploy(ctx, changeID, err)
		e.exit()
		return err
	}
	ctx = context.WithoutCancel(ctx)
	go func() {
		defer e.exit()
		err := e.run(ctx, r)
		// A failure, a wait for a server and a stop are logged where they
		// happen.
		if ferr := (*FailedError)(nil); err != nil && !errors.As(err, &ferr) && !errors.Is(err, ErrPending) && !errors.Is(err, ErrInterrupted) {
			e.logger.ErrorContext(ctx, "a change stopped partway; Dockwell resumes it on its next start", slog.String("change", r.c.ID),
				slog.String("error", err.Error()))
		}
	}()
	return nil
}

func stopping(changeID string) error {
	return fault.New(ErrStopping, "the control plane is stopping, so %s wasn't applied. Apply it again once the control plane is back", changeID)
}

// Wait waits for the runs under way to end: the changes applying in the
// background, and Resume's.
func (e *Engine) Wait() {
	e.life.Lock()
	idle := e.idle
	e.life.Unlock()
	<-idle
}

// haltWait bounds how long Stop waits, once it has cancelled the steps
// under way, for their runs to record where they stopped.
const haltWait = 10 * time.Second

// Stop stops the engine, for the control plane to stop: from now on it
// starts no change, no Resume and no step. It lets the steps under way
// finish until ctx is done, then cancels them, and waits for every run to
// end, Resume's too. A change it stops partway stays applying, with what
// remains queued, and Resume finishes it when the control plane starts
// again. So does a change whose call fails because the control plane is
// stopping, such as when its agent's stream closes: it isn't failed, and
// isn't rolled back.
//
// Stop the API first, so no new change arrives, and close the agent
// listener after, so the steps under way can finish.
func (e *Engine) Stop(ctx context.Context) error {
	e.life.Lock()
	e.stopping = true
	idle, n := e.idle, e.active
	e.life.Unlock()
	if n > 0 {
		e.logger.InfoContext(ctx, "letting the changes under way finish their steps before stopping", slog.Int("runs", n))
	}
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
	}
	e.logger.WarnContext(ctx, "cancelling the steps still running; their changes finish when the control plane starts again")
	e.halt()
	t := time.NewTimer(haltWait)
	defer t.Stop()
	select {
	case <-idle:
		return nil
	case <-t.C:
		e.life.Lock()
		n = e.active
		e.life.Unlock()
		return fmt.Errorf("%d runs of changes were still recording where they stopped %s after their steps were cancelled. "+
			"Their changes stay applying, and Dockwell finishes them when it starts again", n, haltWait)
	}
}

// enter counts a run starting, unless the engine is stopping.
func (e *Engine) enter() bool {
	e.life.Lock()
	defer e.life.Unlock()
	if e.stopping {
		return false
	}
	if e.active == 0 {
		e.idle = make(chan struct{})
	}
	e.active++
	return true
}

// exit counts a run ending.
func (e *Engine) exit() {
	e.life.Lock()
	defer e.life.Unlock()
	e.active--
	if e.active == 0 {
		close(e.idle)
	}
}

func (e *Engine) isStopping() bool {
	e.life.Lock()
	defer e.life.Unlock()
	return e.stopping
}

// calling gives an agent call a context that Stop cancels once the steps
// under way have had their time. done releases it.
func (e *Engine) calling(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	unhook := context.AfterFunc(e.halted, cancel)
	return ctx, func() { unhook(); cancel() }
}

// stoppedBy reports a call that failed because the engine is stopping:
// Stop cancelled it, or the agent's stream closed under it. Its change is
// interrupted, not failed.
func (e *Engine) stoppedBy(err error) bool {
	return e.isStopping() &&
		(errors.Is(err, context.Canceled) || errors.Is(err, resource.ErrLost) || errors.Is(err, resource.ErrNotConnected))
}

// committed is a change whose revisions are on record, ready to run.
type committed struct {
	c store.Change
	// asked is c's plan as it was planned, read once (#686).
	asked *planRead
	items []item
	plan  *Plan
	// resumed is a run of what remains of a change left applying, planned
	// against every server it touches.
	resumed bool
}

// commit checks that a planned change still holds and commits its
// revisions, so desired state is on record before anything runs: agents
// then reconcile toward it even if the control plane stops halfway.
//
// It claims the change's resources before it plans, so a change that
// touches a resource another change is applying is refused as busy,
// whatever its plan would say now.
func (e *Engine) commit(ctx context.Context, changeID string, by By) (*committed, error) {
	// Holding the change before reading it means a run of it that ended
	// meanwhile, such as a retried apply's first try, has recorded how it
	// ended by the time it is read: the retry reads that the change isn't
	// planned any more, rather than finding its plan out of date.
	if !e.own(changeID) {
		return nil, fault.New(ErrBusy, "%s is being applied already. Watch it to follow its steps", changeID)
	}
	var c store.Change
	var asked *planRead
	var items []item
	var held []item
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		if c, err = tx.GetChange(ctx, changeID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				return noSuchChange(changeID)
			}
			return err
		}
		if c.State != store.ChangePlanned {
			return notPlanned(changeID, c.State)
		}
		// Its plan is read once, for every item and every question (#686).
		asked = readPlan(c)
		if asked.plan != nil && asked.plan.GitHook != nil {
			return fault.New(ErrStale, "apply the webhook plan from its Source or Integrations panel")
		}
		if err := e.stillUndoable(ctx, tx, c, asked); err != nil {
			return err
		}
		if items, err = e.current(ctx, tx, c, asked); err != nil {
			return err
		}
		if err := e.checkRoles(ctx, tx, cmp.Or(by.Actor, c.Actor), &c, asked, items, applying); err != nil {
			return err
		}
		if asked.plan != nil {
			if err := e.checkClickHouseBackupAgents(items, asked.plan.Notes); err != nil {
				return err
			}
		}
		held, err = e.holdsToo(ctx, tx, items, fleetMoveIn(asked))
		held = holdPromotionRecovery(asked, held)
		return err
	})
	if err == nil {
		err = e.claim(changeID, "", held, false)
	}
	if err != nil {
		e.letGo(ctx, changeID)
		return nil, err
	}
	r, err := e.commitOwned(ctx, c, asked, items, by, nil)
	if err != nil {
		e.letGo(ctx, changeID)
	}
	return r, err
}

// rollBack plans and commits, in one, a change of Dockwell's own that puts
// back what a failed change did. Its intent is the desired state from
// before the failed change, so it commits whatever the servers say now:
// it isn't held to a fingerprint, and a server whose agent can't plan it
// is planned from its last known state, like an offline one. What it
// records as its plan is the plan that runs. So a rollback is never left
// planned: it is on record applying, or not at all.
func (e *Engine) rollBack(ctx context.Context, failed store.Change, edits []Edit, because string) (*committed, error) {
	// What the control plane makes for what's rolled back, as an undo's plan gets it:
	// a route put back gets its check again, and one the rollback takes out loses its
	// own (#835). reverse leaves out what the failed change took in, as the route's
	// check, since what's put back takes it in again here.
	if e.editHook != nil {
		if err := e.db.View(ctx, func(tx *store.Tx) (err error) {
			edits, _, err = e.editHook(ctx, tx, edits)
			return err
		}); err != nil {
			return nil, err
		}
	}
	items, err := e.items(waitsForNone(ctx, failed.ID), edits, true)
	if err != nil {
		return nil, err
	}
	// A rollback passes the fleet guard as any change does. Route memberships it
	// would leave with no server shown to serve their domain stay as the failed
	// change left them, and the rest rolls back (ADR 0147).
	var kept []Note
	outage, err := e.planFleetOutage(ctx, items, nil)
	if err != nil {
		return nil, err
	} else if outage.Refused() {
		if edits, kept = keepGapped(edits, items, outage); len(edits) == 0 {
			// Nothing else to roll back: the memberships stay, and say so.
			e.keptRefusals(ctx, failed, outage, kept)
			return nil, fault.New(ErrFleetOutage, "%s", kept[0].Message)
		}
		if items, err = e.items(waitsForNone(ctx, failed.ID), edits, true); err != nil {
			return nil, err
		}
	}
	e.markMadeForRoute(items)
	// What a move of the failed change stopped, and its dump, the rollback's step of
	// the database finishes, as nothing else starts what a move stopped.
	took := readPlan(failed)
	if took.plan != nil && took.plan.PreviewProvenance != nil {
		previewServiceStorageIdentities(items, took.plan.PreviewProvenance)
	}
	for i := range items {
		if _, _, move, _ := restoreIn(took, items[i].ref); move != nil {
			finish := *move
			finish.Finish = true
			items[i].move = &finish
		}
		// Data the failed change moved goes back where it came from.
		if j := slices.IndexFunc(edits, func(ed Edit) bool { return ed.MoveFrom != (resource.Ref{}) && ed.Ref == items[i].ref }); j >= 0 {
			items[i].moveFrom = edits[j].MoveFrom
		}
	}
	c := store.Change{
		ID: id.New(id.Change), Summary: "Roll back " + failed.Summary, Actor: SystemActor, State: store.ChangePlanned, Reverts: failed.ID,
		CreatedAt: e.now(), ProposedVia: ViaAutomatic,
	}
	for i := range items {
		if j := slices.IndexFunc(edits, func(ed Edit) bool { return ed.Panel != nil && ed.Ref == items[i].ref }); j >= 0 {
			asked := *edits[j].Panel
			asked.Change = c.ID
			items[i].panel = &asked
		}
	}
	e.own(c.ID)
	// It takes over the failed change's resources, so nothing slips in
	// between.
	if err := e.claim(c.ID, failed.ID, items, false); err != nil {
		e.letGo(ctx, c.ID)
		return nil, err
	}
	// A rollback has no plan until commitOwned makes it, and then reads that one.
	asked := moveForRollback(took)
	if took.plan != nil && took.plan.Join != "" {
		// A join's rollback undoes the join alone (ADR 0145).
		if asked == nil {
			asked = &planRead{plan: &Plan{}}
		}
		asked.plan.JoinUndone = took.plan.Join
	}
	r, err := e.commitOwned(ctx, c, asked, items, system, &newChangePlan{because: because, notes: kept, summaryMessage: wrappedSummary(changesummary.RollBack, took.plan)})
	if err != nil {
		e.letGo(ctx, c.ID)
		return r, err
	}
	// The memberships it kept hold the domain's condition until a change for the
	// domain commits, and Traffic path offers taking them off again (ADR 0147).
	e.keptRefusals(ctx, failed, outage, kept)
	return r, err
}

// expectRestores marks what a rollback must bring back, where its plan
// comes from a server's last known state, which can't say. What the failed
// change's steps took out of use and kept, the rollback restores, so when
// Resume reaches the server, a copy that is gone fails rather than making
// the resource empty.
func (e *Engine) expectRestores(ctx context.Context, c store.Change, plan *Plan) error {
	var failed store.Change
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		failed, err = tx.GetChange(ctx, c.Reverts)
		return err
	})
	if err != nil {
		return err
	}
	took, err := DecodePlan(failed.Plan)
	if err != nil {
		return err
	}
	for si := range plan.Servers {
		s := &plan.Servers[si]
		if !s.Offline && s.Unplanned == "" {
			continue
		}
		for i := range s.Steps {
			step := &s.Steps[i]
			was := took.step(s.Server, step.Ref)
			step.Restores = step.Restores || was != nil && was.Destroys && (was.Action == resource.ActionDelete || len(was.Kept) > 0)
		}
	}
	return nil
}

// step finds a plan's step for a resource on a server, or nil.
func (p *Plan) step(server string, ref resource.Ref) *resource.Step {
	for i := range p.Servers {
		if p.Servers[i].Server != server {
			continue
		}
		for j := range p.Servers[i].Steps {
			if p.Servers[i].Steps[j].Ref == ref {
				return &p.Servers[i].Steps[j]
			}
		}
	}
	return nil
}

type newChangePlan struct {
	because        string
	notes          []Note
	summaryMessage *dockwellv1.ChangeSummary
}

// commitOwned plans a change this process owns, with its resources claimed,
// and commits it. With create, the plan that runs is first recorded in the
// same transaction. asked carries any details from a previously stored plan.
func (e *Engine) commitOwned(ctx context.Context, c store.Change, asked *planRead, items []item, by By, create *newChangePlan) (*committed, error) {
	rollback := IsRollback(c)
	for i := range items {
		items[i].rollback = rollback
	}
	var rollsBackTo int
	var previewProv *previewProvenanceMeta
	var previewTD *previewTeardownPlan
	var previewGuard *PreviewDeployGuard
	var previewShare *previewShareOp
	var previewStrip bool
	var reviewed *Plan
	var drains []string
	if asked != nil && asked.plan != nil {
		if (asked.plan.HasDockerUpgrade() || asked.plan.WaveRules != 0) && asked.plan.WaveRules != dockerWaveRules {
			return nil, fault.New(ErrPlanChanged, "The Docker rollout rules changed. Plan again")
		}
		reviewed, drains = asked.plan, asked.plan.Drains
		rollsBackTo = asked.plan.RollsBackTo
		previewProv = asked.plan.PreviewProvenance
		previewTD = asked.plan.PreviewTeardownInfo
		previewGuard = asked.plan.PreviewDeployGuard
		previewShare = asked.plan.PreviewShareOp
		previewStrip = asked.plan.PreviewStripSharedValues
	}
	plan, err := e.plan(ctx, c.ID, items, rollback, planWith{reviewed: reviewed, drains: drains, rollsBackTo: rollsBackTo, loss: lossMoveIn(asked), fleetMove: fleetMoveIn(asked), removal: removalIn(asked), cloudResolve: cloudResolveIn(asked), waves: wavesIn(asked), empties: emptiesIn(asked), unholds: unholdsIn(asked), reverts: c.Reverts, previewProvenance: previewProv, previewTeardown: previewTD, previewDeployGuard: previewGuard, previewShareOp: previewShare, previewStripSharedValues: previewStrip})
	if err != nil {
		return nil, err
	}
	// What it drains, and where it gives replicas, are as reviewed (ADR 0118).
	if asked != nil && asked.plan != nil {
		plan.Drains, plan.Gains, plan.DrainSaw, plan.Defers = slices.Clone(asked.plan.Drains), slices.Clone(asked.plan.Gains), slices.Clone(asked.plan.DrainSaw), slices.Clone(asked.plan.Defers)
		if !rollback {
			plan.Replaces = slices.Clone(asked.plan.Replaces)
		}
	}
	if plan.FleetMove != nil && !rollback {
		if err := e.validateFleetMoveSteps(ctx, plan); err != nil {
			return nil, err
		}
		if err := e.fleetMoveRoom(ctx, plan.FleetMove); err != nil {
			return nil, err
		}
	}
	if err := e.preflightPostgresPromotion(ctx, plan, items); err != nil {
		return nil, err
	}
	if err := e.preflightPostgresSyncStall(ctx, plan, items, rollback); err != nil {
		return nil, err
	}
	verifyCloud, err := e.preflightCloudProject(ctx, items)
	if err != nil {
		return nil, err
	}
	if verify, err := e.preflightCloudResolve(ctx, plan.CloudResolve); err != nil {
		return nil, err
	} else if verify != nil {
		verifyCloud = append(verifyCloud, verify)
	}
	if err := e.holdServers(c.ID, plan, rollback, false); err != nil {
		return nil, err
	}
	if rollback {
		if err := e.expectRestores(ctx, c, plan); err != nil {
			return nil, err
		}
		plan.Notes = e.dataNotes(plan, items, plan.Notes)
	}
	if create != nil {
		plan.Change, plan.Summary, plan.Reverts, plan.Because = c.ID, c.Summary, c.Reverts, create.because
		plan.SummaryMessage = create.summaryMessage
		plan.Notes = append(plan.Notes, create.notes...)
		if c.Plan, err = json.Marshal(plan); err != nil {
			return nil, err
		}
		// What it does to the fleet, as Propose records it, such as a measured
		// private network path change (ADR 0130).
		c.Fingerprint, c.FingerprintScheme, c.Servers, c.Fleet = plan.Fingerprint, fingerprintKeyed, serversOf(plan), FleetOf(plan)
		// It runs on the plan it is stored with, read as a resumed run reads it, so
		// the two never read different plans (#706).
		asked = readPlan(c)
	}
	if by.Actor == "" {
		by = By{Actor: c.Actor, Via: c.ProposedVia}
	}
	progress := newProgress(plan, items)
	record, err := json.Marshal(progress)
	if err != nil {
		return nil, err
	}

	now := e.now()
	// L3: issue scoped per-preview integration credentials at apply time, never at
	// plan time, so discarded or unapplied plans never leak credentials. If the
	// revision commit fails afterwards, revoke any freshly issued credentials.
	var issuedPreviewCreds map[string]string
	var issuedPreviewConns map[string]string
	if !rollback && asked != nil && asked.plan != nil && asked.plan.PreviewProvenance != nil && len(asked.plan.PreviewProvenance.PendingCredentials) > 0 && e.previewCreds != nil {
		meta := asked.plan.PreviewProvenance
		for _, linkName := range slices.Sorted(maps.Keys(meta.PendingCredentials)) {
			connName := meta.PendingCredentials[linkName]
			credRef, ok, ierr := e.previewCreds.Issue(ctx, connName, meta.EnvironmentID, meta.Generation)
			if ierr != nil {
				for ln, ref := range issuedPreviewCreds {
					_ = e.previewCreds.Revoke(ctx, issuedPreviewConns[ln], ref)
				}
				return nil, ierr
			}
			if ok && credRef != "" {
				if issuedPreviewCreds == nil {
					issuedPreviewCreds = map[string]string{}
					issuedPreviewConns = map[string]string{}
				}
				issuedPreviewCreds[linkName] = credRef
				issuedPreviewConns[linkName] = connName
			}
		}
	}
	enqueuedCI := false
	var reviewedOutage *FleetOutage
	if asked != nil && asked.plan != nil {
		reviewedOutage = asked.plan.FleetOutage
	}
	err = e.guardCommit(ctx, c, items, plan, reviewedOutage, by, func(ctx context.Context, fence func(context.Context, *store.Tx) error) error {
		return e.reviseWithDNSGuard(ctx, items, fence, func(tx *store.RevisionTx) error {
			gate := passed(tx)
			// The replacements it places are tracked, and those it settles let
			// go, in the transaction that writes its revisions (ADR 0147).
			removed := ""
			if plan.Removes != nil {
				removed = plan.Removes.Server
			}
			if err := commitReplacements(ctx, tx.Tx, c, plan.Replaces, items, removed); err != nil {
				return err
			}
			if create != nil {
				if err := e.recordPlanned(ctx, tx, c, items); err != nil {
					return err
				}
			}
			if asked != nil && asked.plan != nil {
				if err := asked.plan.CatalogOrigin.Check(ctx, tx.Tx); err != nil {
					return err
				}
			}
			if recovery := promotionRecoveryIn(asked); recovery != nil {
				if _, err := e.promotionRecoverySource(ctx, tx.Tx, recovery); err != nil {
					return err
				}
			}

			if !rollback {
				if asked != nil && asked.plan != nil && asked.plan.PreviewProvenance != nil {
					meta := asked.plan.PreviewProvenance
					if prev, err := tx.GetPreviewByEnvironment(ctx, meta.EnvironmentID); err == nil && store.PreviewIsClosed(prev.State) {
						return fault.New(ErrStale, "preview %s is already %s, so this pending change cannot be applied. Discard this change or open a new preview instead", prev.EnvironmentName, prev.State)
					} else if err != nil && !errors.Is(err, store.ErrNotFound) {
						return err
					}
				}
				if asked != nil && asked.plan != nil && asked.plan.PreviewDeployGuard != nil {
					if err := verifyPreviewTarget(ctx, tx.Tx, asked.plan.PreviewDeployGuard, asked.plan.PreviewProvenance); err != nil {
						return err
					}
				}
				if asked != nil && asked.plan != nil && asked.plan.PreviewTeardown && asked.plan.PreviewTeardownInfo != nil {
					td := asked.plan.PreviewTeardownInfo
					if _, err := e.verifyPreviewTeardown(ctx, tx.Tx, td.EnvironmentID, td.Generation, items, plan); err != nil {
						return err
					}
				}
				if err := e.checkFleetCacheReview(ctx, tx.Tx, plan.FleetMove); err != nil {
					return err
				}
				if err := e.checkLossCommit(ctx, tx.Tx, plan.LossMove); err != nil {
					return err
				}
				if err := holds(ctx, tx.Tx, c, plan); err != nil {
					return err
				}
				if err := checkCloudDetach(ctx, tx.Tx, plan); err != nil {
					return err
				}
				for _, verify := range verifyCloud {
					if err := verify(tx.Tx); err != nil {
						return err
					}
				}
			}
			// Nothing may have moved since the change was read, or for a
			// rollback since it was planned.
			if err := e.unmoved(ctx, tx.Tx, c, items); err != nil {
				return err
			}
			if err := e.checkDrains(ctx, tx.Tx, items); err != nil {
				return err
			}
			if err := e.keepDatabaseCopiesOnRemoval(ctx, tx, items, plan.Removes); err != nil {
				return err
			}
			if err := e.keepPromotedDatabaseCopies(ctx, tx, items, rollback); err != nil {
				return err
			}
			if err := e.checkMeshPaths(items, create == nil); err != nil {
				return err
			}
			// Nor may a server it adds a replica on have been cordoned, drained or
			// taken out of its pool since (ADR 0118).
			if !rollback {
				if err := e.stillTakes(ctx, tx.Tx, c, plan); err != nil {
					return err
				}
				if err := drainSees(ctx, tx.Tx, plan); err != nil {
					return err
				}
				// Nor may a server a join adds have been cordoned, drained or set to
				// leave since, or lost the answering an owner-kept route needs (ADR 0145).
				if err := e.stillJoins(ctx, tx.Tx, c, plan, items); err != nil {
					return err
				}
			}
			// A kind's cap holds as the change commits, not only as it was planned:
			// plans made side by side each counted the same, and this transaction,
			// held under e.mu, is the one count no other apply runs beside. A
			// rollback isn't counted: it puts back what its change removed, which may
			// overshoot the cap by that much when another apply filled the room
			// meanwhile, and refusing it would refuse its other edits too (ADR 0066).
			if !rollback {
				if err := e.capsHeld(ctx, tx.Tx, items); err != nil {
					return err
				}
			}
			// Two plans can each see a ClickHouse service without a link. Check
			// again while committing so only one can give an app its administrator.
			// A cache's reader may also have moved since the link edit was planned.
			reviewed := plan.Notes
			if asked != nil && asked.plan != nil {
				reviewed = asked.plan.Notes
			}
			retired, err := e.retiredCopyDeleteNotes(ctx, tx.Tx, items, plan.Removes)
			if err != nil {
				return err
			}
			for i := range retired {
				note := &retired[i]
				if !slices.ContainsFunc(reviewed, func(n Note) bool {
					return n.Reason == note.Reason && n.Ref == note.Ref && slices.Equal(retiredCopyNoteNames(&n), retiredCopyNoteNames(note))
				}) {
					return fault.New(ErrPlanChanged, "%s now holds the old primary's data. Review this change again", note.Ref.Name)
				}
			}
			for i := range items {
				it := &items[i]
				link, ok := it.spec.(*resourcev1.Link)
				if !ok {
					continue
				}
				if link.GetEngine() == resourcev1.LinkEngine_LINK_ENGINE_CLICKHOUSE {
					if err := e.checkLinkUser(ctx, tx.Tx, items, it, link); err != nil {
						return err
					}
				}
				if !rollback {
					note, err := e.cacheLinkEditNote(ctx, tx.Tx, items, it, link)
					if err != nil {
						return err
					}
					if note.Reason != "" && !slices.ContainsFunc(reviewed, func(n Note) bool {
						return n.Reason == note.Reason && n.Ref == note.Ref
					}) {
						return fault.New(ErrPlanChanged, "%s now has a reader on another server. Review a new plan for the cache password", note.Ref.Name)
					}
				}
			}
			for i := range items {
				it := &items[i]
				if !it.changes() {
					continue
				}
				if rt, ok := it.spec.(*resourcev1.Route); ok && rt.GetPublish().GetReleaseDnsMove() {
					if p, ok := e.publisher.(DNSReleaseCommitter); ok {
						if err := p.PrepareDNSRelease(ctx, tx.Tx, c.ID, publishRouteOf(it, "")); err != nil {
							return err
						}
					}
				}
				if rt, ok := it.spec.(*resourcev1.Route); ok && rt.GetFleet().GetAddressSlot() != 0 {
					err := tx.ReserveFleetAddress(ctx, it.ref.Scope, rt.GetService(), rt.GetFleet().GetAddressSlot())
					if errors.Is(err, store.ErrFleetAddressSlot) {
						return fault.New(ErrStale, "%s", err.Error())
					}
					if err != nil {
						return err
					}
				}
				// Sealed for the revision it makes: the next after its base,
				// which unmoved found the latest in this transaction.
				number := it.base + 1
				spec, err := e.stored(ctx, tx.Tx, it, store.InRevision(it.id, string(it.ref.Kind), number))
				if err != nil {
					return err
				}
				source, err := e.composeSource(ctx, tx.Tx, it, number)
				if err != nil {
					return err
				}
				rev, err := writeRevision(ctx, gate, store.NewRevision{
					Kind: string(it.ref.Kind), Scope: it.ref.Scope, Name: it.ref.Name, ID: it.id, Number: number,
					Spec: spec, ComposeSource: source, Change: c.ID, Position: i, At: now, Uses: storeUses(e.usesOf(it, it.spec)),
				}, true, it.servers, now)
				if err != nil {
					return err
				}
				it.id, it.rev = rev.ID, rev.Revision
				if it.ref.Kind == dnsprovider.Kind {
					current, _ := it.current.(*resourcev1.DnsProvider)
					next, _ := it.spec.(*resourcev1.DnsProvider)
					var fingerprint string
					if dnsprovider.IsGuarded(next.GetProvider()) {
						fingerprint = dnsprovider.CredentialFingerprint(next)
					}
					if fingerprint != "" || dnsprovider.IsGuarded(current.GetProvider()) {
						if err := tx.BindDNSScope(ctx, rev.ID, fingerprint); err != nil {
							return err
						}
					}
				}
				// Keep database_failover_state's high-water generation in lockstep with
				// the committed replica revision in the same transaction (ADR 0137 H4).
				if rep, ok := it.spec.(*resourcev1.PostgresReplica); ok && rep.GetFailoverGeneration() > 0 && rep.GetDatabaseId() != "" {
					if _, err := tx.AdoptDatabaseFailoverGeneration(ctx, rep.GetDatabaseId(), rep.GetFailoverGeneration(), now); err != nil {
						return err
					}
				}
				var clearEvidenceFor string
				switch next := it.spec.(type) {
				case *resourcev1.Service:
					if prior, ok := it.current.(*resourcev1.Service); ok &&
						prior.GetDatabaseFailover().GetEnabled() && !next.GetDatabaseFailover().GetEnabled() {
						clearEvidenceFor = rev.ID
					}
				case *resourcev1.PostgresReplica:
					prior, _ := it.current.(*resourcev1.PostgresReplica)
					if (next.GetPromoted() && !prior.GetPromoted()) ||
						(prior.GetAutomaticFailover() && !next.GetAutomaticFailover()) {
						clearEvidenceFor = next.GetDatabaseId()
					}
				case nil:
					if it.ref.Kind == "service" {
						clearEvidenceFor = rev.ID
					} else if prior, ok := it.current.(*resourcev1.PostgresReplica); ok && prior.GetAutomaticFailover() {
						clearEvidenceFor = prior.GetDatabaseId()
					}
				}
				if clearEvidenceFor != "" {
					if err := tx.DeleteDatabaseFailoverEvidence(ctx, clearEvidenceFor); err != nil {
						return err
					}
				}
				// A hook leaves with the source it followed. Undo doesn't restore
				// its credential (ADR 0046 and ADR 0113).
				if spec == nil || gitHookSourceChanged(it.current, it.spec) {
					if err := forgetHooks(ctx, tx, rev.ID, c.ID, by, now, spec == nil); err != nil {
						return err
					}
				}
			}
			if !rollback {
				if err := e.forgetPreviewZoneKeys(ctx, tx.Tx, items); err != nil {
					return err
				}
				for _, envID := range newlyProtectedEnvironments(items) {
					if _, err := tx.RevokeOpenPreviewSharedValues(ctx, envID, by.Actor, now); err != nil {
						return err
					}
					// H1: durably record strip-owed on every non-closed preview with
					// shared-values in the exact transaction that protects the source.
					if _, err := tx.MarkPreviewSharedStripOwed(ctx, envID); err != nil {
						return err
					}
				}
				if asked != nil && asked.plan != nil && asked.plan.PreviewShareOp != nil {
					op := asked.plan.PreviewShareOp
					action := "preview.value_shared"
					reason := "shared"
					if op.Create != nil {
						if err := tx.CreatePreviewSharedValue(ctx, *op.Create); err != nil {
							return err
						}
					}
					if op.RevokeID != "" {
						action = "preview.value_unshared"
						reason = "unshared"
						if _, err := tx.RevokePreviewSharedValue(ctx, op.RevokeID, by.Actor, now); err != nil {
							return err
						}
					}
					// L4: write share/unshare audit event at apply time, not at plan time.
					detail, _ := json.Marshal(map[string]any{
						"project":            op.ProjectID,
						"source_environment": op.SourceEnvID,
						"environment":        op.Kind + ":" + op.Name,
						"change":             c.ID,
						"reason":             reason,
					})
					if err := tx.RecordEvent(ctx, store.Event{
						ID:      id.New(id.Event),
						At:      now,
						Actor:   by.Actor,
						Action:  action,
						Subject: op.Kind + ":" + op.Name,
						Detail:  string(detail),
						Surface: by.Via,
					}); err != nil {
						return err
					}
				}
			}
			if !rollback && asked != nil && asked.plan != nil && asked.plan.PreviewProvenance != nil {
				meta := *asked.plan.PreviewProvenance
				for _, seed := range meta.Seeds {
					if err := tx.PutPreviewSeed(ctx, meta.EnvironmentID, c.ID, seed); err != nil {
						return err
					}
				}
				if len(issuedPreviewCreds) > 0 {
					merged := make(map[string]string, len(meta.Credentials)+len(issuedPreviewCreds))
					for k, v := range meta.Credentials {
						merged[k] = v
					}
					for k, v := range issuedPreviewCreds {
						merged[k] = v
					}
					meta.Credentials = merged
				}
				rows := previewProvenanceForItems(items, &meta, c.ID)
				for i := range rows {
					if err := tx.RecordPreviewResource(ctx, rows[i]); err != nil {
						return err
					}
				}
			}
			// How the routes it leaves automatic prove their domains, as it decided,
			// with the revisions that make them (ADR 0088).
			if err := KeepProofs(ctx, tx.Tx, plan.Proofs()); err != nil {
				return err
			}
			if removal := plan.Removes; removal != nil {
				if err := tx.PutSetting(ctx, store.SettingServerRemoval(removal.Server), []byte(c.ID)); err != nil {
					return err
				}
			}
			// A server that may be compromised is out of the fleet from now on,
			// before any step (ADR 0090).
			if r := plan.Removes; r != nil && r.Compromised {
				if err := e.revoke(ctx, tx.Tx, c, r.Server, true); err != nil {
					return err
				}
			}
			// Close the gap between planning and admission. A placement committed in
			// that gap must invalidate the review before the change starts.
			if plan.WaveRules != 0 {
				current, err := e.dockerTopologyIn(ctx, tx.Tx, plan, false)
				if err != nil {
					return err
				}
				if !sameTopology(current, plan.WaveConstraints) {
					return fault.New(ErrPlanChanged, "The fleet placement changed. Review a new rollout plan")
				}
			}
			if err := checkEngineHolds(ctx, tx.Tx, c.ID, plan); err != nil {
				return err
			}
			if err := tx.StartApplying(ctx, c.ID, by.Actor, by.Via, record, now); err != nil {
				return err
			}
			enqueued, err := tx.EnqueueCIStatusForChange(ctx, c.ID, store.CIStatusApplying, store.CIStatusEnqueueOpts{
				ChangeURL: e.changeURL(c.ID),
				Summary:   c.Summary,
			}, now)
			if err != nil {
				return err
			}
			var touchedServices []string
			for i := range items {
				if items[i].ref.Kind == "service" && items[i].id != "" {
					touchedServices = append(touchedServices, items[i].id)
				}
			}
			supersededCI, err := tx.CIStatusEnqueueDiscardedForPlanned(ctx, touchedServices, c.ID, "Superseded by "+c.ID, e.changeURL, now)
			if err != nil {
				return err
			}
			enqueuedCI = enqueued || supersededCI
			return nil
		})
	})
	if err != nil {
		if e.previewCreds != nil {
			for ln, ref := range issuedPreviewCreds {
				_ = e.previewCreds.Revoke(ctx, issuedPreviewConns[ln], ref)
			}
		}
		if errors.Is(err, store.ErrNotFound) {
			// Discarded, or applied by someone else, since it was read.
			return nil, fault.New(ErrNotPlanned, "%s was applied or discarded while it was being committed, so it wasn't applied again. Read it to see which", c.ID)
		}
		return nil, err
	}
	c.State, c.AppliedAt, c.AppliedBy, c.AppliedVia, c.Progress = store.ChangeApplying, now, by.Actor, by.Via, record
	e.track(c.ID, progress)
	e.published(c.ID, store.ChangeApplying)
	if enqueuedCI {
		e.notifyCIStatus()
	}
	if r := plan.Removes; r != nil && r.Compromised {
		e.removed(r.Server)
	}
	return &committed{c: c, asked: asked, items: items, plan: plan}, nil
}

// holds checks, as it commits, that a person's change still applies as it
// was reviewed. Its state comes first: a change applied or discarded since
// it was read, such as by a retried apply that lost the race, isn't
// planned any more, and its plan isn't to blame. Then every server must be
// there, and the plan must be the one reviewed.
func holds(ctx context.Context, tx *store.Tx, c store.Change, plan *Plan) error {
	now, err := tx.GetChange(ctx, c.ID)
	if err != nil {
		return err
	}
	if now.State != store.ChangePlanned {
		return notPlanned(c.ID, now.State)
	}
	for _, s := range plan.Servers {
		// A drain takes things off a server that's away once it's back, and only
		// takes things off it (ADR 0118), so that server doesn't hold it up.
		drainsAway := (slices.Contains(plan.Drains, s.Server) || slices.Contains(plan.Defers, s.Server)) &&
			!slices.ContainsFunc(s.Steps, func(st resource.Step) bool { return st.Action != resource.ActionDelete })
		if s.Offline && !drainsAway && !s.WaitForReconnect {
			return fault.New(ErrOffline, "%s isn't connected, so this change can't apply. Apply it again once its agent reconnects", s.Name)
		}
	}
	switch {
	case c.FingerprintScheme < fingerprintKeyed && plan.plain == c.Fingerprint:
		// Planned before the upgrade, and still the plan reviewed.
	case c.FingerprintScheme < fingerprintKeyed:
		return fault.New(ErrPlanChanged, "this change was planned by an earlier version of Dockwell, and its plan no longer matches what applying it would do now, "+
			"as the servers or how Dockwell plans changed since. Plan the change again and review the new plan")
	case plan.Fingerprint != c.Fingerprint:
		return fault.New(ErrPlanChanged, "the servers changed since this plan was made, so it no longer matches them. "+
			"Plan the change again and review what changed")
	}
	// What was placed on a server since its removal was planned isn't in the plan,
	// which would leave it behind unsaid (ADR 0090).
	if r := plan.Removes; r != nil {
		placed, err := tx.ListPlaced(ctx, r.Server)
		if err != nil {
			return err
		}
		for i := range placed {
			ref := resource.Ref{Kind: resource.Kind(placed[i].Kind), Scope: placed[i].Scope, Name: placed[i].Name}
			if !slices.ContainsFunc(plan.Resources, func(rp ResourcePlan) bool { return rp.Ref == ref }) {
				return fault.New(ErrPlanChanged, "%s was put on %s since this removal was planned, so the plan doesn't say what becomes of it. Plan the removal again",
					ref.Name, cmp.Or(r.Name, r.Server))
			}
		}
	}
	return nil
}

// newID names a new resource with its kind's prefix.
func (e *Engine) newID(kind resource.Kind) string {
	if t, err := e.kinds.Type(kind); err == nil {
		if p, ok := t.(resource.IDPrefixer); ok {
			return id.New(p.IDPrefix())
		}
	}
	return id.New(id.Resource)
}

// run carries out a committed change. Creates, updates and replaces run on
// every server before any delete, so what is built comes first and what
// goes is taken down last. Each step's deployment records how it went, and
// its progress what it is doing. A rollback skips servers that aren't
// connected and stays applying until Resume reaches them. A run the engine
// stops partway leaves its change applying, for Resume to finish.
func (e *Engine) run(ctx context.Context, r *committed) error {
	defer e.letGo(ctx, r.c.ID)
	c, items, plan := r.c, r.items, r.plan
	if e.exportChanged != nil && slices.ContainsFunc(items, func(it item) bool {
		// A server's labels decide what a selector reads (ADR 0141 slice 4a).
		return it.ref.Kind == "drain" || it.ref.Kind == "connection" || it.ref.Kind == "environment" || it.ref.Kind == "server.host" || it.ref.Kind == "service" && drainPlacementChanged(&it)
	}) {
		e.exportChanged(ctx)
	}
	if plan.HasSSHKeys() {
		return e.runSSHKeys(ctx, c, plan)
	}
	if plan.HasDockerUpgrade() && !drainPending(e.progress(c.ID)) {
		return e.runDocker(ctx, c, plan)
	}
	reviewed := plan
	if r.resumed && r.asked != nil {
		reviewed = r.asked.plan
	}
	disruptive := reviewed.disruptiveServers()
	type at struct {
		server string
		ref    resource.Ref
	}
	byRef := map[resource.Ref]*item{}
	for i := range items {
		byRef[items[i].ref] = &items[i]
	}
	progress := e.progress(c.ID)
	if progress == nil {
		progress = &Progress{}
	}
	cutover := !IsRollback(c) && fleetCutover(plan.FleetMove, progress)
	var cacheStage resource.FleetCacheStage
	if m := plan.FleetMove; m != nil && !IsRollback(c) {
		for _, ref := range m.localCacheNetworks() {
			cacheStage.LinkNetworks = append(cacheStage.LinkNetworks, network.TargetOf(ref).Name)
		}
		for _, ref := range m.CacheUsers {
			cacheStage.Users = append(cacheStage.Users, ref.Name)
		}
	}
	cacheLinksAttempted, cacheLinkWait := false, ""
	type queued struct {
		server, name string
		step         *resource.Step
		index        int // in the change's progress
		// backupOnly takes a deletion's backup alone, ahead of the rest, while what
		// runs on the volume still runs; the deletion follows with the deletes.
		backupOnly bool
		// early runs it ahead of the waves, with the servers in none: what a reboot's
		// drain takes off a server, once its new copy is up (ADR 0118).
		early bool
	}
	var builds, deletes, last, drained []queued
	// A service's replicas that stop first to be replaced go those that aren't
	// healthy first, so each healthy one's turn finds another healthy beside it, and
	// the gate lets a fix of a broken replica go (ADR 0118). Whole servers move, so
	// no step goes ahead of what its own server needs first (the re-check's N17).
	serverOrder := serversUnhealthyFirst(plan.Servers, plan.Waves == nil, e.replicaStateNow)
	for _, si := range serverOrder {
		s := &plan.Servers[si]
		// What's deleted before a volume's data moves goes with what's built, in its
		// place, as nothing may mount the volume as its data moves (deletesBeforeMoves).
		firstMove := slices.IndexFunc(s.Steps, func(st resource.Step) bool { return st.VolumeMove != nil })
		for i := range s.Steps {
			q := queued{server: s.Server, name: s.Name, step: &s.Steps[i]}
			if it, ok := byRef[q.step.Ref]; ok {
				q.index = progress.indexOf(s.Server, it.id, q.step.Provider.Key())
			}
			if q.step.Action == resource.ActionDelete && q.step.BackupFirst != nil {
				// Its backup first, with the builds; the deletion itself, without it, last.
				backup := *q.step
				backup.Action, backup.Destroys = resource.ActionUpdate, false
				builds = append(builds, queued{server: q.server, name: q.name, step: &backup, index: q.index, backupOnly: true})
				deletion := *q.step
				deletion.BackupFirst = nil
				q.step = &deletion
			}
			switch {
			case q.step.Panel != nil && q.step.Panel.Start:
				// A panel's proxy takes ports 80 and 443 back once the routes that hold
				// them are gone (ADR 0089), as order says.
				last = append(last, q)
			case q.step.Action == resource.ActionDelete && slices.Contains(plan.Drains, s.Server) && slices.ContainsFunc(s.Steps, func(st resource.Step) bool { return onHostAlone(&st) }):
				// A server drained before its reboot sheds what moved off it before it
				// reboots, once what replaces it is up elsewhere (ADR 0118).
				drained = append(drained, q)
			case q.step.Action == resource.ActionDelete && (firstMove < 0 || i > firstMove):
				deletes = append(deletes, q)
			default:
				builds = append(builds, q)
			}
		}
	}
	// Each server's deletes are already last first; take the servers in
	// reverse too.
	slices.SortStableFunc(deletes, func(a, b queued) int {
		return slices.Index(serversOf(plan), b.server) - slices.Index(serversOf(plan), a.server)
	})
	deletes = append(deletes, last...)
	// A backup goes before anything else on any server, so one that fails leaves them
	// all as they were. Otherwise a server's steps keep their order.
	backupFirst := func(q queued) int {
		if q.step.BackupFirst != nil {
			return 0
		}
		return 1
	}
	slices.SortStableFunc(builds, func(a, b queued) int { return backupFirst(a) - backupFirst(b) })
	// What a drain takes off a server that reboots goes before its reboot, once what
	// replaces it is up elsewhere: ahead of every wave, so the waves' reboots still go
	// side by side, or with one server, just before its host's step (ADR 0118).
	for _, q := range drained {
		if plan.Waves != nil {
			q.early = true
			builds = append(builds, q)
			continue
		}
		at := slices.IndexFunc(builds, func(b queued) bool { return b.server == q.server && onHostAlone(b.step) })
		if at < 0 {
			deletes = append(deletes, q)
			continue
		}
		builds = slices.Insert(builds, at, q)
	}
	// A change that rolls out runs wave by wave, each server's steps in their order
	// (ADR 0094).
	waves := plan.Waves
	// waveOf is the wave a queued step runs in: its server's, or none for one that
	// runs ahead of them.
	waveOf := func(q queued) int {
		if q.early {
			return 0
		}
		return waves.waveOf(q.server)
	}
	if waves != nil {
		slices.SortStableFunc(builds, func(a, b queued) int { return waveOf(a) - waveOf(b) })
	}
	queue := accessBetween(e, plan, builds, deletes, func(q queued) (string, resource.Kind) { return q.server, q.step.Ref.Kind })
	// Builds and deletes were collected separately across servers. Restore the
	// reviewed order of each server's firewall steps before the access timer.
	for _, server := range plan.Servers {
		positions := make(map[resource.Ref]int)
		for i := range server.Steps {
			if ref := server.Steps[i].Ref; firewallStep(ref) {
				positions[ref] = i + 1
			}
		}
		orderFirewall(queue, positions, func(q queued) resource.Ref {
			if q.server == server.Server {
				return q.step.Ref
			}
			return resource.Ref{}
		})
	}
	if slices.ContainsFunc(items, func(it item) bool { return ufwOrder(&it) != 0 }) {
		slices.SortStableFunc(queue, func(a, b queued) int {
			return cmp.Compare(ufwOrder(byRef[a.step.Ref]), ufwOrder(byRef[b.step.Ref]))
		})
	}
	slices.SortStableFunc(queue, func(a, b queued) int {
		replicaCleanup := func(q queued) int {
			if q.step.Ref.Kind == pgreplica.Kind {
				if q.step.Action == resource.ActionDelete {
					return 0
				}
				if it := byRef[q.step.Ref]; it != nil {
					if p, ok := it.spec.(*resourcev1.PostgresReplica); ok && p.GetConfiguresPrimary() && !p.GetPromoted() {
						return 2
					}
				}
			}
			return 1
		}
		return cmp.Compare(replicaCleanup(a), replicaCleanup(b))
	})
	if r.asked.any(func(p *ResourcePlan) bool { return p.PromotesPostgres }) {
		slices.SortStableFunc(queue, func(a, b queued) int {
			return cmp.Compare(promotionOrder(byRef[a.step.Ref], a.server), promotionOrder(byRef[b.step.Ref], b.server))
		})
	}
	if m := plan.FleetMove; m != nil {
		slices.SortStableFunc(queue, func(a, b queued) int {
			return cmp.Compare(fleetMoveOrder(m, IsRollback(c), a.server, a.step), fleetMoveOrder(m, IsRollback(c), b.server, b.step))
		})
	}
	// A change that writes a database's external rules loads them before the port they
	// guard opens, so the port never answers before its list does (ADR 0038).
	if slices.ContainsFunc(queue, func(q queued) bool { return writesExternalRule(q.step.Ref) }) {
		queue = rulesAround(e, queue, func(q queued) (string, resource.Kind, bool) {
			return q.server, q.step.Ref.Kind, q.step.Action != resource.ActionDelete
		})
	}
	fleetBuilds := make(map[resource.Ref]resource.FleetBuild)
	distribution := plan.FleetBuilds
	if reviewed, err := r.asked.whole(); err == nil {
		// Detection can narrow the build's logins after fingerprinting.
		distribution = reviewed.FleetBuilds
	}
	for i := range distribution {
		b := &distribution[i]
		fleetBuilds[b.Ref] = *b
	}
	// Switch entry traffic before evacuating a server. The provider server delete goes last.
	slices.SortStableFunc(queue, func(a, b queued) int {
		return cmp.Compare(cloudStepOrder(a.step, plan.Removes != nil), cloudStepOrder(b.step, plan.Removes != nil))
	})
	// All scheduler work (including route and network cleanup) precedes
	// every host step. A disconnected source also holds the first wave.
	if len(plan.Drains) > 0 && plan.WaveRules != 0 {
		for i := range queue {
			queue[i].early = !onHostAlone(queue[i].step)
		}
		slices.SortStableFunc(queue, func(a, b queued) int {
			switch {
			case a.early && !b.early:
				return -1
			case !a.early && b.early:
				return 1
			default:
				return cmp.Compare(waveOf(a), waveOf(b))
			}
		})
	}
	images := map[at]resource.Image{}
	// over is how many servers the change was planned over. A resumed run's plan has
	// only those with steps left, and a change's error names its server once there's
	// more than one.
	over := len(plan.Servers)
	if p, err := r.asked.whole(); err == nil {
		over = len(p.Servers)
	}
	// failAsked fails each step from lo up to hi that asked its server to go and
	// waits for it to come back, as a reboot or an upgrade does, as the change fails
	// beside it: no resume reads a failed change, so it would wait for good.
	failAsked := func(lo, hi int) {
		now := e.progress(c.ID)
		for i := lo; i < hi; i++ {
			q := queue[i]
			if now == nil || q.index < 0 || q.index >= len(now.Steps) {
				continue
			}
			if st := now.Steps[q.index]; st.State != StepWaiting || st.Started.IsZero() {
				continue
			}
			if it := byRef[q.step.Ref]; it == nil || !it.waitsForServer() {
				continue
			}
			_, u := e.failed(c.ID, q.index, fault.New(ErrLeftAway, "%s was asked to go, and the change failed beside it before it came back. Check it's back, and plan again what it still needs", q.name))
			if e.recordProgress(ctx, c.ID) {
				e.announce(c.ID, u)
			}
		}
	}
	// A change that stops at a failure, with one on its record already, ends there
	// before anything runs: a stop that met the failure, or a failed write of how it
	// failed, left it applying, and the waves after it would run (ADR 0094).
	if waves != nil && !waves.KeepGoing && slices.ContainsFunc(progress.Steps, func(st StepProgress) bool { return st.State == StepFailed }) {
		failAsked(0, len(queue))
		return e.failGoneOn(ctx, c, nil)
	}

	// A removed server takes no steps. What the change took off it is
	// superseded there at once; what it was to run there never got there.
	for i := range items {
		it := &items[i]
		for _, s := range it.gone {
			var failed error
			if slices.Contains(it.servers, s) {
				failed = fmt.Errorf("%s was removed from the fleet before %s reached it", s, it.ref.Name)
			}
			e.deployed(ctx, c.ID, it, s, failed, nil)
		}
	}

	// Steps are announced as they start, and as they end once the store
	// has how they ended, so a watch hears of no end the record lacks.
	//
	// stop records a failed step and skips the steps after it, then rolls
	// the change back. The skipped steps are recorded as the change fails,
	// and its event carries them.
	//
	// A step that failed leaving the server untouched leaves the revision it runs
	// reading as it did, unless this change made one it should be on by now.
	// failed records a step that failed, and what it means in plain words.
	failed := func(qi int, err error, untouched bool) (plain, detail string, _ error) {
		q := queue[qi]
		it := byRef[q.step.Ref]
		err = stepFailure(q.name, err)
		plain, detail = resource.Explain(err)
		p, u := e.failed(c.ID, q.index, err)
		var recorded bool
		// A step at Cloudflare deploys nothing on its server (ADR 0104).
		if untouched && it.rev == it.base || q.step.Provider != nil {
			recorded = e.recordProgress(ctx, c.ID)
		} else {
			recorded = e.deployed(ctx, c.ID, it, q.server, err, p)
		}
		if recorded {
			e.announce(c.ID, u)
		}
		return plain, detail, err
	}
	stop := func(qi int, err error, untouched bool) error {
		q := queue[qi]
		plain, detail, err := failed(qi, err, untouched)
		for _, rest := range queue[qi+1:] {
			e.step(c.ID, rest.index, StepSkipped, stepMessage(StepSkipped, rest.step, rest.name))
		}
		failAsked(0, qi)
		// A change's error stands on its own, so once there is more than
		// one server it says which, unless the message has already.
		if detail != "" && over > 1 {
			plain = q.name + ": " + plain
		}
		return e.fail(ctx, c, q.step.Ref, err, plain)
	}
	// interrupt leaves the change applying, as the control plane stops,
	// with the step it was at queued again: Resume plans it against the
	// server when the control plane starts again, and finds it done or not.
	interrupt := func(qi int) error {
		q := queue[qi]
		_, u := e.step(c.ID, q.index, StepQueued, stepMessage(StepQueued, q.step, q.name))
		if e.recordProgress(ctx, c.ID) {
			e.announce(c.ID, u)
		}
		e.logger.InfoContext(ctx, "stopped a change partway, as the control plane is stopping; it finishes when the control plane starts again",
			slog.String("change", c.ID))
		return ErrInterrupted
	}
	// A server planned from its last known state, because its agent wasn't
	// there or couldn't plan, runs none of those steps: Resume plans them
	// against the server once it can. A rollback waits for that; any other
	// change can't run without the server.
	planned, unplanned := map[string]bool{}, map[string]string{}
	for i := range plan.Servers {
		sp := &plan.Servers[i]
		planned[sp.Server] = !sp.Offline && sp.Unplanned == ""
		unplanned[sp.Server] = sp.Unplanned
	}
	pending := map[string]string{} // server ID → name
	cleanupFailures := map[string]string{}
	var waits []*Update
	// wait leaves a step of a rollback or a restart waiting for its server: to
	// reconnect, or, where it is connected and its agent couldn't plan, to
	// plan it.
	wait := func(q queued, couldntPlan string) {
		pending[q.server] = q.name
		msg := stepMessage(StepWaiting, q.step, q.name)
		if couldntPlan != "" {
			msg = fmt.Sprintf("Waiting for %s's agent, which couldn't plan this step: %s", q.name, couldntPlan)
		}
		if cutover {
			cleanupFailures[q.server] = cmp.Or(couldntPlan, msg)
		}
		_, u := e.step(c.ID, q.index, StepWaiting, msg)
		waits = append(waits, u)
	}
	// Each server's last step of a kind under the firewall's timer waits for the
	// change's confirmation there, so one confirmation covers all of that
	// server's steps (ADR 0052). A change to several servers waits on each in
	// turn, as its steps run server by server.
	lastAccess := map[string]int{}
	for qi, q := range queue {
		if e.guardsAccess(q.step.Ref.Kind) && q.step.Provider == nil {
			lastAccess[q.server] = qi
		}
	}
	done := map[at]bool{}
	// builtAt is when a step that builds or replaces an item ended on a server, in this
	// run: it passed its health check then, as the gate reads (ADR 0118).
	builtAt := map[at]time.Time{}
	// wave is the wave the run is in; deferred are the servers of the waves it
	// hasn't reached, as a wave before still waits on a server; failures are the
	// steps that failed in a change that goes on past them (ADR 0094).
	wave := 0
	deferred := map[string]bool{}
	var failures []wentOn
	// mu is held through each step but its call to the agent: a wave's servers wait on
	// their agents side by side (ADR 0094), and what the run keeps, its record
	// included, changes one step at a time, in the order the steps end.
	var mu sync.Mutex
	type outcome int
	const (
		goOn        outcome = iota // the step ended, or waits, and the run goes on
		stopHere                   // the step failed, and the change stops there
		interrupted                // the engine is stopping
	)
	type result struct {
		outcome   outcome
		err       error
		untouched bool
	}
	stopped := func(err error, untouched bool) result {
		return result{outcome: stopHere, err: err, untouched: untouched}
	}
	// runProvider takes a step at Cloudflare, which the control plane takes itself, not
	// the route's server, with mu held but for the call (ADR 0104).
	runProvider := func(qi int, q queued) result {
		it := byRef[q.step.Ref]
		_, u := e.step(c.ID, q.index, StepRunning, stepMessage(StepRunning, q.step, q.name))
		e.announce(c.ID, u)
		route, step := publishRouteOf(it, q.server), *q.step.Provider
		callCtx, called := e.calling(ctx)
		mu.Unlock()
		var said string
		var err error
		switch {
		case cloudKind(it.ref.Kind) && e.cloud != nil:
			edit := cloudEditOf(it, r.plan.Removes, r.plan.CloudResolve)
			err = e.cloud.ApplyCloud(callCtx, c, edit, step)
		case !cloudKind(it.ref.Kind) && e.publisher != nil:
			said, err = e.publisher.Apply(callCtx, c.ID, route, step)
		default:
			err = fault.New(ErrInvalid, "the provider for %s is unavailable", it.ref.Name)
		}
		mu.Lock()
		called()
		switch {
		case err == nil:
		case e.stoppedBy(err):
			return result{outcome: interrupted, err: interrupt(qi)}
		default:
			return stopped(err, true)
		}
		_, done := e.finished(c.ID, q.index, cmp.Or(said, stepMessage(StepDone, q.step, q.name)), q.step.Action)
		if e.recordProgress(ctx, c.ID) {
			e.announce(c.ID, done)
		}
		return result{}
	}
	// A gate never delays collecting an already dispatched reboot or
	// install. Both checks use the original review, even on a partial resume.
	checkAvailability := func(q queued) error {
		if reviewed.WaveRules == 0 || !onHostAlone(q.step) || !slices.Contains(disruptive, q.server) || q.step.Finishing ||
			q.index >= 0 && q.index < len(progress.Steps) && !progress.Steps[q.index].Started.IsZero() {
			return nil
		}
		gateCtx, cancel := e.calling(ctx)
		defer cancel()
		if err := e.dockerGate(gateCtx, reviewed, q.server); err != nil {
			return e.waitForAvailability(ctx, c.ID, q.index, err)
		}
		return nil
	}
	// runOne carries out one step, with mu held.
	runOne := func(qi int, q queued) result {
		if plan.SendCertificate != "" {
			_, u := e.finished(c.ID, q.index, "Certificate delivery approved", q.step.Action)
			if e.recordProgress(ctx, c.ID) {
				e.announce(c.ID, u)
			}
			return result{}
		}
		if q.step.Provider != nil {
			return runProvider(qi, q)
		}
		it := byRef[q.step.Ref]
		loss := plan.LossMove
		staleCopy := loss != nil && q.server == loss.Source && q.step.Ref == loss.Service && q.step.Action == resource.ActionDelete
		if it.ref.Kind == pgreplica.Kind {
			_, u := e.step(c.ID, q.index, StepRunning, stepMessage(StepRunning, q.step, q.name))
			e.announce(c.ID, u)
			callCtx, called := e.calling(ctx)
			mu.Unlock()
			said, err := e.takeReplicaStep(callCtx, it, q.server)
			mu.Lock()
			called()
			if err != nil {
				if e.stoppedBy(err) {
					return result{outcome: interrupted, err: interrupt(qi)}
				}
				if errors.Is(err, resource.ErrReplicaRelayDrainPending) {
					_, waiting := e.step(c.ID, q.index, StepWaiting, relayDrainStepMessage)
					if e.recordProgress(ctx, c.ID) {
						e.announce(c.ID, waiting)
					}
					e.scheduleApplyingRetry(c.ID, e.retryReplicaDrain)
					return result{outcome: interrupted, err: fault.New(ErrPending, "%w", err)}
				}
				if errors.Is(err, resource.ErrNotConnected) || errors.Is(err, resource.ErrLost) {
					wait(q, "")
					if r.asked.any(func(p *ResourcePlan) bool { return p.PromotesPostgres }) {
						if e.recordProgress(ctx, c.ID) {
							for _, waiting := range waits {
								e.announce(c.ID, waiting)
							}
						}
						return result{outcome: interrupted, err: reconnects([]string{q.name})}
					}
					return result{}
				}
				return stopped(err, false)
			}
			p, u := e.finished(c.ID, q.index, said, q.step.Action)
			placement := q.server
			if was := it.replicaRemoval(); was != nil {
				placement = was.GetServer()
			}
			if e.deployed(ctx, c.ID, it, placement, nil, p) {
				e.announce(c.ID, u)
			}
			done[at{q.server, it.ref}] = true
			return result{}
		}
		if it.replicaDeferred == q.server && e.postgresFenceReady != nil && !e.postgresFenceReady(ctx, it.replicaFence) {
			wait(q, "The old PostgreSQL primary has not been fenced yet")
			return result{}
		}
		// A reboot or an agent's upgrade asked already, which a resume plans again
		// while the server is still up, takes the server away: going is what it was
		// asked to do, so its step waits for the server to come back (ADR 0094).
		asked := it.waitsForServer() && q.index >= 0 && q.index < len(progress.Steps) &&
			progress.Steps[q.index].State == StepWaiting && !progress.Steps[q.index].Started.IsZero()
		agent, online := e.agents.Agent(q.server)
		if !online || agent == nil || !planned[q.server] {
			if cutover && online && unplanned[q.server] != "" {
				return stopped(errors.New(unplanned[q.server]), true)
			}
			if it.replicaDeferred == q.server {
				wait(q, "")
				return result{}
			}
			if (asked || q.step.DockerDaemon != nil) && !IsRollback(c) {
				wait(q, "")
				return result{}
			}
			// A drain takes what it moved off a server that's away once the server is
			// back: what replaces it runs already, and nothing rolls that back (ADR 0118).
			if q.step.Action == resource.ActionDelete && (slices.Contains(plan.Drains, q.server) || slices.Contains(plan.Defers, q.server)) && !IsRollback(c) {
				wait(q, "")
				return result{}
			}
			if IsRollback(c) {
				var couldntPlan string
				if online {
					couldntPlan = unplanned[q.server]
				}
				wait(q, couldntPlan)
				return result{}
			}
			if e.isStopping() {
				return result{outcome: interrupted, err: interrupt(qi)}
			}
			gone := fault.New(ErrOffline, "%s lost its connection before this step, so the step didn't run. Try again once its agent reconnects", q.name)
			if waves != nil && waves.KeepGoing {
				// A change that goes on past a failure goes on past a server that's
				// away too, and fails once each has had its turn (ADR 0094).
				_, _, _ = failed(qi, gone, true)
				failures = append(failures, wentOn{index: q.index, err: gone})
				return result{}
			}
			return stopped(gone, false)
		}
		// A step that backs up or restores one database alone needs an agent that does:
		// one from before, as one downgraded since the plan, takes the whole volume, and
		// a restore of that empties it for one app's database (ADR 0084).
		if (q.step.BackupFirst != nil && q.step.BackupFirst.One != "" || q.step.Restore != nil && q.step.Restore.OneDatabase != "") && !takesOne(agent) {
			return stopped(fault.New(ErrInvalid, "the agent on %s backs up and restores a whole volume, not one database alone, so this step didn't run, nor anything after it. Update the agent to the control plane's version, then try again", q.name), true)
		}
		if q.step.VolumeMove != nil && !movesVolumes(agent) {
			return stopped(fault.New(ErrInvalid, "the agent on %s can't move a volume's data into another, and would make the new one empty, so this step didn't run, nor anything after it. Update the agent to the control plane's version, then try again", q.name), true)
		}
		// A step never takes down a service's last healthy replica (ADR 0118). A
		// rollback puts back what ran, so it isn't held.
		if !IsRollback(c) {
			run := replicaRun{built: map[string]time.Time{}}
			for _, o := range queue {
				if o.step.Ref != q.step.Ref || o.server == q.server || o.backupOnly {
					continue
				}
				switch {
				case !builtAt[at{o.server, it.ref}].IsZero() && o.step.Action != resource.ActionDelete:
					run.built[o.server] = builtAt[at{o.server, it.ref}]
				case !done[at{o.server, it.ref}] && o.step.Action == resource.ActionDelete:
					run.goesLater = append(run.goesLater, o.server)
				}
			}
			// The wait lets the run's lock go, as a wave's other servers may end
			// meanwhile, and gives way to the engine stopping.
			mu.Unlock()
			gateCtx, ungate := e.calling(ctx)
			err := e.lastHealthy(gateCtx, it, q.server, q.step, run)
			ungate()
			mu.Lock()
			switch {
			case err != nil && e.stoppedBy(err):
				return result{outcome: interrupted, err: interrupt(qi)}
			case err != nil && staleCopy:
				wait(q, err.Error())
				return result{}
			case err != nil:
				return stopped(err, true)
			}
		}
		// Stage the live copy before withdrawing the replica from DNS and ingress.
		if m := plan.FleetMove; m != nil && !IsRollback(c) && q.step.Ref == m.Service &&
			q.server == m.Source && q.step.Action == resource.ActionDelete && !q.step.Finishing {
			_, u := e.step(c.ID, q.index, StepRunning, "Copying the volumes while the source service runs")
			if e.recordProgress(ctx, c.ID) {
				e.announce(c.ID, u)
			}
			mu.Unlock()
			copyCtx, done := e.calling(ctx)
			err := e.copyFleetVolumes(copyCtx, c.ID, m, false)
			done()
			mu.Lock()
			if err != nil {
				if e.stoppedBy(err) {
					return result{outcome: interrupted, err: interrupt(qi)}
				}
				return stopped(err, true)
			}
		}
		// Withdraw private DNS before waiting for ingress to drain the replica.
		// Both apply to rollback steps as well (ADRs 0120 and 0121).
		var releaseDNS func(bool)
		var err error
		if e.meshDNSDrain != nil && q.step.Ref.Kind == "service" &&
			(q.step.Action == resource.ActionDelete || q.step.Action == resource.ActionReplace) && !q.backupOnly {
			mu.Unlock()
			drainCtx, done := e.calling(ctx)
			releaseDNS, err = e.meshDNSDrain(drainCtx, q.step.Ref, q.server)
			done()
			mu.Lock()
		}
		var releaseReplica func(bool)
		if drain := e.drainFor(it, q.step); err == nil && drain != nil && !q.backupOnly {
			preserve := it.spec != nil && (q.step.Action == resource.ActionDelete || len(it.servers) > 1 || q.step.Rollout != nil && q.step.Rollout.Rolling)
			mu.Unlock()
			drainCtx, done := e.calling(ctx)
			releaseReplica, err = drain(drainCtx, it.ref, q.server, IsRollback(c), preserve)
			done()
			mu.Lock()
		}
		replicaStopped := false
		if releaseReplica != nil {
			defer func() { releaseReplica(replicaStopped) }()
		}
		if gateErr := checkAvailability(q); gateErr != nil {
			return result{outcome: interrupted, err: gateErr}
		}
		// A reboot's step finishing on the server's new boot keeps when it started,
		// so its time is the reboot's, from the call until the server was back. So does
		// one resumed on the boot it left, which asks the agent again and waits on, or
		// fails with what the reboot command said.
		finishingReboot := it.waitsForServer() && q.step.Finishing
		waitedReboot := asked
		if !finishingReboot && !waitedReboot {
			running := stepMessage(StepRunning, q.step, q.name)
			_, u := e.step(c.ID, q.index, StepRunning, running)
			e.announce(c.ID, u)
		}
		callCtx, called := e.calling(ctx)
		if m := plan.FleetMove; m != nil && IsRollback(c) && q.server == m.Target && q.step.Ref.Kind == volumeKind && q.step.Action == resource.ActionDelete {
			mu.Unlock()
			err := e.closeFleetVolume(callCtx, q.server, fleetTransferID(c.Reverts, q.step.Ref))
			mu.Lock()
			if err != nil {
				called()
				wait(q, couldntPlan(err))
				return result{}
			}
		}
		if m := plan.FleetMove; m != nil && !IsRollback(c) && q.step.Ref == m.Service &&
			q.server == m.Target && q.step.Action == resource.ActionCreate && !q.step.Finishing {
			_, u := e.step(c.ID, q.index, StepRunning, "The source stopped. Copying and verifying the final data before starting the target")
			if e.recordProgress(ctx, c.ID) {
				e.announce(c.ID, u)
			}
			mu.Unlock()
			err := e.copyFleetVolumes(callCtx, c.ID, m, true)
			mu.Lock()
			if err != nil {
				called()
				if e.stoppedBy(err) {
					return result{outcome: interrupted, err: interrupt(qi)}
				}
				return stopped(err, true)
			}
		}
		index := q.index
		callCtx = resource.WithActivities(callCtx, func(r resource.Activity) { e.progressed(c.ID, index, r) })
		var told resource.Outcome
		// Each backup the step takes, as it's taken: a step that dumps several
		// databases alone reports each (ADR 0084).
		var taken []resource.BackupTaken
		callCtx = resource.WithOutcome(callCtx, func(o resource.Outcome) {
			// The first note stands: that a pull failed says more than what came of it.
			told.Digest, told.Note, told.Untouched = cmp.Or(o.Digest, told.Digest), cmp.Or(told.Note, o.Note), told.Untouched || o.Untouched
			told.PreviewSeedResult = cmp.Or(o.PreviewSeedResult, told.PreviewSeedResult)
			told.LocalImageID = cmp.Or(o.LocalImageID, told.LocalImageID)
			told.Did = cmp.Or(o.Did, told.Did)
			if len(o.DockerReceipts) > 0 {
				e.dockerReceipts(c.ID, index, o.DockerReceipts)
			}
			if len(o.DockerImageReceipts) > 0 {
				e.dockerImageReceipts(c.ID, index, o.DockerImageReceipts)
			}
			told.Backup = cmp.Or(o.Backup, told.Backup)
			if b := o.Backup; b != nil && !slices.ContainsFunc(taken, func(t resource.BackupTaken) bool { return t.ID == b.ID }) {
				taken = append(taken, *b)
			}
			if o.Waits != nil {
				e.awaits(c.ID, index, *o.Waits)
			}
			if o.FirstStartRetry != nil && e.firstStartRetry(c.ID, index, *o.FirstStartRetry) {
				e.recordProgress(ctx, c.ID)
			}
			if o.Replacing {
				// It comes during the call, with the run's lock let go, while another
				// server's step may be finding the same image: the item's revision
				// changes under the lock, one step at a time.
				mu.Lock()
				e.pulledNewer(ctx, c.ID, items, it, q.server, o)
				mu.Unlock()
			}
		})
		// An agent's upgrade carries the control plane's install script with its call,
		// as the one the plan named by its SHA-256, and nowhere else (ADR 0094).
		if it.upgrade != nil && q.step.AgentUpgrade != nil {
			ask, err := e.upgradeAsk(*it.upgrade)
			if err != nil {
				called()
				return stopped(err, true)
			}
			callCtx = resource.WithAgentUpgrade(callCtx, ask)
		}
		last, guarded := lastAccess[q.server]
		callCtx = resource.WithDeploy(callCtx, resource.Deploy{ResourceID: it.id, Revision: it.rev, Change: c.ID, Rollback: IsRollback(c), Undoes: c.Reverts, LastAccess: guarded && last == qi})
		if m := plan.FleetMove; !cutover && m != nil && q.server == m.Target && !IsRollback(c) {
			switch {
			case q.step.Ref == m.Service:
				callCtx = resource.WithFleetCacheStage(callCtx, resource.FleetCacheStage{LinkNetworks: cacheStage.LinkNetworks})
			case slices.Contains(m.CacheUsers, q.step.Ref):
				callCtx = resource.WithFleetCacheStage(callCtx, resource.FleetCacheStage{Users: cacheStage.Users})
			}
		}
		// A restore into a new database or from a staged dump upload passes its
		// source through ctx, as the step's plan doesn't carry From or ImportID.
		if src := it.restoreOn(q.server); src != nil && (src.IntoNew() || src.ImportID != "") {
			callCtx = resource.WithRestore(callCtx, *src)
		}
		// The call to its agent is what a wave's servers wait on side by side. What
		// it's given is read first, as another server's step may change the item
		// once the lock is let go.
		step, desired := *q.step, it.desiredOn(q.server)
		var cacheUserService string
		if e.cacheReplicaACL != nil && step.Ref.Kind == database.UserKind {
			user, _ := desired.(*resourcev1.DatabaseUser)
			if user == nil {
				user, _ = it.currentOn(q.server).(*resourcev1.DatabaseUser)
			}
			cacheUserService = user.GetService()
		}
		if m := plan.FleetMove; !cutover && m != nil && q.server == m.Target && !IsRollback(c) &&
			step.Ref.Kind == network.Kind && step.Action == resource.ActionCreate &&
			slices.Contains(cacheStage.LinkNetworks, network.TargetOf(step.Ref).Name) {
			// The link network exists before the cache starts. Keep the member
			// out of the agent's desired network until cutover publishes it.
			staged := proto.CloneOf(desired.(*resourcev1.Network))
			staged.Members = slices.DeleteFunc(staged.Members, func(member *resourcev1.NetworkMember) bool {
				return member.GetEnvironment() == m.Service.Scope && member.GetService() == m.Service.Name
			})
			desired = staged
		}
		step.NeedsRunControl = step.NeedsRunControl || resource.RunIntent(it.currentOn(q.server)) != 0
		step.NeedsPauseControl = resource.RunIntent(it.currentOn(q.server)) == resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED
		if q.backupOnly {
			// A deletion's backup reads the volume as it is.
			desired = it.current
		}
		b, distribute := fleetBuilds[step.Ref]
		distribute = distribute && desired != nil &&
			(step.Action == resource.ActionCreate || step.Action == resource.ActionReplace || step.Action == resource.ActionUpdate)
		if distribute {
			delete(fleetBuilds, step.Ref)
		}
		mu.Unlock()
		if err == nil && !r.resumed {
			err = checkDockerLoggingTarget(callCtx, agent, it.dockerLoggingTarget, q.server)
		}
		if distribute && err == nil {
			err = e.startFleetBuild(callCtx, c.ID, it, b)
		}
		if distribute && err == nil {
			var expected string
			for _, transfer := range progress.FleetTransfers[it.id] {
				if transfer.Digest != "" {
					expected = transfer.Digest
					break
				}
			}
			svc := desired.(*resourcev1.Service)
			err = e.prepareFleetBuild(callCtx, b, svc, expected, func(server, state, digest string) {
				e.recordFleetTransfer(ctx, c.ID, it.id, server, state, digest)
				for _, d := range b.Targets {
					if d.Server == server {
						resource.Progress(callCtx, fmt.Sprintf("Image transfer to %s: %s", d.Name, state))
					}
				}
			})
		}
		if err == nil {
			src, _ := resource.RestoreOf(callCtx)
			if src.PreviewSeed != nil {
				svc, _ := desired.(*resourcev1.Service)
				src.PreviewSeedRetry = it.unfinished[q.server] != nil
				src, err = e.admitPreviewSeed(callCtx, plan.PreviewDeployGuard, step, svc, src)
				callCtx = resource.WithRestore(callCtx, src)
			}
			if err == nil {
				err = e.applyStep(callCtx, agent, q.server, step, desired)
			}
			if err == nil && src.PreviewSeed != nil {
				err = e.db.Update(ctx, func(tx *store.Tx) error {
					return tx.FinishPreviewSeed(ctx, c.ID, step.Ref.Name, cmp.Or(told.PreviewSeedResult, "restore_failed"))
				})
			}
			if err == nil && cacheUserService != "" {
				err = e.cacheReplicaACL(callCtx, step.Ref.Scope, cacheUserService)
			}
			if m := plan.FleetMove; err == nil && m != nil && len(m.CacheUsers) != 0 && IsRollback(c) &&
				q.server == m.Source && step.Ref == m.Service && step.Action != resource.ActionDelete {
				err = e.restoreFleetCacheAccounts(callCtx, c.ID, agent, m, items)
			}
		} else {
			told.Untouched = true
		}
		replicaStopped = err == nil
		if releaseDNS != nil {
			releaseDNS(replicaStopped)
		}
		mu.Lock()
		called()
		if (q.step.Unit != nil || q.step.Toolbox.Proto().GetOperation().GetService() != nil) && e.onUnit != nil {
			// However it went, the unit stands somewhere new: whoever watches its
			// server's system services reads them again now (ADR 0082).
			e.onUnit(q.server)
		}
		switch {
		case err == nil:
		case e.stoppedBy(err):
			return result{outcome: interrupted, err: interrupt(qi)}
		case staleCopy:
			// A failed removal must keep the returning server out of the fleet.
			wait(q, couldntPlan(err))
			return result{}
		case (IsRollback(c) || it.noRevision() || step.DockerDaemon != nil || step.Ref.Kind == "ssh.config") &&
			(errors.Is(err, resource.ErrNotConnected) || errors.Is(err, resource.ErrLost)):
			// The agent went away: the call never reached it, or it may
			// have run. Either way a rollback waits for the server, as for
			// one that isn't connected, and Resume plans the step against
			// it again, to find it done or not. So does a restart: nothing
			// follows one that fails, so nothing else would finish what the
			// agent was doing when it went, and its token means it can't
			// happen twice.
			wait(q, "")
			return result{}
		case (IsRollback(c) || it.restart != "") && errors.Is(err, resource.ErrUnfinished):
			// The agent didn't run it, as the step this follows is still going
			// there, and it says when that ends.
			wait(q, couldntPlan(err))
			return result{}
		case waves != nil && waves.KeepGoing:
			// It goes on to the next server, and fails once each has had its turn.
			// The step's failure is on its record; the change's is said once each server had its turn.
			_, _, _ = failed(qi, err, told.Untouched)
			failures = append(failures, wentOn{index: q.index, err: err})
			return result{}
		default:
			return stopped(err, told.Untouched)
		}
		if it.waitsForServer() && !finishingReboot {
			// The server goes down once the agent's answer is on its way: the step
			// waits for it to connect from its new boot, which Resume finds. An
			// agent's upgrade waits for it to connect at its new version.
			pending[q.server] = q.name
			_, u := e.step(c.ID, q.index, StepWaiting, stepMessage(StepWaiting, q.step, q.name))
			waits = append(waits, u)
			return result{}
		}
		if len(taken) > 0 && e.onBackup != nil {
			// A move's dump is a backup of the volume the data was on.
			volume, volumeID := it.ref, it.id
			if m := it.moveOn(q.server); m != nil {
				volume, volumeID = resource.Ref{Kind: volumeKind, Scope: it.ref.Scope, Name: m.From}, m.FromID
			}
			for _, b := range taken {
				one, link := it.backupOne, it.forLink
				if i := slices.IndexFunc(it.backupAlso[q.server], func(d resource.DatabaseDump) bool { return d.ID == b.ID }); i >= 0 {
					one = it.backupAlso[q.server][i].Database
					link = it.alsoFor[one]
				}
				e.onBackup(ctx, BackupStep{Change: c, Volume: volume, VolumeID: volumeID, Server: q.server, Taken: b, One: one, For: link})
			}
		}
		if step.BackupFirst != nil && slices.ContainsFunc(r.plan.Notes, func(n Note) bool {
			return n.Reason == "clickhouse_major_upgrade" && n.Ref.Scope == it.ref.Scope && len(n.Names) > 2 && n.Names[2] == it.ref.Name
		}) && !slices.ContainsFunc(taken, func(b resource.BackupTaken) bool {
			return b.ID == it.backups[q.server] && b.Method == resource.BackupDump && b.Database == "ClickHouse"
		}) {
			return stopped(fault.New(ErrInvalid, "The agent didn't complete a native ClickHouse backup, so the upgrade stopped before replacing the database. Update the agent or check the backup, then plan again"), false)
		}
		// Each database the step was to dump alone, the agent says it dumped alone: one
		// from before ignores what it's asked, and backs up the whole volume (ADR 0084).
		if q.step.BackupFirst != nil && it.backupOne != "" {
			want := map[string]string{it.backups[q.server]: it.backupOne}
			for _, d := range it.backupAlso[q.server] {
				want[d.ID] = d.Database
			}
			for _, id := range slices.Sorted(maps.Keys(want)) {
				if !slices.ContainsFunc(taken, func(b resource.BackupTaken) bool { return b.ID == id && b.One == want[id] }) {
					return stopped(fault.New(ErrInvalid, "the agent on %s backed up %s without saying it dumped %s alone, so it isn't kept as the app's, and nothing else in this change ran. Update the agent to the control plane's version, then try again",
						q.name, it.ref.Name, want[id]), false)
				}
			}
		}
		// A volume's backups on the server are the one's its data moved into, in its
		// environment, as soon as it has: undoing the move moves them back the same way
		// (ADR 0084, #572).
		// One that can't be filed so stops the change, which moves the data back, so
		// what's on record and where the data is never part (the review of #572, its N4).
		if q.step.VolumeMove != nil && it.moveFrom.Kind == volumeKind {
			if from := byRef[it.moveFrom]; from != nil {
				if err := e.refile(ctx, store.Refile{Server: q.server, FromVolume: from.id, ToVolume: it.id, ToEnvironment: it.ref.Scope}); err != nil {
					return stopped(fault.New(ErrInvalid, "moved the data of %s into %s, but can't file its backups under it, so the change stopped: %v. Try again", it.moveFrom.Name, it.ref.Name, err), false)
				}
			}
		}
		if q.backupOnly {
			// The deletion it comes before finishes the step.
			return result{}
		}
		move := step.SSHPortMove
		if move == nil && step.Ref.Kind == "ssh.config" && step.Finishing && !step.NeverBegan {
			if reviewed, err := r.asked.whole(); err == nil {
				if was := reviewed.step(q.server, step.Ref); was != nil {
					move = was.SSHPortMove
				}
			}
		}
		if err := e.keepSSHRulePorts(ctx, c, q.server, move); err != nil {
			e.logger.ErrorContext(ctx, "can't record the kept SSH port in the firewall rules", "change", c.ID, "error", err)
			pending[q.server] = q.name
			_, u := e.step(c.ID, q.index, StepWaiting, "SSH was kept. Waiting to record the firewall rule ports in the control plane.")
			waits = append(waits, u)
			return result{}
		}
		did := q.step.Action
		if told.Did != nil {
			did = *told.Did
		}
		said := cmp.Or(told.Note, stepMessage(StepDone, q.step, q.name))
		if q.step.NeverBegan {
			did, said = resource.ActionNone, alreadyHasIt
		}
		p, u := e.finished(c.ID, q.index, said, did)
		completedCutover := !IsRollback(c) && plan.FleetMove != nil && q.server == plan.FleetMove.Target &&
			q.step.Ref == plan.FleetMove.Service && q.step.Action == resource.ActionCreate
		image := resource.Image{Digest: told.Digest, ID: told.LocalImageID}
		images[at{q.server, it.ref}] = image
		if m := plan.FleetMove; completedCutover && len(m.CacheUsers) != 0 {
			if err := e.stageFleetCache(ctx, c.ID, it, q.server, p, image); err != nil {
				e.logger.WarnContext(ctx, "can't record the staged cache", "change", c.ID, "error", err)
				return result{outcome: interrupted, err: ErrInterrupted}
			}
			e.announce(c.ID, u)
			done[at{q.server, it.ref}] = true
			return result{}
		}
		if e.deployedImage(ctx, c.ID, it, q.server, nil, p, image) {
			e.announce(c.ID, u)
		} else if completedCutover {
			// The service is healthy. Stop here until the cutover can be saved.
			return result{outcome: interrupted, err: ErrInterrupted}
		}
		cutover = cutover || completedCutover
		done[at{q.server, it.ref}] = true
		if q.step.Action != resource.ActionDelete {
			builtAt[at{q.server, it.ref}] = e.now()
		}
		return result{}
	}
	// sideBySide runs a wave's steps, from and up to to in the queue, each server's in
	// its order and the servers side by side, with mu held as it starts and ends. A
	// step that fails, with the change not going on past one, lets the steps under
	// way end and starts no other: those are skipped, as every step after it is.
	sideBySide := func(from, to int) error {
		var servers []string
		byServer := map[string][]int{}
		for i := from; i < to; i++ {
			s := queue[i].server
			if _, ok := byServer[s]; !ok {
				servers = append(servers, s)
			}
			byServer[s] = append(byServer[s], i)
		}
		started, requeued := map[int]bool{}, map[int]bool{}
		var first *struct {
			qi            int
			err           error
			plain, detail string
		}
		var stopping error
		var wg sync.WaitGroup
		// So many calls at once at most: each carries what its step asks, as an
		// upgrade's install script does, and a batch may hold a thousand servers.
		calls := make(chan struct{}, sideBySideCalls)
		mu.Unlock()
		for _, s := range servers {
			wg.Go(func() {
				calls <- struct{}{}
				defer func() { <-calls }()
				for _, qi := range byServer[s] {
					mu.Lock()
					if first != nil || stopping != nil {
						mu.Unlock()
						return
					}
					if e.isStopping() {
						stopping = interrupt(qi)
						mu.Unlock()
						return
					}
					started[qi] = true
					r := runOne(qi, queue[qi])
					switch r.outcome {
					case stopHere:
						plain, detail, err := failed(qi, r.err, r.untouched)
						if first == nil {
							first = &struct {
								qi            int
								err           error
								plain, detail string
							}{qi, err, plain, detail}
						}
					case interrupted:
						requeued[qi] = true
						if stopping == nil {
							stopping = r.err
						}
					case goOn:
					}
					mu.Unlock()
					if r.outcome != goOn {
						return
					}
				}
			})
		}
		wg.Wait()
		mu.Lock()
		if first == nil {
			return stopping
		}
		// A failure stands though the engine is stopping: what was under way beside it
		// and ran no further goes unrun with the rest, and the change fails now, rather
		// than be resumed to run the waves after it.
		for i := from; i < len(queue); i++ {
			if !started[i] || requeued[i] {
				e.step(c.ID, queue[i].index, StepSkipped, stepMessage(StepSkipped, queue[i].step, queue[i].name))
			}
		}
		failAsked(from, to)
		q := queue[first.qi]
		plain := first.plain
		if first.detail != "" && over > 1 {
			plain = q.name + ": " + plain
		}
		return e.fail(ctx, c, q.step.Ref, first.err, plain)
	}
	mu.Lock()
	defer mu.Unlock()
	interruptCacheGate := func(qi int) error {
		if qi == len(queue) {
			return ErrInterrupted
		}
		return interrupt(qi)
	}
	finishCacheCutover := func(qi int) error {
		m := plan.FleetMove
		if m == nil || len(m.CacheUsers) == 0 || IsRollback(c) || cacheLinksAttempted {
			return nil
		}
		if !cutover {
			mu.Unlock()
			callCtx, called := e.calling(ctx)
			if e.meshWake != nil {
				e.meshWake()
			}
			err := e.checkFleetCache(callCtx, m, func(ref resource.Ref) *resourcev1.DatabaseUser {
				if it := byRef[ref]; it != nil {
					u, _ := it.spec.(*resourcev1.DatabaseUser)
					return u
				}
				return nil
			})
			called()
			mu.Lock()
			if err != nil {
				if e.stoppedBy(err) {
					return interruptCacheGate(qi)
				}
				e.failed(c.ID, progress.index(m.Target, byRef[m.Service].id), err)
				for _, rest := range queue[qi:] {
					e.step(c.ID, rest.index, StepSkipped, stepMessage(StepSkipped, rest.step, rest.name))
				}
				return e.fail(ctx, c, m.Service, err, err.Error())
			}
			p := e.progress(c.ID)
			p.FleetCacheCutover = true
			if !e.deployed(ctx, c.ID, byRef[m.Service], m.Target, nil, p) {
				return ErrInterrupted
			}
			e.track(c.ID, *p)
			if e.meshWake != nil {
				e.meshWake()
			}
			cutover = true
		}
		mu.Unlock()
		callCtx, called := e.calling(ctx)
		err := e.publishLocalCacheNetworks(callCtx, c.ID, m)
		called()
		mu.Lock()
		if err != nil {
			if e.stoppedBy(err) {
				return interruptCacheGate(qi)
			}
			name := m.Target
			for _, server := range plan.Servers {
				if server.Server == m.Target {
					name = server.Name
				}
			}
			why := couldntPlan(err)
			pending[m.Target] = name
			cleanupFailures[m.Target] = "publishing the local cache link: " + why
			cacheLinkWait = fmt.Sprintf("Waiting to publish the cache link on %s: %s. Dockwell will retry it.", name, why)
		}
		cacheLinksAttempted = true
		return nil
	}

	drainRecorded := false
	gatedAt := ""
	recordUnchanged := func(hosts bool) {
		// Where a revision needed no step, the server already has it. So does one a
		// pull found nothing newer on, where another server's pull made a revision
		// after that step had gone on record under the one before.
		for i := range items {
			it := &items[i]
			if it.dockerUpgrade != nil || it.sshKeys != nil || (it.ref.Kind == host.Kind) != hosts {
				continue
			}
			for _, s := range it.servers {
				if it.recoveryTargets != nil && !slices.Contains(it.recoveryTargets, s) {
					continue
				}
				_, waits := pending[s]
				if waits || deferred[s] || slices.Contains(it.gone, s) {
					continue
				}
				if !done[at{s, it.ref}] || it.pull && it.rev != it.base {
					e.deployedImage(ctx, c.ID, it, s, nil, nil, images[at{s, it.ref}])
				}
			}
		}
	}

	for qi := 0; qi < len(queue); {
		q := queue[qi]
		if cloudStepOrder(q.step, false) > 0 && len(pending) != 0 {
			break
		}
		if e.isStopping() {
			return interrupt(qi)
		}
		if onHostAlone(q.step) && len(plan.Drains) > 0 && len(pending) > 0 {
			for _, rest := range queue[qi:] {
				deferred[rest.server] = true
			}
			break
		}
		// A reboot or a Docker upgrade that drains replacement first waits, before
		// any server restarts, until each source has come off through the fleet
		// guard. It stays applying, and the worker that takes the sources
		// off resumes it (ADR 0147).
		if onHostAlone(q.step) && len(plan.Replaces) > 0 && !IsRollback(c) {
			why, err := e.replacementsWait(ctx, c.ID, plan.Replaces)
			if err != nil {
				return err
			}
			if why == "" {
				e.ungate(c.ID)
			} else {
				_, u := e.step(c.ID, q.index, StepWaiting, why)
				waits = append(waits, u)
				for _, rest := range queue[qi:] {
					deferred[rest.server] = true
				}
				gatedAt = q.name
				break
			}
		}
		// A host gate can suspend this run before the post-loop bookkeeping.
		// The drain is complete here, including replicas that needed no step.
		if !drainRecorded && plan.WaveRules != 0 && len(plan.Drains) > 0 && onHostAlone(q.step) {
			recordUnchanged(false)
			drainRecorded = true
		}
		if q.step.DockerUpgrade != nil {
			break
		}
		if w := waveOf(q); w > wave {
			// The next wave starts once each server of the waves before is done:
			// one that still waits, as a reboot does for its server, holds it, and
			// the server's reconnect resumes the change from here.
			if slices.ContainsFunc(slices.Collect(maps.Keys(pending)), func(s string) bool { return waves.waveOf(s) < w }) {
				for _, rest := range queue[qi:] {
					deferred[rest.server] = true
				}
				break
			}
			// And once the pause after the wave before has passed, as the steps' record
			// says when it ended, so a run that resumes, as after the control plane
			// starts again, keeps the time: the plan numbers the waves, not the run.
			if ended := waves.endedBefore(w, e.progress(c.ID)); waves.Pause > 0 && !ended.IsZero() {
				if until := ended.Add(waves.Pause); until.After(e.now()) {
					// A length of time from when the wave before ended, which reads the same in every
					// time zone and stays true however late it's read: a clock time would be the
					// control plane's zone, not the reader's (#1206 audit's review, H1).
					_, u := e.step(c.ID, q.index, StepWaiting, fmt.Sprintf("Wave %d starts %s after wave %d ends", w, human.Duration(waves.Pause), w-1))
					if e.recordProgress(ctx, c.ID) {
						e.announce(c.ID, u)
					}
					if !e.pauseUntil(ctx, until) {
						return interrupt(qi)
					}
				}
			}
			wave = w
			for i := qi; i < len(queue) && waveOf(queue[i]) == wave; i++ {
				if err := checkAvailability(queue[i]); err != nil {
					return err
				}
			}
		}
		// A wave's servers go side by side when every step of it is on a host alone;
		// any other step goes on its own, in the queue's order, as something on one
		// server may need another's first, as a move or a link does. Taking something
		// off a server never goes side by side either.
		end := waveGroup(len(queue), qi, wave, func(i int) int { return waveOf(queue[i]) })
		if plan.FleetMove == nil && end-qi > 1 && slices.ContainsFunc(queue[qi+1:end], func(o queued) bool { return o.server != q.server }) &&
			!slices.ContainsFunc(queue[qi:end], func(o queued) bool { return !onHostAlone(o.step) || o.step.Action == resource.ActionDelete }) {
			if err := sideBySide(qi, end); err != nil {
				return err
			}
			qi = end
			continue
		}
		for ; qi < end; qi++ {
			if m := plan.FleetMove; m != nil && fleetMoveOrder(m, IsRollback(c), queue[qi].server, queue[qi].step) >= 4 {
				if err := finishCacheCutover(qi); err != nil {
					return err
				}
			}
			if cacheLinkWait != "" && queue[qi].server == plan.FleetMove.Target {
				_, u := e.step(c.ID, queue[qi].index, StepWaiting, cacheLinkWait)
				waits = append(waits, u)
				continue
			}
			switch r := runOne(qi, queue[qi]); r.outcome {
			case stopHere:
				if !cutover {
					return stop(qi, r.err, r.untouched)
				}
				q := queue[qi]
				pending[q.server] = q.name
				why := couldntPlan(r.err)
				cleanupFailures[q.server] = fmt.Sprintf("%s %s: %s", q.step.Action, q.step.Ref.Name, why)
				message := fmt.Sprintf("Cleanup on %s failed: %s. Dockwell will retry it.", q.name, why)
				if _, online := e.agents.Agent(q.server); !online {
					message = "Cleanup waits for " + q.name + " to reconnect."
				}
				_, u := e.step(c.ID, q.index, StepWaiting, message)
				waits = append(waits, u)
			case interrupted:
				return r.err
			case goOn:
			}
			if m := plan.FleetMove; m != nil && IsRollback(c) && queue[qi].server == m.Target &&
				queue[qi].step.Ref == m.Service && pending[m.Target] != "" {
				for _, rest := range queue[qi+1:] {
					deferred[rest.server] = true
				}
				qi = len(queue)
				break
			}
			if qi+1 < end && e.isStopping() {
				return interrupt(qi + 1)
			}
		}
	}
	if err := finishCacheCutover(len(queue)); err != nil {
		return err
	}
	if !drainRecorded {
		recordUnchanged(false)
	}
	recordUnchanged(true)
	if len(pending) == 0 {
		for i := range items {
			it := &items[i]
			if it.replicaRetired != "" && !e.deployed(ctx, c.ID, it, it.replicaRetired, nil, nil) {
				return errors.New("could not record the retired PostgreSQL placement")
			}
		}
	}
	if move := plan.LossMove; move != nil && (len(pending) == 0 || len(pending) == 1 && pending[move.Source] != "") {
		if err := e.recordLossAlert(ctx, move, c.ID, true); err != nil {
			e.logger.WarnContext(ctx, "could not record fleet loss alert", "error", err)
		}
	}
	if gatedAt != "" && len(pending) == 0 {
		e.pmu.Lock()
		if e.gated == nil {
			e.gated = map[string]bool{}
		}
		e.gated[c.ID] = true
		e.pmu.Unlock()
		if e.recordProgress(ctx, c.ID) {
			for _, u := range waits {
				e.announce(c.ID, u)
			}
		}
		e.logger.InfoContext(ctx, "a change waits for a replacement to serve before its server restarts", slog.String("change", c.ID), slog.String("server", gatedAt))
		return fault.New(ErrPending, "%s restarts once each replacement serves and its replica there comes off", gatedAt)
	}
	if len(pending) > 0 {
		if cutover {
			if err := e.recordMoveCleanup(ctx, c, plan.FleetMove, pending, cleanupFailures); err != nil {
				e.logger.WarnContext(ctx, "can't record move cleanup alert", "error", err)
			}
		}
		var names []string
		back := false
		for _, s := range slices.Sorted(maps.Keys(pending)) {
			names = append(names, pending[s])
			_, online := e.agents.Agent(s)
			back = back || online
		}
		if cutover {
			e.logger.WarnContext(ctx, "a fleet move waits for cleanup", slog.String("change", c.ID), slog.Any("servers", names))
		} else {
			e.logger.WarnContext(ctx, "a change waits for servers to reconnect", slog.String("change", c.ID), slog.Any("servers", names))
		}
		if e.recordProgress(ctx, c.ID) {
			for _, u := range waits {
				e.announce(c.ID, u)
			}
		}
		if cutover && back {
			e.scheduleFleetCleanup(c.ID)
			return fault.New(ErrPending, "the service moved and Dockwell will retry cleanup")
		}
		// A server it waits for may be back already: it reconnected before
		// the rollback was on record for that connection's Resume to find,
		// or it was only planned from its last known state. Resume again
		// once this run lets go, so the rollback isn't left waiting for a
		// connection that already came. Only a first run asks. A resumed
		// one was planned against every server, so a step of it that waits
		// lost its server since, and the server's reconnect resumes it;
		// asking would only send Resume round again, getting nowhere.
		if back && !r.resumed && !cutover {
			e.resumeAfter(c.ID)
		}
		return reconnects(names)
	}
	if reviewed.HasDockerUpgrade() {
		return e.runDocker(ctx, c, reviewed)
	}
	// Each server had its turn: a change that went on past a failure fails, naming
	// each server that did, in this run or one before it, as a resume runs only what's
	// left (ADR 0094).
	if waves != nil {
		if err := e.failGoneOn(ctx, c, failures); err != nil {
			return err
		}
	}
	if m := plan.FleetMove; m != nil && IsRollback(c) {
		e.releaseFleetPartials(ctx, c.Reverts, m)
	}
	// As the change is applied, the backups of a volume it moved, on any server, of
	// a link it moved, or by a policy it moved, are the moved one's (ADR 0084); and
	// a removal's last act is the server leaving the fleet (ADR 0090).
	then := func(tx *store.RevisionTx) error {
		if recovery := promotionRecoveryIn(r.asked); recovery != nil {
			if err := e.completePromotionRecovery(ctx, tx, recovery, c.ID); err != nil {
				return err
			}
		}
		if plan.FleetMove != nil && !IsRollback(c) {
			if err := resolveFleetAlerts(ctx, tx.Tx, store.FleetMoveAlertRule, c.ID, e.now()); err != nil {
				return err
			}
		}
		// A build setting that names a server by its ID now, or none, or a project or
		// an app deleted, has no build server gone (ADR 0128).
		if err := resolveBuildersGone(ctx, tx.Tx, items, e.now()); err != nil {
			return err
		}
		for i := range items {
			it := &items[i]
			from := byRef[it.moveFrom]
			if from == nil || it.moveFrom.Kind != it.ref.Kind {
				continue
			}
			var r store.Refile
			switch it.ref.Kind {
			case volumeKind:
				// What's on record of it on servers it didn't move on is the app's
				// history too (the review of #572, its N3).
				r = store.Refile{FromVolume: from.id, ToVolume: it.id, ToEnvironment: it.ref.Scope}
			case linkKind:
				r = store.Refile{FromLink: from.id, ToLink: it.id}
			case policyKind:
				r = store.Refile{FromPolicy: from.id, ToPolicy: it.id}
			default:
				continue
			}
			if _, err := tx.RefileBackups(ctx, r); err != nil {
				return err
			}
		}
		if rm := r.plan.Removes; rm != nil && !rm.Compromised {
			return e.revoke(ctx, tx.Tx, c, rm.Server, false)
		}
		return nil
	}
	var pendingCredResources []string
	if !IsRollback(c) {
		credentials := plan.PreviewStripCredentials
		if plan.PreviewTeardownInfo != nil {
			credentials = plan.PreviewTeardownInfo.RevokeCredentials
		}
		for _, rc := range credentials {
			if rerr := e.revokePreviewCredential(ctx, rc); rerr != nil {
				e.logger.WarnContext(ctx, "could not revoke preview integration credential; will retry automatically", "connection", rc.ConnectionName, "error", rerr)
				pendingCredResources = append(pendingCredResources, rc.ResourceID)
			}
		}
	}
	thenWithRevoke := func(tx *store.RevisionTx) error {
		if err := then(tx); err != nil {
			return err
		}
		for _, resID := range pendingCredResources {
			if err := tx.MarkPreviewCredentialPending(ctx, resID); err != nil {
				return err
			}
		}
		if len(pendingCredResources) > 0 && plan.PreviewTeardownInfo != nil {
			if prev, gerr := tx.GetPreviewByEnvironment(ctx, plan.PreviewTeardownInfo.EnvironmentID); gerr == nil {
				const msg = "Preview closed, but Dockwell could not revoke its preview credentials yet. Dockwell retries automatically."
				if serr := tx.SetPreviewWaitingReason(ctx, prev.ID, "credential_revoke_failed", msg); serr != nil {
					return serr
				}
			}
		}
		return nil
	}
	if err := e.finishWith(ctx, c, store.ChangeApplied, "", "change.applied", e.progress(c.ID), r.plan.Removes, thenWithRevoke); err != nil {
		return err
	}
	if !IsRollback(c) && e.onSourceProtected != nil {
		for _, envID := range newlyProtectedEnvironments(items) {
			e.onSourceProtected(ctx, envID)
		}
	}
	if rm := r.plan.Removes; rm != nil && !rm.Compromised {
		e.removed(rm.Server)
	}
	// A scale-up can change the delivery policy while the first replica
	// keeps running. Send its new desired state without touching Docker.
	for i := range items {
		it := &items[i]
		was, _ := it.current.(*resourcev1.Service)
		svc, _ := it.spec.(*resourcev1.Service)
		if was.GetBuild().GetDistributed() || !svc.GetBuild().GetDistributed() || was.GetApp().GetImage() != svc.GetApp().GetImage() {
			continue
		}
		for _, server := range it.placed {
			if done[at{server, it.ref}] || !slices.Contains(it.servers, server) {
				continue
			}
			agent, online := e.agents.Agent(server)
			if keeper, ok := agent.(Rememberer); online && ok {
				remember, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
				_, err := keeper.Remember(remember, it.ref, svc, it.rev, c.ID, images[at{server, it.ref}].Digest)
				cancel()
				if err != nil {
					e.logger.WarnContext(ctx, "could not update the replica's desired build policy", "server", server, "error", err)
				}
			}
		}
	}
	if committer, ok := e.publisher.(PublishCommitter); ok {
		var committed []PublishRoute
		for i := range items {
			it := &items[i]
			if it.ref.Kind != routeKind {
				continue
			}
			pr := publishRouteOf(it, "")
			if pr.Before.GetPublish() == nil && pr.After.GetPublish() == nil {
				continue
			}
			committed = append(committed, pr)
		}
		if len(committed) > 0 {
			committer.Committed(context.WithoutCancel(ctx), c.ID, committed)
		}
	}
	e.published(c.ID, store.ChangeApplied)
	return nil
}

// sideBySideCalls is how many servers of a wave are called at once at most.
const sideBySideCalls = 32

// waveGroup is where the group of the queue's steps from i ends, of n: with the
// steps after it of the same wave, while that's the wave under way, or i alone. A
// step of a wave before, as a delete, which goes after every wave's builds, goes
// alone.
func waveGroup(n, i, wave int, waveAt func(int) int) int {
	end := i + 1
	if own := waveAt(i); own == 0 || own != wave {
		return end
	}
	for end < n && waveAt(end) == wave {
		end++
	}
	return end
}

// onHostAlone reports a step on its server's host alone: an install, a reboot, a
// unit's action or an agent's upgrade, which is all a fleet action plans. Only such
// steps go side by side (ADR 0094).
func onHostAlone(s *resource.Step) bool {
	return s.Install != nil || s.Reboot != nil || s.Unit != nil || s.AgentUpgrade != nil || s.DockerUpgrade != nil || s.SSHKeys != nil
}

// refile files backups as r says, once a step has moved what they're of.
func (e *Engine) refile(ctx context.Context, r store.Refile) error {
	return e.db.Update(ctx, func(tx *store.Tx) error {
		_, err := tx.RefileBackups(ctx, r)
		return err
	})
}

// pulledNewer puts a newer image a pull found on record, before anything is
// replaced with it: a revision of the same spec, with its digest, so what ran
// before stays what a rollback can go back to, a failed replace included. A pull
// that finds nothing newer never comes here, so it makes no revision. A record
// that can't be written is logged, not fatal: the step goes on either way.
func (e *Engine) pulledNewer(ctx context.Context, changeID string, items []item, it *item, server string, o resource.Outcome) {
	now := e.now()
	rev := it.rev
	e.mu.Lock()
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if o.Previous != "" {
			if err := tx.SetDeploymentDigest(ctx, it.id, it.base, server, o.Previous, true); err != nil {
				return err
			}
		}
		if rev == it.base {
			number := it.base + 1
			spec, err := e.stored(ctx, tx.Tx, it, store.InRevision(it.id, string(it.ref.Kind), number))
			if err != nil {
				return err
			}
			source, err := e.composeSource(ctx, tx.Tx, it, number)
			if err != nil {
				return err
			}
			// The same spec on the same servers, with the digest a pull found: it
			// changes nothing the fleet guard reads.
			made, err := writeRevision(ctx, keepsServing(tx), store.NewRevision{
				Kind: string(it.ref.Kind), Scope: it.ref.Scope, Name: it.ref.Name, ID: it.id, Number: number,
				Spec: spec, ComposeSource: source, Change: changeID, Position: slices.IndexFunc(items, func(o item) bool { return o.id == it.id }), At: now, Uses: storeUses(e.usesOf(it, it.spec)),
			}, true, it.servers, now)
			if err != nil {
				return err
			}
			rev = made.Revision
		}
		return tx.SetDeploymentDigest(ctx, it.id, rev, server, o.Digest, false)
	})
	e.mu.Unlock()
	if err != nil {
		e.logger.WarnContext(ctx, "can't record the newer image a pull found", slog.String("resource", it.ref.String()), slog.String("server", server),
			slog.String("error", err.Error()))
		return
	}
	it.rev = rev
}

// stepFailure puts a step's time running out in plain words: all a server
// said is that its agent didn't answer in time.
func stepFailure(server string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return resource.Plainly(fmt.Sprintf("%s's agent didn't finish this step in time, so Dockwell stopped waiting. It may still finish there. Check %s, then try again.", server, server), err)
	}
	return err
}

// deployed records how a step went on a server: the revision is live
// there, or failed; or, where the step took it off the server, what it
// had there is superseded. It records the change's progress with it. A
// record that can't be written is logged, not fatal: the step itself
// happened, and Drift reads the servers, not this. It reports whether the
// record was written.
func (e *Engine) deployed(ctx context.Context, changeID string, it *item, server string, failed error, progress *Progress) bool {
	return e.deployedImage(ctx, changeID, it, server, failed, progress, resource.Image{})
}

// deployedImage is deployed, with what image it ran, as its registry knows it.
func (e *Engine) deployedImage(ctx context.Context, changeID string, it *item, server string, failed error, progress *Progress, image resource.Image) bool {
	now := e.now()
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := writeProgress(ctx, tx, changeID, progress, now); err != nil {
			return err
		}
		if it.signInRepairServer != "" {
			return nil // Repairing the verifier does not deploy the route.
		}
		switch {
		case failed != nil && it.noRevision():
			// A restart that failed leaves the revision where it was: it isn't
			// the revision's deployment that failed. So does a restore.
			return nil
		case failed != nil && slices.Contains(it.servers, server):
			plain, _ := resource.Explain(failed)
			return tx.SetDeploymentState(ctx, store.Deployment{
				ResourceID: it.id, Revision: it.rev, Server: server, State: store.DeploymentFailed, Error: plain, UpdatedAt: now,
			})
		case failed != nil:
			return nil //nolint:nilerr // a failed step off a server leaves its deployment as it was
		case slices.Contains(it.servers, server):
			return tx.SetDeploymentState(ctx, store.Deployment{ResourceID: it.id, Revision: it.rev, Server: server, State: store.DeploymentLive, Digest: image.Digest, LocalImageID: image.ID, UpdatedAt: now})
		default:
			return tx.Supersede(ctx, it.id, server, it.rev+1, now)
		}
	})
	if err != nil {
		e.logger.WarnContext(ctx, "can't record a deployment", slog.String("resource", it.ref.String()), slog.String("server", server),
			slog.String("error", err.Error()))
	}
	return err == nil
}

// recordProgress writes the live progress of a change running here,
// logging a failure: the steps happened either way. It reports whether the
// progress was written.
func (e *Engine) recordProgress(ctx context.Context, changeID string) bool {
	p := e.progress(changeID)
	if p == nil {
		return false
	}
	now := e.now()
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error { return writeProgress(ctx, tx, changeID, p, now) })
	if err != nil {
		e.logger.WarnContext(ctx, "can't record a change's progress", slog.String("change", changeID), slog.String("error", err.Error()))
	}
	return err == nil
}

// writeProgress records a change's progress in tx and commits any step-level
// first-start retry audit events idempotently inside the same revision
// transaction; nil leaves it as it is.
func writeProgress(ctx context.Context, tx *store.RevisionTx, changeID string, p *Progress, now time.Time) error {
	if p == nil {
		return nil
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	if err := tx.SetChangeProgress(ctx, changeID, b); err != nil {
		return err
	}
	for i := range p.Steps {
		s := &p.Steps[i]
		if s.ResourceID == "" || len(s.FirstStartRetries) == 0 {
			continue
		}
		for _, r := range s.FirstStartRetries {
			if r.Attempt <= 0 {
				continue
			}
			detail, err := json.Marshal(FirstStartRetryEvent{
				ChangeID: changeID,
				Step:     i,
				ExitCode: r.ExitCode,
				Attempt:  r.Attempt,
			})
			if err != nil {
				return err
			}
			eventID := id.At(id.Event, time.Time{}, fmt.Sprintf("first_start_retry\x00%s\x00%d\x00%s\x00%d", changeID, i, s.Server, r.Attempt))
			if _, err := tx.RecordEventOnce(ctx, store.Event{
				ID:      eventID,
				At:      now,
				Actor:   SystemActor,
				Action:  ActionFirstStartRetried,
				Subject: s.ResourceID,
				Target:  s.Server,
				Surface: ViaAutomatic,
				Detail:  string(detail),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func serversOf(p *Plan) []string {
	out := make([]string, len(p.Servers))
	for i := range p.Servers {
		out[i] = p.Servers[i].Server
	}
	return out
}

// Resume finishes every change left applying: by a control plane that
// stopped partway, or by a rollback waiting for a server. Each resource is
// planned again against its servers, toward the revision the change
// committed, and the steps that remain run as in Apply. A change waits
// while any server it touches is offline, and skips resources a later
// change has moved on. A change already running here is left to finish.
// Call it on start and whenever a server reconnects.
//
// No wakeup is lost: when Resume skips a change because it is running
// here, or because another change holds its resources, Resume runs again
// once that change lets go. Only that change wakes it, so Resume doesn't go
// round while it waits. A rollback whose first run ends waiting for a
// server that is connected by then wakes it too.
func (e *Engine) Resume(ctx context.Context) error {
	if !e.enter() {
		return nil // stopping: the next start resumes
	}
	defer e.exit()
	return e.resume(ctx)
}

func (e *Engine) resume(ctx context.Context) error {
	var ids []string
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		ids, err = tx.ChangesIn(ctx, store.ChangeApplying)
		return err
	}); err != nil {
		return err
	}
	return e.resumeChanges(ctx, ids, true)
}

func (e *Engine) resumeChanges(ctx context.Context, ids []string, wakeOthers bool) error {
	var errs []error
	for _, changeID := range ids {
		if e.isStopping() {
			break
		}
		r, err := e.prepareResume(ctx, changeID, wakeOthers)
		if err == nil && r != nil {
			err = e.run(context.WithoutCancel(ctx), r)
		}
		if err != nil && !errors.Is(err, ErrPending) && !errors.Is(err, ErrInterrupted) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// prepareResume plans what remains of a change left applying, and holds
// it as running here. It returns nil when the change is held here already,
// or no longer applying, and ErrPending while a server it touches is
// offline or another change holds one of its resources.
func (e *Engine) prepareResume(ctx context.Context, changeID string, wakeOthers bool) (*committed, error) {
	// Holding the change before reading it means a run of it that ended
	// meanwhile has recorded how it ended by the time it is read.
	own := e.own
	if wakeOthers {
		own = e.ownOrResumeLater
	}
	if !own(changeID) {
		return nil, nil
	}
	var c store.Change
	var planned *planRead
	var items []item
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		if c, err = tx.GetChange(ctx, changeID); err != nil {
			return err
		}
		if c.State != store.ChangeApplying {
			return nil // it finished meanwhile
		}
		planned = readPlan(c)
		for i := range c.Items {
			ci := &c.Items[i]
			ref := resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			if it.spec = it.current; it.current != nil {
				if it.encoded, err = resource.Encode(it.current); err != nil {
					return err
				}
			}
			if repair := signInRepairIn(planned, ref); repair != nil {
				// The plan references the already-applied revision. With no spec
				// to replay, an older control plane skips the item on resume.
				server := repair.SignInRepairServer
				if it.id == ci.ResourceID && it.base == ci.BaseRevision && slices.Contains(it.placed, server) && !slices.Contains(it.gone, server) {
					live, err := signInRepairLive(ctx, tx, &it, server)
					if err != nil {
						return err
					}
					if live {
						it.servers, it.signInRepairServer = it.placed, server
						items = append(items, it)
					}
				}
				continue
			}
			asked, err := e.open(ctx, tx, store.InChange(cmp.Or(ci.ResourceID, it.id), ci.Kind, c.ID, i), ci.Spec)
			if err != nil {
				return err
			}
			if ref.Kind == routeKind {
				if err := e.resumeDNSMove(ctx, tx, &it, ci, asked); err != nil {
					return err
				}
			}
			if daemonPlan := planned.first(ref, nil); daemonPlan != nil && len(daemonPlan.DockerDaemon.GetFileChanges()) > 0 {
				if it.base != ci.BaseRevision {
					continue
				}
				it.spec, err = e.kinds.Decode(ref.Kind, asked)
				if err != nil || !reviewsDaemonFile(it.spec) {
					return errors.New("cannot read the reviewed Docker settings activation")
				}
				it.encoded, it.id = asked, cmp.Or(it.id, ci.ResourceID)
			}
			if !it.resumeDNSMove && toolboxIn(planned, ref) == nil && dockerMaintenanceIn(planned, ref) == nil && dockerUpgradeIn(planned, ref) == nil && sshKeysIn(planned, ref) == nil && !reviewsDaemonFile(it.spec) && (!bytes.Equal(it.encoded, asked) || it.base == 0) {
				// A later change moved it on. What a drain was still to take off a
				// server it drained goes all the same, whatever version runs there, as
				// the latest placement doesn't have that server either (ADR 0118).
				left, err := drainedLeftovers(ctx, tx, planned, it)
				if err != nil {
					return err
				}
				if len(left) > 0 {
					it.servers = it.placed
					it.placed = append(slices.Clone(it.placed), left...)
					if err := markGone(ctx, tx, &it); err != nil {
						return err
					}
					items = append(items, it)
				}
				continue
			}
			it.run, it.adopt, it.adoptName, it.public = ci.Run, ci.Adopts, ci.AdoptsName, ci.Public
			if ci.Pull {
				moved, err := resumingPull(ctx, tx, c.ID, ci, &it)
				if err != nil {
					return err
				}
				if moved {
					continue
				}
			}
			// It goes where the latest revision is placed, from wherever
			// the revision the change started from was, so the steps
			// that remain on servers it left still run.
			it.servers = it.placed
			if reviewsDaemonFile(it.spec) {
				it.servers = ci.Servers
			}
			if promotionRecoveryIn(planned) != nil {
				items = append(items, it)
				continue
			}
			if it.placed, err = e.placement(ctx, tx, it, ci.BaseRevision); err != nil {
				return err
			}
			switch {
			case cloudKind(ref.Kind):
				it.current = nil
				if ci.BaseRevision > 0 {
					old, err := tx.GetRevision(ctx, it.id, ci.BaseRevision)
					if err != nil {
						return err
					}
					if old.Spec != nil {
						it.current, err = e.decode(ctx, tx, store.InRevision(it.id, old.Kind, old.Revision), old.Spec)
						if err != nil {
							return err
						}
					}
				}
			case ref.Kind == pgreplica.Kind || ref.Kind == database.UserKind && e.cacheReplicaACL != nil && ci.Spec == nil:
				if err := e.previousSpec(ctx, tx, &it, ci.BaseRevision); err != nil {
					return err
				}
			case it.current == nil && ci.Spec == nil:
				if err := e.deletesEverywhere(ctx, tx, &it); err != nil {
					return err
				}
			}
			if restart := restartIn(planned, ref); restart != nil {
				it.restart, it.restartTarget = c.ID, restart.RestartTarget
			}
			it.dockerLoggingTarget = dockerLoggingTargetIn(planned, ref)
			it.restore, it.backups, it.move, it.forLink = restoreIn(planned, ref)
			it.backupOne, it.backupAlso, it.alsoFor = backupOneIn(planned, ref)
			it.install = installIn(planned, ref)
			it.reboot = rebootIn(planned, ref)
			it.sshKeys = sshKeysIn(planned, ref)
			it.dockerUpgrade = dockerUpgradeIn(planned, ref)
			it.upgrade = upgradeIn(planned, ref)
			it.unit = unitIn(planned, ref)
			it.moveFrom = moveFromIn(planned, ref)
			it.deleteShared = deletesSharedIn(planned, ref)
			it.removal, it.forget, it.keepUnplaced = removalIn(planned), forgetIn(planned, ref), keepUnplacedIn(planned, ref)
			it.panel = panelIn(planned, ref)
			it.toolbox = toolboxIn(planned, ref)
			it.dockerMaintenance = dockerMaintenanceIn(planned, ref)
			if vol, ok := it.spec.(*resourcev1.Volume); ok && vol.GetStorageIdentity() != "" {
				it.storageIdentity = vol.GetStorageIdentity()
			} else if it.spec == nil {
				if vol, ok := it.current.(*resourcev1.Volume); ok && vol.GetStorageIdentity() != "" {
					it.storageIdentity = vol.GetStorageIdentity()
				}
			}
			if it.toolbox != nil || it.dockerUpgrade != nil || it.sshKeys != nil {
				it.servers = ci.Servers
			}
			if (it.toolbox != nil || it.dockerMaintenance != nil || it.dockerUpgrade != nil || it.sshKeys != nil) && it.id == "" {
				it.id = ci.ResourceID
			}
			if err := markGone(ctx, tx, &it); err != nil {
				return err
			}
			items = append(items, it)
		}
		if planned != nil && planned.plan != nil && planned.plan.PreviewDeployGuard != nil {
			if err := verifyPreviewTarget(ctx, tx, planned.plan.PreviewDeployGuard, planned.plan.PreviewProvenance); err != nil {
				return err
			}
		}
		if planned != nil && planned.plan != nil && planned.plan.PreviewProvenance != nil {
			previewServiceStorageIdentities(items, planned.plan.PreviewProvenance)
		}
		if planned != nil && planned.plan != nil && planned.plan.PreviewTeardownInfo != nil {
			td := planned.plan.PreviewTeardownInfo
			rows, err := tx.ListPreviewResources(ctx, td.EnvironmentID, td.Generation)
			if err != nil {
				return err
			}
			previewTeardownStorageIdentities(items, previewProvenanceByID(rows))
		}
		if recovery := promotionRecoveryIn(planned); recovery != nil {
			if len(items) != len(c.Items) {
				return fault.New(ErrStale, "A resource changed after the failover recovery plan was applied. Review its current deployment")
			}
			return e.configurePromotionRecovery(ctx, tx, recovery, items)
		}
		return nil
	})
	if c.State == store.ChangeApplying && promotionRecoveryIn(planned) != nil && errors.Is(err, ErrStale) {
		defer e.letGo(ctx, changeID)
		before, readErr := decodeProgress(c.Progress)
		if readErr != nil {
			return nil, readErr
		}
		e.track(changeID, before)
		for i := range before.Steps {
			if !before.Steps[i].State.Final() {
				e.step(changeID, i, StepSkipped, "Skipped because the failover plan is out of date")
			}
		}
		return nil, e.fail(ctx, c, resource.Ref{}, err, err.Error())
	}
	if errors.Is(err, ErrPreviewDeployBlocked) {
		// We own the interrupted change and the guard forbids dispatch.
		// A later retry must obtain its own reservation.
		err = errors.Join(err, e.db.Update(ctx, func(tx *store.Tx) error { return tx.ReleasePreviewSeeds(ctx, changeID, "change_blocked") }))
	}
	if err != nil || c.State != store.ChangeApplying {
		e.letGo(ctx, changeID)
		return nil, err
	}
	// A change that rolls out waits for no server whose steps have all ended, as one
	// gone before its turn that failed: it has nothing left to run there (ADR 0094).
	var ended func(server, id string) bool
	move := fleetMoveIn(planned)
	before, err := decodeProgress(c.Progress)
	if err != nil {
		e.letGo(ctx, changeID)
		return nil, err
	}
	if slices.ContainsFunc(before.Steps, func(s StepProgress) bool { return s.DockerUpgrade.GetPhase() == "gate" }) {
		e.letGo(ctx, changeID)
		return nil, ErrPending
	}
	if planned.plan.HasSSHKeys() || planned.plan.HasDockerUpgrade() && !drainPending(&before) {
		if err := e.holdServers(changeID, planned.plan, false, true); err != nil {
			e.letGo(ctx, changeID)
			return nil, err
		}
		e.track(changeID, before)
		return &committed{c: c, asked: planned, items: items, plan: planned.plan, resumed: true}, nil
	}
	failed, failure := failedPromotion(planned, before), "Promotion did not finish. Check both database servers before reviewing a new plan"
	if move != nil && len(move.CacheUsers) != 0 && !IsRollback(c) && !fleetCutover(move, &before) {
		if i := slices.IndexFunc(before.Steps, func(st StepProgress) bool { return st.State == StepFailed }); i >= 0 {
			failed, failure = &before.Steps[i], "The cache move stopped before cutover. Check both servers before reviewing a new plan"
		}
	}
	if step := failed; step != nil {
		defer e.letGo(ctx, changeID)
		e.track(changeID, before)
		for i := range before.Steps {
			if !before.Steps[i].State.Final() {
				e.step(changeID, i, StepSkipped, "Skipped because an earlier step failed")
			}
		}
		plain := cmp.Or(step.Message, failure)
		cause := errors.New(cmp.Or(step.Detail, plain))
		if step.Reason == resource.ReasonPostgresDrainAborted {
			cause = errors.Join(cause, resource.ErrPostgresDrainAborted)
		}
		return nil, e.fail(ctx, c, step.Ref, cause, plain)
	}
	if wavesIn(planned) != nil || move != nil || promotionRecoveryIn(planned) != nil {
		ended = before.ended
	}
	cutover := !IsRollback(c) && fleetCutover(move, &before)
	if promotionRecoveryIn(planned) != nil {
		for i := range items {
			it := &items[i]
			it.recoveryTargets = slices.DeleteFunc(it.recoveryTargets, func(server string) bool {
				return before.stepSucceeded(server, it.id)
			})
		}
	}
	markReplicaRetired(items)
	var offline []string
	for i := range items {
		it := &items[i]
		for _, s := range it.targets() {
			if s == it.replicaDeferred || ended != nil && ended(s, it.id) {
				continue
			}
			if _, online := e.agents.Agent(s); !online && !slices.Contains(offline, s) {
				offline = append(offline, s)
			}
		}
	}
	if len(offline) > 0 && (!cutover || !slices.ContainsFunc(before.Steps, func(step StepProgress) bool {
		_, online := e.agents.Agent(step.Server)
		return !step.State.Final() && online
	})) {
		defer e.letGo(ctx, changeID)
		names, err := e.serverNames(ctx, offline)
		if err != nil {
			return nil, err
		}
		if cutover {
			if err := e.recordMoveCleanup(ctx, c, move, names, nil); err != nil {
				e.logger.WarnContext(ctx, "can't update move cleanup alert", "error", err)
			}
		}
		for i, s := range offline {
			offline[i] = names[s]
		}
		return nil, reconnects(offline)
	}
	var held []item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		held, err = e.holdsToo(ctx, tx, items, move)
		held = holdPromotionRecovery(planned, held)
		return err
	}); err != nil {
		e.letGo(ctx, changeID)
		return nil, err
	}
	if err := e.claim(changeID, "", held, wakeOthers); err != nil {
		// The change holding them asks for Resume when it lets go.
		e.letGo(ctx, changeID)
		return nil, fault.New(ErrPending, "%w", err)
	}
	e.logger.InfoContext(ctx, "resuming a change left applying", slog.String("change", c.ID))
	recorded, err := planned.whole()
	if err != nil {
		e.letGo(ctx, changeID)
		return nil, err
	}
	if err := e.holdServers(changeID, recorded, IsRollback(c), true); err != nil {
		e.letGo(ctx, changeID)
		return nil, fault.New(ErrPending, "%w", err)
	}
	// What its own steps made may not have got as far as starting. And a step can be
	// cut short once what it makes reads as planned for, while it waits for its check,
	// with nothing left over to say so: only the record knows it didn't end.
	for i := range items {
		it := &items[i]
		it.rollback = IsRollback(c)
		it.dockerStorageGuard = dockerStorageGuardIn(planned, it.ref)
		for _, server := range it.targets() {
			was := recorded.step(server, it.ref)
			if was == nil {
				continue
			}
			if was.Action == resource.ActionCreate || was.Action == resource.ActionReplace {
				it.madeOn = append(it.madeOn, server)
			}
			if !before.ended(server, it.id) {
				if it.unfinished == nil {
					it.unfinished = map[string]*resource.Step{}
				}
				it.unfinished[server] = was
			} else {
				keepCompletedPromotion(it, before, server)
			}
		}
	}
	var resumePreviewProv *previewProvenanceMeta
	var resumePreviewTD *previewTeardownPlan
	var resumePreviewGuard *PreviewDeployGuard
	var resumePreviewShare *previewShareOp
	var resumePreviewStrip bool
	if planned != nil && planned.plan != nil {
		resumePreviewProv = planned.plan.PreviewProvenance
		resumePreviewTD = planned.plan.PreviewTeardownInfo
		resumePreviewGuard = planned.plan.PreviewDeployGuard
		resumePreviewShare = planned.plan.PreviewShareOp
		resumePreviewStrip = planned.plan.PreviewStripSharedValues
	}
	plan, err := e.plan(ctx, c.ID, items, false, planWith{fleetMove: move, moveCleanup: cutover, removal: removalIn(planned), cloudResolve: cloudResolveIn(planned), waves: wavesIn(planned), empties: emptiesIn(planned), unholds: unholdsIn(planned), reverts: c.Reverts, resumed: planned.plan, previewProvenance: resumePreviewProv, previewTeardown: resumePreviewTD, previewDeployGuard: resumePreviewGuard, previewShareOp: resumePreviewShare, previewStripSharedValues: resumePreviewStrip})
	if err == nil && plan.Join != "" {
		// A join resumed is checked as it was as it committed: its server may not
		// have been cordoned, drained or set to leave since (ADR 0145).
		err = e.db.View(ctx, func(tx *store.Tx) error {
			if err := e.stillJoins(ctx, tx, c, plan, items); err != nil {
				return joinRefused{err}
			}
			return nil
		})
	}
	if refused := (joinRefused{}); errors.As(err, &refused) && ctx.Err() == nil {
		// Nothing more of it runs: it fails, with the refusal's words, before any
		// step it has left, and what it committed goes back.
		defer e.letGo(ctx, changeID)
		e.track(c.ID, before)
		at := resource.Ref{}
		if len(items) > 0 {
			at = items[0].ref
		}
		return nil, e.fail(ctx, c, at, refused.error, refused.Error())
	}
	if err != nil {
		defer e.letGo(ctx, changeID)
		if len(items) > 0 && !slices.ContainsFunc(items, func(it item) bool { return !it.resumeDNSMove }) && ctx.Err() == nil {
			// A new plan could not be made after restart. Leave the committed
			// route in place so the operator can retry from Traffic path.
			e.track(c.ID, before)
			failed := false
			for i := range before.Steps {
				if before.Steps[i].State.Final() {
					continue
				}
				if !failed {
					e.failed(c.ID, i, err)
					failed = true
				} else {
					e.step(c.ID, i, StepSkipped, "Skipped because the DNS move is waiting for a new plan")
				}
			}
			if err := e.finishWith(ctx, c, store.ChangeFailed, err.Error(), "change.failed", e.progress(c.ID), nil, nil); err != nil {
				return nil, err
			}
			e.published(c.ID, store.ChangeFailed)
			return nil, nil
		}
		return nil, err
	}
	// What it drains, and where it gives replicas, are as reviewed, so a resumed drain
	// keeps its order and its wait for a server that's away (ADR 0118).
	if planned != nil && planned.plan != nil {
		plan.LossMove = planned.plan.LossMove
		plan.Replaces = slices.Clone(planned.plan.Replaces)
		plan.Drains, plan.Gains, plan.DrainSaw, plan.Defers = slices.Clone(planned.plan.Drains), slices.Clone(planned.plan.Gains), slices.Clone(planned.plan.DrainSaw), slices.Clone(planned.plan.Defers)
	}
	// A change that rolls out takes each server's step once: one that ended, as a
	// restart of a unit in a wave before, isn't planned again as the change goes on
	// to the next (ADR 0094).
	if plan.Waves != nil {
		ids := map[resource.Ref]string{}
		for i := range items {
			ids[items[i].ref] = items[i].id
		}
		for si := range plan.Servers {
			sp := &plan.Servers[si]
			// Nor does a server that took no step when it was reviewed, as it needed
			// nothing then: it's in no wave, and runs nothing it wasn't planned to.
			// A drain's own steps there, as a reboot's drain builds on servers it doesn't
			// reboot, still run until they end (ADR 0118).
			sp.Steps = slices.DeleteFunc(sp.Steps, func(st resource.Step) bool {
				drains := len(plan.Drains) > 0 && !onHostAlone(&st)
				return before.ended(sp.Server, ids[st.Ref]) || plan.Waves.waveOf(sp.Server) == 0 && !drains
			})
		}
		plan.Servers = slices.DeleteFunc(plan.Servers, func(sp ServerPlan) bool { return len(sp.Steps) == 0 && !sp.Removed })
	}
	if cutover || move != nil && len(move.CacheUsers) != 0 {
		for i := range plan.Servers {
			sp := &plan.Servers[i]
			sp.Steps = slices.DeleteFunc(sp.Steps, func(st resource.Step) bool {
				return slices.ContainsFunc(before.Steps, func(was StepProgress) bool {
					return was.Server == sp.Server && was.Ref == st.Ref && was.State == StepDone
				})
			})
		}
	}
	// What the agent plans now of a restore, or of a backup of one database alone, is
	// held to what the change was made for, as when it was proposed: one downgraded
	// since would take the whole volume (ADR 0084).
	if err := e.checkRestores(ctx, plan, items, true); err != nil {
		e.letGo(ctx, changeID)
		return nil, err
	}
	// Planning again holds to no fingerprint, so what was approved as a
	// restore stays one: if the copy is gone by now, the step fails, rather
	// than making the resource empty with nobody reviewing that.
	for si := range plan.Servers {
		s := &plan.Servers[si]
		for i := range s.Steps {
			step := &s.Steps[i]
			was := recorded.step(s.Server, step.Ref)
			if was != nil && step.Action != resource.ActionDelete {
				step.Restores = step.Restores || was.Restores
			}
			step.NeverBegan = step.Finishing && before.neverBegan(s.Server, step.Ref)
			// Planning again may find two writers the first plan couldn't read, as what
			// it shares may be a volume this change made. Nobody approved that, and it
			// stays so, so the step stops at it, as it does in a run that isn't cut short.
			if step.Rollout.TwoWriters() && (was == nil || !was.Rollout.TwoWriters()) {
				step.Rollout.Chosen = false
			}
			for j := range items {
				step.Pulled = step.Pulled || step.Pull && items[j].ref == step.Ref && slices.Contains(items[j].pulled, s.Server)
			}
		}
	}
	e.track(changeID, resumed(before, plan, items, e.now()))
	// A wait on record is what says a step never began, and from here it may.
	e.recordProgress(ctx, changeID)
	e.published(changeID, store.ChangeApplying)
	return &committed{c: c, asked: planned, items: items, plan: plan, resumed: true}, nil
}

// resumingPull carries a change's pull over to the run that resumes it, as the
// specs alone say nothing is left to do. It reports a resource a later change has
// moved on since, which needs nothing more from this one. A revision this change
// made already is the one it goes on with, so going on makes no other, and where
// it records a digest, the server has pulled.
func resumingPull(ctx context.Context, tx *store.Tx, changeID string, ci *store.ChangeItem, it *item) (moved bool, err error) {
	r, err := tx.GetResource(ctx, ci.Kind, ci.Scope, ci.Name)
	if err != nil {
		return false, err
	}
	if r.ChangeID != changeID {
		it.pull = it.base == ci.BaseRevision
		return !it.pull, nil
	}
	it.pull, it.base = true, ci.BaseRevision
	deployments, err := tx.Deployments(ctx, it.id, it.rev)
	if err != nil {
		return false, err
	}
	for i := range deployments {
		if deployments[i].Digest != "" {
			it.pulled = append(it.pulled, deployments[i].Server)
		}
	}
	return false, nil
}

// current checks that every item still starts from the latest revision,
// and that its scope is still there, and reads them as they stand.
func (e *Engine) current(ctx context.Context, tx *store.Tx, c store.Change, asked *planRead) ([]item, error) {
	items := make([]item, 0, len(c.Items))
	for i := range c.Items {
		ci := &c.Items[i]
		ref := resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}
		if signInRepairIn(asked, ref) != nil {
			return nil, fault.New(ErrInvalid, "Dockwell applies sign-in repairs automatically")
		}
		it, err := e.load(ctx, tx, ref)
		if err != nil {
			return nil, err
		}
		if it.base != ci.BaseRevision {
			r, _ := tx.GetResource(ctx, ci.Kind, ci.Scope, ci.Name)
			return nil, fault.New(ErrStale, "%s changed after this plan was made (in %s), so the plan is out of date. Plan the change again", ref.Name, r.ChangeID)
		}
		if it.id == "" {
			// A new resource has the ID the change gave it, so what lives
			// in it is where the plan put it. A change planned before IDs
			// were given then gets one; its plan no longer matches, so it
			// is planned again before it applies.
			it.id = ci.ResourceID
			if it.id == "" {
				it.id = e.newID(ref.Kind)
			}
		}
		if asked.plan != nil && asked.plan.Intent != nil {
			it.ciDeploy = asked.plan.Intent.CI && it.id == asked.plan.Intent.Resource
		}
		it.servers, it.rotates, it.pull, it.run, it.adopt, it.adoptName, it.follows = ci.Servers, ci.Rotates, ci.Pull, ci.Run, ci.Adopts, ci.AdoptsName, ci.Follows
		it.public = ci.Public
		// Opened as the item of the change it was sealed for, of the
		// resource the base check above makes the one there now.
		if it.encoded, err = e.open(ctx, tx, store.InChange(cmp.Or(ci.ResourceID, it.id), ci.Kind, c.ID, i), ci.Spec); err != nil {
			if c.FingerprintScheme < fingerprintKeyed {
				return nil, fault.New(ErrPlanChanged, "%s was planned by an earlier version of Dockwell, which kept what it asks of %s unencrypted, "+
					"so it can't apply. Propose the change again and review the new plan", c.ID, ref)
			}
			return nil, fmt.Errorf("can't read what %s asks of %s: %w", c.ID, ref, err)
		}
		if ci.Spec != nil {
			if it.spec, err = e.kinds.Decode(ref.Kind, it.encoded); err != nil {
				return nil, err
			}
		} else if it.current != nil {
			// A deletion reaches what a drain left running, as it was planned to.
			if err := e.deletesEverywhere(ctx, tx, &it); err != nil {
				return nil, err
			}
		}
		if restart := restartIn(asked, ref); restart != nil {
			it.restart, it.restartTarget = c.ID, restart.RestartTarget
		}
		it.dockerLoggingTarget = dockerLoggingTargetIn(asked, ref)
		it.restore, it.backups, it.move, it.forLink = restoreIn(asked, ref)
		it.backupOne, it.backupAlso, it.alsoFor = backupOneIn(asked, ref)
		it.install = installIn(asked, ref)
		it.reboot = rebootIn(asked, ref)
		it.sshKeys = sshKeysIn(asked, ref)
		it.dockerUpgrade = dockerUpgradeIn(asked, ref)
		it.upgrade = upgradeIn(asked, ref)
		it.unit = unitIn(asked, ref)
		it.moveFrom = moveFromIn(asked, ref)
		it.deleteShared = deletesSharedIn(asked, ref)
		it.removal, it.forget, it.keepUnplaced = removalIn(asked), forgetIn(asked, ref), keepUnplacedIn(asked, ref)
		it.panel = panelIn(asked, ref)
		it.toolbox = toolboxIn(asked, ref)
		it.dockerMaintenance = dockerMaintenanceIn(asked, ref)
		it.dockerStorageGuard = dockerStorageGuardIn(asked, ref)
		if vol, ok := it.spec.(*resourcev1.Volume); ok && vol.GetStorageIdentity() != "" {
			it.storageIdentity = vol.GetStorageIdentity()
		} else if it.spec == nil {
			if vol, ok := it.current.(*resourcev1.Volume); ok && vol.GetStorageIdentity() != "" {
				it.storageIdentity = vol.GetStorageIdentity()
			}
		}
		items = append(items, it)
	}
	if asked != nil && asked.plan != nil && asked.plan.PreviewProvenance != nil {
		previewServiceStorageIdentities(items, asked.plan.PreviewProvenance)
	}
	if asked != nil && asked.plan != nil && asked.plan.PreviewTeardownInfo != nil {
		td := asked.plan.PreviewTeardownInfo
		if rows, err := tx.ListPreviewResources(ctx, td.EnvironmentID, td.Generation); err == nil {
			previewTeardownStorageIdentities(items, previewProvenanceByID(rows))
		}
	}
	if recovery := promotionRecoveryIn(asked); recovery != nil {
		if err := e.configurePromotionRecovery(ctx, tx, recovery, items); err != nil {
			return nil, err
		}
	}
	// Where each service joins its networks, as the plan had it (ADR 0134).
	if err := e.networksPlaced(ctx, tx, items); err != nil {
		return nil, err
	}
	if err := e.checkPlanned(ctx, tx, c, items); err != nil {
		return nil, err
	}
	if err := e.stillPinned(ctx, tx, c, items); err != nil {
		return nil, err
	}
	return items, nil
}

// checkPlanned checks a change's items as it applies. What's only waiting for another
// change can apply as it was planned, once that ends.
func (e *Engine) checkPlanned(ctx context.Context, tx *store.Tx, c store.Change, items []item) error {
	err := e.check(waitsForNone(ctx, c.ID, c.Reverts), tx, items)
	if err == nil || errors.Is(err, ErrBusy) {
		return err
	}
	return fmt.Errorf("%w. %s can't apply as it was planned, so propose the change again", err, c.ID)
}

// unmoved checks, as a change commits, that nothing moved since its items
// were read: each still starts from the latest revision, what it lives in
// and its names still hold, and what it uses is still pinned. It checks the
// items being committed, whatever kind of change they are: a person's,
// read from its record, or a rollback, planned and committed in one.
func (e *Engine) unmoved(ctx context.Context, tx *store.Tx, c store.Change, items []item) error {
	for i := range items {
		it := &items[i]
		r, err := tx.GetResource(ctx, string(it.ref.Kind), it.ref.Scope, it.ref.Name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if r.Revision != it.base || (it.signInRepairServer != "" && r.ID != it.id) {
			return fault.New(ErrStale, "%s changed in %s after %s was planned, so its plan is out of date. Propose the change again", it.ref, r.ChangeID, c.ID)
		}
		if it.signInRepairServer != "" {
			live, err := signInRepairLive(ctx, tx, it, it.signInRepairServer)
			if err != nil {
				return err
			}
			if !live {
				return fault.New(ErrStale, "the route %s is no longer live on this ingress", it.ref.Name)
			}
		}
	}
	if err := e.checkPlanned(ctx, tx, c, items); err != nil {
		return err
	}
	return e.stillPinned(ctx, tx, c, items)
}

// fail records a failed apply and rolls back what it changed. The
// rollback commits at once, so desired state goes back even when a server
// can't be reached yet. Watchers learn of the failure once the rollback is
// on record, so they can follow it, and only once the failure is: if it
// can't be recorded, the change stays applying on record, and Resume takes
// it up again.
func (e *Engine) fail(ctx context.Context, c store.Change, at resource.Ref, cause error, plain string) error {
	ferr := &FailedError{Change: c.ID, Step: at, Err: cause}
	// A database the change had moved goes back to its old volume with the rest.
	if !IsRollback(c) {
		if moved := afterMove(c, e.progress(c.ID)); moved != "" {
			plain = strings.TrimRight(strings.TrimSpace(plain), ".") + ". " + moved
		}
	}
	var afterFailure func(*store.RevisionTx) error
	var evacuated string
	asked := readPlan(c)
	repairingSignIn := signInRepairIn(asked, at) != nil
	if repairingSignIn {
		plain = strings.TrimRight(plain, ".") + ". Signed-in requests stay closed. Dockwell retries automatically."
	}
	rm := removalIn(asked)
	if cloudServerDeletionFailed(at.Kind, cause) {
		if rm != nil && !rm.Compromised {
			evacuated = rm.Server
			afterFailure = func(tx *store.RevisionTx) error { return e.revoke(ctx, tx.Tx, c, evacuated, false) }
		}
	}
	if err := e.finishWith(ctx, c, store.ChangeFailed, plain, "change.failed", e.progress(c.ID), rm, afterFailure); err != nil {
		return errors.Join(ferr, err)
	}
	if evacuated != "" {
		e.removed(evacuated)
	}
	// The daemon worker restores the reviewed file and activation itself. A
	// fresh automatic revision would activate Docker without review or passkey.
	// A shared-values strip also never rolls back into shared values (H1): the
	// preview controller tears down the preview instead.
	if IsRollback(c) || asked.plan.HasSSHKeys() || asked.plan.HasDockerUpgrade() || at.Kind == "docker.daemon" || repairingSignIn || promotionRecoveryIn(asked) != nil || errors.Is(cause, ErrCloudCleanup) ||
		(asked != nil && asked.plan != nil && asked.plan.PreviewStripSharedValues) ||
		asked.any(func(p *ResourcePlan) bool { return p.PromotesPostgres }) && !errors.Is(cause, resource.ErrPostgresDrainAborted) {
		e.published(c.ID, store.ChangeFailed)
		return ferr
	}
	e.logger.WarnContext(ctx, "a change failed; rolling it back", slog.String("change", c.ID), slog.String("at", at.String()),
		slog.String("error", cause.Error()))
	edits, err := e.reverse(ctx, c.ID)
	// A panel or its proxy the change stopped makes no revision, so nothing above
	// starts it again: the rollback does, last (ADR 0089).
	edits = append(edits, panelsBack(c, e.progress(c.ID))...)
	if err != nil || len(edits) == 0 {
		ferr.RollbackErr = err
		e.published(c.ID, store.ChangeFailed)
		return ferr
	}
	askedToRun(c, edits)
	// Why, in the words a person read on the deploy: the chain stays on its step.
	r, err := e.rollBack(ctx, c, edits, plain)
	if err != nil {
		ferr.RollbackErr = err
		e.published(c.ID, store.ChangeFailed)
		return ferr
	}
	ferr.Rollback = r.c.ID
	e.published(c.ID, store.ChangeFailed)
	if err := e.run(ctx, r); err != nil {
		ferr.RollbackErr = err
		// Nothing else tries again, as a rollback that failed isn't rolled back
		// in turn, so whoever reads the server's log hears what is left to do.
		// Waiting for a server, or for the control plane to start again, isn't
		// failing.
		if !errors.Is(err, ErrPending) && !errors.Is(err, ErrInterrupted) {
			e.logger.ErrorContext(ctx, "a rollback failed too, and nothing tries it again. What runs stays as it is: propose a change, or restart the service, which settles what the failed steps left",
				slog.String("change", c.ID), slog.String("rollback", r.c.ID), slog.String("at", at.String()), slog.String("error", err.Error()))
		}
	}
	return ferr
}

// finishWith records and audits the final state. It also runs then in the same
// transaction when provided.
func (e *Engine) finishWith(ctx context.Context, c store.Change, state, errText, event string, progress *Progress, removal *Removal, then func(*store.RevisionTx) error) error {
	now := e.now()
	actor, via := c.Actor, c.ProposedVia
	if c.AppliedBy != "" {
		actor, via = c.AppliedBy, c.AppliedVia
	}
	enqueuedCI := false
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if err := tx.SetChangeState(ctx, c.ID, state, errText, time.Time{}); err != nil {
			return err
		}
		if err := writeProgress(ctx, tx, c.ID, progress, now); err != nil {
			return err
		}
		switch {
		case state == store.ChangeApplied && !IsRollback(c):
			enqueued, err := tx.EnqueueCIStatusForChange(ctx, c.ID, store.CIStatusHealthy, store.CIStatusEnqueueOpts{
				ChangeURL: e.changeURL(c.ID),
				Summary:   c.Summary,
			}, now)
			if err != nil {
				return err
			}
			enqueuedCI = enqueued
		case state == store.ChangeApplied && IsRollback(c) && c.Reverts != "":
			enqueued, err := tx.EnqueueCIStatusForChange(ctx, c.Reverts, store.CIStatusRolledBack, store.CIStatusEnqueueOpts{
				ChangeURL: e.changeURL(c.Reverts),
				Summary:   c.Summary,
			}, now)
			if err != nil {
				return err
			}
			enqueuedCI = enqueued
		case state == store.ChangeFailed && !IsRollback(c):
			enqueued, err := tx.EnqueueCIStatusForChange(ctx, c.ID, store.CIStatusFailed, store.CIStatusEnqueueOpts{
				ChangeURL: e.changeURL(c.ID),
				Summary:   cmp.Or(errText, c.Summary),
			}, now)
			if err != nil {
				return err
			}
			enqueuedCI = enqueued
		}
		if removal != nil {
			key := store.SettingServerRemoval(removal.Server)
			held, err := tx.GetSetting(ctx, key)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return err
			}
			if string(held) == c.ID {
				if err := tx.DeleteSetting(ctx, key); err != nil {
					return err
				}
			}
		}
		if then != nil {
			if err := then(tx); err != nil {
				return err
			}
		}
		return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: now, Actor: actor, Action: event, Subject: c.ID, Detail: changeAuditDetail(c), Surface: via})
	})
	if err == nil && enqueuedCI {
		e.notifyCIStatus()
	}
	return err
}

// BackupsRestoring names the backups a planned or applying restore brings back.
func (e *Engine) BackupsRestoring(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, state := range []string{store.ChangePlanned, store.ChangeApplying} {
			ids, err := tx.ChangesIn(ctx, state)
			if err != nil {
				return err
			}
			changes, err := tx.GetChanges(ctx, ids)
			if err != nil {
				return err
			}
			for id := range changes {
				var p struct {
					Resources []struct {
						Restore *resource.RestoreSource
					}
				}
				if err := json.Unmarshal(changes[id].Plan, &p); err != nil {
					return fmt.Errorf("can't read the plan of %s: %w", id, err)
				}
				for i := range p.Resources {
					if r := p.Resources[i].Restore; r != nil && r.Backup != "" {
						out[r.Backup] = true
					}
				}
			}
		}
		return nil
	})
	return out, err
}

// reachedThen is what a backup's volume reached that's as good as root, by its spec
// when the backup was taken, for a backup from before backups said so themselves.
// Where a path led then is gone, so this goes by paths as they're written.
func (e *Engine) reachedThen(ctx context.Context, backupID string) ([]string, error) {
	var out []string
	err := e.db.View(ctx, func(tx *store.Tx) error {
		b, err := tx.GetBackup(ctx, backupID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return nil
		case err != nil:
			return err
		}
		var then *store.Revision
		for n := 1; ; n++ {
			r, err := tx.GetRevision(ctx, b.VolumeID, n)
			if errors.Is(err, store.ErrNotFound) || err == nil && r.CreatedAt.After(b.StartedAt) {
				break
			}
			if err != nil {
				return err
			}
			then = &r
		}
		if then == nil || then.Spec == nil {
			return nil
		}
		spec, err := e.decode(ctx, tx, store.InRevision(then.ID, then.Kind, then.Revision), then.Spec)
		if err != nil {
			return err
		}
		access := e.kinds.HostAccess(resource.Kind(then.Kind), spec)
		for i := range access {
			if access[i].AsGoodAsRoot() && access[i].Path != "" {
				out = append(out, access[i].Path)
			}
		}
		return nil
	})
	return out, err
}

// intoNew refuses a restore into a new database unless the service it restores
// into is a database the change makes, and so is the volume it fills, so it never
// writes over what's there: the new database's own data volume, in its own
// environment, whatever the volume the backup was taken of is called, as a move to a
// new release names it anew (ADR 0080, ADR 0106).
func intoNew(ctx context.Context, tx *store.Tx, items []item) error {
	for i := range items {
		it := &items[i]
		if it.restore == nil || !it.restore.IntoNew() {
			continue
		}
		if it.ref.Kind != "service" || it.current != nil || it.spec == nil {
			return fault.New(ErrInvalid, "%s is here already, so a backup isn't restored into it as a new database. Restore it into the database it was taken of instead", it.ref.Name)
		}
		svc, _ := it.spec.(*resourcev1.Service)
		found, isDatabase := database.FromSpec(svc)
		if !isDatabase || found.Volume == "" || found.External {
			return fault.New(ErrInvalid, "%s isn't a database Dockwell knows keeping its data in a volume of its own, so a backup isn't restored into it as a new database", it.ref.Name)
		}
		vol := resource.Ref{Kind: volumeKind, Scope: it.ref.Scope, Name: found.Volume}
		if it.ref.Scope == it.restore.From.Scope || vol == it.restore.From {
			return fault.New(ErrInvalid, "%s is in the environment the backup was taken in, so it isn't restored into as a new database", it.ref.Name)
		}
		j := slices.IndexFunc(items, func(o item) bool { return o.ref == vol })
		if j >= 0 {
			if items[j].current != nil || items[j].spec == nil {
				return fault.New(ErrInvalid, "%s is here already, so a backup isn't restored into it as a new database", vol.Name)
			}
			continue
		}
		switch _, err := tx.GetResource(ctx, string(volumeKind), vol.Scope, vol.Name); {
		case err == nil:
			return fault.New(ErrInvalid, "%s is here already, so a backup isn't restored into it as a new database", vol.Name)
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		return fault.New(ErrInvalid, "the change doesn't make %s, the new volume the backup restores into", vol.Name)
	}
	return nil
}

// restoring finds what a change restored, if it restored anything. A restore into a
// new database isn't one: undoing it removes what the change made (ADR 0106).
func restoring(c store.Change, took *planRead) (resource.Ref, *resource.RestoreSource, bool) {
	for i := range c.Items {
		ref := resource.Ref{Kind: resource.Kind(c.Items[i].Kind), Scope: c.Items[i].Scope, Name: c.Items[i].Name}
		if source, _, _, _ := restoreIn(took, ref); source != nil && !source.IntoNew() {
			return ref, source, true
		}
	}
	return resource.Ref{}, nil, false
}

// restoreIn is what a change restores a resource from, and the backups it takes of
// it, as its plan says: like a restart, neither is in the spec the store keeps for
// the change's item.
func restoreIn(p *planRead, ref resource.Ref) (*resource.RestoreSource, map[string]string, *resource.MoveAsked, resource.Ref) {
	r := p.first(ref, nil)
	if r == nil {
		return nil, nil, nil, resource.Ref{}
	}
	var link resource.Ref
	if r.For != nil {
		link = *r.For
	}
	return r.Restore, r.Backups, r.Move, link
}

// backupOneIn is the one database change c's backup of ref dumps alone, as its plan
// fixed it, or "", and the more it dumps alone beside, by server ID, with the link
// each is for, by database.
func backupOneIn(p *planRead, ref resource.Ref) (string, map[string][]resource.DatabaseDump, map[string]resource.Ref) {
	// BackupAlso and AlsoFor are only ever beside a BackupOne.
	if r := p.first(ref, nil); r != nil && r.BackupOne != "" {
		return r.BackupOne, r.BackupAlso, r.AlsoFor
	}
	return "", nil, nil
}

// installIn is the install of updates change p asks of ref, as its plan fixed
// it, or nil: what a resume plans what's left of against.
func installIn(p *planRead, ref resource.Ref) *resource.InstallAsked {
	if r := p.first(ref, func(r *ResourcePlan) bool { return r.Install != nil }); r != nil {
		return &resource.InstallAsked{Change: p.id, Packages: r.Install.Packages}
	}
	return nil
}

// restarts reports a change that restarts a resource, as its plan says: a
// restart isn't in the spec the store keeps for the change's item.
func restarts(p *planRead, ref resource.Ref) bool { return restartIn(p, ref) != nil }

func restartIn(p *planRead, ref resource.Ref) *ResourcePlan {
	return p.first(ref, func(r *ResourcePlan) bool { return r.Restart })
}

func resourceRestart(items []*item, ref resource.Ref) string {
	if it := itemOf(items, ref); it != nil {
		return it.restart
	}
	return ""
}

// Restart plans restarting a resource on every server it runs on, with its spec
// as it is: a change with a plan, which makes no revision, as a restart changes
// no spec. So it has nothing to undo, and if it fails there is nothing to roll
// back. A kind that can't restart is refused.
func (e *Engine) Restart(ctx context.Context, ref resource.Ref, by By, summary string) (*Plan, error) {
	return e.restart(ctx, ref, by, summary, nil)
}

// RestartInstance plans a restart on the existing placement and immutable ID.
func (e *Engine) RestartInstance(ctx context.Context, ref resource.Ref, by By, summary string, target RestartTarget) (*Plan, error) {
	if target.Server == "" || !docker.IsFullID(target.Container) {
		return nil, fault.New(ErrInvalid, "name both the server and the full Engine ID of the instance to restart")
	}
	return e.restart(ctx, ref, by, summary, &target)
}

// RestartEnvironment plans a single restart of the environment's placed
// services. Services saved as stopped or paused retain that intent.
func (e *Engine) RestartEnvironment(ctx context.Context, environmentID, serverID string, by By, summary string) (*Plan, error) {
	var target *RestartTarget
	if serverID != "" {
		target = &RestartTarget{Server: serverID}
	}
	var edits []Edit
	var notes []Note
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		services, err := tx.ListResources(ctx, environmentID, "service")
		if err != nil {
			return err
		}
		for _, held := range services {
			ref := resource.Ref{Kind: "service", Scope: environmentID, Name: held.Name}
			it, err := e.load(ctx, tx, ref)
			if err != nil {
				return err
			}
			if it.current == nil || len(it.placed) == 0 || target != nil && !slices.Contains(it.placed, serverID) {
				continue
			}
			switch resource.RunIntent(it.current) {
			case resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED:
			case resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED:
				notes = append(notes, Note{Reason: "stays_paused", Ref: ref, Message: ref.Name + " stays paused. Use Unpause to run it."})
			default:
				edits = append(edits, Edit{Ref: ref, Spec: it.current, Base: it.base, Restart: true, RestartTarget: target})
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		if len(notes) > 0 {
			return nil, fault.New(ErrInvalid, "%s is paused. Use Unpause first", notes[0].Ref.Name)
		}
		return nil, fault.New(ErrInvalid, "this stack has no services to restart. Use Start for services saved as stopped")
	}
	return e.propose(ctx, Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes}, "", false)
}

func (e *Engine) restart(ctx context.Context, ref resource.Ref, by By, summary string, target *RestartTarget) (*Plan, error) {
	t, err := e.kinds.Type(ref.Kind)
	if err != nil {
		return nil, fault.New(ErrInvalid, "%w", err)
	}
	_, service := t.(resource.Settler)
	_, instance := t.(resource.InstanceRestarter)
	if target == nil && !service || target != nil && !instance {
		return nil, fault.New(ErrInvalid, "a %s can't be restarted this way", ref.Kind)
	}
	var it item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		it, err = e.load(ctx, tx, ref)
		return err
	}); err != nil {
		return nil, err
	}
	if it.current == nil {
		return nil, fault.New(ErrInvalid, "there's no %s to restart. Check its name and environment", ref)
	}
	switch resource.RunIntent(it.current) {
	case resourcev1.DesiredRunState_DESIRED_RUN_STATE_STOPPED:
		return nil, fault.New(ErrInvalid, "%s is stopped by its revision. Use Start", ref.Name)
	case resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED:
		return nil, fault.New(ErrInvalid, "%s is paused. Use Unpause first", ref.Name)
	default:
	}
	if target != nil && !slices.Contains(it.placed, target.Server) {
		return nil, fault.New(ErrInvalid, "%s is not placed on the selected server", ref.Name)
	}
	if summary == "" {
		summary = "Restart " + ref.Name
	}
	var notes []Note
	if target != nil {
		notes = append(notes, Note{
			Reason: "restart_instance", Ref: ref, Names: []string{target.Container[:12]},
			Message: fmt.Sprintf("Restarts only container %s on the server shown. Its identity and files are kept.", target.Container[:12]),
		})
	}
	return e.propose(ctx, Proposal{Summary: summary, Actor: by.Actor, Via: by.Via, Notes: notes, Edits: []Edit{{Ref: ref, Spec: it.current, Base: it.base, Restart: true, RestartTarget: target}}}, "", false)
}

// BackupStep is a backup a step of a change took.
type BackupStep struct {
	Change   store.Change
	Volume   resource.Ref
	VolumeID string
	Server   string
	Taken    resource.BackupTaken
	// One is the one database it dumped alone, and For the app's link it was taken
	// for (ADR 0084).
	One string
	For resource.Ref
}

// SetMeshWake requests redistribution when a cache is staged or published.
func (e *Engine) SetMeshWake(wake func()) { e.meshWake = wake }

// SetMeshDNSDrain installs the discovery withdrawal for a replica leaving service.
func (e *Engine) SetMeshDNSDrain(drain func(context.Context, resource.Ref, string) (func(bool), error)) {
	e.meshDNSDrain = drain
}

// SetMeshPeerPath supplies applied mesh paths, including those carried by a relay.
func (e *Engine) SetMeshPeerPath(path func(string, string) bool) { e.meshPeerPath = path }

// SetMeshAddress has the engine read where a database serves on its server's
// bridge, to pin it as a link across environments first parts from it (ADR 0134).
func (e *Engine) SetMeshAddress(fn func(server, env, service string) string) { e.meshAddress = fn }

// SetPortPathSupport has the engine ask whether a server's agent keeps port paths,
// so it places no reader of a link across servers where a path can't be kept
// (ADR 0134).
func (e *Engine) SetPortPathSupport(fn func(server string) bool) { e.keepsPortPaths = fn }

// keepsPaths says a server's agent keeps port paths.
func (e *Engine) keepsPaths(server string) bool {
	return e.keepsPortPaths == nil || e.keepsPortPaths(server)
}

// SetSameEnvironmentPortChecks supplies support for reader checks on an environment's own network.
func (e *Engine) SetSameEnvironmentPortChecks(fn func(server string) bool) {
	e.sameEnvironmentPortChecks = fn
}

func (e *Engine) checksPortsInEnvironment(server string) bool {
	return e.sameEnvironmentPortChecks == nil || e.sameEnvironmentPortChecks(server)
}

// SetCacheSessionRevocation supplies support for ending cache sessions on the database's server.
func (e *Engine) SetCacheSessionRevocation(fn func(server string) bool) {
	e.cacheSessionRevocation = fn
}

func (e *Engine) revokesCacheSessions(server string) bool {
	return e.cacheSessionRevocation == nil || e.cacheSessionRevocation(server)
}

// OnBackup says what hears of each backup a step takes, for the record of backups.
func (e *Engine) OnBackup(fn func(context.Context, BackupStep)) { e.onBackup = fn }

// Restore plans bringing a resource's data back from source, on the server named
// in it, with its spec as it is: a change with a plan, which makes no revision. It
// destroys what's there, so a person has to apply it, and the server keeps a copy
// of that for the undo window, which undoing the change puts back (ADR 0033).
func (e *Engine) Restore(ctx context.Context, ref resource.Ref, source resource.RestoreSource, by By, summary string) (*Plan, error) {
	return e.restore(ctx, ref, source, by, summary, "", nil, RestoreAs{})
}

// RestoreAs is what else a restore says: the link it's made for, and notes for its
// plan (ADR 0084).
type RestoreAs struct {
	For   resource.Ref
	Notes []Note
}

// RestoreWith is Restore, made as as says.
func (e *Engine) RestoreWith(ctx context.Context, ref resource.Ref, source resource.RestoreSource, as RestoreAs, by By, summary string) (*Plan, error) {
	return e.restore(ctx, ref, source, by, summary, "", nil, as)
}

func (e *Engine) restore(ctx context.Context, ref resource.Ref, source resource.RestoreSource, by By, summary, reverts string, message *dockwellv1.ChangeSummary, as RestoreAs) (*Plan, error) {
	t, err := e.kinds.Type(ref.Kind)
	if err != nil {
		return nil, fault.New(ErrInvalid, "%w", err)
	}
	if _, ok := t.(resource.Restorer); !ok {
		return nil, fault.New(ErrInvalid, "a %s can't be restored from a backup. Only a volume can", ref.Kind)
	}
	var it item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		it, err = e.load(ctx, tx, ref)
		return err
	}); err != nil {
		return nil, err
	}
	if it.current == nil {
		return nil, fault.New(ErrInvalid, "there's no %s to restore. It was deleted, so make it again first, then restore the backup into it", ref)
	}
	if !slices.Contains(it.placed, source.Server) {
		return nil, fault.New(ErrInvalid, "%s isn't on the server that holds this backup, so it can't be restored there. Put it back on that server first", ref.Name)
	}
	if summary == "" {
		summary = "Restore " + ref.Name
	}
	return e.propose(ctx, Proposal{Summary: summary, SummaryMessage: message, Actor: by.Actor, Via: by.Via, Notes: as.Notes, Edits: []Edit{{Ref: ref, Spec: it.current, Restore: &source, For: as.For}}}, reverts, false)
}

// FeaturesFrom says where a plan finds what a database last said of the features its
// data uses, by its service's ID, so a move back can say whether it will go.
func (e *Engine) FeaturesFrom(fn func(serviceID string) string) { e.features = fn }

// databaseMoves are a plan's notes on the databases it moves from one release to
// another, the volumes to back up first, or why it's refused: MongoDB moves one
// major release at a time, raises the features its data may use first, which the
// release before can't run, so its volume is backed up first unless skip says not
// to, and moves back only while its data uses nothing newer, which features says
// where a reading did (ADR 0038).
func databaseMoves(items []item, skip bool, features func(serviceID string) string) ([]Note, []resource.Ref, error) {
	var notes []Note
	var backUp []resource.Ref
	for i := range items {
		it := &items[i]
		current, ok := it.current.(*resourcev1.Service)
		if !ok {
			continue
		}
		desired, ok := it.spec.(*resourcev1.Service)
		if !ok {
			continue
		}
		move, err := database.MoveOf(it.ref.Name, current, desired)
		if err != nil {
			return nil, nil, fault.New(ErrInvalid, "%w", err)
		}
		switch {
		case move == nil || move.Dumps:
			continue
		case move.Engine.ClickHouse():
			how := "ClickHouse upgrades in place. If the new release doesn't become healthy, the old one starts again on the same data."
			reason := "clickhouse_upgrade"
			if move.RequiresBackup && len(it.placed) != 0 {
				if skip || move.Volume == "" {
					return nil, nil, fault.New(ErrInvalid, "ClickHouse %s to %s needs a native backup before it can replace the image. Enable backups and put its data in a volume Dockwell manages", move.From, move.To)
				}
				backUp = append(backUp, resource.Ref{Kind: volumeKind, Scope: it.ref.Scope, Name: move.Volume})
				reason = "clickhouse_major_upgrade"
				how = fmt.Sprintf("Dockwell backs up %s with ClickHouse before it starts the new major release. If the new release doesn't become healthy, the old one starts again on the same data.", move.Volume)
			}
			notes = append(notes, Note{
				Reason: reason, Ref: it.ref, Names: []string{move.From, move.To, move.Volume},
				Named: true, IfItChanges: true, Message: how,
			})
			continue
		case move.Lowers:
			fcv := ""
			if features != nil && it.id != "" {
				fcv = features(it.id)
			}
			n := Note{
				Reason: "lowers_release", Ref: it.ref, Names: []string{move.From, move.To}, Named: true, IfItChanges: true,
				Message: fmt.Sprintf("%s moves back to %s %s only while its data uses no newer features. Before it moves, Dockwell asks it, and stops there, with nothing changed, if %s can't run them. "+
					"Lower its feature compatibility version to %s first if it's higher", it.ref.Name, move.Engine.Name, move.To, move.To, move.To),
			}
			if database.Above(fcv, move.To) {
				n.Names = append(n.Names, fcv)
				n.Message = fmt.Sprintf("%s's last reading says its data uses %s %s's features, which %s can't run, so applying this stops before it moves, with nothing changed. "+
					"Lower its feature compatibility version to %s first, with setFeatureCompatibilityVersion and confirm: true", it.ref.Name, move.Engine.Name, fcv, move.To, move.To)
			}
			notes = append(notes, n)
			continue
		}
		// A tag that names a major alone runs its newest release, which the agent asks.
		from := move.From
		if !strings.Contains(from, ".") {
			from += ".x"
		}
		notes = append(notes, Note{
			Reason: "raises_features", Ref: it.ref, Names: []string{from, move.To}, Named: true, IfItChanges: true,
			Message: fmt.Sprintf("Before %s moves to %s %s, its feature compatibility version goes up to the release it runs, %s, where it's lower, so its data may use that release's features. "+
				"Undoing this puts back %s, which still runs that data; the release before it can't.", it.ref.Name, move.Engine.Name, move.To, from, from),
		})
		found, _ := database.FromSpec(desired)
		switch {
		case skip:
			notes = append(notes, Note{
				Reason: "no_backup", Ref: it.ref, IfItChanges: true,
				Message: fmt.Sprintf("This move takes no backup of %s first, as you asked. Back up what you can't lose before it", it.ref.Name),
			})
		case found.Volume == "" || found.External:
			notes = append(notes, Note{
				Reason: "unbacked_move", Ref: it.ref, Named: true, IfItChanges: true,
				Message: fmt.Sprintf("%s's data isn't in a volume Dockwell made, so Dockwell can't back it up first. Undoing this puts the old release back, not what the new one changed in its data. "+
					"Back it up yourself before you apply this", it.ref.Name),
			})
		default:
			backUp = append(backUp, resource.Ref{Kind: volumeKind, Scope: it.ref.Scope, Name: found.Volume})
			notes = append(notes, Note{
				Reason: "backup_first", Ref: it.ref, IfItChanges: true,
				Message: fmt.Sprintf("Dockwell backs up %s's volume %s before it changes anything. If the backup fails, the move stops there, with nothing else done", it.ref.Name, found.Volume),
			})
		}
	}
	return notes, backUp, nil
}

func (e *Engine) checkClickHouseBackupAgents(items []item, notes []Note) error {
	for i := range notes {
		note := &notes[i]
		if note.Reason != "clickhouse_major_upgrade" {
			continue
		}
		for j := range items {
			it := &items[j]
			if it.ref != note.Ref {
				continue
			}
			for _, server := range it.placed {
				a, connected := e.agents.Agent(server)
				if !connected {
					return fault.New(ErrInvalid, "The server running %s is disconnected, so Dockwell can't confirm it can take a ClickHouse backup. Reconnect it and plan the upgrade again", it.ref.Name)
				}
				if v, ok := a.(interface{ ClickHouseBackups() bool }); !ok || !v.ClickHouseBackups() {
					return fault.New(ErrInvalid, "The agent running %s can't take a native ClickHouse backup, so it can't upgrade ClickHouse. Update the agent and plan the upgrade again", it.ref.Name)
				}
			}
		}
	}
	return nil
}

// volumeKind is the volumes' kind, which a backup is of (volume.Kind, which this
// package doesn't import).
const volumeKind resource.Kind = "volume"

// withOneBackups adds a dump first of each app's database ones names, alone, as an
// edit of its server's volume made for the app's link, kept as it is (ADR 0084).
func (e *Engine) withOneBackups(ctx context.Context, edits []Edit, ones []OneBackup) ([]Edit, error) {
	out := slices.Clone(edits)
	for _, one := range ones {
		if j := slices.IndexFunc(out, func(ed Edit) bool { return ed.Ref == one.Volume }); j >= 0 {
			// Another database on the same server, which its step dumps alone too, under
			// an ID of its own; or the change edits that volume already, and its own
			// backup covers it whole.
			ed := &out[j]
			if ed.BackupOne != "" && ed.BackupOne != one.Database && !slices.ContainsFunc(ed.BackupAlso, func(o OneBackup) bool { return o.Database == one.Database }) {
				ed.BackupAlso = append(ed.BackupAlso, one)
			}
			continue
		}
		var it item
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			it, err = e.load(ctx, tx, one.Volume)
			return err
		}); err != nil {
			return nil, err
		}
		if it.current == nil {
			continue
		}
		out = append(out, Edit{Ref: one.Volume, Spec: it.current, Backup: true, BackupOne: one.Database, For: one.For})
	}
	return out, nil
}

// withBackups marks each volume to back up first in edits, adding an edit that
// keeps a volume as it is where the proposal doesn't name it.
func (e *Engine) withBackups(ctx context.Context, edits []Edit, refs []resource.Ref) ([]Edit, error) {
	out := slices.Clone(edits)
	for _, ref := range refs {
		if j := slices.IndexFunc(out, func(ed Edit) bool { return ed.Ref == ref }); j >= 0 {
			out[j].Backup = true
			continue
		}
		var it item
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			it, err = e.load(ctx, tx, ref)
			return err
		}); err != nil {
			return nil, err
		}
		if it.current == nil {
			continue
		}
		out = append(out, Edit{Ref: ref, Spec: it.current, Backup: true})
	}
	return out, nil
}

// checkRestores refuses a plan without the step it was made for: an agent from
// before backups ignores a restore or a backup, and would read as having nothing to do.
// Resuming, a restore into a new database whose step has nothing left to do made the
// database already, on what the restore loaded, as the agent's note says (ADR 0106).
func (e *Engine) checkRestores(ctx context.Context, plan *Plan, items []item, resuming bool) error {
	for i := range items {
		it := &items[i]
		for server := range it.backups {
			if step := plan.step(server, it.ref); step == nil || step.BackupFirst == nil || step.BackupFirst.One != it.backupOne || len(step.BackupFirst.Also) != len(it.backupAlso[server]) {
				names, err := e.serverNames(ctx, []string{server})
				if err != nil {
					return err
				}
				return fault.New(ErrInvalid, "%s's agent didn't plan a backup of %s, so it's too old to do one. Update it to the control plane's version, then try again", names[server], it.ref.Name)
			}
		}
		if it.restore == nil {
			continue
		}
		step := plan.step(it.restore.Server, it.ref)
		if step == nil && resuming && it.restore.IntoNew() {
			continue
		}
		if step == nil || step.Restore == nil {
			names, err := e.serverNames(ctx, []string{it.restore.Server})
			if err != nil {
				return err
			}
			return fault.New(ErrInvalid, "%s's agent didn't plan a restore of %s, so it's too old to do one. Update it to the control plane's version, then try again", names[it.restore.Server], it.ref.Name)
		}
		if it.forLink != (resource.Ref{}) {
			if err := e.restoresTheLinks(ctx, it, plan.step(it.restore.Server, it.ref).Restore); err != nil {
				return err
			}
		}
	}
	return nil
}

// takesOne reports an agent that backs up and restores one database alone, as it
// says as it connects.
func takesOne(agent resource.Agent) bool {
	a, ok := agent.(interface{ OneDatabaseBackups() bool })
	return ok && a.OneDatabaseBackups()
}

// restoresTheLinks refuses a restore made for an app's link unless what its server
// plans brings back that link's one database alone: a backup of the whole volume,
// as an agent from before took where it was asked for one database, would take back
// what every other app on the server wrote, on the say of someone who may hold no
// role in their projects (ADR 0084).
func (e *Engine) restoresTheLinks(ctx context.Context, it *item, planned *resource.RestorePlan) error {
	var want string
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		link, err := e.load(ctx, tx, it.forLink)
		if err != nil {
			return err
		}
		if l, ok := link.current.(*resourcev1.Link); ok {
			want = l.GetDatabaseName()
		}
		return nil
	}); err != nil {
		return err
	}
	switch {
	case planned.OneDatabase == "":
		return fault.New(ErrInvalid, "that backup holds the whole of %s, not the database of link %s alone, so it isn't restored for that link: it would take back what every app on the server wrote. Restore it from the server's page", it.ref.Name, it.forLink.Name)
	case want == "" || planned.OneDatabase != want:
		return fault.New(ErrInvalid, "that backup holds the database %s, and link %s reads %s, so it isn't restored for that link. Choose a backup of %s", planned.OneDatabase, it.forLink.Name, cmp.Or(want, "no database of its own"), cmp.Or(want, "the server"))
	}
	return nil
}

// holdsToo is what a change holds while it applies: its items, and for a restore,
// every service in the volume's environment. Its step stops and starts them, so a
// deploy of one that started meanwhile would run on data that's being replaced.
func (e *Engine) holdsToo(ctx context.Context, tx *store.Tx, items []item, move *FleetMove) ([]item, error) {
	held := items
	// A change to who reaches a server waits for its confirmation, and claims the
	// server's access as it does, so only one waits there at a time: two that
	// waited at once would each put back a firewall without the other's change
	// when its timer ran out (ADR 0052).
	claimed := map[string]bool{}
	for i := range items {
		server := items[i].ref.Scope
		if (!e.guardsAccess(items[i].ref.Kind) && !resource.ToolboxNeedsKeep(items[i].toolbox.GetOperation())) || claimed[server] {
			continue
		}
		claimed[server] = true
		held = append(held, item{id: "access " + server, ref: resource.Ref{Kind: "server.access", Scope: server, Name: "this server's firewall"}})
	}
	heldProject := map[string]bool{}
	for i := range items {
		it := &items[i]
		// A cloud change holds the connection of the provider it runs at, so the
		// token can't be replaced or disconnected under it (ADR 0146).
		if provider, err := cloudProviderOf(ctx, tx, it); err != nil {
			return nil, err
		} else if provider != "" && !heldProject[provider] {
			project, err := tx.GetResource(ctx, "cloud.project", it.ref.Scope, provider)
			if err != nil && !errors.Is(err, store.ErrNotFound) {
				return nil, err
			}
			if project.ID != "" {
				name := "the Hetzner Cloud project"
				switch provider {
				case "digitalocean":
					name = "the DigitalOcean connection"
				case "vultr":
					name = "the Vultr connection"
				}
				held = append(held, item{id: project.ID, ref: resource.Ref{Kind: "cloud.project", Scope: it.ref.Scope, Name: name}})
			}
			heldProject[provider] = true
		}
		if it.ref.Kind == pgreplica.Kind {
			replica, _ := it.spec.(*resourcev1.PostgresReplica)
			if replica == nil {
				replica, _ = it.current.(*resourcev1.PostgresReplica)
			}
			if replica != nil {
				ref := resource.Ref{Kind: serviceKind, Scope: it.ref.Scope, Name: replica.GetService()}
				held = append(held, item{id: replica.GetDatabaseId(), ref: ref})
			}
		}
		if it.restore == nil {
			continue
		}
		services, err := tx.ListResources(ctx, items[i].ref.Scope, "service")
		if err != nil {
			return nil, err
		}
		for j := range services {
			r := &services[j]
			held = append(held, item{id: r.ID, ref: resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}})
		}
	}
	if move != nil {
		for i := range move.CacheReaders {
			reader := &move.CacheReaders[i]
			for _, ref := range []resource.Ref{reader.App, {Kind: linkKind, Scope: reader.App.Scope, Name: reader.Link}} {
				r, err := tx.GetResource(ctx, string(ref.Kind), ref.Scope, ref.Name)
				if errors.Is(err, store.ErrNotFound) || err == nil && r.Spec == nil {
					return nil, fault.New(ErrPlanChanged, "the cache's readers changed. Review the move again")
				}
				if err != nil {
					return nil, err
				}
				held = append(held, item{id: r.ID, ref: ref})
			}
		}
	}

	return held, nil
}

// accessBetween puts the steps of kinds under the firewall's timer after
// every other build and before every other delete, each server's together, in
// their order: a change waits on a server for its confirmation at its last
// such step there, under a timer that starts at its first, so nothing else
// runs while the timer does, neither a slow step of another kind nor another
// server's wait (ADR 0052). Nothing is deleted before the wait, so a change
// nobody confirms rolls back with everything it would have removed still
// there. A rule depends on nothing, so where it runs in the change is free.
func accessBetween[Q any](e *Engine, plan *Plan, builds, deletes []Q, of func(Q) (string, resource.Kind)) []Q {
	var out, after []Q
	access := map[string][]Q{}
	for _, list := range []struct {
		steps []Q
		rest  *[]Q
	}{{builds, &out}, {deletes, &after}} {
		for _, q := range list.steps {
			server, kind := of(q)
			if e.guardsAccess(kind) {
				access[server] = append(access[server], q)
			} else {
				*list.rest = append(*list.rest, q)
			}
		}
	}
	for _, server := range serversOf(plan) {
		out = append(out, access[server]...)
	}
	return append(out, after...)
}

// TouchesAccess says whether a plan changes who reaches a server, or who gets
// onto it: it has a step of a kind under the firewall's timer, or of one that
// decides who gets in, as a fail2ban jail does, so it takes a person and a
// passkey to apply (ADR 0052).
func (e *Engine) TouchesAccess(p *Plan) bool {
	return p != nil && slices.ContainsFunc(p.Resources, func(r ResourcePlan) bool {
		if r.Ref.Kind == fleetmesh.Kind {
			return !r.MeshPathsOnly
		}
		return e.TakesAPerson(string(r.Ref.Kind)) || resource.ToolboxNeedsKeep(r.Toolbox.Proto().GetOperation())
	})
}

// TakesAPerson says whether a step of kind changes who reaches a server, or who
// gets onto it, as TouchesAccess judges a plan by, for one that reads a plan as
// the API gives it (#850's review, L2).
func (e *Engine) TakesAPerson(kind string) bool {
	t, err := e.kinds.Type(resource.Kind(kind))
	return err == nil && resource.TakesAPerson(t)
}

// AccessConfirmer is an agent that can keep a change to its server's firewall
// that waits for its confirmation.
type AccessConfirmer interface {
	ConfirmAccess(ctx context.Context, changeID string) (resource.AccessVerdict, error)
}

// ConfirmAccess confirms a change that waits on a server for its confirmation,
// through that server's agent, and says what the agent did. With a deadline,
// it confirms only the wait that has it, so a confirmation sent again can't
// keep another.
func (e *Engine) ConfirmAccess(ctx context.Context, changeID, server string, deadline time.Time) (resource.AccessVerdict, error) {
	w := e.Awaiting(changeID, server)
	if w == nil || !deadline.IsZero() && !deadline.Equal(w.Deadline) {
		return resource.AccessNotWaiting, nil
	}
	agent, online := e.agents.Agent(server)
	if !online {
		return 0, fault.New(ErrOffline, "the server's agent isn't connected, so nothing can confirm the change there. Its timer puts back the previous settings")
	}
	confirmer, ok := agent.(AccessConfirmer)
	if !ok {
		return 0, errors.New("the server's agent can't confirm a change")
	}
	var reviewed *Record
	if w.SSHAccount != "" {
		var err error
		reviewed, err = e.Change(ctx, changeID)
		if err != nil {
			return 0, err
		}
	}
	verdict, err := confirmer.ConfirmAccess(ctx, changeID)
	if err != nil || verdict != resource.AccessKept || reviewed == nil {
		return verdict, err
	}
	if step := reviewed.Plan.step(server, resource.Ref{Kind: "ssh.config", Scope: server, Name: "default"}); step != nil {
		if err := e.keepSSHRulePorts(ctx, reviewed.Change, server, step.SSHPortMove); err != nil {
			e.logger.ErrorContext(ctx, "couldn't record the kept SSH port in the firewall rules", "change", changeID, "error", err)
			return verdict, &resource.SSHKeepError{Message: "SSH was kept on the server. The control plane couldn't record the new firewall rule ports. Check its disk space and logs, then check the change again."}
		}
	}
	return verdict, nil
}

// guardsAccess says whether a kind applies under the firewall's timer.
func (e *Engine) guardsAccess(kind resource.Kind) bool {
	t, err := e.kinds.Type(kind)
	return err == nil && resource.GuardsAccess(t)
}

// undoRestore plans putting back what a change's restore replaced, which is all
// there is to undo of it: it made no revision. One made for a link is undone for it.
func (e *Engine) undoRestore(ctx context.Context, c store.Change, took *planRead, ref resource.Ref, source *resource.RestoreSource, by By) (*Plan, error) {
	_, _, _, link := restoreIn(took, ref)
	return e.restore(ctx, ref, resource.RestoreSource{Undoes: c.ID, Server: source.Server, HostPath: source.HostPath}, by, "Undo: "+c.Summary, c.ID, wrappedSummary(changesummary.Undo, took.plan), RestoreAs{For: link})
}

// Discard drops a planned change without applying it. It stays on record
// as discarded.
func (e *Engine) Discard(ctx context.Context, changeID string, by By) error {
	enqueuedCI := false
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		c, err := tx.GetChange(ctx, changeID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			return noSuchChange(changeID)
		case err != nil:
			return err
		case c.State != store.ChangePlanned:
			return fault.New(ErrNotPlanned, "%s is %s, and only a planned change can be discarded", changeID, c.State)
		}
		asked := readPlan(c)
		items, err := e.placed(ctx, tx.Tx, c, asked)
		if err != nil {
			return err
		}
		if err := e.checkRoles(ctx, tx.Tx, by.Actor, &c, asked, items, discarding); err != nil {
			return err
		}
		now := e.now()
		if err := tx.SetChangeState(ctx, changeID, store.ChangeDiscarded, "", time.Time{}); err != nil {
			return err
		}
		enqueued, err := tx.EnqueueCIStatusForChange(ctx, changeID, store.CIStatusDiscarded, store.CIStatusEnqueueOpts{
			ChangeURL: e.changeURL(changeID),
			Summary:   "Deploy discarded",
		}, now)
		if err != nil {
			return err
		}
		enqueuedCI = enqueued
		return tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: now, Actor: by.Actor, Action: "change.discarded", Subject: changeID, Detail: changeAuditDetail(c), Surface: by.Via,
		})
	})
	if err != nil {
		return err
	}
	e.published(changeID, store.ChangeDiscarded)
	if enqueuedCI {
		e.notifyCIStatus()
	}
	return nil
}

// askedToRun marks what a rollback asks to run: what the failed change was
// replacing, as that asked it to run, whether or not it got as far as making
// anything. A stop by hand isn't drift (ADR 0021), so what the failed change only
// changed in place stays as it was. What it left alone has no edit here at all.
func askedToRun(c store.Change, edits []Edit) {
	took, err := DecodePlan(c.Plan)
	if err != nil {
		return
	}
	for i := range edits {
		for s := range took.Servers {
			for j := range took.Servers[s].Steps {
				step := &took.Servers[s].Steps[j]
				edits[i].Run = edits[i].Run || step.Ref == edits[i].Ref && step.Action == resource.ActionReplace
			}
		}
	}
}

// reverse returns the edits that put back what a change's revisions
// replaced, where they ran, refusing any resource that has changed again
// since.
func (e *Engine) reverse(ctx context.Context, changeID string) ([]Edit, error) {
	var edits []Edit
	err := e.db.View(ctx, func(tx *store.Tx) error {
		revs, err := tx.RevisionsOf(ctx, changeID)
		if err != nil {
			return err
		}
		// What the change took in through a value it changed isn't undone as an edit:
		// the undo takes it in again, through the value it puts back (ADR 0084).
		c, err := tx.GetChange(ctx, changeID)
		if err != nil {
			return err
		}
		followed := map[resource.Ref]bool{}
		for j := range c.Items {
			if ci := &c.Items[j]; ci.Follows {
				followed[resource.Ref{Kind: resource.Kind(ci.Kind), Scope: ci.Scope, Name: ci.Name}] = true
			}
		}
		if reviewed, err := readPlan(c).whole(); err == nil {
			markSSHRuleFollowers(reviewed, followed)
		}
		removing := removalIn(readPlan(c)) != nil
		for i := range revs {
			rev := &revs[i]
			ref := resource.Ref{Kind: resource.Kind(rev.Kind), Scope: rev.Scope, Name: rev.Name}
			if removing && cloudEntryRemoved(ref.Kind, rev.Spec) {
				a, err := tx.CloudAsset(ctx, rev.ID)
				if errors.Is(err, store.ErrNotFound) || err == nil && (a.State == "draining" || a.State == "cleanup") {
					continue // The direct DNS cutover is already in effect.
				}
				if err != nil {
					return err
				}
			}
			if followed[ref] {
				continue
			}
			latest, err := tx.GetResource(ctx, rev.Kind, rev.Scope, rev.Name)
			if err != nil {
				return err
			}
			finished, err := onlyFinishedSince(ctx, tx, rev, latest, changeID)
			if err != nil {
				return err
			}
			if latest.Revision != rev.Revision && !finished {
				// What the change added to a set comes out of it as it is now, as a DNS
				// provider's project does, where adding was all the change did (#792).
				if ed, ok, err := e.undoPart(ctx, tx, rev, latest, changeID); err != nil || ok {
					if err != nil {
						return err
					}
					if ed != nil {
						edits = append(edits, *ed)
					}
					continue
				}
				return fault.New(ErrCantUndo, "%s changed again in %s, so %s can't be undone whole. Undo %s first, or edit %s directly", ref, latest.ChangeID, changeID, latest.ChangeID, rev.Name)
			}
			ed := Edit{Ref: ref, Reverses: true}
			if rev.Revision > 1 {
				prev, err := tx.GetRevision(ctx, rev.ID, rev.Revision-1)
				if err != nil {
					return err
				}
				if prev.Spec != nil {
					if ed.Spec, err = e.decode(ctx, tx, store.InRevision(rev.ID, rev.Kind, prev.Revision), prev.Spec); err != nil {
						return err
					}
					if ed.Spec, err = e.pinIfMoved(ctx, tx, rev, prev.Revision, ed.Spec); err != nil {
						return err
					}
					if ed.Servers, err = inFleet(ctx, tx, ref, rev.ID, prev.Revision, changeID); err != nil {
						return err
					}
				}
			}
			edits = append(edits, ed)
		}
		// Data the change moved into a volume moves back into the one it came from,
		// which the change deleted, as the undo makes that again (ADR 0084, #572).
		for _, moved := range movesIn(readPlan(c)) {
			if j := slices.IndexFunc(edits, func(ed Edit) bool { return ed.Ref == moved.from && ed.Spec != nil }); j >= 0 {
				edits[j].MoveFrom = moved.to
			}
		}
		return nil
	})
	return edits, err
}

// onlyFinishedSince says each revision of rev's resource since rev, up to
// latest, came from a change that finished drain changeID, its second step
// (ADR 0147): the drain is undone whole, with them.
func onlyFinishedSince(ctx context.Context, tx *store.Tx, rev *store.Revision, latest store.Resource, changeID string) (bool, error) {
	if latest.Revision <= rev.Revision || latest.ID != rev.ID {
		return false, nil
	}
	for n := rev.Revision + 1; n <= latest.Revision; n++ {
		later, err := tx.GetRevision(ctx, rev.ID, n)
		if err != nil {
			return false, err
		}
		c, err := tx.GetChange(ctx, later.ChangeID)
		if err != nil {
			return false, err
		}
		if p := readPlan(c); p == nil || p.plan == nil || p.plan.Finishes != changeID {
			return false, nil
		}
	}
	return true, nil
}

// undoPart is the undo of rev, a change's revision of a resource changed again since,
// as latest, where its kind takes out only what the change added
// (resource.PartUndoer): nil, and true, where that's out of it already.
func (e *Engine) undoPart(ctx context.Context, tx *store.Tx, rev *store.Revision, latest store.Resource, changeID string) (*Edit, bool, error) {
	t, err := e.kinds.Type(resource.Kind(rev.Kind))
	if err != nil {
		return nil, false, nil //nolint:nilerr // a kind not known here is undone whole, or not
	}
	pu, ok := t.(resource.PartUndoer)
	if !ok || rev.Revision < 2 || rev.Spec == nil || latest.Spec == nil {
		return nil, false, nil
	}
	prev, err := tx.GetRevision(ctx, rev.ID, rev.Revision-1)
	if err != nil || prev.Spec == nil {
		return nil, false, err
	}
	before, err := e.decode(ctx, tx, store.InRevision(rev.ID, rev.Kind, prev.Revision), prev.Spec)
	if err != nil {
		return nil, false, err
	}
	after, err := e.decode(ctx, tx, store.InRevision(rev.ID, rev.Kind, rev.Revision), rev.Spec)
	if err != nil {
		return nil, false, err
	}
	now, err := e.decode(ctx, tx, store.InRevision(latest.ID, latest.Kind, latest.Revision), latest.Spec)
	if err != nil {
		return nil, false, err
	}
	spec, ok := pu.UndoPart(before, after, now)
	if !ok {
		return nil, false, nil
	}
	if proto.Equal(spec, now) {
		return nil, true, nil
	}
	ref := resource.Ref{Kind: resource.Kind(rev.Kind), Scope: rev.Scope, Name: rev.Name}
	servers, err := inFleet(ctx, tx, ref, rev.ID, latest.Revision, changeID)
	if err != nil {
		return nil, false, err
	}
	// Made from latest, so a change between this read and the plan makes it stale,
	// to be planned again, rather than dropped (#792's re-check, L9).
	return &Edit{Ref: ref, Reverses: true, Spec: spec, Servers: servers, Base: latest.Revision}, true, nil
}

// pinIfMoved is spec, of an earlier revision, pinned to what that revision ran if
// its tag is the one rev names and rev ran something else: going back to the tag
// alone would run the image it's going back from.
func (e *Engine) pinIfMoved(ctx context.Context, tx *store.Tx, rev *store.Revision, earlier int, spec proto.Message) (proto.Message, error) {
	namer, ok := e.imageNamer(resource.Kind(rev.Kind))
	if !ok || rev.Spec == nil || docker.IsBuilt(namer.ImageOf(spec)) {
		return spec, nil
	}
	now, err := e.decode(ctx, tx, store.InRevision(rev.ID, rev.Kind, rev.Revision), rev.Spec)
	if err != nil {
		return nil, err
	}
	if resource.BareImage(namer.ImageOf(now)) != resource.BareImage(namer.ImageOf(spec)) {
		return spec, nil
	}
	ran, err := tx.Deployments(ctx, rev.ID, earlier)
	if err != nil {
		return nil, err
	}
	last, err := tx.Deployments(ctx, rev.ID, rev.Revision)
	if err != nil {
		return nil, err
	}
	digest, moved := oneDigest(ran), oneDigest(last)
	if digest == "" || moved == "" || digest == moved {
		return spec, nil
	}
	out := proto.Clone(spec)
	namer.SetImage(out, resource.PinnedImage(namer.ImageOf(spec), digest))
	return out, nil
}

// whatRunner returns a kind as a WhatRunner, if it is one.
func (e *Engine) whatRunner(kind resource.Kind) (resource.WhatRunner, bool) {
	t, err := e.kinds.Type(kind)
	if err != nil {
		return nil, false
	}
	w, ok := t.(resource.WhatRunner)
	return w, ok
}

// imageNamer returns a kind as an ImageNamer, if it is one.
func (e *Engine) imageNamer(kind resource.Kind) (resource.ImageNamer, bool) {
	t, err := e.kinds.Type(kind)
	if err != nil {
		return nil, false
	}
	n, ok := t.(resource.ImageNamer)
	return n, ok
}

// oneDigest is the digest every deployment that knows one ran, or nothing if they
// differ or none knows.
func oneDigest(deployments []store.Deployment) string {
	out := ""
	for i := range deployments {
		switch d := deployments[i].Digest; {
		case d == "":
		case out == "":
			out = d
		case d != out:
			return ""
		}
	}
	return out
}

// inFleet returns where a revision ran, on the servers still in the fleet:
// putting it back places nothing on a removed server. If every server it
// ran on was removed, there is nowhere to put it back.
func inFleet(ctx context.Context, tx *store.Tx, ref resource.Ref, resourceID string, revision int, changeID string) ([]string, error) {
	placed, err := tx.Placement(ctx, resourceID, revision)
	if err != nil {
		return nil, err
	}
	var out, gone []string
	for _, s := range placed {
		removed, err := serverGone(ctx, tx, s)
		switch {
		case err != nil:
			return nil, err
		case removed:
			gone = append(gone, s)
		default:
			out = append(out, s)
		}
	}
	if len(placed) > 0 && len(out) == 0 {
		return nil, fault.New(ErrCantUndo, "before %s, %s ran on %s, which %s removed from the fleet, so there's nowhere to put it back. Edit %s directly instead",
			changeID, ref.Name, human.List(gone), wasOrWere(len(gone)), ref.Name)
	}
	return out, nil
}

// withinUndoWindow refuses undoing a change applied more than UndoWindow ago.
func (e *Engine) withinUndoWindow(c store.Change) error {
	if age := e.now().Sub(c.AppliedAt); age > UndoWindow {
		return fault.New(ErrCantUndo, "%s was applied %s ago, and changes can be undone for %s. Edit the resources directly instead",
			c.ID, days(age), days(UndoWindow))
	}
	return nil
}

// stillUndoable refuses an undo applied past the window it was proposed in. Applying
// plans again, which sends what it puts back to every server it goes to, and the window
// is what says they still have that (ADR 0022), so this comes before anything is sent.
// Reverts alone doesn't make an undo: a rollback a person asks for has it too, and goes
// back any distance.
func (e *Engine) stillUndoable(ctx context.Context, tx *store.Tx, c store.Change, asked *planRead) error {
	if c.Reverts == "" {
		return nil
	}
	plan, err := asked.whole()
	if err != nil {
		return err
	}
	if plan.RollsBackTo != 0 {
		return nil
	}
	undone, err := tx.GetChange(ctx, c.Reverts)
	if err != nil {
		return err
	}
	return e.withinUndoWindow(undone)
}

// Undo plans putting back everything an applied change did. Apply the
// plan to carry it out.
func (e *Engine) Undo(ctx context.Context, changeID string, by By) (*Plan, error) {
	var c store.Change
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		c, err = tx.GetChange(ctx, changeID)
		return err
	}); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, noSuchChange(changeID)
		}
		return nil, err
	}
	// A restore that failed may have left a volume it couldn't put right, and undoing
	// it is the way back: its server says if there's nothing to undo.
	took := readPlan(c)
	if m := fleetMoveIn(took); m != nil && c.State == store.ChangeApplied && !IsRollback(c) {
		return e.PlanFleetMove(ctx, m.Service, m.Source, c.ID, by)
	}
	ref, source, restores := restoring(c, took)
	// An upgrade stays installed: what a change installed can't be taken back,
	// and its plan said so (ADR 0064).
	if took.any(func(r *ResourcePlan) bool { return r.Install != nil }) {
		return nil, fault.New(ErrCantUndo, "installing updates can't be undone: what %s installed stays installed. Install an older version over SSH if one is needed", changeID)
	}
	// What a change did beside the servers, as on GitHub, stays done (ADR 0098).
	if why := noUndo(took); why != "" {
		return nil, fault.New(ErrCantUndo, "%s", why)
	}
	if took.any(func(r *ResourcePlan) bool { return r.Reboot != nil }) {
		return nil, fault.New(ErrCantUndo, "a reboot can't be undone: %s rebooted its server, and nothing it changed is to put back", changeID)
	}
	if took.any(func(r *ResourcePlan) bool { return r.AgentUpgrade != nil }) {
		return nil, fault.New(ErrCantUndo, "an agent's upgrade can't be undone: %s upgraded the agent, which stays at its new version. Run the install script with --version and --downgrade over SSH if an older one is needed", changeID)
	}
	if removes := removalIn(took); removes != nil {
		return nil, fault.New(ErrCantUndo, "a removal can't be undone: %s took %s out of the fleet. Join it again with a new ticket from Add server", changeID, cmp.Or(removes.Name, removes.Server))
	}
	if took.plan != nil && (took.plan.PreviewTeardown || took.plan.PreviewTeardownInfo != nil) {
		return nil, fault.New(ErrCantUndo, "a preview teardown cannot be undone because its volumes were removed immediately. Open a new preview generation instead")
	}
	if took.any(func(r *ResourcePlan) bool { return r.Unit != nil }) {
		return e.undoUnits(ctx, c, took.plan, by)
	}
	if took.any(func(r *ResourcePlan) bool { return r.Panel != nil }) {
		return e.undoPanels(ctx, c, took.plan, by)
	}
	if c.State != store.ChangeApplied && (c.State != store.ChangeFailed || !restores) {
		return nil, fault.New(ErrCantUndo, "%s is %s, and only applied changes can be undone", changeID, c.State)
	}
	if err := e.withinUndoWindow(c); err != nil {
		return nil, err
	}
	if took.plan.HasSSHKeys() {
		return e.undoSSHKeys(ctx, c, took.plan, by)
	}
	if restores {
		return e.undoRestore(ctx, c, took, ref, source, by)
	}
	edits, err := e.reverse(ctx, changeID)
	if err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return nil, fault.New(ErrCantUndo, "%s made no revisions, so there's nothing to undo", changeID)
	}
	if restoresRemovedPostgresReplica(took, edits) {
		return nil, fault.New(ErrCantUndo, "%s", pgreplica.RemovalNeedsNewPlan)
	}
	var previewEnvName string
	var inPreview bool
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		previewEnvName, inPreview = e.touchesPreviewEnvironment(ctx, tx, edits)
		return nil
	}); err != nil {
		return nil, err
	}
	if inPreview {
		return nil, fault.New(ErrCantUndo, "changes in preview environment %s cannot be undone. Redeploy or Close the preview instead", previewEnvName)
	}
	plan, err := took.whole()
	if err != nil {
		return nil, err
	}
	notes, err := e.undoNotes(ctx, plan)
	if err != nil {
		return nil, err
	}
	return e.propose(ctx, Proposal{Summary: "Undo: " + c.Summary, SummaryMessage: wrappedSummary(changesummary.Undo, plan), Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes, NamesAt: c.CreatedAt}, changeID, true)
}

// undoNotes says what an undo can't put back, from what the undone plan said
// when it ran. The plan that took no backup is the only one to know it took none.
func (e *Engine) undoNotes(ctx context.Context, undone *Plan) ([]Note, error) {
	var notes []Note
	for i := range undone.Notes {
		n := &undone.Notes[i]
		if n.Reason == "backup_first" {
			taken, err := e.backupsTaken(ctx, undone)
			if err != nil {
				return nil, err
			}
			notes = append(notes, undoBackupNote(n.Ref, taken))
		}
		if n.Reason == "no_backup" {
			notes = append(notes, Note{
				Reason:  "undo_no_backup",
				Message: "This puts the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it, and no backup was taken. Back up what you can't lose first, or stay on the new version",
				Ref:     n.Ref,
			})
		}
	}
	return notes, nil
}

// backupsTaken reads the backups a plan took that are still on record, oldest first.
func (e *Engine) backupsTaken(ctx context.Context, plan *Plan) ([]store.Backup, error) {
	var taken []store.Backup
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for i := range plan.Resources {
			for _, id := range plan.Resources[i].Backups {
				b, err := tx.GetBackup(ctx, id)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if b.State == store.BackupDone {
					taken = append(taken, b)
				}
			}
		}
		return nil
	})
	slices.SortFunc(taken, func(a, b store.Backup) int { return a.StartedAt.Compare(b.StartedAt) })
	return taken, err
}

// undoBackupNote says which backups hold the data an undo leaves behind, by ID and when.
// Names has when first, then the IDs, for a surface with words of its own.
func undoBackupNote(ref resource.Ref, taken []store.Backup) Note {
	const leaves = "This puts the old version back, not its data. If the new version changed that data, such as with a migration, the old one may refuse it or misread it. "
	if len(taken) == 0 {
		return Note{Reason: "undo_backup_first", Ref: ref, Message: leaves + "The backup the upgrade took first is gone, so back up what you can't lose before this"}
	}
	ids := make([]string, len(taken))
	for i := range taken {
		ids[i] = taken[i].ID
	}
	when := taken[0].StartedAt.UTC()
	return Note{
		Reason: "undo_backup_first", Ref: ref, Names: append([]string{when.Format(time.RFC3339)}, ids...),
		Message: leaves + "The upgrade backed it up first, in " + human.List(ids) + ", on " + when.Format("2006-01-02 15:04") + " UTC: restore that from Backups after this",
	}
}

// Drift is a resource that doesn't match its latest revision.
type Drift struct {
	ID  string // the resource's
	Ref resource.Ref
	// Server is the one that reported it.
	Server string
	// Revision is the latest revision, which the server should match.
	Revision int
	// Missing means the resource is gone from the server.
	Missing bool
	// Changes go from the latest revision to what the server has.
	Changes  []resource.Change
	Observed proto.Message
}

// Drift compares every resource a server should have, its own and those
// deployed on it, with what it actually has.
func (e *Engine) Drift(ctx context.Context, server string) ([]Drift, error) {
	names, err := e.serverNames(ctx, []string{server})
	if err != nil {
		return nil, err
	}
	name := names[server]
	agent, online := e.agents.Agent(server)
	if !online {
		return nil, fault.New(ErrOffline, "%s isn't connected, so its drift can't be checked. Check it again once its agent reconnects", name)
	}
	var resources []store.Resource
	var desired []proto.Message
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		if resources, err = tx.ListPlaced(ctx, server); err != nil {
			return err
		}
		desired = make([]proto.Message, len(resources))
		for i, r := range resources {
			if desired[i], err = e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	refs := make([]resource.Ref, len(resources))
	for i, r := range resources {
		refs[i] = resource.Ref{Kind: resource.Kind(r.Kind), Scope: r.Scope, Name: r.Name}
	}
	if len(refs) == 0 {
		return nil, nil
	}
	if c, ok := agent.(resource.ReadChecker); ok {
		want := make([]resource.Desired, len(refs))
		for i := range refs {
			want[i] = resource.Desired{Ref: refs[i], Spec: desired[i]}
		}
		if err := c.CheckRead(want); err != nil {
			return nil, &AgentError{Server: name, Doing: "check drift", Err: err}
		}
	}
	observed, err := agent.Observe(ctx, refs)
	if err != nil {
		return nil, &AgentError{Server: name, Doing: "check drift", Err: err}
	}
	var out []Drift
	for i, r := range resources {
		// Agents normalize what they observe, so only real differences
		// are unequal.
		// What only the control plane keeps, the server never had.
		want := e.kinds.AsObserved(refs[i].Kind, e.kinds.OnServer(refs[i].Kind, desired[i]))
		if resource.Equal(want, observed[i]) {
			continue
		}
		d := Drift{ID: r.ID, Ref: refs[i], Server: server, Revision: r.Revision, Observed: observed[i], Missing: observed[i] == nil}
		if !d.Missing {
			d.Changes = hideInDrift(resource.Diff(want, observed[i]), want)
		}
		out = append(out, d)
	}
	return out, nil
}

// showsAValue names the command, entrypoint or health check of what an agent reports
// that holds a value of its own environment, or "". An agent reads such a field as
// its names, or as binding.Unread, so this holds should one ever not (ADR 0096):
// keeping it would write the value into a plan.
func showsAValue(observed proto.Message) string {
	var app *resourcev1.Container
	switch s := observed.(type) {
	case *resourcev1.Service:
		app = s.GetApp()
	case *resourcev1.Container:
		app = s
	}
	for _, field := range binding.ReferenceFields {
		if binding.HoldsAValue(binding.WordsOf(app, field), app.GetEnv()) {
			return field
		}
	}
	return ""
}

// hideInDrift masks the values of want's environment in what drift says of its
// command, entrypoint and health check (ADR 0096). An agent reads such a field back
// as names, or as binding.Unread where it can't; this holds should one ever read the
// text Docker has, as one whose record of a taken-on container lost its references
// would. Each of those fields is text a plan shows, and a value is sealed.
func hideInDrift(changes []resource.Change, want proto.Message) []resource.Change {
	var app *resourcev1.Container
	switch s := want.(type) {
	case *resourcev1.Service:
		app = s.GetApp()
	case *resourcev1.Container:
		app = s
	}
	values := make([]string, 0, len(app.GetEnv()))
	for _, v := range app.GetEnv() {
		if v != "" {
			values = append(values, v)
		}
	}
	if len(values) == 0 {
		return changes
	}
	for i := range changes {
		ch := &changes[i]
		for _, field := range binding.ReferenceFields {
			if ch.Path == field || strings.HasSuffix(ch.Path, "."+field) || strings.Contains(ch.Path, field+"[") {
				ch.From, ch.To = binding.Hide(ch.From, values), binding.Hide(ch.To, values)
			}
		}
	}
	return changes
}

// Revert plans putting a drifted resource back to its latest revision.
func (e *Engine) Revert(ctx context.Context, d Drift, by By) (*Plan, error) {
	var it item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		it, err = e.load(ctx, tx, d.Ref)
		return err
	}); err != nil {
		return nil, err
	}
	words := changesummary.New(changesummary.RevertToRevision, map[string]string{"name": d.Ref.Name, "revision": strconv.Itoa(it.base)})
	// The latest revision's own values, which nobody chose now: no
	// rotation, only what the server needs to match it again.
	return e.propose(ctx, Proposal{Summary: changesummary.English(words), SummaryMessage: words, Actor: by.Actor, Via: by.Via, Edits: []Edit{{Ref: d.Ref, Spec: it.current}}}, "", false)
}

// Adopt plans keeping what a server has for a drifted resource: a new
// revision that matches it, with nothing to do on the server.
func (e *Engine) Adopt(ctx context.Context, d Drift, by By) (*Plan, error) {
	if err := e.checkSameElsewhere(ctx, d); err != nil {
		return nil, err
	}
	var it item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		it, err = e.load(ctx, tx, d.Ref)
		return err
	}); err != nil {
		return nil, err
	}
	if field := showsAValue(d.Observed); field != "" {
		return nil, fault.New(ErrInvalid, "%s's %s on its server holds a value of its environment, so keeping it would write that value into a plan. Change it from Dockwell instead, or revert it",
			d.Ref.Name, field)
	}
	words := changesummary.New(changesummary.KeepOutsideChanges, map[string]string{"name": d.Ref.Name})
	// What the server runs already, so nothing restarts, with what only the control
	// plane keeps put back where it still holds.
	kept := keepExternalTag(it.current, e.kinds.Readopted(d.Ref.Kind, it.current, d.Observed))
	return e.propose(ctx, Proposal{Summary: changesummary.English(words), SummaryMessage: words, Actor: by.Actor, Via: by.Via, Edits: []Edit{{Ref: d.Ref, Spec: kept, Observed: true}}}, "", false)
}

// checkSameElsewhere refuses keeping what one server has of a kind that keeps
// something (resource.Keeper) while another server it's on has something else. A plan
// sends a spec to every server it would run on, before anyone applies it, so that
// server's agent would hear what the first has, such as a password made by hand, and
// could only refuse it, as Docker can't change a volume (ADR 0022). Asking each what
// it has sends it nothing. A server removed from the fleet isn't asked, as nothing runs
// there any more, and it would read as away for good.
func (e *Engine) checkSameElsewhere(ctx context.Context, d Drift) error {
	if _, ok := e.keeper(d.Ref.Kind); !ok || d.Missing {
		return nil
	}
	var it item
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		it, err = e.load(ctx, tx, d.Ref)
		return err
	}); err != nil {
		return err
	}
	others := slices.DeleteFunc(it.targets(), func(s string) bool { return s == d.Server })
	names, err := e.serverNames(ctx, append([]string{d.Server}, others...))
	if err != nil {
		return err
	}
	here := names[d.Server]
	for _, s := range others {
		agent, online := e.agents.Agent(s)
		if !online {
			return fault.New(ErrOffline, "%s isn't connected, so Dockwell can't tell whether it has %s as %s does. Try again once it reconnects", names[s], d.Ref.Name, here)
		}
		observed, err := agent.Observe(ctx, []resource.Ref{d.Ref})
		if err != nil {
			return &AgentError{Server: names[s], Doing: "check drift", Err: err}
		}
		if !resource.Equal(d.Observed, observed[0]) {
			return fault.New(ErrInvalid, "%s on %s differs from what %s has, so it can't be kept: a plan would send it to %s, which can't change what it has. Make them the same, then keep this again, or revert it on %s",
				d.Ref.Name, here, names[s], names[s], here)
		}
	}
	return nil
}

func encodeOrNil(m proto.Message) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	return resource.Encode(m)
}

// days writes a long duration the way the plan sheet does: "7 days", or
// "7 days and 3 hours" when the hours matter.
func days(d time.Duration) string {
	n, h := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour)
	out := plural(n, "day")
	if h > 0 {
		out += " and " + plural(h, "hour")
	}
	return out
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

// FleetOf is what a plan does to the fleet as a whole, as store.Change.Fleet says
// it: a fleet action, by its host step (ADR 0094); taking a server out; moving or
// rebalancing replicas between servers (ADR 0118); a domain's fleet ingress turned
// on or off (ADR 0120); or the private network. Empty for any other
// plan. Migration 0072 says the same of the changes before it, from their plans
// (ADR 0130).
func FleetOf(plan *Plan) string {
	has := func(f func(*ResourcePlan) bool) bool {
		return slices.ContainsFunc(plan.Resources, func(r ResourcePlan) bool { return f(&r) })
	}
	switch {
	case plan.HasSSHKeys():
		return store.FleetSSHKeys
	case plan.HasDockerUpgrade():
		return store.FleetDockerUpgrade
	case has(func(r *ResourcePlan) bool { return r.AgentUpgrade != nil }):
		return store.FleetAgentUpgrade
	case has(func(r *ResourcePlan) bool { return r.Reboot != nil }):
		return store.FleetReboot
	case has(func(r *ResourcePlan) bool { return r.Install != nil }):
		return store.FleetInstallUpdates
	case has(func(r *ResourcePlan) bool { return r.Unit != nil }):
		return store.FleetSystemService
	case plan.Removes != nil:
		return store.FleetRemoveServer
	case plan.FleetMove != nil, plan.LossMove != nil, len(plan.Drains) > 0,
		slices.ContainsFunc(plan.Notes, func(n Note) bool { return n.Reason == "loss_rebalance" }):
		// A replica rebalanced is a move too: PlanRebalance notes it so (ADR 0118).
		return store.FleetMove
	case has(fleetIngressSwitched):
		return store.FleetDomain
	case has(func(r *ResourcePlan) bool { return r.Ref.Kind == fleetmesh.Kind }):
		return store.FleetPrivateNetwork
	}
	return ""
}

// fleetIngressSwitched reports a route's fleet ingress turned on or off, as its plan
// records it from the route's fleet mode (FleetIngress), or, for a plan from before
// that, as a field only a fleet route has, its sign-in key's fingerprint or its
// fleet address slot, added or removed (ADR 0120). Any other edit of a route, a
// fleet route's included, isn't the fleet's.
func fleetIngressSwitched(r *ResourcePlan) bool {
	if r.Ref.Kind != "route" {
		return false
	}
	return r.FleetIngress != "" || slices.ContainsFunc(r.Changes, func(c resource.Change) bool {
		return (c.Path == "fleet.sign_in_key_fingerprint" || c.Path == "fleet.address_slot") && (c.Op == resource.OpAdded || c.Op == resource.OpRemoved)
	})
}

// fleetIngressOf is what a route's edit does to its fleet ingress, from its fleet
// mode before and after: "on", "off", or empty for neither, or for a route
// deleted, which takes its domain away rather than serving it otherwise.
func fleetIngressOf(ref resource.Ref, before, after proto.Message) string {
	if ref.Kind != "route" {
		return ""
	}
	was, _ := before.(*resourcev1.Route)
	is, _ := after.(*resourcev1.Route)
	if is == nil {
		return ""
	}
	switch on, wasOn := is.GetFleet() != nil, was.GetFleet() != nil; {
	case on && !wasOn:
		return "on"
	case wasOn && !on:
		return "off"
	}
	return ""
}

// FirstStartRetryEvent is the structured JSON payload stored in an audit
// event's Detail column for ActionFirstStartRetried.
type FirstStartRetryEvent struct {
	ChangeID string `json:"change_id"`
	Step     int    `json:"step"`
	ExitCode int    `json:"exit_code"`
	Attempt  int    `json:"attempt"`
}

// ReadFirstStartRetry parses the structured Detail of an ActionFirstStartRetried
// audit event. It returns false for legacy free-text rows or malformed JSON.
func ReadFirstStartRetry(detail string) (FirstStartRetryEvent, bool) {
	if !strings.HasPrefix(detail, "{") {
		return FirstStartRetryEvent{}, false
	}
	var out FirstStartRetryEvent
	if err := json.Unmarshal([]byte(detail), &out); err != nil {
		return FirstStartRetryEvent{}, false
	}
	if out.Attempt <= 0 && out.ExitCode == 0 && out.ChangeID == "" {
		return FirstStartRetryEvent{}, false
	}
	return out, true
}
