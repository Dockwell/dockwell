// SPDX-License-Identifier: AGPL-3.0-only

package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/access"
	"github.com/dockwell/dockwell/internal/agent/collect"
	"github.com/dockwell/dockwell/internal/agent/desired"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/agent/files"
	"github.com/dockwell/dockwell/internal/agent/hosttool"
	"github.com/dockwell/dockwell/internal/agent/jails"
	"github.com/dockwell/dockwell/internal/agent/logs"
	"github.com/dockwell/dockwell/internal/agent/mesh"
	"github.com/dockwell/dockwell/internal/agent/nftables"
	"github.com/dockwell/dockwell/internal/agent/onepanel"
	"github.com/dockwell/dockwell/internal/agent/pageout"
	"github.com/dockwell/dockwell/internal/agent/panels"
	"github.com/dockwell/dockwell/internal/agent/signin"
	"github.com/dockwell/dockwell/internal/agent/system"
	"github.com/dockwell/dockwell/internal/agent/terminal"
	"github.com/dockwell/dockwell/internal/agent/tunnels"
	"github.com/dockwell/dockwell/internal/agent/updates"
	"github.com/dockwell/dockwell/internal/backup"
	imagebuild "github.com/dockwell/dockwell/internal/build"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/health"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/ingress/fleetaddr"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/probe"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/dockerdaemon"
	"github.com/dockwell/dockwell/internal/resource/fail2ban"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/sshconfig"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/task"
)

// runRole runs the role dockwell run takes, until ctx is done.
type runRole func(ctx context.Context, logger *slog.Logger, dir datadir.Dir, build buildinfo.Info) error

// newRunCmd returns dockwell run. Which roles it can take depends on the
// build: runCommand, in run_control.go for the full build and in
// edition_agent.go for the agent build, says how it takes one, and adds
// the flags it needs.
func newRunCmd(stdio IO, g *globalFlags) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "run",
		Short: "Run Dockwell on this server",
		Args:  noArgs,
	}
	cmd.Flags().BoolVar(&g.noStun, "no-stun", stunOff(stdio),
		"never ask a public STUN server how this server reaches the internet ("+envNoStun+")")
	start := runCommand(cmd, stdio, g)
	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		logger, err := g.logger(stdio.Err)
		if err != nil {
			return err
		}
		dir, err := g.dir(stdio)
		if err != nil {
			return err
		}
		build := buildinfo.Read()
		logger.Info("starting dockwell", "version", build.Version, "build", string(build.Edition),
			"commit", build.ShortCommit(), "data_dir", dir.Root)
		// DOCKWELL_TEST turns off what a server needs, and a service has it only by
		// someone's mistake, outside a test's own install.
		if testUnderService(stdio.Getenv) {
			logger.Warn("DOCKWELL_TEST is set for this service, which turns off checks a server needs, such as where a build keeps its secrets. Unless this is a test, remove it from the service's systemd drop-in or /etc/conf.d/dockwell")
		}
		err = start(cmd.Context(), logger, dir, build)
		// Asked to stop while still starting: every write so far was a
		// transaction, so stopping now is clean, not a failure.
		if errors.Is(err, context.Canceled) && cmd.Context().Err() != nil {
			logger.Info("stopped while starting")
			return nil //nolint:nilerr // a requested stop isn't a failure
		}
		return err
	}
	return cmd
}

// runAgent runs this server's agent with its identity and its drivers: on
// its own, on a server that joined a control plane, or beside the control
// plane, on the control server. Both builds run it the same way.
//
// panel is the panel on this server, when the control plane beside this agent
// has a domain; nil on a server that joined. ownPorts are the ports the control
// plane beside it listens on, which no route may send to; a server that joined
// has none, as its agent opens no ports. proxied says the ports in front of
// the control plane, for the panel and its agents: ways in, but not the
// control plane's own (#850's review, H1, and its re-check, N1). Nil on a
// server that joined.
func runAgent(ctx context.Context, stdio IO, g *globalFlags, logger *slog.Logger, dir datadir.Dir, id *enroll.Identity, build buildinfo.Info, panel *ingress.Panel, ownPorts []int, proxied func() []uint16, storeLocation ...string) error {
	// Opened first, as the ingress keeps its certificates by DNS in it too.
	kept, journal := keptDesired(logger, dir, id)
	certs, _ := kept.(ingress.CertKeeper)
	acmeAccounts, _ := kept.(ingress.ACMEAccountKeeper)
	cfg := agentDrivers(ctx, stdio, logger, dir, panel, ownPorts, proxied, id.ControlURL, certs, acmeAccounts, kept)
	cfg.Logger, cfg.Dir, cfg.Identity, cfg.Build, cfg.Files = logger, dir.Agent(), id, build, serverFiles(stdio, logger, dir)
	if len(storeLocation) > 0 {
		cfg.ControlStore = storeLocation[0]
	}
	cfg.OnePanel = serverOnePanel(stdio)
	if cfg.Docker != nil {
		cfg.Panels = serverPanels(stdio, cfg.Docker)
	}
	cfg.Images = imageReads(stdio)
	cfg.Terminals = terminal.New(terminal.Options{
		Logger: logger, Docker: cfg.Docker, AsGoodAsRoot: agent.ContainerAsGoodAsRoot(cfg.Drivers, cfg.Docker, (&container.Paths{Client: cfg.Docker, DataDir: dir.Root}).Follow, agent.ProcMounts),
	})
	cfg.Desired, cfg.Journal = kept, journal
	lookups(&cfg, stdio, g)
	if err := testAway(&cfg, stdio); err != nil {
		return err
	}
	err := agent.Run(ctx, cfg)
	if cfg.Tasks != nil && ctx.Err() != nil {
		// Stopping stops the tasks' runs too; what each came to is kept before the
		// agent goes, and one that outlasts this is ended when it starts again.
		cfg.Tasks.Drain(task.DrainWait)
	}
	return err
}

// agentGC is the collector's target for an agent on its own, as GOGC says it: a
// quarter of Go's own. An idle agent keeps about 4 MB live, nearly all of it what
// the protocol's messages register once, and Go lets the heap grow to twice what's
// live before it collects, so at Go's own target half of an idle agent's heap was
// garbage waiting. At 50 it idled about 2 MB lower (ADR 0060), and at 25 about
// 0.9 MB lower again, on every server, for a collection every 5 s or so at idle,
// which takes a few hundredths of a percent of a CPU. The logs-load test checks the agent's CPU
// under a flood at the idle target (docs/adr/0109-the-agents-memory-headroom.md).
const agentGC = 25

// runAgentAlone runs the agent of a server that joined a control plane, which is
// all its process runs, with the collector's target an agent on its own gets. A
// GOGC in the environment stays as the operator set it. The control server's own
// agent shares its process with the control plane, whose heap is another matter,
// and runs with runAgent as it is.
func runAgentAlone(ctx context.Context, stdio IO, g *globalFlags, logger *slog.Logger, dir datadir.Dir, id *enroll.Identity, build buildinfo.Info) error {
	defer collectAsAnAgent(stdio)()
	defer runOnAgentCPUs(stdio)()
	if isSet(stdio.Getenv(envTest)) && stdio.Getenv("DOCKWELL_TEST_TRANSFER_MEMORY") == "1" {
		defer testTransferMemory(ctx, logger)()
	}
	pageout.Enable()
	// Reclaim pages touched during process initialization before starting the
	// agent's services and their first reads. The later pass reclaims startup code.
	pageout.Executable()
	startup := time.AfterFunc(10*time.Second, pageout.Executable)
	defer startup.Stop()
	return runAgent(ctx, stdio, g, logger, dir, id, build, nil, nil, nil)
}

// testTransferMemory takes a Go memory snapshot between load phases on request.
// Reading MemStats briefly stops the world, so the harness only asks after a
// phase has finished. It doesn't force a collection or scavenge the heap.
func testTransferMemory(ctx context.Context, logger *slog.Logger) func() {
	ctx, cancel := context.WithCancel(ctx)
	pageoutFailures, stopPageout := pageout.ObserveForTest(func(attempt pageout.Attempt) {
		logger.Info("transfer load pageout", "result", attempt.Result, "bytes", uint64(attempt.Bytes),
			"rss_file_before_kib", attempt.RssFileBeforeKiB, "rss_file_after_kib", attempt.RssFileAfterKiB)
	})
	requests := make(chan os.Signal, 1)
	signal.Notify(requests, syscall.SIGUSR1)
	go func() {
		defer signal.Stop(requests)
		for {
			select {
			case <-ctx.Done():
				return
			case <-requests:
				var m goruntime.MemStats
				goruntime.ReadMemStats(&m)
				logger.Info("transfer load memory", "heap_alloc", m.HeapAlloc, "heap_inuse", m.HeapInuse,
					"heap_idle_unreleased", m.HeapIdle-m.HeapReleased, "heap_released", m.HeapReleased,
					"goroutines", goruntime.NumGoroutine(), "gc_cycles", m.NumGC, "pageout_failures", pageoutFailures())
			}
		}
	}()
	return func() {
		stopPageout()
		cancel()
	}
}

// collectAsAnAgent sets the collector's target to agentGC, unless the environment
// sets GOGC, and returns what puts it back.
func collectAsAnAgent(stdio IO) (restore func()) {
	if stdio.Getenv("GOGC") != "" {
		return func() {}
	}
	was := debug.SetGCPercent(agentGC)
	return func() { debug.SetGCPercent(was) }
}

// hostTools runs the server's own tools, such as ufw and nft. A test runs none
// of the machine's, only stand-ins from the folder DOCKWELL_TEST_TOOLS names,
// laid out as the paths they stand in for, such as <folder>/usr/sbin/nft.
func hostTools(stdio IO) *hosttool.Runner {
	if !isSet(stdio.Getenv(envTest)) {
		return &hosttool.Runner{}
	}
	if dir := stdio.Getenv(envTestTools); dir != "" {
		return &hosttool.Runner{Root: dir}
	}
	return &hosttool.Runner{Off: true}
}

// testAway shortens how long the agent waits without a stream before it acts on
// its own, and how often it looks then, for a test that sets DOCKWELL_TEST_AWAY.
// Without DOCKWELL_TEST it's ignored, so no server waits less than ADR 0054 says.
func testAway(cfg *agent.Config, stdio IO) error {
	v := stdio.Getenv(envTestAway)
	if v == "" || !isSet(stdio.Getenv(envTest)) {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return usageError{fmt.Errorf("%s=%q isn't a duration, such as 2s. Set it to one, or unset it", envTestAway, v)}
	}
	cfg.AwayAfter, cfg.ReconcileEvery = d, d
	return nil
}

// keptDesired is the agent's cache of what this server should run, sealed in its
// data folder, and the journal of what it puts back on its own while the control
// plane is away (ADR 0054), or neither if they can't be opened, which the log
// says: the server then runs as it does, and isn't put back while the control
// plane is away.
func keptDesired(logger *slog.Logger, dir datadir.Dir, id *enroll.Identity) (agent.Desired, *desired.Journal) {
	if id == nil {
		return nil, nil
	}
	store, err := desired.Open(dir.Agent(), id.ServerID, logger)
	if err == nil {
		var journal *desired.Journal
		if journal, err = desired.OpenJournal(dir.Agent()); err == nil {
			return store, journal
		}
	}
	logger.Warn("can't keep what this server should run, so it can't be put back while the control plane is away. Check that the agent's data folder is writable",
		slog.String("folder", dir.Agent()), slog.String("error", err.Error()))
	return nil, nil
}

// lookups says how this server's agent finds out how the internet sees it: what the
// flag or the variable says of STUN, where metadata is, and that a route out through a
// TUN is no way of saying where the server is, as a Tailscale exit node's isn't.
func lookups(cfg *agent.Config, stdio IO, g *globalFlags) {
	cfg.NoLookup = g.noStun
	if isSet(stdio.Getenv(envTest)) {
		cfg.NoLookup, cfg.Collector.Metadata = true, collect.ClosedMetadata
		cfg.Probe = agent.LoopbackProbe
		cfg.FleetLook = agent.LoopbackFleetLook
	}
	cfg.Collector.Outbound = func(ctx context.Context) string {
		return ingress.OwnAddress(collect.OutboundAddress(ctx))
	}
}

// stunOff reports DOCKWELL_NO_STUN set to turn the lookup off.
func stunOff(stdio IO) bool {
	return isSet(stdio.Getenv(envNoStun))
}

// isSet reports a variable set to turn something on.
func isSet(v string) bool {
	return v != "" && v != "0" && v != "false"
}

// serverFiles reads this server's disk for a person. What it refuses takes this
// data directory, and wherever Docker says it keeps its own.
func serverFiles(stdio IO, logger *slog.Logger, dir datadir.Dir) *files.Server {
	socket, err := docker.SocketFrom(stdio.Getenv)
	client := docker.Unusable(err)
	if err == nil {
		client = docker.New(socket)
	}
	disk := files.New(dir.Root, logger, func(ctx context.Context) (string, error) {
		info, err := client.Info(ctx)
		if err != nil {
			return "", err
		}
		return info.DockerRootDir, nil
	})
	disk.DownloadHosts = strings.Split(stdio.Getenv("DOCKWELL_FILES_DOWNLOAD_HOSTS"), ",")
	return disk
}

// dockerRoom reads how much is free, and how large it is in all, on the disk
// where Docker keeps images, as its own /info names it, for the room a pull needs
// (ADR 0080). A Docker on another machine, or in a container whose disk this one
// can't see, reads as an error, and the pull goes ahead unchecked.
func dockerRoom(client *docker.Client) func(ctx context.Context) (free, size uint64, err error) {
	return func(ctx context.Context) (uint64, uint64, error) {
		info, err := client.Info(ctx)
		if err != nil {
			return 0, 0, err
		}
		if info.DockerRootDir == "" {
			return 0, 0, errors.New("docker didn't say where it keeps images")
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(info.DockerRootDir, &st); err != nil {
			return 0, 0, err
		}
		bsize := uint64(st.Bsize) //nolint:gosec // block sizes are positive
		return st.Bavail * bsize, st.Blocks * bsize, nil
	}
}

// serverUpdates reads which package updates wait on this server (ADR 0043). A
// test reads nothing of the machine it runs on: with DOCKWELL_TEST set, only the
// stand-ins under DOCKWELL_TEST_PACKAGES, and none without it.
func serverUpdates(stdio IO, logger *slog.Logger, stateDir string) *updates.Reader {
	o := updates.Options{Root: "/", Logger: logger, StateDir: stateDir}
	if isSet(stdio.Getenv(envTest)) {
		o.Root = stdio.Getenv(envTestPackages)
		if o.Root == "" {
			o.Unavailable = "This is a test, so Dockwell reads no package updates here. Set " + envTestPackages + " to a folder of stand-ins"
		}
	}
	if socket, err := docker.SocketFrom(stdio.Getenv); err == nil {
		client := docker.New(socket)
		o.LiveRestore = func(ctx context.Context) bool {
			info, err := client.Info(ctx)
			return err == nil && info.LiveRestoreEnabled
		}
	}
	return updates.New(o)
}

// serverOnePanel reads what 1Panel keeps on this server (ADR 0056). A test reads
// nothing of the machine it runs on: with DOCKWELL_TEST set, only what's under
// DOCKWELL_TEST_ONEPANEL, and nothing without it.
func serverOnePanel(stdio IO) func(context.Context) (*agentv1.ReadOnePanelResult, error) {
	root := "/"
	if isSet(stdio.Getenv(envTest)) {
		root = stdio.Getenv(envTestOnePanel)
	}
	return func(ctx context.Context) (*agentv1.ReadOnePanelResult, error) {
		if root == "" {
			return &agentv1.ReadOnePanelResult{NotHere: "this is a test, so Dockwell reads no 1Panel here. Set " + envTestOnePanel + " to a folder laid out as a server's root"}, nil
		}
		return onepanel.Read(ctx, root)
	}
}

// serverPanels reads what Coolify or Dokploy runs on this server (ADR 0089), from
// Docker and the panel's folders, so an agent with no Docker reads none. A test
// reads the folders under DOCKWELL_TEST_PANELS, laid out as a server's root, and
// none without it.
func serverPanels(stdio IO, client *docker.Client) func(context.Context, dockwellv1.PanelKind, bool) (*agentv1.ReadPanelResult, error) {
	return panelReader(stdio, client).Read
}

// panelReader is the reader of what Coolify or Dokploy runs on this server, which
// a handover's stop of the proxy checks its domains with again too.
func panelReader(stdio IO, client *docker.Client) panels.Reader {
	root := "/"
	if isSet(stdio.Getenv(envTest)) {
		root = stdio.Getenv(envTestPanels)
	}
	return panels.Reader{Docker: client, Root: root}
}

// imageReads says where the agent reads images from (ADR 0062). A test asks
// nothing beyond this machine: with DOCKWELL_TEST set, only the registry
// DOCKWELL_TEST_REGISTRY names, and none without it. Named "public", it's each
// image's own, as without DOCKWELL_TEST, for a test that pulls from them anyway.
func imageReads(stdio IO) agent.ImageReads {
	if !isSet(stdio.Getenv(envTest)) {
		return agent.ImageReads{}
	}
	switch test := stdio.Getenv(envTestRegistry); test {
	case testRegistryPublic:
		return agent.ImageReads{}
	case "":
	default:
		return agent.ImageReads{Test: test}
	}
	return agent.ImageReads{Off: "this is a test, so Dockwell reads no image from a registry here. Set " + envTestRegistry + " to a registry of stand-ins"}
}

// ingressEvery is how often the agent puts the server's ingress as its routes
// need it, which starts a stopped proxy within this long.
const ingressEvery = time.Minute

// testListenOverride reads test-only ingress listen overrides from
// DOCKWELL_TEST_HTTP_LISTEN and DOCKWELL_TEST_HTTPS_LISTEN, honored only when
// DOCKWELL_TEST is set. Outside a test it always returns nil values so the
// ingress binds the default wildcards (:80 and :443).
func testListenOverride(stdio IO, logger *slog.Logger) (httpListen, httpsListen []string, filter func(ingress.Port, netip.Addr) bool) {
	if !isSet(stdio.Getenv(envTest)) {
		return nil, nil, nil
	}
	httpAddrs := parseTestListenHosts(stdio.Getenv(envTestHTTPListen), envTestHTTPListen, logger)
	httpsAddrs := parseTestListenHosts(stdio.Getenv(envTestHTTPSListen), envTestHTTPSListen, logger)
	if len(httpAddrs) == 0 && len(httpsAddrs) == 0 {
		return nil, nil, nil
	}
	httpListen = caddyListenAddrs(httpAddrs, 80)
	httpsListen = caddyListenAddrs(httpsAddrs, 443)
	if logger != nil {
		logger.Info("using test-only ingress listen override",
			slog.Any("http", httpListen), slog.Any("https", httpsListen))
	}
	filter = func(port ingress.Port, sock netip.Addr) bool {
		var targets []netip.Addr
		switch port.Number {
		case 80:
			targets = httpAddrs
		case 443:
			targets = httpsAddrs
		}
		if len(targets) == 0 {
			return true
		}
		return addrConflictsTargets(sock, targets)
	}
	return httpListen, httpsListen, filter
}

func parseTestListenHosts(raw, envName string, logger *slog.Logger) []netip.Addr {
	var out []netip.Addr
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		ip, err := netip.ParseAddr(part)
		if err != nil {
			if logger != nil {
				logger.Warn("ignoring invalid IP in test listen override", slog.String("env", envName), slog.String("value", part))
			}
			continue
		}
		ip = ip.Unmap()
		if !slices.Contains(out, ip) {
			out = append(out, ip)
		}
	}
	return out
}

func caddyListenAddrs(addrs []netip.Addr, port int) []string {
	if len(addrs) == 0 {
		return nil
	}
	portStr := strconv.Itoa(port)
	out := make([]string, 0, len(addrs))
	for _, ip := range addrs {
		if ip.Is6() && ip.IsUnspecified() {
			// Bind IPv6-only so tcp6/[::]:port (and udp6 for HTTP/3) coexists
			// with IPv4 loopback aliases such as 127.0.0.2:443.
			out = append(out, "tcp6/"+net.JoinHostPort(ip.String(), portStr))
			continue
		}
		out = append(out, net.JoinHostPort(ip.String(), portStr))
	}
	return out
}

func addrConflictsTargets(sock netip.Addr, targets []netip.Addr) bool {
	if !sock.IsValid() {
		return true
	}
	sock = sock.Unmap()
	for _, target := range targets {
		switch {
		case sock.IsUnspecified():
			if sock.Is6() || target.Is4() {
				return true
			}
		case target.IsUnspecified():
			if target.Is6() && sock.Is6() {
				return true
			}
			if target.Is4() && sock.Is4() {
				return true
			}
		case sock == target:
			return true
		}
	}
	return false
}

// agentDrivers are the drivers this server's agent runs: containers,
// services, volumes, networks and routes on the Docker Engine, at the socket
// DOCKER_HOST names, as the docker CLI finds it. The agent offers them
// while Docker answers, and keeps pruning the volumes deleted 7 days ago,
// its ingress as its routes need it, and watching how its services are, until
// ctx is done. The collector reads the same Docker's version, and the log reader
// the same Docker's logs, with what the server kept of the containers a change
// removed.
//
// certs keeps the certificates by DNS the ingress serves on the server's disk, sealed
// (ADR 0088); nil keeps them in memory alone.
func agentDrivers(ctx context.Context, stdio IO, logger *slog.Logger, dir datadir.Dir, panel *ingress.Panel, ownPorts []int, proxied func() []uint16, controlURL string, certs ingress.CertKeeper, acmeAccounts ingress.ACMEAccountKeeper, keptState agent.Desired) agent.Config {
	collector := collect.New()
	socket, err := docker.SocketFrom(stdio.Getenv)
	client := docker.Unusable(err)
	if err == nil {
		client = docker.New(socket)
	}
	client.Adopted = &docker.Adopted{Path: filepath.Join(dir.Agent(), "adopted-containers.json")}
	collector.DockerSocket = socket
	kept := &volume.Kept{Path: filepath.Join(dir.Agent(), "deleted-volumes.json")}
	// What no container may mount, as this server has it: its data
	// directory, Docker's, and where symlinks lead.
	secretFiles := container.NewSecretFiles(dir.Agent(), client)
	paths := &container.Paths{Client: client, DataDir: dir.Root, Files: filepath.Join(dir.Agent(), "files"), SecretFiles: secretFiles.Dir}
	proxy := &caddy.Container{Client: client, Dir: dir.Ingress(), Mirror: stdio.Getenv(envIngressImage), StableCgroup: !isSet(stdio.Getenv(envTest))}
	signIns := &signin.Keep{Dir: filepath.Join(dir.Agent(), "signin-keys")}
	restoreSignIn(ctx, logger, signIns, keptState)
	go serveSignIn(ctx, logger, dir, signIns)
	// Keep Caddy's existing serving files until mesh restoration has checked the
	// saved policy and the fleet loop has had a chance to probe its paths.
	var meshOf atomic.Pointer[mesh.Manager]
	httpListen, httpsListen, listenFilter := testListenOverride(stdio, logger)
	routes := &ingress.Manager{
		DNS:            &ingress.DNS{Lookup: resolverFor(stdio.Getenv)},
		ListenFilter:   listenFilter,
		PathsReady:     func() bool { return meshOf.Load().IngressReady() },
		PathsInspected: func() bool { return meshOf.Load().IngressInspected() },
		ProxyRestarted: func(ctx context.Context) error {
			if mesh := meshOf.Load(); mesh != nil {
				return mesh.Reload(ctx)
			}
			return nil
		},
		Client: client, Dir: dir.Ingress(), Panel: panel, OwnPorts: ownPorts, Logger: logger, KeeperImage: proxy.Reference(), Certs: certs, SignIns: signIns,
		Proxy: &caddy.Caddy{
			Dir: dir.Ingress(), Runtime: proxy,
			HTTPListen: httpListen, HTTPSListen: httpsListen,
			ACMEDirectory: stdio.Getenv(envACMEDirectory), ACMERoots: stdio.Getenv(envACMERoots),
			ACMEAccounts: acmeAccounts,
		},
	}
	if !isSet(stdio.Getenv(envTest)) {
		routes.FleetKernel = &fleetaddr.Kernel{
			Client: client, Dir: dir.Ingress(), Tools: &hosttool.Runner{}, ProxyGroup: proxy.FleetCgroup,
			MeshAdmissions: func(ctx context.Context) ([]*agentv1.MeshIngress, error) {
				private := meshOf.Load()
				if private == nil {
					return nil, errors.New("the agent is still restoring the mesh ingress policy")
				}
				return private.FleetAdmissions(ctx)
			},
		}
	}
	archive := &logs.Archive{Dir: filepath.Join(dir.Agent(), "kept-logs"), Client: client, Logger: logger}
	keptImages := &container.KeptImages{Path: filepath.Join(dir.Agent(), "kept-images.json"), Client: client}
	go keptImages.KeepPruned(ctx, logger)
	mounted := &container.Files{Dir: paths.Files, Client: client}
	go mounted.KeepPruned(ctx, logger)
	go secretFiles.KeepPruned(ctx, logger)
	runtime := &container.Docker{
		Client: client, Deleted: kept, Logger: logger, Paths: paths, Folders: container.HostFolders{}, Files: mounted, SecretFiles: secretFiles, Ingress: routes, Logs: archive, Devices: container.HostDevices,
		BeforeReplace: database.Reader{Client: client}.BeforeReplace, Room: dockerRoom(client), Kept: keptImages,
		PullLogins:  &container.PullLogins{Path: filepath.Join(dir.Agent(), "pull-logins.json")},
		RunStateDir: filepath.Join(dir.Agent(), "container-run-state"),
	}
	containers := container.Driver{Runtime: runtime}
	volumes := &volume.Docker{Client: client, Kept: kept, Paths: paths}
	go volumes.KeepPruned(ctx, logger)
	backups := &backup.Runner{Client: client, Root: filepath.Join(dir.Agent(), "backups"), Paths: paths, Logger: logger, RunControl: runtime}
	go backups.Keep(ctx)
	go archive.KeepPruned(ctx)
	go routes.KeepReconciled(ctx, ingressEvery)
	go routes.Watch(ctx)
	go routes.RunFleet(ctx)
	monitor := &health.Monitor{Client: client, Logger: logger, ManagedPause: runtime.HasSavedPause}
	// Each sample carries what running containers use, read from their cgroups (#797):
	// Dockwell's health monitor lists managed services, and DiscoverDockerCgroups adds
	// unmanaged containers directly from cgroup v2 with no extra Docker call.
	// A test reads none of the machine's: only the stand-ins under DOCKWELL_TEST_CGROUP.
	collector.Containers = func() []string {
		managed := monitor.Running()
		discovered := collector.DiscoverDockerCgroups()
		if len(discovered) == 0 {
			return managed
		}
		if len(managed) == 0 {
			return discovered
		}
		seen := make(map[string]struct{}, len(managed)+len(discovered))
		out := make([]string, 0, len(managed)+len(discovered))
		for _, id := range managed {
			seen[id] = struct{}{}
			out = append(out, id)
		}
		for _, id := range discovered {
			if _, ok := seen[id]; !ok {
				out = append(out, id)
			}
		}
		return out
	}
	// One in neither of Docker's usual places is found from its own process (#852).
	collector.ContainerPID = func(ctx context.Context, id string) (int, error) {
		c, err := client.InspectContainer(ctx, id)
		if err != nil {
			return 0, err
		}
		if !c.State.Running {
			return 0, nil
		}
		return c.State.Pid, nil
	}
	if isSet(stdio.Getenv(envTest)) {
		// A test's stand-ins have no process on the machine to read.
		collector.ContainerPID = nil
		if dir := stdio.Getenv(envTestCgroup); dir != "" {
			collector.Cgroups = os.DirFS(dir)
		} else {
			collector.Containers = nil
		}
	}
	builder := &imagebuild.Builder{Client: client, Logger: logger, StateDir: dir.Root}
	if isSet(stdio.Getenv(envTest)) {
		proc, parent := stdio.Getenv(envTestBuildProc), stdio.Getenv(envTestBuildCgroup)
		if proc != "" || parent != "" {
			if proc == "" {
				proc = "/proc"
			}
			builder.Memory = func() (int64, int64, error) {
				return imagebuild.ReadMemory(os.DirFS(proc), os.DirFS("/sys/fs/cgroup"), parent)
			}
		}
	}
	if dir := testBuildSecrets(stdio.Getenv); dir != "" {
		// A test's machine may have nowhere in memory a test may write, as /run is
		// root's: its builds keep their secrets and registry logins in the folder it
		// names, as no server's do.
		builder.SecretsDir, builder.InMemory = dir, func(string) bool { return true }
	}
	builder.PlainRegistry = testPlainRegistry(stdio.Getenv)
	go builder.Clean(ctx)
	tasks := &task.Driver{Dir: dir.Agent(), Client: client, Logger: logger}
	go tasks.Keep(ctx)
	users := &database.UserDriver{Client: client, Dir: filepath.Join(dir.Agent(), "databases")}
	logicals := &database.LogicalDriver{Client: client, Dir: filepath.Join(dir.Agent(), "databases")}
	go users.Clean(ctx)
	go database.KeepDeletedBackupsPruned(ctx, filepath.Join(dir.Agent(), "databases"))
	probes := &probe.Runner{Client: client, Logger: logger}
	go func() {
		if err := probes.Clean(ctx); err != nil {
			logger.Warn("can't remove what a connection's check left when the agent stopped; it's tried again at the next start", "error", err.Error())
		}
	}()
	go users.KeepRedisUsers(ctx)
	var reserved string
	if panel != nil {
		reserved = panel.Domain
	}
	tools := hostTools(stdio)
	exposed := agent.ExposedPorts(client)
	if err != nil {
		exposed = agent.ExposedPorts(nil)
	}
	firewalls := firewallAccess(ctx, logger, dir, tools, dockerOrNot(client, socket, err), exposed, ownPorts, proxied, panel == nil && len(ownPorts) > 0)
	// Who is signed in over SSH from outside now, as the firewall's pins read it:
	// a jail's plan says which of them it could ban.
	sessions := sshSessions(&access.PinReader{Proc: os.DirFS("/proc"), Tools: tools})
	jailed := &jails.Manager{
		Dir: filepath.Join(dir.Agent(), "fail2ban"), Root: tools.Root, Tools: tools,
		Control: jails.ControlAddresses(controlURL, nil), Sessions: sessions, Logger: logger,
	}
	packages := serverUpdates(stdio, logger, dir.Agent())
	if err := packages.RecoverSchedule(ctx); err != nil {
		logger.Warn("could not restore the automatic update schedule", slog.Any("error", err))
	}
	// A server's host installs its updates in a unit of systemd's own (ADR 0064).
	installs := &updates.Installer{Reader: packages, Units: updates.Systemd{Reader: packages}, Dir: filepath.Join(dir.Agent(), "install")}
	// It upgrades the agent by the install script a change carries, kept in a folder
	// of its own that only root reads (ADR 0094).
	upgrades := &updates.Upgrader{Reader: packages, Dir: filepath.Join(dir.Agent(), "upgrade"), Version: buildinfo.Read().Version}
	if isSet(stdio.Getenv(envTest)) {
		upgrades.Unavailable = "This is a test, so Dockwell upgrades no agent here."
	}
	// The same reader lists the server's system services and acts on them (ADR 0082).
	units := serverSystem(stdio)
	// A firewall unit that loads its own rules can take Dockwell's table with them,
	// which goes back at once.
	var privateMesh *mesh.Manager
	var failoverLeases *database.FailoverLeaseManager
	if !isSet(stdio.Getenv(envTest)) || stdio.Getenv("DOCKWELL_TEST_MESH") == "1" {
		privateMesh = &mesh.Manager{Dir: filepath.Join(dir.Agent(), "mesh"), Tools: tools, Docker: client, Fake: isSet(stdio.Getenv(envTest)), IngressCgroup: proxy.Cgroup, IngressLoaded: routes.KickFleet, Log: logger}
		meshOf.Store(privateMesh)
	}
	units.AfterFirewall = func(ctx context.Context) error {
		if privateMesh == nil {
			return errors.Join(firewalls.Reload(ctx), routes.RefreshFleetFence(ctx))
		}
		var leaseErr error
		if failoverLeases != nil {
			leaseErr = failoverLeases.ReapplyKernelGuards(ctx)
		}
		return errors.Join(privateMesh.Reload(ctx), firewalls.Reload(ctx), routes.RefreshFleetFence(ctx), leaseErr)
	}
	networks := &network.Driver{Client: client}
	if privateMesh != nil {
		networks.Mesh = privateMesh
		runtime.MeshBridge = privateMesh.DefaultBridge
		runtime.MeshDNS = privateMesh.ConfigureDNS
		// A service that reads a database on another server starts once its paths
		// are held at both ends (ADR 0134).
		runtime.MeshPortPaths = privateMesh.WaitPortPaths
		// And once it passes its own check, it reaches each database (step 5).
		runtime.MeshPortCheck = privateMesh.CheckPortPaths
		monitor.Mesh = privateMesh.Block
	}
	daemon := &dockerdaemon.Driver{Client: client, Dir: filepath.Join(dir.Agent(), "docker-settings")}
	cfg := agent.Config{
		DockerSettings: daemon,
		Drivers: resource.NewRegistry(daemon, &updates.ScheduleDriver{Reader: packages}, &containers, &service.Driver{Containers: containers, Builds: builder, Passwords: &database.FirstPasswords{Client: client}, Movers: backups, Restores: backups},
			&volume.Driver{Runtime: volumes, Restores: backups, BacksUp: backups, Moves: backups}, networks, &route.Driver{Ingress: routes, Reserved: reserved},
			users, logicals, tasks,
			&firewall.Driver{Backend: firewalls}, &firewall.PolicyDriver{Backend: firewalls}, &sshconfig.Driver{Backend: firewalls},
			&fail2ban.Driver{Backend: jailed}, &host.Driver{Backend: updates.Host{Installer: installs}, Units: units, Panels: panels.Stopper{Docker: client, WithRunIntent: runtime.WithRunIntent, BeforeProxy: proxy.Pull, Check: panelReader(stdio, client).Check}, Upgrader: upgrades}),
		Updates:        packages,
		UpgradesItself: true,
		Collector:      collector, Domains: routes, Public: routes, Certificates: routes, Fleet: routes, AccessLogs: routes, Logs: &logs.Reader{Client: client, Archive: archive, Logger: logger, Journal: units}, Docker: client, Probes: probes, Tunnels: tunnelFinder(stdio, logger), Health: monitor,
		RunControl: runtime,
		Backups:    backup.Calls{Runner: backups}, Databases: database.Reader{Client: client}, Builds: builder, Tasks: tasks, Tools: tools, Access: firewalls,
		Jails: jailed.Stored, Fail2banProtected: jailed.Control, SSHSessions: sessions, DockerIngressImage: proxy.Reference(), DockerVolumeKept: kept.Has,
		System: units,
	}
	if privateMesh != nil {
		cfg.Mesh = privateMesh
		cfg.FleetVolumes = &mesh.FleetVolumes{Mesh: privateMesh, Backup: backups, Dir: filepath.Join(dir.Agent(), "fleet-volumes")}
		cfg.FleetVolumes.Sweep()
		replicas := &database.ReplicaRuntime{Client: client, Users: users, Logicals: logicals, Bridge: privateMesh.DefaultBridge, Address: privateMesh.ContainerAddress, FenceDir: filepath.Join(dir.Agent(), "postgres-fences")}
		leases, leaseErr := database.NewFailoverLeaseManager(filepath.Join(dir.Agent(), "db-leases"), replicas)
		if leaseErr != nil {
			logger.Warn("automatic database failover leases are unavailable", slog.String("error", leaseErr.Error()))
		} else {
			leases.Kernel = &mesh.KernelLeaseGuard{Tools: tools, Fake: isSet(stdio.Getenv(envTest))}
			leases.LocalMeshAddr = privateMesh.LocalAddress
			leases.IsDesiredStoppedContainer = runtime.HasSavedStopOrPause
			leases.Logger = logger
			replicas.Leases = leases
			runtime.FailoverRestartPolicy = leases.ArmedRestartPolicy
			failoverLeases = leases
			cfg.DatabaseFailoverLeases = leases
			go leases.Run(ctx)
		}
		replicas.InstallFence()
		cfg.PostgresReplicas = replicas
	}
	go monitor.Run(ctx)
	return cfg
}

// sshSessions says the addresses signed in to the server over SSH from outside
// it now, or none where the server's processes can't be read.
func sshSessions(r *access.PinReader) func(context.Context) []string {
	return func(ctx context.Context) []string {
		pins, err := r.Read(ctx)
		if err != nil {
			return nil
		}
		out := make([]string, 0, len(pins.SSHFrom))
		for _, p := range pins.SSHFrom {
			out = append(out, p.Addr().String())
		}
		return out
	}
}

// serverSystem reads this server's system services (ADR 0067) on a runner of its
// own, so a list never waits on a firewall change that holds the shared one. A test
// reads only stand-ins under DOCKWELL_TEST_TOOLS, laid out as the server's files.
func serverSystem(stdio IO) *system.Reader {
	tools := hostTools(stdio)
	r := &system.Reader{Tools: tools, Root: tools.Root}
	if tools.Off {
		r.Unavailable = "This is a test, so Dockwell reads no system services here. Set " + envTestTools + " to a folder of stand-ins"
	}
	return r
}

// firewallAccess keeps who reaches the server (ADR 0052). Once the server can
// hold Dockwell's table, as it can at start on most, it puts back at once a
// change that waited for its confirmation when the agent stopped, and loads
// what was confirmed, before the agent connects anywhere. Until it can, the
// agent offers no firewall kinds.
// dockerOrNot reads Docker's networks for the firewall, or nothing where the
// agent can't reach any Docker, as a server without Docker has none.
func dockerOrNot(client *docker.Client, socket string, unusable error) func(context.Context) (access.DockerNetworks, error) {
	if unusable != nil {
		return nil
	}
	return access.DockerReader(client, socket)
}

func firewallAccess(ctx context.Context, logger *slog.Logger, dir datadir.Dir, tools *hosttool.Runner, networks func(context.Context) (access.DockerNetworks, error),
	exposed func(context.Context) ([]access.Exposed, error), ownPorts []int, proxied func() []uint16, panelOverSSH bool,
) *access.Manager {
	own := make([]uint16, 0, len(ownPorts))
	for _, p := range ownPorts {
		if p > 0 && p < 65536 {
			own = append(own, uint16(p))
		}
	}
	pins := &access.PinReader{Proc: os.DirFS("/proc"), Tools: tools, Own: own}
	m := &access.Manager{
		Dir: filepath.Join(dir.Agent(), "access"), Table: &nftables.Firewall{Run: tools}, Logger: logger,
		Pins: pins.Read, Docker: networks, Exposed: exposed,
		PanelOverSSH: panelOverSSH,
		Proxied:      proxied,
		DeadMan:      access.NewDeadMan(tools, filepath.Join(dir.Agent(), "access")),
		Tunnels:      access.WireGuardTunnels(os.DirFS("/sys/class/net"), tools),
	}
	agent.SetUpSSH(m, tools)
	agent.SetUpUFW(m, tools)
	if err := m.Ready(ctx); err != nil {
		logger.InfoContext(ctx, "the agent offers no firewall kinds until this server can hold Dockwell's firewall", slog.String("reason", err.Error()))
	}
	go m.KeepCurrent(ctx)
	return m
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, fs.ErrNotExist)
}

// testBuildSecrets is the folder a test's builds keep their secrets and registry
// logins in, as if it were in memory: DOCKWELL_TEST_BUILD_SECRETS, and only with
// DOCKWELL_TEST, so neither alone takes a server's builds out of memory.
func testBuildSecrets(getenv func(string) string) string {
	if dir := getenv(envTestBuildSecrets); dir != "" && isSet(getenv(envTest)) {
		return dir
	}
	return ""
}

// testUnderService says DOCKWELL_TEST is set for a service systemd or OpenRC runs,
// which each tell a service it is one.
func testUnderService(getenv func(string) string) bool {
	return isSet(getenv(envTest)) && (getenv("INVOCATION_ID") != "" || getenv("RC_SVCNAME") != "")
}

// testPlainRegistry is the host of the registry a test names in
// DOCKWELL_TEST_REGISTRY, where that's reached over plain HTTP, and only under
// DOCKWELL_TEST: a test's builds reach it over plain HTTP too, as it has no
// certificate BuildKit trusts.
func testPlainRegistry(getenv func(string) string) string {
	if !isSet(getenv(envTest)) {
		return ""
	}
	u, err := url.Parse(getenv(envTestRegistry))
	if err != nil || u.Scheme != "http" || u.Host == "" || strings.Trim(u.Path, "/") != "" {
		return ""
	}
	return u.Host
}

// signInReadWait bounds reading what the proxy asks of who signed in.
const signInReadWait = 10 * time.Second

// Restore the agent's verified sign-in policies before it listens. An unavailable
// policy leaves that route closed and doesn't stop unrelated routes from serving.
func restoreSignIn(ctx context.Context, logger *slog.Logger, keep *signin.Keep, saved agent.Desired) {
	if saved == nil {
		return
	}
	for _, ref := range saved.Refs() {
		if ctx.Err() != nil {
			return
		}
		if ref.Kind != "route" {
			continue
		}
		record, ok, err := saved.Read(ref)
		if err == nil && !ok {
			continue
		}
		spec := &resourcev1.Route{}
		if err == nil {
			err = proto.Unmarshal(record.Spec, spec)
		}
		if policy := spec.GetAccess().GetSignIn(); err == nil && policy != nil {
			err = keep.Restore(ingress.RouteID(ref), spec.GetDomain(), spec.GetPath(), policy)
		}
		if err != nil {
			logger.WarnContext(ctx, "can't restore a route's sign-in policy from disk. Visitor sign-in stays closed until the control plane can restore it",
				slog.String("route", ref.String()), slog.String("error", err.Error()))
		}
	}
}

// serveSignIn answers sign-in and rate-limit checks on a socket that only root
// and the proxy's user reach. Caddy can wait briefly for the socket (ADR 0135).
func serveSignIn(ctx context.Context, logger *slog.Logger, dir datadir.Dir, keep *signin.Keep) {
	path := caddy.SignInSocket(dir.Ingress())
	ln := listenWhenItCan(path, ingressListenRetry, listenWords{
		cant: func(path string, err error, every time.Duration) {
			logger.Warn("can't listen for the ingress's sign-in and rate-limit checks, so those routes answer 502 if Caddy's wait runs out. "+
				"This is tried again. If it goes on, something keeps taking the socket: look at what's running in the ingress's container",
				slog.String("socket", path), slog.String("error", err.Error()), slog.Duration("every", every))
		},
		again: func(path string) {
			logger.Info("listening for the ingress's sign-in and rate-limit checks", slog.String("socket", path))
		},
	}, func() (net.Listener, error) {
		if err := caddy.EnsureDirs(dir.Ingress()); err != nil {
			return nil, err
		}
		if err := caddy.ClearSocket(path); err != nil {
			return nil, err
		}
		var lc net.ListenConfig
		l, err := lc.Listen(ctx, "unix", path)
		if err != nil {
			return nil, fmt.Errorf("can't listen on %s for what the ingress asks of who signed in: %w", path, err)
		}
		if err := caddy.OwnSocket(path); err != nil {
			_ = l.Close()
			return nil, err
		}
		return l, nil
	})
	// A provider is read from this server, as the control plane read it when it was
	// saved: on a private network an admin named, never this server's own addresses,
	// a link-local one or a metadata service.
	answer := &signin.Server{Routes: keep.Route, Setups: keep.Setup, SetupsOn: keep.SetupsOn, UseSetup: keep.UseSetupKey, RateLimits: keep.RateLimiter(), Client: netguard.Client(netguard.Options{Private: true, MaxBody: signin.MaxAnswer})}
	go func() {
		<-ctx.Done()
		_ = ln.Close()
	}()
	if err := signin.Serve(ln, answer, signInReadWait, logger); !errors.Is(err, net.ErrClosed) {
		logger.Warn("stopped answering the ingress's sign-in and rate-limit checks. Restart the agent", slog.String("error", err.Error()))
	}
}

// envTestProc names, in a test, a folder that stands in for /proc where the agent
// finds cloudflared's runs, as a test's machine runs none (ADR 0104). A run's
// connector ID is in its folder's file "ready", as its /ready would answer it.
const envTestProc = "DOCKWELL_TEST_PROC"

// tunnelFinder finds the Cloudflare tunnels cloudflared runs on this server: in
// /proc, or in a test, in the stand-in DOCKWELL_TEST_PROC names, and nowhere else.
func tunnelFinder(stdio IO, logger *slog.Logger) *tunnels.Finder {
	dir := stdio.Getenv(envTestProc)
	if dir == "" || !isSet(stdio.Getenv(envTest)) {
		return &tunnels.Finder{Proc: os.DirFS("/proc"), ReadIn: tunnels.ReadInRoot, ReadyIn: tunnels.ReadyInNetwork}
	}
	logger.Info("this is a test, so the agent finds cloudflared's runs in the stand-in "+envTestProc+" names, not in /proc", "stand_in", dir)
	return &tunnels.Finder{Proc: os.DirFS(dir), ReadyIn: func(_ context.Context, pid int, _ string) (tunnels.Ready, error) {
		b, err := os.ReadFile(filepath.Join(dir, strconv.Itoa(pid), "ready")) //nolint:gosec // a test's own stand-in folder
		if err != nil {
			return tunnels.Ready{}, err
		}
		return tunnels.Ready{Connections: 4, ConnectorID: strings.TrimSpace(string(b))}, nil
	}}
}
