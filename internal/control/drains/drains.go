// SPDX-License-Identifier: AGPL-3.0-only

// Package drains distributes agent grants and sends control-plane events.
package drains

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	a "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	r "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/drain"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/netguard"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// Service keeps agent health in memory and control health with each checkpoint.
type Service struct {
	policy    netguard.DrainPolicy
	clientFor func(*r.ConnectionSpec, netguard.DialFunc) *http.Client
	memory    drain.Memory

	db      *store.DB
	engine  *revision.Engine
	agents  *agentapi.Agents
	refresh sync.Mutex
	mu      sync.Mutex
	status  map[string]*v.DrainStatus
	sources map[string]map[string]string
	started map[string]map[string]string
}

// New attaches stream and change hooks before any agent connects.
func New(db *store.DB, e *revision.Engine, agents *agentapi.Agents) *Service {
	s := &Service{clientFor: drain.ClientFor, db: db, engine: e, agents: agents, status: map[string]*v.DrainStatus{}, sources: map[string]map[string]string{}, started: map[string]map[string]string{}}
	s.policy = netguard.DrainPolicy{Local: netguard.InterfaceHosts, Docker: dockerRanges, Mesh: s.meshRanges}
	if e != nil {
		e.OnControlProbe(s.Probe)
	}
	if agents != nil {
		agents.OnDrainStatus(s.record)
		agents.BeforeDrains(func(session *agentapi.Session) { s.syncGrant(context.Background(), session) })
		e.OnLogDrains(s.refreshAll)
	}
	return s
}

// Run sends control-plane events and renews agent grants once a day.
func (s *Service) Run(ctx context.Context) {
	done := make(chan struct{})
	go func() { defer close(done); s.runSender(ctx) }()
	defer func() { <-done }()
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
		if session.GrantDrains(ctx, nil) == nil {
			s.replaceSources(ctx, server, nil)
		}
		return
	}
	var grants []drain.Grant
	sources := map[string]string{}
	for _, row := range rows {
		if row.Held || row.Spec.GetPaused() || !drain.Known(row.Spec.GetSources()) {
			continue
		}
		spec := proto.CloneOf(row.Spec)
		spec.Allow = slices.DeleteFunc(spec.Allow, func(a *r.DrainAllow) bool { return !slices.Contains(a.GetServers(), server) })
		// A server's own sources go to the servers the drain names, each
		// told of itself alone.
		spec.Servers = slices.DeleteFunc(spec.Servers, func(s *r.DrainServer) bool { return s.GetServer() != server })
		if len(spec.Allow) == 0 && len(spec.Servers) == 0 {
			continue
		}
		for _, a := range spec.Allow {
			a.Servers = []string{server}
			// A service's logs are read for app logs alone.
			if drain.Logs(spec.GetSources()) {
				sources[row.ID+"/"+a.GetService()] = row.Name
			}
		}
		// Each server source this server is granted, by its own run.
		for _, s := range spec.Servers {
			for _, src := range drain.ServerSources(spec.GetSources()) {
				if s.GetSourceApprovals()[drain.ApprovalKey(src)] > 0 {
					sources[row.ID+"/"+drain.ServerKey(src)] = row.Name
				}
			}
		}
		grants = append(grants, drain.Grant{ID: row.ID, Spec: spec, Connection: row.Connection})
	}
	if err = session.GrantDrains(ctx, grants); err != nil {
		return
	}
	s.replaceSources(ctx, server, sources)
}

// Grant delivery establishes eligibility. Only a report from the authenticated
// agent can start a read. Keep the acknowledged set beside its audit events so
// reconnects and control restarts cannot duplicate a start.
func (s *Service) replaceSources(ctx context.Context, server string, sources map[string]string) {
	s.sources[server] = sources
	s.reconcileReads(ctx, server, nil)
}

// Caller holds refresh. The setting contains only source IDs and drain names.
func (s *Service) reconcileReads(ctx context.Context, server string, st *v.DrainStatus) {
	allowed := s.sources[server]
	next := func(before map[string]string) map[string]string {
		out := map[string]string{}
		for key, name := range before {
			if allowed[key] != "" {
				out[key] = name
			}
		}
		start := func(service string) {
			key := st.GetDrain() + "/" + service
			if name := allowed[key]; name != "" {
				out[key] = name
			}
		}
		for _, src := range st.GetSources() {
			start(src.GetService())
		}
		for _, service := range st.GetKeptServices() {
			start(service)
		}
		return out
	}
	if prev, ok := s.started[server]; ok && maps.Equal(prev, next(prev)) {
		return
	}
	var committed map[string]string
	err := s.db.Update(ctx, func(tx *store.Tx) error {
		setting := "server.drain_reads." + server
		raw, err := tx.GetSetting(ctx, setting)
		before := map[string]string{}
		if err == nil {
			if err := json.Unmarshal(raw, &before); err != nil {
				return err
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		committed = next(before)
		if maps.Equal(before, committed) {
			return nil
		}
		record := func(key, name, op string) error {
			drainID, subject, _ := strings.Cut(key, "/")
			return tx.RecordEvent(ctx, store.Event{ID: id.New(id.Event), At: time.Now(), Actor: "drain:" + drainID, Action: "logs.read", Subject: subject, Target: subject, Detail: name + " " + op + " sending logs on " + server, Surface: store.SurfaceAutomatic})
		}
		for key, name := range before {
			if committed[key] == "" {
				if err := record(key, name, "stopped"); err != nil {
					return err
				}
			}
		}
		for key, name := range committed {
			if before[key] == "" {
				if err := record(key, name, "started"); err != nil {
					return err
				}
			}
		}
		if len(committed) == 0 {
			return tx.DeleteSetting(ctx, setting)
		}
		data, err := json.Marshal(committed)
		if err != nil {
			return err
		}
		return tx.PutSetting(ctx, setting, data)
	})
	if err == nil {
		s.started[server] = committed
	} else {
		delete(s.started, server)
	}
}

func (s *Service) record(server string, st *v.DrainStatus) {
	if st.GetDrain() == "" || len(st.GetSources()) > 1024 {
		return
	}
	s.refresh.Lock()
	if (len(st.GetSources()) > 0 || len(st.GetKeptServices()) > 0) && len(s.sources[server]) > 0 {
		s.reconcileReads(context.Background(), server, st)
	}
	s.refresh.Unlock()
	st = proto.CloneOf(st)
	st.KeptServices = nil
	st.Server = server
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status[server+"/"+st.GetDrain()] = st
}

func visible(ctx context.Context, row revision.LogDrain) bool {
	caller, ok := place.CallerFrom(ctx)
	// A token sees a drain only with the grant for what it sends.
	if !ok {
		return false
	}
	if slices.ContainsFunc(row.Spec.GetSources(), drain.ControlSource) {
		return revision.MayExportControl(ctx, row.Spec.GetSources())
	}
	sendsLogs, sendsMetrics := drain.Reads(row.Spec.GetSources()), drain.Metrics(row.Spec.GetSources())
	if caller.TokenID != "" && (!caller.TokenExports || !sendsLogs) && (!caller.TokenMetrics || !sendsMetrics) {
		return false
	}
	// A token never reads the system log, nor what a drain of it says
	// (ADR 0067).
	if caller.TokenID != "" && drain.SessionOnly(row.Spec.GetSources()) {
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
	for _, s := range d.GetServers() {
		ids = append(ids, s.GetServer())
	}
	slices.Sort(ids)
	return slices.Compact(ids)
}

func (s *Service) info(ctx context.Context, row revision.LogDrain) *v.DrainInfo {
	spec := proto.CloneOf(row.Spec)
	spec.ReplicaKey = nil
	// An address that can't be read lists no host, never a nil URL.
	host, _ := drain.EndpointHost(row.Connection)
	kind := "OTLP"
	switch c := row.Connection; {
	case c.GetLoki() != nil:
		kind = "Loki"
	case c.GetDatadog() != nil:
		kind = "Datadog"
	case c.GetSyslog() != nil:
		kind = "Syslog"
	case c.GetHttpsJson() != nil:
		kind = "JSON lines"
	}
	info := &v.DrainInfo{Id: row.ID, Name: row.Name, Spec: spec, Host: host, Kind: kind, Held: row.Held, Revision: row.Revision, Scope: row.Scope}
	if drain.ControlOnly(spec.GetSources()) {
		info.Servers = s.controlStatus(ctx, row)
		return info
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range servers(spec) {
		st := s.status[id+"/"+row.ID]
		if st == nil {
			st = &v.DrainStatus{Drain: row.ID, Server: id, Code: "waiting"}
		}
		st = proto.CloneOf(st)
		// A server's times mislead when its clock is off (ADR 0141 section 7).
		if s.agents != nil && drain.Metrics(spec.GetSources()) {
			if skew := s.agents.ClockSkew(id); skew > 30*time.Second || skew < -30*time.Second {
				st.ClockSkewSeconds = int64(skew / time.Second)
			}
		}
		info.Servers = append(info.Servers, st)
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
			info := s.info(ctx, row)
			if !maySeeEndpoint(ctx) {
				info.Host = ""
			}
			out.Drains = append(out.Drains, info)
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
	info := s.info(ctx, row)
	if !maySeeEndpoint(ctx) {
		info.Host = ""
	}
	return connect.NewResponse(&v.GetDrainResponse{Drain: info}), nil
}

// formKeepsServers refuses a form check of a saved drain that lists its
// servers, with server sources and neither servers nor a selector: that reads
// as every server, which the drain doesn't read.
func (s *Service) formKeepsServers(ctx context.Context, req *v.CheckDrainRequest) error {
	if req.GetId() == "" || !drain.OnServers(req.GetSources()) || strings.TrimSpace(req.GetServerSelector()) != "" || len(req.GetServers()) > 0 {
		return nil
	}
	saved, err := s.find(ctx, req.GetId())
	if err != nil {
		return err
	}
	if saved.Spec.GetServerSelector() == "" && len(saved.Spec.GetServers()) > 0 {
		return connect.NewError(connect.CodeInvalidArgument, errors.New("this drain reads only the servers it lists, so a check that names none would read every server; name its servers or a selector"))
	}
	return nil
}

// CheckDrain probes from the source, either the control plane or the selected agents.
func (s *Service) CheckDrain(ctx context.Context, req *connect.Request[v.CheckDrainRequest]) (*connect.Response[v.CheckDrainResponse], error) {
	var row revision.LogDrain
	var err error
	// The form is checked as it stands, with its id when it edits a saved
	// drain; an id alone checks the drain as saved.
	form := req.Msg.GetId() == "" || req.Msg.GetConnection() != ""
	if form {
		if err := s.formKeepsServers(ctx, req.Msg); err != nil {
			return nil, err
		}
		row, err = s.engine.LogDrainForm(ctx, req.Msg.GetConnection(), req.Msg.GetAllow(), req.Msg.GetSources(), req.Msg.GetScope(), req.Msg.GetServerSelector(), req.Msg.GetServers())
		if errors.Is(err, revision.ErrInvalid) {
			return nil, connect.NewError(connect.CodeInvalidArgument, err)
		}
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
	sources := row.Spec.GetSources()
	if form {
		sources = req.Msg.GetSources()
	}
	out := &v.CheckDrainResponse{}
	spec := proto.CloneOf(row.Spec)
	spec.Sources = sources
	if n, hosts, apps := s.engine.DrainSeries(spec); n > 0 {
		out.Series = &v.DrainSeries{Total: uint32(hosts + apps), Servers: uint32(n), Hosts: uint32(hosts), Apps: uint32(apps)} //nolint:gosec // bounded by the series caps
	}
	if drain.ControlOnly(sources) {
		code := checkCode(s.Probe(ctx, row.Connection))
		out.Servers = append(out.Servers, &v.DrainStatus{Code: code, Drain: row.ID})
		return connect.NewResponse(out), nil
	}
	for _, server := range servers(row.Spec) {
		st := &v.DrainStatus{Server: server, Drain: row.ID, Code: "offline"}
		if session, ok := s.agents.Session(server); ok {
			result, err := session.CheckDrain(ctx, row.Connection, sources)
			if err != nil {
				return nil, err
			}
			st.Code = checkCode(result)
		}
		out.Servers = append(out.Servers, st)
	}
	return connect.NewResponse(out), nil
}

func checkCode(result *a.DrainCheckResult) string {
	if !result.GetPassed() || result.GetPrivate() && result.GetCode() != "accepted" {
		return result.GetCode()
	}
	if result.GetReads() {
		return "reads"
	}
	if result.GetLegacy() {
		return "legacy"
	}
	return "passed"
}

// Failures returns an alert subject for each sender with a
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
		for _, st := range s.info(ctx, row).GetServers() {
			if drain.ControlOnly(row.Spec.GetSources()) {
				if failing(st) {
					key := row.ID + "/"
					if slices.Contains(row.Spec.GetSources(), drain.SourceAudit) {
						key = store.AuditDrainPrefix + key
					}
					out[key] = row.Name
				}
				continue
			}
			session, ok := s.agents.Session(st.GetServer())
			if !ok || session == nil {
				continue
			}
			if failing(st) {
				out[row.ID+"/"+st.GetServer()] = row.Name
			}
		}
	}
	return out, nil
}

func failing(st *v.DrainStatus) bool {
	// A drain's metrics fail as its logs do, though the logs may still send.
	switch st.GetMetrics().GetCode() {
	case "key", "checkpoint", "unreachable", "limit":
		return true
	}
	switch st.GetCode() {
	case "key", "checkpoint", "gap", "journal_gap", "managed_full", "managed_read", "managed_save", "managed_adoptions", "blocked", "loki_blocked", "unreachable", "policy", "mask", "limit":
		return true
	default:
		return st.GetGrowing() || st.GetBehindBytes() > 0 && time.Now().Unix()-st.GetLastAccepted() > 600
	}
}

// Sources is what the drains on a connection send, for its check, or nil
// when none uses it.
func (s *Service) Sources(ctx context.Context, name string) []string {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil
	}
	return sourcesOn(rows, name)
}

// sourcesOn is what the drains on a connection send, sorted, container logs
// for a drain saved with no sources.
func sourcesOn(rows []revision.LogDrain, name string) []string {
	var out []string
	for _, row := range rows {
		if row.Spec.GetConnection() != name {
			continue
		}
		sources := row.Spec.GetSources()
		if len(sources) == 0 {
			sources = []string{drain.SourceLogs}
		}
		for _, src := range sources {
			if !slices.Contains(out, src) {
				out = append(out, src)
			}
		}
	}
	slices.Sort(out)
	return out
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

// KeyServers names the servers with active authorization for this exact
// connection revision. A held or paused drain cannot grant access.
func (s *Service) KeyServers(ctx context.Context, name string, rev int) (map[string]bool, error) {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, row := range rows {
		if row.Held || row.Spec.GetPaused() || !drain.Known(row.Spec.GetSources()) || row.Spec.GetConnection() != name || row.Spec.GetConnectionRevision() != int64(rev) {
			continue
		}
		for _, server := range servers(row.Spec) {
			out[server] = true
		}
	}
	return out, nil
}

func maySeeEndpoint(ctx context.Context) bool {
	caller, ok := place.CallerFrom(ctx)
	return ok && store.RoleRank(place.Holds(caller.Grants, place.Install)) >= store.RoleRank(store.RoleAdmin)
}

// Destinations discloses endpoint hosts only to connection administrators.
func (s *Service) Destinations(ctx context.Context, service string) []string {
	rows, err := s.engine.LogDrains(ctx)
	if err != nil {
		return nil
	}
	var out []string
	for _, row := range rows {
		if !row.Held && !row.Spec.GetPaused() && slices.ContainsFunc(row.Spec.GetAllow(), func(a *r.DrainAllow) bool { return a.GetService() == service }) {
			name := row.Name
			if maySeeEndpoint(ctx) {
				name += " (" + s.info(ctx, row).GetHost() + ")"
			}
			out = append(out, name)
		}
	}
	return out
}
