// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dockwell/dockwell/internal/agent"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/https"
	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/ingress/caddy"
	"github.com/dockwell/dockwell/internal/serve"
)

// noticeLasts is how long an old control server says where the panel went,
// while the move isn't confirmed: long enough for DNS, or a tunnel, to follow.
const noticeLasts = 7 * 24 * time.Hour

// runMovedAgent runs the agent of a server that joined a control plane, or of an
// old control server the control plane moved away from, which says where the
// panel went on the addresses the panel had, while the move's notice lasts
// (ADR 0126).
func runMovedAgent(ctx context.Context, stdio IO, g *globalFlags, logger *slog.Logger, dir datadir.Dir, id *enroll.Identity, build buildinfo.Info) error {
	if controlmove.PendingUndoStatus(dir.Root) == "" {
		controlmove.SweepMoved(dir.Agent(), time.Now())
	}
	var wg sync.WaitGroup
	defer wg.Wait()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var restored atomic.Bool
	wg.Go(func() {
		hostname, _ := os.Hostname()
		if controlmove.KeepUndoing(ctx, controlmove.UndoConfig{Dir: dir, Hostname: hostname}, 0) {
			restored.Store(true)
			cancel()
		}
	})
	finish := func(err error) error {
		if restored.Load() {
			return errRestart
		}
		return err
	}
	n, ok := controlmove.LatestNotice(dir.Agent())
	pending := controlmove.PendingUndoStatus(dir.Root)
	if !ok || pending == "" && (!controlmove.WayBackOpen(dir.Agent(), n.Move) || time.Since(n.MovedAt) > noticeLasts) {
		return finish(runAgentAlone(ctx, stdio, g, logger, dir, id, build))
	}
	var addr panelAddress
	_ = json.Unmarshal([]byte(n.PanelAddress), &addr)
	page := pendingMovePage(n, dir.Root)
	serveNotice := func(name string, ln net.Listener, opts serve.Options) {
		opts.Name, opts.Logger = name, logger
		wg.Go(func() {
			if err := serve.Serve(ctx, ln, page, opts); err != nil {
				logger.Warn("stopped saying where the panel went", slog.String("listener", name), slog.String("error", err.Error()))
			}
		})
	}
	loopback := net.JoinHostPort(cmpOr(addr.Host, "127.0.0.1"), cmpOr(addr.Port, "7600"))
	if ln, err := serve.Listen(ctx, loopback); err == nil {
		serveNotice("moved-notice", ln, serve.Options{})
	} else {
		logger.Info("can't say where the panel went on its old loopback address", slog.String("address", loopback), slog.String("error", err.Error()))
	}
	var panel *ingress.Panel
	if addr.Domain != "" && !addr.BehindProxy {
		acme, err := https.NewACME(https.ACMEConfig{
			Domain: addr.Domain, CacheDir: filepath.Join(dir.Agent(), agent.MovedFolder, "acme"),
			DirectoryURL: stdio.Getenv(envACMEDirectory), HTTPSPort: cmpOr(addr.HTTPSPort, "443"),
		})
		switch {
		case err != nil:
			logger.Warn("can't say where the panel went on its domain", slog.String("domain", addr.Domain), slog.String("error", err.Error()))
		case ingress.Active(dir.Ingress()):
			// This server's proxy holds ports 80 and 443, and goes on sending the
			// panel's domain here, to the notice.
			panel = &ingress.Panel{Domain: addr.Domain, Certificate: func(ctx context.Context) (*ingress.PanelCert, error) {
				chain, key, err := acme.Current(ctx)
				if err != nil || chain == nil {
					return nil, err
				}
				return &ingress.PanelCert{Chain: chain, Key: key}, nil
			}}
			if ln, err := listenForIngress(ctx, dir); err == nil {
				serveNotice("moved-notice-ingress", ln, serve.Options{})
			}
		default:
			// The notice holds ports 80 and 443 only until a route placed here
			// needs them: the ingress then takes them, as from the panel, and
			// sends the panel's domain to the notice over its socket (ADR 0024).
			ports := &noticePorts{
				https: ":" + cmpOr(addr.HTTPSPort, "443"), http: defaultHTTPListen, page: page, acme: acme, logger: logger, lifetime: ctx,
			}
			if err := ports.Retake(ctx); err != nil {
				logger.Info("can't say where the panel went on its domain, as its port is held", slog.String("domain", addr.Domain), slog.String("error", err.Error()))
				break
			}
			defer func() { _ = ports.Release(context.Background()) }()
			panel = &ingress.Panel{Domain: addr.Domain, Release: ports.Release, Retake: ports.Retake, Certificate: func(ctx context.Context) (*ingress.PanelCert, error) {
				chain, key, err := acme.Current(ctx)
				if err != nil || chain == nil {
					return nil, err
				}
				return &ingress.PanelCert{Chain: chain, Key: key}, nil
			}}
			listenCtx := ctx
			serveNotice("moved-notice-ingress", listenForIngressWhenItCan(logger, caddy.PanelSocket(dir.Ingress()), ingressListenRetry, func() (net.Listener, error) {
				return listenForIngress(listenCtx, dir)
			}), serve.Options{})
		}
	}
	logger.Info("the control plane moved; this server says where the panel went on its old addresses until the move is confirmed",
		slog.String("control_plane", n.Address), slog.String("panel_domain", addr.Domain))
	defer collectAsAnAgent(stdio)()
	defer runOnAgentCPUs(stdio)()
	return finish(runAgent(ctx, stdio, g, logger, dir, id, build, panel, nil, nil))
}

// noticePorts serves the moved notice on ports 80 and 443 until the ingress
// takes them, and again once it gives them back (ingress.Panel).
type noticePorts struct {
	https, http string
	page        http.Handler
	acme        *https.ACME
	logger      *slog.Logger
	lifetime    context.Context

	mu   sync.Mutex
	stop context.CancelFunc
	wg   sync.WaitGroup
}

// Retake listens on the notice's ports and serves it there.
func (p *noticePorts) Retake(ctx context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop != nil {
		return nil
	}
	secure, err := serve.Listen(ctx, p.https)
	if err != nil {
		return err
	}
	plain, err := serve.Listen(ctx, p.http)
	if err != nil {
		_ = secure.Close()
		return err
	}
	serving, stop := context.WithCancel(p.lifetime)
	p.stop = stop
	p.wg.Go(func() {
		_ = serve.Serve(serving, secure, p.page, serve.Options{Name: "moved-notice-https", Logger: p.logger, TLS: p.acme.TLSConfig()})
	})
	p.wg.Go(func() {
		_ = serve.Serve(serving, plain, p.acme.HTTPHandler(), serve.Options{Name: "moved-notice-http", Logger: p.logger})
	})
	return nil
}

// Release stops serving the notice on its ports, and returns once they're free.
func (p *noticePorts) Release(context.Context) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.stop == nil {
		return nil
	}
	p.stop()
	p.stop = nil
	p.wg.Wait()
	return nil
}

func cmpOr(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// movedPage says where the control plane went, to a person who opens the panel's
// old address.
func movedPage(n controlmove.Notice) http.Handler {
	host := n.Address
	if h, _, err := net.SplitHostPort(strings.TrimPrefix(n.Address, "https://")); err == nil {
		host = h
	}
	var where, next string
	switch {
	case n.PanelDomain != "" && n.Panel == controlmove.PanelProxy:
		where = "https://" + n.PanelDomain
		next = fmt.Sprintf("Point the tunnel or proxy for %s at the new machine's 127.0.0.1:7600, and this page goes away.", n.PanelDomain)
	case n.PanelDomain != "":
		where = "https://" + n.PanelDomain
		next = fmt.Sprintf("Once %s points at %s, the panel opens there and this page goes away.", n.PanelDomain, host)
	default:
		where = "http://localhost:7600"
		next = "Open it through an SSH tunnel to the new machine: ssh -L 7600:127.0.0.1:7600 " + host
	}
	body := `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>The control server moved</title><style>body{font:16px/1.5 system-ui,sans-serif;max-width:36rem;margin:15vh auto;padding:0 16px;color:#1c1f24}` +
		`@media (prefers-color-scheme:dark){body{background:#14161a;color:#e6e8eb}a{color:#8ab4ff}}h1{font-size:1.4rem;margin:0 0 .5rem}p{margin:.25rem 0}</style></head><body>` +
		`<h1>The control server moved</h1><p>The panel is on the new control server now, at <a href="` + html.EscapeString(where) + `">` + html.EscapeString(where) + `</a>.</p>` +
		`<p>` + html.EscapeString(next) + `</p></body></html>`
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Dockwell-Moved-To", n.Address)
		if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/dockwell.") {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]string{
				"code": "unavailable", "message": "The control server moved to " + host + ". " + next,
			})
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(body))
	})
}

func pendingMovePage(n controlmove.Notice, root string) http.Handler {
	moved := movedPage(n)
	review := sync.OnceValue(func() http.Handler { return proxyUndoReview(root) })
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if pending := controlmove.PendingUndoStatus(root); pending != "" {
			if r.URL.Path == undoReviewPath || strings.HasPrefix(r.URL.Path, undoReviewPath+"/") {
				review().ServeHTTP(w, r)
				return
			}
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Retry-After", "60")
			if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/dockwell.") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]string{"code": "unavailable", "message": pending})
			} else {
				http.Error(w, pending, http.StatusServiceUnavailable)
			}
			return
		}
		moved.ServeHTTP(w, r)
	})
}
