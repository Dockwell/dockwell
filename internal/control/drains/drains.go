// SPDX-License-Identifier: AGPL-3.0-only

// Package drains projects reviewed log exports to the servers that run them.
package drains

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// Service keeps the latest status per server in memory only.
type Service struct {
	db      *store.DB
	engine  *revision.Engine
	agents  *agentapi.Agents
	refresh sync.Mutex
	mu      sync.Mutex
	status  map[string]*v.DrainStatus
	sources map[string]map[string]string
}

// New attaches stream and change hooks before any agent connects.
func New(db *store.DB, e *revision.Engine, agents *agentapi.Agents) *Service {
	s := &Service{db: db, engine: e, agents: agents, status: map[string]*v.DrainStatus{}, sources: map[string]map[string]string{}}
	if agents != nil {
		agents.OnDrainStatus(s.record)
		agents.BeforeDrains(func(session *agentapi.Session) { s.syncGrant(context.Background(), session) })
		e.OnLogDrains(s.refreshAll)
	}
	return s
}

// Run renews grants once a day, including through quiet periods.
func (s *Service) Run(ctx context.Context) {
	t := time.NewTicker(24 * time.Hour)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.refreshAll(ctx)
		}
	}
}

func (s *Service) refreshAll(ctx context.Context) {
	if s.agents != nil {
		for _, server := range s.agents.Connected() {
			if session, ok := s.agents.Session(server); ok {
				s.syncGrant(ctx, session)
			}
		}
	}
}

func (s *Service) syncGrant(ctx context.Context, session *agentapi.Session) {
	s.refresh.Lock()
	defer s.refresh.Unlock()
	server := session.DrainServer()
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		_ = session.GrantDrains(ctx, nil)
		return
	}
	var grants []drain.Grant
	sources := map[string]string{}
	for _, row := range rows {
		if row.Held || row.Spec.GetPaused() {
			continue
		}
		spec := proto.CloneOf(row.Spec)
		spec.Allow = slices.DeleteFunc(spec.Allow, func(a *r.DrainAllow) bool { return !slices.Contains(a.GetServers(), server) })
		if len(spec.Allow) == 0 {
			continue
		}
		for _, a := range spec.Allow {
			a.Servers = []string{server}
			sources[row.ID+"/"+a.GetService()] = row.Name
		}
		grants = append(grants, drain.Grant{ID: row.ID, Spec: spec, Connection: row.Connection})
	}
	if err = session.GrantDrains(ctx, grants); err != nil {
		return
	}
	before := s.sources[server]
	s.sources[server] = sources
	if len(sources)+len(before) == 0 {
		return
	}
	_ = s.db.Update(ctx, func(tx *store.Tx) error {
		record := func(key, name, op string) error {
			drainID, subject, _ := strings.Cut(key, "/")
			return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: time.Now(), Actor: "drain:" + drainID, Action: "logs.read", Subject: subject, Target: subject, Detail: name + " " + op + " sending logs on " + server, Surface: store.SurfaceAutomatic})
		}
		for key, name := range before {
			if _, ok := sources[key]; !ok {
				if err := record(key, name, "stopped"); err != nil {
					return err
				}
			}
		}
		for key, name := range sources {
			if _, ok := before[key]; !ok {
				if err := record(key, name, "started"); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func (s *Service) record(server string, st *v.DrainStatus) {
	if st.GetDrain() == "" || len(st.GetSources()) > 1024 {
		return
	}
	st = proto.CloneOf(st)
	st.Server = server
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status[server+"/"+st.GetDrain()] = st
}

func visible(ctx context.Context, row revision.LogDrain) bool {
	caller, ok := place.CallerFrom(ctx)
	if !ok || caller.TokenID != "" && !caller.TokenExports {
		return false
	}
	if strings.HasPrefix(row.Scope, "prj_") {
		return store.RoleRank(place.Holds(caller.Grants, place.Place{Project: row.Scope})) >= store.RoleRank(store.RoleDeveloper)
	}
	return store.RoleRank(place.Holds(caller.Grants, place.Install)) >= store.RoleRank(store.RoleAdmin)
}

func servers(d *r.DrainSpec) []string {
	var ids []string
	for _, a := range d.GetAllow() {
		ids = append(ids, a.GetServers()...)
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (s *Service) info(row revision.LogDrain) *v.DrainInfo {
	spec := proto.CloneOf(row.Spec)
	spec.ReplicaKey = nil
	u, _ := url.Parse(drain.Endpoint(row.Connection))
	kind := "OTLP"
	if row.Connection.GetLoki() != nil {
		kind = "Loki"
	}
	info := &v.DrainInfo{Id: row.ID, Name: row.Name, Spec: spec, Host: u.Host, Kind: kind, Held: row.Held, Revision: row.Revision, Scope: row.Scope}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range servers(spec) {
		st := s.status[id+"/"+row.ID]
		if st == nil {
			st = &v.DrainStatus{Drain: row.ID, Server: id, Code: "waiting"}
		}
		info.Servers = append(info.Servers, proto.CloneOf(st))
	}
	return info
}

// ListDrains omits connections and replica keys from the public projections.
func (s *Service) ListDrains(ctx context.Context, _ *connect.Request[v.ListDrainsRequest]) (*connect.Response[v.ListDrainsResponse], error) {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil, err
	}
	out := &v.ListDrainsResponse{}
	for _, row := range rows {
		if visible(ctx, row) {
			out.Drains = append(out.Drains, s.info(row))
		}
	}
	return connect.NewResponse(out), nil
}

func (s *Service) find(ctx context.Context, name string) (revision.LogDrain, error) {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return revision.LogDrain{}, err
	}
	for _, row := range rows {
		if (row.Name == name || row.ID == name) && visible(ctx, row) {
			return row, nil
		}
	}
	return revision.LogDrain{}, connect.NewError(connect.CodeNotFound, errors.New("no log drain by that name is available"))
}

// GetDrain reads one project's or the install's export.
func (s *Service) GetDrain(ctx context.Context, req *connect.Request[v.GetDrainRequest]) (*connect.Response[v.GetDrainResponse], error) {
	row, err := s.find(ctx, req.Msg.GetId())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v.GetDrainResponse{Drain: s.info(row)}), nil
}

// CheckDrain probes each selected service's own servers.
func (s *Service) CheckDrain(ctx context.Context, req *connect.Request[v.CheckDrainRequest]) (*connect.Response[v.CheckDrainResponse], error) {
	var row revision.LogDrain
	var err error
	if req.Msg.GetId() == "" {
		row, err = s.engine.LogDrainForm(ctx, req.Msg.GetConnection(), req.Msg.GetAllow())
		if err != nil || !visible(ctx, row) {
			return nil, connect.NewError(connect.CodePermissionDenied, errors.New("choose services and a connection in your projects"))
		}
	} else {
		row, err = s.find(ctx, req.Msg.GetId())
	}
	if err != nil {
		return nil, err
	}
	if row.Held {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("review the changed destination before checking it"))
	}
	out := &v.CheckDrainResponse{}
	for _, server := range servers(row.Spec) {
		st := &v.DrainStatus{Server: server, Drain: row.ID, Code: "offline"}
		if session, ok := s.agents.Session(server); ok {
			result, err := session.CheckDrain(ctx, row.Connection)
			if err != nil {
				return nil, err
			}
			st.Code = result.GetCode()
			if result.GetPassed() && (!result.GetPrivate() || result.GetCode() == "accepted") {
				st.Code = "passed"
				if result.GetReads() {
					st.Code = "reads"
				} else if result.GetLegacy() {
					st.Code = "legacy"
				}
			}
		}
		out.Servers = append(out.Servers, st)
	}
	return connect.NewResponse(out), nil
}

// Failures returns an alert subject for each connected server with a
// persistent delivery problem. The alert evaluator applies the ten-minute hold.
func (s *Service) Failures(ctx context.Context) (map[string]string, error) {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range rows {
		if row.Held || row.Spec.GetPaused() {
			continue
		}
		for _, st := range s.info(row).GetServers() {
			session, ok := s.agents.Session(st.GetServer())
			if !ok || session == nil {
				continue
			}
			switch st.GetCode() {
			case "key", "checkpoint", "gap", "blocked", "unreachable", "policy":
				out[row.ID+"/"+st.GetServer()] = row.Name
			default:
				if st.GetGrowing() || st.GetBehindBytes() > 0 && time.Now().Unix()-st.GetLastAccepted() > 600 {
					out[row.ID+"/"+st.GetServer()] = row.Name
				}
			}
		}
	}
	return out, nil
}

// Uses names every drain that prevents deleting its connection.
func (s *Service) Uses(ctx context.Context) (map[string][]string, error) {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string][]string{}
	for _, row := range rows {
		name := row.Spec.GetConnection()
		out[name] = append(out[name], row.Name)
	}
	return out, nil
}

// Destinations is the only drain detail disclosed to log viewers.
func (s *Service) Destinations(ctx context.Context, service string) []string {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, row := range rows {
		if !row.Held && !row.Spec.GetPaused() && slices.ContainsFunc(row.Spec.GetAllow(), func(a *r.DrainAllow) bool { return a.GetService() == service }) {
			info := s.info(row)
			out = append(out, info.GetKind()+" ("+info.GetHost()+")")
		}
	}
	return out
}
