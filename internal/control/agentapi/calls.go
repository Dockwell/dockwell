// SPDX-License-Identifier: AGPL-3.0-only

package agentapi

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/known/durationpb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/health"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/registry"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	containerkind "github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/resourcepb"
	volumekind "github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/secrets"
)

// How long a call may take when its caller sets no deadline. Planning and
// observing read the server; applying may pull an image or wait for a
// health check.
const (
	PlanTimeout     = time.Minute
	ObserveTimeout  = time.Minute
	RememberTimeout = time.Minute
)

// ApplyTimeout is how long any step may take, on top of its own budget. Agents
// take it as they're made, so a test shortens it first.
var ApplyTimeout = 10 * time.Minute

// ErrLost means a server's stream ended while a call on it was waiting
// for its result. The call may or may not have run. It is resource.ErrLost,
// which the engine knows.
var ErrLost = resource.ErrLost

// reconnectGrace is how long a call that an agent refused, because it is
// moving to a new stream, waits for the new one once the old one ends.
const reconnectGrace = 30 * time.Second

// MoveGrace is how long a server whose agent is moving to a new stream, as it does
// each time its certificate is renewed, goes on reading as connected, and how long a
// read waits for it, before it reads as offline. An agent is back within a second
// unless something is wrong, and this leaves room for its first retries, which back
// off from a second.
const MoveGrace = 10 * time.Second

// ErrMoving is a call the agent refused without running it, or a read it stopped,
// because it is moving to a new stream. What it was doing can go on over the next.
var ErrMoving = errors.New("the agent is moving to a new stream")

// Agents reaches each connected server's agent over its stream, with the
// calls the engine makes: plan, apply and observe. It is the engine's
// revision.Agents. Each call carries an ID, so results can come back in
// any order, and a timeout; a caller that gives up cancels it on the
// agent. See docs/adr/0017-the-change-api-and-the-agent-stream.md.
type Agents struct {
	drainStatus func(string, *dockwellv1.DrainStatus)
	// skew is how far each server's clock is ahead of this one's, from its
	// latest sample (ADR 0141 section 7).
	skewMu sync.Mutex
	skew   map[string]time.Duration
	kinds  *resource.Registry
	logger *slog.Logger
	// applyTimeout is ApplyTimeout as the Agents were made.
	applyTimeout time.Duration
	moveGrace    time.Duration
	// values finds the values of the variables and secrets a service uses,
	// for the server it is about to run on.
	values resource.Values
	// naming says what names values on a server, for agents that don't write them in.
	naming Naming
	// logins picks the registry login a pull signs in with (ADR 0086).
	logins Logins
	// gitAuth asks for what fetches a build's private repository (ADR 0098).
	gitAuth GitAuth
	// gitPack fetches a verified Git pack on the control plane for a build or
	// detection that uses an SSH deploy key (ADR 0113).
	gitPack            GitPackFetcher
	dockerBuildGitAuth GitAuth
	// scopes says what people call an environment, which its services'
	// containers are named after.
	scopes ScopeNamer

	// kicks close as their server is removed, so every stream of its agent's other
	// than its main one, a terminal's, a forward's or a transfer's, ends at once too
	// (ADR 0090). Under mu.
	kicks map[string]chan struct{}

	mu            sync.Mutex
	sessions      map[string]*Session      // the newest stream of each server
	uploads       map[uint64]*upload       // logs calls under way, by their streams
	links         map[uint64]*TerminalLink // terminals' attachments under way, by their streams
	forwards      map[uint64]*forwardLink  // forwarded connections waiting for their streams
	transfers     map[uint64]*transfer     // uploads' writes and downloads under way, by their streams
	onConnect     []func(server string)
	beforeConnect func(*Session)
	previewReport func(*Session, *agentv1.PreviewSleep)
	// opened is closed, and made again, whenever a session opens, for the
	// calls waiting for a server's next stream.
	opened chan struct{}
	// moved is when a server's last stream ended, for an agent that said it was
	// moving to a new one and hasn't opened it yet.
	moved map[string]time.Time
	// domains is what each server last said of its routes' domains. It
	// outlives the server's stream, so an offline server shows what it last
	// said, and it is lost with the control plane, as the agent says it again
	// when its stream opens.
	domains map[string][]*dockwellv1.DomainStatus
	// ingress is what each server last said of its ingress.
	ingress map[string]*dockwellv1.IngressStatus
	// health is what each server last said of its services, and health hears
	// each report. It outlives the stream as domains does.
	health        map[string]health.Report
	healthHearer  func(server string, instances []*dockwellv1.InstanceHealth)
	saveHearer    func(server string, ended *agentv1.SaveEnded)
	archiveHearer func(server string, ended *agentv1.ArchiveJobEnded)
	buildHearer   func(server string, u *agentv1.BuildUpdate)
	// pace is how often agents should send stats, as last set, and paceGen counts
	// each setting, so a stream never hears an older pace after a newer one. Zero
	// before it's set, when the welcome's pace stands.
	pace       time.Duration
	paceGen    uint64
	runsHearer func(server string)
	// installing names, for each server, the change whose install of updates runs
	// there now. installsEnded advances after a package install or automatic
	// schedule change so cached update reads expire (ADR 0043).
	installing    map[string]string
	installsEnded map[string]uint64
	// boots is the boot each server's agent last said it was on.
	boots map[string]string
	// terminalHearer hears how each terminal ended.
	terminalHearer func(server string, ended *agentv1.TerminalEnded)
	// reconciledHearer hears what agents did on their own (OnReconciled).
	reconciledHearer func(ctx context.Context, server string, r *agentv1.Reconciled) error
	// failover handles automatic database failover lease renewals, witness reports
	// and Hello generation adoption (ADR 0137).
	failover DatabaseFailoverReceiver
}

// OnDatabaseFailover registers the control-plane handler for automatic database
// failover lease renewals, standby witness reports and Hello adoption (ADR 0137).
func (a *Agents) OnDatabaseFailover(r DatabaseFailoverReceiver) {
	a.mu.Lock()
	a.failover = r
	a.mu.Unlock()
}

func (a *Agents) databaseFailover() DatabaseFailoverReceiver {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	r := a.failover
	a.mu.Unlock()
	return r
}

// NewAgents returns an empty set of agents. kinds reads the specs agents
// send back.
func NewAgents(kinds *resource.Registry, logger *slog.Logger) *Agents {
	return &Agents{
		kinds: kinds, logger: logger, sessions: map[string]*Session{}, uploads: map[uint64]*upload{}, links: map[uint64]*TerminalLink{}, forwards: map[uint64]*forwardLink{}, transfers: map[uint64]*transfer{}, opened: make(chan struct{}), moved: map[string]time.Time{},
		domains: map[string][]*dockwellv1.DomainStatus{}, ingress: map[string]*dockwellv1.IngressStatus{}, health: map[string]health.Report{},
		installing: map[string]string{}, installsEnded: map[string]uint64{}, boots: map[string]string{},
		applyTimeout: ApplyTimeout,
	}
}

// SetMoveGrace sets how long a moving agent reads as connected. Set it
// before serving any agent streams. Zero uses MoveGrace.
func (a *Agents) SetMoveGrace(grace time.Duration) { a.moveGrace = grace }

func (a *Agents) moveGracePeriod() time.Duration {
	if a.moveGrace > 0 {
		return a.moveGrace
	}
	return MoveGrace
}

// OnSaveEnded calls fn with what an agent says of a save that ended after nobody
// was waiting for it. An agent speaks for its own server and nothing more, so what
// it names has to be checked.
func (a *Agents) OnSaveEnded(fn func(server string, ended *agentv1.SaveEnded)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.saveHearer = fn
}

// reportSaveEnded passes on what an agent says of a save.
func (a *Agents) reportSaveEnded(server string, ended *agentv1.SaveEnded) {
	a.mu.Lock()
	hear := a.saveHearer
	a.mu.Unlock()
	if hear != nil {
		hear(server, ended)
	}
}

// OnArchiveJobEnded calls fn when an agent reports that a background compress
// or extract job ended.
func (a *Agents) OnArchiveJobEnded(fn func(server string, ended *agentv1.ArchiveJobEnded)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.archiveHearer = fn
}

// reportArchiveJobEnded passes on what an agent says of a finished archive job.
func (a *Agents) reportArchiveJobEnded(server string, ended *agentv1.ArchiveJobEnded) {
	a.mu.Lock()
	hear := a.archiveHearer
	a.mu.Unlock()
	if hear != nil {
		hear(server, ended)
	}
}

// OnBuild calls fn with each update of how a build on a server is going, in the
// order they come on one stream (ADR 0046). An agent speaks for its own server and
// nothing more, so what it names has to be checked.
func (a *Agents) OnBuild(fn func(server string, u *agentv1.BuildUpdate)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.buildHearer = fn
}

// reportBuild passes on what an agent says of a build.
func (a *Agents) reportBuild(server string, u *agentv1.BuildUpdate) {
	a.mu.Lock()
	hear := a.buildHearer
	a.mu.Unlock()
	if hear != nil {
		hear(server, u)
	}
}

// OnTaskRunsReady calls fn when a server's agent says its scheduled tasks have runs
// the control plane hasn't read (ADR 0053).
func (a *Agents) OnTaskRunsReady(fn func(server string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.runsHearer = fn
}

// reportTaskRunsReady passes on that an agent has runs to read.
func (a *Agents) reportTaskRunsReady(server string) {
	a.mu.Lock()
	hear := a.runsHearer
	a.mu.Unlock()
	if hear != nil {
		hear(server)
	}
}

// OnReconciled has fn hear what each server's agent did, or couldn't do, on its own
// while the control plane was away (ADR 0054), as its stream opens.
func (a *Agents) OnReconciled(fn func(ctx context.Context, server string, r *agentv1.Reconciled) error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.reconciledHearer = fn
}

// reconciled has the hook hear what a server's agent did on its own while the
// control plane was away, and, once it has it, tells the agent, which then drops
// it. What the hook can't keep is sent again on the agent's next stream.
func (a *Agents) reconciled(ctx context.Context, server string, s *Session, r *agentv1.Reconciled) {
	a.mu.Lock()
	fn := a.reconciledHearer
	a.mu.Unlock()
	if fn == nil {
		return
	}
	if err := fn(ctx, server, r); err != nil {
		a.logger.Warn("can't record what a server's agent did on its own while the control plane was away; the agent sends it again when it next connects",
			slog.String("server", server), slog.String("error", err.Error()))
		return
	}
	last := ""
	if entries := r.GetEntries(); len(entries) > 0 {
		last = entries[len(entries)-1].GetId()
	}
	_ = s.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Heard{Heard: &agentv1.Heard{Last: last}}})
}

// OnHealth calls fn with each report of how a server's services are, in the
// order they come on one stream.
func (a *Agents) OnHealth(fn func(server string, instances []*dockwellv1.InstanceHealth)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.healthHearer = fn
}

// ReportHealth keeps what a server says of its services. An agent is trusted with
// its own server and nothing more, so what it says is made fit to show before it
// goes further, as an agent that has been taken over could say anything: it reaches
// a timeline and a terminal. With no time it read Docker, it has said nothing, which
// isn't that nothing runs.
func (a *Agents) ReportHealth(server string, h *agentv1.Health) {
	if h.GetScannedAt() == nil {
		// It hasn't read Docker yet, which says nothing of what runs, but it may say
		// that Docker hasn't answered it, as when it starts with Docker down.
		if h.GetDockerUnreadableSince() == nil {
			return
		}
		a.mu.Lock()
		a.health[server] = health.Report{
			DockerUnreadableSince: h.GetDockerUnreadableSince().AsTime(), ReportedAt: h.GetReportedAt().AsTime(), ReceivedAt: time.Now(),
		}
		a.mu.Unlock()
		return
	}
	instances := fitToShow(h.GetInstances())
	a.mu.Lock()
	report := health.Report{
		Said: true, Instances: instances, ScannedAt: h.GetScannedAt().AsTime(), ReportedAt: h.GetReportedAt().AsTime(), ReceivedAt: time.Now(),
	}
	if h.GetDockerUnreadableSince() != nil {
		report.DockerUnreadableSince = h.GetDockerUnreadableSince().AsTime()
	}
	a.health[server] = report
	hear := a.healthHearer
	a.mu.Unlock()
	if hear != nil {
		hear(server, instances)
	}
}

// fitToShow holds what an agent reports to what its own monitor would send: as many
// containers as it watches, each in one short printable line, and a state the API
// has a name for.
func fitToShow(instances []*dockwellv1.InstanceHealth) []*dockwellv1.InstanceHealth {
	instances = instances[:min(len(instances), health.MaxInstances)]
	for _, i := range instances {
		if i == nil {
			continue
		}
		if _, known := dockwellv1.HealthState_name[int32(i.GetState())]; !known {
			i.State = dockwellv1.HealthState_HEALTH_STATE_UNKNOWN
		}
		i.Container = health.Clean(i.GetContainer(), nil)
		if i.GetLast() != nil {
			i.Last.Output = health.Clean(i.GetLast().GetOutput(), nil)
		}
	}
	return slices.DeleteFunc(instances, func(i *dockwellv1.InstanceHealth) bool { return i == nil })
}

// Health is what a server last said of its services, and whether its agent is
// connected to say more. One moving to a new stream is, for MoveGrace.
func (a *Agents) Health(server string) (report health.Report, connected bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.health[server], a.connectedLocked(server)
}

func (a *Agents) forgetHealth(server string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.health, server)
}

// connectedLocked reports a server's agent connected, or moving to a new stream: what
// it last said stands through a move, as it says it again as the next stream opens,
// which it does within a second unless something is wrong. One that hasn't by
// MoveGrace is gone, and one that went without saying it was moving is gone at once.
func (a *Agents) connectedLocked(server string) bool {
	if _, ok := a.sessions[server]; ok {
		return true
	}
	moved, ok := a.moved[server]
	return ok && time.Since(moved) < a.moveGracePeriod()
}

// Report keeps what a server says of its routes' domains.
func (a *Agents) Report(server string, domains []*dockwellv1.DomainStatus, ingress *dockwellv1.IngressStatus) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.domains[server] = domains
	a.ingress[server] = ingress
}

// Ingress is what a server last said of its ingress, or nil.
func (a *Agents) Ingress(server string) *dockwellv1.IngressStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.ingress[server]
}

// Domain is what a server last said of a domain, and whether its agent is
// connected to say more, as Health has it. The status is nil until it has said.
func (a *Agents) Domain(server, domain string) (status *dockwellv1.DomainStatus, connected bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	connected = a.connectedLocked(server)
	for _, d := range a.domains[server] {
		if d.GetDomain() == domain {
			return d, connected
		}
	}
	return nil, connected
}

// SendValues has the agents send each step the values of the variables and
// secrets its spec uses, from values, sealed to the stream's delivery key.
// Without it, a step that uses any fails.
func (a *Agents) SendValues(values resource.Values) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.values = values
}

// ScopeNamer says what people call a scope, for the names of what agents make in
// it: for an environment, "<project>.<environment>", such as default.production,
// and "" when it can't tell.
type ScopeNamer interface {
	ScopeName(ctx context.Context, scope string) string
}

// NameScopes has plans and steps say what people call the environment of what
// they're about, so a service's containers are named after it (ADR 0035).
// Without it, they're named as Compose names them, after the environment's ID.
func (a *Agents) NameScopes(scopes ScopeNamer) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.scopes = scopes
}

// Naming says which resources name values in what runs on a server, the keeper's
// secrets.Keeper.NamingValues.
type Naming interface {
	NamingValues(ctx context.Context, server string, refs []resource.Ref) ([]resource.Ref, error)
	// TakenOnNamingValues says which of refs were taken on and name values
	// (ADR 0096), the keeper's secrets.Keeper.TakenOnNamingValues.
	TakenOnNamingValues(ctx context.Context, server string, refs []resource.Ref) ([]resource.Ref, error)
}

// CheckNaming has each stream ask naming, of an agent that doesn't say it writes a
// container's references in, which of what it reads, plans and applies names values,
// and refuse those (Session.checkReads). Without it, such an agent is refused all of
// them.
func (a *Agents) CheckNaming(naming Naming) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.naming = naming
}

// OnConnect calls fn, in its own goroutine, each time a server's agent
// connects, each time it can run a kind it couldn't, as when Docker starts
// after it, and each time what held calls up there ended, such as to resume
// what waits for it.
func (a *Agents) OnConnect(fn func(server string)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.onConnect = append(a.onConnect, fn)
}

// Agent returns a server's agent, and whether it is connected now. Calls
// go to the stream that is newest when Agent is called.
func (a *Agents) Agent(server string) (resource.Agent, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[server]
	if !ok {
		return nil, false
	}
	return s, true
}

// Connected returns the servers with an agent connected now.
func (a *Agents) Connected() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return slices.Collect(maps.Keys(a.sessions))
}

// ServerAtAddress names a connected server whose stream comes from addr.
func (a *Agents) ServerAtAddress(addr netip.Addr, except string) string {
	if !addr.IsValid() {
		return ""
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(a.sessions)) {
		s := a.sessions[id]
		if id != except && s.peerAddress == addr.Unmap() {
			return s.name.String()
		}
	}
	return ""
}

// Session returns a server's stream, the one calls go to now, and whether it
// is connected.
func (a *Agents) Session(server string) (*Session, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[server]
	return s, ok
}

// WaitSession waits for a server's agent to be connected, until ctx is done.
func (a *Agents) WaitSession(ctx context.Context, server string) (*Session, error) {
	for {
		a.mu.Lock()
		s, opened := a.sessions[server], a.opened
		a.mu.Unlock()
		if s != nil && !s.moving() {
			return s, nil
		}
		select {
		case <-opened:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// SessionPastMove returns a server's stream, as Session does, and what it does for
// an agent moving to a new stream is wait for that one, for no longer than within:
// a server whose stream has been gone that long reads as not connected at once. An
// agent that went without saying it was moving isn't waited for. A long move, such
// as one waiting for a step under way, is out of time here too, as its agent takes
// no reads until it has moved.
func (a *Agents) SessionPastMove(ctx context.Context, server string, within time.Duration) (*Session, bool) {
	deadline := time.Now().Add(within)
	for {
		a.mu.Lock()
		s, opened, moved := a.sessions[server], a.opened, a.moved[server]
		a.mu.Unlock()
		switch {
		case s != nil && !s.moving():
			return s, true
		case s == nil && moved.IsZero():
			return nil, false
		case s == nil && moved.Add(within).Before(deadline):
			deadline = moved.Add(within)
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, false
		}
		wait := time.NewTimer(left)
		select {
		case <-opened:
		case <-wait.C: // once more, as a stream that opened as the time ran out will do
		case <-ctx.Done():
			wait.Stop()
			return nil, false
		}
		wait.Stop()
	}
}

type sessionPeer struct {
	serial string
	addr   netip.Addr
}

// open starts a session for a stream that has said hello. send writes to
// the stream; Session.close ends the session when the stream does.
func (a *Agents) open(server, name string, hello *agentv1.Hello, send func(*agentv1.ConnectResponse) error, peers ...sessionPeer) *Session {
	s := &Session{
		retiredDatabaseExport: hello.GetRetiredDatabaseExport(),
		previewSleep:          hello.GetPreviewSleep() != nil,
		hasPreviews:           len(hello.GetPreviewSleep().GetPreviews()) > 0,
		agents:                a, sftpBackups: hello.GetSftpBackups(), backupSealVersion: hello.GetBackupSealVersion(), testsSFTPDestinations: hello.GetTestsSftpDestinations(), keepsControlBackups: hello.GetKeepsControlBackups(), guardsWaysIn: hello.GetGuardsWaysIn(), readsUpdates: hello.GetUpdates(), managesFiles: hello.GetManagesFiles(), transfersFiles: hello.GetTransfersFiles(), archivesFiles: hello.GetArchivesFiles(), filesRest: hello.GetFilesRest(), downloadsBackups: hello.GetDownloadsBackups(), managesSSH: hello.GetManagesSsh(), managesFirewall: hello.GetManagesFirewall(), takesOverUFW: hello.GetTakesOverUfw(), guardsDockerUDP: hello.GetGuardsDockerUdp(), readsTerminalCwd: hello.GetReadsTerminalCwd(), externalContainerControls: hello.GetExternalContainerControls(), movesFleetRangeNetworks: hello.GetMovesFleetRangeNetworks(), managedContainerPause: hello.GetManagedContainerPause(), pagesListings: hello.GetPagesListings(), firstPasswords: hello.GetFirstPasswords(), clickHouseBackups: hello.GetClickhouseBackups(), forwards: hello.GetForwards(), drills: hello.GetDrills(), readsOnePanel: hello.GetReadsOnepanel(), terminals: hello.GetTerminals(), sharesTerminals: hello.GetSharesTerminals(), containerTerminals: hello.GetContainerTerminals(), databaseConsole: hello.GetDatabaseConsole(), databaseImports: hello.GetDatabaseImports(), postgresReplicas: hello.GetPostgresReplicas(), databaseFailoverLease: hello.GetDatabaseFailoverLease(), databaseFailoverLeaseProblem: hello.GetDatabaseFailoverLeaseProblem(), databaseFailoverStates: slices.Clone(hello.GetDatabaseFailoverStates()), databaseFailoverSync: hello.GetDatabaseFailoverSync(), databaseFailoverEngines: hello.GetDatabaseFailoverEngines(), portPaths: hello.GetPortPaths(), sameEnvironmentPortChecks: hello.GetSameEnvironmentPortChecks(), cacheSessionRevocation: hello.GetCacheSessionRevocation(), fleetCacheCheck: hello.GetFleetCacheCheck(), databaseReplicaEngines: hello.GetDatabaseReplicaEngines(), fleetVolumes: hello.GetFleetVolumeMoves(), openTerminals: slices.Clone(hello.GetOpenTerminals()), opened: time.Now(), server: server, name: newSessionName(name), version: hello.GetBuild().GetVersion(), send: send, deliveryKey: slices.Clone(hello.GetDeliveryKey()), writesReferences: hello.GetWritesReferences(), makesFolders: hello.GetMakesFolders(), keepsRoutesPrivate: hello.GetKeepsRoutesPrivate(),
		ownSettings: hello.GetOwnSettings(), writesFiles: hello.GetWritesFiles(), mountsSecretFiles: hello.GetMountsSecretFiles(), ownsVolumes: hello.GetOwnsVolumes(), followsPace: hello.GetFollowsPace(), bootID: hello.GetBootId(), actsOnUnits: hello.GetActsOnUnits(), upgradesItself: hello.GetUpgradesItself(), sshKeyRotation: hello.GetSshKeyRotation(), dockerUpgrades: hello.GetDockerUpgrades(), checksInstallLiveRestore: hello.GetChecksInstallLiveRestore(), controlStoreIndependent: hello.GetControlStoreIndependent(), controlStoreProblem: hello.GetControlStoreProblem(), drains: hello.GetDrains(), probesConnections: hello.GetProbesConnections(), readsTunnels: hello.GetReadsTunnels(), makesAppOwners: hello.GetMakesAppOwners(), readsAppPorts: hello.GetReadsAppPorts(), readsSockets: hello.GetReadsSockets(), readsLogWindows: hello.GetReadsLogWindows(), dockerCapabilities: hello.GetDockerCapabilities(), signsIn: hello.GetSignsIn(), restoresRouteSignIn: hello.GetRestoresRouteSignIn(), registryLogins: hello.GetRegistryLogins(), handsBuildLogins: hello.GetBuildLogins(), fleetImages: hello.GetFleetImages(), handsGitAuth: hello.GetBuildGitAuth(), handsGitBundle: hello.GetBuildGitBundle(), links: hello.GetLinks(), oneDatabaseBackups: hello.GetOneDatabaseBackups(),
		followsControlMoves: hello.GetFollowsControlMoves(), loadsCertificates: hello.GetLoadsCertificates(), answersChallenges: hello.GetAnswersChallenges(), looksFleet: hello.GetLooksFleet(), balancesFleet: hello.GetBalancesFleet(), fleetAddress: hello.GetFleetAddress(), fleetAddressProblem: hello.GetFleetAddressProblem(), fleetAddressReason: hello.GetFleetAddressReason(), websiteHandy: hello.GetWebsiteHandy(), hostToolbox: hello.GetHostToolbox(), hostToolboxRecovery: hello.GetHostToolboxRecoveryError(), readsPanels: hello.GetReadsPanels(), stopsPanels: hello.GetStopsPanels(), remakesSwarmApps: hello.GetRemakesSwarmApps(), runsHostAccess: hello.GetRunsHostAccess(), servesRedirects: hello.GetServesRedirects(), checksPanelDomains: hello.GetChecksPanelDomains(), readsTakenReferences: hello.GetReadsTakenReferences(), volumeMoves: hello.GetVolumeMoves(), previewStorage: hello.GetPreviewStorage(), previewSanitizedSeed: hello.GetPreviewSanitizedSeed(),
		pending: map[uint64]chan *agentv1.CallResult{}, progress: map[uint64]func(resource.Activity){}, outcomes: map[uint64]func(resource.Outcome){}, done: make(chan struct{}),
		kicked: make(chan struct{}),
	}
	if len(peers) > 0 {
		s.serial, s.peerAddress = peers[0].serial, peers[0].addr
	}
	if s.peerAddress.IsGlobalUnicast() {
		s.sshAddress = s.peerAddress.String()
	} else {
		// The embedded agent connects over loopback. Its outbound
		// interface is a better fallback for a remote SSH client.
		s.sshAddress = hello.GetInventory().GetOutboundAddress()
	}
	s.setKinds(hello.GetKinds(), hello.GetUnavailable())
	if d := hello.GetDesired(); d != nil {
		s.keeps, s.cache, s.held = true, d.GetCache(), make(map[resource.Ref]int64, len(d.GetHeld()))
		for _, h := range d.GetHeld() {
			s.held[resourcepb.FromRef(h.GetResource())] = h.GetRevision()
		}
	}
	if s.drains != nil && a.beforeConnect != nil {
		a.beforeConnect(s)
	}
	a.mu.Lock()
	// A server back from another boot has moved what was read of its updates, as a
	// reboot finishes what an install left for it.
	if boot := hello.GetBootId(); boot != "" {
		if was := a.boots[server]; was != "" && was != boot {
			a.installsEnded[server]++
		}
		a.boots[server] = boot
	}
	a.sessions[server] = s
	delete(a.moved, server)
	close(a.opened)
	a.opened = make(chan struct{})
	// The pace may have changed since the welcome said it.
	pace, gen := a.pace, a.paceGen
	a.mu.Unlock()
	if gen > 0 {
		go s.tellPace(pace, gen)
	}
	a.connected(server)
	return s
}

// Kick ends a removed server's stream now, rather than at its next check, so no
// call reaches it meanwhile (ADR 0090). Its agent hears it was removed.
func (a *Agents) Kick(server string) {
	a.mu.Lock()
	s := a.sessions[server]
	k := a.kickLocked(server)
	select {
	case <-k:
	default:
		close(k)
	}
	a.mu.Unlock()
	if s != nil {
		s.kickOnce.Do(func() { close(s.kicked) })
	}
}

// kickOf closes as server is removed (Kick).
func (a *Agents) kickOf(server string) <-chan struct{} {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.kickLocked(server)
}

func (a *Agents) kickLocked(server string) chan struct{} {
	if a.kicks == nil {
		a.kicks = map[string]chan struct{}{}
	}
	k := a.kicks[server]
	if k == nil {
		k = make(chan struct{})
		a.kicks[server] = k
	}
	return k
}

// whileIn runs loop, the work of one of an agent's streams other than its main one,
// and returns what it does, unless the stream's server is removed first: then the
// stream is refused at once, as its main one is, and loop ends as the stream does
// (ADR 0090).
func (h *Handler) whileIn(ctx context.Context, peer Peer, loop func() error) error {
	if h.agents == nil {
		return loop()
	}
	done := make(chan error, 1)
	go func() { done <- loop() }()
	kicked := h.agents.kickOf(peer.ServerID)
	for {
		select {
		case err := <-done:
			return err
		case <-kicked:
			kicked = nil
			if _, err := h.auth.CheckConnection(ctx, peer.ServerID, peer.Serial); err != nil {
				return h.refuse(ctx, peer, err)
			}
		}
	}
}

// SetPace tells every agent how often to send stats from now on, as people start
// and stop watching (ADR 0040).
func (a *Agents) SetPace(pace time.Duration) {
	a.mu.Lock()
	a.pace = pace
	a.paceGen++
	gen := a.paceGen
	sessions := slices.Collect(maps.Values(a.sessions))
	a.mu.Unlock()
	for _, s := range sessions {
		// Apart, so a stream that's slow to take a message holds up no other.
		go s.tellPace(pace, gen)
	}
}

// connected runs the OnConnect hooks for server, each in its own
// goroutine: when its agent connects, when it can run more kinds than it
// could, as when Docker starts after the agent, and when what held calls
// up there ended, so what waited for them, such as a rollback, goes on.
func (a *Agents) connected(server string) {
	a.mu.Lock()
	hooks := slices.Clone(a.onConnect)
	a.mu.Unlock()
	for _, fn := range hooks {
		go fn(server)
	}
}

// Session is one stream to a server's agent, and the calls waiting on it.
type Session struct {
	drains      *agentv1.DrainCapabilities
	peerAddress netip.Addr
	sshAddress  string
	serial      string
	agents      *Agents
	server      string
	// name is the server's name, which a rename changes while the stream is up.
	name    *sessionName
	version string
	// kicked closes as the server is removed, which ends its stream at once
	// (ADR 0090), and kickOnce closes it once.
	kicked   chan struct{}
	kickOnce sync.Once

	kindsMu sync.Mutex
	kinds   []resource.Kind
	// unavailable says why the agent can't run a kind it has a driver
	// for, such as Docker not running.
	unavailable map[resource.Kind]string
	// deliveryKey is the stream's own public key, which the values of
	// variables and secrets are sealed to.
	deliveryKey []byte
	// writesReferences says the agent writes a container's references in.
	writesReferences bool
	// makesFolders says the agent makes a mount's missing folder as its owner.
	makesFolders bool
	// keepsRoutesPrivate says the agent's proxy keeps out who a route's access
	// doesn't let in (ADR 0087).
	keepsRoutesPrivate bool
	// signsIn says the agent answers its proxy of who signed in to a route with a
	// provider (ADR 0087).
	signsIn             bool
	restoresRouteSignIn bool
	// ownSettings says the agent sets what a container asks of itself, and
	// writesFiles that it writes the files a container mounts, and ownsVolumes that
	// it gives a volume's empty folder its owner (ADR 0085).
	ownSettings, writesFiles, ownsVolumes, mountsSecretFiles bool
	// servesRedirects says the agent serves a route that answers with a redirect.
	servesRedirects bool
	// guardsWaysIn says the agent asks for a passkey before saving a way in.
	guardsWaysIn bool
	// readsUpdates says the agent reads the server's package updates.
	readsUpdates bool
	// bootID is the boot the agent said it's on; empty from one that doesn't reboot.
	bootID string
	// actsOnUnits says the agent acts on the server's system services and reads its
	// system log (ADR 0082).
	actsOnUnits         bool
	hostToolbox         bool
	hostToolboxRecovery string
	// upgradesItself says the agent runs the install script a change carries to
	// upgrade itself (ADR 0094).
	upgradesItself                          bool
	sshKeyRotation                          bool
	dockerUpgrades, controlStoreIndependent bool
	checksInstallLiveRestore                bool
	controlStoreProblem                     string
	// readsTunnels says the agent reads the Cloudflare tunnels cloudflared runs on
	// its server (ADR 0104).
	readsTunnels bool
	// probesConnections says the agent checks a connection from where an app is
	// (ADR 0099).
	probesConnections bool
	// makesAppOwners says the agent makes a catalog app's owner (ADR 0105).
	makesAppOwners bool
	// readsAppPorts says the agent reads a service's ports and asks each (#791).
	readsAppPorts   bool
	readsLogWindows bool
	// readsSockets says the agent lists live sockets and reads process details.
	readsSockets              bool
	dockerCapabilities        *agentv1.DockerCapabilities
	externalContainerControls bool
	// movesFleetRangeNetworks says the agent moves a bridge its private network
	// leased out of the fleet range (#1060).
	movesFleetRangeNetworks bool
	managedContainerPause   bool
	// databaseConsole says the agent opens database clients inside containers.
	databaseConsole bool
	// databaseImports says the agent stages and imports uploaded database dumps.
	databaseImports              bool
	postgresReplicas             bool
	databaseFailoverLease        bool
	databaseFailoverLeaseProblem string
	databaseFailoverStates       []*agentv1.DatabaseFailoverAgentState
	databaseFailoverSync         bool
	retiredDatabaseExport        bool
	databaseFailoverEngines      bool
	// portPaths says the agent keeps the port paths of links across servers
	// (Hello.port_paths, ADR 0134).
	portPaths                 bool
	previewStorage            bool
	previewSanitizedSeed      bool
	previewSleep              bool
	hasPreviews               bool
	previewSequence           uint64
	sameEnvironmentPortChecks bool
	cacheSessionRevocation    bool
	fleetCacheCheck           bool
	databaseReplicaEngines    bool
	fleetVolumes              bool
	keepsControlBackups       bool
	// followsControlMoves says the agent follows a ControlMoved (ADR 0126).
	followsControlMoves bool
	// registryLogins says the agent signs in to registries with the logins it's
	// sent (ADR 0086).
	registryLogins bool
	// handsBuildLogins says the agent hands a build's registry logins to BuildKit (ADR 0086).
	handsBuildLogins bool
	fleetImages      bool
	// handsGitAuth says the agent hands a build's fetch what it's sent for its
	// private repository (ADR 0098).
	handsGitAuth bool
	// handsGitBundle says the agent accepts a verified Git pack streamed over
	// ReceiveFile for builds and detections with SSH deploy keys (ADR 0113).
	handsGitBundle bool
	// loadsCertificates says the agent serves the certificates the control plane
	// proves by DNS-01 (ADR 0088).
	loadsCertificates bool
	answersChallenges bool
	looksFleet        bool
	// balancesFleet says the agent balances fleet routes across replicas on other
	// servers, as its Hello said (ADR 0120).
	balancesFleet       bool
	fleetAddress        bool
	fleetAddressProblem string
	fleetAddressReason  dockwellv1.FleetAddressReason
	// websiteHandy says the agent supports Caddyfile validation, certificate renewal,
	// certificate reading, and website folder backups.
	websiteHandy bool
	// followsPace says the agent sends stats at the pace each Pace says. One
	// that doesn't is never told one.
	followsPace bool
	// readsOnePanel says the agent reads what 1Panel keeps (ADR 0056).
	readsOnePanel bool
	// readsPanels says the agent reads what Coolify or Dokploy runs (ADR 0089).
	readsPanels bool
	// stopsPanels says the agent stops and starts Coolify's or Dokploy's own
	// containers as a step of a change (ADR 0089).
	stopsPanels bool
	// remakesSwarmApps says the agent waits on Swarm's tasks before a copy of one
	// starts, so the control plane makes Swarm-run apps again through it (ADR 0089).
	remakesSwarmApps bool
	// checksPanelDomains says the agent checks a panel's domains for a handover,
	// and checks the chosen ones again before the proxy stops (ADR 0089).
	checksPanelDomains bool
	// readsTakenReferences says the agent keeps a taken-on container's references,
	// so it reads one whose values were kept by name as names (ADR 0096).
	readsTakenReferences bool
	// runsHostAccess says the agent runs a container's devices, GPUs, security
	// options, the server's processes and sysctls (ADR 0097).
	runsHostAccess bool
	// terminals says the agent opens terminals, and openTerminals which it had
	// as the stream opened, which is then.
	terminals          bool
	containerTerminals bool
	readsTerminalCwd   bool
	sharesTerminals    bool
	openTerminals      []string
	opened             time.Time
	// managesFiles says the agent makes, moves, deletes and puts back files (ADR 0045).
	managesFiles bool
	// pagesListings says a listing goes in name order a page at a time, and takes a name to match.
	pagesListings bool
	// transfersFiles says the agent uploads and downloads them.
	transfersFiles bool
	// archivesFiles says the agent compresses, extracts, and downloads selections as zip.
	archivesFiles    bool
	filesRest        bool
	downloadsBackups bool
	managesSSH       bool
	managesFirewall  bool
	takesOverUFW     bool
	guardsDockerUDP  bool
	// firstPasswords says the agent changes a database's first user's password in
	// it as its service restarts with a new one (ADR 0038).
	firstPasswords    bool
	clickHouseBackups bool
	// links says the agent joins a shared database to an app's link network in place
	// (ADR 0084).
	links bool
	// oneDatabaseBackups says the agent backs up one database alone, and says so in
	// what it reports (ADR 0084).
	oneDatabaseBackups    bool
	sftpBackups           bool
	backupSealVersion     uint32
	testsSFTPDestinations bool
	volumeMoves           bool
	// drills says the agent checks that a backup restores (ADR 0068).
	drills bool
	// forwards says the agent carries a connection to a port a service publishes
	// (ADR 0061).
	forwards bool
	// held is what the agent keeps of its desired state, by resource, as its
	// hello said and each step, remember and forget since has changed it (ADR
	// 0054); cache names the agent's cache, and keeps says whether it keeps any.
	heldMu sync.Mutex
	held   map[resource.Ref]int64
	cache  string
	keeps  bool

	sendMu sync.Mutex
	send   func(*agentv1.ConnectResponse) error
	// ended stops sends once the stream's handler is returning, which
	// must not write to it any more.
	ended bool
	// draining stops calls once the agent said it is moving to a new
	// stream: they go to the next one.
	draining bool

	// paceMu keeps the paces this stream hears in order, and paceGen is the
	// latest it heard.
	paceMu  sync.Mutex
	paceGen uint64

	mu            sync.Mutex
	next          uint64
	pending       map[uint64]chan *agentv1.CallResult
	dockerWatches map[string]chan *agentv1.DockerInventoryChanged
	// progress hears how each pending call is going, where its caller
	// follows it.
	progress map[uint64]func(resource.Activity)
	// outcomes hears what each pending call found out.
	outcomes map[uint64]func(resource.Outcome)
	done     chan struct{}
	closed   bool
}

// setKinds records what the agent says it can run, in its hello or
// after.
// setKinds takes the kinds the agent can run now, and reports whether
// any is new: one it couldn't run before.
func (s *Session) setKinds(kinds []string, unavailable []*agentv1.UnavailableKind) (grew bool) {
	s.kindsMu.Lock()
	defer s.kindsMu.Unlock()
	before := slices.Clone(s.kinds)
	s.kinds = s.kinds[:0]
	for _, k := range kinds {
		s.kinds = append(s.kinds, resource.Kind(k))
		grew = grew || !slices.Contains(before, resource.Kind(k))
	}
	slices.Sort(s.kinds)
	s.unavailable = map[resource.Kind]string{}
	for _, u := range unavailable {
		s.unavailable[resource.Kind(u.GetKind())] = u.GetReason()
	}
	return grew
}

// progressed passes on how a call is going to its caller, if it follows.
func (s *Session) progressed(p *agentv1.CallProgress) {
	s.mu.Lock()
	fn, told := s.progress[p.GetId()], s.outcomes[p.GetId()]
	s.mu.Unlock()
	if o := p.GetOutcome(); o != nil {
		if told != nil {
			told(resource.Outcome{PreviewSeedResult: o.GetPreviewSeedResult(), DockerReceipts: o.GetDockerReceipt(), DockerImageReceipts: o.GetDockerImageReceipt(), LocalImageID: o.GetLocalImageId(), Digest: o.GetDigest(), Previous: o.GetPrevious(), Replacing: o.GetReplacing(), Note: o.GetNote(), Untouched: o.GetUntouched(), Did: resourcepb.DidFrom(o.GetDid()), Backup: backupTaken(o.GetBackup()), Waits: accessWait(o.GetWaits()), FirstStartRetry: firstStartRetry(o.GetFirstStartRetry())})
		}
		return
	}
	if fn != nil {
		fn(resource.Activity{Message: p.GetMessage(), Phase: resource.Phase(p.GetPhase()), Done: p.GetDoneBytes(), Total: p.GetTotalBytes()})
	}
}

var _ resource.Agent = (*Session)(nil)

// next waits for a newer session of old's server than old, as when its
// agent moves to a new stream, until ctx is done, or old has ended and
// reconnectGrace has passed.
func (a *Agents) next(ctx context.Context, old *Session) (*Session, error) {
	ended := old.done
	var grace *time.Timer
	var graceC <-chan time.Time
	defer func() {
		if grace != nil {
			grace.Stop()
		}
	}()
	for {
		a.mu.Lock()
		current, opened := a.sessions[old.server], a.opened
		a.mu.Unlock()
		if current != nil && current != old {
			return current, nil
		}
		select {
		case <-opened:
		case <-ended:
			ended = nil
			grace = time.NewTimer(reconnectGrace)
			graceC = grace.C
		case <-graceC:
			// A stream that opened as the grace ran out still takes the call.
			a.mu.Lock()
			current = a.sessions[old.server]
			a.mu.Unlock()
			if current != nil && current != old {
				return current, nil
			}
			return nil, fault.New(resource.ErrNotConnected, "%s's agent was moving to a new stream and didn't reconnect within %s, so the call didn't run",
				old.name, human.Duration(reconnectGrace))
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// close ends the session: the calls still waiting fail with ErrLost, and
// the server is no longer connected unless a newer stream took over. It
// waits for a send under way, and stops any after it, so the stream's
// handler can return.
func (s *Session) close() {
	s.sendMu.Lock()
	s.ended = true
	moving := s.draining
	s.sendMu.Unlock()
	s.agents.mu.Lock()
	if s.agents.sessions[s.server] == s {
		delete(s.agents.sessions, s.server)
		if moving {
			s.agents.moved[s.server] = time.Now()
		}
	}
	s.agents.mu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.done)
	}
}

// deliver hands a result to the call waiting for it. A result nobody waits
// for, as when its call timed out, is dropped.
func (s *Session) deliver(r *agentv1.CallResult) {
	s.mu.Lock()
	ch, ok := s.pending[r.GetId()]
	delete(s.pending, r.GetId())
	delete(s.progress, r.GetId())
	delete(s.outcomes, r.GetId())
	s.mu.Unlock()
	if ok {
		ch <- r
	}
}

func (s *Session) write(msg *agentv1.ConnectResponse) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.ended {
		return ErrLost
	}
	return s.send(msg)
}

// writeCall sends a call, unless the agent is moving to a new stream.
// Checking under the send lock means a call goes out before Drained or
// not at all, so the agent answers every call it was sent.
func (s *Session) writeCall(msg *agentv1.ConnectResponse) error {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	switch {
	case s.draining:
		return ErrMoving
	case s.ended:
		return ErrLost
	}
	return s.send(msg)
}

// tellPace tells the agent the pace setting gen says, unless it heard a later one
// or doesn't follow a pace.
func (s *Session) tellPace(pace time.Duration, gen uint64) {
	if !s.followsPace {
		return
	}
	s.paceMu.Lock()
	defer s.paceMu.Unlock()
	if gen <= s.paceGen {
		return
	}
	s.paceGen = gen
	// A stream that has ended takes nothing, and its next hears the pace as it opens.
	_ = s.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Pace{Pace: &agentv1.Pace{StatsInterval: durationpb.New(pace)}}})
}

// DiskUseTimeout bounds a disk use call: the agent's own bound, and room for its
// answer to come back.
const DiskUseTimeout = 70 * time.Second

// DiskUse asks the agent what takes the room on the disk that holds Docker's data.
func (s *Session) DiskUse(ctx context.Context) (*dockwellv1.ServerDiskUse, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_DiskUse{DiskUse: &agentv1.DiskUseCall{DockerCleanupProtection: dockerProtection(ctx)}}}, DiskUseTimeout, nil)
	if err != nil {
		return nil, err
	}
	if r.GetDiskUse() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetDiskUse(), nil
}

// Ports asks the agent what holds some ports on its server.
func (s *Session) Ports(ctx context.Context, call *agentv1.PortsCall) (*agentv1.PortsResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Ports{Ports: call}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	if r.GetPorts() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetPorts(), nil
}

// ImageTimeout bounds reading an image: the agent's 8 s for a whole read, and
// room for its answer to come back (ADR 0062).
const ImageTimeout = 10 * time.Second

// Image asks the agent to read an image from its registry, through the server's
// network and mirrors.
func (s *Session) Image(ctx context.Context, call *agentv1.ImageCall) (*agentv1.ImageResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Image{Image: call}}, ImageTimeout, nil)
	if err != nil {
		return nil, err
	}
	if r.GetImage() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetImage(), nil
}

// ImageUpdatesTimeout bounds checking what's newer than one image: the agent's
// 20 s, and room for its answer to come back (ADR 0079).
const ImageUpdatesTimeout = 25 * time.Second

// ImageUpdates asks the agent what's newer than an image its server runs. An
// agent from before asking says ErrOlderAgent.
func (s *Session) ImageUpdates(ctx context.Context, call *agentv1.ImageUpdatesCall) (*agentv1.ImageUpdatesResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ImageUpdates{ImageUpdates: call}}, ImageUpdatesTimeout, nil)
	if unknownCall(err) {
		return nil, ErrOlderAgent
	}
	if err != nil {
		return nil, err
	}
	if r.GetImageUpdates() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetImageUpdates(), nil
}

// Processes asks the agent what runs on its server.
func (s *Session) Processes(ctx context.Context) (*dockwellv1.ProcessList, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Processes{Processes: &agentv1.ProcessesCall{}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return nil, ErrOlderAgent
	}
	if err != nil {
		return nil, err
	}
	if r.GetProcesses() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetProcesses().GetList(), nil
}

// ListSockets asks the agent for live TCP and UDP sockets on its server.
func (s *Session) ListSockets(ctx context.Context) (*agentv1.ListSocketsResult, error) {
	if !s.readsSockets {
		return nil, ErrOlderAgent
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ListSockets{ListSockets: &agentv1.ListSocketsCall{}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return nil, ErrOlderAgent
	}
	if err != nil {
		return nil, err
	}
	if r.GetListSockets() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetListSockets(), nil
}

// ProcessDetail asks the agent for full secret-redacted details of one process.
func (s *Session) ProcessDetail(ctx context.Context, pid uint32, startTicks uint64) (*agentv1.ProcessDetailResult, error) {
	if !s.readsSockets {
		return nil, ErrOlderAgent
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ProcessDetail{ProcessDetail: &agentv1.ProcessDetailCall{
		Pid:        pid,
		StartTicks: startTicks,
	}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return nil, ErrOlderAgent
	}
	if err != nil {
		return nil, err
	}
	if r.GetProcessDetail() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetProcessDetail(), nil
}

// SystemServicesTimeout bounds reading a server's system services: its init's
// tools, three runs of 10 s at most, and room for the answer.
const SystemServicesTimeout = 40 * time.Second

// SystemServices asks the agent for the server's system services (ADR 0067).
func (s *Session) SystemServices(ctx context.Context) (*dockwellv1.SystemServiceList, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_SystemServices{SystemServices: &agentv1.SystemServicesCall{}}}, SystemServicesTimeout, nil)
	if unknownCall(err) {
		return nil, ErrOlderAgent
	}
	if err != nil {
		return nil, err
	}
	if r.GetSystemServices() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetSystemServices().GetList(), nil
}

// ActsOnUnits reports an agent that acts on its server's system services and reads
// its system log (ADR 0082).
func (s *Session) ActsOnUnits() bool { return s.actsOnUnits }

// UpgradesItself reports whether the agent runs the install script a change carries
// to upgrade itself (ADR 0094).
func (s *Session) UpgradesItself() bool { return s.upgradesItself }

// SystemLogTimeout bounds reading a page of a server's system log: a search reads for
// 20 s at most, and there is room for the answer.
const SystemLogTimeout = 40 * time.Second

// SystemLog asks the agent for a page of the server's system log, newest first
// (ADR 0082).
func (s *Session) SystemLog(ctx context.Context, ask *agentv1.SystemLogCall) (*agentv1.SystemLogResult, error) {
	if !s.actsOnUnits {
		return nil, ErrOlderAgent
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_SystemLog{SystemLog: ask}}, SystemLogTimeout, nil)
	if unknownCall(err) {
		return nil, ErrOlderAgent
	}
	if err != nil {
		return nil, err
	}
	if r.GetSystemLog() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetSystemLog(), nil
}

// EndProcessTimeout bounds ending a process: SIGTERM's 10 s, SIGKILL's 5, and room
// for the answer to come back.
const EndProcessTimeout = 20 * time.Second

// EndProcess asks the agent to end a process, and says what it was and whether it
// took SIGKILL.
func (s *Session) EndProcess(ctx context.Context, pid uint32, start uint64) (*agentv1.EndProcessResult, error) {
	call := &agentv1.EndProcessCall{Pid: pid, StartTicks: start}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_EndProcess{EndProcess: call}}, EndProcessTimeout, nil)
	if err != nil {
		return nil, err
	}
	if r.GetEndProcess() == nil {
		return nil, ErrOlderAgent
	}
	return r.GetEndProcess(), nil
}

// ErrOlderAgent is an agent that doesn't know a call, as one from before it.
var ErrOlderAgent = errors.New("its agent is older than the control plane, and doesn't know how. Upgrade it by running the install script on the server again")

// leftMoving reports a session that ended as its agent moved to a new stream.
func (s *Session) leftMoving() bool {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.ended && s.draining
}

// moving reports a stream the agent left for a new one.
func (s *Session) moving() bool {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	return s.draining
}

// drain answers an agent that is moving to a new stream: no more calls go
// on this one, and the agent hears so after every call sent before.
func (s *Session) drain() {
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.draining || s.ended {
		return
	}
	s.draining = true
	_ = s.send(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Drained{Drained: &agentv1.Drained{}}})
}

// call sends c and waits for its result, until ctx is done or the stream
// ends. c's timeout is what remains of ctx's deadline, or fallback. A call
// the agent refuses because it is moving to a new stream didn't run, so it
// is sent again on the new one, within the same time. prepare, when set,
// readies c for each stream it is sent on, as values sealed to one
// stream's delivery key open on no other.
func (s *Session) call(ctx context.Context, c *agentv1.Call, fallback time.Duration, prepare func(*Session) error) (*agentv1.CallResult, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, fallback)
		defer cancel()
	}
	deadline, _ := ctx.Deadline()
	timeout := time.Until(deadline)
	for {
		// Check the actual destination on every attempt, including a session move.
		if !s.previewSanitizedSeed && needsPreviewSeed(c) && !s.planOrStartEmpty(ctx, c) {
			return nil, fault.New(ErrOlderAgent, "update the agent before restoring a preview database")
		}
		if prepare != nil {
			if err := prepare(s); err != nil {
				return nil, err
			}
		}
		r, err := s.callOnce(ctx, c)
		if !errors.Is(err, ErrMoving) {
			return r, s.timedOut(err, timeout, deadline)
		}
		next, err := s.agents.next(ctx, s)
		if err != nil {
			return nil, s.timedOut(err, timeout, deadline)
		}
		s = next
	}
}

// timedOut says which time ran out, of a call that ran out of time. Where the
// control plane stopped waiting, the agent didn't answer within the call's time.
// Where the agent answered that its time ran out, that was a wait of its own on the
// server, such as a container's start: its clock for the call starts as the call
// comes, with what the control plane had left as it sent it, so it never ends
// before the control plane's own deadline, and by then callOnce gives the control
// plane's own end. So the answer reads as when it came, with the agent's words,
// never as no answer within the call's time, as #606's Docker run read "didn't
// answer within 10 min" of an agent that answered in 30 s.
func (s *Session) timedOut(err error, timeout time.Duration, deadline time.Time) error {
	if err == nil || !errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var said outOfTime
	if !errors.As(err, &said) {
		return fault.New(err, "%s's agent didn't answer within %s, so Dockwell stopped waiting. What it was asked may still be running, "+
			"or stuck on something on the server, such as Docker or a network mount. Check those on %s, then try again",
			s.name, human.Duration(timeout.Round(time.Second)), s.name)
	}
	return fault.New(err, "%s's agent answered %s that a wait on the server ran out, so it stopped: %s. Check what it was waiting for on %s, then try again",
		s.name, answeredAfter(timeout-time.Until(deadline)), strings.TrimRight(strings.TrimSpace(said.message), "."), s.name)
}

// answeredAfter says how long an agent took to answer, for a message.
func answeredAfter(took time.Duration) string {
	if took < time.Second {
		return "within a second"
	}
	return "after " + human.Duration(took.Round(time.Second))
}

// outOfTime is what an agent said of a call whose time ran out there.
type outOfTime struct{ message string }

func (e outOfTime) Error() string { return e.message }

func (outOfTime) Unwrap() error { return context.DeadlineExceeded }

// unfinished is what an agent said of a call it didn't run, as the last step on a
// resource hasn't ended there.
type unfinished struct{ message string }

func (e unfinished) Error() string { return e.message }

func (unfinished) Unwrap() error { return resource.ErrUnfinished }

// callOnce sends c on this stream and waits for its result.
func (s *Session) callOnce(ctx context.Context, c *agentv1.Call) (*agentv1.CallResult, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if s.moving() {
			return nil, ErrMoving // the agent is on, or coming to, its next stream
		}
		return nil, s.notConnected()
	}
	s.next++
	c.Id = s.next
	ch := make(chan *agentv1.CallResult, 1)
	s.pending[c.Id] = ch
	if fn := resource.ActivityFunc(ctx); fn != nil {
		s.progress[c.Id] = fn
	}
	if fn := resource.OutcomeFunc(ctx); fn != nil {
		s.outcomes[c.Id] = fn
	}
	s.mu.Unlock()
	forget := func() {
		s.mu.Lock()
		delete(s.pending, c.GetId())
		delete(s.progress, c.GetId())
		delete(s.outcomes, c.GetId())
		s.mu.Unlock()
	}
	deadline, _ := ctx.Deadline()
	c.Timeout = durationpb.New(time.Until(deadline))
	if err := s.writeCall(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Call{Call: c}}); err != nil {
		forget()
		if errors.Is(err, ErrMoving) {
			return nil, err
		}
		return nil, s.notConnected()
	}
	// The result, the stream's end and the call's own end can all be ready
	// when the select wakes, and Go picks one of them at random. A result
	// that is there wins, whatever else ended: the agent answered.
	var r *agentv1.CallResult
	select {
	case r = <-ch:
	case <-s.done:
		select {
		case r = <-ch:
		default:
			forget()
			return nil, s.lost(c)
		}
	case <-ctx.Done():
		select {
		case r = <-ch:
		default:
			forget()
			// Best effort: the agent stops the call when it can.
			_ = s.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Cancel{Cancel: &agentv1.CancelCall{Id: c.GetId()}}})
			return nil, ctx.Err()
		}
	}
	switch e := r.GetError(); {
	case e == nil:
		// The call ran, even if its time ran out as the result came.
		return r, nil
	case ctx.Err() != nil:
		// It failed as its time ran out, or as its caller gave up: most
		// likely for that reason, as the agent stops a call at the
		// deadline the control plane gave it. Say so, as when the result
		// comes too late.
		return nil, ctx.Err()
	case e.GetDraining():
		return nil, ErrMoving
	default:
		reason := errors.New(e.GetMessage())
		switch {
		case e.GetOutOfTime():
			reason = outOfTime{e.GetMessage()}
		case e.GetUnfinished():
			reason = unfinished{e.GetMessage()}
		}
		if plain := e.GetPlain(); plain != "" {
			reason = resource.PlainlyBecause(e.GetReason(), plain, reason)
		}
		return nil, &resource.ServerError{Server: s.name.String(), Err: reason}
	}
}

// lost is a call whose stream ended before its result came. A step may
// have run; a plan or a read changed nothing.
func (s *Session) lost(c *agentv1.Call) error {
	if c.GetApply() != nil {
		return resource.Plainly(fmt.Sprintf("%s went offline during this step, so Dockwell can't tell whether it ran. Check that %s is up.", s.name, s.name),
			fault.New(ErrLost, "%s's agent disconnected during this step", s.name))
	}
	if c.GetSaveFile() != nil {
		return fault.New(ErrLost, "%s's agent disconnected before it answered, so the file may or may not have saved. "+
			"Open it again once the agent reconnects, to see what's there", s.name)
	}
	if c.GetMakeFile() != nil || c.GetMakeOwnedFolder() != nil || c.GetMoveFile() != nil || c.GetDeleteFile() != nil || c.GetRestoreFile() != nil || c.GetPurgeDeleted() != nil ||
		c.GetBeginUpload() != nil || c.GetFinishUpload() != nil || c.GetCompressFiles() != nil || c.GetExtractArchive() != nil {
		return fault.New(ErrLost, "%s's agent disconnected before it answered, so this may or may not have happened. "+
			"Look at the folder again once the agent reconnects", s.name)
	}
	return fault.New(ErrLost, "%s's agent disconnected before it answered. Try again once it reconnects", s.name)
}

// notConnected is a call that never reached the agent, as its stream had
// ended.
func (s *Session) notConnected() error {
	return fault.New(resource.ErrNotConnected, "%s's agent disconnected before the call reached it, so it didn't run", s.name)
}

// Runs reports whether the agent has a driver for kind.
func (s *Session) Runs(kind resource.Kind) bool {
	s.kindsMu.Lock()
	defer s.kindsMu.Unlock()
	return slices.Contains(s.kinds, kind)
}

// supports refuses a kind the agent has no driver for, or can't run now,
// with the agent's reason, such as Docker not running.
func (s *Session) supports(ref resource.Ref) error {
	s.kindsMu.Lock()
	defer s.kindsMu.Unlock()
	if slices.Contains(s.kinds, ref.Kind) {
		return nil
	}
	if why, ok := s.unavailable[ref.Kind]; ok {
		return fault.New(resource.ErrNoDriver, "%s can't run %s %s now: %s", s.name, ref.Kind, ref.Name, why)
	}
	have := "none"
	if len(s.kinds) > 0 {
		names := make([]string, len(s.kinds))
		for i, k := range s.kinds {
			names[i] = string(k)
		}
		have = strings.Join(names, ", ")
	}
	return fault.New(resource.ErrNoDriver, "the agent on %s has no driver for %s resources, so it can't run %s %s (it has drivers for %s). "+
		"Run it on a server whose agent can, or update the agent on %s", s.name, ref.Kind, ref.Kind, ref.Name, have, s.name)
}

// Plan asks the agent what moving each resource to its desired spec would
// take. It reads the server and changes nothing there.
func (s *Session) Plan(ctx context.Context, desired []resource.Desired) ([]resource.Step, error) {
	if err := s.checkAllWrites(desired); err != nil {
		return nil, err
	}
	refs := make([]resource.Ref, len(desired))
	for i := range desired {
		refs[i] = desired[i].Ref
	}
	if err := s.checkReads(ctx, refs); err != nil {
		return nil, err
	}
	call := &agentv1.PlanCall{}
	// The login each pull signs in with, by its place in desired, sealed to the
	// stream the plan goes out on.
	logins := map[int]registry.Auth{}
	for i := range desired {
		d := &desired[i]
		if err := s.checkDockerStoragePlan(ctx, d); err != nil {
			return nil, err
		}
		if g := d.DockerStorageGuard.GetAttachment(); g != nil && !d.RetryDockerAttachment {
			if err := s.checkDockerAttachmentPlan(ctx, g); err != nil {
				return nil, err
			}
		}
		if d.Toolbox != nil {
			if err := s.checkHostToolbox(); err != nil {
				return nil, err
			}
			call.Desired = append(call.Desired, &agentv1.DesiredResource{Resource: resourcepb.Ref(d.Ref), HostToolbox: d.Toolbox})
			continue
		}
		if d.DockerMaintenance != nil {
			if err := s.checkDockerMaintenanceSupport(d.DockerMaintenance); err != nil {
				return nil, err
			}
			call.Desired = append(call.Desired, &agentv1.DesiredResource{
				Resource: resourcepb.Ref(d.Ref), DockerMaintenance: d.DockerMaintenance,
			})
			continue
		}
		if err := s.supports(d.Ref); err != nil {
			return nil, err
		}
		spec := s.agents.kinds.AsObserved(d.Ref.Kind, s.agents.kinds.OnServer(d.Ref.Kind, d.Spec))
		if d.ExactRestart != "" {
			spec = nil
		}
		dr, err := desiredProto(d.Ref, spec)
		if err != nil {
			return nil, err
		}
		if a, ok, err := s.login(ctx, d.Ref, d.Spec, ""); err != nil {
			return nil, err
		} else if ok {
			logins[i] = a
		}
		dr.Pull, dr.Run = d.Pull, d.Run
		dr.Restart, dr.ExactRestartId = d.Restart, d.ExactRestart
		dr.Rollback, dr.Undoes = d.Rollback, d.Undoes
		dr.Adopt = d.Adopt
		if r := d.Restore; r != nil {
			dr.Restore = restoreProto(*r)
		}
		dr.ScopeName = s.scopeName(ctx, d.Ref)
		if b := d.Backup; b != nil {
			dr.BackupId, dr.BackupDatabase = b.ID, b.Database
			for _, also := range b.Also {
				dr.BackupAlso = append(dr.BackupAlso, &agentv1.DatabaseDump{BackupId: also.ID, Database: also.Database})
			}
		}
		dr.MoveVolumeFrom = d.MoveVolumeFrom
		dr.StorageIdentity = d.StorageIdentity
		if !s.previewStorage && needsPreviewStorage(d.StorageIdentity, d.Spec) {
			return nil, fault.New(ErrOlderAgent, "%s's agent does not support preview storage isolation, so this preview cannot run there. Update the agent on %s and try again", s.name, s.name)
		}
		if m := d.Move; m != nil {
			dr.MoveDatabase = &agentv1.MoveDatabase{BackupId: m.Backup, FromVolume: m.From, ToVolume: m.To, ChangeId: m.Change, FinishOnly: m.Finish}
		}
		if in := d.Install; in != nil {
			dr.InstallUpdates = &agentv1.InstallUpdates{ChangeId: in.Change, All: in.All, Packages: resourcepb.Packages(in.Packages), Names: in.Names}
		}
		if r := d.Reboot; r != nil {
			if s.bootID == "" {
				return nil, fault.New(ErrOlderAgent, "%s's agent doesn't say which boot it's on, so Dockwell can't tell when a reboot is done. "+
					"Update its agent by running the install script on the server again", s.name)
			}
			dr.Reboot = r.Change
		}
		if u := d.Unit; u != nil {
			if !s.actsOnUnits {
				return nil, fault.New(ErrOlderAgent, "%s's agent is older than the control plane, and can't act on system services. "+
					"Update its agent by running the install script on the server again", s.name)
			}
			dr.Unit = &agentv1.UnitAction{ChangeId: u.Change, Name: u.Name, Action: resourcepb.UnitAction(u.Action)}
		}
		if p := d.Panel; p != nil {
			if !s.stopsPanels {
				return nil, fault.New(ErrOlderAgent, "%s's agent is older than the control plane, and can't stop or start %s. "+
					"Update its agent by running the install script on the server again", s.name, resource.PanelName(p.Kind))
			}
			dr.Panel = &agentv1.PanelAction{ChangeId: p.Change, Panel: resourcepb.PanelKind(p.Kind), Start: p.Start, Proxy: p.Proxy, Apps: p.Apps, Parts: resourcepb.PanelParts(p.Parts), Domains: p.Domains, Evidence: p.Evidence}
		}
		if u := d.Upgrade; u != nil {
			if !s.upgradesItself {
				return nil, fault.New(ErrOlderAgent, "%s's agent is older than the control plane, and can't upgrade itself. "+
					"Upgrade it by running the install script on the server again", s.name)
			}
			// A plan names the script by its SHA-256; only an apply carries it.
			dr.UpgradeAgent = &agentv1.UpgradeAgent{Change: u.Change, Version: u.Version, ScriptSha256: u.ScriptSHA256}
		}
		call.Desired = append(call.Desired, dr)
	}
	var seal func(*Session) error
	workload := slices.ContainsFunc(desired, func(d resource.Desired) bool {
		return d.NeedsRunControl || resource.RunIntent(d.Spec) != 0 || d.ExactRestart != ""
	})
	logging := slices.ContainsFunc(desired, func(d resource.Desired) bool { return resource.Workload(d.Spec).GetLogging() != nil })
	maintenance := slices.ContainsFunc(desired, func(d resource.Desired) bool { return d.DockerMaintenance != nil })
	toolbox := slices.ContainsFunc(desired, func(d resource.Desired) bool { return d.Toolbox != nil })
	ufw := slices.ContainsFunc(desired, func(d resource.Desired) bool { return needsUFWCapability(d.Spec) })
	if workload || logging || maintenance || toolbox || ufw || len(logins) > 0 {
		seal = func(on *Session) error {
			if toolbox {
				if err := on.checkHostToolbox(); err != nil {
					return err
				}
			}
			for i := range desired {
				if err := on.checkUFW(desired[i].Spec); err != nil {
					return err
				}
				if desired[i].NeedsPauseControl && !on.managedContainerPause {
					return on.managedPauseError()
				}
				if err := on.checkWorkloadControls(desired[i].Spec, desired[i].ExactRestart); err != nil {
					return err
				}
				if err := on.checkDockerMaintenanceSupport(desired[i].DockerMaintenance); err != nil {
					return err
				}
			}
			if logging && !on.DockerContainerLogging() {
				return fault.New(ErrOlderAgent, "update the agent before applying workload logging settings")
			}
			if workload && !on.dockerCapabilities.GetWorkloadControls() {
				return on.workloadControlsError()
			}
			for i, a := range logins {
				sealed, err := on.sealLogin(desired[i].Ref, a)
				if err != nil {
					return err
				}
				call.Desired[i].RegistryAuth = sealed
			}
			return nil
		}
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Plan{Plan: call}}, PlanTimeout, seal)
	if err != nil {
		return nil, err
	}
	got := r.GetPlan().GetSteps()
	if len(got) != len(desired) {
		return nil, fmt.Errorf("%s's agent judged %d steps for %d resources", s.name, len(got), len(desired))
	}
	steps := make([]resource.Step, len(got))
	var alongside []resource.Unmanaged
	for _, u := range r.GetPlan().GetUnmanaged() {
		alongside = append(alongside, resource.Unmanaged{Name: u.GetName(), Paths: u.GetPaths(), Root: u.GetRoot()})
	}
	var via map[string][]string
	for _, v := range r.GetPlan().GetVia() {
		if via == nil {
			via = map[string][]string{}
		}
		via[v.GetPath()] = v.GetLinks()
	}
	for i, p := range got {
		want := desired[i].Ref
		if steps[i], err = resourcepb.FromStep(p); err != nil {
			// Read as anything else, the step would be skipped or
			// misstated, so the plan fails.
			return nil, fmt.Errorf("%s's agent planned a step for %s that this control plane can't read: %w. "+
				"The agent is newer than the control plane, so upgrade the control plane to the agent's version", s.name, want, err)
		}
		// The step is about the resource asked for, whatever the agent says, and
		// pulls with the login the control plane sent, by name.
		if d := desired[i]; d.RetryDockerAttachment && steps[i].Action != resource.ActionNone {
			if err := s.checkDockerAttachmentPlan(ctx, d.DockerStorageGuard.GetAttachment()); err != nil {
				return nil, err
			}
		}
		if err := checkToolboxPlan(desired[i], steps[i]); err != nil {
			return nil, err
		}
		steps[i].Ref, steps[i].Alongside, steps[i].Via = want, alongside, via
		if src := desired[i].Restore; src != nil && src.PreviewSeed != nil && call.Desired[i].Restore == nil {
			// Keep the approved source on the control plane, even though the
			// older agent was only asked to plan an ordinary service create.
			steps[i].Restore = &resource.RestorePlan{Backup: src.Backup, From: src.From, IntoNew: true, PreviewEmptyReason: "update_agent"}
		}
		steps[i].RegistryLogin, steps[i].RegistryLoginVersion = logins[i].Name, logins[i].Version
		// A step that builds names the logins its base images may pull with; the
		// reading takes them off one Railpack builds (revision.detectBuilds).
		if steps[i].Build != nil {
			if steps[i].BuildLogins, steps[i].BuildLoginVersions, err = s.buildLoginNames(ctx, want, desired[i].Spec); err != nil {
				return nil, err
			}
		}
		// An agent from before installs could be picked reads past the names, and
		// plans the security fixes: it never says them back, so its plan is refused.
		if in := desired[i].Install; in != nil && len(in.Names) > 0 && len(in.Packages) == 0 && steps[i].Install != nil && len(steps[i].Install.Asked) == 0 {
			return nil, fault.New(ErrOlderAgent, "%s's agent installs only the security fixes or every update, not packages picked one by one. "+
				"Update its agent by running the install script on the server again", s.name)
		}
		// An agent from before databases moved by a dump reads past the move, and
		// would start the new release on the empty volume: its plan is refused.
		if m := desired[i].Move; m != nil && !m.Finish && steps[i].Action == resource.ActionReplace && steps[i].Move == nil {
			return nil, fault.New(ErrOlderAgent, "%s's agent can't move a database to a new release by a dump into a new volume, so nothing was planned. "+
				"Update its agent by running the install script on the server again", s.name)
		}
		// A field the schema marks sensitive never shows its value, whatever
		// the agent says of it: plans are kept, and an agent that got it
		// wrong mustn't put a secret in one.
		if t, err := s.agents.kinds.Type(want.Kind); err == nil {
			md := t.New().ProtoReflect().Descriptor()
			for j := range steps[i].Changes {
				c := &steps[i].Changes[j]
				if !resource.IsStateChange(*c) && (c.Sensitive || resource.SensitivePath(md, c.Path)) {
					c.Sensitive, c.From, c.To = true, "", ""
				}
			}
		}
	}
	return steps, nil
}

// ChecksInstallLiveRestore reports whether the agent rechecks the install exemption.
func (s *Session) ChecksInstallLiveRestore() bool { return s.checksInstallLiveRestore }

// Apply asks the agent to carry out a step and verify the result. A step
// whose spec uses variables or secrets carries their values, sealed to the
// delivery key of the stream it goes out on, which only this agent, on
// that stream, can open. A step sent again on the agent's next stream, as
// when it moves to a renewed certificate, is sealed again for that one.
func (s *Session) Apply(ctx context.Context, step resource.Step, desired proto.Message) error {
	requiresLiveRestore := step.Install != nil && step.Install.DockerRestarts && step.Install.KeepsRunning
	if step.Ingress != nil && step.Ingress.Change == resource.IngressRestoresSignIn && !s.restoresRouteSignIn {
		return fault.New(ErrOlderAgent, "update the agent before restoring the route's sign-in policy")
	}
	svc, _ := desired.(*resourcev1.Service)
	distributed := svc.GetBuild().GetDistributed()
	if distributed && !s.fleetImages {
		return fault.New(ErrOlderAgent, "update the agent before deploying this distributed build")
	}
	if !s.previewStorage && needsPreviewStorage(step.StorageIdentity, desired) {
		return fault.New(ErrOlderAgent, "%s's agent does not support preview storage isolation, so this preview cannot run there. Update the agent on %s and try again", s.name, s.name)
	}
	if spec, _ := desired.(*resourcev1.Network); !s.DockerStorage() && (step.DockerStorageGuard != nil || spec.GetIpam() != nil) {
		return fault.New(ErrOlderAgent, "update the agent to apply this Docker storage plan")
	}
	if step.Toolbox != nil {
		return s.applyHostToolbox(ctx, step)
	}
	if step.DockerMaintenance != nil {
		if step.DockerMaintenance.GetImageAction() != nil {
			return s.applyDockerImage(ctx, step)
		}
		return s.applyDockerCleanup(ctx, step)
	}
	logging := resource.Workload(desired).GetLogging() != nil || slices.ContainsFunc(step.Changes, func(c resource.Change) bool {
		path := strings.TrimPrefix(c.Path, "app.")
		return path == "logging" || strings.HasPrefix(path, "logging.")
	})
	if logging && !s.DockerContainerLogging() {
		return fault.New(ErrOlderAgent, "update the agent before applying workload logging settings")
	}
	pause := step.NeedsPauseControl || isPausedWorkload(desired) || slices.ContainsFunc(step.Changes, func(c resource.Change) bool {
		return strings.TrimPrefix(c.Path, "app.") == "desired_run_state" && (c.From == "paused" || c.To == "paused")
	})
	if pause && !s.managedContainerPause {
		return s.managedPauseError()
	}
	workload := step.NeedsRunControl || step.ChangesRunIntent() || step.ExactRestart != "" || resource.RunIntent(desired) != 0
	if workload && !s.DockerWorkloadControls() {
		return s.workloadControlsError()
	}
	if err := s.supports(step.Ref); err != nil {
		return err
	}
	if err := s.checkWrites(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkTakenWrites(step.Ref, step.Adopts, desired); err != nil {
		return err
	}
	if err := s.checkFolders(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkOwnSettings(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkHostAccess(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkPrivate(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkFiles(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkVolumeOwners(step.Ref, desired); err != nil {
		return err
	}
	if err := s.checkRedirect(desired); err != nil {
		return err
	}
	if err := s.checkReads(ctx, []resource.Ref{step.Ref}); err != nil {
		return err
	}
	if step.ExactRestart != "" {
		// The agent already has the instance. The call needs only its identity.
		desired = nil
	}
	dr, err := desiredProto(step.Ref, s.agents.kinds.OnServer(step.Ref.Kind, desired))
	if err != nil {
		return err
	}
	dr.ExactRestartId = step.ExactRestart
	dr.StorageIdentity = step.StorageIdentity
	dr.ScopeName = s.scopeName(ctx, step.Ref)
	// A restore into a new database, from a staged dump upload, or of a website folder
	// passes its source alongside the step, as the step's plan doesn't carry From, ImportID or HostPath.
	if r, ok := resource.RestoreOf(ctx); ok && step.Restore != nil && (step.Restore.IntoNew || r.ImportID != "" || r.HostPath != "") {
		dr.Restore = restoreProto(r)
	}
	values, uses, err := s.values(ctx, step.Ref, desired)
	if err != nil {
		return err
	}
	defer clear(values)
	// A step pulls with the login its plan said, and none where it said none, and
	// builds with the logins its plan named.
	var login registry.Auth
	if step.RegistryLogin != "" {
		if login, _, err = s.login(ctx, step.Ref, desired, step.RegistryLogin); err != nil {
			return err
		}
	}
	builds, err := s.buildAuths(ctx, step, desired)
	if err != nil {
		return err
	}
	gitAuth, err := s.buildGitAuth(ctx, step, desired)
	if err != nil {
		return err
	}
	packReader, packSize, cleanupPack, err := s.buildGitPack(ctx, step, desired)
	if err != nil {
		return err
	}
	if cleanupPack != nil {
		defer cleanupPack()
	}
	var packTransfer *transfer
	defer func() {
		if packTransfer != nil {
			s.agents.closeTransfer(packTransfer)
		}
	}()
	// An upgrade of the agent carries the control plane's install script, over this
	// stream alone (ADR 0094).
	if step.AgentUpgrade != nil {
		u, ok := resource.AgentUpgradeOf(ctx)
		if !ok || len(u.Script) == 0 {
			return errors.New("an agent's upgrade needs the control plane's install script, which this step wasn't given")
		}
		if !s.upgradesItself {
			return fault.New(ErrOlderAgent, "%s's agent is older than the control plane, and can't upgrade itself. "+
				"Upgrade it by running the install script on the server again", s.name)
		}
		dr.UpgradeAgent = &agentv1.UpgradeAgent{Change: u.Change, Version: u.Version, Script: u.Script, ScriptSha256: u.ScriptSHA256, Mirror: u.Mirror, CosignMirror: u.CosignMirror}
	}
	call := &agentv1.ApplyCall{Step: resourcepb.Step(step, ""), Desired: dr, Pulled: step.Pulled, PlannedLeads: step.PlannedLeads, Finishing: step.Finishing}
	stage := resource.FleetCacheStageOf(ctx)
	call.FleetCacheLinkNetworks, call.FleetCacheUsers = stage.LinkNetworks, stage.Users
	if d := resource.DeployOf(ctx); d != (resource.Deploy{}) {
		call.Deploy = &agentv1.Deploy{ResourceId: d.ResourceID, Revision: int64(d.Revision), ChangeId: d.Change, Rollback: d.Rollback, Undoes: d.Undoes, LastAccessStep: d.LastAccess}
	}
	var seal func(*Session) error
	if requiresLiveRestore || distributed || workload || logging || uses || login.Registry != "" || len(builds) > 0 || gitAuth != "" || packReader != nil || needsUFWCapability(desired) {
		seal = func(on *Session) error {
			if err := on.checkUFW(desired); err != nil {
				return err
			}
			if requiresLiveRestore && !on.ChecksInstallLiveRestore() {
				return fault.New(ErrOlderAgent, "Upgrade the agent on %s to apply this", on.name)
			}
			if distributed && !on.fleetImages {
				return fault.New(ErrOlderAgent, "update the agent before deploying this distributed build")
			}
			if pause && !on.managedContainerPause {
				return on.managedPauseError()
			}
			if logging && !on.DockerContainerLogging() {
				return fault.New(ErrOlderAgent, "update the agent before applying workload logging settings")
			}
			if workload && !on.dockerCapabilities.GetWorkloadControls() {
				return on.workloadControlsError()
			}
			if uses {
				sealed, err := on.seal(step.Ref, values)
				if err != nil {
					return err
				}
				call.Values = sealed
			}
			if login.Registry != "" {
				sealed, err := on.sealLogin(step.Ref, login)
				if err != nil {
					return err
				}
				call.Desired.RegistryAuth = sealed
			}
			if len(builds) > 0 {
				sealed, err := on.sealBuildLogins(step.Ref, builds)
				if err != nil {
					return err
				}
				call.Desired.BuildRegistryAuths = sealed
			}
			if gitAuth != "" {
				sealed, err := on.sealGitAuth(step.Ref, gitAuth)
				if err != nil {
					return err
				}
				call.Desired.BuildGitAuth = sealed
			}
			if packReader != nil {
				if !on.handsGitBundle || !on.transfersFiles {
					return fmt.Errorf("the agent on %s can't build with an SSH deploy key yet. Update the agent on %s, then deploy again", on.name, on.name)
				}
				if packTransfer != nil {
					s.agents.closeTransfer(packTransfer)
				}
				packTransfer = on.openGitPackTransfer(packReader, packSize, cleanupPack)
				call.Desired.BuildGitBundleStream = packTransfer.token
			}
			return nil
		}
	}
	if step.Install != nil {
		defer s.agents.installStarts(s.server, call.GetDeploy().GetChangeId())()
	}
	if step.UpdateScheduleEvidence != "" {
		defer s.agents.updateScheduleChanged(s.server)
	}
	// What a step waits on by design, such as a health check with a long start
	// period, comes on top of the time any step gets.
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Apply{Apply: call}}, s.agents.applyTimeout+step.Budget(), seal)
	if err != nil {
		return err
	}
	// What the agent keeps now, as a step that passed is kept whatever it held,
	// unless it couldn't be, when the next connect sends it again.
	switch {
	case r.GetApply().GetUnkept() || desired == nil:
		s.forgot(step.Ref)
	default:
		s.kept(step.Ref, call.GetDeploy().GetRevision())
	}
	return nil
}

// kept notes that the agent keeps ref at revision, or at what it kept for a step
// with no revision of its own.
func (s *Session) kept(ref resource.Ref, revision int64) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	if s.keeps && revision > 0 {
		s.held[ref] = revision
	}
}

// forgot notes that the agent keeps nothing of ref.
func (s *Session) forgot(ref resource.Ref) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	delete(s.held, ref)
}

// Holds is what the agent keeps of its desired state, by resource and revision,
// as its hello said and what was sent or applied since has changed it; its
// cache's ID; and whether it keeps any at all: an agent from before ADR 0054
// keeps none, and is sent none to keep.
func (s *Session) Holds() (held map[resource.Ref]int64, cache string, keeps bool) {
	s.heldMu.Lock()
	defer s.heldMu.Unlock()
	return maps.Clone(s.held), s.cache, s.keeps
}

// Remember has the agent keep what ref runs now, as its latest revision live
// there has it, with the values it uses sealed to this stream, as a step's are.
// It changes nothing on the server. It says whether the agent kept it, which it
// doesn't when it keeps a later revision.
func (s *Session) Remember(ctx context.Context, ref resource.Ref, spec proto.Message, revision int, change, imageDigest string) (bool, error) {
	if err := s.checkWorkloadControls(spec, ""); err != nil {
		return false, err
	}
	if err := s.supports(ref); err != nil {
		return false, err
	}
	if err := s.checkWrites(ref, spec); err != nil {
		return false, err
	}
	// An older agent's desired state would serve a private route to anyone, once it
	// put it back by itself, and make a container without what it reaches.
	if err := s.checkPrivate(ref, spec); err != nil {
		return false, err
	}
	if err := s.checkHostAccess(ref, spec); err != nil {
		return false, err
	}
	// Nor would it keep a redirect: it would put back a route that sends to nothing.
	if err := s.checkRedirect(spec); err != nil {
		return false, err
	}
	if err := s.checkSecretFiles(ref, spec); err != nil {
		return false, err
	}

	if err := s.checkReads(ctx, []resource.Ref{ref}); err != nil {
		return false, err
	}
	// A volume is never made again alone, so its record needs no options, which
	// can hold a share's password: they aren't sent. What only the control plane
	// keeps, such as how an app from a folder was made (ADR 0058), isn't either, as
	// a step's spec has none of it: the agent keeps what it ran.
	spec = s.agents.kinds.OnServer(ref.Kind, volumekind.WithoutOptions(spec))
	dr, err := desiredProto(ref, spec)
	if err != nil {
		return false, err
	}
	dr.ScopeName = s.scopeName(ctx, ref)
	values, uses, err := s.values(ctx, ref, spec)
	if err != nil {
		return false, err
	}
	defer clear(values)
	call := &agentv1.RememberCall{Desired: dr, Deploy: &agentv1.Deploy{ResourceId: resource.DeployOf(ctx).ResourceID, Revision: int64(revision), ChangeId: change}, ImageDigest: imageDigest}
	var seal func(*Session) error
	if uses || resource.RunIntent(spec) != 0 {
		seal = func(on *Session) error {
			if err := on.checkWorkloadControls(spec, ""); err != nil || !uses {
				return err
			}
			sealed, err := on.seal(ref, values)
			call.Values = sealed
			return err
		}
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Remember{Remember: call}}, RememberTimeout, seal)
	if err != nil {
		return false, err
	}
	if r.GetRemember().GetKept() {
		s.kept(ref, int64(revision))
	}
	return r.GetRemember().GetKept(), nil
}

// Forget has the agent forget ref, which its server no longer runs, if it still
// keeps it at revision, the one this session saw, and says whether it did.
func (s *Session) Forget(ctx context.Context, ref resource.Ref, revision int64) (bool, error) {
	call := &agentv1.RememberCall{Desired: &agentv1.DesiredResource{Resource: resourcepb.Ref(ref)}, Deploy: &agentv1.Deploy{Revision: revision}}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Remember{Remember: call}}, RememberTimeout, nil)
	if err != nil {
		return false, err
	}
	if r.GetRemember().GetKept() {
		s.forgot(ref)
	}
	return r.GetRemember().GetKept(), nil
}

// scopeName is what people call ref's scope, for an environment's resource.
func (s *Session) scopeName(ctx context.Context, ref resource.Ref) string {
	s.agents.mu.Lock()
	scopes := s.agents.scopes
	s.agents.mu.Unlock()
	if t, err := s.agents.kinds.Type(ref.Kind); scopes == nil || err != nil || t.Level() != resource.LevelEnvironment {
		return ""
	}
	return scopes.ScopeName(ctx, ref.Scope)
}

// values are the values of what a desired spec uses, from the keeper, and
// whether it uses any.
func (s *Session) values(ctx context.Context, ref resource.Ref, desired proto.Message) (map[string]string, bool, error) {
	t, err := s.agents.kinds.Type(ref.Kind)
	if err != nil || len(resource.Uses(t, desired)) == 0 {
		return nil, false, err
	}
	s.agents.mu.Lock()
	provider := s.agents.values
	s.agents.mu.Unlock()
	if provider == nil {
		return nil, false, fmt.Errorf("can't send the variables and secrets %s uses to %s: this control plane has no keeper for them", ref, s.name)
	}
	if len(s.deliveryKey) == 0 {
		return nil, false, s.noDeliveryKey(ref)
	}
	values, err := provider.Values(ctx, s.server, ref, desired)
	if err != nil {
		return nil, false, err
	}
	return values, true, nil
}

// seal seals values for a resource to this stream's delivery key.
func (s *Session) seal(ref resource.Ref, values map[string]string) ([]byte, error) {
	if len(s.deliveryKey) == 0 {
		return nil, s.noDeliveryKey(ref)
	}
	sealed, err := secrets.SealValues(s.deliveryKey, s.server, ref, values)
	if err != nil {
		return nil, fmt.Errorf("can't seal the values %s uses for %s: %w", ref.Name, s.name, err)
	}
	return sealed, nil
}

// checkWrites refuses a spec whose fields name values for an agent that doesn't say
// it writes them in, which would run ${NAME} as the words it is: a password anyone who
// can read the plan knows.
func (s *Session) checkWrites(ref resource.Ref, spec proto.Message) error {
	if err := s.checkUFW(spec); err != nil {
		return err
	}
	if !s.managesFirewall {
		switch v := spec.(type) {
		case *resourcev1.FirewallRule:
			if v.GetPort() == 0 {
				return fmt.Errorf("%w: update the agent on %s before applying a firewall rule for all ports", resource.ErrAgentTooOld, s.name)
			}
		case *resourcev1.Jail:
			if v.GetDisabled() {
				return fmt.Errorf("%w: update the agent on %s before stopping a fail2ban jail", resource.ErrAgentTooOld, s.name)
			}
		}
	}
	if p, ok := spec.(*resourcev1.FirewallPolicy); ok && p.GetGuardDockerPorts() && (!s.managesFirewall || !s.guardsDockerUDP) {
		return fmt.Errorf("%w: update the agent on %s before guarding Docker ports", resource.ErrAgentTooOld, s.name)
	}
	if s.writesReferences || spec == nil || !binding.WritesReferences(spec) {
		return nil
	}
	return fmt.Errorf("the agent on %s can't write a value into a command, and %s names one there. Update the agent on %s", s.name, ref.Name, s.name)
}

func needsUFWCapability(spec proto.Message) bool {
	switch s := spec.(type) {
	case *resourcev1.FirewallPolicy:
		return s.GetUfwEvidence() != ""
	case *resourcev1.FirewallRule:
		return s.GetDestination() != ""
	default:
		return false
	}
}

func (s *Session) checkUFW(spec proto.Message) error {
	if !s.takesOverUFW && needsUFWCapability(spec) {
		return fmt.Errorf("%w: update the agent on %s before applying ufw ownership or a firewall destination", resource.ErrAgentTooOld, s.name)
	}
	return nil
}

// checkReads refuses, for an agent that doesn't say it writes references in, any of
// refs that names values on this server, now or in what the server was given. Such an
// agent reads a container's command as Docker has it, so what it reports of one,
// whatever the spec it is asked about, would carry a value into drift and plans. The
// whole call is refused, so drift reports the server as unchecked, and says why. With
// nothing to ask, as when CheckNaming was never called, everything counts as naming
// values, so a control plane that forgot it reads nothing of such an agent's rather
// than everything.
func (s *Session) checkReads(ctx context.Context, refs []resource.Ref) error {
	if len(refs) == 0 {
		return nil
	}
	if s.writesReferences {
		return s.checkTakenReads(ctx, refs)
	}
	s.agents.mu.Lock()
	naming := s.agents.naming
	s.agents.mu.Unlock()
	if naming == nil {
		return fmt.Errorf("%w: the agent on %s is from before a command could name a value, and this control plane can't tell what on %s names one, so it reads, plans and applies nothing there. "+
			"Update the agent on %s", resource.ErrAgentTooOld, s.name, s.name, s.name)
	}
	named, err := naming.NamingValues(ctx, s.server, refs)
	if err != nil {
		return fmt.Errorf("can't tell whether what %s runs names a value in its command: %w", s.name, err)
	}
	if len(named) == 0 {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before a command could name a value, so it reads %s's command with its values written in. "+
		"Nothing on %s that names a value is read, planned or applied until you update the agent there", resource.ErrAgentTooOld, s.name, named[0].Name, s.name)
}

// checkTakenReads refuses, for an agent that doesn't say it keeps a taken-on
// container's references, any of refs that was taken on and names values on this
// server. Such an agent reads that container's command as Docker has it, value and
// all, as checkReads has it for one from before references. With nothing to ask,
// everything counts as such, as there.
func (s *Session) checkTakenReads(ctx context.Context, refs []resource.Ref) error {
	if s.readsTakenReferences {
		return nil
	}
	s.agents.mu.Lock()
	naming := s.agents.naming
	s.agents.mu.Unlock()
	if naming == nil {
		return fmt.Errorf("%w: the agent on %s is from before a taken-on container's values were kept by name, and this control plane can't tell what on %s was taken on so, so it reads, plans and applies nothing there. "+
			"Update the agent on %s", resource.ErrAgentTooOld, s.name, s.name, s.name)
	}
	named, err := naming.TakenOnNamingValues(ctx, s.server, refs)
	if err != nil {
		return fmt.Errorf("can't tell whether what %s took on names a value in its command: %w", s.name, err)
	}
	if len(named) == 0 {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before a taken-on container's values were kept by name, so it reads %s's command with its values written in. "+
		"Nothing on %s taken on so is read, planned or applied until you update the agent there", resource.ErrAgentTooOld, s.name, named[0].Name, s.name)
}

// checkTakenWrites refuses taking a container on with its values kept by name
// through an agent that doesn't keep its references, which would read it back with
// the values in.
func (s *Session) checkTakenWrites(ref resource.Ref, adopts string, spec proto.Message) error {
	if s.readsTakenReferences || adopts == "" || spec == nil || !binding.WritesReferences(spec) {
		return nil
	}
	return fmt.Errorf("the agent on %s can't keep a taken-on container's values by name, and taking %s on names one. Update the agent on %s", s.name, ref.Name, s.name)
}

// RestoresRouteSignIn reports whether the agent supports the verifier-only step.
func (s *Session) RestoresRouteSignIn() bool { return s.restoresRouteSignIn }

// CheckRead refuses to read back a route that answers with a redirect from an agent
// that doesn't serve them, as it would read the redirect's handlers as a hand edit,
// and taking that would lose the redirect (ADR 0070).
// Its words name no route, as drift is listed to anyone who can read any project.
func (s *Session) CheckRead(desired []resource.Desired) error {
	for i := range desired {
		if err := s.checkWorkloadControls(desired[i].Spec, ""); err != nil {
			return err
		}
		if s.checkRedirect(desired[i].Spec) != nil {
			return fmt.Errorf("%w: %s's agent is older than this release, so it can't serve a redirect that runs there. Update its agent, then check drift again",
				resource.ErrAgentTooOld, s.name)
		}
	}
	return nil
}

// ServesRedirects says whether a server's agent serves a route's redirect, and whether
// that's known, as it is only while the server is connected (ADR 0070).
func (a *Agents) ServesRedirects(server string) (serves, known bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	s, ok := a.sessions[server]
	if !ok {
		return false, false
	}
	return s.servesRedirects, true
}

// checkRedirect refuses a route that answers with a redirect for an agent that
// doesn't say it serves one, which would write a route that sends to nothing (ADR
// 0070).
func (s *Session) checkRedirect(spec proto.Message) error {
	r, ok := spec.(*resourcev1.Route)
	if s.servesRedirects || !ok || r.GetRedirect() == nil {
		return nil
	}
	return fmt.Errorf("%w: %s's agent is older than this release, so it can't serve %s's redirect. Update its agent, then plan again",
		resource.ErrAgentTooOld, s.name, r.GetDomain()+r.GetPath())
}

// checkAllWrites is checkWrites for all a plan asks of this agent.
func (s *Session) checkAllWrites(desired []resource.Desired) error {
	for di := range desired {
		d := &desired[di]
		if d.NeedsPauseControl && !s.managedContainerPause {
			return s.managedPauseError()
		}
		if d.NeedsRunControl && !s.DockerWorkloadControls() {
			return s.workloadControlsError()
		}
		if err := s.checkWorkloadControls(d.Spec, d.ExactRestart); err != nil {
			return err
		}
		if err := s.checkWrites(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkFolders(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkOwnSettings(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkHostAccess(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkPrivate(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkFiles(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkVolumeOwners(d.Ref, d.Spec); err != nil {
			return err
		}
		if err := s.checkRedirect(d.Spec); err != nil {
			return err
		}
	}
	return nil
}

// checkPrivate refuses a route with access for an agent that doesn't say its proxy
// keeps strangers out: it would serve the route to anyone, as if it had none.
func (s *Session) checkPrivate(ref resource.Ref, spec proto.Message) error {
	r, ok := spec.(*resourcev1.Route)
	if !ok {
		return nil
	}
	if r.GetAccess().GetSignIn() != nil && !s.signsIn {
		return fmt.Errorf("%w: the agent on %s is from before Dockwell signed people in to a route with a provider, which %s asks for. Update the agent on %s",
			resource.ErrAgentTooOld, s.name, ref.Name, s.name)
	}
	if s.keepsRoutesPrivate || len(r.GetAccess().GetAllow())+len(r.GetAccess().GetUsers()) == 0 {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before Dockwell kept strangers out of a route, which %s asks for, so it would let anyone in. Update the agent on %s",
		resource.ErrAgentTooOld, s.name, ref.Name, s.name)
}

// checkFolders refuses a spec with a mount that makes its missing folder as an
// owner, for an agent that doesn't say it does: it would make the folder root's,
// which what runs as that owner can't write.
func (s *Session) checkFolders(ref resource.Ref, spec proto.Message) error {
	if s.makesFolders || spec == nil || !makesFolder(spec.ProtoReflect()) {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before Dockwell made a missing folder as its owner, which %s asks for, so it would be root's. Update the agent on %s",
		resource.ErrAgentTooOld, s.name, ref.Name, s.name)
}

// checkOwnSettings refuses a spec whose container asks something of itself, such as
// a hostname or its limits, for an agent that doesn't say it sets them: it would
// leave them out, and what runs wouldn't be what the plan said (ADR 0085).
func (s *Session) checkOwnSettings(ref resource.Ref, spec proto.Message) error {
	if s.ownSettings || spec == nil || !asksOfItself(spec.ProtoReflect()) {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before Dockwell set a container's hostname, limits and the like, which %s asks for, so it would leave them out. Update the agent on %s",
		resource.ErrAgentTooOld, s.name, ref.Name, s.name)
}

// checkHostAccess refuses a spec that reaches the server through a device, a GPU,
// a security option, the server's processes or a sysctl, or has a field that came
// with them, for an agent that doesn't say it runs them: it would make the
// container without them (ADR 0097).
func (s *Session) checkHostAccess(ref resource.Ref, spec proto.Message) error {
	if s.runsHostAccess || spec == nil || !anyContainer(spec.ProtoReflect(), containerkind.WritesHostAccess) {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before Dockwell ran a container's devices, GPUs, security options, sysctls, health check start_interval and names on one network, which %s asks for, so it would leave them out. Update the agent on %s",
		resource.ErrAgentTooOld, s.name, ref.Name, s.name)
}

// checkSecretFiles covers plans, apply and sealed desired-state fills.
func (s *Session) checkSecretFiles(ref resource.Ref, spec proto.Message) error {
	if spec != nil && !s.mountsSecretFiles && anyContainer(spec.ProtoReflect(), func(c *resourcev1.Container) bool {
		return len(binding.SecretFileMounts(c)) > 0
	}) {
		return fmt.Errorf("%w: the agent on %s can't mount the secret files %s uses, so Dockwell can't deploy it there. Update the agent on %s or restore write access to its data directory", resource.ErrAgentTooOld, s.name, ref.Name, s.name)
	}
	return nil
}

func (s *Session) checkFiles(ref resource.Ref, spec proto.Message) error {
	if err := s.checkSecretFiles(ref, spec); err != nil {
		return err
	}
	if s.writesFiles || spec == nil || !mountsFile(spec.ProtoReflect()) {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before Dockwell wrote the files a container mounts, which %s does, so it would run without them. Update the agent on %s",
		resource.ErrAgentTooOld, s.name, ref.Name, s.name)
}

// checkVolumeOwners refuses a spec that names a volume's owner, for an agent that
// doesn't say it gives one: it would leave the volume root's, which what runs as
// that owner can't write (ADR 0085).
func (s *Session) checkVolumeOwners(ref resource.Ref, spec proto.Message) error {
	if s.ownsVolumes || spec == nil || !ownsVolume(spec.ProtoReflect()) {
		return nil
	}
	return fmt.Errorf("%w: the agent on %s is from before Dockwell gave a new volume the owner its mount names, which %s asks for, so it would be root's. Update the agent on %s",
		resource.ErrAgentTooOld, s.name, ref.Name, s.name)
}

// ownsVolume reports a spec with a container that names a volume's owner.
func ownsVolume(m protoreflect.Message) bool {
	return anyContainer(m, func(c *resourcev1.Container) bool {
		return slices.ContainsFunc(c.GetMounts(), func(mount *resourcev1.Mount) bool { return mount.GetVolume() != "" && mount.GetMakeOwner() != "" })
	})
}

// mountsFile reports a spec with a container that mounts a file Dockwell writes.
func mountsFile(m protoreflect.Message) bool {
	return anyContainer(m, func(c *resourcev1.Container) bool {
		return slices.ContainsFunc(c.GetMounts(), func(mount *resourcev1.Mount) bool { return mount.GetFile() != nil })
	})
}

// asksOfItself reports a spec with a container that asks something of itself.
func asksOfItself(m protoreflect.Message) bool {
	return anyContainer(m, containerkind.AsksOfItself)
}

// anyContainer reports a spec with a container that is.
func anyContainer(m protoreflect.Message, is func(*resourcev1.Container) bool) bool {
	if c, ok := m.Interface().(*resourcev1.Container); ok {
		return is(c)
	}
	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.IsList() && fd.Message() != nil:
			for i := range v.List().Len() {
				found = found || anyContainer(v.List().Get(i).Message(), is)
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
				found = found || anyContainer(e.Message(), is)
				return !found
			})
		case fd.Message() != nil && !fd.IsList() && !fd.IsMap():
			found = anyContainer(v.Message(), is)
		}
		return !found
	})
	return found
}

// makesFolder reports a spec with a mount that names an owner to make it as.
func makesFolder(m protoreflect.Message) bool {
	found := false
	m.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		switch {
		case fd.Name() == "make_owner" && fd.Kind() == protoreflect.StringKind:
			found = v.String() != ""
		case fd.IsList() && fd.Message() != nil:
			for i := range v.List().Len() {
				if makesFolder(v.List().Get(i).Message()) {
					found = true
				}
			}
		case fd.IsMap() && fd.MapValue().Message() != nil:
			v.Map().Range(func(_ protoreflect.MapKey, e protoreflect.Value) bool {
				found = found || makesFolder(e.Message())
				return !found
			})
		case fd.Message() != nil && !fd.IsList() && !fd.IsMap():
			found = makesFolder(v.Message())
		}
		return !found
	})
	return found
}

func (s *Session) noDeliveryKey(ref resource.Ref) error {
	return fmt.Errorf("the agent on %s sent no delivery key, so it can't receive the variables and secrets %s uses. Update the agent on %s",
		s.name, ref.Name, s.name)
}

// Observe asks the agent for resources as the server has them.
func (s *Session) Observe(ctx context.Context, refs []resource.Ref) ([]proto.Message, error) {
	if err := s.checkReads(ctx, refs); err != nil {
		return nil, err
	}
	call := &agentv1.ObserveCall{}
	for _, ref := range refs {
		if err := s.supports(ref); err != nil {
			return nil, err
		}
		call.Resources = append(call.Resources, resourcepb.Ref(ref))
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Observe{Observe: call}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	got := r.GetObserve().GetResources()
	if len(got) != len(refs) {
		return nil, fmt.Errorf("%s's agent read %d resources of %d", s.name, len(got), len(refs))
	}
	out := make([]proto.Message, len(refs))
	for i, o := range got {
		if o.Spec == nil {
			continue // the server doesn't have it
		}
		ref := refs[i] //nolint:gosec // got has as many as refs, as checked above
		if out[i], err = s.agents.kinds.Decode(ref.Kind, o.GetSpec()); err != nil {
			return nil, fmt.Errorf("can't read %s from %s's agent: %w", ref, s.name, err)
		}
	}
	return out, nil
}

// restoreProto is what a restore brings back, as the agent is told it.
func restoreProto(r resource.RestoreSource) *agentv1.RestoreSource {
	out := &agentv1.RestoreSource{
		PreviewSeed:    r.PreviewSeed,
		BackupId:       r.Backup,
		Undoes:         r.Undoes,
		ChangeId:       r.Change,
		ImportId:       r.ImportID,
		ImportDatabase: r.ImportDatabase,
		ImportFilename: r.ImportFilename,
		ImportFormat:   r.ImportFormat,
		HostPath:       r.HostPath,
	}
	if r.IntoNew() {
		out.From = resourcepb.Ref(r.From)
	}
	return out
}

func desiredProto(ref resource.Ref, spec proto.Message) (*agentv1.DesiredResource, error) {
	d := &agentv1.DesiredResource{Resource: resourcepb.Ref(ref)}
	if spec != nil {
		b, err := resource.Encode(spec)
		if err != nil {
			return nil, err
		}
		d.Spec = b
	}
	return d, nil
}

// upload is one logs call's stream of lines, on its way from SendLogs to
// whoever waits for them.
type upload struct {
	server   string
	token    uint64
	messages chan *agentv1.SendLogsRequest
	done     chan struct{}
}

// openUpload notes a logs call about to be made. The token that names it is
// random, so one server's agent can't guess at another's calls, and each call
// checks the server's identity too.
func (a *Agents) openUpload(server string) *upload {
	a.mu.Lock()
	defer a.mu.Unlock()
	for {
		var b [8]byte
		_, _ = rand.Read(b[:])
		token := binary.BigEndian.Uint64(b[:])
		if _, taken := a.uploads[token]; token == 0 || taken {
			continue
		}
		up := &upload{server: server, token: token, messages: make(chan *agentv1.SendLogsRequest), done: make(chan struct{})}
		a.uploads[token] = up
		return up
	}
}

func (a *Agents) closeUpload(up *upload) {
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.uploads, up.token)
	close(up.done)
}

// uploadFor finds a logs call of a server, or nil.
func (a *Agents) uploadFor(server string, token uint64) *upload {
	a.mu.Lock()
	defer a.mu.Unlock()
	if up := a.uploads[token]; up != nil && up.server == server {
		return up
	}
	return nil
}

// ReadsLogWindows reports whether the agent can read the first or last lines of a log window.
func (s *Session) ReadsLogWindows() bool { return s.readsLogWindows }

// Logs asks the agent to read logs, and passes each message of what it reads
// to each until it has read it all, or each fails, or ctx ends, which stops the
// reading on the agent at once. each may block: the agent drops what it can't
// send meanwhile, and says how much.
//
// It returns ErrLost when the stream ends first, and ErrNotConnected when the
// call never reached the agent. When the agent stopped it to move to a new stream,
// or moved before it got there, that is ErrMoving too, as the agent is on its way
// back. A reader carries on with the next stream.
func (s *Session) Logs(ctx context.Context, call *agentv1.LogsCall, each func(*agentv1.SendLogsRequest) error) error {
	up := s.agents.openUpload(s.server)
	defer s.agents.closeUpload(up)
	call.Stream = up.token
	c := &agentv1.Call{Call: &agentv1.Call_Logs{Logs: call}}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if s.moving() {
			return s.stoppedToMove()
		}
		return s.notConnected()
	}
	s.next++
	c.Id = s.next
	result := make(chan *agentv1.CallResult, 1)
	s.pending[c.Id] = result
	s.mu.Unlock()
	cancel := func() {
		s.mu.Lock()
		delete(s.pending, c.GetId())
		s.mu.Unlock()
		// Best effort: closing the upload stops it too.
		_ = s.write(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Cancel{Cancel: &agentv1.CancelCall{Id: c.GetId()}}})
	}
	if err := s.writeCall(&agentv1.ConnectResponse{Message: &agentv1.ConnectResponse_Call{Call: c}}); err != nil {
		s.mu.Lock()
		delete(s.pending, c.GetId())
		s.mu.Unlock()
		if errors.Is(err, ErrMoving) {
			return s.stoppedToMove()
		}
		return s.notConnected()
	}
	// The result and the stream's end can both be ready when the select wakes, as
	// each may take its time, and Go picks one at random. A result that is there
	// wins: the agent answered, and a read that finished hasn't lost its agent.
	var r *agentv1.CallResult
wait:
	for {
		select {
		case m := <-up.messages:
			if err := each(m); err != nil {
				cancel()
				return err
			}
		case r = <-result:
			break wait
		case <-s.done:
			select {
			case r = <-result:
				break wait
			default:
			}
			// An agent moves as soon as it hears the control plane has stopped
			// sending, which can be before a read it stopped has answered.
			if s.moving() {
				return s.stoppedToMove()
			}
			return fault.New(ErrLost, "%s's agent disconnected while it read logs", s.name)
		case <-ctx.Done():
			cancel()
			return ctx.Err()
		}
	}
	switch e := r.GetError(); {
	case e == nil:
		return nil
	case e.GetDraining():
		// It can say so before it says it is moving, so this goes by the answer.
		return s.stoppedToMove()
	default:
		return &resource.ServerError{Server: s.name.String(), Err: errors.New(e.GetMessage())}
	}
}

// stoppedToMove is a logs call that didn't finish as the agent moves to a new stream.
func (s *Session) stoppedToMove() error {
	return fmt.Errorf("%w: %w", ErrMoving, s.notConnected())
}

// LogSources asks the agent which containers a service has logs from.
func (s *Session) LogSources(ctx context.Context, call *agentv1.LogSourcesCall) ([]*dockwellv1.LogSource, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_LogSources{LogSources: call}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetLogSources().GetSources(), nil
}

// Adoption asks the agent what a container would be as the service ref.
func (s *Session) Adoption(ctx context.Context, container string, ref resource.Ref) (resource.Adoption, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Adoption{Adoption: &agentv1.AdoptionCall{Container: container, Resource: resourcepb.Ref(ref)}}}, ObserveTimeout, nil)
	if err != nil {
		return resource.Adoption{}, err
	}
	a := r.GetAdoption()
	spec, err := s.agents.kinds.Decode(ref.Kind, a.GetSpec())
	if err != nil {
		return resource.Adoption{}, fmt.Errorf("can't read %s from %s's agent: %w", container, s.name, err)
	}
	out := resource.Adoption{Spec: spec, Refused: a.GetRefused(), Shows: a.GetShows(), Manager: a.GetManager(), Folder: a.GetFolder(), LeanedOn: a.GetLeanedOn(), Invalid: a.GetInvalid()}
	for _, l := range a.GetLinkAliases() {
		out.LinkAliases = append(out.LinkAliases, resource.LinkAlias{Container: l.GetContainer(), Service: l.GetService(), Alias: l.GetAlias(), Network: l.GetNetwork()})
	}
	return out, nil
}

// Containers asks the agent what Docker lists: every container, or the one named.
func (s *Session) Containers(ctx context.Context, container string) (*agentv1.ContainersResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Containers{Containers: &agentv1.ContainersCall{Container: container}}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetContainers(), nil
}

// ErrAgentOutdated is an agent older than the control plane, which doesn't
// know a call it was sent.
var ErrAgentOutdated = errors.New("its agent is older than the control plane, and doesn't know how. Update it by running the install script on the server again")

// unknownCall says whether an agent answered that it doesn't know a call, as
// every agent says it.
func unknownCall(err error) bool {
	return err != nil && strings.Contains(err.Error(), "doesn't know that call")
}

// Firewall asks the agent what filters the server's inbound traffic.
func (s *Session) Firewall(ctx context.Context) (*dockwellv1.ServerFirewall, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Firewall{Firewall: &agentv1.FirewallCall{}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return nil, ErrAgentOutdated
	}
	if err != nil {
		return nil, err
	}
	if r.GetFirewall() == nil {
		return nil, ErrAgentOutdated
	}
	return r.GetFirewall(), nil
}

// TaskRuns reads the runs a server's scheduled tasks have had past after, and lets
// the agent go of those at or before it (ADR 0053).
func (s *Session) TaskRuns(ctx context.Context, after string) (*agentv1.TaskRunsResult, error) {
	if err := s.supports(resource.Ref{Kind: "task", Name: "runs"}); err != nil {
		return nil, err
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_TaskRuns{TaskRuns: &agentv1.TaskRunsCall{After: after}}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetTaskRuns(), nil
}

// RunTask runs a scheduled task now, and returns its run, started.
func (s *Session) RunTask(ctx context.Context, ref resource.Ref) (*dockwellv1.TaskRun, error) {
	if err := s.supports(ref); err != nil {
		return nil, err
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_RunTask{RunTask: &agentv1.RunTaskCall{Task: resourcepb.Ref(ref)}}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetRunTask().GetRun(), nil
}

// SSH asks the server's agent how SSH lets people in.
func (s *Session) SSH(ctx context.Context) (*dockwellv1.ServerSsh, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Ssh{Ssh: &agentv1.SshCall{}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return nil, ErrAgentOutdated
	}
	if err != nil {
		return nil, err
	}
	if r.GetSsh() == nil {
		return nil, ErrAgentOutdated
	}
	return r.GetSsh(), nil
}

// Fail2ban asks the server's agent what fail2ban does.
func (s *Session) Fail2ban(ctx context.Context) (*dockwellv1.ServerFail2Ban, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Fail2Ban{Fail2Ban: &agentv1.Fail2BanCall{}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return nil, ErrAgentOutdated
	}
	if err != nil {
		return nil, err
	}
	if r.GetFail2Ban() == nil {
		return nil, ErrAgentOutdated
	}
	return r.GetFail2Ban(), nil
}

// accessWait reads what a step waits for, if anything, with its deadline by
// the control plane's clock where the agent said how long was left.
func accessWait(w *agentv1.AccessWait) *resource.AccessWait {
	if w == nil {
		return nil
	}
	out := &resource.AccessWait{Deadline: w.GetDeadline().AsTime(), SSHPorts: w.GetSshPorts(), SSHAccount: w.GetSshAccount()}
	if left := w.GetLeft(); left != nil {
		out.Left = left.AsDuration()
		out.Deadline = time.Now().Add(out.Left)
	}
	return out
}

func firstStartRetry(r *agentv1.FirstStartRetry) *resource.FirstStartRetry {
	if r == nil {
		return nil
	}
	return &resource.FirstStartRetry{
		ExitCode: int(r.GetExitCode()),
		Attempt:  int(r.GetAttempt()),
	}
}

// ConfirmAccess confirms a change to the server's firewall that waits for its
// confirmation, and says what the agent did: kept it, or had put back the
// firewall already.
func (s *Session) ConfirmAccess(ctx context.Context, changeID string) (resource.AccessVerdict, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_ConfirmAccess{ConfirmAccess: &agentv1.ConfirmAccessCall{ChangeId: changeID}}}, ObserveTimeout, nil)
	if unknownCall(err) {
		return 0, ErrAgentOutdated
	}
	if err != nil {
		return 0, err
	}
	if failure := r.GetConfirmAccess().GetSshFailure(); failure != "" {
		return 0, &resource.SSHKeepError{Message: failure}
	}
	switch r.GetConfirmAccess().GetVerdict() {
	case agentv1.AccessVerdict_ACCESS_VERDICT_KEPT:
		return resource.AccessKept, nil
	case agentv1.AccessVerdict_ACCESS_VERDICT_ROLLED_BACK:
		return resource.AccessRolledBack, nil
	case agentv1.AccessVerdict_ACCESS_VERDICT_NOT_WAITING:
		return resource.AccessNotWaiting, nil
	case agentv1.AccessVerdict_ACCESS_VERDICT_NOT_KEPT:
		return resource.AccessNotKept, nil
	case agentv1.AccessVerdict_ACCESS_VERDICT_NOT_PROVED:
		return resource.AccessNotProved, nil
	case agentv1.AccessVerdict_ACCESS_VERDICT_UNSPECIFIED:
	}
	return 0, errors.New("the agent said nothing of the change")
}

// backupTaken reads what a step took.
func backupTaken(b *agentv1.BackupResult) *resource.BackupTaken {
	if b == nil {
		return nil
	}
	return &resource.BackupTaken{
		ID: b.GetId(), Method: resourcepb.BackupMethodFrom(b.GetMethod()), Database: b.GetDatabase(), SHA256: b.GetSha256(), Size: b.GetSizeBytes(), Changed: b.GetFilesChanged(),
		One: b.GetOneDatabase(),
	}
}

// BackupPreview asks the agent what backing up a volume would do.
func (s *Session) BackupPreview(ctx context.Context, volume resource.Ref) (*agentv1.BackupPreviewResult, error) {
	return s.BackupPreviewHostPath(ctx, volume, "")
}

// BackupPreviewHostPath asks the agent what backing up a volume or website folder would do.
func (s *Session) BackupPreviewHostPath(ctx context.Context, target resource.Ref, hostPath string) (*agentv1.BackupPreviewResult, error) {
	call := &agentv1.BackupPreviewCall{Volume: resourcepb.Ref(target), HostPath: hostPath}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_BackupPreview{BackupPreview: call}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetBackupPreview(), nil
}

// Databases asks the agent what its databases say of themselves, each read in its
// own container (ADR 0038). It changes nothing.
func (s *Session) Databases(ctx context.Context, call *agentv1.DatabaseCall) (*agentv1.DatabaseResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Database{Database: call}}, ObserveTimeout, nil)
	if err != nil {
		return nil, err
	}
	read := r.GetDatabase()
	if read == nil || len(read.GetReadings()) != len(call.GetDatabases()) {
		return nil, errors.New("the agent didn't answer for each database it was asked about. Update it to the control plane's version")
	}
	return read, nil
}

// BackupTimeout bounds one backup, which runs for as long as its volume takes.
const BackupTimeout = 24 * time.Hour

// Backup asks the agent to back up a volume, and waits until it has. Progress comes
// through ctx (resource.WithProgress).
func (s *Session) Backup(ctx context.Context, call *agentv1.BackupCall) (*agentv1.BackupResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Backup{Backup: call}}, BackupTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetBackup(), nil
}

// DrillTimeout bounds one restore drill: the agent's own most, and a moment to clean
// up after it.
const DrillTimeout = 6*time.Hour + 10*time.Minute

// Drills says the agent checks that a backup restores (ADR 0068).
func (s *Session) Drills() bool { return s.drills }

// DrillBackup asks the agent to check that a backup on its disk restores, in a
// container and a volume it throws away. How it went is its result, however it
// ended; an error is a call that didn't run or didn't come back. Progress comes
// through ctx.
func (s *Session) DrillBackup(ctx context.Context, call *agentv1.DrillBackupCall) (*agentv1.DrillBackupResult, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_DrillBackup{DrillBackup: call}}, DrillTimeout, nil)
	if err != nil {
		return nil, err
	}
	return r.GetDrillBackup(), nil
}

// TestsSFTPDestinations reports whether this agent can probe SFTP from its network.
func (s *Session) TestsSFTPDestinations() bool { return s.testsSFTPDestinations }

// TestSFTPDestination runs the destination checks with credentials sealed to this agent.
func (s *Session) TestSFTPDestination(ctx context.Context, destination map[string]string, timeout time.Duration) (*dockwellv1.TestBackupDestinationResponse, error) {
	call := &agentv1.TestSftpDestinationCall{}
	prepare := s.sealing(nil, destination, func(sealed []byte) { call.Destination = sealed })
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_TestSftpDestination{TestSftpDestination: call}}, timeout, prepare)
	if err != nil {
		return nil, err
	}
	out := r.GetTestSftpDestination()
	if out == nil || out.GetSftp() == nil {
		return nil, errors.New("the agent returned no SFTP test results")
	}
	return out, nil
}

// SendBackup asks the agent to send a backup that's on the disk to its destination,
// sealed to whichever stream the call goes out on, so it opens on no other. Progress
// comes through ctx.
func (s *Session) SendBackup(ctx context.Context, call *agentv1.SendBackupCall, destination map[string]string) (*agentv1.SendBackupResult, error) {
	prepare := s.sealing(call.GetVolume(), destination, func(sealed []byte) { call.Destination = sealed })
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_SendBackup{SendBackup: call}}, BackupTimeout, prepare)
	if err != nil {
		return nil, err
	}
	return r.GetSendBackup(), nil
}

// FetchBackup asks the agent to bring a backup back from where it was sent.
func (s *Session) FetchBackup(ctx context.Context, call *agentv1.FetchBackupCall, destination map[string]string) (*agentv1.BackupResult, error) {
	prepare := s.sealing(call.GetVolume(), destination, func(sealed []byte) { call.Destination = sealed })
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_FetchBackup{FetchBackup: call}}, BackupTimeout, prepare)
	if err != nil {
		return nil, err
	}
	return r.GetFetchBackup(), nil
}

// DeleteBackup asks the agent to remove a backup from the disk, and from where it
// was sent, if destination says. It says if the destination kept it.
func (s *Session) DeleteBackup(ctx context.Context, call *agentv1.DeleteBackupCall, destination map[string]string) (*agentv1.DeleteBackupResult, error) {
	prepare := s.sealing(call.GetVolume(), destination, func(sealed []byte) { call.Destination = sealed })
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_DeleteBackup{DeleteBackup: call}}, s.agents.applyTimeout, prepare)
	if err != nil {
		return nil, err
	}
	return r.GetDeleteBackup(), nil
}

// CancelBuild asks the server to stop a build that waits or runs, and says whether
// there was one.
func (s *Session) CancelBuild(ctx context.Context, call *agentv1.CancelBuildCall) (bool, error) {
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_CancelBuild{CancelBuild: call}}, PlanTimeout, nil)
	if err != nil {
		return false, err
	}
	return r.GetCancelBuild().GetStopping(), nil
}

// DetectBuild reads how a commit would build on the server, building nothing. The
// first on a server fetches Railpack and mise, so it gets longer than a plan.
func (s *Session) DetectBuild(ctx context.Context, call *agentv1.DetectBuildCall) (*dockwellv1.BuildDetection, error) {
	prepare, err := s.detectGitAuth(ctx, call)
	if err != nil {
		return nil, err
	}
	packPrepare, cleanupPack, err := s.detectGitPack(ctx, call)
	if err != nil {
		return nil, err
	}
	if cleanupPack != nil {
		defer cleanupPack()
	}
	if packPrepare != nil {
		prepare = packPrepare
	}
	r, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_DetectBuild{DetectBuild: call}}, DetectTimeout, prepare)
	if err != nil {
		return nil, err
	}
	return r.GetDetectBuild().GetDetection(), nil
}

// DetectTimeout bounds reading how a commit builds, which the agent bounds at three
// minutes of its own.
const DetectTimeout = 4 * time.Minute

// sealing readies a call that carries a destination, for each stream it goes out on.
func (s *Session) sealing(volume *dockwellv1.ResourceRef, destination map[string]string, set func([]byte)) func(*Session) error {
	if len(destination) == 0 {
		return nil
	}
	ref := resourcepb.FromRef(volume)
	return func(on *Session) error {
		sealed, err := on.seal(ref, destination)
		if err != nil {
			return err
		}
		set(sealed)
		return nil
	}
}

// Forgotten tells a server which services' kept logs are out of reach.
func (s *Session) Forgotten(ctx context.Context, services []*agentv1.ForgottenService) error {
	_, err := s.call(ctx, &agentv1.Call{Call: &agentv1.Call_Forgotten{Forgotten: &agentv1.ForgottenCall{Services: services}}}, ObserveTimeout, nil)
	return err
}

// Old agents must never discard stop intent or perform a whole-workload restart.
func (s *Session) checkWorkloadControls(spec proto.Message, exactRestart string) error {
	if isPausedWorkload(spec) && !s.managedContainerPause {
		return s.managedPauseError()
	}
	if s.dockerCapabilities.GetWorkloadControls() || resource.RunIntent(spec) == 0 && exactRestart == "" {
		return nil
	}
	return s.workloadControlsError()
}

func isPausedWorkload(spec proto.Message) bool {
	return resource.RunIntent(spec) == resourcev1.DesiredRunState_DESIRED_RUN_STATE_PAUSED
}

func (s *Session) managedPauseError() error {
	return fmt.Errorf("%w: update the agent on %s to pause or unpause a managed workload", resource.ErrAgentTooOld, s.name)
}

func (s *Session) workloadControlsError() error {
	return fmt.Errorf("%w: update the agent on %s to use managed Docker workload controls", resource.ErrAgentTooOld, s.name)
}

// DockerUpgrade separates the pinned write from read-only plan and receipt
// queries. Recheck capabilities on the actual session after a handoff.
func (s *Session) DockerUpgrade(ctx context.Context, ref resource.Ref, ask *agentv1.UpgradeDocker) (*dockwellv1.HostDockerUpgrade, error) {
	d := &agentv1.DesiredResource{Resource: resourcepb.Ref(ref), UpgradeDocker: ask}
	call := &agentv1.Call{Call: &agentv1.Call_Plan{Plan: &agentv1.PlanCall{Desired: []*agentv1.DesiredResource{d}}}}
	write := ask.Operation == "start" || ask.Operation == "release" || ask.Operation == "seal"
	if write {
		call.Call = &agentv1.Call_Apply{Apply: &agentv1.ApplyCall{Desired: d, Step: &dockwellv1.PlanStep{Action: dockwellv1.PlanAction_PLAN_ACTION_UPDATE, DockerUpgrade: ask.Reviewed}}}
	}
	reply, err := s.call(ctx, call, PlanTimeout, func(on *Session) error {
		if !on.dockerUpgrades {
			return fault.New(ErrOlderAgent, "Upgrade the agent on %s before upgrading Docker", on.name)
		}
		if ask.Control && !on.controlStoreIndependent && (ask.Operation == "plan" || ask.Operation == "start") {
			return fmt.Errorf("the control store may stop with Docker. Upgrade by hand or move the store. %s", on.controlStoreProblem)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if write && reply.GetApply() != nil {
		return nil, nil
	}
	if steps := reply.GetPlan().GetSteps(); !write && len(steps) == 1 && steps[0].GetDockerUpgrade() != nil {
		return steps[0].GetDockerUpgrade(), nil
	}
	return nil, errors.New("the agent returned no Docker receipt. Check its version and connection")
}

// RotateSSHKeys sends a read-only preview or advances an approved host step.
func (s *Session) RotateSSHKeys(ctx context.Context, ref resource.Ref, q *agentv1.SshKeyRotation) (*agentv1.SshKeyResult, error) {
	d := &agentv1.DesiredResource{Resource: resourcepb.Ref(ref), SshKeys: q}
	call := &agentv1.Call{Call: &agentv1.Call_Plan{Plan: &agentv1.PlanCall{Desired: []*agentv1.DesiredResource{d}}}}
	if q.Change != "" {
		call.Call = &agentv1.Call_Apply{Apply: &agentv1.ApplyCall{Desired: d, Step: &dockwellv1.PlanStep{Action: dockwellv1.PlanAction_PLAN_ACTION_UPDATE, SshKeys: q.Reviewed}}}
	}
	reply, err := s.call(ctx, call, PlanTimeout, func(on *Session) error {
		if !on.sshKeyRotation {
			return fault.New(ErrOlderAgent, "Upgrade the agent on %s before rotating SSH keys", on.name)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if reply.GetSshKeys() == nil {
		return nil, errors.New("the agent returned no SSH key receipt. Check its version and connection")
	}
	// With no current SSH session the stream still identifies the server
	// independently of its display name. An explicitly set address wins.
	if u := reply.GetSshKeys().GetRotation().GetReviewed(); q.Change == "" && u != nil && u.Address == "" {
		u.Address = s.sshAddress
	}
	return reply.GetSshKeys(), nil
}
