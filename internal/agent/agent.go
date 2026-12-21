// SPDX-License-Identifier: AGPL-3.0-only

// Package agent is the agent role: the part of dockwell that runs on every
// server. It holds the server's identity and keeps it fresh, and keeps one
// stream open to the control plane, reporting what the server is and how
// busy it is. The control plane calls the agent's drivers over the same
// stream, to plan, apply and observe the resources on the server.
package agent

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net"
	"net/http/httptrace"
	"net/netip"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	"connectrpc.com/connect"

	"google.golang.org/protobuf/types/known/timestamppb"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/artifact"
	"github.com/dockwell/dockwell/internal/agent/collect"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/agent/sampling"
	"github.com/dockwell/dockwell/internal/agent/system"
	"github.com/dockwell/dockwell/internal/agent/terminal"
	"github.com/dockwell/dockwell/internal/agent/tunnels"
	"github.com/dockwell/dockwell/internal/agent/updates"
	backupseal "github.com/dockwell/dockwell/internal/backup/seal"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/delivery"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/probe"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/binding"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/dockerdaemon"
	networkkind "github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/service"
)

// AccessConfirmer keeps a change to the firewall that waits for its
// confirmation, and says what the server holds of Dockwell's firewall now
// (ADR 0052).
type AccessConfirmer interface {
	Confirm(ctx context.Context, change string) resource.AccessVerdict
	Applied() access.Applied
}

// Config configures Run.
type Config struct {
	drains *drainManager
	// samples is the one sampling loop the stream and the drains read.
	samples *sampling.Loop
	Mesh    interface {
		Restore(context.Context) error
		Apply(context.Context, *agentv1.MeshDesired) error
		Report(context.Context) *agentv1.MeshReport
		Forget(context.Context) error
	}

	toolbox   *hostToolbox
	artifacts *artifact.Spool
	// ArtifactClock supplies the lease clock for tests. Nil uses the system clock.
	ArtifactClock func() time.Time
	Logger        *slog.Logger
	// Dir is the agent's data directory, holding its identity.
	Dir string
	// Identity is this server's identity, loaded from Dir.
	Identity *enroll.Identity
	// Build is reported to the control plane.
	Build buildinfo.Info
	// Collector samples the server. Nil means this machine.
	Collector *collect.Collector
	// Drivers are the kinds of resource this agent manages. It offers
	// those that can run now in its hello, and says why it can't run the
	// rest, such as the Docker kinds while Docker isn't running; it checks
	// again every KindsEvery and tells the control plane what changed. Nil
	// manages none.
	Drivers *resource.Registry
	// Desired hears of each step the agent applies. Nil keeps nothing, and puts
	// nothing back while the control plane is away.
	Desired  Desired
	previews *previewManager
	// Journal is where the agent writes down what it did on its own while the
	// control plane was away, which it sends as a stream opens. Nil writes
	// nothing down.
	Journal *desired.Journal
	// AwayAfter is how long the agent goes without a stream before it puts back
	// on its own what its server should run, and ReconcileEvery how often it
	// looks then. Zero means DefaultAwayAfter and DefaultReconcileEvery.
	AwayAfter, ReconcileEvery time.Duration
	// KindsEvery is how often the agent checks which kinds it can run.
	// Zero means DefaultKindsEvery.
	KindsEvery time.Duration
	// Domains says where this server's routes' certificates stand, which the
	// agent tells the control plane as its stream opens and whenever they
	// change. Nil says nothing.
	Domains DomainReporter
	// Public hears the public address the control plane knows this server by.
	// Nil ignores it.
	Public PublicAddressListener
	// Certificates loads the certificates the control plane proves by DNS-01 into
	// this server's ingress, and hears whether the control plane is there (ADR
	// 0088). Nil loads none, and the agent's hello says so.
	Certificates CertificateLoader
	// Fleet balances fleet routes across replicas on other servers (ADR 0120). Nil
	// on a server with no ingress.
	Fleet FleetBalancer
	// AccessLogs turns the ingress's access log on and off for drains (ADR
	// 0141 slice 4a). Nil is a server whose ingress writes none.
	AccessLogs AccessLogs
	// NoLookup keeps this server from asking a public STUN server how it reaches
	// the internet (ADR 0034).
	NoLookup bool
	// Logs reads what this server's containers print. Nil reads none.
	Logs LogReader
	// Tools runs the server's own tools, such as ufw and nft, as ADR 0043 has
	// it. Nil runs none, as in a test.
	Tools *hosttool.Runner
	// System reads the server's system services (ADR 0067), on a runner of its
	// own, not Tools. Nil reads none.
	System *system.Reader
	// Access keeps a change to the firewall that waits for its confirmation,
	// when the control plane confirms it. Nil keeps none.
	Access AccessConfirmer
	// Fail2banProtected resolves the control server addresses that manual bans must leave alone.
	Fail2banProtected func(context.Context) ([]string, error)
	// Jails says the fail2ban jails Dockwell holds, by name, for the read to
	// carry each beside the jail as it runs. Nil says none.
	Jails func() map[string]*resourcev1.Jail
	// SSHSessions says the addresses signed in over SSH from outside now, for a
	// jail's form to put in what it never bans. Nil says none.
	SSHSessions func(ctx context.Context) []string
	// Docker lists this server's containers. Nil lists none.
	Docker         *docker.Client
	DockerSettings *dockerdaemon.Driver
	// RunControl restores paused workload intent after Docker restarts.
	RunControl *container.Docker
	// DockerIngressImage is the configured ingress image, including local overrides.
	DockerIngressImage string
	DockerVolumeKept   func(string) (bool, error)
	// Probes checks a connection from where an app is (ADR 0099). Nil checks none.
	Probes *probe.Runner
	// Tunnels finds the Cloudflare tunnels cloudflared runs here (ADR 0104). Nil
	// finds none.
	Tunnels *tunnels.Finder
	// Backups takes and removes backups of this server's volumes. Nil takes none.
	Backups BackupTaker
	// Databases reads this server's databases, each in its own container (ADR
	// 0038). Nil reads none.
	Databases        DatabaseReader
	FleetVolumes     *mesh.FleetVolumes
	PostgresReplicas interface {
		Call(context.Context, *agentv1.PostgresReplicaCall) (*agentv1.PostgresReplicaResult, error)
	}
	DatabaseFailoverLeases interface {
		Capability(context.Context) (bool, string)
		HelloStates() []*agentv1.DatabaseFailoverAgentState
		AttachStream(func(*agentv1.ConnectRequest) error) func()
		HandleControlReply(context.Context, *agentv1.DatabaseLeaseReply)
	}
	// Builds cancels the builds under way on this server, and reads how a commit
	// would build. Nil does neither.
	Builds Builds
	// Health says how this server's services are, which the agent tells the
	// control plane as its stream opens, when a state changes, and every so
	// often while checks run. Nil says nothing.
	Health HealthReporter
	// Files reads this server's disk for a person. Nil reads nothing.
	Files *files.Server
	// Updates reads which package updates wait on this server. Nil reads none.
	Updates      *updates.Reader
	ControlStore string
	engineWorker *engineWorker
	// UpgradesItself says the server's host upgrades the agent when a change asks
	// it to (ADR 0094).
	UpgradesItself bool
	// OnePanel reads what 1Panel keeps on this server, for an import (ADR 0056).
	// Nil reads nothing.
	OnePanel func(context.Context) (*agentv1.ReadOnePanelResult, error)
	// Panels reads what Coolify or Dokploy runs on this server, from Docker and its
	// folders, for an import (ADR 0089).
	Panels func(ctx context.Context, kind dockwellv1.PanelKind, checkDomains bool) (*agentv1.ReadPanelResult, error)
	// Images says how images are read from their registries, for a form (ADR
	// 0062). The zero value reads them as the server's Docker reaches registries.
	Images ImageReads
	// Tasks runs this server's scheduled tasks and keeps their runs (ADR 0053).
	// Nil runs none.
	Tasks TaskKeeper
	// Terminals opens shells on this server for a person, across streams. Run
	// runs it. Nil opens none.
	Terminals *terminal.Manager
	// CallGrace is how long a call gets to end once its time is up or its stream is
	// going, before it's left behind. Zero means DefaultCallGrace.
	CallGrace time.Duration
	// unfinished is what outlives its call, across this agent's streams.
	unfinished *unfinished
	// forwards carry connections to apps opened through the panel, across this
	// agent's streams.
	forwards *forwardPool
	// firewall reads what filters the server's inbound traffic, when asked.
	firewall *firewallReader
	// ssh reads how SSH lets people in, when asked.
	ssh *sshReader
	// fail2ban reads what fail2ban does, when asked.
	fail2ban *fail2banReader
	// presence is whether a stream is up, which the reconciler goes by.
	presence *presence
	// outlook keeps what the server found out from one stream to the next.
	outlook *outlook
	// disks adds up what takes the disk Docker's data is on, when asked.
	disks *diskUse
	// keepingControlBackup serializes bundles across this agent's streams.
	keepingControlBackup *sync.Mutex
	// generations is the highest generation of a control plane the agent has
	// seen, which it follows none below (ADR 0126).
	generations *generations
	// procs lists and ends processes, when asked.
	procs *processes
	// images reads images from their registries, when asked, and keeps what it
	// read for a while.
	images *images
	// ports says what holds the server's ports, for a form, keeping which
	// process holds each socket for a few seconds as the form asks again.
	ports *ingress.Holders
	// Hello changes what the agent says of itself as a stream opens, for a test
	// that stands in for an agent of another version. Nil changes nothing.
	Hello func(*agentv1.Hello)
	// Probe says whether what a website sends to answers. Nil is Probe, which
	// asks from this server.
	Probe func(context.Context, *agentv1.ProbeCall) *agentv1.ProbeResult
	// FleetLook looks at a fleet domain at another server's address. Nil is
	// FleetLook, which asks from this server.
	FleetLook func(context.Context, *agentv1.FleetLookCall) *agentv1.FleetLookResult
}

// Builds stops a build under way, and reads how a commit would build (ADR 0046).
type Builds interface {
	// CancelWithStatus stops a waiting or running build, or explains why it
	// cannot be stopped. by is who asked, for its log.
	CancelWithStatus(change string, svc resource.Ref, by string) (bool, error)
	// Detect reads a commit as a build would, and says how it would build. It
	// builds nothing.
	Detect(ctx context.Context, req service.BuildRequest) (*resource.BuildDetection, error)
}

// HealthReporter says how a server's services are (ADR 0027).
type HealthReporter interface {
	// Report is each container of a service, sorted, as of ScannedAt.
	Report() []*dockwellv1.InstanceHealth
	// ScannedAt is when it last read what the server runs: the zero time until it
	// has, when it has nothing to say.
	ScannedAt() time.Time
	// DockerUnreadableSince is since when it hasn't been able to read Docker,
	// including before it first has: the zero time while it can.
	DockerUnreadableSince() time.Time
	// Changed signals when Report has something new to say.
	Changed() <-chan struct{}
	// LastRunning is the start stamp and kernel tick of the last inspection of a running container.
	LastRunning(id string) (time.Time, uint64)
}

// PublicAddressListener uses what the control plane knows of a server's public
// address, which isn't on its interfaces (ADR 0034).
type PublicAddressListener interface {
	// SetPublicAddress takes what's known.
	SetPublicAddress(known *agentv1.PublicAddress)
}

// CertificateLoader loads the certificates the control plane proves by DNS-01 into a
// server's ingress, in place of those it had, and says how many it loaded (ADR
// 0088). HearControlPlane gives it what says whether the control plane is there.
type CertificateLoader interface {
	PutCertificates(ctx context.Context, certs []ingress.DNSCert) (int, error)
	HearControlPlane(up func() bool)
}

// FleetBalancer keeps what the control plane gives of a server's fleet routes, and
// says how their replicas are (ADR 0120).
type FleetBalancer interface {
	PutFleet(ctx context.Context, f ingress.Fleet) error
	FleetStatus(ctx context.Context) (uint64, []ingress.FleetStatus, error)
	// RemotesClosed says the proxy lists no replica on another server, as the
	// private network doesn't let it through to them now.
	RemotesClosed() bool
}

// sayFleetAddress tells the control plane whether this server can give fleet
// replicas their own addresses, and if not, why, in words and as a code (#1039).
func sayFleetAddress(hello *agentv1.Hello, fleet FleetBalancer) {
	if f, ok := fleet.(interface{ FleetAddress() bool }); ok {
		hello.FleetAddress = f.FleetAddress()
	}
	if hello.FleetAddress {
		return
	}
	if f, ok := fleet.(interface{ FleetAddressProblem() string }); ok {
		hello.FleetAddressProblem = f.FleetAddressProblem()
	}
	if f, ok := fleet.(interface {
		FleetAddressReason() dockwellv1.FleetAddressReason
	}); ok {
		hello.FleetAddressReason = f.FleetAddressReason()
	}
}

// AccessLogs turns the ingress's access log on or off, with no restart of the
// ingress, and says the file it's written to.
type AccessLogs interface {
	AccessLog(ctx context.Context, on bool) (string, error)
	// AccessLogFile is where it's written, whether it's on or not.
	AccessLogFile() string
}

// DomainReporter says where a server's routes' domains stand (ADR 0024).
type DomainReporter interface {
	// Domains is each domain, sorted.
	Domains() []*dockwellv1.DomainStatus
	// Ingress is where the server's ingress stands, or nil with no routes.
	Ingress() *dockwellv1.IngressStatus
	// DomainsChanged signals when Domains or Ingress has changed.
	DomainsChanged() <-chan struct{}
}

// LogReader reads a service's logs on this server. Its calls run apart from the
// engine's, each on a connection of its own, so log lines never stand between
// the control plane and the agent's stats, plans and applies.
type LogReader interface {
	// Sources lists the containers a service has logs from, leaving out what it
	// kept of revisions a deletion put out of reach, or the one container named.
	Sources(ctx context.Context, call *agentv1.LogSourcesCall) ([]*dockwellv1.LogSource, error)
	// Forgotten says which services' kept logs no reader may see any more.
	Forgotten(services []*agentv1.ForgottenService)
	// Stream reads what a call asks for, passing it to send, until it has read
	// it all or ctx ends. send may block: a follow drops what it can't send,
	// and says how much.
	Stream(ctx context.Context, call *agentv1.LogsCall, send func(*agentv1.SendLogsRequest) error) error
}

// TaskKeeper runs this server's scheduled tasks on its own clock, and keeps their
// runs until the control plane reads them (ADR 0053).
type TaskKeeper interface {
	// RunNow runs a task now, as its schedule would.
	RunNow(ctx context.Context, ref resource.Ref) (*dockwellv1.TaskRun, error)
	// Runs returns the runs past after, and lets go of the ones before it.
	Runs(after string) (*agentv1.TaskRunsResult, error)
	// RunsReady says a run started or ended.
	RunsReady() <-chan struct{}
	// Drain waits up to wait, once the agent is stopping, for the runs that stops
	// to end and be kept.
	Drain(wait time.Duration)
}

// BackupTaker takes and removes backups on this server (ADR 0033). What restores
// one is the volume's driver, as a restore is a step of a change.
type BackupTaker interface {
	// Download streams a completed backup from the agent's backup store.
	Download(context.Context, *agentv1.DownloadBackupFile, func(*agentv1.SendFileRequest) error) (*agentv1.DownloadFileResult, error)
	// Preview says what backing up a volume would do.
	Preview(ctx context.Context, call *agentv1.BackupPreviewCall) (*agentv1.BackupPreviewResult, error)
	// Take takes a backup, and says what it took once it's whole on the disk.
	Take(ctx context.Context, call *agentv1.BackupCall) (*agentv1.BackupResult, error)
	// Send sends a backup that's on the disk to its destination, opened in memory for
	// this call alone.
	Send(ctx context.Context, call *agentv1.SendBackupCall, destination map[string]string) (*agentv1.SendBackupResult, error)
	// Fetch brings a backup back from where it was sent.
	Fetch(ctx context.Context, call *agentv1.FetchBackupCall, destination map[string]string) (*agentv1.BackupResult, error)
	// Delete removes a backup from the disk, and from where it was sent.
	Delete(ctx context.Context, call *agentv1.DeleteBackupCall, destination map[string]string) (*agentv1.DeleteBackupResult, error)
	// Drill checks that a backup on the disk restores, in a container and a volume
	// it throws away (ADR 0068).
	Drill(ctx context.Context, call *agentv1.DrillBackupCall) (*agentv1.DrillBackupResult, error)
}

// DatabaseReader asks this server's databases how they are, each with its own tools
// in its own container (ADR 0038). It changes nothing.
type DatabaseReader interface {
	// Read says what each database asked about says of itself, in order.
	Read(ctx context.Context, call *agentv1.DatabaseCall) (*agentv1.DatabaseResult, error)
	// CheckSignIn says whether a user signs in with a password from another host, as
	// taking it on checks, and whether it's the server's administrator (ADR 0084).
	CheckSignIn(ctx context.Context, call *agentv1.CheckDatabaseSignInCall, password string) (*agentv1.CheckDatabaseSignInResult, error)
}

// ContainerLister tells the agent each list of the server's containers it reads,
// as the health monitor does every few seconds, so the agent notes how what it
// keeps a record of stands while the control plane is there too (ADR 0054).
type ContainerLister interface {
	OnList(fn func(ctx context.Context, at time.Time, list []docker.ContainerSummary))
}

// Desired keeps what this agent's server should run, so the server can be put
// back while the control plane is away (ADR 0054). The agent has it keep what
// each step it applies and verifies leaves a resource as, with the values the
// spec uses, which it seals on disk, and what the control plane has it remember
// or forget of what runs. Its hello says what it keeps.
type Desired interface {
	// Keep keeps what a step that passed left a resource as, whatever revision
	// it held, or a tombstone when the spec is nil. What it can't keep it
	// forgets, and says so.
	Keep(r desired.Record) error
	// Remember keeps what the control plane says a resource runs, unless it
	// keeps a later revision or a deletion at or above it, and says whether it did.
	Remember(r desired.Record) (bool, error)
	// Forget forgets a resource its server no longer runs, if it keeps it at
	// revision, and says whether it did.
	Forget(ref resource.Ref, revision int64) (bool, error)
	// Drop forgets what it keeps of a resource, as a step passed and what it
	// left can't be kept, for why, which the error it returns says.
	Drop(ref resource.Ref, why error) error
	// Holds says what it keeps.
	Holds() *agentv1.DesiredHeld
	// Refs lists the resources it keeps a record of, and Read reads one.
	Refs() []resource.Ref
	Read(ref resource.Ref) (desired.Record, bool, error)
	// Seen notes how the agent saw a resource stand, in a look at at, and Stands
	// says how it last did.
	Seen(ref resource.Ref, st desired.Standing, at time.Time) error
	Stands(ref resource.Ref) (desired.Standing, bool)
	// Wipe forgets everything, as for a server removed from the fleet.
	Wipe() error
}

// mountsSecretFiles says whether this agent can keep an app's secret files: it
// needs Docker, a data directory it can write, and the sealed desired store, so
// that Start, Restart and a rollback can rewrite a missing file. Without the
// store a deploy would work and every later start would be refused, so the
// control plane refuses the plan up front instead.
func (cfg *Config) mountsSecretFiles() bool {
	return cfg.Docker != nil && cfg.RunControl != nil && cfg.RunControl.SecretFileValues != nil &&
		cfg.RunControl.CheckSecretFiles() == nil
}

// keptSecretFileValues opens the service revision and exposes only its pinned
// file bindings to the runtime, for the duration of one start.
func keptSecretFileValues(held Desired) func(resource.Ref) (map[resource.Use]string, error) {
	return func(ref resource.Ref) (map[resource.Use]string, error) {
		rec, ok, err := held.Read(ref)
		if err != nil || !ok || rec.Spec == nil {
			return nil, err
		}
		spec := &resourcev1.Service{}
		if err := proto.Unmarshal(rec.Spec, spec); err != nil {
			return nil, err
		}
		pinned := map[resource.Use]string{}
		for _, use := range binding.Uses(spec) {
			if binding.IsFileUse(use.As) {
				pinned[use] = rec.Values[use.As]
			}
		}
		return pinned, nil
	}
}

// outlook is what this server last found out of how the internet sees it. It belongs
// to the server, not a stream: a link that flaps opens a stream every 30 s, and each
// says what's known, where only the schedule asks a third party again.
type outlook struct {
	mu   sync.Mutex
	last *agentv1.Network
	at   time.Time
}

// current is what's known, looking again if that's due, and how long until the next look.
func (o *outlook) current(ctx context.Context, cfg Config) (*agentv1.Network, time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.last == nil || time.Since(o.at) >= networkEvery {
		network := cfg.Collector.Network(ctx, !cfg.NoLookup)
		if ctx.Err() != nil {
			return network, 0
		}
		o.last, o.at = network, time.Now()
	}
	return o.last, networkEvery - time.Since(o.at)
}

// networkEvery is how often a server looks again at how the internet sees it, as a
// home router's address changes.
const networkEvery = 6 * time.Hour

// Timing.
const (
	// retryAfter bounds how long the agent waits after a failed renewal.
	retryAfter = 5 * time.Minute
	// Reconnects back off from minBackoff to maxBackoff, and reset after a
	// session that lasted stableSession.
	minBackoff    = time.Second
	maxBackoff    = 30 * time.Second
	stableSession = time.Minute
	// defaultStatsInterval applies until the control plane says otherwise.
	defaultStatsInterval = 5 * time.Second
	// minStatsInterval is the soonest the agent samples, whatever it is told.
	minStatsInterval = time.Second
	// endWait bounds how long a stream that ends on purpose waits for the
	// control plane to end it.
	endWait = 10 * time.Second
	// DefaultKindsEvery is how often the agent checks which kinds it can
	// run, such as whether Docker answers.
	DefaultKindsEvery = 30 * time.Second
	// readyWait bounds one check of every driver.
	readyWait = 5 * time.Second
)

// kinds is what an agent says it can run, in its hello or after.
type kinds struct {
	ready       []string
	unavailable map[string]string
	// notHere are the unavailable kinds whose server doesn't have what they
	// need, such as nft or fail2ban: said for the record, not as a warning.
	notHere map[string]bool
}

// readyKinds checks which kinds the agent's drivers can run now.
func readyKinds(ctx context.Context, drivers *resource.Registry) kinds {
	ctx, cancel := context.WithTimeout(ctx, readyWait)
	defer cancel()
	ready, unavailable := drivers.ReadyWhy(ctx)
	k := kinds{ready: make([]string, 0, len(ready)), notHere: map[string]bool{}}
	for _, r := range ready {
		k.ready = append(k.ready, string(r))
	}
	for kind, why := range unavailable {
		if k.unavailable == nil {
			k.unavailable = map[string]string{}
		}
		k.unavailable[string(kind)] = why.Error()
		if resource.IsNotHere(why) {
			k.notHere[string(kind)] = true
		}
	}
	return k
}

// kindsCheck checks which kinds the agent can run in the background, one
// check at a time. A check can take readyWait, as when Docker takes the
// connection but doesn't answer, and the stream's loop goes on meanwhile:
// sending stats, and hearing the stream end.
type kindsCheck struct {
	drivers *resource.Registry
	// done delivers a check's answer; take it, then call got.
	done    chan kinds
	running bool
}

func newKindsCheck(drivers *resource.Registry) *kindsCheck {
	return &kindsCheck{drivers: drivers, done: make(chan kinds, 1)}
}

// start begins a check, unless one is under way.
func (k *kindsCheck) start(ctx context.Context) {
	if k.running {
		return
	}
	k.running = true
	go func() { k.done <- readyKinds(ctx, k.drivers) }()
}

// got notes the answer was taken, so the next start checks again.
func (k *kindsCheck) got() { k.running = false }

func (k kinds) equal(o kinds) bool {
	return slices.Equal(k.ready, o.ready) && maps.Equal(k.unavailable, o.unavailable)
}

func (k kinds) proto() ([]string, []*agentv1.UnavailableKind) {
	var out []*agentv1.UnavailableKind
	for _, kind := range slices.Sorted(maps.Keys(k.unavailable)) {
		out = append(out, &agentv1.UnavailableKind{Kind: kind, Reason: k.unavailable[kind]})
	}
	return k.ready, out
}

// log says which kinds the agent can't run, and why, once per reason: as a
// warning where something is wrong, such as Docker not answering, and for the
// record alone where the server doesn't have what a kind needs, such as nft or
// fail2ban, which nobody may ever have asked of it.
func (k kinds) log(ctx context.Context, logger *slog.Logger) {
	byReason := map[string][]string{}
	for kind, why := range k.unavailable {
		byReason[why] = append(byReason[why], kind)
	}
	for _, why := range slices.Sorted(maps.Keys(byReason)) {
		names := byReason[why]
		slices.Sort(names)
		if k.notHere[names[0]] {
			logger.InfoContext(ctx, "the agent offers some kinds only once the server has what they need",
				slog.Any("kinds", names), slog.String("reason", why))
			continue
		}
		logger.WarnContext(ctx, "the agent can't run some kinds of resource; it offers them once it can",
			slog.Any("kinds", names), slog.String("reason", why))
	}
}

// Run keeps the server's certificate fresh and its stream to the control
// plane open, until ctx is done.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Mesh != nil {
		if err := cfg.Mesh.Restore(ctx); err != nil {
			cfg.Logger.WarnContext(ctx, "can't restore the private network", "error", err)
		}
	}

	if cfg.Collector == nil {
		cfg.Collector = collect.New()
	}
	// One loop samples the server, connected or not (ADR 0141 section 3).
	cfg.samples = sampling.New(cfg.Collector)
	cfg.outlook = &outlook{}
	cfg.firewall = newFirewallReader(cfg)
	cfg.disks = &diskUse{lifetime: ctx, docker: cfg.Docker, collector: cfg.Collector, now: time.Now}
	cfg.keepingControlBackup = new(sync.Mutex)
	gens, err := loadGenerations(cfg.Dir)
	if err != nil {
		return err
	}
	cfg.generations = gens
	cfg.procs = newProcesses(cfg.Collector, cfg.Docker)
	cfg.ssh = newSSHReader(cfg)
	if m, ok := cfg.Access.(*access.Manager); ok {
		if settings, ok := m.SSH.(*sshSettings); ok {
			cfg.ssh = settings.reader
			cfg.ssh.access = m
			if cfg.Dir != "" {
				cfg.ssh.rotations = filepath.Join(cfg.Dir, "ssh-rotations")
				m.SSHReservation = cfg.ssh.settingsReservation
				if cfg.Files != nil {
					cfg.Files.HoldSSHKeys = cfg.ssh.holdKeyFiles
				}
				go cfg.ssh.cleanRotations(ctx)
			}
		}
	}
	cfg.fail2ban = newFail2banReader(cfg)
	if cfg.Dir != "" && cfg.Docker != nil {
		var err error
		cfg.artifacts, err = artifact.OpenWithClock(filepath.Join(cfg.Dir, "docker-artifacts"), cfg.ArtifactClock)
		if err != nil {
			cfg.Logger.Warn("Docker artifacts are unavailable", slog.String("error", err.Error()))
		}
	}
	cfg.images = newImages(cfg.Docker, cfg.Images, nil)
	cfg.ports = &ingress.Holders{Client: cfg.Docker, OwnersFor: socketOwnersFor}
	if cfg.Drivers == nil {
		cfg.Drivers = resource.NewRegistry()
	}
	linkJoins(cfg.Drivers, cfg.Desired)
	if cfg.RunControl != nil && cfg.Desired != nil {
		cfg.RunControl.SecretFileValues = keptSecretFileValues(cfg.Desired)
		cfg.drains = newDrains(ctx, cfg)
	}
	sampled, stopSampling := context.WithCancel(ctx)
	samplingDone := make(chan struct{})
	go func() {
		defer close(samplingDone)
		cfg.samples.Run(sampled)
	}()
	defer func() {
		stopSampling()
		<-samplingDone
	}()
	if cfg.drains != nil {
		defer cfg.drains.close()
	}
	cfg.unfinished = newUnfinished()
	if err := cfg.resumeEngine(ctx); err != nil {
		return err
	}
	defer resource.OnPathBack(cfg.unfinished.wake)()
	cfg.forwards = &forwardPool{}
	cfg.presence = newPresence(time.Now())
	if cfg.Certificates != nil {
		// Away as the agent counts it before putting back what its server runs, so
		// a stream that drops and comes back isn't the control plane gone.
		after := cmp.Or(cfg.AwayAfter, DefaultAwayAfter)
		cfg.Certificates.HearControlPlane(func() bool { return !cfg.presence.away(time.Now(), after) })
	}
	id := cfg.Identity
	cfg.Logger = cfg.Logger.With(slog.String("server", id.ServerID))
	var wg sync.WaitGroup
	if cfg.Tools != nil && !cfg.Tools.Off && cfg.Dir != "" {
		t := &hostToolbox{tools: &hosttool.Runner{Root: cfg.Tools.Root}, dir: cfg.Dir}
		t.probe = t.probeControl(id)
		cfg.toolbox = t
		if err := t.recoverToolbox(ctx); err != nil {
			message := err.Error()
			t.recovery.Store(&message)
			cfg.Logger.Error("can't restore an interrupted host toolbox change", "error", err)
			wg.Go(func() { t.retryRecovery(ctx, cfg.Logger, time.Second) })
		}
	}

	cfg.Logger.Info("agent running", slog.String("name", id.ServerName), slog.String("control_plane", id.URL()),
		slog.Time("certificate_expires", id.Cert().NotAfter))

	if store, ok := cfg.Desired.(*desired.Store); ok && cfg.RunControl != nil && cfg.Docker != nil {
		if routes, ok := cfg.Domains.(previewIngress); ok {
			previews, err := openPreviews(store, cfg.RunControl, routes, cfg.unfinished, cfg.Logger)
			if err != nil {
				cfg.Logger.Error("cannot read preview sleep state", "error", err)
			} else {
				cfg.previews = previews
				previews.parent = ctx
				previews.manageLoop()
				defer previews.shutdown()
			}
		}
	}
	if cfg.Files != nil {
		cfg.Files.Embedded = cfg.Build.Edition != buildinfo.Agent
		wg.Go(func() { cfg.Files.KeepDeleted(ctx) })
	}
	if cfg.artifacts != nil {
		wg.Go(func() { cfg.artifacts.RunSeals(ctx, cfg.takeArtifactTransfer) })
		wg.Go(func() { cfg.artifacts.Sweep(ctx, cfg.checkArtifactPins) })
	}
	if cfg.Dir != "" && cfg.Docker != nil {
		wg.Go(func() {
			for {
				cfg.disks.cleanupMu.Lock()
				pruneDockerReceipts(cfg.Dir, time.Now())
				pruneDockerImageActions(cfg.Dir, time.Now())
				cfg.disks.cleanupMu.Unlock()
				if !sleep(ctx, 24*time.Hour) {
					return
				}
			}
		})
	}
	wg.Go(func() { keepRenewed(ctx, cfg) })
	wg.Go(func() { keepConnected(ctx, cfg) })
	if maintainer, ok := cfg.Mesh.(interface{ Maintain(context.Context) }); ok {
		wg.Go(func() { maintainer.Maintain(ctx) })
	}
	if cfg.DockerSettings != nil {
		opened := cfg.presence.opening()
		wg.Go(func() {
			select {
			case <-ctx.Done():
			case <-opened:
				cfg.DockerSettings.Recover(ctx, cfg.Logger)
			}
		})
	}
	if cfg.Terminals != nil {
		wg.Go(func() { cfg.Terminals.Run(ctx) })
	}
	if cfg.Desired != nil {
		rec := newReconciler(cfg, cfg.presence, cfg.unfinished)
		if l, ok := cfg.Health.(ContainerLister); ok {
			l.OnList(rec.noted)
		}
		wg.Go(func() { rec.run(ctx) })
	}
	wg.Wait()
	return nil
}

// keepRenewed renews at two thirds of the certificate's life, and on
// failure retries with jitter while the current certificate is still valid.
func keepRenewed(ctx context.Context, cfg Config) {
	id := cfg.Identity
	for {
		if !sleep(ctx, time.Until(pki.RenewAt(id.Cert()))) {
			return
		}
		err := renew(ctx, cfg)
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			cfg.Logger.Warn("can't renew the server certificate; retrying", slog.String("error", err.Error()),
				slog.String("valid_for", human.Duration(time.Until(id.Cert().NotAfter).Round(time.Minute))))
			if !sleep(ctx, jitter(retryAfter)) {
				return
			}
		}
	}
}

func renew(ctx context.Context, cfg Config) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := cfg.Identity.Renew(ctx); err != nil {
		return err
	}
	if err := cfg.Identity.Save(cfg.Dir); err != nil {
		return fmt.Errorf("renewed, but can't save the new certificate: %w", err)
	}
	cfg.Logger.Info("renewed the server certificate", slog.Time("expires", cfg.Identity.Cert().NotAfter))
	return nil
}

// keepConnected holds the stream open, reconnecting with jittered
// exponential backoff whenever it drops.
// ReasonRemoved is the reason the control plane gives an agent whose server was
// removed from the fleet, under the key its API's reasons travel under.
const (
	ReasonRemoved = "server_removed"
	reasonKey     = "Dockwell-Error"
)

// connectionReason is the reason the control plane gave for refusing a stream.
func connectionReason(err error) string {
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr.Meta().Get(reasonKey)
	}
	return ""
}

// forget has an agent whose server was removed stop putting back what it ran, and
// forget it, values and key: nothing of it is the server's to run any more (ADR
// 0054). The certificates by DNS it was given go from its ingress first, as their
// keys are revoked (ADR 0090). Joining again starts afresh.
func forget(ctx context.Context, cfg Config) {
	if cfg.drains != nil {
		_ = cfg.drains.install(drainSnapshot{})
	}
	if cfg.presence == nil {
		return
	}
	first := cfg.presence.remove()
	// A later denial can retry ingress cleanup after transient inventory errors.
	if fleet, ok := cfg.Fleet.(interface{ ForgetFleet(context.Context) error }); ok {
		if err := fleet.ForgetFleet(ctx); err != nil {
			cfg.Logger.WarnContext(ctx, "could not remove the server's fleet ingress state", "error", err)
		}
	}
	if !first {
		return
	}
	if cfg.Mesh != nil {
		if err := cfg.Mesh.Forget(ctx); err != nil {
			cfg.Logger.WarnContext(ctx, "can't remove the server's private network", "error", err)
		}
	}
	if fleet, ok := cfg.Fleet.(interface{ ForgetCloudEntries(context.Context) error }); ok {
		if err := fleet.ForgetCloudEntries(ctx); err != nil {
			cfg.Logger.WarnContext(ctx, "could not clear the removed server's cloud entry settings", "error", err)
		}
	}
	if cfg.Certificates != nil {
		if _, err := cfg.Certificates.PutCertificates(ctx, nil); err != nil {
			cfg.Logger.WarnContext(ctx, "this server was removed from the fleet, and the agent can't take the certificates by DNS it was given out of its ingress. Their keys are revoked; remove them from Caddy's config by hand",
				slog.String("error", err.Error()))
		}
	}
	if cfg.Desired == nil {
		return
	}
	if err := cfg.Desired.Wipe(); err != nil {
		cfg.Logger.ErrorContext(ctx, "this server was removed from the fleet, and the agent can't forget what it kept of what the server ran. Remove the agent's data folder by hand",
			slog.String("error", err.Error()))
		return
	}
	cfg.Logger.WarnContext(ctx, "this server was removed from the fleet, so the agent forgot what it kept of what the server ran, and puts nothing back on its own")
}

func keepConnected(ctx context.Context, cfg Config) {
	backoff := minBackoff
	for {
		start := time.Now()
		err := session(ctx, cfg)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRenewed) {
			cfg.Logger.Info("moving the stream to the renewed certificate")
			continue
		}
		if errors.Is(err, errMoved) {
			cfg.Logger.Info("the control plane moved; connecting to where it went", slog.String("control_plane", cfg.Identity.URL()))
			continue
		}
		if time.Since(start) >= stableSession {
			backoff = minBackoff
		}
		wait := jitter(backoff)
		level, hint := slog.LevelWarn, "reconnecting"
		if connect.CodeOf(err) == connect.CodePermissionDenied {
			// Removed servers stay quiet, but keep trying in case they come back.
			level, hint, backoff = slog.LevelError, "this server was removed from Dockwell; join it again with a new ticket", maxBackoff
			if connectionReason(err) == ReasonRemoved {
				forget(ctx, cfg)
			}
		}
		cfg.Logger.Log(ctx, level, "lost the control plane", slog.String("error", errText(err)), slog.String("next", hint),
			slog.String("retry_in", human.Duration(wait.Round(100*time.Millisecond))))
		if !sleep(ctx, wait) {
			return
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

// errRenewed ends a session whose certificate was renewed, so the next one
// connects with the new certificate.
var errRenewed = errors.New("the certificate was renewed")

// session runs one stream: hello, welcome, then stats until it breaks or
// the certificate is renewed.
func session(ctx context.Context, cfg Config) (err error) {
	renewed := cfg.Identity.Renewed()
	client, release, err := cfg.Identity.Client()
	if err != nil {
		return err
	}
	defer release() // after the stream closes, so its connection goes too
	parent := ctx
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var peer atomic.Pointer[netip.Addr]
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) {
		if addr, ok := info.Conn.RemoteAddr().(*net.TCPAddr); ok {
			ip := addr.AddrPort().Addr()
			peer.Store(&ip)
		}
	}})
	stream := client.Connect(ctx)
	defer func() { _ = stream.CloseRequest(); _ = stream.CloseResponse() }()

	// A delivery key for this stream alone: the values of variables and
	// secrets come sealed to it, and it is never written anywhere, so
	// nothing outlives the stream that could open them.
	key, err := delivery.NewKey()
	if err != nil {
		return err
	}
	offered := readyKinds(ctx, cfg.Drivers)
	offered.log(ctx, cfg.Logger)
	inventory := cfg.Collector.Inventory(ctx)
	if cfg.Tunnels != nil {
		inventory.Tunnels = cfg.Tunnels.Find(ctx)
	}
	_, answersChallenges := cfg.Certificates.(ingress.Challenger)
	hello := &agentv1.Hello{AnswersChallenges: answersChallenges, SftpBackups: cfg.Backups != nil, TestsSftpDestinations: cfg.Backups != nil, HostToolbox: cfg.toolbox != nil, Build: cfg.Build.Proto(), Inventory: inventory, ReadsTunnels: cfg.Tunnels != nil, DeliveryKey: key.Public(), WritesReferences: true, ServesRedirects: true, GuardsWaysIn: true, MakesFolders: true, OwnSettings: true, WritesFiles: true, MountsSecretFiles: cfg.mountsSecretFiles(), OwnsVolumes: true, Updates: cfg.Updates != nil, FollowsPace: true, ReadsOnepanel: cfg.OnePanel != nil, ManagesFiles: true, TransfersFiles: true, ArchivesFiles: true, FilesRest: true, ManagesSsh: cfg.ssh != nil, ManagesFirewall: true, GuardsDockerUdp: true, PagesListings: true, FirstPasswords: true, Forwards: cfg.Docker != nil, Drills: cfg.Backups != nil, ClickhouseBackups: cfg.Backups != nil, ActsOnUnits: cfg.System != nil, RegistryLogins: true, BuildLogins: true, BuildGitAuth: true, BuildGitBundle: true, Links: cfg.Docker != nil, ReadsPanels: cfg.Panels != nil, StopsPanels: cfg.Docker != nil, RemakesSwarmApps: cfg.Docker != nil, RunsHostAccess: cfg.Docker != nil, ReadsTakenReferences: true, ChecksPanelDomains: cfg.Panels != nil, KeepsRoutesPrivate: true, SignsIn: true, RestoresRouteSignIn: true, OneDatabaseBackups: cfg.Backups != nil, VolumeMoves: cfg.Backups != nil, LoadsCertificates: cfg.Certificates != nil, UpgradesItself: cfg.UpgradesItself, ProbesConnections: cfg.Probes != nil, MakesAppOwners: cfg.Docker != nil, ReadsAppPorts: cfg.Docker != nil, ReadsSockets: true, ReadsLogWindows: true, WebsiteHandy: true, BalancesFleet: cfg.Fleet != nil, LooksFleet: true}
	sayFleetAddress(hello, cfg.Fleet)
	if cfg.Backups != nil {
		hello.BackupSealVersion = backupseal.ArchiveVersion
		hello.RetiredDatabaseExport = true
	}
	if cfg.toolbox != nil {
		hello.HostToolboxRecoveryError = cfg.toolbox.recoveryError()
	}
	if cfg.Updates != nil {
		// A server whose host reboots says which boot it's on, so a reboot passes once
		// it connects from another (ADR 0064).
		hello.BootId = cfg.Updates.BootID()
	}
	hello.Kinds, hello.Unavailable = offered.proto()
	if cfg.Terminals != nil {
		hello.SharesTerminals = true
		hello.Terminals, hello.OpenTerminals, hello.ContainerTerminals, hello.ReadsTerminalCwd = true, cfg.Terminals.Known(), true, true
		hello.DatabaseConsole = cfg.Docker != nil
	}
	_, hasImports := cfg.Backups.(databaseImporter)
	hello.DatabaseImports = hasImports
	hello.PostgresReplicas = cfg.PostgresReplicas != nil
	hello.DatabaseReplicaEngines = hello.PostgresReplicas
	if cfg.DatabaseFailoverLeases != nil {
		supported, problem := cfg.DatabaseFailoverLeases.Capability(ctx)
		hello.DatabaseFailoverLease = supported
		hello.DatabaseFailoverLeaseProblem = problem
		hello.DatabaseFailoverStates = cfg.DatabaseFailoverLeases.HelloStates()
		hello.DatabaseFailoverSync = supported
		hello.DatabaseFailoverEngines = supported
	}
	hello.FleetVolumeMoves = cfg.FleetVolumes != nil
	hello.SshKeyRotation = cfg.ssh != nil && cfg.ssh.rotations != ""
	hello.DockerUpgrades = cfg.engineWorker != nil
	hello.ChecksInstallLiveRestore = true
	if cfg.ControlStore != "" {
		if err := cfg.checkControlStore(ctx); err != nil {
			hello.ControlStoreProblem = err.Error()
		} else {
			hello.ControlStoreIndependent = true
		}
	}
	if cfg.drains != nil {
		hello.Drains = &agentv1.DrainCapabilities{Kinds: []string{"loki", "otlp", "otlp-grpc", "datadog", "syslog", "https_json"}, Sources: slices.Clone(drain.AllSources), Budget: drain.Budget}
	}
	hello.KeepsControlBackups = cfg.Dir != ""
	hello.DownloadsBackups = cfg.Backups != nil && cfg.Files != nil
	hello.SeenGeneration = cfg.generations.Seen()
	hello.FollowsControlMoves = cfg.Dir != ""
	if cfg.Desired != nil {
		hello.Desired = cfg.Desired.Holds()
	}
	hello.ExternalContainerControls = cfg.Docker != nil && cfg.disks != nil
	hello.MovesFleetRangeNetworks = movesFleetRangeNetworks(&cfg)
	hello.ManagedContainerPause = cfg.Docker != nil
	hello.TakesOverUfw = true
	hello.DockerCapabilities = &agentv1.DockerCapabilities{Inventory: true, DaemonSettings: cfg.DockerSettings != nil || cfg.Docker != nil, ContainerLogging: cfg.Docker != nil, ComposeMembers: cfg.Docker != nil, WorkloadControls: cfg.Docker != nil, ImageInventory: cfg.Docker != nil, Cleanup: cfg.Docker != nil, ArtifactCleanup: cfg.Docker != nil, NetworkVolumeInventory: cfg.Docker != nil, ImageOperations: cfg.Docker != nil && cfg.images != nil, ArtifactTransfers: cfg.artifacts != nil, ExactTerminal: cfg.Terminals != nil && cfg.Docker != nil, VolumeCleanup: cfg.Docker != nil, ExtendedCleanup: cfg.Docker != nil}
	hello.SupportsMesh = cfg.Mesh != nil
	// The agent keeps the port paths of links across servers (ADR 0134).
	hello.PortPaths = cfg.Mesh != nil && cfg.Docker != nil
	hello.SameEnvironmentPortChecks = hello.PortPaths
	_, hello.FleetCacheCheck = cfg.Mesh.(fleetCacheChecker)
	hello.FleetCacheCheck = hello.FleetCacheCheck && hello.PortPaths
	hello.CacheSessionRevocation = cfg.Docker != nil
	hello.FleetImages = cfg.Docker != nil && cfg.artifacts != nil && cfg.Builds != nil
	hello.PreviewStorage = cfg.Docker != nil
	hello.PreviewSanitizedSeed = cfg.Docker != nil
	var previewChanged <-chan struct{}
	if cfg.previews != nil {
		previewChanged = cfg.previews.changed
		hello.PreviewSleep = cfg.previews.snapshot.Load()
	}
	if cfg.Hello != nil {
		cfg.Hello(hello)
	}
	if err := stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Hello{Hello: hello}}); err != nil {
		if errors.Is(err, io.EOF) {
			// The control plane ended the stream; Receive says why.
			_, err = stream.Receive()
		}
		return err
	}
	first, err := stream.Receive()
	if err != nil {
		return err
	}
	welcome := first.GetWelcome()
	if welcome == nil {
		return errors.New("the control plane didn't answer the hello with a welcome")
	}
	// A control plane below the generation this agent follows was replaced by a
	// move or a restore: the agent takes nothing from it (ADR 0126).
	if err := cfg.generations.Accept(welcome.GetGeneration()); err != nil {
		return err
	}
	interval := defaultStatsInterval
	if d := welcome.GetStatsInterval().AsDuration(); d >= minStatsInterval {
		interval = d
	}
	cfg.Logger.Info("connected to the control plane", slog.String("as", welcome.GetServerName()),
		slog.String("stats_every", human.Duration(interval)))
	// The control plane leads while the stream is up, and the agent puts back
	// nothing on its own (ADR 0054).
	if cfg.presence != nil {
		cfg.presence.set(true, time.Now())
		defer func() { cfg.presence.set(false, time.Now()) }()
	}

	// The stream carries stats up and calls down, with their results back
	// up. Sends take turns, and the request side closes between two.
	out := newSender(stream)
	send := databaseFailoverSender(out.send, welcome.GetDatabaseFailoverEngines())
	if cfg.DatabaseFailoverLeases != nil {
		detachLeases := cfg.DatabaseFailoverLeases.AttachStream(send)
		defer detachLeases()
	}
	// The calls outlive the stream's context, which stops the receiver, so
	// the stream ends in order: refuse new calls, stop receiving, then
	// cancel what still runs and wait for it.
	if addr := peer.Load(); addr != nil {
		parent = networkkind.WithControlPeer(parent, *addr)
	}
	calls := newCalls(parent, cfg, send, key)
	recvErr := make(chan error, 1)
	received := make(chan struct{})
	// The pace the control plane asks for, latest first: it changes as people start
	// and stop watching (ADR 0040).
	paced := make(chan time.Duration, 1)
	var meshQueue chan *agentv1.MeshDesired
	if cfg.Mesh != nil {
		meshQueue = make(chan *agentv1.MeshDesired, 1)
		meshCtx, stopMesh := context.WithCancel(ctx)
		meshDone := make(chan struct{})
		defer func() {
			stopMesh()
			<-meshDone
		}()
		go func() {
			defer close(meshDone)
			if err := runMeshStream(meshCtx, cfg, meshQueue, send); err != nil && meshCtx.Err() == nil {
				select {
				case recvErr <- err:
				case <-meshCtx.Done():
				}
			}
		}()
	}
	go func() {
		defer close(received)
		for {
			msg, err := stream.Receive()
			if err != nil {
				recvErr <- err
				return
			}
			switch {
			case msg.GetDrainGrant() != nil && cfg.drains != nil:
				if err := cfg.drains.grant(key, msg.GetDrainGrant()); err != nil {
					cfg.Logger.WarnContext(ctx, "cannot keep log export grant", "error", err)
				}
			case msg.GetCall() != nil:
				calls.start(msg.GetCall())
			case msg.GetCancel() != nil:
				calls.cancel(msg.GetCancel().GetId())
			case msg.GetDrained() != nil:
				calls.acknowledged()
			case msg.GetMeshDesired() != nil && meshQueue != nil:
				select {
				case <-meshQueue:
				default:
				}
				if cfg.drains != nil {
					cfg.drains.updateMesh(msg.GetMeshDesired())
				}
				meshQueue <- msg.GetMeshDesired()
			case msg.GetControlMoved() != nil:
				if err := followMove(cfg, msg.GetControlMoved()); err != nil {
					cfg.Logger.Error("the control plane moved, and the agent can't follow it", slog.String("error", err.Error()))
					continue
				}
				recvErr <- errMoved
				return
			case msg.GetPublicAddress() != nil && cfg.Public != nil:
				cfg.Public.SetPublicAddress(msg.GetPublicAddress())
			case msg.GetPace() != nil:
				d := msg.GetPace().GetStatsInterval().AsDuration()
				if d < minStatsInterval {
					continue
				}
				// Only the latest counts.
				select {
				case <-paced:
				default:
				}
				paced <- d
			case msg.GetHeard() != nil && cfg.Journal != nil:
				if err := cfg.Journal.Heard(msg.GetHeard().GetLast()); err != nil {
					cfg.Logger.Warn("can't drop what the control plane has of what the agent did on its own; it's sent again next time",
						slog.String("error", err.Error()))
				}
			case msg.GetDatabaseLeaseReply() != nil && cfg.DatabaseFailoverLeases != nil:
				cfg.DatabaseFailoverLeases.HandleControlReply(ctx, msg.GetDatabaseLeaseReply())
			}
		}
	}()
	defer func() {
		calls.close()
		// Half-close first, so what was sent goes out. Moving to a renewed
		// certificate, the stream ends on purpose: the control plane ends
		// it once it has read everything, the last results included, which
		// closing the response at once could drop. Closing the response
		// then ends a Receive under way, and the stream's context, which
		// drops what hasn't gone out, is cancelled last. A call may still
		// be sending its result, so the half-close waits for that send.
		out.closeRequest(endWait)
		if errors.Is(err, errRenewed) {
			wait := time.NewTimer(endWait)
			select {
			case <-received:
			case <-wait.C:
			}
			wait.Stop()
		}
		_ = stream.CloseResponse()
		<-received
		calls.stop()
	}()

	// What the agent did on its own while the control plane was away goes first,
	// for Activity, and what it writes down while this stream is up, as work that
	// began while it was away ends, goes as it's written; the control plane says
	// which it has, and keeps each once (ADR 0054).
	var journalAdded <-chan struct{}
	sendJournal := func() error { return nil }
	if cfg.Journal != nil {
		journalAdded = cfg.Journal.Added()
		sendJournal = func() error {
			entries, dropped, droppedTo := cfg.Journal.Pending()
			if len(entries) == 0 && dropped == 0 {
				return nil
			}
			return send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Reconciled{Reconciled: reconciledProto(entries, dropped, droppedTo)}})
		}
		// What was written down before this stream goes now, once.
		select {
		case <-journalAdded:
		default:
		}
		if err := sendJournal(); err != nil {
			return err
		}
	}

	// When the control plane ends the stream, Send only says EOF; the
	// reason comes from Receive.
	var reported time.Time
	samples := cfg.samples
	if samples == nil {
		samples = sampling.New(cfg.Collector)
		go samples.Run(ctx)
	}
	// The stream's heartbeat is the loop's sample, sent while the stream is up.
	sampled, stopReading := samples.Read()
	defer stopReading()
	samples.Pace(interval)
	defer samples.Pace(0)
	sendStats := func(s sampling.Sample) error {
		stats := s.Stats
		calls.rememberInventorySamples(stats)
		err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Stats{Stats: stats}})
		if err == nil && cfg.drains != nil && time.Since(reported) >= 30*time.Second {
			err = cfg.drains.report(send)
			reported = time.Now()
		}
		if !errors.Is(err, io.EOF) {
			return err
		}
		select {
		case err := <-recvErr:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	every := cfg.KindsEvery
	if every <= 0 {
		every = DefaultKindsEvery
	}
	recheck := time.NewTicker(every)
	defer recheck.Stop()
	checks := newKindsCheck(cfg.Drivers)
	samples.Now()
	select {
	case s := <-sampled:
		if err := sendStats(s); err != nil {
			return err
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	// Apart from the rest, as a server that isn't on a cloud has nothing to answer
	// and takes its whole timeout to say so, and nothing waits for this.
	go func() {
		for {
			network, next := cfg.outlook.current(ctx, cfg)
			if ctx.Err() != nil || send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Network{Network: network}}) != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(next):
			}
		}
	}()
	var domainsChanged <-chan struct{}
	sendDomains := func() error { return nil }
	if cfg.Domains != nil {
		domainsChanged = cfg.Domains.DomainsChanged()
		sendDomains = func() error {
			return send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Domains{Domains: &agentv1.Domains{Domains: cfg.Domains.Domains(), Ingress: cfg.Domains.Ingress()}}})
		}
		if err := sendDomains(); err != nil {
			return err
		}
	}
	var healthChanged <-chan struct{}
	var healthReportDue <-chan time.Time
	var healthReportTimer *time.Timer
	var lastHealthReport time.Time
	sendHealth := func() error { return nil }
	if cfg.Health != nil {
		healthChanged = cfg.Health.Changed()
		healthReportTimer = time.NewTimer(time.Hour)
		healthReportTimer.Stop()
		defer healthReportTimer.Stop()
		sendHealth = func() error {
			lastHealthReport = time.Now()
			instances := cfg.Health.Report()
			scanned := cfg.Health.ScannedAt()
			blind := cfg.Health.DockerUnreadableSince()
			h := &agentv1.Health{ReportedAt: timestamppb.Now()}
			if !blind.IsZero() {
				h.DockerUnreadableSince = timestamppb.New(blind)
			}
			switch {
			case !scanned.IsZero():
				h.Instances, h.ScannedAt = instances, timestamppb.New(scanned)
			case blind.IsZero():
				return nil // what it hasn't read isn't that nothing runs
			}
			// Before Docker has answered once, all there is to say is that it hasn't,
			// so its server reads as such from the start, never as healthy.
			return send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Health{Health: h}})
		}
		if err := sendHealth(); err != nil {
			return err
		}
	}
	var savesEnded <-chan *agentv1.SaveEnded
	var archiveEnded <-chan struct{}
	if cfg.Files != nil {
		savesEnded = cfg.Files.SavesEnded()
		archiveEnded = cfg.Files.ArchiveJobsEnded()
	}
	var runsReady <-chan struct{}
	if cfg.Tasks != nil {
		runsReady = cfg.Tasks.RunsReady()
	}
	var terminalsEnded <-chan struct{}
	if cfg.Terminals != nil {
		terminalsEnded = cfg.Terminals.Ended()
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-terminalsEnded:
			// What can't go now goes on the next stream, which says it's still to come.
			ended := cfg.Terminals.TakeEnded()
			for i, e := range ended {
				if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_TerminalEnded{TerminalEnded: e}}); err != nil {
					cfg.Terminals.Untold(ended[i:])
					return err
				}
			}
		case ended := <-savesEnded:
			if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_SaveEnded{SaveEnded: ended}}); err != nil {
				return err
			}
		case <-archiveEnded:
			ended := cfg.Files.TakeArchiveEnded()
			for i, e := range ended {
				if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_ArchiveJobEnded{ArchiveJobEnded: e}}); err != nil {
					cfg.Files.UntoldArchiveEnded(ended[i:])
					return err
				}
			}
		case <-runsReady:
			if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_TaskRunsReady{TaskRunsReady: &agentv1.TaskRunsReady{}}}); err != nil {
				return err
			}
		case <-previewChanged:
			if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_PreviewSleep{PreviewSleep: cfg.previews.snapshot.Load()}}); err != nil {
				return err
			}
		case <-domainsChanged:
			if err := sendDomains(); err != nil {
				return err
			}
		case <-healthChanged:
			// A scan can update many containers in quick succession. Each report
			// contains the whole snapshot, so let those updates share one report.
			if healthReportDue != nil {
				continue
			}
			if wait := 100*time.Millisecond - time.Since(lastHealthReport); wait > 0 {
				healthReportTimer.Reset(wait)
				healthReportDue = healthReportTimer.C
				continue
			}
			if err := sendHealth(); err != nil {
				return err
			}
		case <-healthReportDue:
			healthReportDue = nil
			if err := sendHealth(); err != nil {
				return err
			}
		case <-journalAdded:
			if err := sendJournal(); err != nil {
				return err
			}
		case <-recheck.C:
			checks.start(ctx)
		case now := <-checks.done:
			checks.got()
			if now.equal(offered) {
				continue
			}
			if len(now.unavailable) == 0 {
				cfg.Logger.InfoContext(ctx, "the agent can run every kind of resource it has a driver for", slog.Any("kinds", now.ready))
			} else {
				now.log(ctx, cfg.Logger)
			}
			msg := &agentv1.Kinds{}
			msg.Kinds, msg.Unavailable = now.proto()
			if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Kinds{Kinds: msg}}); err != nil {
				return err
			}
			offered = now
		case <-renewed:
			// Finish the calls under way first, so moving the stream
			// doesn't cut a step off halfway.
			if err := calls.drain(ctx, recvErr, sampled, sendStats); err != nil {
				return err
			}
			return errRenewed
		case <-cfg.unfinished.back:
			if err := send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Unstuck{Unstuck: &agentv1.Unstuck{}}}); err != nil {
				return err
			}
		case err := <-recvErr:
			return err
		case s := <-sampled:
			if err := sendStats(s); err != nil {
				return err
			}
		case d := <-paced:
			if d == interval {
				continue
			}
			cfg.Logger.DebugContext(ctx, "the control plane changed how often to send stats", slog.String("stats_every", human.Duration(d)))
			interval = d
			// Someone who just started watching gets a new sample now, not
			// at the old pace: the loop samples at once when it's sooner.
			samples.Pace(d)
		}
	}
}

// requestSide is the agent's side of its stream to the control plane.
type requestSide interface {
	Send(*agentv1.ConnectRequest) error
	CloseRequest() error
}

// sender sends on a stream one message at a time, and half-closes it only
// between two messages. A send writes a message in parts, and connect-go
// doesn't allow closing the request side during one: it would cut the
// message off, and the control plane would read a broken stream rather
// than the last results.
type sender struct {
	stream requestSide
	turn   chan struct{} // held by the send or the close under way
}

func databaseFailoverSender(send func(*agentv1.ConnectRequest) error, supportsEngines bool) func(*agentv1.ConnectRequest) error {
	if supportsEngines {
		return send
	}
	return func(req *agentv1.ConnectRequest) error {
		if renew := req.GetDatabaseLeaseRenew(); renew != nil {
			renew.PrimaryGtids = nil
			renew.EngineSampleAgeMs = 0
			renew.CachePendingBytes = nil
			renew.CacheAckAgeSeconds = nil
			renew.CacheBacklogBytes = 0
			renew.CacheReplId = ""
			renew.CachePrimaryOffset = nil
			renew.PrimaryStopPending = false
		}
		if witness := req.GetDatabaseWitnessReport(); witness != nil {
			witness.ReceivedGtids = nil
			witness.CacheReplId = ""
			witness.StatusAgeMs = nil
			witness.PrimaryStopPending = false
		}
		if replica := req.GetResult().GetPostgresReplica(); replica != nil {
			replica.RelayDrainPending = false
			replica.RelayDrainFailure = ""
			replica.ReceivedGtids = nil
			replica.CacheReplId = ""
		}
		return send(req)
	}
}

func newSender(stream requestSide) *sender {
	return &sender{stream: stream, turn: make(chan struct{}, 1)}
}

func (s *sender) send(m *agentv1.ConnectRequest) error {
	s.turn <- struct{}{}
	defer func() { <-s.turn }()
	return s.stream.Send(m)
}

// closeRequest half-closes the stream once the send under way, if any, is
// done. A send still under way after wait, as on a stream the control
// plane no longer reads, is left to fail as the stream ends: waiting on
// for it would keep the stream, and the agent, from ever moving on.
func (s *sender) closeRequest(wait time.Duration) {
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case s.turn <- struct{}{}:
	case <-t.C:
		return
	}
	defer func() { <-s.turn }()
	_ = s.stream.CloseRequest()
}

// sleep waits for d or ctx, and reports whether to carry on.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// jitter spreads waits between 50% and 100% of d, so servers that lost the
// control plane together don't all return at once.
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d/2)+1)) //nolint:gosec // timing jitter, not security
}

func errText(err error) string {
	if err == nil {
		return "the stream ended"
	}
	var cerr *connect.Error
	if errors.As(err, &cerr) {
		return cerr.Message()
	}
	return err.Error()
}
