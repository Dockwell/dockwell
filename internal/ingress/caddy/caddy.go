// SPDX-License-Identifier: AGPL-3.0-only

// Package caddy runs a server's routes on Caddy, as an ingress.Proxy: a
// container on the server's own network, pinned by digest, managed through its
// admin API on a unix socket with JSON config. See
// docs/adr/0024-the-caddy-ingress-driver.md.
package caddy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/dockwell/dockwell/internal/agent/signin"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/resource"
)

// Name is the proxy's name, for people.
const Name = "Caddy"

// serverName is the HTTP server in Caddy's config that holds the routes that
// take a certificate, and httpServerName the one on the plain HTTP port alone,
// which holds those that don't and keeps the panel's rules. Caddy applies no
// automatic HTTPS to a server on that port alone, so what is on it asks for no
// certificate and redirects nowhere, and what isn't can't be reached over it.
const (
	serverName     = "dockwell"
	httpServerName = "dockwell_http"
	panelRouteID   = "dockwell.panel"
	closedRouteID  = "dockwell.closed"
	// panelPlainPrefix starts the IDs of the panel's rules on plain HTTP.
	panelPlainPrefix = panelRouteID + ".plain."
	// derivedPrefix starts the IDs of what the plain HTTP server gets from the
	// rest of the config, so it is made anew with every change.
	derivedPrefix = "dockwell.plain."
	plainClosedID = derivedPrefix + "closed"
	plainNoneID   = derivedPrefix + "none"
	// secureNoneID is the same for the HTTPS server, and is made anew with it.
	secureNoneID = derivedPrefix + "secure-none"
	// secureSpellingsID and plainSpellingsID refuse a request target an app could read
	// as another route's path, on a domain with a private route and another route,
	// ahead of all its routes (withSpellings).
	secureSpellingsID = derivedPrefix + "secure-spellings"
	plainSpellingsID  = derivedPrefix + "spellings"
	routesPath        = "/config/apps/http/servers/" + serverName + "/routes"
	// serversPath is every server, whose ETag covers them all, as one reload can
	// move a route from one to the other.
	serversPath = "/config/apps/http/servers"
	// startWait bounds waiting for Caddy to answer after it starts.
	startWait = 30 * time.Second
	// streamClose is how long a WebSocket, or anything else that upgraded,
	// lives on after a reload closes its config. Caddy's default closes
	// upgraded connections as the config reloads.
	streamClose = "24h"
	// stopGrace is how long what is in flight gets as Caddy stops, under the
	// 30 s Docker waits before it kills it (stopWait), so it ends cleanly. A
	// reload doesn't cut requests at this point, as they go on in the old
	// config until they end, which TestReloadsDropNothingOnRealCaddy holds.
	stopGrace = "25s"
	// tryDuration holds a request while its upstream refuses connections, as
	// a container's replacement starts, before it answers 502.
	tryDuration = "3s"
	tryInterval = "250ms"
	// adminWait bounds one call of the admin API. A Caddy that hangs, as under
	// docker pause, accepts a connection and never answers, and the agent holds
	// up every plan on this server while it waits. A reload of the most routes a
	// server may have takes a few seconds at worst, each naming the preset, as
	// measured on a busy machine (ADR 0030).
	adminWait = 15 * time.Second
)

// Paths are where the proxy finds its directories, on its side of the mounts.
// Boot is read-only to it, and the rest are its own.
type Paths struct {
	Data, Config, Run, Boot string
}

// adminListen is the admin API's address, on its socket. Caddy's default is TCP
// on the server's loopback, where any process on the server could load a config
// that serves every key it holds.
func adminListen(p Paths) string {
	return "unix/" + filepath.Join(p.Run, adminSocketName) + "|0600"
}

// AdminEnv tells Caddy the admin API's address in its environment, as well as in
// its config. A config that names no address, which an empty last config is,
// would otherwise put the admin API on Caddy's default.
func AdminEnv(p Paths) string { return "CADDY_ADMIN=" + adminListen(p) }

// Runtime is what runs the proxy process. Docker is the one the product uses;
// tests run the binary.
type Runtime interface {
	// Paths are the directories as the proxy sees them.
	Paths() Paths
	// Status says whether it exists and runs.
	Status(ctx context.Context) (ingress.Status, error)
	// Pull gets what it needs, if the server hasn't it.
	Pull(ctx context.Context) error
	// Run starts it, replacing any of an older version, and returns once it
	// is started. It reads config as its bootstrap.
	Run(ctx context.Context, config string) error
	// Abandon stops a proxy that failed to start, keeping what it left for
	// someone to read why.
	Abandon(ctx context.Context) error
	// Remove stops it gracefully and removes it.
	Remove(ctx context.Context) error
}

// Caddy is an ingress.Proxy on Caddy.
type Caddy struct {
	// Dir is the ingress's directory on the server. Its data, config and run
	// directories are the proxy's.
	Dir string
	// Runtime runs the process.
	Runtime Runtime
	// ACMEDirectory is the ACME CA's directory, and ACMERoots a PEM file of
	// roots to trust for it, on the server. Empty means Let's Encrypt.
	ACMEDirectory, ACMERoots string
	// ACMEAccounts keeps one sealed ACME account key per CA on disk so forced
	// HTTP-01 renewals reuse an account instead of registering a new one each time.
	ACMEAccounts ingress.ACMEAccountKeeper
	// HTTPPort and HTTPSPort are the public ports. Zero means 80 and 443.
	HTTPPort, HTTPSPort int
	// HTTPListen and HTTPSListen override the default wildcard listen addresses
	// (:80 and :443). Empty means wildcard, as production always uses.
	HTTPListen, HTTPSListen []string
	FleetHealthPort         int
	fleetPort               atomic.Int32

	challengeMu    sync.Mutex
	challengeTimer *time.Timer
	previewMu      sync.Mutex
	previewLast    ingress.PreviewTraffic
	previewActive  map[string]bool

	// AdminWait bounds one call of the admin API. Zero means adminWait.
	AdminWait time.Duration

	// issuerForTest replaces the issuer in tests that need a certificate and
	// no certificate authority.
	issuerForTest map[string]any
	// procNetTCP is where the server's connections are read. Empty means
	// /proc/net/tcp.
	procNetTCP string
	// adminUIDForTest replaces the user the admin socket must answer as, in
	// tests, which run Caddy as their own user.
	adminUIDForTest *int
	// startWaitForTest replaces startWait, for a test of what comes after it.
	startWaitForTest time.Duration
	// nowForTest overrides time.Now in certificate pin-pruning tests.
	nowForTest func() time.Time
	// lookupForTest overrides DNS resolution in upstream validation tests.
	lookupForTest netguard.LookupFunc

	once  sync.Once
	admin *http.Client

	logMu sync.Mutex
	log   logReader

	// acmeMu protects per-CA ACME account keys loaded from ACMEAccounts or kept in memory.
	acmeMu       sync.Mutex
	acmeAccounts map[string]*ecdsa.PrivateKey
	acmeLoaded   bool

	// good is the config last written to goodFile, so a config that hasn't
	// changed isn't written again each minute.
	goodMu sync.Mutex
	good   []byte
	// sawRead, set by a test, hears each read of the admin API and its size.
	sawRead func(path string, n int)
}

var _ ingress.Proxy = (*Caddy)(nil)

// Name is "Caddy".
func (*Caddy) Name() string { return Name }

func (c *Caddy) dataDir() string   { return filepath.Join(c.Dir, "data") }
func (c *Caddy) configDir() string { return filepath.Join(c.Dir, "config") }
func (c *Caddy) runDir() string    { return filepath.Join(c.Dir, "run") }
func (c *Caddy) bootDir() string   { return filepath.Join(c.Dir, bootDirName) }

// PanelSocket is where the panel listens for what Caddy sends it, on the
// server's side, under dir.
func PanelSocket(dir string) string { return filepath.Join(dir, "run", panelSocketName) }

// SignInSocket is where the agent answers whether a visitor has signed in, for a
// Caddy in dir, as the panel's socket is (ADR 0087).
func SignInSocket(dir string) string { return filepath.Join(dir, "run", signInSocketName) }

// SignInDial is where Caddy asks it, as Caddy sees the run directory.
func (c *Caddy) SignInDial() string {
	return "unix/" + filepath.Join(c.Runtime.Paths().Run, signInSocketName)
}

const (
	adminSocketName = "admin.sock"
	panelSocketName = "panel.sock"
	// signInSocketName is the agent's sign-in socket's, beside it.
	signInSocketName = "signin.sock"
	// bootDirName is what Caddy reads as it starts, which is root's: its
	// container mounts it read-only (ADR 0024).
	bootDirName = "boot"
)

func (c *Caddy) client() *http.Client {
	c.once.Do(func() {
		socket := filepath.Join(c.runDir(), adminSocketName)
		c.admin = &http.Client{Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				conn, err := d.DialContext(ctx, "unix", socket)
				if err != nil {
					return nil, err
				}
				if err := c.answersAsProxy(conn, socket); err != nil {
					_ = conn.Close()
					return nil, err
				}
				return conn, nil
			},
			MaxIdleConns: 1, IdleConnTimeout: 5 * time.Second,
		}}
	})
	return c.admin
}

// answersAsProxy checks that what answers on the admin socket is a process of
// Caddy's user. The socket is in Caddy's run directory, which is Caddy's to
// write, and connect follows a link, so a compromised Caddy could leave one there
// to any unix socket on the server, such as Docker's, and have root send it
// requests. The kernel's word on who is at the other end of the connection is
// what no link changes.
func (c *Caddy) answersAsProxy(conn net.Conn, socket string) error {
	want, _, _ := proxyUser()
	if c.adminUIDForTest != nil {
		want = *c.adminUIDForTest
	}
	unix, ok := conn.(*net.UnixConn)
	if !ok {
		return fmt.Errorf("the admin socket at %s isn't a unix socket", socket)
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return fmt.Errorf("can't tell who answers on the admin socket at %s: %w", socket, err)
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return fmt.Errorf("can't tell who answers on the admin socket at %s: %w", socket, err)
	}
	if credErr != nil {
		return fmt.Errorf("can't tell who answers on the admin socket at %s: %w", socket, credErr)
	}
	if int(cred.Uid) != want {
		return &notCaddyError{socket: socket, uid: int(cred.Uid), want: want}
	}
	return nil
}

// notCaddyError is something other than Caddy's user answering on the admin socket.
// It reads as Caddy being down, as the agent won't use what answers, and it says so
// itself, as "start it" would be wrong of a Caddy that's running.
type notCaddyError struct {
	socket    string
	uid, want int
}

func (e *notCaddyError) Error() string {
	return fmt.Sprintf("the admin socket at %s answers as uid %d, not as Caddy's user, %d, so the agent doesn't use it, and treats Caddy as down: something other than Caddy left what stands there, such as a link to another socket. Remove it, restart Caddy with docker restart %s, and look at what else is in that directory",
		e.socket, e.uid, e.want, ingress.ContainerName)
}

// answeredByAnother reports the admin socket answering as someone else.
func answeredByAnother(err error) bool {
	var stranger *notCaddyError
	return errors.As(err, &stranger)
}

// errDown is Caddy's admin API not answering, as it isn't running.
var errDown = errors.New("caddy isn't answering")

// call makes a request of Caddy's admin API, and returns its body and ETag.
func (c *Caddy) call(ctx context.Context, method, path string, body []byte, header http.Header) ([]byte, string, error) {
	// Capture the outgoing generation while the manager still holds
	// its mutation lock. All Caddy configuration writes pass here.
	if method != http.MethodGet && (strings.HasPrefix(path, "/config/") || path == "/load") {
		c.beforePreviewReload(ctx)
	}
	wait := c.AdminWait
	if wait == 0 {
		wait = adminWait
	}
	bounded, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(bounded, method, "http://dockwell"+path, bytes.NewReader(body))
	if err != nil {
		return nil, "", err
	}
	for k, v := range header {
		req.Header[k] = v
	}
	if body != nil && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", fmt.Errorf("%w: %w", errDown, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, maxConfigFile))
	if c.sawRead != nil && method == http.MethodGet {
		c.sawRead(path, len(b))
	}
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", fmt.Errorf("%w: %w", errDown, err)
	}
	if res.StatusCode >= 300 {
		return nil, "", &adminError{Status: res.StatusCode, Message: errorOf(b)}
	}
	return b, res.Header.Get("Etag"), nil
}

// callAtMost reads what the admin API answers a GET with, at most limit bytes
// of it: more is an error, never a part read as the whole.
func (c *Caddy) callAtMost(ctx context.Context, method, path string, limit int64) ([]byte, string, error) {
	wait := c.AdminWait
	if wait == 0 {
		wait = adminWait
	}
	bounded, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	req, err := http.NewRequestWithContext(bounded, method, "http://dockwell"+path, http.NoBody)
	if err != nil {
		return nil, "", err
	}
	res, err := c.client().Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", fmt.Errorf("%w: %w", errDown, err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if c.sawRead != nil {
		c.sawRead(path, len(b))
	}
	switch {
	case err != nil:
		return nil, "", fmt.Errorf("%w: %w", errDown, err)
	case res.StatusCode >= 300:
		return nil, "", &adminError{Status: res.StatusCode, Message: errorOf(b)}
	case int64(len(b)) > limit:
		return nil, "", fmt.Errorf("caddy's %s is past %d bytes, more than Dockwell writes there", path, limit)
	}
	return b, res.Header.Get("Etag"), nil
}

// adminError is Caddy refusing a request, with its own reason.
type adminError struct {
	Status  int
	Message string
}

func (e *adminError) Error() string { return e.Message }

func errorOf(b []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error != "" {
		return e.Error
	}
	return strings.TrimSpace(string(b))
}

// matcher, upstream and handler are the parts of a route's JSON that Dockwell
// writes. Each is built from typed values, never from strings put together,
// so what a route's spec holds can't become config.
type matcher struct {
	Host []string `json:"host,omitempty"`
	Path []string `json:"path,omitempty"`
	// Protocol is "http" on a route that takes no certificate, which is both what
	// marks it and a second lock: it can't answer over TLS.
	Protocol string `json:"protocol,omitempty"`
	// RemoteIP is who a route that takes no certificate answers, by the peer on the
	// connection, whatever it says of itself.
	RemoteIP *remoteIP `json:"remote_ip,omitempty"`
	// Header holds what a request must carry, in what a route believes of it.
	Header map[string][]string `json:"header,omitempty"`
	// VarsRegexp holds what a placeholder must look like, in the same. It looks at
	// what the placeholder gives, as header_regexp passes if any one line of a header
	// matches, and the placeholder joins them all.
	VarsRegexp map[string]pattern `json:"vars_regexp,omitempty"`
	// ClientIP is the client Caddy found through a proxy the server trusts, which a
	// private route's list holds a request from a proxy it names to (ADR 0087).
	ClientIP *remoteIP `json:"client_ip,omitempty"`
	// Not holds what a request must match none of.
	Not []matcher `json:"not,omitempty"`
	// PathRegexp is what a private path's route also takes: the path's other
	// spellings, which an app may read as the path (privateVariants).
	PathRegexp *pattern `json:"path_regexp,omitempty"`
	// HeaderRegexp holds what a header must look like: Basic credentials of one of
	// a private route's users (nameCheckOf).
	HeaderRegexp map[string]pattern `json:"header_regexp,omitempty"`
}

type remoteIP struct {
	Ranges []string `json:"ranges"`
}

type upstream struct {
	Dial string `json:"dial"`
}

type loadBalancing struct {
	// Fleet routes pick and retry replicas (ADR 0120). The visitor checks on the
	// agent socket retry failed dials.
	SelectionPolicy *selectionPolicy `json:"selection_policy,omitempty"`
	Retries         int              `json:"retries,omitempty"`
	TryDuration     string           `json:"try_duration,omitempty"`
	TryInterval     string           `json:"try_interval,omitempty"`
	RetryMatch      []methodMatch    `json:"retry_match,omitempty"`
}

// selectionPolicy is how Caddy picks an upstream: least_conn, or cookie, which
// sends a visitor back to the one that served them, falling back to least_conn.
type selectionPolicy struct {
	Policy   string           `json:"policy"`
	Name     string           `json:"name,omitempty"`
	Fallback *selectionPolicy `json:"fallback,omitempty"`
}

// methodMatch matches a request by its method.
type methodMatch struct {
	Method []string `json:"method"`
}

// healthChecks are a fleet route's: an upstream that fails a request is passed over
// for a while, between the agent's own probes (ADR 0120).
type healthChecks struct {
	Passive *passiveHealth     `json:"passive,omitempty"`
	Active  *activeFleetHealth `json:"active,omitempty"`
}

type passiveHealth struct {
	FailDuration    string `json:"fail_duration"`
	MaxFails        int    `json:"max_fails"`
	UnhealthyStatus []int  `json:"unhealthy_status,omitempty"`
}

// fleetPassive is a fleet route's passive check: an upstream that fails three
// requests within countFor, by a transport error or a gateway's answer (502, 503 or
// 504), is passed over for the rest of it. An app's own 500s are the app's, and
// count for nothing. The agent reads the counts and passes a failing upstream over
// for longer, growing while it fails, and turns this off for a route whose every
// upstream is failing, so it never leaves a route nothing (ADR 0120).
func fleetPassive() *healthChecks {
	return &healthChecks{Passive: &passiveHealth{FailDuration: countFor, MaxFails: failsOut, UnhealthyStatus: []int{502, 503, 504}}}
}

// A fleet route's balancing (ADR 0120).
const (
	// stickyCookie names the cookie a sticky route sends a visitor back by.
	stickyCookie = "dockwell_replica"
	// countFor is how long Caddy counts an upstream's failure, and failsOut how many
	// in that time pass it over; the agent looks more often than that.
	countFor = "3s"
	failsOut = 3
	// fleetDial bounds a fleet route's dial, under tryDuration, so a replica that
	// doesn't answer leaves time for another (ADR 0120).
	fleetDial = "1s"
)

// retried are the methods a fleet route sends once more, to another replica, when
// one fails: those safe to send twice, which carry no body to send again.
var retried = []string{http.MethodGet, http.MethodHead, http.MethodOptions}

// balancing is a fleet route's load balancing.
func balancing(b *ingress.Balance) *loadBalancing {
	policy := &selectionPolicy{Policy: "least_conn"}
	if b.Sticky {
		policy = &selectionPolicy{Policy: "cookie", Name: stickyCookie, Fallback: &selectionPolicy{Policy: "least_conn"}}
	}
	retries := 1
	if b.HealthURI != "" {
		retries = 3
	}
	return &loadBalancing{SelectionPolicy: policy, Retries: retries, TryDuration: tryDuration, TryInterval: tryInterval, RetryMatch: []methodMatch{{Method: retried}}}
}

type transport struct {
	Protocol              string     `json:"protocol"`
	Versions              []string   `json:"versions,omitempty"`
	KeepAlive             *keepAlive `json:"keep_alive,omitempty"`
	DialTimeout           string     `json:"dial_timeout,omitempty"`
	ResponseHeaderTimeout string     `json:"response_header_timeout,omitempty"`
}

// keepAlive is how long Caddy keeps a connection to an upstream it isn't using.
type keepAlive struct {
	Enabled         *bool  `json:"enabled,omitempty"`
	IdleConnTimeout string `json:"idle_timeout,omitempty"`
	MaxIdlePerHost  int    `json:"max_idle_conns_per_host,omitempty"`
}

// upstreamIdle is how long Caddy keeps a connection to an upstream with no request
// on it. A drain counts connections, so that is how long one takes to read as clear
// once nothing is on its way there. It costs an app a new connection after that
// long with no requests, over the server's own bridge.
const upstreamIdle = "2s"

// upstreamTransport is how a route reaches its upstream.
func upstreamTransport() *transport {
	return &transport{Protocol: "http", KeepAlive: &keepAlive{IdleConnTimeout: upstreamIdle}}
}

// fleetTransport is how a fleet route reaches its replicas: as any route, with a
// dial bounded so one that doesn't answer leaves time to try another.
func fleetTransport() *transport {
	t := upstreamTransport()
	t.DialTimeout = fleetDial
	return t
}

type handler struct {
	Handler          string         `json:"handler"`
	StatusCode       int            `json:"status_code,omitempty"`
	Body             string         `json:"body,omitempty"`
	Upstreams        []upstream     `json:"upstreams,omitempty"`
	FlushInterval    int            `json:"flush_interval,omitempty"`
	StreamCloseDelay string         `json:"stream_close_delay,omitempty"`
	LoadBalancing    *loadBalancing `json:"load_balancing,omitempty"`
	HealthChecks     *healthChecks  `json:"health_checks,omitempty"`
	Transport        *transport     `json:"transport,omitempty"`
	Headers          *headers       `json:"headers,omitempty"`
	// StripPathPrefix is a rewrite's, as a path route's redirect strips its own path
	// before what follows it goes after where it sends.
	StripPathPrefix string `json:"strip_path_prefix,omitempty"`
	// Routes are a subroute's: what a route believes of its request, or whom a
	// private route keeps out.
	Routes []beliefRoute `json:"routes,omitempty"`
	// Providers are the authentication handler's: who signs in to a private route.
	Providers *providers `json:"providers,omitempty"`
	// Rewrite and HandleResponse are the step that asks a route's agent whether a
	// visitor has signed in (signInAsk): what it asks, and what a 2xx answer does.
	Rewrite        *rewrite          `json:"rewrite,omitempty"`
	HandleResponse []responseHandler `json:"handle_response,omitempty"`
	// Request is a headers handler's: what it changes of the request (unclaimed).
	Request *headerOps `json:"request,omitempty"`
	// Key and Value are a log_append's: what it adds to a request's access log
	// line (upstreamStep).
	Key   string `json:"key,omitempty"`
	Value string `json:"value,omitempty"`
}

// rewrite is what a reverse_proxy asks its upstream in place of the request.
type rewrite struct {
	Method string `json:"method"`
	URI    string `json:"uri"`
}

// responseHandler is what a reverse_proxy does with an answer that matches, in
// place of sending it back.
type responseHandler struct {
	Match  *responseMatch `json:"match,omitempty"`
	Routes []beliefRoute  `json:"routes"`
}

// responseMatch matches an answer by its status: 2 is any 2xx.
type responseMatch struct {
	StatusCode []int `json:"status_code"`
}

// providers, httpBasic, account and hashAlgo are Caddy's authentication handler,
// with HTTP Basic: each user's name and bcrypt hash, the domain as the realm, and a
// cache of what it checked, as each check costs a bcrypt (ADR 0087).
type providers struct {
	HTTPBasic *httpBasic `json:"http_basic,omitempty"`
}

type httpBasic struct {
	Accounts  []account `json:"accounts"`
	Hash      *hashAlgo `json:"hash"`
	HashCache *struct{} `json:"hash_cache,omitempty"`
	Realm     string    `json:"realm"`
}

type account struct {
	Username string `json:"username"`
	Password string `json:"password"`
}

type hashAlgo struct {
	Algorithm string `json:"algorithm"`
}

// beliefRoute is one step of what a route believes. It sets request variables, and
// its route's reverse_proxy reads those, so which peer is believed is the route's
// own, though what Caddy trusts is per server.
type beliefRoute struct {
	Match  []matcher        `json:"match,omitempty"`
	Handle []map[string]any `json:"handle"`
}

// headers changes what a handler sends upstream, and what goes back, or, for a
// static_response, is the headers it answers with: a redirect's Location, and how
// long a permanent one is kept (ADR 0070).
type headers struct {
	Request      *headerOps `json:"request,omitempty"`
	Response     *headerOps `json:"response,omitempty"`
	Location     []string   `json:"Location,omitempty"`
	CacheControl []string   `json:"Cache-Control,omitempty"`
}

type headerOps struct {
	Set     map[string][]string      `json:"set,omitempty"`
	Add     map[string][]string      `json:"add,omitempty"`
	Delete  []string                 `json:"delete,omitempty"`
	Replace map[string][]replacement `json:"replace,omitempty"`
}

// replacement changes what in a header matches SearchRegexp to Replace.
type replacement struct {
	SearchRegexp string `json:"search_regexp"`
	Replace      string `json:"replace"`
}

// forgeableHeaders say where a request came from, and only Caddy knows, so none
// of what a client sends in them reaches a service. Caddy already overwrites
// X-Forwarded-For, with no trusted_proxies. An app moved from another proxy
// often trusts one of these for per-address limits and allowlists, so a forged
// one is a way around them.
// PHP apps often read Client-Ip.
var forgeableHeaders = []string{
	"Forwarded", "Forwarded-For", "X-Client-Ip", "X-Cluster-Client-Ip", "X-Originating-Ip", "X-Remote-Ip", "X-Remote-Addr",
	"True-Client-Ip", "Cf-Connecting-Ip", "Cf-Connecting-Ipv6", "Fastly-Client-Ip", "Ali-Cdn-Real-Ip", "Proxy-Client-Ip", "Wl-Proxy-Client-Ip",
	"X-Envoy-External-Address", "X-Original-Forwarded-For", "Client-Ip", "X-Proxyuser-Ip",
}

// claimsOfTheRequest say how a request reached the server, by what name or at
// what path, and frameworks read them to build links, decide what's secure, and
// route. X-Original-Url and X-Rewrite-Url come from IIS, and Symfony took them for
// the path until CVE-2018-14773, past what a proxy in front allows, as its older
// versions still do. Tornado reads X-Scheme ahead of X-Forwarded-Proto. Nothing says
// only a proxy wrote them, so a route writes X-Forwarded-Host and X-Forwarded-Proto
// itself, and these don't reach a service at all.
var claimsOfTheRequest = []string{
	"X-Forwarded-Port", "X-Forwarded-Server", "X-Forwarded-Ssl", "X-Forwarded-Scheme", "X-Url-Scheme", "Front-End-Https", "X-Original-Host", "X-Host",
	"X-Forwarded-Protocol", "X-Forwarded-Prefix", "X-Forwarded-Uri", "X-Original-Url", "X-Rewrite-Url", "X-Scheme",
}

// stripped is every header a route takes out of a request.
func stripped() []string { return slices.Concat(forgeableHeaders, claimsOfTheRequest) }

// What configs from before these lists grew strip, which read as Dockwell's own, so
// an upgrade isn't drift, and the next change on a server writes the whole lists
// over them: strippedFirst from before claimsOfTheRequest, strippedSecond from before
// Client-Ip and the rest after it, and strippedThird from before X-Scheme.
var (
	strippedFirst = []string{
		"Forwarded", "Forwarded-For", "X-Client-Ip", "X-Cluster-Client-Ip", "X-Originating-Ip", "X-Remote-Ip", "X-Remote-Addr",
		"True-Client-Ip", "Cf-Connecting-Ip", "Cf-Connecting-Ipv6", "Fastly-Client-Ip", "Ali-Cdn-Real-Ip", "Proxy-Client-Ip", "Wl-Proxy-Client-Ip",
		"X-Envoy-External-Address", "X-Original-Forwarded-For",
	}
	strippedSecond = slices.Concat(strippedFirst, []string{
		"X-Forwarded-Port", "X-Forwarded-Server", "X-Forwarded-Ssl", "X-Forwarded-Scheme", "X-Url-Scheme", "Front-End-Https", "X-Original-Host", "X-Host",
	})
	strippedThird = slices.DeleteFunc(stripped(), func(h string) bool { return h == "X-Scheme" })
)

// strippingOnly is h as a config that strips only names has it.
func strippingOnly(h *headers, names []string) *headers {
	h.Request.Delete = names
	return h
}

// Caddy's placeholders for where a request came from and how: the peer on the
// connection, the client Caddy found through a proxy it trusts, which is the peer
// unless that proxy said otherwise, what Cloudflare says connected to it, and what
// a route's own steps decided of these.
const (
	peerAddress    = "{http.request.remote.host}"
	resolvedClient = "{http.vars.client_ip}"
	edgeClient     = "{http.request.header.Cf-Connecting-Ip}"
	realScheme     = "{http.request.scheme}"
	requestHost    = "{http.request.hostport}"
	clientVar      = "dockwell_client"
	schemeVar      = "dockwell_scheme"
)

// clientAddress is what a route sends upstream of where a request came from, on a
// server that trusts no proxy: X-Real-IP is the client's real address, so an app
// moved from OpenResty keeps working, and what else a client might claim is gone.
// Caddy overwrites X-Forwarded-For and its like itself.
func clientAddress() *headers {
	return &headers{Request: &headerOps{
		Set:    map[string][]string{"X-Real-Ip": {peerAddress}},
		Delete: stripped(),
	}}
}

// olderClientAddress is clientAddress as a config from before claimsOfTheRequest
// has it, which reads as Dockwell's own, so an upgrade isn't drift.
func olderClientAddress() *headers { return strippingOnly(clientAddress(), strippedFirst) }

// distrustingAddress is clientAddress on a server where another route trusts a
// proxy. Caddy decides what it trusts per server, so it would keep that proxy's
// forwarded headers for this route too, and this writes them over.
func distrustingAddress() *headers {
	return &headers{Request: &headerOps{
		Set: map[string][]string{
			"X-Real-Ip": {peerAddress}, "X-Forwarded-For": {peerAddress},
			"X-Forwarded-Proto": {realScheme}, "X-Forwarded-Host": {requestHost},
		},
		Delete: stripped(),
	}}
}

// believingAddress is what a route that names a proxy sends, from what its own
// steps decided (beliefOf). A service reads one address, not a list a client may
// have written the start of. A proxy passes on what a visitor writes in
// X-Forwarded-Host, and an app builds links from it, so ownName writes over that.
func believingAddress() *headers {
	client, scheme := "{http.vars."+clientVar+"}", "{http.vars."+schemeVar+"}"
	return &headers{Request: &headerOps{
		Set: map[string][]string{
			"X-Real-Ip": {client}, "X-Forwarded-For": {client},
			"X-Forwarded-Proto": {scheme}, "X-Forwarded-Host": {requestHost},
		},
		Delete: stripped(),
	}}
}

// ownName has a route tell a service its own domain, in Host and X-Forwarded-Host.
// Caddy matches a route on the name before the last colon of Host and lets the rest
// through, so Host: app.example.net:1,evil.example.org reaches the route, and
// frameworks take the last of a list, and build a reset link from it. A port a proxy
// in front keeps in Host goes with that.
func ownName(h *headers, domain string) *headers {
	h.Request.Set["Host"] = []string{domain}
	h.Request.Set["X-Forwarded-Host"] = []string{domain}
	return h
}

// addressShape is what CF-Connecting-IP must look like to reach a service as its
// client's address. Anyone with a Worker on Cloudflare can write that header, so a
// list, nothing at all, or text an app might print goes no further. It's the shape
// of an address, not a check of one: Caddy compiles this for every route that names
// the preset, and an exact pattern costs more than three times the memory there. So
// 999.1.1.1 gets through, and an app that parses it refuses it. Every address that
// netip writes matches, as a real one that didn't would read as Cloudflare's own.
const addressShape = `^(?:[0-9]{1,3}(?:\.[0-9]{1,3}){3}|[0-9A-Fa-f]{0,4}(?::{1,2}[0-9A-Fa-f]{1,4}){1,7}:{0,2}|[0-9A-Fa-f]{0,4}::)$`

// pattern is what Caddy's vars_regexp matcher takes for a placeholder.
type pattern struct {
	Pattern string `json:"pattern"`
}

// beliefOf is what a route that names a proxy believes of a request: the peer on
// the connection and the scheme it came over, unless the peer is one it named. Only
// that route's own list counts, though Caddy finds {http.vars.client_ip} by what any
// route on the server names.
//
//   - From a range it named, the client is the first address from the right of
//     X-Forwarded-For that no route on the server names.
//   - From Cloudflare's, the client is CF-Connecting-IP if it has the shape of an
//     address, and otherwise the peer. X-Forwarded-For isn't read: those ranges are
//     shared by all its customers, and a Worker's request comes from one with
//     whatever X-Forwarded-For its author wrote (ADR 0030).
//   - From either, https is taken at its word, and nothing else is: a visitor can't
//     put anything else in front of an app through it.
func beliefOf(named, edge []string) handler {
	steps := []beliefRoute{{Handle: []map[string]any{{"handler": "vars", clientVar: peerAddress, schemeVar: realScheme}}}}
	if len(named) > 0 {
		steps = append(steps, beliefRoute{
			Match:  []matcher{{RemoteIP: &remoteIP{Ranges: named}}},
			Handle: []map[string]any{{"handler": "vars", clientVar: resolvedClient}},
		})
	}
	if len(edge) > 0 {
		steps = append(steps, beliefRoute{
			Match:  []matcher{{RemoteIP: &remoteIP{Ranges: edge}, VarsRegexp: map[string]pattern{edgeClient: {Pattern: addressShape}}}},
			Handle: []map[string]any{{"handler": "vars", clientVar: edgeClient}},
		})
	}
	steps = append(steps, beliefRoute{
		Match:  []matcher{{RemoteIP: &remoteIP{Ranges: slices.Concat(named, edge)}, Header: map[string][]string{"X-Forwarded-Proto": {"https"}}}},
		Handle: []map[string]any{{"handler": "vars", schemeVar: "https"}},
	})
	return handler{Handler: "subroute", Routes: steps}
}

// readBelief finds what ranges a route's steps believe, or nothing for a route that
// has none. routeJSON writes it back to see they're what it would write.
func readBelief(h handler) (named, edge []string) {
	for _, step := range h.Routes {
		if len(step.Match) != 1 || step.Match[0].RemoteIP == nil || len(step.Handle) != 1 {
			continue
		}
		switch step.Handle[0][clientVar] {
		case resolvedClient:
			named = step.Match[0].RemoteIP.Ranges
		case edgeClient:
			edge = step.Match[0].RemoteIP.Ranges
		}
	}
	return named, edge
}

// thisServer is who a route with no certificate answers if it names no proxy, as a
// tunnel on the server's own network. A blanket rule for private addresses would let
// in a whole network, as servers often sit on one, so a bridge's range is named in
// trusted_proxies instead.
var thisServer = []string{"127.0.0.0/8", "::1/128"}

// reachOf is who a route with no certificate answers, by the peer on the connection,
// or nil for anyone. Anyone else falls through to what a name with no route gets, so
// it can't tell the route is there.
func reachOf(r ingress.Route) *remoteIP {
	switch {
	case r.PlainForAnyone:
		return nil
	case len(r.TrustedProxies)+len(r.EdgeProxies) > 0:
		return &remoteIP{Ranges: slices.Concat(r.TrustedProxies, r.EdgeProxies)}
	}
	return &remoteIP{Ranges: thisServer}
}

type route struct {
	ID       string    `json:"@id,omitempty"`
	Match    []matcher `json:"match,omitempty"`
	Handle   []handler `json:"handle,omitempty"`
	Terminal bool      `json:"terminal,omitempty"`
}

// routeJSON is a route as Dockwell writes it. A path covers itself and what is
// under it, and nothing that only starts the same: /api isn't /apis.
func routeJSON(r ingress.Route) route {
	return routeWithAgentRetries(r, true)
}

func routeWithAgentRetries(r ingress.Route, retry bool) route {
	m := matcher{Host: []string{r.Domain}}
	if r.Path != "" {
		m.Path = []string{r.Path, r.Path + "/*"}
	}
	if r.Plain {
		m.Protocol = plainProtocol
		m.RemoteIP = reachOf(r)
	}
	if r.Redirect != nil {
		var handle []handler
		if len(r.TrustedProxies)+len(r.EdgeProxies) > 0 {
			handle = append(handle, beliefOf(r.TrustedProxies, r.EdgeProxies))
		}
		// A path route strips its own path, so what follows it goes after where it sends.
		if r.Path != "" && !r.Redirect.DropPath && !r.Redirect.KeepPrefix {
			handle = append(handle, handler{Handler: "rewrite", StripPathPrefix: r.Path})
		}
		handle = append(handle, redirectHandler(r.Redirect))
		return route{ID: r.ID, Match: []matcher{m}, Terminal: true, Handle: handle}
	}
	ups := make([]upstream, 0, len(r.Upstreams)+len(r.Remote))
	for _, u := range append(slices.Clone(r.Upstreams), r.Remote...) {
		ups = append(ups, upstream{Dial: u})
	}
	h := handler{
		Handler: "reverse_proxy", Upstreams: ups, FlushInterval: -1, StreamCloseDelay: streamClose,
		LoadBalancing: &loadBalancing{TryDuration: tryDuration, TryInterval: tryInterval},
		Transport:     upstreamTransport(),
		Headers:       ownName(clientAddress(), r.Domain),
	}
	if r.Balance != nil {
		h.LoadBalancing = balancing(r.Balance)
		if !r.Balance.NoPassive {
			h.HealthChecks = fleetPassive()
		}
		h.Transport = fleetTransport()
		if r.Balance.HealthURI != "" {
			h.HealthChecks = fleetChecks(r.Balance.HealthDial, r.Balance.HealthURI)
			h.Transport = directFleetTransport()
		}
	}
	var handle []handler
	if believes(r) {
		h.Headers = ownName(believingAddress(), r.Domain)
		handle = append(handle, beliefOf(r.TrustedProxies, r.EdgeProxies))
	}
	if r.RateLimit != nil && r.RateLimit.Dial != "" && r.RateLimit.RequestsPerMinute > 0 {
		handle = append(handle, rateLimitAsk(r, retry))
	}
	if len(r.Allow) > 0 {
		handle = append(handle, gateOf(r))
	}
	switch {
	case r.SignIn != "" && len(r.Users) > 0:
		handle = append(handle, unclaimed(), passwordOrSignIn(r, retry))
	case r.SignIn != "":
		handle = append(handle, unclaimed(), signInGate(r, retry))
	case len(r.Users) > 0:
		handle = append(handle, nameCheckOf(r), signInOf(r))
	}
	h.Headers = guarded(h.Headers, r)
	match := []matcher{m}
	if r.Path != "" && keepsOut(r) {
		variant := m
		variant.Path, variant.PathRegexp = nil, &pattern{Pattern: privateVariants(r.Path)}
		match = append(match, variant)
	}
	handle = append(handle, h)
	if r.Preview && r.Waker != "" {
		handle = append([]handler{wakeHandler(r.Waker, r.Domain)}, handle...)
	}
	if r.Paused {
		// Its answer comes ahead of the upstream so requests don't hang on a frozen
		// container; the steps after it stay so reading the route back still knows
		// where it sends, and unpausing restores it with no route drift.
		handle = append([]handler{pausedHandler()}, handle...)
	}
	if r.Held {
		// Its answer comes first, and ends the request, so nothing goes on; the steps
		// after it stay, so reading the route back reads where it sends. With a setup
		// link, the route's agent answers in its place, and lets through the browser
		// that came with its key (ADR 0105).
		first := heldHandler()
		if r.Setup != "" {
			first = setupAsk(r, retry)
		}
		handle = append([]handler{first}, handle...)
	}
	return route{ID: r.ID, Match: match, Terminal: true, Handle: handle}
}

// keepsOut reports a route with a list, users or sign-in.
func keepsOut(r ingress.Route) bool { return len(r.Allow)+len(r.Users) > 0 || r.SignIn != "" }

// privateVariants matches a private path's other spellings, decoded, in any case: the
// path with a ";" or "\\" after it, or with nothing after it but spaces, control
// characters or dots. A path matcher sees none of them as the path, so they would
// fall to a public route above it, and Tomcat, Jetty and Undertow take ";x" off, as
// Windows servers take off trailing dots and spaces (#606's review, H2). Something
// that only starts the same, such as /admin2 or /admin.php, is another path.
func privateVariants(path string) string {
	return `(?i)^` + regexp.QuoteMeta(path) + `(?:$|[/;\\]|[\x00-\x20.]+$)`
}

// believes reports a route that names a proxy, whose steps decide what it believes
// of a request (beliefOf).
func believes(r ingress.Route) bool { return len(r.TrustedProxies)+len(r.EdgeProxies) > 0 }

// refused is what a private route answers someone off its list: 403, and nothing
// else, so it says nothing of what's behind it.
var refused = []map[string]any{{"handler": "static_response", "status_code": "403"}}

// nameCheckOf answers 401 to Basic credentials that don't name one of a private
// route's users, and to none, as the authentication handler would, but before it.
// Caddy checks a name it doesn't know against a fake hash of its own, at cost 14,
// sixteen times the cost of a wrong password here, so a stranger's made-up names
// would cost the server most (#606's review, M1).
func nameCheckOf(r ingress.Route) handler {
	names := make([]matcher, len(r.Users))
	for i, u := range r.Users {
		names[i] = matcher{HeaderRegexp: map[string]pattern{"Authorization": {Pattern: basicNamePattern(u.Name)}}}
	}
	ask := []map[string]any{{
		"handler": "static_response", "status_code": "401",
		"headers": map[string][]string{"Www-Authenticate": {`Basic realm="` + r.Domain + `"`}},
	}}
	return handler{Handler: "subroute", Routes: []beliefRoute{{Match: []matcher{{Not: names}}, Handle: ask}}}
}

// basicNamePattern matches Basic credentials whose name is name, whatever the
// password: base64 of "name:", as far as the password leaves it fixed, and the
// characters a password can follow it with. It pins every bit of "name:", so it
// matches no other name. The scheme's word may be in any case, as Go reads it.
func basicNamePattern(name string) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	s := name + ":"
	whole := len(s) / 3 * 3
	fixed := base64.StdEncoding.EncodeToString([]byte(s[:whole]))
	var then string
	switch rest := s[whole:]; len(rest) {
	case 1:
		// Its top six bits, then its last two with the password's first four.
		fixed += string(alphabet[rest[0]>>2])
		at := int(rest[0]&3) << 4
		then = "[" + alphabet[at:at+16] + "]"
	case 2:
		fixed += string(alphabet[rest[0]>>2]) + string(alphabet[(rest[0]&3)<<4|rest[1]>>4])
		at := int(rest[1]&15) << 2
		then = "[" + alphabet[at:at+4] + "]"
	}
	return `^(?i:basic) ` + regexp.QuoteMeta(fixed) + then
}

// gateOf keeps out whoever isn't on a private route's list, by the client the route
// believes (ADR 0087). With no proxy named, that's the peer on the connection. From
// a proxy it names, it's the client Caddy found behind it, which is what beliefOf
// believes; from anyone else, the peer. Nothing reads X-Forwarded-For on its own.
func gateOf(r ingress.Route) handler {
	allow := &remoteIP{Ranges: r.Allow}
	if len(r.TrustedProxies) == 0 {
		return handler{Handler: "subroute", Routes: []beliefRoute{
			{Match: []matcher{{Not: []matcher{{RemoteIP: allow}}}}, Handle: refused},
		}}
	}
	named := &remoteIP{Ranges: r.TrustedProxies}
	return handler{Handler: "subroute", Routes: []beliefRoute{
		{Match: []matcher{{RemoteIP: named, Not: []matcher{{ClientIP: allow}}}}, Handle: refused},
		{Match: []matcher{{Not: []matcher{{RemoteIP: named}, {RemoteIP: allow}}}}, Handle: refused},
	}}
}

// gateStatus is what a subroute that answers a request itself answers with: "403"
// for a list's gate, "401" for the check of users' names, or "" for one that
// doesn't, as what a route believes doesn't.
func gateStatus(h handler) string {
	for _, r := range h.Routes {
		for _, m := range r.Handle {
			if m["handler"] == "static_response" {
				status, _ := m["status_code"].(string)
				return status
			}
		}
	}
	return ""
}

// readGate reads a gate's list: what the first of its steps lets through.
func readGate(h handler) []string {
	if len(h.Routes) == 0 || len(h.Routes[0].Match) != 1 || len(h.Routes[0].Match[0].Not) == 0 {
		return nil
	}
	not := h.Routes[0].Match[0].Not
	last := not[len(not)-1]
	switch {
	case last.ClientIP != nil:
		return last.ClientIP.Ranges
	case last.RemoteIP != nil:
		return last.RemoteIP.Ranges
	}
	return nil
}

// signInOf asks for a private route's users' names and passwords, with the domain
// as the realm, so a browser keeps them apart from another domain's.
func signInOf(r ingress.Route) handler {
	accounts := make([]account, len(r.Users))
	for i, u := range r.Users {
		accounts[i] = account{Username: u.Name, Password: u.Hash}
	}
	return handler{Handler: "authentication", Providers: &providers{HTTPBasic: &httpBasic{
		Accounts: accounts, Hash: &hashAlgo{Algorithm: "bcrypt"}, HashCache: &struct{}{}, Realm: r.Domain,
	}}}
}

// readUsers reads who signs in, from signInOf's handler.
func readUsers(h handler) []ingress.User {
	if h.Providers == nil || h.Providers.HTTPBasic == nil {
		return nil
	}
	var out []ingress.User
	for _, a := range h.Providers.HTTPBasic.Accounts {
		out = append(out, ingress.User{Name: a.Username, Hash: a.Password})
	}
	return out
}

// signInHeaders are what sign-in tells the app of who signed in (ADR 0087).
var signInHeaders = []string{"X-Dockwell-User", "X-Dockwell-Subject"}

// signInCookies matches Dockwell's own sign-in cookies in a Cookie header, a
// session's and a flow's, by the names internal/agent/signin gives them, and the
// separator before one.
const signInCookies = `(?:^|;)\s*__Host-dw_(?:flow_)?[0-9a-f]{12}=[^;]*`

// basicCredentials matches a request that carries Basic credentials, which a route
// with users and sign-in checks against its users, where any other goes to sign in.
var basicCredentials = matcher{HeaderRegexp: map[string]pattern{"Authorization": {Pattern: `^(?i:basic) `}}}

// signInCookiesOut takes Dockwell's sign-in cookies out of Cookie, and the separator
// left at its start.
func signInCookiesOut() map[string][]replacement {
	return map[string][]replacement{"Cookie": {
		{SearchRegexp: signInCookies, Replace: ""},
		{SearchRegexp: `^;\s*`, Replace: ""},
	}}
}

// signInClientHeader tells the agent who the visitor is, as signin.ClientHeader.
const signInClientHeader = "X-Dockwell-Client"

// waitForAgent retries a failed Unix socket dial during a restart. An empty
// method matcher rules out retrying an HTTP exchange that may have reached
// the agent. In particular, a rate check may already have spent a token.
func waitForAgent() *loadBalancing {
	return &loadBalancing{
		TryDuration: "10s",
		TryInterval: "100ms",
		RetryMatch:  []methodMatch{{Method: []string{}}},
	}
}

func agentTransport() *transport {
	// The agent closes idle sockets after one second, including old pools.
	return &transport{Protocol: "http", DialTimeout: "250ms", KeepAlive: &keepAlive{
		IdleConnTimeout: "750ms",
		MaxIdlePerHost:  2,
	}}
}

func agentCheckTransport() *transport {
	t := agentTransport()
	t.ResponseHeaderTimeout = "2s"
	return t
}

// signInCookiesSet takes out what an app's answer sets of Dockwell's sign-in
// cookies, by their prefix in any case, leaving an empty line a browser ignores.
func signInCookiesSet() map[string][]replacement {
	return map[string][]replacement{"Set-Cookie": {{SearchRegexp: `(?i)^\s*__host-dw_.*$`, Replace: ""}}}
}

// previewCookieDomainRegexp strips any Domain attribute from a Set-Cookie
// response header so preview cookies stay host-only (ADR 0139).
const previewCookieDomainRegexp = `(?i);\s*domain\s*=[^;]*`

// applyPreviewResponseHeaders adds preview browser isolation headers: strips
// Domain from Set-Cookie and forces X-Robots-Tag: noindex (ADR 0139).
func applyPreviewResponseHeaders(ops *headerOps) {
	if ops.Replace == nil {
		ops.Replace = map[string][]replacement{}
	}
	ops.Replace["Set-Cookie"] = append(slices.Clone(ops.Replace["Set-Cookie"]), replacement{
		SearchRegexp: previewCookieDomainRegexp,
		Replace:      "",
	})
	if ops.Set == nil {
		ops.Set = map[string][]string{}
	}
	ops.Set["X-Robots-Tag"] = []string{"noindex"}
}

// signInURI is what a route's step asks its agent, which names the route.
func signInURI(id string) string { return "/route/" + id }

// unclaimed takes out a visitor's own sign-in headers, ahead of everything else on a
// route that signs people in, as only the agent's answer may set them.
func unclaimed() handler {
	return handler{Handler: "headers", Request: &headerOps{Delete: signInHeaders}}
}

// signInAsk asks the route's agent whether a visitor has signed in, as Caddy's
// forward_auth does: the visitor's method and URI go with it, and a 2xx answer goes
// on, with who signed in in the headers the app gets. Any other answer goes back to
// the visitor as it is: a redirect to the provider, or 401. An agent that doesn't
// answer is 502, never the app (ADR 0087).
func signInAsk(r ingress.Route) handler {
	set := map[string][]string{}
	for _, name := range signInHeaders {
		set[name] = []string{"{http.reverse_proxy.header." + name + "}"}
	}
	// Who the visitor is, as the route believes: the client a proxy it names says,
	// or the peer, never what the visitor writes (#598's review, L3).
	client := peerAddress
	if believes(r) {
		client = "{http.vars." + clientVar + "}"
	}
	return handler{
		Handler:   "reverse_proxy",
		Upstreams: []upstream{{Dial: r.SignIn}},
		Rewrite:   &rewrite{Method: http.MethodGet, URI: signInURI(r.ID)},
		Headers: &headers{Request: &headerOps{Set: map[string][]string{
			"X-Forwarded-Method": {"{http.request.method}"},
			"X-Forwarded-Uri":    {"{http.request.uri}"},
			signInClientHeader:   {client},
		}}},
		HandleResponse: []responseHandler{{Match: &responseMatch{StatusCode: []int{2}}, Routes: []beliefRoute{
			{Handle: []map[string]any{{"handler": "vars"}}},
			{Handle: []map[string]any{{"handler": "headers", "request": map[string]any{"set": set}}}},
		}}},
	}
}

// signInGate gives requests presenting this route's session cookie a chance to
// wait for a restart. Starting a sign-in without that cookie, the callback and
// signing out use the ordinary proxy. The agent still validates the cookie.
func signInGate(r ingress.Route, retry bool) handler {
	interactive := signInAsk(r)
	if !retry {
		return interactive
	}
	// Keep the old wire format when reading legacy configuration. Only the
	// retrying check may carry the check-only header from Caddy.
	interactive.Headers.Request.Delete = []string{signin.SessionCheckHeader}
	interactive.Transport = agentTransport()
	session := signInAsk(r)
	session.Headers.Request.Set[signin.SessionCheckHeader] = []string{"1"}
	session.LoadBalancing = waitForAgent()
	session.Transport = agentCheckTransport()
	session.HandleResponse = append(session.HandleResponse, responseHandler{
		Match:  &responseMatch{StatusCode: []int{http.StatusUnauthorized}},
		Routes: []beliefRoute{{Handle: []map[string]any{asMap(interactive)}}},
	})
	name, _ := signin.Names(r.ID)
	check := matcher{
		HeaderRegexp: map[string]pattern{"Cookie": {Pattern: `(?:^|;)\s*` + regexp.QuoteMeta(name) + `=`}},
		Not:          []matcher{{Path: []string{strings.TrimSuffix(r.Path, "/") + signin.Prefix + "*"}}},
	}
	return handler{Handler: "subroute", Routes: []beliefRoute{
		{Match: []matcher{check}, Handle: []map[string]any{asMap(session)}},
		{Match: []matcher{{Not: []matcher{check}}}, Handle: []map[string]any{asMap(interactive)}},
	}}
}

// passwordOrSignIn is a route with users and sign-in: a request that carries Basic
// credentials is checked against its users, and any other goes to sign in, so a
// script uses a password and people sign in.
func passwordOrSignIn(r ingress.Route, retry bool) handler {
	return handler{Handler: "subroute", Routes: []beliefRoute{
		{Match: []matcher{basicCredentials}, Handle: []map[string]any{asMap(nameCheckOf(r)), asMap(signInOf(r))}},
		{Match: []matcher{{Not: []matcher{basicCredentials}}}, Handle: []map[string]any{asMap(signInGate(r, retry))}},
	}}
}

// asMap is a step as a subroute's route holds it.
func asMap(h handler) map[string]any {
	var m map[string]any
	if b, err := json.Marshal(h); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	return m
}

// asHandler is a subroute's step as a handler, the other way.
func asHandler(m map[string]any) (handler, bool) {
	var h handler
	b, err := json.Marshal(m)
	return h, err == nil && json.Unmarshal(b, &h) == nil
}

// readPasswordOrSignIn reads passwordOrSignIn's step: its users and where it asks,
// and whether it is one.
func readPasswordOrSignIn(h handler) (users []ingress.User, dial string, ok bool) {
	if h.Handler != "subroute" || len(h.Routes) != 2 || len(h.Routes[0].Handle) != 2 || len(h.Routes[1].Handle) != 1 ||
		len(h.Routes[0].Match) != 1 || len(h.Routes[0].Match[0].HeaderRegexp) != 1 {
		return nil, "", false
	}
	auth, ok1 := asHandler(h.Routes[0].Handle[1])
	ask, ok2 := asHandler(h.Routes[1].Handle[0])
	if !ok1 || !ok2 {
		return nil, "", false
	}
	return readUsers(auth), signInDial(ask), true
}

// signInDial is where signInAsk's step asks, or "" for another step.
func signInDial(h handler) string {
	if h.Handler == "subroute" && len(h.Routes) == 2 && len(h.Routes[0].Handle) == 1 {
		h, _ = asHandler(h.Routes[0].Handle[0])
	}
	if h.Handler == "reverse_proxy" && h.Rewrite != nil && strings.HasPrefix(h.Rewrite.URI, "/route/") && len(h.Upstreams) == 1 {
		return h.Upstreams[0].Dial
	}
	return ""
}

// guarded is what a route sends on and back. With users, it sends on what it would,
// less the password a visitor signed in with, so an app that logs its headers can't
// log it. Every route sends on less Dockwell's sign-in cookies: they go to every path
// of their host, so an app on a public path beside a private one would get its
// visitors' sessions (#598's review, M4). A private route's answers are its visitors'
// alone, so it tells a shared cache not to keep them (#606's review, L2).
func guarded(h *headers, r ingress.Route) *headers {
	if len(r.Users) > 0 {
		h.Request.Delete = append(slices.Clone(h.Request.Delete), "Authorization")
	}
	h.Request.Replace = signInCookiesOut()
	// Nor may an app set them: one on the same host would otherwise sign its visitors
	// in as someone it chose (#598's review, New 3). The agent's own answers go back
	// from the step that asks it, which this doesn't touch.
	h.Response = &headerOps{Replace: signInCookiesSet()}
	if r.Preview {
		applyPreviewResponseHeaders(h.Response)
	}
	if keepsOut(r) {
		h.Response.Add = map[string][]string{"Cache-Control": {"private"}}
	}
	return h
}

// heldBody is what a held route answers (ADR 0084).
const heldBody = "This app isn't open yet: its owner is setting it up. Try again later.\n"

// pausedBody is what a route answers while every container of its service on
// this server is paused (ADR 0107).
const pausedBody = "This app is paused. Try again later.\n"

// heldHandler is a held route's answer, ahead of what it would send on.
func heldHandler() handler {
	return handler{Handler: "static_response", StatusCode: http.StatusServiceUnavailable, Body: heldBody}
}

// pausedHandler is a paused service route's answer, ahead of what it would send on.
func pausedHandler() handler {
	return handler{Handler: "static_response", StatusCode: http.StatusServiceUnavailable, Body: pausedBody}
}

// setupAsk asks a held route's agent whether a visitor came through its setup link,
// as forward_auth does: a 2xx answer goes on to the rest of the route, its own access
// included, and any other goes back to the visitor as it is, the link's page and
// cookie or "isn't open yet". An agent that doesn't answer is 502, never the app.
func setupAsk(r ingress.Route, pooled bool) handler {
	ask := handler{
		Handler:   "reverse_proxy",
		Upstreams: []upstream{{Dial: r.Setup}},
		Rewrite:   &rewrite{Method: http.MethodGet, URI: setupURI(r.ID)},
		Headers: &headers{Request: &headerOps{Set: map[string][]string{
			"X-Forwarded-Method": {"{http.request.method}"},
			"X-Forwarded-Uri":    {"{http.request.uri}"},
		}}},
		HandleResponse: []responseHandler{{Match: &responseMatch{StatusCode: []int{2}}, Routes: []beliefRoute{
			{Handle: []map[string]any{{"handler": "vars"}}},
		}}},
	}
	if pooled {
		ask.Transport = agentTransport()
	}
	return ask
}

// setupURI is what a held route's step asks its agent, which names the route.
func setupURI(id string) string { return "/setup/" + id }

// unheld is a route's JSON without the answer a held route gives first, and whether
// it had one, with where its setup link asks where it has one.
func unheld(raw json.RawMessage) (json.RawMessage, bool, string) {
	if rest, dial, ok := withoutSetup(raw); ok {
		return rest, true, dial
	}
	rest, held := unheldStatic(raw)
	return rest, held, ""
}

// withoutSetup is a route's JSON without a held route's setup step, and where it
// asks, where its first step is one.
func withoutSetup(raw json.RawMessage) (json.RawMessage, string, bool) {
	var top map[string]json.RawMessage
	var r struct {
		Handle []json.RawMessage `json:"handle"`
	}
	if json.Unmarshal(raw, &top) != nil || json.Unmarshal(raw, &r) != nil || len(r.Handle) < 2 {
		return raw, "", false
	}
	var first handler
	if json.Unmarshal(r.Handle[0], &first) != nil || first.Handler != "reverse_proxy" || first.Rewrite == nil ||
		!strings.HasPrefix(first.Rewrite.URI, "/setup/") || len(first.Upstreams) != 1 {
		return raw, "", false
	}
	id := routeID(raw)
	if first.Rewrite.URI != setupURI(id) {
		return raw, "", false
	}
	rest, err := json.Marshal(r.Handle[1:])
	if err != nil {
		return raw, "", false
	}
	top["handle"] = rest
	out, err := json.Marshal(top)
	if err != nil {
		return raw, "", false
	}
	return out, first.Upstreams[0].Dial, true
}

// unheldStatic is a route's JSON without the answer a held route with no setup link
// gives first, and whether it had one.
func unheldStatic(raw json.RawMessage) (json.RawMessage, bool) {
	return stripStaticResponse(raw, heldBody)
}

// unpaused is a route's JSON without the answer a paused service's route gives
// first, and whether it had one.
func unpaused(raw json.RawMessage) (json.RawMessage, bool) {
	return stripStaticResponse(raw, pausedBody)
}

func stripStaticResponse(raw json.RawMessage, body string) (json.RawMessage, bool) {
	var top map[string]json.RawMessage
	var r struct {
		Handle []json.RawMessage `json:"handle"`
	}
	if json.Unmarshal(raw, &top) != nil || json.Unmarshal(raw, &r) != nil || len(r.Handle) < 2 {
		return raw, false
	}
	var first map[string]any
	if json.Unmarshal(r.Handle[0], &first) != nil || first["handler"] != "static_response" || first["body"] != body ||
		first["status_code"] != float64(http.StatusServiceUnavailable) || len(first) != 3 {
		return raw, false
	}
	rest, err := json.Marshal(r.Handle[1:])
	if err != nil {
		return raw, false
	}
	top["handle"] = rest
	out, err := json.Marshal(top)
	if err != nil {
		return raw, false
	}
	return out, true
}

// requestURI is Caddy's placeholder for a request's path and query, which a
// redirect that keeps them puts after where it sends.
const requestURI = "{http.request.uri}"

// redirectHandler answers with a redirect: a 301, or a 302 for a temporary one,
// to where it sends, with the request's path and query after it unless it drops
// them (ADR 0070). The route kind keeps braces out of To, so the placeholder is
// the only one.
func redirectHandler(d *ingress.Redirect) handler {
	h := handler{Handler: "static_response", StatusCode: http.StatusMovedPermanently, Headers: &headers{Location: []string{d.To}}}
	if d.Temporary {
		h.StatusCode = http.StatusFound
	} else {
		// A browser keeps a 301 for as long as it likes, so an undo would never reach
		// someone who followed one: a day, then it asks again (ADR 0070).
		h.Headers.CacheControl = []string{keepRedirect}
	}
	if !d.DropPath {
		h.Headers.Location[0] = strings.TrimSuffix(d.To, "/") + requestURI
	}
	return h
}

// keepRedirect is how long a browser keeps a permanent redirect.
const keepRedirect = "max-age=86400"

// readRedirect is the redirect a static_response in Dockwell's shape answers with,
// or false for anything else in one.
func readRedirect(h handler) (*ingress.Redirect, bool) {
	if h.Headers == nil || h.Headers.Request != nil || len(h.Headers.Location) != 1 || len(h.Upstreams) > 0 || h.Transport != nil || h.LoadBalancing != nil {
		return nil, false
	}
	d := &ingress.Redirect{}
	switch {
	case h.StatusCode == http.StatusMovedPermanently && len(h.Headers.CacheControl) == 1 && h.Headers.CacheControl[0] == keepRedirect:
	case h.StatusCode == http.StatusFound && len(h.Headers.CacheControl) == 0:
		d.Temporary = true
	default:
		return nil, false
	}
	location := h.Headers.Location[0]
	if to, ok := strings.CutSuffix(location, requestURI); ok {
		d.To = to
	} else {
		d.To, d.DropPath = location, true
	}
	if d.To == "" || strings.ContainsAny(d.To, "{}") {
		return nil, false
	}
	return d, true
}

// onlyLocation reports a redirect whose answer sets no header but its Location, and
// for a permanent one how long it's kept, which readRedirect read: one added by hand
// is a hand edit.
func onlyLocation(raw json.RawMessage, temporary bool) bool {
	var r struct {
		Handle []struct {
			Headers map[string]json.RawMessage `json:"headers"`
		} `json:"handle"`
	}
	if json.Unmarshal(raw, &r) != nil || len(r.Handle) == 0 {
		return false
	}
	have := r.Handle[len(r.Handle)-1].Headers
	_, ok := have["Location"]
	if temporary {
		return ok && len(have) == 1
	}
	_, kept := have["Cache-Control"]
	return ok && kept && len(have) == 2
}

// onlyStrip reports a redirect's rewrite that does nothing but strip the route's own
// path: anything else in it by hand is a hand edit.
func onlyStrip(raw json.RawMessage, at int) bool {
	var r struct {
		Handle []map[string]json.RawMessage `json:"handle"`
	}
	if json.Unmarshal(raw, &r) != nil || at >= len(r.Handle) {
		return false
	}
	_, named := r.Handle[at]["handler"]
	_, strips := r.Handle[at]["strip_path_prefix"]
	return named && strips && len(r.Handle[at]) == 2
}

// plainProtocol is what Caddy's protocol matcher takes for a request not over TLS.
const plainProtocol = "http"

// panelRoute sends the panel's domain to its socket, over cleartext HTTP/2 so
// that gRPC reaches it whole. The socket is only as trusted as who can reach
// it, which is only Caddy and root (ADR 0024).
func panelRoute(p *ingress.PanelSite, socket string) route {
	return route{ID: panelRouteID, Match: []matcher{{Host: []string{p.Domain}}}, Terminal: true, Handle: []handler{{
		Handler: "reverse_proxy", Upstreams: []upstream{{Dial: "unix/" + socket}}, FlushInterval: -1, StreamCloseDelay: streamClose,
		Transport: &transport{Protocol: "http", Versions: []string{"h2c", "1.1"}},
		Headers:   clientAddress(),
	}}}
}

// plainHTTPRules keep the panel's rules on plain HTTP: a request for its
// domain with an Authorization header, or any method but GET and HEAD, is
// refused rather than redirected, as a client follows a redirect with its
// token still on (ADR 0016).
func plainHTTPRules(p *ingress.PanelSite) []map[string]any {
	refuse := func(id, msg string, match map[string]any) map[string]any {
		match["host"] = []string{p.Domain}
		return map[string]any{
			"@id": id, "terminal": true, "match": []map[string]any{match},
			"handle": []map[string]any{{
				"handler": "static_response", "status_code": 400, "body": msg,
				"headers": map[string][]string{"Content-Type": {"text/plain; charset=utf-8"}, "Cache-Control": {"no-store"}, "X-Content-Type-Options": {"nosniff"}},
			}},
		}
	}
	return []map[string]any{
		refuse("dockwell.panel.plain.token", fmt.Sprintf("Dockwell answers only over HTTPS, and this request sent an Authorization header over plain HTTP, "+
			"so anyone on the network may have seen it. If it carried an API token, revoke the token under Profile and security "+
			"and create a new one. Then send requests to https://%s instead.\n", p.Domain),
			map[string]any{"header": map[string][]string{"Authorization": {"*"}}}),
		refuse("dockwell.panel.plain.method", fmt.Sprintf("Dockwell answers only over HTTPS. Send this request to https://%s instead.\n", p.Domain),
			map[string]any{"not": []map[string]any{{"method": []string{"GET", "HEAD"}}}}),
	}
}

// bootstrap is the config Caddy starts with when it has no last config of its
// own. It names the admin socket, as AdminEnv does: Caddy's default is TCP on
// the server's loopback. plainOnly listens on the plain HTTP port alone, for
// routes that take no certificate, which a server with the panel's site has none
// of the use of: that needs HTTPS.
func (c *Caddy) bootstrap(panel *ingress.PanelSite, plainOnly bool) ([]byte, error) {
	paths := c.Runtime.Paths()
	httpPort, httpsPort := c.ports()
	routes := []route{}
	servers := map[string]any{}
	listen := c.httpsListenAddrs()
	switch {
	case panel != nil:
		routes = append(routes, panelRoute(panel, filepath.Join(paths.Run, panelSocketName)))
		servers[httpServerName] = map[string]any{"listen": c.httpListenAddrs(), "routes": plainHTTPRules(panel)}
	case plainOnly:
		listen = []string{}
		servers[httpServerName] = map[string]any{"listen": c.httpListenAddrs(), "routes": []route{}}
	case len(c.HTTPListen) > 0:
		// Keep the plain HTTP server explicit when HTTP listen addresses are
		// overridden so Caddy does not synthesize a wildcard :80 redirect server.
		servers[httpServerName] = map[string]any{"listen": c.httpListenAddrs(), "routes": []route{}}
	}
	servers[serverName] = map[string]any{
		"listen": listen, "strict_sni_host": true, "routes": routes,
		// A certificate loaded for the panel's domain would otherwise stop Caddy
		// getting its own, and nothing renews one that was loaded.
		"automatic_https": map[string]any{"ignore_loaded_certificates": true},
		// Early data can be replayed by anyone who captured it, and its source
		// address isn't proven, so a request in it is neither safe to act on
		// nor safe to attribute. A client simply waits one round trip more.
		"allow_0rtt": false,
	}
	config := map[string]any{
		"admin": map[string]any{
			"listen": adminListen(paths),
			"config": map[string]any{"persist": true},
		},
		"logging": map[string]any{"logs": map[string]any{
			// What Caddy says of a request it couldn't serve names its address,
			// less a setup link's key and a sign-in's code and state, which would
			// otherwise sit in the ingress's log while they still work (ADR 0105, the
			// review's M2).
			"default": map[string]any{"encoder": map[string]any{
				"format": "filter", "wrap": map[string]any{"format": "json"},
				"fields": map[string]any{"request>uri": map[string]any{"filter": "query", "actions": []any{
					map[string]any{"type": "delete", "parameter": "key"},
					map[string]any{"type": "delete", "parameter": "code"},
					map[string]any{"type": "delete", "parameter": "state"},
				}}},
			}},
			// What certificates are doing, for the agent, as Caddy has no API
			// that says.
			"dockwell_tls": map[string]any{
				"writer":  map[string]any{"output": "file", "filename": filepath.Join(paths.Data, tlsLogName), "roll_size_mb": 1, "roll_keep": 1},
				"level":   "INFO",
				"include": []string{"tls.obtain", "tls.renew"},
			},
		}},
		"apps": map[string]any{
			"http": map[string]any{
				"http_port": httpPort, "https_port": httpsPort, "grace_period": stopGrace, "servers": servers,
			},
		},
	}
	if issuer := c.issuer(paths); issuer != nil {
		config["apps"].(map[string]any)["tls"] = map[string]any{"automation": map[string]any{"policies": []any{map[string]any{"issuers": []any{issuer}}}}}
	}
	return json.MarshalIndent(config, "", "  ")
}

func (c *Caddy) ports() (httpPort, httpsPort int) {
	httpPort, httpsPort = c.HTTPPort, c.HTTPSPort
	if httpPort == 0 {
		httpPort = 80
	}
	if httpsPort == 0 {
		httpsPort = 443
	}
	return httpPort, httpsPort
}

func (c *Caddy) httpListenAddrs() []string {
	if len(c.HTTPListen) > 0 {
		return slices.Clone(c.HTTPListen)
	}
	httpPort, _ := c.ports()
	return []string{":" + strconv.Itoa(httpPort)}
}

func (c *Caddy) httpsListenAddrs() []string {
	if len(c.HTTPSListen) > 0 {
		return slices.Clone(c.HTTPSListen)
	}
	_, httpsPort := c.ports()
	return []string{":" + strconv.Itoa(httpsPort)}
}

// acmeRootsName is where the CA's roots are, in the boot directory.
const acmeRootsName = "acme-roots.pem"

// issuer is the certificates' issuer, when it isn't Caddy's default of Let's
// Encrypt, as for Pebble.
func (c *Caddy) issuer(paths Paths) map[string]any {
	if c.issuerForTest != nil {
		return c.issuerForTest
	}
	httpPort, httpsPort := c.ports()
	if c.ACMEDirectory == "" && httpPort == 80 && httpsPort == 443 {
		return nil
	}
	issuer := map[string]any{"module": "acme"}
	if c.ACMEDirectory != "" {
		issuer["ca"] = c.ACMEDirectory
	}
	if c.ACMERoots != "" {
		issuer["trusted_roots_pem_files"] = []string{filepath.Join(paths.Boot, acmeRootsName)}
	}
	if httpPort != 80 || httpsPort != 443 {
		issuer["challenges"] = map[string]any{
			"http":     map[string]any{"alternate_port": httpPort},
			"tls-alpn": map[string]any{"alternate_port": httpsPort},
		}
	}
	return issuer
}

// Status says whether Caddy exists and runs.
func (c *Caddy) Status(ctx context.Context) (ingress.Status, error) { return c.Runtime.Status(ctx) }

// Prepare writes what Caddy reads as it starts, and gets its image.
func (c *Caddy) Prepare(ctx context.Context, panel *ingress.PanelSite) error {
	if err := c.prepare(panel, false); err != nil {
		return err
	}
	return c.Runtime.Pull(ctx)
}

// Start runs Caddy, and returns once its admin API answers.
func (c *Caddy) Start(ctx context.Context, panel *ingress.PanelSite, plainOnly bool) error {
	if err := c.prepare(panel, plainOnly); err != nil {
		return err
	}
	// A damaged last config would start it with nothing, or not at all.
	if _, err := c.repairFile(); err != nil {
		return err
	}
	if err := c.Runtime.Run(ctx, filepath.Join(c.Runtime.Paths().Boot, bootstrapName)); err != nil {
		said := "Caddy couldn't start on this server, so the route change wasn't made. Read its log with " + ingress.LogCommand
		return resource.PlainlyBecause(resource.ReasonIngressStart, said,
			fmt.Errorf("caddy couldn't start: %w. So the route change wasn't made. Read its log with %s", err, ingress.LogCommand))
	}
	limit := startWait
	if c.startWaitForTest != 0 {
		limit = c.startWaitForTest
	}
	wait, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// Caddy's admin API answers before Caddy has its config, refusing what isn't
	// there yet, and Caddy may then fail to load it, as when a port it needs is
	// taken, and exit. So a refusal is the answer only if Caddy is still running it
	// once the time is up: until then, its exiting is.
	var refused error
	for {
		_, _, err := c.call(wait, http.MethodGet, routesPath, nil, nil)
		if err == nil {
			c.keepRunning(wait)
			if servers, _, up, err := c.readServers(wait); err == nil && up {
				c.sweepChallenges(wait)
				c.sweepFleetFiles(servers)
			}
			return nil
		}
		if (!errors.Is(err, errDown) || answeredByAnother(err)) && wait.Err() == nil {
			refused = err
		}
		st, serr := c.Runtime.Status(wait)
		if serr == nil && !st.Running {
			return c.failedToStart(ctx, resource.ReasonIngressStart, "it exited")
		}
		select {
		case <-wait.Done():
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if refused != nil {
				said := "Caddy's admin API refused the agent, so the route change wasn't made. Read Caddy's log with " + ingress.LogCommand
				return resource.PlainlyBecause(resource.ReasonIngressRefused, said,
					fmt.Errorf("caddy's admin API refused the agent: %w. So the route change wasn't made. Read its log with %s", refused, ingress.LogCommand))
			}
			return c.failedToStart(ctx, resource.ReasonIngressTimeout, "its admin API didn't answer within "+startWait.String())
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (c *Caddy) failedToStart(ctx context.Context, reason, what string) error {
	_ = c.Runtime.Abandon(context.WithoutCancel(ctx))
	err := fmt.Errorf("caddy didn't start: %s, so the route change wasn't made. Read its log with %s. Check what holds ports 80 and 443 with dockwell processes sockets --server-id <server-id>", what, ingress.LogCommand)
	return resource.PlainlyBecause(reason, err.Error(), err)
}

// bootstrapName is the config Caddy starts with when it has no last one.
const bootstrapName = "bootstrap.json"

// prepare makes Caddy's directories, and writes what it reads as it starts.
// That goes in the boot directory, which is root's and read-only to Caddy, so
// nothing Caddy does can change where a write of root's lands, or what it reads
// when it next starts.
func (c *Caddy) prepare(panel *ingress.PanelSite, plainOnly bool) error {
	if err := EnsureDirs(c.Dir); err != nil {
		return err
	}
	b, err := c.bootstrap(panel, plainOnly)
	if err != nil {
		return err
	}
	if err := writeIn(c.bootDir(), bootstrapName, b, 0o644, agentOwns); err != nil {
		return fmt.Errorf("can't write Caddy's bootstrap config: %w", err)
	}
	if c.ACMERoots != "" {
		roots, err := os.ReadFile(c.ACMERoots)
		if err != nil {
			return fmt.Errorf("can't read the ACME CA's roots from %s: %w", c.ACMERoots, err)
		}
		if err := writeIn(c.bootDir(), acmeRootsName, roots, 0o644, agentOwns); err != nil {
			return fmt.Errorf("can't write the ACME CA's roots: %w", err)
		}
	}
	return nil
}

// ProxyUID is the user Caddy runs as when the agent is root, and the agent's
// own otherwise, as in CI. Root on the host's network can reach abstract
// sockets on the server, so Caddy isn't root even in its container.
const ProxyUID = 65532

// proxyUser is the user Caddy runs as, and whether its files need giving to
// it.
func proxyUser() (uid, gid int, chown bool) {
	if os.Geteuid() == 0 {
		return ProxyUID, ProxyUID, true
	}
	return os.Geteuid(), os.Getegid(), false
}

// EnsureDirs makes the ingress's directories, owner-only, as Caddy's user. A
// panel makes them too, for its socket.
func EnsureDirs(dir string) error {
	uid, gid, chown := proxyUser()
	for _, d := range []string{dir, filepath.Join(dir, "data"), filepath.Join(dir, "config"), filepath.Join(dir, "run")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return fmt.Errorf("can't create %s: %w", d, err)
		}
		if err := os.Chmod(d, 0o700); err != nil { //nolint:gosec // a path under the ingress's own directory
			return fmt.Errorf("can't keep %s owner-only: %w", d, err)
		}
		if chown && d != dir {
			if err := os.Chown(d, uid, gid); err != nil {
				return fmt.Errorf("can't give %s to Caddy's user: %w", d, err)
			}
		}
	}
	// What Caddy reads as it starts stays root's, and needs its directory open
	// to read, as Caddy isn't root. Its container mounts it read-only, and the
	// ingress's own directory keeps everyone else out on the server.
	boot := filepath.Join(dir, bootDirName)
	if err := os.MkdirAll(boot, 0o755); err != nil { //nolint:gosec // read by Caddy's user; nothing in it is secret
		return fmt.Errorf("can't create %s: %w", boot, err)
	}
	if err := os.Chmod(boot, 0o755); err != nil { //nolint:gosec // as above
		return fmt.Errorf("can't open %s to Caddy's user: %w", boot, err)
	}
	return nil
}

// ClearSocket removes whatever stands where the panel's socket goes, so the panel
// can listen there. Its directory is Caddy's, so that may be anything: a socket
// left from the last start, a link, or a directory with something in it, which
// would otherwise stop the control plane starting, and with it the SSH tunnel
// that reaches the panel when the ingress is down. Nothing is followed out of the
// directory. It has no time limit, and doesn't end while something writes in a
// directory there, so nothing may wait for it to start.
func ClearSocket(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("can't reach the panel's socket: %w", err)
	}
	defer root.Close()
	if err := root.RemoveAll(filepath.Base(path)); err != nil {
		return fmt.Errorf("can't replace the panel's socket at %s: %w. Remove what stands there, and start Dockwell again", path, err)
	}
	return nil
}

// OwnSocket gives the panel's socket to Caddy's user, and nobody else. Its
// directory is Caddy's, so what stands at the name by now may not be the socket:
// the owner goes on whatever is there, never through a link, and the mode stays
// in that directory.
func OwnSocket(path string) error {
	root, err := os.OpenRoot(filepath.Dir(path))
	if err != nil {
		return fmt.Errorf("can't reach the panel's socket: %w", err)
	}
	defer root.Close()
	name := filepath.Base(path)
	uid, gid, chown := proxyUser()
	if chown {
		if err := root.Lchown(name, uid, gid); err != nil {
			return fmt.Errorf("can't give the panel's socket to Caddy's user: %w", err)
		}
	}
	if err := root.Chmod(name, 0o600); err != nil {
		return fmt.Errorf("can't keep the panel's socket owner-only: %w", err)
	}
	return nil
}

// autosaveFile is Caddy's last config, for messages.
func (c *Caddy) autosaveFile() string { return filepath.Join(c.configDir(), autosaveRel) }

// Stop stops Caddy and frees its ports, keeping its certificates. Its last config
// goes, not left to resume, and the agent's copy too, and all they held of the
// panel's key: a server's next first route starts from the bootstrap, with what
// this build sets.
func (c *Caddy) Stop(ctx context.Context) error {
	if err := c.Runtime.Remove(ctx); err != nil {
		return err
	}
	if err := c.forgetLastConfig(); err != nil {
		return err
	}
	return c.forgetGood()
}

// readServers reads Caddy's servers with their ETag, or from its last config when
// it is down, whereupon the ETag is empty. up says it answered.
func (c *Caddy) readServers(ctx context.Context) (servers map[string]json.RawMessage, etag string, up bool, err error) {
	b, etag, err := c.call(ctx, http.MethodGet, serversPath, nil, nil)
	if err == nil {
		servers, err := decodeServers(b)
		return servers, etag, err == nil, err
	}
	if !errors.Is(err, errDown) {
		// A Caddy with no config at all says the path to the servers is invalid.
		var ae *adminError
		if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || strings.Contains(ae.Message, "invalid traversal path")) {
			return nil, etag, true, nil
		}
		return nil, "", false, err
	}
	saved, missing, err := c.lastConfig()
	if err != nil {
		return nil, "", false, fmt.Errorf("can't read Caddy's last config: %w", err)
	}
	if missing {
		return nil, "", false, nil
	}
	if damaged(saved) {
		return nil, "", false, fmt.Errorf("caddy isn't answering, and its last config in %s is damaged, as a full disk or a power cut can leave it. The agent puts back its own copy within a minute", c.autosaveFile())
	}
	var config struct {
		Apps struct {
			HTTP struct {
				Servers map[string]json.RawMessage `json:"servers"`
			} `json:"http"`
		} `json:"apps"`
	}
	if err := json.Unmarshal(saved, &config); err != nil {
		return nil, "", false, fmt.Errorf("can't read Caddy's last config in %s: %w", c.autosaveFile(), err)
	}
	return config.Apps.HTTP.Servers, "", false, nil
}

func decodeServers(b []byte) (map[string]json.RawMessage, error) {
	if len(bytes.TrimSpace(b)) == 0 || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return nil, nil
	}
	var servers map[string]json.RawMessage
	if err := json.Unmarshal(b, &servers); err != nil {
		return nil, fmt.Errorf("can't read Caddy's servers: %w", err)
	}
	return servers, nil
}

// routesIn are the routes of both Dockwell's servers, as one list, and what is
// left of the plain HTTP server's: routes that aren't Dockwell's, which stay
// where they are. What it derives from the rest isn't in either.
func routesIn(servers map[string]json.RawMessage) (all, others []json.RawMessage, err error) {
	read := func(name string) ([]json.RawMessage, error) {
		var server struct {
			Routes json.RawMessage `json:"routes"`
		}
		if len(servers[name]) == 0 {
			return nil, nil
		}
		if err := json.Unmarshal(servers[name], &server); err != nil {
			return nil, fmt.Errorf("can't read Caddy's server %s: %w", name, err)
		}
		return decodeRoutes(server.Routes)
	}
	if all, err = read(serverName); err != nil {
		return nil, nil, err
	}
	all = slices.DeleteFunc(all, func(raw json.RawMessage) bool {
		id := routeID(raw)
		return isGeneration(id) || id == secureNoneID || id == secureSpellingsID
	})
	plain, err := read(httpServerName)
	if err != nil {
		return nil, nil, err
	}
	for _, raw := range plain {
		id := routeID(raw)
		switch {
		case strings.HasPrefix(id, challengePrefix), id == challengeFallback:
			others = append(others, raw)
		case strings.HasPrefix(id, derivedPrefix), isGeneration(id):
		case strings.HasPrefix(id, "dockwell."):
			all = append(all, raw)
		default:
			others = append(others, raw)
		}
	}
	return all, others, nil
}

// rawRoutes reads the routes of both Dockwell's servers, or from Caddy's last
// config when it is down. up says it answered.
func (c *Caddy) rawRoutes(ctx context.Context) (routes []json.RawMessage, up bool, err error) {
	servers, _, up, err := c.readServers(ctx)
	if err != nil {
		return nil, false, err
	}
	routes, _, err = routesIn(servers)
	if err != nil {
		return nil, false, err
	}
	return routes, up, nil
}

func decodeRoutes(b []byte) ([]json.RawMessage, error) {
	if len(bytes.TrimSpace(b)) == 0 || bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		return nil, nil
	}
	var routes []json.RawMessage
	if err := json.Unmarshal(b, &routes); err != nil {
		return nil, fmt.Errorf("can't read Caddy's routes: %w", err)
	}
	return routes, nil
}

// Routes returns the routes Dockwell gave Caddy, as it has them now, or as it
// last had them if it is down.
func (c *Caddy) Routes(ctx context.Context) ([]ingress.Route, error) {
	raw, _, err := c.rawRoutes(ctx)
	if err != nil {
		return nil, err
	}
	var out []ingress.Route
	for _, r := range raw {
		if read, ok := readRoute(r); ok {
			out = append(out, c.dialed(read))
		}
	}
	return out, nil
}

// upstreamsDir holds, in Caddy's run directory, what each route dials.
const upstreamsDir = "upstreams"

// maxUpstreamFile bounds what is read of one: an address and a port.
const maxUpstreamFile = 1 << 10

// throughFile makes a route that sends to one upstream dial through a file, which
// Caddy reads for each request. So moving it is writing the file: nothing reloads,
// and no connection to any site on the server is touched by it, whichever protocol
// it speaks. Caddy needs to be there for none of this, and starts with what the file
// says (ADR 0027). A route with several upstreams dials them as they are.
func (c *Caddy) throughFile(ctx context.Context, r ingress.Route) (ingress.Route, error) {
	// A fleet route balances across what it dials, as they are (ADR 0120).
	if r.Balance != nil {
		return c.stageFleet(ctx, r)
	}
	if len(r.Upstreams) != 1 {
		return r, nil
	}
	name := filepath.Join(upstreamsDir, r.ID)
	if err := writeIn(c.runDir(), name, []byte(r.Upstreams[0]), 0o644, proxyOwns()); err != nil {
		return r, fmt.Errorf("can't write what the route %s dials: %w. Check that %s is writable", r.ID, err, c.runDir())
	}
	r.Upstreams = []string{dialFile(c.Runtime.Paths().Run, r.ID)}
	return r, nil
}

// dialFile is what a route that dials through a file says to dial.
func dialFile(run, id string) string {
	return "{file." + filepath.Join(run, upstreamsDir, id) + "}"
}

// dialed reads what a route dials through its file. That is Caddy's directory, so
// what isn't an address reads as a hand edit, as drift, and a revert writes it again.
func (c *Caddy) dialed(r ingress.Route) ingress.Route {
	if r.Balance != nil && r.Balance.HealthURI != "" {
		return c.readFleetFiles(r)
	}
	for i, up := range r.Upstreams {
		if !strings.HasPrefix(up, "{file.") {
			continue
		}
		if up != dialFile(c.Runtime.Paths().Run, r.ID) {
			r.Edited = true
			continue
		}
		b, err := readIn(c.runDir(), filepath.Join(upstreamsDir, r.ID), maxUpstreamFile)
		address := strings.TrimSpace(string(b))
		if _, _, splitErr := net.SplitHostPort(address); err != nil || splitErr != nil {
			r.Edited, r.Upstreams = true, slices.Delete(slices.Clone(r.Upstreams), i, i+1)
			return r
		}
		r.Upstreams[i] = address
	}
	return r
}

// alreadySo reports routes that Caddy has as they are, as they would come out of
// its last config if it is down, so what changes only what a file says reloads
// nothing and needs nothing of Caddy.
func (c *Caddy) alreadySo(ctx context.Context, bodies map[string]json.RawMessage) bool {
	raw, _, err := c.rawRoutes(ctx)
	if err != nil {
		return false
	}
	// A server that trusts a proxy changes what its other routes do with a header
	// as it writes them (withTrust), so that isn't a difference to reload for.
	trusts := len(trustedRanges(raw)) > 0
	found := 0
	for _, r := range raw {
		if body, ok := bodies[routeID(r)]; ok {
			if !sameJSON(r, withTrust([]json.RawMessage{body}, trusts)[0]) {
				return false
			}
			found++
		}
	}
	return found == len(bodies)
}

// routeID reads a raw route's ID.
func routeID(raw json.RawMessage) string {
	var r struct {
		ID string `json:"@id"`
	}
	_ = json.Unmarshal(raw, &r)
	return r.ID
}

// known keys of a route, a matcher and a handler, as Dockwell writes them. A
// key beyond these, or a second handler or matcher, reads as a hand edit. An
// older build's keys stay on the list, so an upgrade isn't drift.
var (
	knownRouteKeys   = []string{"@id", "match", "handle", "terminal"}
	knownMatchKeys   = []string{"host", "path", "protocol", "remote_ip"}
	knownVariantKeys = []string{"host", "path_regexp", "protocol", "remote_ip"}
	knownHandlerKeys = []string{"handler", "upstreams", "flush_interval", "stream_close_delay", "load_balancing", "health_checks", "headers", "transport", "status_code"}
)

// servesARoute reports the ID of one of Dockwell's routes, rather than another's, or
// one it writes for its own ends.
func servesARoute(id string) bool {
	return strings.HasPrefix(id, "dockwell.") && !strings.HasPrefix(id, panelRouteID) && !strings.HasPrefix(id, derivedPrefix) && id != closedRouteID && !isGeneration(id)
}

// readRoute reads one of Dockwell's routes; ok is false for another's, which
// Dockwell leaves alone.
func readRoute(raw json.RawMessage) (ingress.Route, bool) {
	id := routeID(raw)
	if !servesARoute(id) {
		return ingress.Route{}, false
	}
	out := ingress.Route{ID: id}
	// The upstream step is what every route has, wherever a version put it.
	raw, _ = withoutUpstream(raw)
	raw, out.Held, out.Setup = unheld(raw)
	raw, out.Paused = unpaused(raw)
	raw, out.Waker = withoutWaker(raw)
	var r route
	if err := json.Unmarshal(raw, &r); err != nil || len(r.Match) == 0 || len(r.Match) > 2 || len(r.Match[0].Host) != 1 || len(r.Handle) == 0 || len(r.Handle) > 6 {
		out.Edited = true
		return out, true
	}
	proxy := r.Handle[len(r.Handle)-1]
	switch proxy.Handler {
	case "reverse_proxy":
	case "static_response":
		d, ok := readRedirect(proxy)
		if !ok {
			out.Edited = true
			return out, true
		}
		out.Redirect = d
	default:
		out.Edited = true
		return out, true
	}
	out.Domain = r.Match[0].Host[0]
	switch p := r.Match[0].Path; {
	case len(p) == 0:
	case len(p) == 2 && p[1] == p[0]+"/*":
		out.Path = p[0]
	default:
		out.Edited = true
	}
	switch r.Match[0].Protocol {
	case "":
	case plainProtocol:
		out.Plain = true
	default:
		out.Edited = true
	}
	for _, u := range proxy.Upstreams {
		out.Upstreams = append(out.Upstreams, u.Dial)
	}
	balanced, balanceOK := readBalance(proxy)
	out.Balance = balanced
	// What comes before the last step: what a route believes and whom it keeps out,
	// and for a redirect that strips a path route's own path, the rewrite that does it.
	steps := r.Handle[:len(r.Handle)-1]
	stripsOK := true
	if out.Redirect != nil {
		if n := len(steps); n > 0 && steps[n-1].Handler == "rewrite" {
			stripsOK = out.Path != "" && !out.Redirect.DropPath && steps[n-1].StripPathPrefix == out.Path && onlyStrip(raw, n-1)
			steps = steps[:n-1]
		} else {
			out.Redirect.KeepPrefix = out.Path != "" && !out.Redirect.DropPath
		}
	}
	for i := range steps {
		h := &steps[i]
		users, dial, choice := readPasswordOrSignIn(*h)
		rl, isRL := readRateLimit(*h)
		switch status := gateStatus(*h); {
		case choice:
			out.Users, out.SignIn = users, dial
		case isRL:
			out.RateLimit = rl
		case h.Handler == "headers":
			// A visitor's own sign-in headers taken out (unclaimed), compared below.
		case signInDial(*h) != "":
			out.SignIn = signInDial(*h)
		case h.Handler == "subroute" && status == "403":
			out.Allow = readGate(*h)
		case h.Handler == "subroute" && status == "401":
			// The users' names, which the authentication handler says; it's checked
			// against what they write below.
		case h.Handler == "subroute" && status != "":
			out.Edited = true
		case h.Handler == "subroute":
			out.TrustedProxies, out.EdgeProxies = readBelief(*h)
		case h.Handler == "authentication":
			out.Users = readUsers(*h)
		default:
			out.Edited = true
		}
	}
	out.PlainForAnyone = out.Plain && r.Match[0].RemoteIP == nil
	if proxy.Headers != nil && proxy.Headers.Response != nil && slices.Equal(proxy.Headers.Response.Set["X-Robots-Tag"], []string{"noindex"}) {
		out.Preview = true
	}
	headersOurs := headersAreOurs(raw, out)
	if out.Redirect != nil {
		// A redirect answers with what readRedirect read alone, and keeps no one out,
		// as nothing is behind it to protect: anything else in front of it is a hand
		// edit (ADR 0070).
		headersOurs = stripsOK && onlyLocation(raw, out.Redirect.Temporary) && len(out.Allow) == 0 && len(out.Users) == 0 && out.SignIn == ""
	}
	out.Edited = out.Edited || !onlyKnownKeys(raw) || !headersOurs || !beliefAndReachAreOurs(raw, r, out) || !transportIsOurs(raw) || !balanceOK
	return out, true
}

// readBalance reads a fleet route's balancing, or nil for a route that doesn't
// balance. ok is false for a shape Dockwell doesn't write, a hand edit.
func readBalance(h handler) (*ingress.Balance, bool) {
	lb := h.LoadBalancing
	if lb == nil || lb.SelectionPolicy == nil {
		plain := lb == nil || lb.Retries == 0 && len(lb.RetryMatch) == 0
		return nil, plain && h.HealthChecks == nil
	}
	b := &ingress.Balance{Sticky: lb.SelectionPolicy.Policy == "cookie", NoPassive: h.HealthChecks == nil}
	if h.HealthChecks != nil && h.HealthChecks.Active != nil {
		b.HealthURI, b.HealthDial = h.HealthChecks.Active.URI, h.HealthChecks.Active.Upstream
	}
	want, err1 := json.Marshal(balancing(b))
	have, err2 := json.Marshal(lb)
	ok := err1 == nil && err2 == nil && sameJSON(want, have)
	if h.HealthChecks != nil {
		health := fleetPassive()
		if b.HealthURI != "" {
			health = fleetChecks(b.HealthDial, b.HealthURI)
		}
		wantHealth, err3 := json.Marshal(health)
		haveHealth, err4 := json.Marshal(h.HealthChecks)
		ok = ok && err3 == nil && err4 == nil && sameJSON(wantHealth, haveHealth)
	}
	return b, ok
}

// beliefAndReachAreOurs reports a route whose steps and whose reach are what
// Dockwell would write for what it read of them, as these decide who it answers,
// whom it keeps out and what a service believes, and a hand edit of them would
// otherwise read as nothing. Each step is compared as Caddy has it, so a key Dockwell
// doesn't write is a difference too.
func beliefAndReachAreOurs(raw json.RawMessage, r route, read ingress.Route) bool {
	// What's read is the route without a held or paused route's answer, which are compared apart.
	read.Held, read.Paused = false, false
	read.Waker = ""
	want := routeJSON(read)
	wantMatch, err1 := json.Marshal(want.Match[0].RemoteIP)
	haveMatch, err2 := json.Marshal(r.Match[0].RemoteIP)
	if err1 != nil || err2 != nil || !sameJSON(wantMatch, haveMatch) {
		return false
	}
	var have struct {
		Match  []json.RawMessage `json:"match"`
		Handle []json.RawMessage `json:"handle"`
	}
	if json.Unmarshal(raw, &have) != nil || len(have.Handle) != len(want.Handle) || len(have.Match) != len(want.Match) {
		return false
	}
	// A private path's other spellings, as Dockwell writes them, and nothing more.
	for i := 1; i < len(want.Match); i++ {
		m, err := json.Marshal(want.Match[i])
		if err != nil || !sameJSON(m, have.Match[i]) {
			return false
		}
	}
	if stepsMatch(want.Handle, have.Handle) {
		return true
	}
	// Configs written before Caddy waited for the agent still read as managed.
	return (read.SignIn != "" || read.RateLimit != nil) &&
		stepsMatch(routeWithAgentRetries(read, false).Handle, have.Handle)
}

func stepsMatch(want []handler, have []json.RawMessage) bool {
	for i := range len(want) - 1 {
		step, err := json.Marshal(want[i])
		if err != nil || !sameJSON(step, have[i]) {
			return false
		}
	}
	return true
}

// headersAreOurs reports a route that changes the headers it sends as Dockwell
// has it do, or, as an older config may, not at all. Its key alone isn't enough:
// a header added by hand is a hand edit, and would otherwise read as nothing. A
// route that trusts a proxy believes it, and one that doesn't never does. A shape
// from before ownName reads as ours, and the next change writes over it (withTrust).
// A route with users is new, so it has only today's shape, less Authorization.
func headersAreOurs(raw json.RawMessage, read ingress.Route) bool {
	trusts, domain := believes(read), read.Domain
	var r struct {
		Handle []struct {
			Headers json.RawMessage `json:"headers"`
		} `json:"handle"`
	}
	if json.Unmarshal(raw, &r) != nil || len(r.Handle) == 0 {
		return false
	}
	have := r.Handle[len(r.Handle)-1].Headers
	if len(have) == 0 {
		return !trusts
	}
	shapes := []*headers{ownName(clientAddress(), domain), ownName(distrustingAddress(), domain), clientAddress(), olderClientAddress(), distrustingAddress()}
	if trusts {
		shapes = []*headers{ownName(believingAddress(), domain), believingAddress()}
	}
	switch {
	case keepsOut(read) && trusts:
		shapes = []*headers{guarded(ownName(believingAddress(), domain), read)}
	case keepsOut(read):
		shapes = []*headers{guarded(ownName(clientAddress(), domain), read), guarded(ownName(distrustingAddress(), domain), read)}
	}
	for _, h := range slices.Clone(shapes) {
		if slices.Equal(h.Request.Delete, stripped()) {
			shapes = append(shapes,
				strippingOnly(&headers{Request: &headerOps{Set: h.Request.Set}}, strippedSecond),
				strippingOnly(&headers{Request: &headerOps{Set: h.Request.Set}}, strippedThird))
		}
	}
	// Each takes Dockwell's sign-in cookies out, as every route does since #598's review
	// (M4). A route that doesn't sign anyone in may come from before that, which reads
	// as ours, and the next change on its host writes over it (Manager.Apply).
	var all []*headers
	for _, h := range shapes {
		with := cloneHeaders(h)
		with.Request.Replace = signInCookiesOut()
		if with.Response == nil {
			with.Response = &headerOps{}
		}
		with.Response.Replace = signInCookiesSet()
		if read.Preview {
			applyPreviewResponseHeaders(with.Response)
		}
		all = append(all, with)
		if read.SignIn == "" && !read.Preview {
			without := cloneHeaders(h)
			without.Request.Replace = nil
			if without.Response != nil {
				if without.Response.Replace = nil; len(without.Response.Add)+len(without.Response.Set)+len(without.Response.Delete) == 0 {
					without.Response = nil
				}
			}
			all = append(all, without)
		}
	}
	return slices.ContainsFunc(all, func(h *headers) bool {
		ours, err := json.Marshal(h)
		return err == nil && sameJSON(have, ours)
	})
}

// cloneHeaders is a copy of h that shares nothing with it.
func cloneHeaders(h *headers) *headers {
	out := &headers{}
	if b, err := json.Marshal(h); err == nil {
		_ = json.Unmarshal(b, out)
	}
	if out.Request == nil {
		out.Request = &headerOps{}
	}
	return out
}

// transportIsOurs reports a route that reaches its upstream as Dockwell has it do,
// or, as an older config may, as Caddy does by default.
func transportIsOurs(raw json.RawMessage) bool {
	var r struct {
		Handle []struct {
			Transport json.RawMessage `json:"transport"`
		} `json:"handle"`
	}
	if json.Unmarshal(raw, &r) != nil || len(r.Handle) == 0 {
		return false
	}
	// A route that believes a proxy has a step ahead of the one that sends it on.
	transport := r.Handle[len(r.Handle)-1].Transport
	if len(transport) == 0 {
		return true
	}
	ours, err := json.Marshal(upstreamTransport())
	fleet, err2 := json.Marshal(fleetTransport())
	direct, err3 := json.Marshal(directFleetTransport())
	return err == nil && err2 == nil && err3 == nil && (sameJSON(transport, ours) || sameJSON(transport, fleet) || sameJSON(transport, direct))
}

func onlyKnownKeys(raw json.RawMessage) bool {
	var r struct {
		Match  []map[string]json.RawMessage `json:"match"`
		Handle []map[string]json.RawMessage `json:"handle"`
	}
	var top map[string]json.RawMessage
	if json.Unmarshal(raw, &top) != nil || json.Unmarshal(raw, &r) != nil {
		return false
	}
	in := func(m map[string]json.RawMessage, keys []string) bool {
		for k := range m {
			if !slices.Contains(keys, k) {
				return false
			}
		}
		return true
	}
	// A private path's route has a second matcher, of its other spellings, which
	// beliefAndReachAreOurs holds to what Dockwell writes.
	variants := len(r.Match) == 1 || (len(r.Match) == 2 && in(r.Match[1], knownVariantKeys))
	return in(top, knownRouteKeys) && len(r.Match) > 0 && in(r.Match[0], knownMatchKeys) && variants && len(r.Handle) > 0 && in(r.Handle[len(r.Handle)-1], knownHandlerKeys)
}

// whyDown is what to say of a Caddy that can't take a change. Reading its last
// config is all that's left of it by then, so this asks again what answered.
func (c *Caddy) whyDown(ctx context.Context) error {
	if _, _, err := c.call(ctx, http.MethodGet, serversPath, nil, nil); answeredByAnother(err) {
		return err
	}
	return fmt.Errorf("%w, so it can't change its routes. Start it with docker start %s; the agent starts it within a minute", errDown, ingress.ContainerName)
}

// mutate changes the routes as one reload, against the version it read, so a
// change made between the two isn't lost; it tries again if there was one.
// Routes that aren't Dockwell's stay, so a hand-added one isn't lost either.
func (c *Caddy) mutate(ctx context.Context, edit func([]json.RawMessage) ([]json.RawMessage, error)) error {
	return c.mutateServers(ctx, func(servers map[string]json.RawMessage, generation string) error {
		return c.editServers(servers, edit, generation)
	})
}

func (c *Caddy) mutateServers(ctx context.Context, edit func(map[string]json.RawMessage, string) error) error {
	for try := 0; ; try++ {
		servers, etag, up, err := c.readServers(ctx)
		if err != nil {
			return err
		}
		if !up {
			return c.whyDown(ctx)
		}
		loaded, err := c.loadCopyFirst(ctx, servers)
		if err != nil {
			return err
		}
		if loaded {
			continue
		}
		generation, err := c.newGeneration()
		if err != nil {
			return err
		}
		hadFleetHealth := servers[fleetHealthServer] != nil
		if err := c.useInstalledFleetPort(servers[fleetHealthServer]); err != nil {
			c.forgetGeneration(generation)
			return err
		}
		if err := edit(servers, generation); err != nil {
			c.forgetGeneration(generation)
			return err
		}
		body, err := json.Marshal(servers)
		if err != nil {
			c.forgetGeneration(generation)
			return err
		}
		header := http.Header{}
		if etag != "" {
			header.Set("If-Match", etag)
		}
		_, _, err = c.call(ctx, http.MethodPatch, serversPath, body, header)
		var ae *adminError
		if errors.As(err, &ae) && ae.Status == http.StatusPreconditionFailed && try < 3 {
			c.forgetGeneration(generation)
			continue
		}
		if err != nil {
			c.forgetGeneration(generation)
			port := c.fleetPort.Load()
			if !hadFleetHealth && servers[fleetHealthServer] != nil && c.FleetHealthPort == 0 && port != 0 &&
				strings.Contains(err.Error(), "address already in use") && strings.Contains(err.Error(), c.fleetHealthAddress()) {
				c.fleetPort.CompareAndSwap(port, 0)
				if portErr := c.chooseFleetPortAfter(port); portErr != nil {
					return errors.Join(portErr, err)
				}
				continue
			}
			return err
		}
		c.keepOnlyGeneration(generation)
		c.keepRunning(ctx)
		c.sweepFleetFiles(servers)
		return nil
	}
}

// generationRouteID names the route that tells a config it is out of date, and
// plainGenerationRouteID the same route on the plain HTTP server, as Caddy refuses
// two of one ID in a config, across its servers.
const (
	generationRouteID      = "dockwell-generation"
	plainGenerationRouteID = generationRouteID + "-http"
)

// isGeneration reports one of those.
func isGeneration(id string) bool { return id == generationRouteID || id == plainGenerationRouteID }

// generationPrefix starts the name of the file each config looks for, in the
// proxy's run directory.
const generationPrefix = "generation-"

// newGeneration gives a config a file of its own to look for, and a first route
// that says Connection: close on every response once the file is gone.
//
// A reload makes the old config's connections leave: Go's HTTP/2 server sends
// each a GOAWAY as it shuts down. But it only tells those it has registered, and
// it registers one after its TLS handshake, so one mid-handshake as the reload
// comes is never told. It goes on with the old config for as long as its client
// keeps it busy, and Caddy's old config, with its context cancelled, answers 502
// at once on an upstream that has gone, with no retry. Measured under load, that
// is one connection in about 3 rollouts at 30 new connections a second. So the
// old config can't be told by Caddy, and tells itself: the file goes as the
// reload ends, and its next response sends the connection to the new config,
// while the old upstream is still there to answer it (ADR 0027).
func (c *Caddy) newGeneration() (string, error) {
	name := generationPrefix + strconv.FormatInt(time.Now().UnixNano(), 36)
	dir := c.generationDir()
	if err := touchNew(filepath.Join(dir, name)); err != nil {
		return "", fmt.Errorf("can't write %s in %s, which Caddy reads to tell its old config from its new: %w. Check that directory is writable", name, dir, err)
	}
	return name, nil
}

// touchNew makes an empty file that wasn't there. Nothing in Caddy's directories
// is to be trusted, so this neither follows a link planted at the name, which
// would make the agent write where Caddy can't, nor takes a file already there.
func touchNew(path string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644) //nolint:gosec // it's empty, in a directory only Caddy's user can enter, and that user has to find it
	if err != nil {
		return err
	}
	return f.Close()
}

func generationRoute(id, run, name string) map[string]any {
	return map[string]any{
		"@id": id,
		"match": []map[string]any{{"not": []map[string]any{{
			"file": map[string]any{"root": run, "try_files": []string{"/" + name}},
		}}}},
		"handle": []map[string]any{{"handler": "headers", "response": map[string]any{"set": map[string][]string{"Connection": {"close"}}}}},
	}
}

// generationDir is the run directory on the server's side of the mounts.
func (c *Caddy) generationDir() string { return filepath.Join(c.Dir, "run") }

func (c *Caddy) forgetGeneration(name string) {
	_ = os.Remove(filepath.Join(c.generationDir(), name))
}

// keepOnlyGeneration removes every generation file but the one the config now
// loaded looks for: what was left behind goes too, as a crash can leave one, and
// the configs before it read as out of date from here on.
func (c *Caddy) keepOnlyGeneration(name string) {
	entries, err := os.ReadDir(c.generationDir())
	if err != nil {
		return
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), generationPrefix) && e.Name() != name {
			_ = os.Remove(filepath.Join(c.generationDir(), e.Name()))
		}
	}
}

// errNoServer is a config that lacks the server Dockwell's routes go on.
const noServer = "caddy's configuration is missing the HTTP server for Dockwell's routes, so the change wasn't made. The agent loads its saved configuration again within a minute. If it doesn't, read Caddy's log with " + ingress.LogCommand

var errNoServer = resource.PlainlyBecause(resource.ReasonIngressConfig, noServer, errors.New(noServer))

// editServers applies an edit to the routes of Dockwell's servers, and puts each
// route on the one it belongs on: what takes no certificate on the plain HTTP
// server, and the rest on the other. What follows from the routes is set here too,
// so it can't fall out of step with them: whether HTTPS listens at all, what the
// plain HTTP server derives, and which proxies the servers trust. Everything else
// in them is left as it is.
func (c *Caddy) editServers(servers map[string]json.RawMessage, edit func([]json.RawMessage) ([]json.RawMessage, error), generation string) error {
	if len(servers[serverName]) == 0 {
		return errNoServer
	}
	all, others, err := routesIn(servers)
	if err != nil {
		return err
	}
	next, err := edit(all)
	if err != nil {
		return err
	}
	for i, raw := range next {
		r, ok := readRoute(raw)
		if !ok || r.Edited || r.Balance == nil || r.Balance.HealthURI == "" || r.Balance.HealthDial == c.fleetHealthAddress() {
			continue
		}
		// An initial bind retry changes only the active check dial. Keep the
		// staged files, routes and group names from the original edit.
		from, _ := json.Marshal(r.Balance.HealthDial)
		to, _ := json.Marshal(c.fleetHealthAddress())
		next[i] = bytes.Replace(raw, append([]byte(`"upstream":`), from...), append([]byte(`"upstream":`), to...), 1)
	}
	if err := c.editFleetHealth(servers, next); err != nil {
		return err
	}
	var secure []json.RawMessage
	plain := others
	for _, raw := range next {
		if onPlainServer(raw) {
			plain = append(plain, raw)
		} else {
			secure = append(secure, raw)
		}
	}
	trusted := trustedRanges(next)
	secure = withTrust(secure, len(trusted) > 0)
	if secure, err = withSecureNone(secure); err != nil {
		return err
	}
	if secure, err = withSpellings(secure, secureSpellingsID); err != nil {
		return err
	}
	plain = withTrust(plain, len(trusted) > 0)
	var tlsServer map[string]json.RawMessage
	if err := unmarshalIf(servers[serverName], &tlsServer); err != nil {
		return err
	}
	if err := c.setListen(tlsServer, secure); err != nil {
		return err
	}
	// The generation route goes on both, as a config on either can outlive a reload.
	// It names no host, so it doesn't make HTTPS listen.
	route, err := json.Marshal(generationRoute(generationRouteID, c.Runtime.Paths().Run, generation))
	if err != nil {
		return err
	}
	secure = append(secure, route)
	if err := setServerRoutes(tlsServer, secure, trusted); err != nil {
		return err
	}
	if servers[serverName], err = json.Marshal(tlsServer); err != nil {
		return err
	}
	if plain, err = withDerived(plain, secure); err != nil {
		return err
	}
	if plain, err = withSpellings(plain, plainSpellingsID); err != nil {
		return err
	}
	plain = challengesFirst(plain)
	if len(plain) == 0 && len(c.HTTPListen) == 0 {
		delete(servers, httpServerName)
		return nil
	}
	if route, err = json.Marshal(generationRoute(plainGenerationRouteID, c.Runtime.Paths().Run, generation)); err != nil {
		return err
	}
	plain = append(plain, route)
	plainServer := map[string]json.RawMessage{}
	if err := unmarshalIf(servers[httpServerName], &plainServer); err != nil {
		return err
	}
	if len(plainServer["listen"]) == 0 {
		if plainServer["listen"], err = json.Marshal(c.httpListenAddrs()); err != nil {
			return err
		}
	}
	if err := setServerRoutes(plainServer, plain, trusted); err != nil {
		return err
	}
	servers[httpServerName], err = json.Marshal(plainServer)
	if err != nil {
		return err
	}
	prefixes, err := proxyPrefixes(tlsServer)
	if err != nil {
		return err
	}
	if len(prefixes) > 0 {
		servers[httpServerName], err = proxyListener(servers[httpServerName], prefixes, false)
	}
	return err
}

// onPlainServer reports a route that goes on the plain HTTP server: the panel's
// rules, and Dockwell's routes that take no certificate.
func onPlainServer(raw json.RawMessage) bool {
	id := routeID(raw)
	if strings.HasPrefix(id, panelPlainPrefix) {
		return true
	}
	read, ok := readRoute(raw)
	return ok && read.Plain
}

// trustedRanges are the ranges any of Dockwell's routes trusts, sorted, for its
// servers. A route edited by hand gets no say in what they trust.
func trustedRanges(routes []json.RawMessage) []string {
	var out []string
	for _, raw := range routes {
		if read, ok := readRoute(raw); ok && !read.Edited {
			out = append(out, read.TrustedProxies...)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// withTrust has each of Dockwell's routes that trusts no proxy write over what
// Caddy keeps for a proxy, if its server trusts any. Caddy decides that per server,
// so what another route names would otherwise reach this one.
func withTrust(routes []json.RawMessage, serverTrusts bool) []json.RawMessage {
	for i, raw := range routes {
		read, ok := readRoute(raw)
		// A redirect sends nothing on, so what it believes reaches nobody, and its
		// headers are what it answers with.
		if !ok || read.Edited || read.Redirect != nil {
			continue
		}
		var r route
		if json.Unmarshal(raw, &r) != nil || len(r.Handle) == 0 {
			continue
		}
		// One with steps of its own decides for itself what it believes, whatever the
		// server trusts, and only needs its own name written.
		want := ownName(clientAddress(), read.Domain)
		switch {
		case believes(read):
			want = ownName(believingAddress(), read.Domain)
		case serverTrusts:
			want = ownName(distrustingAddress(), read.Domain)
		}
		want = guarded(want, read)
		last := &r.Handle[len(r.Handle)-1]
		have, err1 := json.Marshal(last.Headers)
		ours, err2 := json.Marshal(want)
		if err1 != nil || err2 != nil || sameJSON(have, ours) {
			continue
		}
		last.Headers = want
		if b, err := json.Marshal(r); err == nil {
			routes[i] = b
		}
	}
	return routes
}

// setListen has the HTTPS server listen if it serves any name, and bind nothing if
// not, as a server behind a tunnel needs no port 443. A route with no host names
// nothing to serve, as with what closes the rest, or says something of every
// response. Caddy applies no automatic HTTPS to a server with no port but the plain
// HTTP one, so with none it asks for no certificate and makes no ACME account. A
// listen address changed by hand stays, while it listens at all.
func (c *Caddy) setListen(server map[string]json.RawMessage, routes []json.RawMessage) error {
	serves := slices.ContainsFunc(routes, namesAHost)
	var listen []string
	if err := unmarshalIf(server["listen"], &listen); err != nil {
		return err
	}
	switch {
	case !serves:
		listen = []string{}
	case len(listen) == 0:
		listen = c.httpsListenAddrs()
	}
	var err error
	server["listen"], err = json.Marshal(listen)
	return err
}

// namesAHost reports a route that matches a name, under any of its matchers.
func namesAHost(raw json.RawMessage) bool {
	var r struct {
		Match []struct {
			Host []string `json:"host"`
		} `json:"match"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return false
	}
	return slices.ContainsFunc(r.Match, func(m struct {
		Host []string `json:"host"`
	},
	) bool {
		return len(m.Host) > 0
	})
}

// setServerRoutes puts routes on a server, in the order Caddy should try them, with
// the ranges it trusts. Strict reads X-Forwarded-For from the right: Caddy's default
// takes its leftmost address, which is whatever the client sent, through any proxy
// that appends to the header, as Cloudflare does.
func setServerRoutes(server map[string]json.RawMessage, routes []json.RawMessage, trusted []string) error {
	if routes == nil {
		routes = []json.RawMessage{} // "null" isn't a list of routes
	}
	sortRoutes(routes)
	var err error
	if server["routes"], err = json.Marshal(routes); err != nil {
		return err
	}
	if len(trusted) == 0 {
		delete(server, "trusted_proxies")
		delete(server, "trusted_proxies_strict")
		return nil
	}
	if server["trusted_proxies"], err = json.Marshal(map[string]any{"source": "static", "ranges": trusted}); err != nil {
		return err
	}
	server["trusted_proxies_strict"], err = json.Marshal(1)
	return err
}

// withDerived adds what the plain HTTP server's routes need, given those on the
// HTTPS server. What closes routes there says 503 for their domains alone, as the
// panel's domain and those with certificates still redirect. And a name with no
// route gets a 404, as Caddy would otherwise answer an empty 200, which reads as a
// site that works. It goes last, so what Caddy adds for a domain's redirect comes
// ahead of it.
func withDerived(plain, secure []json.RawMessage) ([]json.RawMessage, error) {
	// A route's own reach goes with what closes it: anyone it doesn't answer gets what
	// a name with no route gets, closed or not, so it can't tell the route is there.
	var reached []matcher
	for _, raw := range plain {
		read, ok := readRoute(raw)
		if !ok || !read.Plain {
			continue
		}
		m := matcher{Host: []string{read.Domain}, RemoteIP: reachOf(read)}
		if !slices.ContainsFunc(reached, func(o matcher) bool { return slices.Equal(o.Host, m.Host) && reflect.DeepEqual(o.RemoteIP, m.RemoteIP) }) {
			reached = append(reached, m)
		}
	}
	if len(reached) == 0 {
		return plain, nil
	}
	if slices.ContainsFunc(secure, func(raw json.RawMessage) bool { return routeID(raw) == closedRouteID }) {
		closed, err := closedRouteFor(reached)
		if err != nil {
			return nil, err
		}
		plain = append(plain, closed)
	}
	none, err := json.Marshal(map[string]any{
		"@id": plainNoneID, "terminal": true,
		"handle": noSite,
	})
	if err != nil {
		return nil, err
	}
	return append(plain, none), nil
}

// noSite answers for what no route covers, as Caddy would otherwise answer an empty
// 200, which reads as a site that works.
var noSite = []map[string]any{{
	"handler": "static_response", "status_code": http.StatusNotFound,
	"body":    "There's no site at this address.\n",
	"headers": map[string][]string{"Content-Type": {"text/plain; charset=utf-8"}, "Cache-Control": {"no-store"}, ingress.NoSiteHeader: {"1"}},
}}

// asSentFine is every request target a domain with a private route takes, as the
// client wrote it ({http.request.orig_uri}), before Caddy decodes it or resolves dot
// segments: "*", or a path, in origin form or after a scheme and host, with any query.
// Each segment is letters, digits, "-_~.!$&'()*+,=:@|^[]" and percent-encoded bytes
// of 0x80 and up, and doesn't end in ".". So it has no ";", "\", "#", control byte,
// raw byte past ASCII, ASCII byte written as %XX, "." or ".." segment, segment with
// a trailing dot, or "//" to start. Caddy's matchers see the path cleaned, as /x/;/../admin is
// /admin to a path matcher and /x/..;/admin goes on as it is, while Tomcat, Jetty and
// Undertow take ";x" off each segment before they resolve "..", IIS reads "\" as "/",
// and Windows takes trailing dots off, so an app behind can read either as another
// route's path (#606's review, H2). Checked on Caddy 2.11.7, whose vars_regexp reads
// the placeholder as it is, with nothing in it expanded.
const asSentFine = `^(?:\*|(?:[A-Za-z][A-Za-z0-9+.\-]*://[^/?#]*)?/(?:` + segment + `(?:/(?:` + segment + `)?)*)?(?:\?.*)?)$`

// segment is a path segment as asSentFine takes it: not empty, and not ending in ".".
// Only the root is "/" with nothing after it, so a path never starts "//", which
// Python's urlparse and Node's URL read as a host and the rest as the path, as
// //a/admin is /admin to them (#606's last check, M1).
const segment = `(?:` + segmentByte + `|\.)*` + segmentByte

// segmentByte is a byte of a path segment, as asSentFine takes it, other than ".".
const segmentByte = `(?:[A-Za-z0-9\-_~!$&'()*+,=:@|^\[\]]|%[89A-Fa-f][0-9A-Fa-f])`

// decodedOdd matches a decoded path ({http.request.orig_uri.path}) with what an app
// may read as something else, which asSentFine can't see in its percent-encoding:
// bytes that aren't UTF-8, such as an overlong "/" (%c0%af), which Go reads as
// U+FFFD; a control character; a character no one sees, such as a zero-width space;
// a full-width or other look-alike of "/", "\\", "." or "..", which some servers
// fold to ASCII, "‥", "︰", "…" and "︙" among them (#606's last check, L1); tag
// characters, variation selectors and Hangul fillers, which show as nothing; Unicode
// white space at the end of a segment, which Windows takes off; and ":$", as NTFS
// names a file's stream. Joiners (U+200C, U+200D) are letters' own in Persian and
// Indic text, and U+FE0E and U+FE0F an emoji's, so they stay.
const decodedOdd = `[\x{FFFD}\p{Cc}\x{00AD}\x{061C}\x{180E}\x{200B}\x{200E}\x{200F}\x{202A}-\x{202E}\x{2060}-\x{206F}\x{FEFF}\x{FFF9}-\x{FFFB}` +
	`\x{FF0F}\x{FF3C}\x{FF0E}\x{2215}\x{2216}\x{2044}\x{FE68}\x{FE52}\x{29F5}\x{29F8}\x{29F9}\x{2024}\x{2025}\x{2026}\x{FE19}\x{FE30}\x{00A5}\x{20A9}` +
	`\x{E0001}\x{E0020}-\x{E007F}\x{FE00}-\x{FE0D}\x{E0100}-\x{E01EF}\x{115F}\x{1160}\x{3164}\x{FFA0}]|\p{Z}(?:/|$)|:\$`

// spelledOdd is the 400 for a request target asSentFine refuses, or decodedOdd finds.
var spelledOdd = []map[string]any{{
	"handler": "static_response", "status_code": http.StatusBadRequest,
	"body":    "This site doesn't take this address as written: part of it could be read as another path.\n",
	"headers": map[string][]string{"Content-Type": {"text/plain; charset=utf-8"}, "Cache-Control": {"no-store"}},
}}

// withSpellings answers 400, ahead of all its routes, to a request on a domain with a
// private route and another route, root included, whose target an app could read as
// another route's path: one asSentFine refuses, as the client wrote it, or one
// decodedOdd finds. So no public route on the domain carries a private path's other
// spelling, nor a private root's one below a public path, as /api/..;/secret would.
// A domain with one route, or none private, is as it was. On the plain HTTP server it
// answers only what the domain's routes answer, so anyone else still can't tell
// they're there.
func withSpellings(list []json.RawMessage, id string) ([]json.RawMessage, error) {
	routes := map[string]int{}
	var private []string
	for _, raw := range list {
		read, ok := readRoute(raw)
		if !ok {
			continue
		}
		routes[read.Domain]++
		if !read.Edited && keepsOut(read) && !slices.Contains(private, read.Domain) {
			private = append(private, read.Domain)
		}
	}
	domains := slices.DeleteFunc(private, func(d string) bool { return routes[d] < 2 })
	if len(domains) == 0 {
		return list, nil
	}
	slices.Sort(domains)
	fine := matcher{VarsRegexp: map[string]pattern{"{http.request.orig_uri}": {Pattern: asSentFine}}}
	odd := map[string]pattern{"{http.request.orig_uri.path}": {Pattern: decodedOdd}}
	var reached []matcher
	for _, raw := range list {
		read, ok := readRoute(raw)
		if !ok || read.Edited || !slices.Contains(domains, read.Domain) {
			continue
		}
		at := matcher{Host: []string{read.Domain}}
		if read.Plain {
			at.Protocol, at.RemoteIP = plainProtocol, reachOf(read)
		}
		notFine, decoded := at, at
		notFine.Not, decoded.VarsRegexp = []matcher{fine}, odd
		for _, m := range []*matcher{&notFine, &decoded} {
			if !slices.ContainsFunc(reached, func(o matcher) bool { return reflect.DeepEqual(o, *m) }) {
				reached = append(reached, *m)
			}
		}
	}
	route, err := json.Marshal(map[string]any{"@id": id, "terminal": true, "match": reached, "handle": spelledOdd})
	if err != nil {
		return nil, err
	}
	return append(list, route), nil
}

// withSecureNone has a domain with a certificate answer a 404 for a path none of its
// routes covers, as with a route to /api alone. It's for those domains alone, so it
// says nothing of the panel's, or of what isn't Dockwell's.
func withSecureNone(secure []json.RawMessage) ([]json.RawMessage, error) {
	var domains []string
	for _, raw := range secure {
		if read, ok := readRoute(raw); ok && !read.Edited && !slices.Contains(domains, read.Domain) {
			domains = append(domains, read.Domain)
		}
	}
	if len(domains) == 0 {
		return secure, nil
	}
	slices.Sort(domains)
	none, err := json.Marshal(map[string]any{
		"@id": secureNoneID, "terminal": true,
		"match":  []matcher{{Host: domains}},
		"handle": noSite,
	})
	if err != nil {
		return nil, err
	}
	return append(secure, none), nil
}

// sortRoutes puts what is most specific first, as Caddy takes the first route
// that matches: the panel, routes that aren't Dockwell's, what closes the rest,
// then each domain's longest paths first, and last what answers for a name with no
// route. It is stable, so a config reads the same each time.
func sortRoutes(routes []json.RawMessage) {
	type key struct {
		rank         int
		domain, path string
	}
	keyOf := func(raw json.RawMessage) key {
		id := routeID(raw)
		switch {
		case isGeneration(id):
			return key{rank: -1}
		case strings.HasPrefix(id, panelRouteID):
			return key{rank: 0}
		case !strings.HasPrefix(id, "dockwell."):
			return key{rank: 1}
		case id == closedRouteID, id == plainClosedID:
			return key{rank: 2}
		case id == secureSpellingsID, id == plainSpellingsID:
			return key{rank: 3}
		case id == plainNoneID, id == secureNoneID:
			return key{rank: 5}
		}
		r, _ := readRoute(raw)
		return key{rank: 4, domain: r.Domain, path: r.Path}
	}
	type keyed struct {
		raw json.RawMessage
		key key
	}
	// Reading a route is the most of this, so each is read once.
	list := make([]keyed, len(routes))
	for i, raw := range routes {
		list[i] = keyed{raw, keyOf(raw)}
	}
	slices.SortStableFunc(list, func(a, b keyed) int {
		ka, kb := a.key, b.key
		switch {
		case ka.rank != kb.rank:
			return ka.rank - kb.rank
		case ka.rank != 4:
			return 0
		case ka.domain != kb.domain:
			return strings.Compare(ka.domain, kb.domain)
		case len(ka.path) != len(kb.path):
			return len(kb.path) - len(ka.path)
		}
		return strings.Compare(ka.path, kb.path)
	})
	for i := range list {
		routes[i] = list[i].raw
	}
}

// projectOf is the environment in a route's ID, ingress.RouteID.
func projectOf(id string) string {
	parts := strings.SplitN(id, ".", 3)
	if len(parts) != 3 {
		return ""
	}
	return parts[1]
}

// replacedBy reports a route of Dockwell's that can't stand beside r, and is left
// from before: the engine lets one route hold a domain and path, and one
// environment hold a domain, across an install. So another route for r's domain
// and path, or for its domain from another environment, is what another control
// plane or an older database left. It would otherwise stay ahead of r and go on
// serving, while r's plan applied and verified.
func replacedBy(raw json.RawMessage, r ingress.Route) bool {
	old, ok := readRoute(raw)
	if !ok || old.ID == r.ID || old.Domain != r.Domain {
		return false
	}
	return old.Path == r.Path || projectOf(old.ID) != projectOf(r.ID)
}

// PutRoute adds a route, or changes the one with its ID, in one reload, and
// takes out any left from before that it can't stand beside.
func (c *Caddy) PutRoute(ctx context.Context, r ingress.Route) error {
	if r.Preview {
		if err := c.previewMetrics(ctx); err != nil {
			return err
		}
	}
	r, err := c.throughFile(ctx, r)
	if err != nil {
		return err
	}
	body, err := json.Marshal(written(r))
	if err != nil {
		return err
	}
	if c.alreadySo(ctx, map[string]json.RawMessage{r.ID: body}) {
		return nil
	}
	return c.mutate(ctx, func(routes []json.RawMessage) ([]json.RawMessage, error) {
		routes = slices.DeleteFunc(routes, func(raw json.RawMessage) bool { return replacedBy(raw, r) })
		for i := range routes {
			if routeID(routes[i]) == r.ID {
				routes[i] = body
				return routes, nil
			}
		}
		return append(routes, body), nil
	})
}

// PutRoutes changes several routes as one change. A rollout's changes only what
// each dials, which reloads nothing. Anything else is one reload, as reloads close
// together are what the next catches clients coming back from (newGeneration).
func (c *Caddy) PutRoutes(ctx context.Context, list []ingress.Route) error {
	bodies := make(map[string]json.RawMessage, len(list))
	order := make([]string, 0, len(list))
	for i := range list {
		r, err := c.throughFile(ctx, list[i])
		if err != nil {
			return err
		}
		body, err := json.Marshal(written(r))
		if err != nil {
			return err
		}
		bodies[r.ID] = body
		order = append(order, r.ID)
	}
	if c.alreadySo(ctx, bodies) {
		return nil
	}
	return c.mutate(ctx, func(routes []json.RawMessage) ([]json.RawMessage, error) {
		done := map[string]bool{}
		for i := range routes {
			if body, ok := bodies[routeID(routes[i])]; ok {
				routes[i] = body
				done[routeID(routes[i])] = true
			}
		}
		for _, id := range order {
			if !done[id] {
				routes = append(routes, bodies[id])
			}
		}
		return routes, nil
	})
}

// DeleteRoute removes a route, if Caddy has it. With Caddy down it comes out of
// the last config, which is what Caddy serves when it starts again, so a route
// can always be removed: starting Caddy for it may be just what another proxy on
// the ports stops. A Caddy that runs and doesn't answer, as under docker pause,
// would write its own config back over that, so that says what to do instead.
func (c *Caddy) DeleteRoute(ctx context.Context, id string) error {
	err := c.deleteRoute(ctx, id)
	if err == nil {
		// Nothing dials it now, and a route of its name writes it anew.
		_ = removeIn(c.runDir(), filepath.Join(upstreamsDir, id))
		// Drop any temporary forced-renewal certificate pin whose domain has no
		// remaining HTTPS route on this server (N1).
		if routes, rerr := c.Routes(ctx); rerr == nil {
			var activeHTTPS []string
			for i := range routes {
				if !routes[i].Plain && !slices.Contains(activeHTTPS, routes[i].Domain) {
					activeHTTPS = append(activeHTTPS, routes[i].Domain)
				}
			}
			_ = c.PruneRenewedCerts(ctx, activeHTTPS)
		}
	}
	return err
}

func (c *Caddy) deleteRoute(ctx context.Context, id string) error {
	err := c.mutate(ctx, func(routes []json.RawMessage) ([]json.RawMessage, error) {
		return slices.DeleteFunc(routes, func(raw json.RawMessage) bool { return routeID(raw) == id }), nil
	})
	if !errors.Is(err, errDown) || answeredByAnother(err) {
		return err
	}
	st, serr := c.Runtime.Status(ctx)
	if serr != nil {
		return serr
	}
	if st.Running {
		return fmt.Errorf("caddy is running and isn't answering, so it can't remove the route: it would write its config back when it wakes. If it is paused, run docker unpause %s; otherwise run docker restart %s, and remove the route again", ingress.ContainerName, ingress.ContainerName)
	}
	return c.editLastConfig(func(routes []json.RawMessage) []json.RawMessage {
		return slices.DeleteFunc(routes, func(raw json.RawMessage) bool { return routeID(raw) == id })
	})
}

// closedRoute answers every request that reaches it with 503. It has no
// matcher, and comes ahead of Dockwell's routes, so what they dial is never
// dialled. Certificates come from the names in those routes, which stay. The
// routes on the plain HTTP server get theirs from this (closedRouteFor).
func closedRoute() ([]byte, error) { return json.Marshal(closedBody(closedRouteID, nil)) }

// closedRouteFor is closedRoute for what these match alone.
func closedRouteFor(match []matcher) ([]byte, error) {
	return json.Marshal(closedBody(plainClosedID, match))
}

func closedBody(id string, match []matcher) map[string]any {
	body := map[string]any{
		"@id": id, "terminal": true,
		"handle": []map[string]any{{
			"handler": "static_response", "status_code": http.StatusServiceUnavailable,
			"body":    "This site can't be reached right now. Try again in a little while.\n",
			"headers": map[string][]string{"Content-Type": {"text/plain; charset=utf-8"}, "Cache-Control": {"no-store"}, "Retry-After": {"60"}},
		}},
	}
	if len(match) > 0 {
		body["match"] = match
	}
	return body
}

// SetClosed has every route answer 503, or takes that away, if it isn't so
// already. With Caddy down, it goes in the last config, which is what Caddy
// serves when it starts again.
func (c *Caddy) SetClosed(ctx context.Context, closed bool) error {
	raw, up, err := c.rawRoutes(ctx)
	if err != nil {
		return err
	}
	if slices.ContainsFunc(raw, func(r json.RawMessage) bool { return routeID(r) == closedRouteID }) == closed {
		return nil
	}
	body, err := closedRoute()
	if err != nil {
		return err
	}
	edit := func(routes []json.RawMessage) []json.RawMessage {
		routes = slices.DeleteFunc(routes, func(r json.RawMessage) bool { return routeID(r) == closedRouteID })
		if closed {
			routes = append(routes, body)
		}
		return routes
	}
	if !up {
		return c.editLastConfig(edit)
	}
	return c.mutate(ctx, func(routes []json.RawMessage) ([]json.RawMessage, error) { return edit(routes), nil })
}

// SetPanel makes Caddy serve the panel's site, or stop, if it isn't already.
func (c *Caddy) SetPanel(ctx context.Context, panel *ingress.PanelSite) error {
	raw, up, err := c.rawRoutes(ctx)
	if err != nil || !up {
		return err
	}
	if err := c.setPanelCert(ctx, panel); err != nil {
		return err
	}
	i := slices.IndexFunc(raw, func(r json.RawMessage) bool { return routeID(r) == panelRouteID })
	var want []byte
	if panel != nil {
		if want, err = json.Marshal(panelRoute(panel, filepath.Join(c.Runtime.Paths().Run, panelSocketName))); err != nil {
			return err
		}
	}
	if (panel == nil && i < 0) || (i >= 0 && panel != nil && sameJSON(raw[i], want)) {
		return nil
	}
	return c.mutate(ctx, func(routes []json.RawMessage) ([]json.RawMessage, error) {
		routes = slices.DeleteFunc(routes, func(r json.RawMessage) bool { return strings.HasPrefix(routeID(r), panelRouteID) })
		if panel == nil {
			return routes, nil
		}
		routes = append(routes, want)
		for _, rule := range plainHTTPRules(panel) {
			b, err := json.Marshal(rule)
			if err != nil {
				return nil, err
			}
			routes = append(routes, b)
		}
		return routes, nil
	})
}

// panelCertTag marks the certificate loaded for the panel, among any others.
const panelCertTag = "dockwell.panel"

// setPanelCert loads the certificate the panel has, so that moving behind Caddy
// can't take a working panel dark, or drops it once Caddy has its own. It lives in
// Caddy's config, in PEM, like what is in Caddy's data directory, rather than in
// a file whose going missing would stop Caddy starting.
func (c *Caddy) setPanelCert(ctx context.Context, panel *ingress.PanelSite) error {
	isOurs := func(cert map[string]any) bool { return tagged(cert, panelCertTag) }
	changed, err := c.editLoaded(ctx, func(loaded []map[string]any) []map[string]any {
		has := slices.ContainsFunc(loaded, isOurs)
		want := panel != nil && panel.Cert != nil
		if want {
			if _, own := c.issued(panel.Domain); own {
				want = false
			}
		}
		if want == has {
			return loaded
		}
		loaded = slices.DeleteFunc(loaded, isOurs)
		if want {
			loaded = append(loaded, map[string]any{"certificate": string(panel.Cert.Chain), "key": string(panel.Cert.Key), "tags": []any{panelCertTag}})
		}
		return loaded
	})
	if err != nil {
		return fmt.Errorf("can't change the panel's certificate in Caddy: %w", err)
	}
	if changed {
		c.keepRunning(ctx)
	}
	return nil
}

// tagged says whether a loaded certificate carries tag.
func tagged(cert map[string]any, tag string) bool {
	tags, _ := cert["tags"].([]any)
	return slices.Contains(tags, any(tag))
}

// editLoaded edits the certificates loaded into Caddy's config, in PEM, and says
// whether that changed them.
func (c *Caddy) editLoaded(ctx context.Context, edit func([]map[string]any) []map[string]any) (bool, error) {
	const path = "/config/apps/tls"
	b, _, err := c.call(ctx, http.MethodGet, path, nil, nil)
	var ae *adminError
	if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || strings.Contains(ae.Message, "invalid traversal path")) {
		b, err = []byte("null"), nil
	}
	if err != nil {
		return false, err
	}
	tlsApp := map[string]json.RawMessage{}
	if !bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		if err := json.Unmarshal(b, &tlsApp); err != nil {
			return false, fmt.Errorf("can't read Caddy's TLS config: %w", err)
		}
	}
	certs := map[string]json.RawMessage{}
	if err := unmarshalIf(tlsApp["certificates"], &certs); err != nil {
		return false, err
	}
	var loaded []map[string]any
	if err := unmarshalIf(certs["load_pem"], &loaded); err != nil {
		return false, err
	}
	before, err := json.Marshal(loaded)
	if err != nil {
		return false, err
	}
	loaded = edit(loaded)
	after, err := json.Marshal(loaded)
	if err != nil {
		return false, err
	}
	if sameJSON(before, after) {
		return false, nil
	}
	if len(loaded) == 0 {
		delete(certs, "load_pem")
	} else {
		certs["load_pem"] = after
	}
	if len(certs) == 0 {
		delete(tlsApp, "certificates")
	} else if tlsApp["certificates"], err = json.Marshal(certs); err != nil {
		return false, err
	}
	if len(tlsApp) == 0 {
		_, _, err = c.call(ctx, http.MethodDelete, path, nil, nil)
		return true, err
	}
	body, err := json.Marshal(tlsApp)
	if err != nil {
		return false, err
	}
	_, _, err = c.call(ctx, http.MethodPost, path, body, nil)
	return true, err
}

// dnsCertTag marks the certificates the control plane proved by DNS-01 among those
// loaded, each with its ID too.
const dnsCertTag = "dockwell.dns"

// SetCertificates loads the certificates the control plane proved by DNS-01 into
// Caddy's load_pem, each tagged with its ID, and lists the names they serve in
// Dockwell's server's automatic_https.skip_certificates, so Caddy asks no CA for
// those (ADR 0088). Caddy keeps both in its last config, and the agent's copy of it
// follows.
func (c *Caddy) SetCertificates(ctx context.Context, certs []ingress.DNSCert, skip []string) error {
	skipSet := make(map[string]bool, len(skip))
	for _, s := range skip {
		skipSet[strings.ToLower(strings.TrimSpace(s))] = true
	}
	isOurs := func(cert map[string]any) bool { return tagged(cert, dnsCertTag) }
	isOverriddenRenewed := func(cert map[string]any) bool {
		if len(skipSet) == 0 || !tagged(cert, renewedCertTag) {
			return false
		}
		if dom := renewedTagDomain(cert); dom != "" && skipSet[dom] {
			return true
		}
		return false
	}
	loadedChanged, err := c.editLoaded(ctx, func(loaded []map[string]any) []map[string]any {
		loaded = slices.DeleteFunc(loaded, func(cert map[string]any) bool {
			return isOurs(cert) || isOverriddenRenewed(cert)
		})
		for i := range certs {
			loaded = append(loaded, map[string]any{
				"certificate": string(certs[i].Chain), "key": string(certs[i].Key),
				"tags": []any{dnsCertTag, dnsCertTag + "." + certs[i].ID},
			})
		}
		return loaded
	})
	if err != nil {
		return fmt.Errorf("can't load the certificates by DNS into Caddy: %w", err)
	}
	skipChanged, err := c.setSkip(ctx, skip)
	if err != nil {
		return fmt.Errorf("can't have Caddy leave the names served by DNS to their certificates: %w", err)
	}
	policyChanged := false
	if len(skipSet) > 0 {
		if changed, perr := c.dropRenewedPolicies(ctx, skipSet); perr != nil {
			return fmt.Errorf("can't clear forced-renewal certificate selection for custom/DNS-01 domains: %w", perr)
		} else {
			policyChanged = changed
		}
	}
	if loadedChanged || skipChanged || policyChanged {
		c.keepRunning(ctx)
	}
	return nil
}

// setSkip sets the names Caddy gets no certificate of its own for, on Dockwell's
// server, and says whether that changed them. A config with no such server yet has
// nothing to serve them on.
func (c *Caddy) setSkip(ctx context.Context, skip []string) (bool, error) {
	path := serversPath + "/" + serverName + "/automatic_https"
	b, _, err := c.call(ctx, http.MethodGet, path, nil, nil)
	var ae *adminError
	if errors.As(err, &ae) && (ae.Status == http.StatusNotFound || strings.Contains(ae.Message, "invalid traversal path")) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	auto := map[string]json.RawMessage{}
	if !bytes.Equal(bytes.TrimSpace(b), []byte("null")) {
		if err := json.Unmarshal(b, &auto); err != nil {
			return false, fmt.Errorf("can't read Caddy's automatic HTTPS config: %w", err)
		}
	}
	var had []string
	if err := unmarshalIf(auto["skip_certificates"], &had); err != nil {
		return false, err
	}
	if slices.Equal(had, skip) {
		return false, nil
	}
	if len(skip) == 0 {
		delete(auto, "skip_certificates")
	} else if auto["skip_certificates"], err = json.Marshal(skip); err != nil {
		return false, err
	}
	body, err := json.Marshal(auto)
	if err != nil {
		return false, err
	}
	_, _, err = c.call(ctx, http.MethodPost, path, body, nil)
	return true, err
}

func sameJSON(a, b []byte) bool {
	var ma, mb any
	if json.Unmarshal(a, &ma) != nil || json.Unmarshal(b, &mb) != nil {
		return false
	}
	ca, _ := json.Marshal(ma)
	cb, _ := json.Marshal(mb)
	return bytes.Equal(ca, cb)
}

// InFlight says how many connections are open to an upstream, or to an address on
// any port, as the kernel has them, from the server's own network namespace, which
// is Caddy's: it runs on the host's network, as this agent does. Caddy's own count is
// by what a config says to dial, which for a route that dials through a file is every
// container it has ever sent to. A connection with no request on it closes within
// upstreamIdle, so what is left is what is on its way. A request's connection may open
// a moment after a route moves, which is why Drain reads twice.
func (c *Caddy) InFlight(_ context.Context, up string) (int, error) {
	host, port, hasPort := strings.Cut(up, ":")
	address, err := netip.ParseAddr(host)
	if err != nil || !address.Is4() {
		return 0, fmt.Errorf("%s isn't an IPv4 address, which is all the ingress network has", up)
	}
	// The kernel writes an address in the host's order: little-endian here, as on
	// every architecture Dockwell ships for.
	b := address.As4()
	remote := fmt.Sprintf("%02X%02X%02X%02X:", b[3], b[2], b[1], b[0])
	if hasPort {
		number, err := strconv.ParseUint(port, 10, 16)
		if err != nil {
			return 0, fmt.Errorf("%s isn't a port: %w", port, err)
		}
		remote += fmt.Sprintf("%04X", number)
	}
	table := c.procNetTCP
	if table == "" {
		table = "/proc/net/tcp"
	}
	f, err := os.Open(table) //nolint:gosec // the kernel's own table, or a test's
	if err != nil {
		return 0, fmt.Errorf("can't read the server's connections: %w", err)
	}
	defer f.Close()
	const established = "01"
	n := 0
	scan := bufio.NewScanner(f)
	for scan.Scan() {
		fields := strings.Fields(scan.Text())
		if len(fields) > 3 && strings.HasPrefix(fields[2], remote) && fields[3] == established {
			n++
		}
	}
	if err := scan.Err(); err != nil {
		return 0, fmt.Errorf("can't read the server's connections: %w", err)
	}
	return n, nil
}

// Retry starts a pending or failed certificate's next try now. Caddy takes
// the same config again only when told to, and a reload starts what it
// manages anew.
func (c *Caddy) Retry(ctx context.Context) error {
	servers, etag, up, err := c.readServers(ctx)
	if err != nil || !up || servers == nil {
		return err
	}
	body, err := json.Marshal(servers)
	if err != nil {
		return err
	}
	_, _, err = c.call(ctx, http.MethodPatch, serversPath, body, http.Header{"Cache-Control": {"must-revalidate"}, "If-Match": {etag}})
	// Changed meanwhile: that was a reload too, and starts what this would.
	var ae *adminError
	if errors.As(err, &ae) && ae.Status == http.StatusPreconditionFailed {
		return nil
	}
	return err
}

// Certificates says where each domain's certificate stands: issued if one is
// on disk and hasn't expired, and otherwise as Caddy's log says.
func (c *Caddy) Certificates(ctx context.Context, domains []string) (map[string]ingress.CertState, error) {
	c.logMu.Lock()
	defer c.logMu.Unlock()
	if err := c.log.read(filepath.Join(c.dataDir(), tlsLogName)); err != nil {
		return nil, err
	}
	out := make(map[string]ingress.CertState, len(domains))
	for _, d := range domains {
		st := c.log.state(d)
		if meta, ok := c.readIssuedCert(d, false); ok && meta.NotAfter.After(time.Now()) {
			st.Phase, st.NotAfter = ingress.CertIssued, meta.NotAfter
			st.NotBefore, st.Issuer, st.Subject, st.SANs = meta.NotBefore, meta.Issuer, meta.Subject, meta.SANs
		}
		out[d] = st
	}
	return out, nil
}

// issuerDirs bounds how many certificate authorities' directories are looked in.
// A server has used one or two, and these are Caddy's to fill.
const issuerDirs = 64

// issued finds a domain's certificate in Caddy's storage, one directory for
// each CA it has used, and the latest that hasn't expired. It reads through
// nothing Caddy could have left there: only regular files, of a bounded size,
// inside its data directory.
func (c *Caddy) issued(domain string) (time.Time, bool) { //nolint:unparam // expiry time retained for existing signature
	var best time.Time
	root, err := os.OpenRoot(c.dataDir())
	if err != nil {
		return best, false
	}
	defer root.Close()
	const certificates = "caddy/certificates"
	// Never waiting on a FIFO Caddy left there, which would hold up the agent with
	// its lock held, and again after every restart.
	dir, err := root.OpenFile(certificates, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_DIRECTORY, 0)
	if err != nil {
		return best, false
	}
	defer dir.Close()
	issuers, err := dir.ReadDir(issuerDirs)
	if err != nil {
		return best, false
	}
	for _, issuer := range issuers {
		name := filepath.Join(certificates, issuer.Name(), domain, domain+".crt")
		f, err := openRegular(root, name)
		if err != nil {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(f, maxCertFile))
		_ = f.Close()
		if err != nil {
			continue
		}
		block, _ := pem.Decode(b)
		if block == nil {
			continue
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err == nil && cert.NotAfter.After(best) {
			best = cert.NotAfter
		}
	}
	return best, best.After(time.Now())
}

// upstreamsPath is where Caddy says how each upstream stands.
const upstreamsPath = "/reverse_proxy/upstreams"

// UpstreamFails says how many requests each upstream failed in the last countFor,
// as Caddy counts them for a fleet route's passive check (ADR 0120).
func (c *Caddy) UpstreamFails(ctx context.Context) (map[string]int, error) {
	b, _, err := c.call(ctx, http.MethodGet, upstreamsPath, nil, nil)
	if err != nil {
		return nil, err
	}
	var list []struct {
		Address string `json:"address"`
		Fails   int    `json:"fails"`
	}
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("can't read how Caddy's upstreams stand: %w", err)
	}
	out := make(map[string]int, len(list))
	for _, u := range list {
		out[u.Address] = u.Fails
	}
	return out, nil
}
