// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
)

const undoReviewPath = "/control-move-recovery"

// reviewUndoRecovery serves only the review for the CLI's staged undo. The
// regular control plane stays down, and no session token leaves the review.
func reviewUndoRecovery(ctx context.Context, dir datadir.Dir, db *store.DB, key *seal.Key, notice controlmove.Notice, out io.Writer) (string, error) {
	root, err := os.Open(dir.Root)
	if err != nil {
		return "", err
	}
	defer root.Close()
	local, err := controlmove.ListenUndoReview(ctx, root)
	if err != nil {
		return "", err
	}
	defer local.Close()
	loopback, err := serve.Listen(ctx, "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	defer loopback.Close()

	logger := slog.New(slog.DiscardHandler)
	accounts, err := auth.New(auth.Config{DB: db, Key: key, Logger: logger, Sites: auth.Sites{Domain: notice.PanelDomain}})
	if err != nil {
		return "", err
	}
	owner, err := accounts.Owner(ctx)
	if err != nil {
		return "", fmt.Errorf("can't read the owner from the staged control plane: %w", err)
	}
	ctx, stop := context.WithTimeout(ctx, 10*time.Minute)
	defer stop()
	group, serving := errgroup.WithContext(ctx)
	approved := make(chan string, 1)
	var once sync.Once
	handler := undoReviewPage(accounts, owner.ID, notice.Address, func(actor string) {
		once.Do(func() {
			approved <- actor
			stop()
		})
	})
	for _, listener := range []net.Listener{local, loopback} {
		group.Go(func() error {
			return serve.Serve(serving, listener, handler, serve.Options{Name: "control move recovery review", Logger: logger})
		})
	}
	fmt.Fprintf(out, "Review the recovery at http://localhost:%s%s, through an SSH tunnel if needed. You can also open %s in the original panel.\n", portOf(loopback.Addr()), undoReviewPath, undoReviewPath)
	if err := group.Wait(); err != nil {
		return "", err
	}
	select {
	case actor := <-approved:
		return actor, nil
	default:
		return "", errors.New("the review closed before the owner confirmed it. The undo remains staged. Run sudo dockwell control move undo --abandon-new-server to review it again")
	}
}

func undoReviewPage(accounts *auth.Service, owner, receiver string, approve func(string)) http.Handler {
	page := strings.ReplaceAll(undoReviewHTML, "{{receiver}}", html.EscapeString(receiver))
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+undoReviewPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, page)
	})
	mux.HandleFunc("GET "+undoReviewPath+"/review.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = io.WriteString(w, undoReviewJS)
	})
	post := func(path string, run func(http.ResponseWriter, *http.Request, auth.Client, undoReviewAnswer)) {
		mux.HandleFunc("POST "+undoReviewPath+path, func(w http.ResponseWriter, r *http.Request) {
			// The proxy uses the old panel's host. WebAuthn also checks this
			// origin in the signed assertion, even for a TLS-terminating proxy.
			if host := (&url.URL{Host: r.Host}).Hostname(); host != "" && host == accounts.Sites().Domain {
				r.TLS = &tls.ConnectionState{}
			}
			r.RemoteAddr = "127.0.0.1:0"
			site, err := accounts.Sites().Resolve(r)
			if err != nil || !site.CanSignIn() || r.Header.Get("Origin") != site.Origin {
				http.Error(w, "Open the recovery review on localhost or at the original panel's HTTPS address.", http.StatusForbidden)
				return
			}
			var answer undoReviewAnswer
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&answer); err != nil || answer.Destroyed != receiver {
				http.Error(w, "Type the receiving server's address exactly after you destroy its control data and restorable copies.", http.StatusBadRequest)
				return
			}
			run(w, r, auth.Client{Site: site, Addr: r.RemoteAddr, UserAgent: r.UserAgent()}, answer)
		})
	}
	post("/begin", func(w http.ResponseWriter, r *http.Request, client auth.Client, _ undoReviewAnswer) {
		ceremony, err := accounts.BeginSignIn(r.Context(), client)
		if err != nil {
			http.Error(w, "The passkey review couldn't start. Try again from the original panel.", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(struct {
			ID      string          `json:"id"`
			Options json.RawMessage `json:"options"`
		}{ceremony.ID, ceremony.Options})
	})
	post("/finish", func(w http.ResponseWriter, r *http.Request, client auth.Client, answer undoReviewAnswer) {
		signedIn, err := accounts.FinishSignIn(r.Context(), client, answer.ID, answer.Credential)
		if err != nil || signedIn.User.ID != owner {
			http.Error(w, "The owner's passkey couldn't be verified. Use the owner's passkey for this panel address and try again.", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		approve((auth.Principal{User: signedIn.User}).Actor())
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; connect-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		mux.ServeHTTP(w, r)
	})
}

type undoReviewAnswer struct {
	Destroyed  string          `json:"destroyed"`
	ID         string          `json:"id"`
	Credential json.RawMessage `json:"credential"`
}

func proxyUndoReview(root string) http.Handler {
	var dialer net.Dialer
	return &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(&url.URL{Scheme: "http", Host: "localhost"})
			r.Out.Host = r.In.Host
			r.Out.Header.Del("Authorization")
			r.Out.Header.Del("Cookie")
		},
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				dir, err := os.Open(root) //nolint:gosec // the operator's data directory
				if err != nil {
					return nil, err
				}
				defer dir.Close()
				return dialer.DialContext(ctx, "unix", controlmove.UndoReviewSocket(dir))
			},
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "The recovery review isn't open. Run sudo dockwell control move undo --abandon-new-server on the original server.", http.StatusServiceUnavailable)
		},
	}
}

// The receiver is inserted only into HTML text nodes. Avoid reflection-based
// template execution here, which makes the linker retain unrelated methods.
const undoReviewHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Recover the control plane</title><script defer src="/control-move-recovery/review.js"></script></head>
<body><main><h1>Recover the control plane</h1>
<p>{{receiver}} hasn't confirmed it stopped leading. Recovering uses the saved state from before the move.</p>
<p>Destroy the receiving server's control data and every copy that could start it again before you continue. Servers with newer certificates may need to join again.</p>
<form><label>Type {{receiver}} to confirm you destroyed its control data and restorable copies
<input name="destroyed" required autocomplete="off" autocapitalize="off" spellcheck="false"></label>
<button type="submit">Confirm with your passkey</button></form>
<p role="status"></p></main></body></html>`

const undoReviewJS = `
const form = document.querySelector("form");
const status = document.querySelector("[role=status]");
const button = form.querySelector("button");
async function send(path, body) {
  const response = await fetch("/control-move-recovery/" + path, {
    method: "POST",
    headers: {"Content-Type": "application/json"},
    body: JSON.stringify(body),
  });
  if (!response.ok) throw new Error(await response.text());
  return response;
}
form.addEventListener("submit", async (event) => {
  event.preventDefault();
  button.disabled = true;
  status.textContent = "";
  try {
    const destroyed = new FormData(form).get("destroyed");
    const {id, options} = await (await send("begin", {destroyed})).json();
    const publicKey = PublicKeyCredential.parseRequestOptionsFromJSON(options);
    const credential = await navigator.credentials.get({publicKey});
    await send("finish", {destroyed, id, credential});
    status.textContent = "Recovery confirmed. Return to the terminal to see when the control plane is ready.";
    form.hidden = true;
  } catch (error) {
    status.textContent = error.name === "NotAllowedError" ? "The passkey wasn't verified. Try again." : error.message;
  } finally {
    button.disabled = false;
  }
});
`
