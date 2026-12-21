// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/collect"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	agentupdates "github.com/dockwell/dockwell/internal/agent/updates"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/catalog"
	"github.com/dockwell/dockwell/internal/compose"
	"github.com/dockwell/dockwell/internal/control"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/certificates"
	"github.com/dockwell/dockwell/internal/control/dnsproviders"
	"github.com/dockwell/dockwell/internal/control/fleet"
	controlhealth "github.com/dockwell/dockwell/internal/control/health"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/control/reconciled"
	"github.com/dockwell/dockwell/internal/control/settings"
	"github.com/dockwell/dockwell/internal/control/updates"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/gitref"
	"github.com/dockwell/dockwell/internal/https"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/resource/appowner"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/catalogsource"
	"github.com/dockwell/dockwell/internal/resource/certificate"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/container"
	"github.com/dockwell/dockwell/internal/resource/dnsprovider"
	"github.com/dockwell/dockwell/internal/resource/dockerdaemon"
	logdrain "github.com/dockwell/dockwell/internal/resource/drain"
	"github.com/dockwell/dockwell/internal/resource/fail2ban"
	"github.com/dockwell/dockwell/internal/resource/firewall"
	"github.com/dockwell/dockwell/internal/resource/fleetmesh"
	"github.com/dockwell/dockwell/internal/resource/gitdeploykey"
	"github.com/dockwell/dockwell/internal/resource/githubapp"
	"github.com/dockwell/dockwell/internal/resource/gitlabconnection"
	serverhost "github.com/dockwell/dockwell/internal/resource/host"
	"github.com/dockwell/dockwell/internal/resource/link"
	"github.com/dockwell/dockwell/internal/resource/network"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/registrylogin"
	"github.com/dockwell/dockwell/internal/resource/route"
	"github.com/dockwell/dockwell/internal/resource/route/routehash"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/signinprovider"
	"github.com/dockwell/dockwell/internal/resource/sshconfig"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/secrets"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
	"github.com/dockwell/dockwell/internal/task"
	"github.com/dockwell/dockwell/scripts"
)

type runFlags struct {
	// database is where the control plane keeps its state: a SQLite file or
	// a postgres:// URL.
	database string
	listen   string
	// listenFromEnv is true when DOCKWELL_LISTEN set listen, not the flag.
	listenFromEnv bool
	agentListen   string
	advertise     string
	domain        string
	httpsListen   string
	httpListen    string
	acmeDirector  string
	// behindProxy says a tunnel or a proxy that ends TLS serves domain, sending
	// its requests to listen (ADR 0063's amendment).
	behindProxy bool
}

// A stream's session is what the engine sends a server's desired state through.
var _ revision.Rememberer = (*agentapi.Session)(nil)

// runCommand makes dockwell run take the role the data directory gives
// this server: the control plane with its own agent, or only the agent, of
// the control plane it joined. It adds the control plane's flags to cmd.
func runCommand(cmd *cobra.Command, stdio IO, g *globalFlags) runRole {
	var f runFlags
	cmd.Long = "Runs the roles this server has until it is stopped with SIGINT or SIGTERM.\n\n" +
		"The first server runs the control plane, serving the API and panel on " + control.DefaultListen +
		" and listening for other servers' agents on " + control.DefaultAgentListen + ", and an agent of its own. " +
		"A server added with dockwell join runs only the agent.\n\n" +
		"The panel stays on loopback, reached through an SSH tunnel, until you give it a domain with --domain. " +
		"It is then also served over HTTPS on " + defaultHTTPSListen + ", with a certificate from Let's Encrypt, " +
		"and " + defaultHTTPListen + " redirects to it.\n\n" +
		"Until the install has an owner, dockwell run prints a one-time link that claims it when its output is a terminal. " +
		"Anywhere else, as for a service, whose output a log keeps, it prints the command that prints one, such as sudo dockwell claim."
	fl := cmd.Flags()
	fl.StringVar(&f.listen, "listen", envOr(stdio, envListen, control.DefaultListen),
		"loopback address for the API and panel, as host:port; to reach the panel from elsewhere, add --domain (env "+envListen+")")
	fl.StringVar(&f.agentListen, "agent-listen", envOr(stdio, envAgentListen, control.DefaultAgentListen),
		"address for other servers' agents, as host:port (env "+envAgentListen+")")
	fl.StringVar(&f.advertise, "advertise-url", envOr(stdio, envAdvertise, ""),
		"the agent listener's URL as other servers reach it, put in join tickets; defaults to this server's address (env "+envAdvertise+")")
	fl.StringVar(&f.domain, "domain", envOr(stdio, envDomain, ""),
		"serve the panel over HTTPS on this hostname, such as panel.example.com, with a certificate from Let's Encrypt; point its DNS A record here first (env "+envDomain+")")
	fl.StringVar(&f.httpsListen, "https-listen", envOr(stdio, envHTTPSListen, defaultHTTPSListen),
		"address for the panel over HTTPS when it has a --domain (env "+envHTTPSListen+")")
	fl.StringVar(&f.httpListen, "http-listen", envOr(stdio, envHTTPListen, defaultHTTPListen),
		"address that answers certificate challenges and redirects to HTTPS when the panel has a --domain (env "+envHTTPListen+")")
	fl.StringVar(&f.acmeDirector, "acme-directory-url", envOr(stdio, envACMEDirectory, ""),
		"the ACME CA's directory, such as Let's Encrypt's staging one; defaults to Let's Encrypt (env "+envACMEDirectory+")")
	fl.BoolVar(&f.behindProxy, "behind-proxy", isSet(stdio.Getenv(envBehindProxy)),
		"a tunnel or a proxy that ends TLS on this server, such as Cloudflare Tunnel, serves --domain and sends it to --listen: "+
			"Dockwell then gets no certificate and holds no port 80 or 443 for the panel (env "+envBehindProxy+")")

	return func(ctx context.Context, logger *slog.Logger, dir datadir.Dir, build buildinfo.Info) error {
		location, err := g.databaseOf(stdio, dir)
		if err != nil {
			return err
		}
		if err := testMoves(stdio); err != nil {
			return err
		}
		if err := datadir.Ensure(dir.Root); err != nil {
			return err
		}
		lock, err := controlmove.LockLocal(dir.Root)
		if err != nil {
			return fmt.Errorf("Can't lock the data directory (%w), so Dockwell can't start. Check that you can access %s and try again", err, dir.Root) //nolint:staticcheck // User-facing sentence case.
		}
		if lock == nil {
			return fmt.Errorf("Dockwell is already using %s, so this instance can't start there. Wait for the other command to finish, or use another --data-dir", dir.Root) //nolint:staticcheck // Dockwell is a proper noun.
		}
		defer lock.Close()
		afterControlLock(ctx)
		if err := controlmove.CheckLegacyPending(dir.Control()); err != nil {
			return err
		}
		// A control plane that moved to another machine starts as one of its
		// servers, with the same identity (ADR 0126).
		controlmove.SweepMovedFolders(dir)
		if _, err := controlmove.Convert(ctx, controlmove.ConvertConfig{Dir: dir, Database: location, Logger: logger}); err != nil {
			return err
		}
		role, id, err := decideRole(dir)
		if err != nil {
			return err
		}
		if role == roleAgent {
			_ = lock.Close()
			err := runMovedAgent(ctx, stdio, g, logger, dir, id, build)
			if errors.Is(err, errRestart) {
				return reexec()
			}
			return err
		}
		f.listenFromEnv = !cmd.Flags().Changed("listen") && stdio.Getenv(envListen) != ""
		f.database = location
		err = runControl(ctx, stdio, g, logger, dir, build, f, lock)
		if errors.Is(err, errRestart) {
			// Everything has stopped and closed: start again as started.
			_ = lock.Close()
			return reexec()
		}
		return err
	}
}

// Where the panel listens when it has a domain.
const (
	defaultHTTPSListen = ":443"
	defaultHTTPListen  = ":80"
)

// runControl runs the control plane and this server's own agent.
func runControl(ctx context.Context, stdio IO, g *globalFlags, logger *slog.Logger, dir datadir.Dir, build buildinfo.Info, f runFlags, lock *os.File) error {
	compose.UseGuard()
	if f.domain != "" {
		if err := auth.ValidDomain(f.domain); err != nil {
			return usageError{fmt.Errorf("--domain %w", err)}
		}
	}
	if err := datadir.Ensure(dir.Control()); err != nil {
		return err
	}
	db, authority, key, err := openState(ctx, logger, dir, f.database)
	if err != nil {
		return err
	}
	defer db.Close()
	if db.Fenced() != nil {
		return runUndoReceiver(ctx, logger, dir, f, db, authority, key)
	}
	if err := checkMovedAway(ctx, logger, db); err != nil {
		return err
	}
	// A control server a move brought the control plane to goes on giving its
	// servers the address the move named (ADR 0126).
	if f.advertise == "" {
		if err := db.View(ctx, func(tx *store.Tx) error {
			raw, err := tx.GetSetting(ctx, controlmove.SettingAdvertise)
			if err == nil {
				f.advertise = string(raw)
			}
			if errors.Is(err, store.ErrNotFound) {
				return nil
			}
			return err
		}); err != nil {
			return err
		}
	}
	// What reads routes before the control plane is up opens them with the install's
	// key, as a route that holds users' password hashes is sealed (ADR 0087). The
	// keeper made below takes over from this one.
	secrets.New(db, key, controlKinds("", nil).With(scope.Types()...))

	if f.domain != "" {
		if err := refuseClaimedDomain(ctx, db, f.domain); err != nil {
			return err
		}
	}
	// Without a domain from its flags or environment, the panel takes the one its
	// settings hold, and never stops for it (ADR 0063).
	var domainFrom dockwellv1.PanelDomainFrom
	var domainProblem string
	f.domain, domainFrom, domainProblem = panelDomainAtStart(ctx, logger, db, f.domain)
	fromSetting := domainFrom == dockwellv1.PanelDomainFrom_PANEL_DOMAIN_FROM_SETTING
	// --behind-proxy goes with --domain. A domain from the settings is served as they
	// say, and neither stops dockwell run, so the panel always answers on loopback
	// (ADR 0063's amendment).
	given := f.behindProxy
	if fromSetting {
		f.behindProxy = false
		if f.domain != "" {
			set, err := settings.PanelSetting(ctx, db)
			f.behindProxy = err == nil && set.Domain == f.domain && set.BehindProxy
		}
	}
	if given && domainFrom != dockwellv1.PanelDomainFrom_PANEL_DOMAIN_FROM_RUN {
		logger.Warn("--behind-proxy (DOCKWELL_BEHIND_PROXY) goes with --domain (DOCKWELL_DOMAIN), so it does nothing here: how the panel's domain is served is set where the domain is, under Settings, General",
			slog.String("domain", f.domain), slog.Bool("behind_proxy", f.behindProxy))
	}

	var ls control.Listeners
	closeAll := func() {
		for _, ln := range []net.Listener{ls.API, ls.HTTPS, ls.HTTP, ls.Agents, ls.Ingress} {
			if ln != nil {
				_ = ln.Close()
			}
		}
	}
	if ls.API, err = serve.Listen(ctx, f.listen); err != nil {
		return withListenHint(err, "--listen")
	}
	if !onLoopback(ls.API.Addr()) {
		closeAll()
		return usageError{beyondLoopback(f)}
	}
	if ls.Agents, err = serve.Listen(ctx, f.agentListen); err != nil {
		closeAll()
		return withListenHint(err, "--agent-listen")
	}
	// With routes on this server, its proxy holds the public ports and sends
	// the panel's domain here over a socket only it reaches, so the panel
	// leaves them alone, whether the proxy is up or not (ADR 0024).
	// Behind a tunnel or a proxy that ends TLS, the panel holds nothing public, and
	// what the proxy sends comes to the loopback listener (ADR 0063's amendment).
	handsOver := f.domain != "" && !f.behindProxy && onPublicPorts(f)
	proxied := handsOver && ingress.Active(dir.Ingress())
	if f.domain != "" && !f.behindProxy && !proxied {
		flag := "--https-listen"
		var listenErr error
		if ls.HTTPS, listenErr = serve.Listen(ctx, f.httpsListen); listenErr == nil {
			flag = "--http-listen"
			if ls.HTTP, listenErr = serve.Listen(ctx, f.httpListen); listenErr != nil {
				_ = ls.HTTPS.Close()
				ls.HTTPS = nil
			}
		}
		switch {
		case listenErr == nil:
		case fromSetting:
			// A domain from the settings never stops dockwell run: it answers on
			// loopback, and Settings says why.
			domainProblem = fmt.Sprintf("Dockwell couldn't hold the ports %s needs: %v. Free ports 80 and 443 on this server, then save the domain again, or stop using it", f.domain, listenErr)
			logger.Warn("the panel can't serve the domain its settings hold, so it answers on loopback alone", slog.String("domain", f.domain), slog.String("error", listenErr.Error()))
			f.domain, handsOver = "", false
		default:
			closeAll()
			return withListenHint(listenErr, flag)
		}
	}
	if handsOver {
		// The listener tries again in the background, and ctx is replaced
		// further down, so it keeps its own.
		listenCtx := ctx
		ls.Ingress = listenForIngressWhenItCan(logger, caddy.PanelSocket(dir.Ingress()), ingressListenRetry, func() (net.Listener, error) {
			return listenForIngress(listenCtx, dir)
		})
	}

	agentURL, err := advertiseURL(ctx, f.advertise, ls.Agents.Addr())
	if err != nil {
		closeAll()
		return err
	}
	if err := authority.SetAgentURL(ctx, agentURL); err != nil {
		closeAll()
		return err
	}
	// The ports in front of the panel and the agent listener, which the agent's
	// firewall counts as ways in (#850's re-check, N1).
	front := configuredFrontPorts(f, agentURL)
	controlPorts := ownPorts(ls, f)
	logger.Info("other servers join through the agent listener",
		slog.String("url", agentURL), slog.String("install", authority.InstallID()), slog.String("ca_pin", authority.CA().Pin()))
	following := f.advertise == "" && listensEverywhere(ls.Agents.Addr())
	hosts, err := agentHostsAtStart(ctx, authority, agentURL, following)
	if err != nil {
		closeAll()
		return err
	}

	own, err := localIdentity(ctx, authority, dir, ls.Agents.Addr(), testHostname(stdio))
	if err != nil {
		closeAll()
		return err
	}
	hub, err := fleet.New(ctx, db, logger)
	if err != nil {
		closeAll()
		return err
	}
	hub.SetControlServer(own.ServerID)

	people, err := auth.New(auth.Config{
		DB:     db,
		Key:    key,
		Logger: logger,
		Sites:  auth.Sites{Domain: f.domain},
		ServerName: func() string {
			if s := hub.ControlServer(); s != nil {
				return s.GetName()
			}
			return ""
		},
	})
	if err != nil {
		closeAll()
		return err
	}
	var public https.Source
	certified := func() bool { return true }
	if f.domain != "" && !f.behindProxy {
		if public, err = acmeSource(f, dir, httpsAddrOf(ls.HTTPS, f.httpsListen)); err != nil {
			closeAll()
			return err
		}
		if acme, ok := public.(*https.ACME); ok && !proxied {
			certified = func() bool {
				chain, _, err := acme.Current(context.Background())
				return err == nil && chain != nil
			}
		}
	}

	addr := panelAddress{Domain: f.domain, Host: ipOf(ls.API.Addr()), Port: portOf(ls.API.Addr()), PublicHost: hostOf(agentURL), BehindProxy: f.behindProxy && f.domain != ""}
	if ls.HTTPS != nil {
		addr.HTTPSPort = portOf(ls.HTTPS.Addr())
	} else if proxied || f.behindProxy && f.domain != "" {
		addr.HTTPSPort = "443"
	}
	claim := claimCommand(dir, f.database, stdio.Getenv)
	if err := announce(ctx, stdio, logger, db, people, addr, claim); err != nil {
		closeAll()
		return err
	}
	if f.behindProxy && f.domain != "" {
		logger.Info("a tunnel or a proxy that ends TLS serves the panel's domain, so Dockwell gets no certificate for it. Point it at the panel's loopback address",
			slog.String("domain", f.domain), slog.String("target", "http://"+ls.API.Addr().String()))
	}
	if proxied {
		logger.Info("this server's routes hold ports 80 and 443, and Caddy serves the panel's domain. If it's down, the panel still answers through an SSH tunnel",
			slog.String("domain", f.domain), slog.String("tunnel", "ssh -L "+addr.Port+":"+addr.tunnelHost()+":"+addr.Port+" "+sshTarget(addr, stdio.Getenv)))
	}

	// The revision engine reaches agents over their streams. A change left
	// applying, by a stop partway or a rollback waiting for a server, is
	// resumed once serving starts, whenever a server reconnects, and
	// whenever one can run a kind it couldn't, as when Docker starts after
	// its agent (ADR 0009, ADR 0021). The engine's runs outlive the request that started them;
	// stopping lets them finish their steps or leaves them for the next
	// start, and the store closes only after (srv.Run).
	// A domain saved for the panel and not served, as one whose ports were held,
	// or one saved since, is no route's either.
	var saved atomic.Value
	if set, err := settings.PanelDomain(ctx, db); err == nil && set != f.domain {
		saved.Store(set)
	}
	savedDomain := func() string { s, _ := saved.Load().(string); return s }
	kinds := controlKinds(f.domain, savedDomain)
	keeper := secrets.New(db, key, kinds.With(scope.Types()...))
	// control.New has the agents' streams send the keeper's values, and ask it what
	// names them.
	agents := agentapi.NewAgents(kinds, logger)
	engine := revision.New(db, kinds, agents, keeper, logger)
	resumeCtx := context.WithoutCancel(ctx)
	resume := func() {
		if err := engine.Resume(resumeCtx); err != nil {
			logger.Warn("can't finish a change left applying yet; Dockwell tries again when a server reconnects", slog.String("error", err.Error()))
		}
	}
	agents.OnConnect(func(string) { resume() })
	// A reboot of this server stops the panel and the API with it, and its plan says
	// so; one whose server hasn't come back fails at RebootLimit, as nothing else
	// would end it (ADR 0064).
	engine.SetControlServer(own.ServerID)
	engine.SetFirewallProxyPorts(publicControlPorts(ls, front, proxied))
	// A release upgrades agents to itself, by its own install script (ADR 0094).
	if r, ok := agentRelease(stdio, build); ok {
		engine.SetAgentRelease(r)
	}
	// Taken now: ctx is rebound below, for the control plane's own stop.
	stopped := ctx.Done()
	go func() {
		tick := time.NewTicker(revision.RebootCheckEvery)
		defer tick.Stop()
		for {
			if err := engine.FailLostReboots(resumeCtx); err != nil {
				logger.Warn("can't check for servers that haven't come back after a reboot; Dockwell checks again shortly", slog.String("error", err.Error()))
			}
			// A server still connected on the boot its reboot left may say its reboot
			// command failed: resuming asks it, so that's said at once.
			if waiting, err := engine.RebootsWaiting(resumeCtx); err == nil && waiting {
				resume()
			}
			select {
			case <-stopped:
				return
			case <-tick.C:
			}
		}
	}()
	// A server's agent keeps what the server runs, so it can put it back while the
	// control plane is away. One that lacks some of it, as an agent from before it
	// kept any does, is sent it as it connects (ADR 0054).
	agents.OnConnect(func(server string) {
		filled, err := engine.Remember(resumeCtx, server)
		if err != nil {
			logger.Warn("can't send a server's agent all of what the server runs, so it can't put all of it back while the control plane is away. "+
				"Dockwell sends it again when the agent next connects", slog.String("server", server), slog.String("error", err.Error()))
		}
		if filled.Kept > 0 || filled.Forgot > 0 {
			logger.Info("sent a server's agent what the server runs, for it to keep", slog.String("server", server),
				slog.Int("resources", filled.Kept), slog.Int("with_values", filled.WithValues), slog.Int("forgotten", filled.Forgot), slog.Bool("new_cache", filled.NewCache))
		}
	})
	// Tells the timeline when a service turns unhealthy or comes back, for as
	// long as the control plane runs, and it stops with it.
	recorder := &controlhealth.Recorder{DB: db, Logger: logger}
	agents.OnHealth(recorder.Heard)
	// Puts on the timeline what each server's agent did on its own while the
	// control plane was away, once each (ADR 0054).
	agents.OnReconciled((&reconciled.Recorder{DB: db}).Heard)

	// A restart a person asked for, as when they save the panel's domain: the
	// control plane stops as on a signal, then starts again as it was started.
	restarted := make(chan struct{})
	var stopForRestart context.CancelFunc
	var restartOnce sync.Once
	restartFor := func(why string) {
		restartOnce.Do(func() {
			logger.Info("restarting; apps and websites keep running", slog.String("why", why))
			close(restarted)
			if stopForRestart != nil {
				stopForRestart()
			}
		})
	}
	restart := func() { restartFor("Settings changed the panel's domain") }

	// Moving the control plane to another machine (ADR 0126): the generation it
	// leads under, the handover on the agent listener, and the public API.
	leader := controlmove.NewLeader(db, key, authority.InstallID(), dir.Control(), logger)
	handover := controlmove.NewHandover(controlmove.HandoverConfig{
		DB: db, Key: key, KeyFile: dir.SealKey(), Install: authority.InstallID(), Build: build, ControlDir: dir.Control(),
		ControlServer: func() string { return own.ServerID }, Agents: agents, Leader: leader, Logger: logger,
		Moved: func(string) {
			time.AfterFunc(controlmove.RestartAfter, func() {
				restartFor("this control plane moved, so this server runs as one of its servers")
			})
		},
	})
	moves := controlmove.NewAPI(controlmove.APIConfig{
		DB: db, Auth: people, Agents: agents, Install: authority.InstallID(),
		ControlServer: func() string { return own.ServerID }, AgentURL: authority.AgentURL,
		JoinURLs: func(ctx context.Context) ([]string, error) {
			urls, err := authority.JoinURLs(ctx)
			out := make([]string, 0, len(urls))
			for _, u := range urls {
				out = append(out, u.URL)
			}
			return out, err
		},
		CAPin:       authority.CA().Pin(),
		PanelDomain: func() (string, bool) { return f.domain, f.behindProxy },
		ControlDir:  dir.Control(),
		Logger:      logger,
	})
	// The old control server drops the key that undoes a confirmed move as it
	// connects, if it wasn't connected as the move was confirmed.
	agents.OnConnect(func(server string) { go moves.EndWayBack(resumeCtx, server) })

	srv, err := control.New(control.Config{
		DNSLookup: resolverFor(stdio.Getenv),
		// A test's Git server is on this machine, which a control plane's lookups
		// otherwise never reach.
		Sources:      &gitref.Resolver{Local: isSet(stdio.Getenv(envTest))},
		GitKeysLocal: isSet(stdio.Getenv(envTest)),
		Logger:       logger,
		Build:        build,
		CatalogDir:   stdio.Getenv(catalog.DirEnv),
		Identity:     authority,
		Fleet:        hub,
		Standings:    recorder,
		AgentHosts:   hosts,
		Auth:         people,
		Public:       public,
		PanelListen:  ls.API.Addr().String(),
		PanelURL:     panelURL(addr),
		PanelCA:      certificateAuthority(f),
		// The ingress takes the public ports at the server's first route, and gives them
		// back at its last, so the settings ask which holds them on each request.
		PanelHandsOver:       handsOver,
		DataDir:              dir.Root,
		KeyFile:              dir.SealKey(),
		ControlBackupKey:     key,
		ControlBackupAddress: addr.url(),
		ControlBackupLocalS3: isSet(stdio.Getenv(envTest)),
		LocalBackupDownloads: isSet(stdio.Getenv(envTest)),
		ServiceManager:       serviceManager(os.Getenv, os.ReadFile),
		PanelDomain: control.PanelDomain{
			From: domainFrom, Problem: domainProblem, Certified: certified,
			Resolve: resolverFor(stdio.Getenv), PortsHeld: portsHeld(stdio.Getenv), Restart: restart,
			Saved:       func(d string) { saved.Store(d) },
			BehindProxy: behindProxyDomain(f), ReachClient: reachClient(stdio.Getenv), ReachInside: reachInside(stdio.Getenv),
		},
		AgentListen:    ls.Agents.Addr().String(),
		PublicAddress:  addr.dnsAddress(),
		ClaimCommand:   claim,
		RecoverCommand: recoverCommand(dir, f.database, stdio.Getenv),
		Changes:        engine,
		Agents:         agents,
		Store:          db,
		Secrets:        keeper,
		Releases:       releasesURL(stdio),
		CatalogSources: filepath.Join(dir.Control(), "catalog-sources"),
		// A test asks no host it doesn't run, so a source moves only when asked.
		CatalogFollow: !isSet(stdio.Getenv(envTest)),
		DNSAPI:        dnsAPI(stdio.Getenv, logger),
		HetznerDNSAPI: hetznerDNSAPI(stdio.Getenv, logger),
		DNSEndpoints:  guardedDNSEndpoints(stdio.Getenv, logger),
		// Under DOCKWELL_TEST, Droplets are made only at the stand-in that
		// DOCKWELL_TEST_DIGITALOCEAN names, or nowhere (ADR 0146).
		DigitalOceanServers: digitalOceanServers(stdio.Getenv),
		// and instances at Vultr only at DOCKWELL_TEST_VULTR's, or nowhere.
		VultrServers:     vultrServers(stdio.Getenv),
		DelegationReader: delegationReader(stdio.Getenv, logger),
		GitHub:           gitHub(stdio.Getenv, logger),
		GitLab:           gitLab(stdio.Getenv, logger),
		// Certificates by DNS come from the panel's CA, and a test with none of its
		// own gets none (ADR 0088).
		CertificateCA:          f.acmeDirector,
		CertificateClient:      caClient(stdio.Getenv(envACMERoots)),
		CertificatePropagation: certificatePropagation(stdio.Getenv),
		CertificatesOff:        isSet(stdio.Getenv(envTest)) && f.acmeDirector == "",
		ControlMove:            moves,
		Mover:                  handover,
		Generations:            leader,
	})
	if err != nil {
		closeAll()
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stopForRestart = cancel
	// This server's own agent stops after the control plane, which stops
	// the revision engine before its agent listener: a step under way on
	// this server then finishes, or is left for the next start, rather
	// than failing because its agent left first.
	agentCtx, stopAgent := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAgent()
	// A control plane a move brought here whose old control server's answer was
	// lost takes no writes until a server shows the move finished (ADR 0126).
	if _, err := leader.Await(ctx); err != nil {
		closeAll()
		return err
	}
	selection, err := controlmove.LocalStoreSelection(f.database)
	if err != nil {
		closeAll()
		return err
	}
	local, err := controlmove.ListenLocal(ctx, lock)
	if err != nil {
		closeAll()
		return fmt.Errorf("Can't open the local command socket (%w), so Dockwell can't start the control plane. Check access to %s and try again", err, dir.Root) //nolint:staticcheck // User-facing sentence case.
	}
	defer local.Close()
	go resume()
	var wg sync.WaitGroup
	reportSignInScan := func(server string, err error) {
		if err != nil && ctx.Err() == nil {
			logger.WarnContext(ctx, "can't check the server's sign-in policies yet",
				slog.String("server", server), slog.String("error", err.Error()))
		}
	}
	agents.OnConnect(func(server string) { reportSignInScan(server, engine.RestoreRouteSignIns(ctx, server)) })
	wg.Go(func() {
		tick := time.NewTicker(revision.SignInRepairEvery)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				for _, server := range agents.Connected() {
					reportSignInScan(server, engine.RetryRouteSignIns(ctx, server))
				}
			}
		}
	})
	var controlErr, agentErr, localErr error
	wg.Go(func() {
		controlErr = srv.Run(ctx, ls)
		cancel()
		stopAgent()
	})
	wg.Go(func() {
		handler := sync.OnceValue(func() http.Handler { return controlmove.LocalHandler(db, selection) })
		localErr = serve.Serve(ctx, local, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			handler().ServeHTTP(w, r)
		}), serve.Options{Name: "local commands", Logger: logger})
		cancel()
	})
	wg.Go(func() { recorder.Run(ctx) })
	wg.Go(func() { moves.KeepEndingWayBack(ctx) })
	wg.Go(func() { authority.KeepTakeWindow(ctx) })
	if following {
		wg.Go(func() { followPublicAddress(ctx, logger, hub, srv.AddAgentHost, authority, portOf(ls.Agents.Addr())) })
	}
	var panel *ingress.Panel
	if f.domain != "" && !f.behindProxy {
		panel = &ingress.Panel{Domain: f.domain}
		if handsOver {
			ports := srv.PublicPorts(f.httpsListen, f.httpListen)
			panel.Release, panel.Retake = ports.Release, ports.Retake
			if acme, ok := public.(*https.ACME); ok {
				panel.Certificate = func(ctx context.Context) (*ingress.PanelCert, error) {
					chain, key, err := acme.Current(ctx)
					if err != nil || chain == nil {
						return nil, err
					}
					return &ingress.PanelCert{Chain: chain, Key: key}, nil
				}
			}
		}
	}
	wg.Go(func() {
		location := "sqlite"
		if store.IsPostgres(f.database) {
			location = f.database
		}
		agentErr = runAgent(agentCtx, stdio, g, logger, dir, own, build, panel, controlPorts, func() []uint16 { return front }, location)
		cancel()
	})
	// A test asks no CA beyond the machine: only one it was given.
	if acme, ok := public.(*https.ACME); ok && !proxied && fromSetting && (!isSet(stdio.Getenv(envTest)) || f.acmeDirector != "") {
		wg.Go(func() { keepObtaining(ctx, logger, acme) })
	}
	wg.Wait()
	select {
	case <-restarted:
		return errRestart
	default:
	}
	return errors.Join(controlErr, agentErr, localErr)
}

// ownPorts are the TCP ports the control plane listens on, or will when it takes
// its public ports back, none of which a route may send to: one that reached the
// panel's loopback listener would open it to the network, which is what ADR 0011
// refuses.
func ownPorts(ls control.Listeners, f runFlags) []int {
	var out []int
	for _, ln := range []net.Listener{ls.API, ls.Agents, ls.HTTPS, ls.HTTP} {
		if ln == nil {
			continue
		}
		if addr, ok := ln.Addr().(*net.TCPAddr); ok {
			out = append(out, addr.Port)
		}
	}
	if f.domain == "" || f.behindProxy {
		return out
	}
	for _, listen := range []string{f.httpsListen, f.httpListen} {
		if _, port, err := net.SplitHostPort(listen); err == nil {
			if n, err := strconv.Atoi(port); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

// publicControlPorts are the configured ways in from another host. The firewall
// still pins all of ownPorts, including the loopback API.
func publicControlPorts(ls control.Listeners, front []uint16, panelOnCaddy bool) []uint16 {
	ports := slices.Clone(front)
	for _, ln := range []net.Listener{ls.Agents, ls.HTTPS, ls.HTTP} {
		if ln != nil {
			if addr, ok := ln.Addr().(*net.TCPAddr); ok && !addr.IP.IsLoopback() {
				ports = append(ports, uint16(addr.Port)) //nolint:gosec // bound TCP listener
			}
		}
	}
	if panelOnCaddy {
		ports = append(ports, 80, 443)
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

// configuredFrontPorts are the public HTTPS port of the panel behind a
// proxy and the advertised agent port. Request headers do not configure them.
func configuredFrontPorts(f runFlags, agentURL string) []uint16 {
	var ports []uint16
	if f.domain != "" && f.behindProxy {
		ports = append(ports, 443)
	}
	if u, err := url.Parse(agentURL); err == nil {
		host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
		ip, _ := netip.ParseAddr(host)
		ip = ip.Unmap()
		if host != "" && host != "localhost" && !strings.HasSuffix(host, ".localhost") &&
			!ip.IsLoopback() && !ip.IsUnspecified() {
			ports = append(ports, hostPortOf(u))
		}
	}
	slices.Sort(ports)
	return slices.Compact(ports)
}

// hostPortOf is the port an https URL names, or 443.
func hostPortOf(u *url.URL) uint16 {
	if n, err := strconv.ParseUint(u.Port(), 10, 16); err == nil && n > 0 {
		return uint16(n)
	}
	return 443
}

// onPublicPorts reports a panel on ports 80 or 443, which only one process can
// hold, so that a proxy on this server takes them over. A panel on others, as
// with --https-listen :8443, stays as it is beside one.
func onPublicPorts(f runFlags) bool {
	public := func(addr string, names ...string) bool {
		_, port, err := net.SplitHostPort(addr)
		return err == nil && slices.Contains(names, port)
	}
	return public(f.httpsListen, "443", "https") || public(f.httpListen, "80", "http")
}

// httpsAddrOf is where the panel's HTTPS is for redirects: its listener, or
// the address it would listen on, while its proxy holds the port.
func httpsAddrOf(ln net.Listener, listen string) net.Addr {
	if ln != nil {
		return ln.Addr()
	}
	addr, err := net.ResolveTCPAddr("tcp", listen)
	if err != nil {
		return &net.TCPAddr{Port: 443}
	}
	return addr
}

// listenForIngress listens on the socket the proxy sends the panel's domain
// to. Only root and the proxy's user reach it, which is why what arrives on it
// counts as HTTPS: no header decides that (ADR 0024).
func listenForIngress(ctx context.Context, dir datadir.Dir) (net.Listener, error) {
	if err := caddy.EnsureDirs(dir.Ingress()); err != nil {
		return nil, err
	}
	path := caddy.PanelSocket(dir.Ingress())
	if err := caddy.ClearSocket(path); err != nil {
		return nil, err
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "unix", path)
	if err != nil {
		return nil, fmt.Errorf("can't listen on %s for what the ingress sends the panel: %w", path, err)
	}
	if err := caddy.OwnSocket(path); err != nil {
		_ = ln.Close()
		return nil, err
	}
	return ln, nil
}

// refuseClaimedDomain refuses to give the panel a domain a route serves, or
// one a route is under: no route can claim the panel's, and none that does
// already should find itself under the panel's passkeys (ADR 0024).
func refuseClaimedDomain(ctx context.Context, db *store.DB, domain string) error {
	return db.View(ctx, func(tx *store.Tx) error {
		refusal, err := settings.Takeable(ctx, tx, domain)
		if err != nil {
			return err
		}
		if refusal != "" {
			return usageError{errors.New(refusal)}
		}
		return nil
	})
}

// controlKinds are the kinds the control plane knows: it checks their specs
// and plans them for a server that is offline. Servers run them only where
// their agents have drivers, which they report in their hello: the Docker
// kinds while Docker answers. Variables and secrets run on no server. domain
// is the panel's domain, which no route may claim. The firewall's driver comes
// later.
func controlKinds(domain string, saved func() string) *resource.Registry {
	return resource.NewRegistry(&dockerdaemon.Driver{}, &agentupdates.ScheduleDriver{}, &container.Driver{}, &firewall.Driver{}, &firewall.PolicyDriver{}, &sshconfig.Driver{}, &fail2ban.Driver{}, &service.Driver{}, &volume.Driver{}, &network.Driver{}, &route.Driver{Reserved: domain, Saved: saved, Hash: routehash.Hash}, variable.Type{}, variable.SecretType{}, backuppolicy.Type{}, backuppolicy.Destination{}, registrylogin.Type{}, connection.Type{}, logdrain.Type{}, signinprovider.Type{}, dnsprovider.Type{}, githubapp.Type{}, gitlabconnection.Type{}, gitdeploykey.Type{}, certificate.Type{}, catalogsource.Type{}, compose.TemplateType{}, link.Type{}, appowner.Type{}, &database.UserDriver{}, &database.LogicalDriver{}, &task.Driver{}, alert.Rule{}, alert.Channel{}, alert.Check{}, fleetmesh.Type{}, cloud.Project{}, cloud.Server{}, cloud.Entry{}, pgreplica.Type{}, &serverhost.Driver{})
}

// openState opens the control plane's key, its state and its identity,
// and makes the install on the first start. It refuses to make a second
// install beside an existing one: a data directory whose key belongs to an
// install must find that install's state, or agents enrolled with it
// would no longer be recognized.
//
// The first start is all or nothing. Its key waits at NewSealKey until the
// install is on record, and only then moves to SealKey. So a first start
// that fails, such as with the database out of reach, leaves no key that
// belongs to an install, and the next start carries on with the key it
// left.
func openState(ctx context.Context, logger *slog.Logger, dir datadir.Dir, location string) (*store.DB, *identity.Authority, *seal.Key, error) {
	installed := exists(dir.SealKey())
	postgres := store.IsPostgres(location)
	if err := controlmove.CheckSuperseded(dir.Control()); err != nil {
		return openSupersededState(ctx, logger, dir, location, err)
	}
	switch {
	case postgres && exists(dir.StateDB()):
		return nil, nil, nil, fmt.Errorf("this control plane keeps its state in %s, and moving it to Postgres isn't supported yet. "+
			"Unset --database and %s to keep using it", dir.StateDB(), envDatabase)
	case !postgres && installed && !exists(location):
		return nil, nil, nil, fmt.Errorf("this data directory holds a control plane's key, but its state isn't in %s. "+
			"If it keeps its state in Postgres, pass --database or set %s to its URL; otherwise restore %s from a backup",
			location, envDatabase, filepath.Base(location))
	}
	keyPath := dir.SealKey()
	if !installed {
		keyPath = dir.NewSealKey()
	}
	key, err := seal.LoadOrCreate(keyPath)
	if err != nil {
		return nil, nil, nil, err
	}
	db, err := store.Open(ctx, location)
	if err != nil {
		return nil, nil, nil, err
	}
	// Even without a marker, a receiver that committed an undo stays fenced.
	// Use the open store for recovery so an ordinary restart opens SQLite once.
	if installed && !postgres && db.Fenced() != nil {
		authority, err := identity.OpenFrozen(ctx, db, key, logger)
		if err != nil {
			_ = db.Close()
			return nil, nil, nil, err
		}
		return db, authority, key, nil
	}
	logger.Info("opened the control plane's state", slog.String("backend", string(db.Backend())), slog.String("database", db.Where()))
	var authority *identity.Authority
	if installed {
		authority, err = identity.Open(ctx, db, key, logger)
		if errors.Is(err, identity.ErrNoInstall) {
			err = fmt.Errorf("%s holds no Dockwell install, but this data directory's key belongs to one. "+
				"Point --database or %s at that install's database", db.Where(), envDatabase)
		}
	} else {
		authority, err = identity.Bootstrap(ctx, db, key, logger)
	}
	if err == nil {
		_, err = revision.Setup(ctx, db, logger)
	}
	if err == nil && !installed {
		err = seal.Commit(keyPath, dir.SealKey())
	}
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	return db, authority, key, nil
}

// beyondLoopback explains why a --listen address beyond loopback is
// refused, and how to fix it as it was set: by the flag or DOCKWELL_LISTEN.
// A domain doesn't lift the rule: it adds an HTTPS listener, and the panel's
// own listener stays on loopback.
func beyondLoopback(f runFlags) error {
	setting, given, domain := "--listen", "--listen "+f.listen, "--domain"
	if f.listenFromEnv {
		setting, given, domain = envListen, envListen+"="+f.listen, envDomain
	}
	return fmt.Errorf("%[1]s would serve the panel over plain HTTP beyond this server, so Dockwell refuses it. "+
		"Remove %[2]s to keep the panel on %[3]s, or set it to another loopback address, such as 127.0.0.1:7700, and reach the panel through an SSH tunnel. "+
		"To reach the panel from elsewhere, keep %[2]s on loopback and add %[4]s, which serves it over HTTPS",
		given, setting, control.DefaultListen, domain)
}

// acmeSource gets the panel's certificates from an ACME CA. Plain HTTP
// redirects to the port the HTTPS listener is bound to, which --https-listen
// may not spell as a number, as in :https or :0.
// panelURL is the panel's address on its domain, as a claim link names it,
// or "" without one.
func panelURL(addr panelAddress) string {
	if addr.Domain == "" {
		return ""
	}
	return addr.url()
}

// certificateAuthority says who issues the panel's certificate: Let's Encrypt
// unless dockwell run was given another ACME directory, which is named by its
// host. Empty without a domain.
func certificateAuthority(f runFlags) string {
	if f.domain == "" || f.behindProxy {
		return ""
	}
	u, err := url.Parse(f.acmeDirector)
	switch {
	case f.acmeDirector == "":
		return "Let's Encrypt"
	case err != nil || u.Hostname() == "":
		return f.acmeDirector
	case u.Hostname() == "acme-v02.api.letsencrypt.org":
		return "Let's Encrypt"
	case u.Hostname() == "acme-staging-v02.api.letsencrypt.org":
		return "Let's Encrypt's staging CA"
	}
	return u.Hostname()
}

func acmeSource(f runFlags, dir datadir.Dir, httpsAddr net.Addr) (*https.ACME, error) {
	return https.NewACME(https.ACMEConfig{
		Domain:       f.domain,
		CacheDir:     dir.ACME(),
		DirectoryURL: f.acmeDirector,
		HTTPSPort:    portOf(httpsAddr),
	})
}

func onLoopback(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsLoopback()
}

func portOf(addr net.Addr) string {
	if tcp, ok := addr.(*net.TCPAddr); ok {
		return strconv.Itoa(tcp.Port)
	}
	return "7600"
}

// ipOf is the address a listener is bound to.
func ipOf(addr net.Addr) string {
	if tcp, ok := addr.(*net.TCPAddr); ok && tcp.IP != nil {
		return tcp.IP.String()
	}
	return ""
}

func hostOf(rawURL string) string {
	if u, err := url.Parse(rawURL); err == nil {
		return u.Hostname()
	}
	return ""
}

// envTestHostname names the control server, in place of this machine's host name,
// under DOCKWELL_TEST, and only then, so the panel's e2e can give it a name as long
// as a cloud's, which a phone's layout has to take (#738).
const envTestHostname = "DOCKWELL_TEST_HOSTNAME"

// testHostname is the name a test gives the control server in place of this
// machine's host name, under DOCKWELL_TEST, and "" otherwise.
func testHostname(stdio IO) string {
	if !isSet(stdio.Getenv(envTest)) {
		return ""
	}
	return stdio.Getenv(envTestHostname)
}

// localIdentity loads the control server's own agent identity, enrolling it
// directly with the authority the first time: it shares the machine, and
// the data directory, with the CA, so it needs no ticket. On every start it
// points the agent at the listener's current address, and renews directly
// if the certificate is due, which also rescues one that expired while the
// control server was off.
func localIdentity(ctx context.Context, authority *identity.Authority, dir datadir.Dir, agentAddr net.Addr, named string) (*enroll.Identity, error) {
	controlURL := loopbackURL(agentAddr)
	id, err := enroll.Load(dir.Agent())
	switch {
	case errors.Is(err, enroll.ErrNotJoined):
		key, csr, err := pki.NewServerKey()
		if err != nil {
			return nil, err
		}
		hostname := named
		if hostname == "" {
			hostname, _ = os.Hostname()
		}
		joined, err := authority.EnrollLocal(ctx, csr, hostname)
		if err != nil {
			return nil, err
		}
		id = enroll.New(joined.Server.ID, joined.Server.Name, controlURL, key, joined.Cert, authority.CA().Certificate())
		if err := id.Save(dir.Agent()); err != nil {
			return nil, err
		}
		return id, nil
	case err != nil:
		return nil, err
	}

	if id.ControlURL != controlURL {
		id.ControlURL = controlURL
		if err := id.Save(dir.Agent()); err != nil {
			return nil, err
		}
	}
	if id.NeedsRenewal(time.Now()) {
		next, err := id.NextKey()
		if err != nil {
			return nil, err
		}
		csr, err := pki.CSR(next)
		if err != nil {
			return nil, err
		}
		cert, err := authority.Renew(ctx, id.ServerID, pki.SerialString(id.Cert()), csr)
		if err != nil {
			return nil, fmt.Errorf("can't renew this server's own certificate: %w", err)
		}
		id.Replace(next, cert)
		if err := id.Save(dir.Agent()); err != nil {
			return nil, err
		}
	}
	return id, nil
}

// loopbackURL is how the control server's own agent reaches the agent
// listener: the address it is bound to, or loopback when it listens on all
// addresses.
func loopbackURL(addr net.Addr) string {
	host, port := "127.0.0.1", "7443"
	if tcp, ok := addr.(*net.TCPAddr); ok {
		port = strconv.Itoa(tcp.Port)
		switch {
		case tcp.IP == nil, tcp.IP.IsUnspecified():
		default:
			host = tcp.IP.String()
		}
	}
	return "https://" + net.JoinHostPort(host, port)
}

// advertiseURL is where other servers reach the agent listener: the given
// URL, or this server's outbound address and the listener's port.
func advertiseURL(ctx context.Context, given string, addr net.Addr) (string, error) {
	if given != "" {
		u, err := url.Parse(given)
		if err != nil || u.Scheme != "https" || u.Host == "" {
			return "", usageError{fmt.Errorf("--advertise-url %q must be an https URL, such as https://203.0.113.7:7443", given)}
		}
		return given, nil
	}
	tcp, _ := addr.(*net.TCPAddr)
	host := ""
	if tcp != nil && !tcp.IP.IsUnspecified() {
		host = tcp.IP.String()
	} else {
		host = outboundIP(ctx)
	}
	port := 7443
	if tcp != nil {
		port = tcp.Port
	}
	return "https://" + net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// outboundIP is the address this server uses to reach the internet, or its own if
// that's a TUN's, or loopback with no way to it.
func outboundIP(ctx context.Context) string {
	if ip := collect.OutboundAddress(ctx); ip != "" {
		return ingress.OwnAddress(ip)
	}
	return "127.0.0.1"
}

// agentHosts are the names the agent listener's certificate covers: the
// advertised hosts, loopback, and this server's hostname. A server joining checks
// the certificate against the address it dials, so each address a ticket can hold
// has to be here. followPublicAddress adds what's found once it's running.
func agentHosts(agentURLs ...string) []string {
	hosts := []string{"127.0.0.1", "::1", "localhost"}
	for _, agentURL := range agentURLs {
		if u, err := url.Parse(agentURL); err == nil && u.Hostname() != "" {
			hosts = append(hosts, u.Hostname())
		}
	}
	if h, err := os.Hostname(); err == nil {
		hosts = append(hosts, h)
	}
	return hosts
}

// listensEverywhere reports a listener on every address, so its public address
// reaches it. One bound to an address is only there.
func listensEverywhere(addr net.Addr) bool {
	tcp, ok := addr.(*net.TCPAddr)
	return ok && tcp.IP.IsUnspecified()
}

// agentHostsAtStart are the names the agent listener's certificate starts with: its
// own, and every host a ticket has named, as a server that joined through one goes on
// using it after a restart. A listener bound to one address, or given its address by
// hand, isn't reached at a public address found for it, so tickets stop naming one.
func agentHostsAtStart(ctx context.Context, authority *identity.Authority, agentURL string, following bool) ([]string, error) {
	if !following {
		if err := authority.SetPublicAgentURLs(ctx, nil); err != nil {
			return nil, err
		}
	}
	return knownAgentHosts(ctx, authority, agentURL)
}

func knownAgentHosts(ctx context.Context, authority *identity.Authority, agentURL string) ([]string, error) {
	named, err := authority.AgentHosts(ctx)
	if err != nil {
		return nil, err
	}
	hosts := agentHosts(agentURL)
	for _, h := range named {
		if !slices.Contains(hosts, h) {
			hosts = append(hosts, h)
		}
	}
	return hosts, nil
}

// followPublicAddress keeps what join tickets hold up with the control server's
// public addresses, for as long as it runs: every one there is, in the order to try
// them, or none once there's none. The certificate goes first, so no ticket names an
// address it doesn't cover. Nothing changes for a server that already joined, which
// goes on using the address it joined through, and stays on the certificate.
func followPublicAddress(ctx context.Context, logger *slog.Logger, hub *fleet.Hub, addHost func(string), authority *identity.Authority, port string) {
	var last []identity.JoinURL
	wrote := false
	for {
		if addresses, known := hub.ControlAddresses(); known {
			urls := make([]identity.JoinURL, 0, len(addresses))
			for _, a := range addresses {
				urls = append(urls, identity.JoinURL{URL: "https://" + net.JoinHostPort(a.Address, port), WayIn: a.WayIn})
			}
			if !wrote || !slices.Equal(urls, last) {
				for _, a := range addresses {
					addHost(a.Address)
				}
				switch err := authority.SetPublicAgentURLs(ctx, urls); {
				case err != nil:
					logger.Warn("can't record where other networks reach the control plane; join tickets stay as they were", slog.String("error", err.Error()))
				case len(urls) == 0:
					last, wrote = urls, true
					logger.Info("join tickets lead with this server's own address, as no public address of it is known")
				default:
					last, wrote = urls, true
					logger.Info("join tickets now lead with this server's public address", slog.String("url", urls[0].URL), slog.Int("addresses", len(urls)))
				}
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-hub.ControlAddressMoved():
		}
	}
}

// withListenHint adds the fix to listen errors an operator can resolve.
func withListenHint(err error, flag string) error {
	example := control.DefaultListen
	switch flag {
	case "--agent-listen":
		example = control.DefaultAgentListen
	case "--https-listen":
		example = defaultHTTPSListen
	case "--http-listen":
		example = defaultHTTPListen
	}
	var addrErr *net.AddrError
	var dnsErr *net.DNSError
	switch {
	case err == nil:
		return nil
	case errors.Is(err, syscall.EADDRINUSE):
		return fmt.Errorf("%w. Stop the process using that address, or pass a different %s address", err, flag)
	case errors.Is(err, syscall.EACCES):
		return fmt.Errorf("%w. Ports below 1024 need root or the CAP_NET_BIND_SERVICE capability; pass a higher port with %s", err, flag)
	case errors.As(err, &addrErr), errors.As(err, &dnsErr):
		return fmt.Errorf("%w. Pass %s as host:port, such as %s", err, flag, example)
	default:
		return err
	}
}

// envTestAgentRelease, with DOCKWELL_TEST, names the release a control plane that
// isn't one upgrades agents to, for a test to plan an upgrade. Each agent under a
// test refuses to run the script (ADR 0094).
const envTestAgentRelease = "DOCKWELL_TEST_AGENT_RELEASE"

// envCosignMirror names where the install script downloads cosign from, as the
// service keeps it, for an agent's upgrade to pass on.
const envCosignMirror = "DOCKWELL_COSIGN_MIRROR"

// agentRelease is what the control plane upgrades agents to: its own release, with
// the install script it embeds and the mirror it was installed from. A build that
// isn't a release upgrades none, unless a test names a release to stand in.
func agentRelease(stdio IO, build buildinfo.Info) (revision.AgentRelease, bool) {
	r := revision.AgentRelease{Version: build.Version, Script: scripts.Install, Mirror: stdio.Getenv(envMirror), CosignMirror: stdio.Getenv(envCosignMirror)}
	if isSet(stdio.Getenv(envTest)) {
		r.Version = stdio.Getenv(envTestAgentRelease)
		return r, r.Version != ""
	}
	return r, build.Release()
}

// envMirror and envReleasesURL name where Dockwell's releases are, as the install
// script takes them, which the control plane reads the newest release from.
const (
	envMirror      = "DOCKWELL_MIRROR"
	envReleasesURL = "DOCKWELL_RELEASES_URL"
)

// releasesURL is where the control plane reads Dockwell's newest release from, as
// the install script takes it: a mirror, then DOCKWELL_RELEASES_URL, then GitHub's.
// A test reads none unless DOCKWELL_RELEASES_URL names one (ADR 0043).
func releasesURL(stdio IO) string {
	if isSet(stdio.Getenv(envTest)) {
		return stdio.Getenv(envReleasesURL)
	}
	return cmp.Or(stdio.Getenv(envMirror), stdio.Getenv(envReleasesURL), updates.GitHubReleases)
}

// serviceManager says what runs this dockwell run as a service: systemd when
// it runs in the dockwell unit's own cgroup, OpenRC when it was started as the
// dockwell service. Anything else, such as a hand run beside an installed
// unit, is none, as stopping the service wouldn't stop it.
func serviceManager(getenv func(string) string, readFile func(string) ([]byte, error)) dockwellv1.ServiceManager {
	if getenv("RC_SVCNAME") == "dockwell" {
		return dockwellv1.ServiceManager_SERVICE_MANAGER_OPENRC
	}
	// One line per hierarchy, such as "0::/system.slice/dockwell.service".
	if cgroups, err := readFile("/proc/self/cgroup"); err == nil {
		for line := range strings.Lines(string(cgroups)) {
			if strings.HasSuffix(strings.TrimSpace(line), "/dockwell.service") {
				return dockwellv1.ServiceManager_SERVICE_MANAGER_SYSTEMD
			}
		}
	}
	return dockwellv1.ServiceManager_SERVICE_MANAGER_NONE
}

// envTestCloudflare names, in a test, a stand-in for Cloudflare's API, the only DNS
// provider a test's control plane reaches (ADR 0088).
const envTestCloudflare = "DOCKWELL_TEST_CLOUDFLARE"

// dnsAPI is how the control plane reaches a DNS provider's API: the provider's own,
// unless this is a test, which reaches only the stand-in DOCKWELL_TEST_CLOUDFLARE
// names, and none without one.
func dnsAPI(getenv func(string) string, logger *slog.Logger) func(token string) dnsproviders.API {
	if !isSet(getenv(envTest)) {
		return nil
	}
	base := getenv(envTestCloudflare)
	if base != "" {
		logger.Info("this is a test, so the control plane writes DNS through the stand-in for Cloudflare's API that "+envTestCloudflare+" names, and reaches no DNS provider", "stand_in", base)
	}
	return func(token string) dnsproviders.API {
		if base == "" {
			return dnsproviders.Off("this is a test, so Dockwell reaches no DNS provider here. Set " + envTestCloudflare + " to a stand-in for Cloudflare's API")
		}
		return &dnsproviders.Cloudflare{Token: token, Base: base, Client: &http.Client{Timeout: 15 * time.Second}}
	}
}

// envTestHetzner names, in a test, a stand-in for Hetzner Cloud's DNS API
// (ADR 0136).
const envTestHetzner = "DOCKWELL_TEST_HETZNER"

// hetznerDNSAPI is how the control plane reaches Hetzner DNS: Hetzner's own
// API, unless this is a test, which reaches only the stand-in DOCKWELL_TEST_HETZNER
// names, and none without one.
func hetznerDNSAPI(getenv func(string) string, logger *slog.Logger) func(token string) dnsproviders.API {
	if !isSet(getenv(envTest)) {
		return nil
	}
	base := getenv(envTestHetzner)
	if base != "" {
		logger.Info("this is a test, so the control plane writes Hetzner DNS through the stand-in that "+envTestHetzner+" names, and reaches no live DNS provider", "stand_in", base)
	}
	return func(token string) dnsproviders.API {
		if base == "" {
			return dnsproviders.Off("this is a test, so Dockwell reaches no Hetzner DNS API here. Set " + envTestHetzner + " to a stand-in for Hetzner's API")
		}
		return &dnsproviders.Hetzner{Token: token, Base: base, Client: &http.Client{Timeout: 15 * time.Second}}
	}
}

// envTestDeSEC and envTestDigitalOcean name, in a test, stand-ins for deSEC's
// and DigitalOcean's APIs (ADR 0143).
const (
	envTestDeSEC        = "DOCKWELL_TEST_DESEC"
	envTestDigitalOcean = "DOCKWELL_TEST_DIGITALOCEAN"
)

// guardedDNSEndpoints is where the control plane reaches deSEC and
// DigitalOcean: their own APIs, unless this is a test, which reaches only the
// stand-ins its environment names, and with none an address that never
// resolves (RFC 2606).
func guardedDNSEndpoints(getenv func(string) string, logger *slog.Logger) map[string]dnsproviders.Endpoint {
	if !isSet(getenv(envTest)) {
		return nil
	}
	out := map[string]dnsproviders.Endpoint{}
	for kind, env := range map[string]string{dnsprovider.DeSEC: envTestDeSEC, dnsprovider.DigitalOcean: envTestDigitalOcean, dnsprovider.Route53: "DOCKWELL_TEST_ROUTE53"} {
		base := getenv(env)
		if base == "" {
			out[kind] = dnsproviders.Endpoint{Base: "http://" + kind + ".invalid"}
			continue
		}
		logger.Info("this is a test, so the control plane writes DNS through a provider's stand-in, and reaches no live DNS provider", "env", env, "stand_in", base)
		out[kind] = dnsproviders.Endpoint{Base: base, Client: &http.Client{Timeout: 15 * time.Second}}
	}
	return out
}

// digitalOceanServers is where the control plane creates Droplets: DigitalOcean
// itself, unless this is a test, which reaches only the stand-in
// DOCKWELL_TEST_DIGITALOCEAN names, and with none an address that never
// resolves (RFC 2606).
func digitalOceanServers(getenv func(string) string) string {
	if !isSet(getenv(envTest)) {
		return ""
	}
	return cmp.Or(getenv(envTestDigitalOcean), "http://digitalocean.invalid")
}

// envTestVultr names, in a test, a stand-in for Vultr's API (ADR 0146).
const envTestVultr = "DOCKWELL_TEST_VULTR"

// vultrServers is where the control plane creates instances: Vultr itself,
// unless this is a test, which reaches only the stand-in DOCKWELL_TEST_VULTR
// names, and with none an address that never resolves (RFC 2606).
func vultrServers(getenv func(string) string) string {
	if !isSet(getenv(envTest)) {
		return ""
	}
	return cmp.Or(getenv(envTestVultr), "http://vultr.invalid")
}

// envTestDelegation names, in a test, a loopback HTTP stand-in for public NS
// delegation and direct authoritative DNS lookups (ADR 0138).
const envTestDelegation = "DOCKWELL_TEST_DELEGATION"

// delegationReader returns how the control plane reads public NS delegation and
// authoritative answers: independent public resolvers in production, or under
// DOCKWELL_TEST=1 only the loopback stand-in named by DOCKWELL_TEST_DELEGATION
// (and unavailable when unset, touching no external network).
func delegationReader(getenv func(string) string, logger *slog.Logger) dnsproviders.DelegationReader {
	if !isSet(getenv(envTest)) {
		return &dnsproviders.PublicDelegationReader{}
	}
	base := getenv(envTestDelegation)
	if base == "" {
		return dnsproviders.OffDelegationReader{}
	}
	logger.Info("this is a test, so the control plane reads DNS delegation through the stand-in that "+envTestDelegation+" names, and queries no public resolvers", "stand_in", base)
	return &dnsproviders.HTTPDelegationReader{Base: base, Client: &http.Client{Timeout: 5 * time.Second}}
}

// envTestGitHub names, in a test, a stand-in for GitHub, its API and its pages at
// one address, the only GitHub a test's control plane reaches (ADR 0098).
const envTestGitHub = "DOCKWELL_TEST_GITHUB"

// gitHub is where the control plane reaches GitHub: GitHub itself, unless this is a
// test, which reaches only the stand-in DOCKWELL_TEST_GITHUB names, on this
// machine, and with none an address that never resolves (RFC 2606).
func gitHub(getenv func(string) string, logger *slog.Logger) control.GitHubConfig {
	if !isSet(getenv(envTest)) {
		return control.GitHubConfig{}
	}
	base := getenv(envTestGitHub)
	if base == "" {
		return control.GitHubConfig{API: "http://github.invalid", Web: "http://github.invalid"}
	}
	logger.Info("this is a test, so the control plane reaches the stand-in for GitHub that "+envTestGitHub+" names, and not GitHub", "stand_in", base)
	return control.GitHubConfig{API: base, Web: base, Client: &http.Client{Timeout: 15 * time.Second}}
}

// envTestGitLab names, in a test, a stand-in for GitLab's API so tests never
// touch the network (ADR 0111).
const envTestGitLab = "DOCKWELL_TEST_GITLAB"

func gitLab(getenv func(string) string, logger *slog.Logger) control.GitLabConfig {
	if !isSet(getenv(envTest)) {
		return control.GitLabConfig{}
	}
	base := getenv(envTestGitLab)
	if base == "" {
		return control.GitLabConfig{Base: "http://gitlab.invalid"}
	}
	logger.Info("this is a test, so the control plane reaches the stand-in for GitLab that "+envTestGitLab+" names, and not GitLab", "stand_in", base)
	return control.GitLabConfig{Base: base, Client: &http.Client{Timeout: 15 * time.Second}}
}

// caClient reaches the CA certificates by DNS come from, trusting the roots in the
// PEM file roots names as well as the system's, where it names one.
func caClient(roots string) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	if roots != "" {
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if b, err := os.ReadFile(roots); err == nil { //nolint:gosec // the operator's own file, as for the panel's CA
			pool.AppendCertsFromPEM(b)
		}
		tr.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &http.Client{Transport: tr, Timeout: time.Minute}
}

// certificatePropagation waits for each challenge record on the zone's own
// nameservers, unless this is a test, whose CA reads its own DNS.
func certificatePropagation(getenv func(string) string) certificates.Waiter {
	if isSet(getenv(envTest)) {
		return nil
	}
	return certificates.Nameservers{}
}
