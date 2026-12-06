// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/actors"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/health"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	incidentBefore     = 30 * time.Minute
	incidentAfter      = 10 * time.Minute
	incidentLogWindow  = 5 * time.Minute
	incidentRows       = 30
	incidentContainers = 6
)

// incidentLogReader reads the lines on either side of firing. Its bool says the
// server's agent is too old to read those after.
type incidentLogReader interface {
	ReadIncident(context.Context, string, string, time.Time, time.Time, time.Time) (*dockwellv1.ReadLogsResponse, bool, error)
}

// WithIncident connects the ordinary log reader and Activity event formatter.
func (h *Handler) WithIncident(logs incidentLogReader, event func(*store.Event, actors.Lookup) *dockwellv1.Event) *Handler {
	h.incidentLogs, h.incidentEvent = logs, event
	return h
}

// GetAlertIncident returns the evidence available around when the alert fired.
func (h *Handler) GetAlertIncident(ctx context.Context, req *connect.Request[dockwellv1.GetAlertIncidentRequest]) (*connect.Response[dockwellv1.GetAlertIncidentResponse], error) {
	p, signedIn := authapi.PrincipalFrom(ctx)
	// Project-scoped tokens can't call install methods. Fail closed here too if
	// a caller with a principal has only narrowed grants.
	if _, narrowed := authapi.Narrowed(ctx); signedIn && narrowed {
		return nil, connect.NewError(connect.CodePermissionDenied, errors.New("only an admin or the owner can read incidents"))
	}
	alertID := req.Msg.GetId()
	if !strings.HasPrefix(alertID, id.Alert+"_") {
		return nil, authapi.Invalid(errors.New("name an alert by its ID from ListAlerts"))
	}
	now := h.eval.now()
	res := &dockwellv1.GetAlertIncidentResponse{}
	// An uptime check's app is matched by its routes first, on its own, so a route
	// that can't be read costs that match alone and not the page (#979).
	var first store.Alert
	err := h.db.View(ctx, func(tx *store.Tx) error {
		var err error
		first, err = tx.GetAlert(ctx, alertID)
		return err
	})
	var check checkMatch
	if err == nil && resourcev1.AlertRule_Condition(first.Condition) == resourcev1.AlertRule_CONDITION_CHECK_DOWN {
		check = h.matchCheck(ctx, ReadFacts(first.Facts).Where)
	}
	var serverID string
	if err == nil {
		err = h.db.View(ctx, func(tx *store.Tx) error {
			a, err := tx.GetAlert(ctx, alertID)
			if err != nil {
				return err
			}
			serverID, err = h.incidentAt(ctx, tx, res, a, now, check)
			return err
		})
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil, authapi.ReasonError(connect.CodeNotFound, errors.New("there's no alert with that ID. See what's kept with ListAlerts"), "not_found")
	}
	if err != nil {
		return nil, h.internal(ctx, err)
	}
	page := h.incidentLogPage(ctx, res, serverID, !signedIn || p.ReadsLogs())
	if err := ctx.Err(); err != nil {
		return nil, h.internal(ctx, err)
	}
	if serverID != "" {
		err = h.db.View(ctx, func(tx *store.Tx) error { return incidentServerMetrics(ctx, tx, res) })
		if err == nil {
			err = h.incidentAppMetrics(ctx, res, serverID, page)
		}
		if err != nil {
			res.MetricsUnavailable = true
			h.logger.WarnContext(ctx, "couldn't read all incident metrics", slog.String("error", err.Error()))
		}
	}
	h.incidentCheckMetrics(res)
	return connect.NewResponse(res), nil
}

func (h *Handler) incidentAt(ctx context.Context, tx *store.Tx, res *dockwellv1.GetAlertIncidentResponse, a store.Alert, now time.Time, check checkMatch) (string, error) {
	names := actors.New().In(ctx, tx)
	serverID := a.ServerID
	scope := store.IncidentChangeScope{ServerID: serverID}
	switch resourcev1.AlertRule_Condition(a.Condition) {
	case resourcev1.AlertRule_CONDITION_SERVICE_DOWN, resourcev1.AlertRule_CONDITION_UPDATE_AVAILABLE:
		if a.SubjectID != "" {
			scope.Apps = []string{a.SubjectID}
		}
	case resourcev1.AlertRule_CONDITION_CHANGE_FAILED:
		scope.ChangeID = a.SubjectID
		app, server, err := tx.IncidentChangeTarget(ctx, scope.ChangeID, string(service.Kind))
		if err != nil {
			return "", err
		}
		if app != "" {
			scope.Apps = []string{app}
		}
		serverID = cmp.Or(serverID, server)
		scope.ServerID = serverID
	case resourcev1.AlertRule_CONDITION_CHECK_DOWN:
		scope.Apps, serverID = check.apps, check.server
		res.CheckAppUnavailable = check.unread
		res.UnreadableRoute, res.UnreadableRouteEnvironmentId = check.route, check.env
	default:
		// Other conditions have the target recorded directly on the alert.
	}
	if len(scope.Apps) == 1 {
		res.ServiceId = scope.Apps[0]
		app, err := tx.GetResourceByID(ctx, res.ServiceId)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		res.ServiceEnvironmentId = app.Scope
	}
	var serverName string
	if serverID != "" {
		s, err := tx.GetServer(ctx, serverID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return "", err
		}
		if s.ID == a.ServerID {
			serverName = s.Name
		}
		if s.ID == "" || s.RevokedAt != nil {
			serverID = ""
		}
		if serverID != "" {
			res.ServerId, res.ServerName = s.ID, s.Name
		}
	}
	mutes, err := tx.AlertMutes(ctx)
	if err != nil {
		return "", err
	}
	res.Alert = alertOf(a, serverName, mutes, names, now)
	if err := markUndelivered(ctx, tx, []*dockwellv1.Alert{res.Alert}); err != nil {
		return "", err
	}
	from, to := a.OpenedAt.Add(-incidentBefore), a.OpenedAt.Add(incidentAfter)
	res.WindowStart, res.WindowEnd = timestamppb.New(from), timestamppb.New(to)
	res.ChangesApplicable = len(scope.Apps) > 0 || scope.ServerID != "" || scope.ChangeID != ""
	end := now
	if a.ResolvedAt != nil {
		end = *a.ResolvedAt
	}
	if res.ChangesApplicable {
		if err := incidentChanges(ctx, tx, res, names, scope, serverID, from, a.OpenedAt, end); err != nil {
			return "", err
		}
	}
	if err := h.incidentEvents(ctx, tx, res, names, a, cmp.Or(serverID, a.ServerID), minIncidentTime(to, end), end); err != nil {
		return "", err
	}
	return serverID, nil
}

func incidentChanges(ctx context.Context, tx *store.Tx, res *dockwellv1.GetAlertIncidentResponse, names actors.Lookup, scope store.IncidentChangeScope, serverID string, from, fired, end time.Time) error {
	// Before firing, the newest are nearest it; while open, the oldest are.
	list, more, err := tx.IncidentChanges(ctx, scope, from, fired, store.IncidentRows{Limit: incidentRows})
	if err != nil {
		return err
	}
	res.Changes, res.ChangesCut = incidentChangeProtos(list, names), more
	reason := dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_SERVER_CHANGE
	if scope.ChangeID != "" {
		reason = dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_FAILED_CHANGE
		scope.ChangeID = ""
	} else if len(scope.Apps) > 0 {
		reason = dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_APP_CHANGE
	}
	if end.After(fired) && (len(scope.Apps) > 0 || scope.ServerID != "") {
		during, more, err := tx.IncidentChanges(ctx, scope, fired, end.Add(time.Millisecond), store.IncidentRows{Limit: incidentRows, Earliest: true})
		if err != nil {
			return err
		}
		res.ChangesWhileOpen, res.ChangesWhileOpenCut = incidentChangeProtos(during, names), more
	}
	if len(list) == 0 {
		return nil
	}
	res.Suspect = &dockwellv1.IncidentSuspect{Change: res.Changes[0], Reason: reason}
	if res.Alert.GetState() != dockwellv1.AlertState_ALERT_STATE_FIRING || res.ServiceId == "" || list[0].Revision < 2 || serverID == "" {
		return nil
	}
	current, err := tx.GetResourceByID(ctx, res.ServiceId)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	// Offer a rollback while the candidate is still current. The existing plan
	// checks the app and placement again before a person can apply it.
	if current.Spec != nil && current.Revision == list[0].Revision {
		previous, err := tx.PreviousAppliedRevision(ctx, res.ServiceId, serverID, list[0].Revision)
		if err != nil {
			return err
		}
		res.Suspect.RollbackRevision = int64(previous)
	}
	return nil
}

func incidentChangeProtos(changes []store.IncidentChange, names actors.Lookup) []*dockwellv1.IncidentChange {
	var out []*dockwellv1.IncidentChange
	for _, c := range changes {
		var plan struct {
			SummaryMessage *dockwellv1.ChangeSummary
		}
		// Evidence still has the original summary if this plan predates message data.
		_ = json.Unmarshal(c.Plan, &plan)
		out = append(out, &dockwellv1.IncidentChange{
			ChangeId: c.ID, Time: timestamppb.New(c.At), Actor: names.Actor(c.Actor), Summary: c.Summary,
			SummaryMessage: plan.SummaryMessage, Revision: int64(c.Revision), ResourceName: c.ResourceName,
		})
	}
	return out
}

func minIncidentTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (h *Handler) incidentEvents(ctx context.Context, tx *store.Tx, res *dockwellv1.GetAlertIncidentResponse, names actors.Lookup, a store.Alert, serverID string, to, end time.Time) error {
	if h.incidentEvent == nil {
		return nil
	}
	if res.ServiceId != "" {
		// A crash loop changes health often: keep the transitions nearest firing.
		rows, more, err := tx.IncidentAudit(ctx, res.ServiceId, health.Action, serverID, a.OpenedAt, to, store.IncidentRows{Limit: incidentRows, Earliest: true})
		if err != nil {
			return err
		}
		res.EventsCut = more
		for i := range rows {
			res.Events = append(res.Events, h.incidentEvent(&rows[i], names))
		}
	}
	// The alert row has the current acknowledgement. Activity keeps the
	// earlier handoffs. Only read the open and resolved events at their times.
	subject := cmp.Or(a.SubjectID, a.ServerID)
	appendAlertEvent := func(action string, at time.Time) error {
		if at.Before(a.OpenedAt) || at.After(end) {
			return nil
		}
		rows, _, err := tx.IncidentAudit(ctx, subject, action, a.ServerID, at, at, store.IncidentRows{Limit: incidentRows})
		if err != nil {
			return err
		}
		for i := range rows {
			row := &rows[i]
			if told, ok := ReadTold(row.Detail); ok && told.ID == a.ID {
				res.Events = append(res.Events, h.incidentEvent(row, names))
			}
		}
		return nil
	}
	if err := appendAlertEvent(ActionFiring, a.OpenedAt); err != nil {
		return err
	}
	if a.ResolvedAt != nil {
		if err := appendAlertEvent(ActionResolved, *a.ResolvedAt); err != nil {
			return err
		}
	}
	slices.SortFunc(res.Events, func(a, b *dockwellv1.Event) int {
		return cmp.Or(b.GetTime().AsTime().Compare(a.GetTime().AsTime()), cmp.Compare(b.GetId(), a.GetId()))
	})
	return nil
}

func (h *Handler) incidentLogPage(ctx context.Context, res *dockwellv1.GetAlertIncidentResponse, serverID string, allowed bool) *dockwellv1.ReadLogsResponse {
	res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_APPLICABLE
	if res.ServiceId == "" {
		return nil
	}
	if !allowed {
		res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_PERMISSION_REQUIRED
		return nil
	}
	res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_UNAVAILABLE
	if serverID == "" && res.Alert.GetServerId() != "" {
		res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_SERVER_AWAY
	}
	if h.incidentLogs == nil || serverID == "" {
		return nil
	}
	fired := res.Alert.GetOpenTime().AsTime()
	from, to := fired.Add(-incidentLogWindow), fired.Add(incidentLogWindow)
	page, older, err := h.incidentLogs.ReadIncident(ctx, res.ServiceId, serverID, from, fired, to)
	res.LogsAfterNeedAgentUpdate = older
	sources := map[string]string{}
	for _, source := range page.GetSources() {
		if source.GetServerId() == serverID {
			sources[source.GetId()] = cmp.Or(source.GetContainerName(), source.GetId())
		}
	}
	for _, chunk := range page.GetChunks() {
		container, ok := sources[chunk.GetSourceId()]
		if !ok {
			continue
		}
		for _, line := range chunk.GetLines() {
			at := line.GetTime().AsTime()
			if !at.Before(from) && !at.After(to) {
				res.Logs = append(res.Logs, &dockwellv1.IncidentLog{Container: container, Line: line})
			}
		}
	}
	slices.SortStableFunc(res.Logs, func(a, b *dockwellv1.IncidentLog) int {
		return a.GetLine().GetTime().AsTime().Compare(b.GetLine().GetTime().AsTime())
	})
	switch {
	case errors.Is(err, context.DeadlineExceeded) || page.GetSearchTimedOut():
		res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_TIMED_OUT
	case slices.ContainsFunc(page.GetServers(), func(s *dockwellv1.ServerLogStatus) bool {
		return s.GetState() == dockwellv1.ServerLogState_SERVER_LOG_STATE_OFFLINE
	}):
		res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_SERVER_AWAY
	case len(res.Logs) > 0:
		res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_AVAILABLE
	case err == nil && len(page.GetServers()) == 0:
		res.LogState = dockwellv1.IncidentLogState_INCIDENT_LOG_STATE_NOT_KEPT
	}
	return page
}
