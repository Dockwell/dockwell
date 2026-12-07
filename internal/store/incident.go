// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"
)

// IncidentChange is the part of a timeline change about the affected resource.
// SummaryJSON is the optional summary message extracted from the plan.
type IncidentChange struct {
	ID, Summary, Actor, ResourceName string
	At                               time.Time
	Revision                         int
	SummaryJSON                      []byte
}

// summaryJSON reads only the optional message. Older plans can be empty.
// The Postgres column is BYTEA, so use the JSON type after decoding its bytes.
func (t *Tx) summaryJSON() string {
	if t.dialect.backend == Postgres {
		return `CASE WHEN position(convert_to('"SummaryMessage"', 'UTF8') IN c.plan) > 0
			THEN convert_from(c.plan, 'UTF8')::json -> 'SummaryMessage' END`
	}
	return `CASE WHEN json_valid(CAST(c.plan AS TEXT))
		THEN json_extract(CAST(c.plan AS TEXT), '$.SummaryMessage') END`
}

// ChangeSummaryJSON reads a change's display message without reading its plan.
func (t *Tx) ChangeSummaryJSON(ctx context.Context, changeID string) ([]byte, error) {
	var raw []byte
	err := t.queryRow(ctx, "SELECT "+t.summaryJSON()+" FROM changes c WHERE c.id = ?", changeID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return raw, err
}

// IncidentChangeScope identifies whose changes the incident should include.
type IncidentChangeScope struct {
	Apps               []string
	ServerID, ChangeID string
}

// IncidentRows says how many rows an incident read keeps, and from which end
// of its window.
type IncidentRows struct {
	Limit int
	// Earliest keeps the oldest rows, those nearest a firing at the start of the
	// window, rather than the newest.
	Earliest bool
}

// cutRows trims rows, newest first, to the limit from the end it keeps, and says
// whether there were more.
func cutRows[T any](rows []T, keep IncidentRows) ([]T, bool) {
	if len(rows) <= keep.Limit {
		return rows, false
	}
	if keep.Earliest {
		return rows[len(rows)-keep.Limit:], true
	}
	return rows[:keep.Limit], true
}

// IncidentChanges reads changes that started applying in the given window, or
// the named change independently of when it started, newest first. It keeps
// keep.Limit of them, and says whether there were more.
func (t *Tx) IncidentChanges(ctx context.Context, scope IncidentChangeScope, since, before time.Time, keep IncidentRows) ([]IncidentChange, bool, error) {
	filter := TimelineFilter{Changes: true, ResourceIDs: scope.Apps}
	if len(scope.Apps) == 0 {
		filter.ServerID = scope.ServerID
	}
	condition := "FALSE"
	var revisionArgs []any
	switch {
	case len(scope.Apps) > 0:
		condition = "r.id IN (" + marks(len(scope.Apps)) + ")"
		for _, id := range scope.Apps {
			revisionArgs = append(revisionArgs, id)
		}
	case scope.ServerID != "":
		condition = `(r.id = ? OR r.scope = ? OR EXISTS (
			SELECT 1 FROM deployments d WHERE d.resource_id = x.resource_id AND d.revision = x.number AND d.server_id = ?))`
		revisionArgs = []any{scope.ServerID, scope.ServerID, scope.ServerID}
	}
	var union string
	var args []any
	if scope.ChangeID != "" {
		union = "SELECT " + changeTime + " AS at, c.id FROM changes c WHERE c.id = ?"
		args = []any{scope.ChangeID}
	} else {
		union, args = timelineUnion(TimelineQuery{
			Filter: filter, Since: since, Before: &TimelineCursor{At: before}, Started: true,
		})
	}
	order := "DESC"
	if keep.Earliest {
		order = "ASC"
	}
	// One more than kept says whether the list is cut.
	args = append(append(args, keep.Limit+1), revisionArgs...)
	rows, err := t.query(ctx, `WITH recent AS (`+union+` ORDER BY at `+order+`, id `+order+` LIMIT ?)
		SELECT c.id, c.summary, COALESCE(NULLIF(c.applied_by, ''), c.actor), recent.at,
			COALESCE(v.number, 0), COALESCE(resource.name, ''), `+t.summaryJSON()+`
		FROM recent JOIN changes c ON c.id = recent.id
		LEFT JOIN revisions v ON v.change_id = c.id AND (v.resource_id, v.number) = (
			SELECT x.resource_id, x.number FROM revisions x JOIN resources r ON r.id = x.resource_id
			WHERE x.change_id = c.id AND `+condition+` ORDER BY x.position, x.resource_id LIMIT 1)
		LEFT JOIN resources resource ON resource.id = v.resource_id
		ORDER BY recent.at DESC, recent.id DESC`, args...)
	if err != nil {
		return nil, false, fmt.Errorf("can't read incident changes: %w", err)
	}
	defer rows.Close()
	var out []IncidentChange
	for rows.Next() {
		var c IncidentChange
		var at int64
		if err := rows.Scan(&c.ID, &c.Summary, &c.Actor, &at, &c.Revision, &c.ResourceName, &c.SummaryJSON); err != nil {
			return nil, false, fmt.Errorf("can't read an incident change: %w", err)
		}
		c.At = fromMillis(at)
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("can't read incident changes: %w", err)
	}
	out, more := cutRows(out, keep)
	return out, more, nil
}

// IncidentChangeTarget names the app and server of a change when each is
// unambiguous. A fleet-wide change never picks one of its servers at random.
func (t *Tx) IncidentChangeTarget(ctx context.Context, changeID, serviceKind string) (app, server string, err error) {
	var firstApp, lastApp, firstServer, lastServer sql.NullString
	err = t.queryRow(ctx, `SELECT MIN(resource_id), MAX(resource_id),
		(SELECT MIN(server_id) FROM change_servers WHERE change_id = ?),
		(SELECT MAX(server_id) FROM change_servers WHERE change_id = ?)
		FROM change_items WHERE change_id = ? AND kind = ?`, changeID, changeID, changeID, serviceKind).
		Scan(&firstApp, &lastApp, &firstServer, &lastServer)
	if err != nil {
		return "", "", err
	}
	if firstApp.String == lastApp.String {
		app = firstApp.String
	}
	if firstServer.String == lastServer.String {
		server = firstServer.String
	}
	return app, server, nil
}

// PreviousAppliedRevision returns the newest earlier revision the named server
// actually ran. A superseded deployment ran earlier; a failed or pending one
// is not a rollback candidate.
func (t *Tx) PreviousAppliedRevision(ctx context.Context, resource, server string, revision int) (int, error) {
	var number int
	err := t.queryRow(ctx, `SELECT v.number FROM revisions v JOIN changes c ON c.id = v.change_id
		WHERE v.resource_id = ? AND v.number < ? AND v.spec IS NOT NULL AND c.state = ?
		AND EXISTS (SELECT 1 FROM deployments d WHERE d.resource_id = v.resource_id AND d.revision = v.number
			AND d.server_id = ? AND d.state IN (?, ?))
		ORDER BY v.number DESC LIMIT 1`, resource, revision, ChangeApplied, server, DeploymentLive, DeploymentSuperseded).Scan(&number)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return number, err
}

// HasDeploymentOn reports whether a service was ever placed on a server.
func (t *Tx) HasDeploymentOn(ctx context.Context, resource, server string) (bool, error) {
	var found bool
	err := t.queryRow(ctx, `SELECT EXISTS (SELECT 1 FROM deployments WHERE resource_id = ? AND server_id = ?)`, resource, server).Scan(&found)
	return found, err
}

// ContainerHistoryID resolves a trusted log source's short container ID to a
// retained metrics series on the same server. An ambiguous prefix names none.
func (t *Tx) ContainerHistoryID(ctx context.Context, server, prefix string) (string, error) {
	if len(prefix) != 12 {
		return "", nil
	}
	for _, c := range prefix {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return "", nil
		}
	}
	var first, last sql.NullString
	err := t.queryRow(ctx, `SELECT MIN(name), MAX(name) FROM history_series
		WHERE server_id = ? AND kind = ? AND name >= ? AND name < ?`, server, seriesKindContainer, prefix, prefix+"g").Scan(&first, &last)
	if err != nil || first.String != last.String {
		return "", err
	}
	return first.String, nil
}

// IncidentAudit reads one action for a subject in a closed interval, newest
// first. It keeps keep.Limit of them, and says whether there were more. The
// incident index serves the filter and time ordering together, either way.
func (t *Tx) IncidentAudit(ctx context.Context, subject, action, server string, from, to time.Time, keep IncidentRows) ([]Event, bool, error) {
	where := "subject = ? AND action = ? AND at >= ? AND at <= ?"
	args := []any{subject, action, millis(from), millis(to)}
	if server != "" {
		where += " AND target = ?"
		args = append(args, server)
	}
	order := "DESC"
	if keep.Earliest {
		order = "ASC"
	}
	rows, err := t.query(ctx, "SELECT "+eventColumns+" FROM audit_events WHERE "+where+" ORDER BY at "+order+", id "+order+" LIMIT ?", append(args, keep.Limit+1)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		e, err := scanEvent(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if keep.Earliest {
		slices.Reverse(out)
	}
	out, more := cutRows(out, keep)
	return out, more, nil
}
