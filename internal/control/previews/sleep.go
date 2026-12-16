// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/agentapi"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

type sleepReport struct {
	session *agentapi.Session
	state   *agentv1.PreviewSleep
}

type previewSync struct {
	agents        *agentapi.Agents
	refreshNeeded chan struct{}
	reports       chan sleepReport
}

func newPreviewSync() previewSync {
	return previewSync{refreshNeeded: make(chan struct{}, 1), reports: make(chan sleepReport, 64)}
}

func (s *previewSync) refresh() {
	select {
	case s.refreshNeeded <- struct{}{}:
	default:
	}
}

// SetAgents subscribes to full preview reports and allocation refreshes.
func (h *Handler) SetAgents(a *agentapi.Agents) {
	if a == nil {
		return
	}
	h.sleep.agents = a
	a.OnConnect(func(string) { h.sleep.refresh() })
	a.OnPreviewSleep(func(session *agentapi.Session, state *agentv1.PreviewSleep) {
		// Never hold up the stream that also delivers call results. Every
		// allocation sync returns a full snapshot, including after an overflow.
		select {
		case h.sleep.reports <- sleepReport{session, state}:
		default:
			h.sleep.refresh()
		}
	})
}

// RunSleep keeps the agent's desired budget up to date. Admission, timers
// and the request path all continue on the server without this worker.
func (h *Handler) RunSleep(ctx context.Context) {
	a := h.sleep.agents
	if a == nil {
		return
	}
	h.sleep.refresh()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case r := <-h.sleep.reports:
			if err := h.acceptSleep(ctx, r); err != nil {
				h.logger.Warn("cannot save preview state", "error", err)
			}
			continue
		case <-tick.C:
			enabled, err := h.hasPreviewPolicy(ctx)
			if err != nil {
				h.logger.Warn("cannot read preview policies", "error", err)
			}
			if !enabled {
				continue
			}
		case <-h.sleep.refreshNeeded:
		}
		desired, err := h.allocations(ctx)
		if err != nil {
			h.logger.Warn("cannot read preview allocations", "error", err)
			continue
		}
		for _, server := range a.Connected() {
			s, ok := a.Session(server)
			if !ok || !s.SupportsPreviewSleep() {
				continue
			}
			want := desired[server]
			if want == nil && !s.HasPreviews() {
				continue
			}
			if want == nil {
				want = &agentv1.PreviewAllocations{}
			}
			state, err := s.AllocatePreviews(ctx, want)
			if err == nil {
				err = h.acceptSleep(ctx, sleepReport{s, state})
			}
			if err != nil && ctx.Err() == nil {
				h.logger.Warn("cannot sync preview allocations", "server", server, "error", err)
			}
		}
	}
}

// Explicit refreshes still deliver teardown and reconnect updates even
// after the last policy is disabled.
func (h *Handler) hasPreviewPolicy(ctx context.Context) (bool, error) {
	enabled := false
	err := h.db.View(ctx, func(tx *store.Tx) error {
		envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		for _, r := range envs {
			var env resourcev1.Environment
			if err := proto.Unmarshal(r.Spec, &env); err != nil {
				return err
			}
			if env.GetPreviews().GetEnabled() {
				enabled = true
				break
			}
		}
		return nil
	})
	return enabled, err
}

func (h *Handler) allocations(ctx context.Context) (map[string]*agentv1.PreviewAllocations, error) {
	out := map[string]*agentv1.PreviewAllocations{}
	err := h.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.PreviewPlacements(ctx)
		if err != nil {
			return err
		}
		policies := map[string]*resourcev1.PreviewPolicy{}
		projects := map[string]map[string]*agentv1.PreviewAllocation{}
		for _, row := range rows {
			policy, cached := policies[row.Source]
			if !cached {
				src, err := tx.GetResourceByID(ctx, row.Source)
				if err != nil && !errors.Is(err, store.ErrNotFound) {
					return err
				}
				var env resourcev1.Environment
				if err := proto.Unmarshal(src.Spec, &env); err != nil {
					return err
				}
				policy = env.GetPreviews()
				policies[row.Source] = policy
			}
			limit := cmp.Or(policy.GetMemoryGib(), 4)
			if projects[row.Server] == nil {
				projects[row.Server] = map[string]*agentv1.PreviewAllocation{}
			}
			a := projects[row.Server][row.Project]
			if a == nil {
				a = &agentv1.PreviewAllocation{ProjectId: row.Project, MemoryGib: limit, SleepAfter: map[string]string{}}
				projects[row.Server][row.Project] = a
			}
			// Two source environments must not multiply the project's allocation.
			a.MemoryGib = min(a.GetMemoryGib(), limit)
			a.SleepAfter[row.Environment] = policy.GetSleepAfter()
		}
		for server, byProject := range projects {
			all := &agentv1.PreviewAllocations{}
			for _, project := range slices.Sorted(maps.Keys(byProject)) {
				all.Projects = append(all.Projects, byProject[project])
			}
			out[server] = all
		}
		return nil
	})
	return out, err
}

// Like the desired cache ID, the control plane keeps only an observation.
// The agent's sealed record is authoritative.
func sleepKey(env string) string { return "preview.sleep." + env }

func readSleep(ctx context.Context, tx *store.Tx, env string) (*agentv1.PreviewSleepState, error) {
	b, err := tx.GetSetting(ctx, sleepKey(env))
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	s := &agentv1.PreviewSleepState{}
	return s, proto.Unmarshal(b, s)
}

func (h *Handler) acceptSleep(ctx context.Context, r sleepReport) error {
	unlock := h.lockLane("sleep:" + r.session.PreviewServer())
	defer unlock()
	return h.acceptSleepLocked(ctx, r, "", revision.By{})
}

func (h *Handler) acceptSleepLocked(ctx context.Context, r sleepReport, manual string, who revision.By) error {
	s := r.session
	server := s.PreviewServer()
	if current, _ := h.sleep.agents.Session(server); current != s || r.state == nil || s.PreviewSequence() >= r.state.GetSequence() {
		return nil
	}
	err := h.db.Update(ctx, func(tx *store.Tx) error {
		placements, err := tx.PreviewPlacements(ctx)
		if err != nil {
			return err
		}
		return h.saveReport(ctx, tx, server, placements, r.state, manual, who)
	})
	if err == nil {
		s.SawPreviewSequence(r.state.GetSequence())
	}
	return err
}

func (h *Handler) saveReport(ctx context.Context, tx *store.Tx, server string, placements []store.PreviewPlacement, report *agentv1.PreviewSleep, manual string, who revision.By) error {
	states := map[string]*agentv1.PreviewSleepState{}
	for _, s := range report.GetPreviews() {
		if s.GetLastRequest() != nil && !s.GetLastRequest().IsValid() || s.GetSleepsAt() != nil && !s.GetSleepsAt().IsValid() {
			continue
		}
		states[s.GetEnvironmentId()] = s
	}
	for _, row := range placements {
		if row.Server != server {
			continue
		}
		old, err := readSleep(ctx, tx, row.Environment)
		if err != nil {
			return err
		}
		state := states[row.Environment]
		if proto.Equal(old, state) {
			continue
		}
		if state == nil {
			if err := tx.DeleteSetting(ctx, sleepKey(row.Environment)); err != nil {
				return err
			}
			continue
		}
		b, err := proto.Marshal(state)
		if err != nil {
			return err
		}
		if err := tx.PutSetting(ctx, sleepKey(row.Environment), b); err != nil {
			return err
		}
		if old.GetAsleep() == state.GetAsleep() {
			continue
		}
		p, err := tx.GetPreviewByEnvironment(ctx, row.Environment)
		if err != nil {
			return err
		}
		action := ActionWoke
		if state.GetAsleep() {
			action = ActionSlept
		}
		actor := revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic}
		if row.Environment == manual {
			actor = who
		}
		if err := h.recordEvent(ctx, tx, action, p, "", actor); err != nil {
			return err
		}
	}
	return nil
}

// SleepPreview asks the hosting agent to stop the preview in place.
func (h *Handler) SleepPreview(ctx context.Context, req *connect.Request[dockwellv1.SleepPreviewRequest]) (*connect.Response[dockwellv1.SleepPreviewResponse], error) {
	p, err := h.power(ctx, req.Msg.GetId(), req.Msg.GetProject(), true, false)
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.SleepPreviewResponse{Preview: p}), nil
}

// WakePreview asks the hosting agent to admit and start a sleeping preview.
func (h *Handler) WakePreview(ctx context.Context, req *connect.Request[dockwellv1.WakePreviewRequest]) (*connect.Response[dockwellv1.WakePreviewResponse], error) {
	p, err := h.power(ctx, req.Msg.GetId(), req.Msg.GetProject(), false, req.Msg.GetStartStopped())
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&dockwellv1.WakePreviewResponse{Preview: p}), nil
}

func (h *Handler) power(ctx context.Context, id, project string, asleep, startStopped bool) (*dockwellv1.Preview, error) {
	p, tree, err := h.findPreview(ctx, id, project, "")
	if err != nil {
		return nil, err
	}
	if asleep || startStopped {
		_, src, err := tree.Resolve(p.ProjectID, p.SourceEnvironmentID)
		if err != nil {
			return nil, mapScopeErr(err)
		}
		need := store.RoleDeveloper
		if src.Protected {
			need = store.RoleAdmin
		}
		if caller, ok := place.CallerFrom(ctx); ok && store.RoleRank(place.Holds(caller.Grants, place.Place{Project: p.ProjectID})) < store.RoleRank(need) {
			action := "put this preview to sleep"
			if startStopped {
				action = "start containers stopped by a person"
			}
			return nil, authapi.ReasonError(connect.CodePermissionDenied, fmt.Errorf("only an editor of %s can %s", src.Name, action), authapi.ReasonNeedsRole)
		}
	}
	unlock := h.lockLane(previewLaneKey(p.SourceEnvironmentID, p.PullRequest, p.ID))
	defer unlock()
	p = h.syncState(ctx, p)
	if p.State != store.PreviewActive && (asleep || p.State != store.PreviewWaiting || !h.enrichedPreviewProto(ctx, p, tree).GetAsleep()) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("only an active preview can sleep or wake"))
	}
	all, err := h.allocations(ctx)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	var session *agentapi.Session
	var desired *agentv1.PreviewAllocations
	for server, a := range all {
		for _, project := range a.GetProjects() {
			if _, ok := project.GetSleepAfter()[p.EnvironmentID]; ok && h.sleep.agents != nil {
				session, _ = h.sleep.agents.Session(server)
				desired = a
			}
		}
	}
	if session == nil {
		return nil, connect.NewError(connect.CodeUnavailable, errors.New("the preview server is offline. Try again when it reconnects"))
	}
	if !session.SupportsPreviewSleep() {
		return nil, connect.NewError(connect.CodeFailedPrecondition, errors.New("update the preview server's agent to sleep and wake previews"))
	}
	if _, err = session.AllocatePreviews(ctx, desired); err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, err)
	}
	// The stream may carry this transition before the call returns. Record
	// the actor from the call before accepting the duplicate stream report.
	release := h.lockLane("sleep:" + session.PreviewServer())
	defer release()
	state, err := session.PreviewPower(ctx, p.EnvironmentID, asleep, startStopped)
	if err != nil {
		return nil, connect.NewError(connect.CodeFailedPrecondition, err)
	}
	if err := h.acceptSleepLocked(ctx, sleepReport{session, state}, p.EnvironmentID, actorFrom(ctx)); err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	return h.enrichedPreviewProto(ctx, p, tree), nil
}
