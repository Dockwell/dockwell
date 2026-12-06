// SPDX-License-Identifier: AGPL-3.0-only

package updates_test

import (
	"context"
	"log/slog"
	"net"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/buildinfo"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/control/updates"
	"github.com/dockwell/dockwell/internal/pki"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
)

// Applying a host toolbox time zone change expires the server's cached updates
// snapshot so GetServerUpdates reads the new time zone immediately even within
// the 10-minute Fresh window (#1073 N2).
func TestTimeZoneChangeExpiresCachedServerUpdates(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	dir := t.TempDir()
	key, err := seal.LoadOrCreate(filepath.Join(dir, "key"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), filepath.Join(dir, "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	auth, err := identity.Bootstrap(t.Context(), db, key, logger)
	if err != nil {
		t.Fatal(err)
	}
	hub, err := fleet.New(t.Context(), db, logger)
	if err != nil {
		t.Fatal(err)
	}
	agents := agentapi.NewAgents(resource.NewRegistry(), logger)
	agentHandler := agentapi.NewHandler(auth, hub, logger, agentapi.WithAgents(agents))

	var lc net.ListenConfig
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan error, 1)
	listenerTLS, _ := agentapi.TLSConfig(auth, []string{"127.0.0.1"})
	go func() {
		srvDone <- serve.Serve(srvCtx, ln, agentHandler, serve.Options{
			Name: "agent listener", Logger: logger, TLS: listenerTLS, StreamGrace: 10 * time.Millisecond,
		})
	}()
	t.Cleanup(func() {
		srvCancel()
		if err := <-srvDone; err != nil {
			t.Errorf("agent listener: %v", err)
		}
	})

	srvKey, csr, err := pki.NewServerKey()
	if err != nil {
		t.Fatal(err)
	}
	joined, err := auth.EnrollLocal(t.Context(), csr, "hz-1")
	if err != nil {
		t.Fatal(err)
	}
	id := enroll.New(joined.Server.ID, joined.Server.Name, "https://"+ln.Addr().String(), srvKey, joined.Cert, auth.CA().Certificate())
	client, release, err := id.Client()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)

	streamCtx, streamCancel := context.WithCancel(t.Context())
	stream := client.Connect(streamCtx)
	if err := stream.Send(&agentv1.ConnectRequest{
		Message: &agentv1.ConnectRequest_Hello{Hello: &agentv1.Hello{Updates: true, HostToolbox: true}},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := stream.Receive(); err != nil {
		t.Fatalf("no welcome: %v", err)
	}

	var mu sync.Mutex
	currentZone := "Europe/Amsterdam"
	var listCalls atomic.Int32
	agentDone := make(chan struct{})
	go func() {
		defer close(agentDone)
		for {
			msg, err := stream.Receive()
			if err != nil {
				return
			}
			call := msg.GetCall()
			if call == nil {
				continue
			}
			switch c := call.GetCall().(type) {
			case *agentv1.Call_ListUpdates:
				listCalls.Add(1)
				mu.Lock()
				zone := currentZone
				mu.Unlock()
				_ = stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Result{Result: &agentv1.CallResult{
					Id: call.GetId(),
					Result: &agentv1.CallResult_ListUpdates{ListUpdates: &agentv1.ListUpdatesResult{
						Updates: &dockwellv1.ServerUpdates{
							ServerId:  id.ServerID,
							Automatic: &dockwellv1.AutomaticUpdates{ServerTimeZone: zone},
						},
					}},
				}}})
			case *agentv1.Call_Apply:
				if tz := c.Apply.GetStep().GetToolbox().GetOperation().GetTimeZone(); tz != "" {
					mu.Lock()
					currentZone = tz
					mu.Unlock()
				}
				_ = stream.Send(&agentv1.ConnectRequest{Message: &agentv1.ConnectRequest_Result{Result: &agentv1.CallResult{
					Id:     call.GetId(),
					Result: &agentv1.CallResult_Apply{Apply: &agentv1.ApplyResult{}},
				}}})
			}
		}
	}()
	t.Cleanup(func() {
		streamCancel()
		_ = stream.CloseRequest()
		_ = stream.CloseResponse()
		<-agentDone
	})

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := agents.Session(id.ServerID); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("agent session never registered")
		}
		time.Sleep(10 * time.Millisecond)
	}

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	h := updates.New(hub, agents, nil, buildinfo.Info{Version: "test"}, logger)
	h.Now = func() time.Time { return now }

	// 1. First read caches Europe/Amsterdam.
	first, err := h.GetServerUpdates(t.Context(), connect.NewRequest(&dockwellv1.GetServerUpdatesRequest{Id: id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if got := first.Msg.GetUpdates().GetAutomatic().GetServerTimeZone(); got != "Europe/Amsterdam" {
		t.Fatalf("first server_time_zone = %q, want Europe/Amsterdam", got)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("listCalls after first read = %d, want 1", got)
	}

	// 2. A second read within Fresh uses the cache without asking the agent.
	now = now.Add(time.Minute)
	cached, err := h.GetServerUpdates(t.Context(), connect.NewRequest(&dockwellv1.GetServerUpdatesRequest{Id: id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if got := cached.Msg.GetUpdates().GetAutomatic().GetServerTimeZone(); got != "Europe/Amsterdam" {
		t.Fatalf("cached server_time_zone = %q, want Europe/Amsterdam", got)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("listCalls after cached read = %d, want 1", got)
	}

	// 3. Apply a host toolbox time zone change to Asia/Shanghai.
	agent, ok := agents.Agent(id.ServerID)
	if !ok {
		t.Fatal("missing connected agent")
	}
	step := resource.Step{
		Ref: resource.Ref{Kind: "server.host", Scope: id.ServerID, Name: "host"},
		Decision: resource.Decision{
			Action: resource.ActionUpdate,
			Toolbox: (*resource.ToolboxPlan)(&dockwellv1.HostToolboxPlan{
				ChangeId:  "chg_tz",
				Operation: &dockwellv1.HostToolboxOperation{Operation: &dockwellv1.HostToolboxOperation_TimeZone{TimeZone: "Asia/Shanghai"}},
			}),
		},
	}
	if err := agent.Apply(t.Context(), step, nil); err != nil {
		t.Fatalf("apply time zone: %v", err)
	}

	// 4. Immediately reading updates (still well within Fresh) must bypass the stale
	// snapshot and return Asia/Shanghai.
	after, err := h.GetServerUpdates(t.Context(), connect.NewRequest(&dockwellv1.GetServerUpdatesRequest{Id: id.ServerID}))
	if err != nil {
		t.Fatal(err)
	}
	if got := after.Msg.GetUpdates().GetAutomatic().GetServerTimeZone(); got != "Asia/Shanghai" {
		t.Fatalf("after time zone change server_time_zone = %q, want Asia/Shanghai", got)
	}
	if got := listCalls.Load(); got != 2 {
		t.Fatalf("listCalls after time zone change = %d, want 2", got)
	}
}
