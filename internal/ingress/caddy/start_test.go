// SPDX-License-Identifier: AGPL-3.0-only

package caddy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/dockwell/dockwell/internal/ingress"
	"github.com/dockwell/dockwell/internal/resource"
)

// earlyRefuser is a Caddy that answers on its admin socket before it has its
// config, refusing what isn't there yet, and then exits, as a real one does when a
// port it needs is taken.
type earlyRefuser struct {
	dir     string
	mu      sync.Mutex
	running bool
	asked   int
	srv     *http.Server
}

func (e *earlyRefuser) Paths() Paths {
	return Paths{Data: filepath.Join(e.dir, "data"), Config: filepath.Join(e.dir, "config"), Run: filepath.Join(e.dir, "run"), Boot: filepath.Join(e.dir, bootDirName)}
}

func (e *earlyRefuser) Status(context.Context) (ingress.Status, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return ingress.Status{Exists: e.srv != nil, Running: e.running}, nil
}

func (e *earlyRefuser) Pull(context.Context) error { return nil }

func (e *earlyRefuser) Run(ctx context.Context, _ string) error {
	ln, err := (&net.ListenConfig{}).Listen(ctx, "unix", filepath.Join(e.dir, "run", adminSocketName))
	if err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.running = true
	e.srv = &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		e.mu.Lock()
		e.asked++
		if e.asked >= 2 {
			e.running = false // it couldn't load its config
		}
		e.mu.Unlock()
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid traversal path at: config/apps"}`))
	})}
	go func() { _ = e.srv.Serve(ln) }()
	return nil
}

func (e *earlyRefuser) Abandon(context.Context) error { return e.Remove(context.Background()) }

func (e *earlyRefuser) Remove(context.Context) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.srv != nil {
		_ = e.srv.Close()
	}
	e.running = false
	return nil
}

// A Caddy that refuses what isn't there yet and then exits didn't start, and says
// so, with where to read why. Taking its first refusal for the answer said the
// admin API refused the agent, which a port taken is no part of.
func TestACaddyThatExitsAsItStartsIsntSaidToRefuse(t *testing.T) {
	dir := shortDir(t)
	rt := &earlyRefuser{dir: dir}
	t.Cleanup(func() { _ = rt.Remove(context.Background()) })
	c := &Caddy{Dir: dir, Runtime: rt}
	err := c.Start(t.Context(), nil, false)
	if resource.ReasonOf(err) != resource.ReasonIngressStart || !strings.Contains(err.Error(), "didn't start") || !strings.Contains(err.Error(), "it exited") || strings.Contains(err.Error(), "refused") {
		t.Errorf("Start = %v, want Caddy not starting, as it exited", err)
	}
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.asked < 2 {
		t.Errorf("it asked %d times, so this proves nothing", rt.asked)
	}
}

// keepsRunning is what answers as something else and stays up.
type keepsRunning struct{ earlyRefuser }

func (k *keepsRunning) Status(context.Context) (ingress.Status, error) {
	return ingress.Status{Exists: true, Running: true}, nil
}

// A start that finds someone else answering says who, rather than that nothing did.
func TestAStartSaysWhoAnsweredTheAdminSocket(t *testing.T) {
	dir := shortDir(t)
	rt := &keepsRunning{earlyRefuser{dir: dir}}
	t.Cleanup(func() { _ = rt.Remove(context.Background()) })
	stranger := os.Geteuid() + 1
	c := &Caddy{Dir: dir, Runtime: rt, adminUIDForTest: &stranger, startWaitForTest: 300 * time.Millisecond}
	err := c.Start(t.Context(), nil, false)
	if resource.ReasonOf(err) != resource.ReasonIngressRefused || !strings.Contains(err.Error(), "answers as uid") || !strings.Contains(err.Error(), ingress.LogCommand) {
		t.Errorf("Start = %v, want it to say who answered", err)
	}
}

func TestEditingWithoutDockwellsHTTPServerReportsItsReason(t *testing.T) {
	var c Caddy
	if err := c.editServers(nil, nil, ""); resource.ReasonOf(err) != resource.ReasonIngressConfig {
		t.Fatalf("editing the routes = %v, reason %q", err, resource.ReasonOf(err))
	}
}

// quietAdmin stays running without opening its admin socket.
type quietAdmin struct{ earlyRefuser }

func (*quietAdmin) Run(context.Context, string) error { return nil }
func (*quietAdmin) Status(context.Context) (ingress.Status, error) {
	return ingress.Status{Exists: true, Running: true}, nil
}

func TestStartReportsAnAdminTimeoutAsItsOwnReason(t *testing.T) {
	dir := shortDir(t)
	c := &Caddy{Dir: dir, Runtime: &quietAdmin{earlyRefuser{dir: dir}}, startWaitForTest: 25 * time.Millisecond}
	if err := c.Start(t.Context(), nil, false); resource.ReasonOf(err) != resource.ReasonIngressTimeout {
		t.Fatalf("start = %v, reason %q", err, resource.ReasonOf(err))
	}
}

type failedRuntimeStart struct {
	earlyRefuser
	cause error
}

func (r *failedRuntimeStart) Run(context.Context, string) error { return r.cause }

func TestAStartFailureNamesItsCauseBeforeTheLogCommand(t *testing.T) {
	dir := shortDir(t)
	cause := errors.New("the container wouldn't run")
	c := &Caddy{Dir: dir, Runtime: &failedRuntimeStart{earlyRefuser{dir: dir}, cause}}
	err := c.Start(t.Context(), nil, false)
	if !errors.Is(err, cause) || resource.ReasonOf(err) != resource.ReasonIngressStart ||
		!strings.Contains(err.Error(), cause.Error()+". So the route change wasn't made. Read its log with "+ingress.LogCommand) {
		t.Errorf("start = %v, want the cause before the consequence and log command", err)
	}
}
