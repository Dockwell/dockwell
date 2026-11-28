// SPDX-License-Identifier: AGPL-3.0-only

package alerts

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/control/actors"
	"github.com/dockwell/dockwell/internal/control/authapi"
	"github.com/dockwell/dockwell/internal/control/health"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource/route"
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

type incidentLogReader interface {
	ReadIncident(context.Context, string, string, time.Time, time.Time, time.Time) (*dockwellv1.ReadLogsResponse, error)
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
	var serverID string
	err := h.db.View(ctx, func(tx *store.Tx) error {
		a, err := tx.GetAlert(ctx, alertID)
		if err != nil {
			return err
		}
		serverID, err = h.incidentAt(ctx, tx, res, a, now)
		return err
	})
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

func (h *Handler) incidentAt(ctx context.Context, tx *store.Tx, res *dockwellv1.GetAlertIncidentResponse, a store.Alert, now time.Time) (string, error) {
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
		apps, server, err := incidentCheckTargets(ctx, tx, ReadFacts(a.Facts).Where)
		if err != nil {
			return "", err
		}
		scope.Apps, serverID = apps, server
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
	list, err := tx.IncidentChanges(ctx, scope, from, fired, incidentRows)
	if err != nil {
		return err
	}
	res.Changes = incidentChangeProtos(list, names)
	reason := dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_SERVER_CHANGE
	if scope.ChangeID != "" {
		reason = dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_FAILED_CHANGE
		scope.ChangeID = ""
	} else if len(scope.Apps) > 0 {
		reason = dockwellv1.IncidentSuspectReason_INCIDENT_SUSPECT_REASON_LATEST_APP_CHANGE
	}
	if end.After(fired) && (len(scope.Apps) > 0 || scope.ServerID != "") {
		during, err := tx.IncidentChanges(ctx, scope, fired, end.Add(time.Millisecond), incidentRows)
		if err != nil {
			return err
		}
		res.ChangesWhileOpen = incidentChangeProtos(during, names)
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
		out = append(out, &dockwellv1.IncidentChange{
			ChangeId: c.ID, Time: timestamppb.New(c.At), Actor: names.Actor(c.Actor), Summary: c.Summary, Revision: int64(c.Revision), ResourceName: c.ResourceName,
		})
	}
	return out
}

// An uptime rule remembers the checked host. Match its managed root routes
// the same way the alert page resolves an address to its app.
func incidentCheckTargets(ctx context.Context, tx *store.Tx, address string) ([]string, string, error) {
	u, _ := url.Parse("//" + address)
	if u == nil || u.Host == "" {
		return nil, "", nil
	}
	routes, err := tx.ListKind(ctx, string(route.Kind))
	if err != nil {
		return nil, "", err
	}
	var apps, servers []string
	for i := range routes {
		r := &routes[i]
		plain, err := tx.Open(ctx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return nil, "", err
		}
		spec := &resourcev1.Route{}
		if err := proto.Unmarshal(plain, spec); err != nil {
			return nil, "", err
		}
		if !strings.EqualFold(spec.GetDomain(), u.Host) || (spec.GetPath() != "" && spec.GetPath() != "/") || spec.GetService() == "" {
			continue
		}
		app, err := tx.GetResource(ctx, string(service.Kind), r.Scope, spec.GetService())
		if errors.Is(err, store.ErrNotFound) || err == nil && app.Spec == nil {
			continue
		}
		if err != nil {
			return nil, "", err
		}
		if !slices.Contains(apps, app.ID) {
			apps = append(apps, app.ID)
		}
		placed, err := tx.Placement(ctx, app.ID, app.Revision)
		if err != nil {
			return nil, "", err
		}
		for _, server := range placed {
			if !slices.Contains(servers, server) {
				servers = append(servers, server)
			}
		}
	}
	if len(apps) == 1 && len(servers) == 1 {
		return apps, servers[0], nil
	}
	return apps, "", nil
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
		rows, err := tx.IncidentAudit(ctx, res.ServiceId, health.Action, serverID, a.OpenedAt, to, incidentRows)
		if err != nil {
			return err
		}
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
		rows, err := tx.IncidentAudit(ctx, subject, action, a.ServerID, at, at, incidentRows)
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
	page, err := h.incidentLogs.ReadIncident(ctx, res.ServiceId, serverID, from, fired, to)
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
