// SPDX-License-Identifier: AGPL-3.0-only

// Package servers implements dockwell.v1.ServerService from the fleet's
// live state.
package servers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/gen/dockwell/v1/dockwellv1connect"
	"github.com/dockwell/dockwell/internal/auth"
	"github.com/dockwell/dockwell/internal/control/actors"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/feeds"
	"github.com/dockwell/dockwell/internal/control/fleet"
	"github.com/dockwell/dockwell/internal/control/identity"
	"github.com/dockwell/dockwell/internal/control/provision"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/labels"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// ContainerTracker reports whether a server exceeded the per-server container
// history cap and left a given container untracked.
type ContainerTracker interface {
	ContainerUntracked(serverID, containerID string) bool
}

// Service answers ServerService calls.
type Service struct {
	provision *provision.Manager
	scheduler *revision.Engine
	mesh      interface {
		Status(context.Context) (*dockwellv1.GetServerMeshResponse, error)
	}

	fleet   *fleet.Hub
	db      *store.DB
	agents  *agentapi.Agents
	history ContainerTracker
	// ident makes join tickets, each confirmed with a passkey people checks.
	ident  *identity.Authority
	people *auth.Service
	// systemFeeds read the system services of each server someone watches,
	// every systemEvery, once for every watch of it.
	systemFeeds *feeds.Hub[dockwellv1.SystemServiceList]
	systemEvery time.Duration
	// audited is when each reader's reading of each server's system log last went
	// on record.
	auditMu          sync.Mutex
	audited          map[string]time.Time
	diskProtectionMu sync.Mutex
	diskProtection   map[string]diskProtection
	// renameMu makes renames on this control plane take turns. Several control-plane
	// processes on one PostgreSQL don't share it, and nothing depends on it: a name is
	// resolved as it's saved, and the unique index on active names orders renames
	// (ADR 0128).
	renameMu sync.Mutex
}

var _ dockwellv1connect.ServerServiceHandler = (*Service)(nil)

// HeartbeatEvery is how often a watch says it is alive, whatever else it says.
var HeartbeatEvery = 10 * time.Second

// New returns a Service reading hub, which names who sets a server's public
// address from db, and asks servers what only they can say through agents. Nil
// agents asks nothing.
func New(hub *fleet.Hub, db *store.DB, agents *agentapi.Agents) *Service {
	return &Service{
		fleet: hub, db: db, agents: agents,
		systemFeeds: &feeds.Hub[dockwellv1.SystemServiceList]{Max: MaxSystemWatchesPerSession}, systemEvery: SystemEvery,
	}
}

// History wires the live history recorder so container history can report when
// a container was left out by the per-server container cap.
func (s *Service) History(h ContainerTracker) *Service {
	s.history = h
	return s
}

// ListServers returns every server, or those its selector matches (ADR 0091).
func (s *Service) ListServers(_ context.Context, req *connect.Request[dockwellv1.ListServersRequest]) (*connect.Response[dockwellv1.ListServersResponse], error) {
	sel, err := labels.ParseSelector(req.Msg.GetSelector())
	if err != nil {
		return nil, authapi.Invalid(err)
	}
	all := s.fleet.List()
	if len(sel) > 0 {
		all = slices.DeleteFunc(all, func(srv *dockwellv1.Server) bool { return !sel.Matches(srv.GetLabels()) })
	}
	return connect.NewResponse(&dockwellv1.ListServersResponse{Servers: all}), nil
}

// GetServer returns one server with history.
func (s *Service) GetServer(_ context.Context, req *connect.Request[dockwellv1.GetServerRequest]) (*connect.Response[dockwellv1.GetServerResponse], error) {
	srv, err := s.fleet.Get(req.Msg.GetId())
	if errors.Is(err, fleet.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("there's no server "+req.Msg.GetId()+". List them with ListServers"))
	}
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.GetServerResponse{Server: srv}), nil
}

// GetServerDiskUse asks a server's agent what takes the room on the disk that
// holds Docker's data, only when someone asks (ADR 0040).
func (s *Service) GetServerDiskUse(ctx context.Context, req *connect.Request[dockwellv1.GetServerDiskUseRequest]) (*connect.Response[dockwellv1.GetServerDiskUseResponse], error) {
	srv, err := s.fleet.Get(req.Msg.GetId())
	if errors.Is(err, fleet.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("there's no server "+req.Msg.GetId()+". List them with ListServers"))
	}
	if err != nil {
		return nil, err
	}
	var session *agentapi.Session
	if s.agents != nil && srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED {
		session, _ = s.agents.SessionPastMove(ctx, srv.GetId(), agentapi.MoveGrace)
	}
	if session == nil {
		return nil, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf(
			"the agent on %s isn't connected, so nothing can say what takes its disk now. Check the server; this works again when its agent reconnects", srv.GetName()), authapi.ReasonUnavailable)
	}
	if session.DockerArtifactCleanup() {
		held, err := s.cachedDiskProtection(ctx, srv.GetId())
		if err == nil {
			ctx = resource.WithDockerProtection(ctx, held)
		}
	}
	// Interactive callers can show other facts while the count runs. Existing
	// API and CLI callers that ask specifically for disk usage get the completed
	// answer, as do older panels.
	async := req.Header().Get("Prefer") == "respond-async"
	ctx, cancel := context.WithTimeout(ctx, agentapi.DiskUseTimeout)
	defer cancel()
	for {
		use, err := session.DiskUse(ctx)
		if err != nil {
			var se *resource.ServerError
			if errors.As(err, &se) {
				err = se.Err
			}
			return nil, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf("%s can't say what takes its disk now: %w", srv.GetName(), err), authapi.ReasonUnavailable)
		}
		if use.GetTime() != nil || async {
			res := connect.NewResponse(&dockwellv1.GetServerDiskUseResponse{DiskUse: use})
			if async {
				res.Header().Set("Preference-Applied", "respond-async")
			}
			return res, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

type diskProtection struct {
	held resource.DockerProtection
	at   time.Time
}

// Cache only image references for this estimate. Preview and apply read fresh state.
func (s *Service) cachedDiskProtection(ctx context.Context, server string) (resource.DockerProtection, error) {
	s.diskProtectionMu.Lock()
	defer s.diskProtectionMu.Unlock()
	now := time.Now()
	if previous, ok := s.diskProtection[server]; ok && now.Sub(previous.at) < 30*time.Second {
		return previous.held, nil
	}
	held, err := revision.DockerCleanupProtection(ctx, s.db, server, now, false, false)
	if err != nil {
		return resource.DockerProtection{}, err
	}
	if s.diskProtection == nil || len(s.diskProtection) >= 64 {
		s.diskProtection = make(map[string]diskProtection)
	}
	s.diskProtection[server] = diskProtection{held: held, at: now}
	return held, nil
}

// CheckServerPorts asks a server's agent what holds some of its ports, for a form
// that offers a free one, only when someone asks.
func (s *Service) CheckServerPorts(ctx context.Context, req *connect.Request[dockwellv1.CheckServerPortsRequest]) (*connect.Response[dockwellv1.CheckServerPortsResponse], error) {
	asked := req.Msg.GetPorts()
	if len(asked) == 0 {
		return connect.NewResponse(&dockwellv1.CheckServerPortsResponse{}), nil
	}
	if len(asked) > 64 {
		return nil, authapi.Invalid(fmt.Errorf("that asks about %d ports, and a check takes 64 at most. Ask about fewer", len(asked)))
	}
	for _, p := range asked {
		if p.GetPort() == 0 || p.GetPort() > 65535 {
			return nil, authapi.Invalid(fmt.Errorf("%d isn't a port. Use one from 1 to 65535", p.GetPort()))
		}
	}
	srv, err := s.fleet.Get(req.Msg.GetId())
	if errors.Is(err, fleet.ErrNotFound) {
		for _, named := range s.fleet.List() {
			if named.GetName() == req.Msg.GetId() {
				srv, err = named, nil
			}
		}
	}
	if errors.Is(err, fleet.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, errors.New("there's no server "+req.Msg.GetId()+". List them with ListServers"))
	}
	if err != nil {
		return nil, err
	}
	var session *agentapi.Session
	if s.agents != nil && srv.GetConnection() == dockwellv1.Connection_CONNECTION_CONNECTED {
		session, _ = s.agents.SessionPastMove(ctx, srv.GetId(), agentapi.MoveGrace)
	}
	if session == nil {
		return nil, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf(
			"the agent on %s isn't connected, so nothing can say what holds its ports now. The plan checks them when it can; this works again when its agent reconnects", srv.GetName()), authapi.ReasonUnavailable)
	}
	held, err := session.Ports(ctx, &agentv1.PortsCall{Ports: asked})
	if errors.Is(err, agentapi.ErrOlderAgent) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s can't say what holds its ports: %w", srv.GetName(), err))
	}
	if err != nil {
		var se *resource.ServerError
		if errors.As(err, &se) {
			err = se.Err
		}
		return nil, authapi.ReasonError(connect.CodeUnavailable, fmt.Errorf("%s can't say what holds its ports now: %w", srv.GetName(), err), authapi.ReasonUnavailable)
	}
	return connect.NewResponse(&dockwellv1.CheckServerPortsResponse{Ports: held.GetPorts()}), nil
}

// SetServerPublicAddress records a server's public address as a person says it.
func (s *Service) SetServerPublicAddress(ctx context.Context, req *connect.Request[dockwellv1.SetServerPublicAddressRequest]) (*connect.Response[dockwellv1.SetServerPublicAddressResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return nil, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	client, _ := authapi.ClientFrom(ctx)
	id := req.Msg.GetId()
	by := fleet.Setting{Actor: p.Actor(), Surface: client.Surface(p)}
	if err := s.db.View(ctx, func(tx *store.Tx) error {
		by.Who = actors.New().In(ctx, tx).Actor(p.Actor())
		return nil
	}); err != nil {
		return nil, err
	}
	srv, err := s.fleet.SetPublicAddress(ctx, id, strings.TrimSpace(req.Msg.GetAddress()), req.Msg.GetIpv6(), by)
	switch {
	case errors.Is(err, fleet.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("there's no server "+id+". List them with ListServers"))
	case errors.Is(err, fleet.ErrNotAPublicAddress):
		return nil, authapi.Invalid(errors.New(strings.TrimPrefix(err.Error(), fleet.ErrNotAPublicAddress.Error()+": ")))
	case err != nil:
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.SetServerPublicAddressResponse{Server: srv}), nil
}

// serverNamed is the server given by its ID or by its name, as --on takes one, or
// why there's none: the names there are.
func (s *Service) serverNamed(given string) (*dockwellv1.Server, error) {
	if srv, err := s.fleet.Get(given); err == nil {
		return srv, nil
	} else if !errors.Is(err, fleet.ErrNotFound) {
		return nil, err
	}
	all := s.fleet.List()
	wanted := strings.ToLower(strings.TrimSpace(given))
	names := make([]string, 0, len(all))
	for _, srv := range all {
		if srv.GetName() == wanted {
			return srv, nil
		}
		names = append(names, srv.GetName())
	}
	slices.Sort(names)
	if len(names) == 0 {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("there's no server %s, as the fleet has none yet. Add one first", given))
	}
	return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("there's no server %s in the fleet. Choose %s, by name or ID", given, human.Either(names)))
}

// RenameServer gives a server another name, by the rules a name given at join
// follows, and keeps every setting that named it by its old name right (ADR 0128).
func (s *Service) RenameServer(ctx context.Context, req *connect.Request[dockwellv1.RenameServerRequest]) (*connect.Response[dockwellv1.RenameServerResponse], error) {
	p, ok := authapi.PrincipalFrom(ctx)
	if !ok {
		return nil, authapi.ReasonError(connect.CodeUnauthenticated, auth.ErrUnauthenticated, authapi.ReasonUnauthenticated)
	}
	// One at a time on this control plane (renameMu).
	s.renameMu.Lock()
	defer s.renameMu.Unlock()
	current, err := s.serverNamed(req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	id := current.GetId()
	name, err := identity.CheckServerName(req.Msg.GetName())
	if err != nil {
		return nil, authapi.Invalid(errors.New(strings.TrimPrefix(err.Error(), identity.ErrBadServerName.Error()+": ")))
	}
	if name == current.GetName() {
		return connect.NewResponse(&dockwellv1.RenameServerResponse{Server: current}), nil
	}
	taken := func() error {
		return authapi.Invalid(fmt.Errorf("another server is named %s, so %s keeps its name. Choose another name", name, current.GetName()))
	}
	if slices.ContainsFunc(s.fleet.List(), func(srv *dockwellv1.Server) bool { return srv.GetId() != id && srv.GetName() == name }) {
		return nil, taken()
	}
	client, _ := authapi.ClientFrom(ctx)
	by := fleet.Setting{Actor: p.Actor(), Surface: client.Surface(p)}
	if err := s.db.View(ctx, func(tx *store.Tx) error {
		by.Who = actors.New().In(ctx, tx).Actor(p.Actor())
		return nil
	}); err != nil {
		return nil, err
	}
	// What names it by its old name names it by its ID first, so nothing reads a
	// name that's gone: the ID stays right whether the rename lands or not.
	if s.scheduler != nil {
		if err := s.scheduler.KeepServerNamed(ctx, id, current.GetName(), name, revision.By{Actor: by.Actor, Via: by.Surface}); err != nil {
			return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s keeps its name, as Dockwell couldn't name it by its ID in the build settings that name it: %w", current.GetName(), err))
		}
	}
	srv, _, err := s.fleet.Rename(ctx, id, name, by)
	switch {
	case errors.Is(err, fleet.ErrNotFound):
		return nil, connect.NewError(connect.CodeNotFound, errors.New("there's no server "+id+". List them with ListServers"))
	case errors.Is(err, fleet.ErrNameTaken):
		return nil, taken()
	case err != nil:
		return nil, err
	}
	if s.agents != nil {
		s.agents.Renamed(id, name)
	}
	return connect.NewResponse(&dockwellv1.RenameServerResponse{Server: srv}), nil
}

// WatchServers streams every server, marks the end of that snapshot, then
// streams each change. A client that reads slowly is sent each server as it
// stands when it can take it, and misses what changed in between.
func (s *Service) WatchServers(ctx context.Context, _ *connect.Request[dockwellv1.WatchServersRequest], stream *connect.ServerStream[dockwellv1.WatchServersResponse]) error {
	snapshot, updates := s.fleet.Watch(ctx)
	for _, srv := range snapshot {
		if err := stream.Send(&dockwellv1.WatchServersResponse{Server: srv}); err != nil {
			return err
		}
	}
	if err := stream.Send(&dockwellv1.WatchServersResponse{SnapshotComplete: true}); err != nil {
		return err
	}
	beat := time.NewTicker(HeartbeatEvery)
	defer beat.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-beat.C:
			if err := stream.Send(&dockwellv1.WatchServersResponse{Heartbeat: true}); err != nil {
				return err
			}
		case u, ok := <-updates:
			if !ok {
				return nil // the client went away; nothing failed
			}
			if err := stream.Send(&dockwellv1.WatchServersResponse{Server: u.Server, Removed: u.Removed}); err != nil {
				return err
			}
		}
	}
}

// Mesh wires the private network's live status into ServerService.
func (s *Service) Mesh(m interface {
	Status(context.Context) (*dockwellv1.GetServerMeshResponse, error)
},
) *Service {
	s.mesh = m
	return s
}

// GetServerMesh lists private addresses, links and recent peer health.
func (s *Service) GetServerMesh(ctx context.Context, _ *connect.Request[dockwellv1.GetServerMeshRequest]) (*connect.Response[dockwellv1.GetServerMeshResponse], error) {
	if s.mesh == nil {
		return connect.NewResponse(&dockwellv1.GetServerMeshResponse{}), nil
	}
	status, err := s.mesh.Status(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the mesh status couldn't be read. Try again"))
	}
	return connect.NewResponse(status), nil
}
