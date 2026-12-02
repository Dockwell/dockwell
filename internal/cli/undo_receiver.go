// SPDX-License-Identifier: AGPL-3.0-only

//go:build !agent

package cli

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"

	"github.com/dockwell/dockwell/internal/agent/enroll"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/controlmove"
	"github.com/dockwell/dockwell/internal/datadir"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/serve"
	"github.com/dockwell/dockwell/internal/store"
)

// openSupersededState opens a marked receiver only to recover a committed undo.
// Other superseded control servers leave their store and schema alone.
func openSupersededState(ctx context.Context, logger *slog.Logger, dir datadir.Dir, location string, superseded error) (*store.DB, *identity.Authority, *seal.Key, error) {
	// A move can only land in this data directory's SQLite store. Let
	// the superseded marker stand for other stores or a missing install.
	if store.IsPostgres(location) || !exists(dir.SealKey()) || !exists(location) {
		return nil, nil, nil, superseded
	}
	db, err := store.OpenExisting(ctx, location)
	var schema *store.SchemaError
	switch {
	case errors.As(err, &schema) && schema.Database < schema.Binary:
		return nil, nil, nil, superseded
	case err != nil:
		return nil, nil, nil, err
	}
	if db.Fenced() == nil {
		_ = db.Close()
		return nil, nil, nil, superseded
	}
	key, err := seal.Load(dir.SealKey())
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	auth, err := identity.OpenFrozen(ctx, db, key, logger)
	if err != nil {
		_ = db.Close()
		return nil, nil, nil, err
	}
	return db, auth, key, nil
}

// runUndoReceiver lets a fenced receiver answer a retry after a restart or a
// failed marker sync. It never starts the panel API, engine, or local agent.
func runUndoReceiver(ctx context.Context, logger *slog.Logger, dir datadir.Dir, f runFlags, db *store.DB, auth *identity.Authority, key *seal.Key) error {
	url, err := auth.AgentURL(ctx)
	if err != nil {
		return err
	}
	hosts, err := knownAgentHosts(ctx, auth, url)
	if err != nil {
		return err
	}
	var stay string
	if own, err := enroll.Load(dir.Agent()); err == nil {
		stay = own.ServerID
	}
	leader := controlmove.NewLeader(db, key, auth.InstallID(), dir.Control(), logger)
	if err := leader.RecoverUndoFence(ctx, stay); err != nil {
		return err
	}
	hub, err := fleet.New(ctx, db, logger)
	if err != nil {
		return err
	}
	agents := agentapi.NewAgents(resource.NewRegistry(), logger)
	mover := controlmove.NewHandover(controlmove.HandoverConfig{
		DB: db, Key: key, Install: auth.InstallID(), ControlDir: dir.Control(), Logger: logger,
		Leader: leader, Agents: agents, ControlServer: func() string { return stay },
	})
	tlsConfig, _ := agentapi.TLSConfig(auth, hosts)
	ln, err := serve.Listen(ctx, f.agentListen)
	if err != nil {
		return withListenHint(err, "--agent-listen")
	}
	handler := agentapi.NewHandler(auth, hub, logger, agentapi.WithMover(mover), agentapi.WithGenerations(leader))
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	var panel sync.WaitGroup
	defer panel.Wait()
	if api, err := serve.Listen(ctx, f.listen); err == nil {
		if onLoopback(api.Addr()) {
			panel.Go(func() {
				notice := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					http.Error(w, "This control server committed the undo. You can finish the undo on the original control server with sudo dockwell control move undo.", http.StatusServiceUnavailable)
				})
				_ = serve.Serve(ctx, api, notice, serve.Options{Name: "undo notice", Logger: logger})
			})
		} else {
			_ = api.Close()
		}
	}
	err = serve.Serve(ctx, ln, handler, serve.Options{Name: "undo recovery", Logger: logger, TLS: tlsConfig})
	stop()
	return err
}
