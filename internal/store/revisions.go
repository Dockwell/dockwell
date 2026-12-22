// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// The revision store: the organization, every change, the resources it
// touched, each immutable revision of their specs, and where each revision
// is deployed. Anyone can read it; only a RevisionTx writes it, and only
// internal/revision opens one. See docs/adr/0009-resources-revisions-and-plans.md
// and docs/adr/0014-object-model-and-store.md.

// Organization is the identity, billing and policy boundary. An install
// has one, made on its first start.
type Organization struct {
	ID        string
	Name      string
	CreatedAt time.Time
}

// Organization returns the install's organization, or ErrNotFound before
// its first start has made it.
func (t *Tx) Organization(ctx context.Context) (Organization, error) {
	var o Organization
	var created int64
	err := t.queryRow(ctx, `SELECT id, name, created_at FROM organizations ORDER BY created_at, id LIMIT 1`).
		Scan(&o.ID, &o.Name, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Organization{}, fmt.Errorf("organization: %w", ErrNotFound)
	}
	if err != nil {
		return Organization{}, fmt.Errorf("can't read the organization: %w", err)
	}
	o.CreatedAt = fromMillis(created)
	return o, nil
}

// CreateOrganization records the install's organization.
func (t *RevisionTx) CreateOrganization(ctx context.Context, o Organization) error {
	if _, err := t.exec(ctx, `INSERT INTO organizations (id, name, created_at) VALUES (?, ?, ?)`,
		o.ID, o.Name, millis(o.CreatedAt)); err != nil {
		return fmt.Errorf("can't record the organization: %w", err)
	}
	return nil
}

// Change states.
const (
	ChangePlanned   = "planned"
	ChangeApplying  = "applying"
	ChangeApplied   = "applied"
	ChangeFailed    = "failed"
	ChangeDiscarded = "discarded"
)

// Change is one action's worth of edits to managed resources.
type Change struct {
	ID          string
	Summary     string
	Actor       string
	State       string
	Reverts     string // the change this undoes or rolls back, if any
	Fingerprint string
	// FingerprintScheme says how Fingerprint was made, as the revision
	// store numbers its schemes. A change recorded before schemes were
	// recorded has 1.
	FingerprintScheme int
	Plan              []byte
	Error             string
	CreatedAt         time.Time
	AppliedAt         time.Time // zero until applied
	// ProposedVia is the surface it was proposed from, such as "panel".
	ProposedVia string
	// AppliedBy and AppliedVia are who applied it and from where; empty
	// until it is applied.
	AppliedBy, AppliedVia string
	// Progress is each step of an applying change and how it went, as the
	// revision store writes it; nil until it applies.
	Progress []byte
	// ActsFor is who a change a deploy-on-push hook planned acts for: its maker
	// when it planned, so the change stays theirs once the hook is gone. Empty
	// for every other change.
	ActsFor string
	// Fleet is what it does to the fleet, one of the Fleet values, or empty for a
	// change that does nothing to the fleet as a whole.
	Fleet string
	Items []ChangeItem
	// Servers are the servers its plan touches, removed ones included, by
	// ID. CreateChange records them; reads leave them out, and
	// ChangeServers has them.
	Servers []string
}

// ChangeItem is what a change asks of one resource.
type ChangeItem struct {
	// ResourceID names the resource, and is given to a new one when the
	// change is planned, so another item can live in it.
	ResourceID   string
	Kind         string
	Scope        string // the ID of what it lives in
	Name         string
	BaseRevision int    // 0 when the resource didn't exist
	Spec         []byte // nil deletes
	// Servers is where the new revision is placed, by ID: its server for a
	// host-level kind, and none for a deletion or a kind that runs on no
	// server.
	Servers []string
	// Rotates is true when the edit sets a secret's value, which plans as
	// changed whatever it holds (ADR 0022).
	Rotates bool
	// Pull is true when applying it asks the server for its image again first.
	Pull bool
	// Run is true when the change asks it to run, so one that's there and isn't
	// running is started.
	Run bool
	// Adopts is the full ID of a container the change takes on as this resource,
	// and AdoptsName what it is called.
	Adopts, AdoptsName string
	// Follows is true when the change took it in because it uses a value the change
	// changes: Dockwell's own item, not the person's edit (ADR 0084).
	Follows bool
	// Public are the ports the item makes public on purpose, as its catalog entry
	// declares, such as "80" or "443/udp" (ADR 0101).
	Public []string
}

// Resource is a managed resource with its latest revision.
type Resource struct {
	ID       string
	Kind     string
	Scope    string // the ID of the organization, project, environment or server it lives in
	Name     string
	Revision int    // the latest revision's number
	Spec     []byte // the latest spec; nil once deleted
	ChangeID string // the change that made the latest revision
}

// Revision is one immutable revision of a resource.
type Revision struct {
	Resource
	CreatedAt time.Time
}

// Deployment states. A deployment is pending until its server has it, then
// live or failed. A live or pending one is superseded once a later revision
// of its resource, or a deletion, takes its place on the server.
const (
	DeploymentPending    = "pending"
	DeploymentLive       = "live"
	DeploymentFailed     = "failed"
	DeploymentSuperseded = "superseded"
)

// Deployment is a revision placed on a server, with its rollout state.
type Deployment struct {
	ResourceID string
	Revision   int
	Server     string
	State      string
	Error      string
	// Digest is the image it ran there, as its registry knows it, where it runs
	// one and that's known. Setting a state leaves it as it was if this is empty.
	Digest       string
	LocalImageID string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// CreateChange records a planned change and its items.
func (t *RevisionTx) CreateChange(ctx context.Context, c Change) error {
	scheme := c.FingerprintScheme
	if scheme == 0 {
		scheme = 1
	}
	_, err := t.exec(ctx, `INSERT INTO changes (id, summary, actor, state, reverts, fingerprint, fingerprint_scheme, plan, created_at, proposed_via, acts_for, fleet)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.ID, c.Summary, c.Actor, c.State, nullString(c.Reverts), c.Fingerprint, scheme, c.Plan, millis(c.CreatedAt), c.ProposedVia, c.ActsFor, c.Fleet)
	if err != nil {
		return fmt.Errorf("can't record change %s: %w", c.ID, err)
	}
	for i := range c.Items {
		it := &c.Items[i]
		if _, err := t.exec(ctx, `INSERT INTO change_items (change_id, position, resource_id, kind, scope, name, base_revision, spec, servers, rotates, pull, run, adopts, adopts_name, follows, public_ports)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, c.ID, i, it.ResourceID, it.Kind, it.Scope, it.Name, it.BaseRevision, it.Spec,
			strings.Join(it.Servers, " "), boolInt(it.Rotates), boolInt(it.Pull), boolInt(it.Run), it.Adopts, it.AdoptsName, boolInt(it.Follows), strings.Join(it.Public, " ")); err != nil {
			return fmt.Errorf("can't record change %s: %w", c.ID, err)
		}
	}
	for _, server := range c.Servers {
		if _, err := t.exec(ctx, `INSERT INTO change_servers (change_id, server_id) VALUES (?, ?)`, c.ID, server); err != nil {
			return fmt.Errorf("can't record change %s: %w", c.ID, err)
		}
	}
	return t.exportMutation(ctx, c.ID, true, false)
}

func (t *Tx) changeColumns() string {
	return `id, summary, actor, state, reverts, fingerprint, fingerprint_scheme, plan, error, created_at, applied_at,
	proposed_via, applied_by, applied_via, acts_for, fleet, ` + t.progressColumns()
}

func (t *Tx) scanChange(row interface{ Scan(...any) error }) (Change, error) {
	var c Change
	var reverts, errText, appliedBy, appliedVia sql.NullString
	var created int64
	var applied sql.NullInt64
	err := t.scanProgress(row, &c.Progress, &c.ID, &c.Summary, &c.Actor, &c.State, &reverts, &c.Fingerprint, &c.FingerprintScheme, &c.Plan, &errText, &created, &applied,
		&c.ProposedVia, &appliedBy, &appliedVia, &c.ActsFor, &c.Fleet)
	c.Reverts, c.Error, c.CreatedAt = reverts.String, errText.String, fromMillis(created)
	c.AppliedBy, c.AppliedVia = appliedBy.String, appliedVia.String
	if applied.Valid {
		c.AppliedAt = fromMillis(applied.Int64)
	}
	return c, err
}

// GetChange returns a change with its items, or ErrNotFound.
func (t *Tx) GetChange(ctx context.Context, changeID string) (Change, error) {
	c, err := t.scanChange(t.queryRow(ctx, `SELECT `+t.changeColumns()+` FROM changes WHERE id = ?`, changeID))
	if errors.Is(err, sql.ErrNoRows) {
		return Change{}, ErrNotFound
	}
	if err != nil {
		return Change{}, fmt.Errorf("can't read change %s: %w", changeID, err)
	}
	rows, err := t.query(ctx, `SELECT resource_id, kind, scope, name, base_revision, spec, spec IS NULL, servers, rotates, pull, run, adopts, adopts_name, follows, public_ports
		FROM change_items WHERE change_id = ? ORDER BY position`, changeID)
	if err != nil {
		return Change{}, fmt.Errorf("can't read change %s: %w", changeID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var it ChangeItem
		var servers, public string
		var deleted bool
		var rotates, pull, run, follows int64
		if err := rows.Scan(&it.ResourceID, &it.Kind, &it.Scope, &it.Name, &it.BaseRevision, &it.Spec, &deleted, &servers, &rotates, &pull, &run, &it.Adopts, &it.AdoptsName, &follows, &public); err != nil {
			return Change{}, fmt.Errorf("can't read change %s: %w", changeID, err)
		}
		it.Rotates, it.Pull, it.Run, it.Follows = rotates != 0, pull != 0, run != 0, follows != 0
		it.Public = strings.Fields(public)
		it.Spec = spec(it.Spec, deleted)
		if servers != "" {
			it.Servers = strings.Fields(servers)
		}
		c.Items = append(c.Items, it)
	}
	return c, rows.Err()
}

// GetChanges reads the changes named, by ID, in one query, without their
// items. A change that isn't there isn't in the map.
func (t *Tx) GetChanges(ctx context.Context, changeIDs []string) (map[string]Change, error) {
	out := make(map[string]Change, len(changeIDs))
	if len(changeIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(changeIDs))
	for i, id := range changeIDs {
		args[i] = id
	}
	rows, err := t.query(ctx, `SELECT `+t.changeColumns()+` FROM changes WHERE id IN (`+marks(len(args))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read changes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		c, err := t.scanChange(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read changes: %w", err)
		}
		out[c.ID] = c
	}
	return out, rows.Err()
}

// ChangeProgress is the part of a change needed to show a build's status.
type ChangeProgress struct {
	State    string
	Progress []byte
}

// GetChangeProgress reads only the state and progress of the named changes.
func (t *Tx) GetChangeProgress(ctx context.Context, changeIDs []string) (map[string]ChangeProgress, error) {
	out := make(map[string]ChangeProgress, len(changeIDs))
	if len(changeIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(changeIDs))
	for i, id := range changeIDs {
		args[i] = id
	}
	rows, err := t.query(ctx, `SELECT id, state, `+t.progressColumns()+` FROM changes WHERE id IN (`+marks(len(args))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read change progress: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var c ChangeProgress
		if err := t.scanProgress(rows, &c.Progress, &id, &c.State); err != nil {
			return nil, fmt.Errorf("can't read change progress: %w", err)
		}
		out[id] = c
	}
	return out, rows.Err()
}

// ChangePage names where a page of changes starts: after the change with
// this creation time and ID, going back in time. The zero value starts with
// the newest.
type ChangePage struct {
	CreatedAt time.Time
	ID        string
	// Fleet keeps only the changes whose Fleet is one of these, when set, and
	// leaves out plans discarded unapplied, which never ran.
	Fleet []string
	// Started keeps only the changes that started applying.
	Started bool
}

// What a change does to the fleet, as Change.Fleet says it.
const (
	FleetInstallUpdates = "install_updates"
	FleetReboot         = "reboot"
	FleetSystemService  = "system_service"
	FleetSSHKeys        = "ssh_keys"
	FleetDockerUpgrade  = "docker_upgrade"
	FleetAgentUpgrade   = "agent_upgrade"
	FleetRemoveServer   = "remove_server"
	FleetMove           = "move"
	FleetDomain         = "fleet_domain"
	FleetPrivateNetwork = "private_network"
)

// FleetActions are the fleet actions, of what a change does to the fleet (ADR 0094).
var FleetActions = []string{FleetInstallUpdates, FleetReboot, FleetSystemService, FleetAgentUpgrade, FleetDockerUpgrade, FleetSSHKeys}

// AnyApplying reports whether a change is applying, as one a restart would stop
// partway.
func (t *Tx) AnyApplying(ctx context.Context) (bool, error) {
	rows, err := t.query(ctx, `SELECT id FROM changes WHERE state = ? LIMIT 1`, ChangeApplying)
	if err != nil {
		return false, fmt.Errorf("can't read whether a change is applying: %w", err)
	}
	defer rows.Close()
	return rows.Next(), rows.Err()
}

// ListChanges returns at most limit changes, newest first, without their
// items, from where page says.
func (t *Tx) ListChanges(ctx context.Context, page ChangePage, limit int) ([]Change, error) {
	query := `SELECT ` + t.changeColumns() + ` FROM changes`
	var where []string
	args := []any{}
	if page.ID != "" {
		where = append(where, `(created_at < ? OR created_at = ? AND id < ?)`)
		at := millis(page.CreatedAt)
		args = append(args, at, at, page.ID)
	}
	if len(page.Fleet) > 0 {
		where = append(where, `fleet IN (`+marks(len(page.Fleet))+`)`)
		for _, f := range page.Fleet {
			args = append(args, f)
		}
		where = append(where, `state <> ?`)
		args = append(args, ChangeDiscarded)
	}
	if page.Started {
		where = append(where, `applied_at IS NOT NULL`)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	rows, err := t.query(ctx, query+` ORDER BY created_at DESC, id DESC LIMIT ?`, append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("can't list changes: %w", err)
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		c, err := t.scanChange(rows)
		if err != nil {
			return nil, fmt.Errorf("can't list changes: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ListApplyingAndRecentFleetChanges returns every currently applying change
// (with no cap) plus every applied or failed change whose Fleet is in
// fleetKinds, whose applied/created time is at or after since, and that touches
// one of serverIDs. Used by automatic failover maintenance suppression so busy
// fleets never push an applying reboot past a fixed page limit (ADR 0137).
func (t *Tx) ListApplyingAndRecentFleetChanges(ctx context.Context, serverIDs, fleetKinds []string, since time.Time) ([]Change, error) {
	query := `SELECT ` + t.changeColumns() + ` FROM changes WHERE state = ?`
	args := []any{ChangeApplying}
	if len(serverIDs) > 0 && len(fleetKinds) > 0 {
		query += ` OR (fleet IN (` + marks(len(fleetKinds)) + `) AND state IN (?, ?) AND COALESCE(applied_at, created_at) >= ? AND id IN (SELECT change_id FROM change_servers WHERE server_id IN (` + marks(len(serverIDs)) + `)))`
		for _, f := range fleetKinds {
			args = append(args, f)
		}
		args = append(args, ChangeApplied, ChangeFailed, millis(since))
		for _, s := range serverIDs {
			args = append(args, s)
		}
	}
	rows, err := t.query(ctx, query+` ORDER BY created_at DESC, id DESC`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't list applying and recent fleet changes: %w", err)
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		c, err := t.scanChange(rows)
		if err != nil {
			return nil, fmt.Errorf("can't list applying and recent fleet changes: %w", err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// Reverting returns the changes that undo or roll back any of changeIDs,
// oldest first, in one query. Each has only its ID, actor, state and what
// it reverts, and its error, plan and progress, which say how a rollback is
// going.
func (t *Tx) Reverting(ctx context.Context, changeIDs []string) ([]Change, error) {
	if len(changeIDs) == 0 {
		return nil, nil
	}
	args := make([]any, len(changeIDs))
	for i, id := range changeIDs {
		args[i] = id
	}
	marks := strings.Repeat("?, ", len(changeIDs)-1) + "?"
	rows, err := t.query(ctx, `SELECT id, actor, state, reverts, error, plan, `+t.progressColumns()+` FROM changes WHERE reverts IN (`+marks+`) ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read the changes that revert others: %w", err)
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		var errText sql.NullString
		if err := t.scanProgress(rows, &c.Progress, &c.ID, &c.Actor, &c.State, &c.Reverts, &errText, &c.Plan); err != nil {
			return nil, fmt.Errorf("can't read the changes that revert others: %w", err)
		}
		c.Error = errText.String
		out = append(out, c)
	}
	return out, rows.Err()
}

// StartApplying moves a planned change to applying, recording who applied
// it, from where, and when, with its steps' progress. It fails with
// ErrNotFound unless the change is still planned.
func (t *RevisionTx) StartApplying(ctx context.Context, changeID, by, via string, progress []byte, at time.Time) error {
	res, err := t.exec(ctx, `UPDATE changes SET state = ?, applied_at = ?, applied_by = ?, applied_via = ?, progress = ?
		WHERE id = ? AND state = ?`, ChangeApplying, millis(at), by, via, progress, changeID, ChangePlanned)
	if err != nil {
		return fmt.Errorf("can't start applying change %s: %w", changeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("planned change %s: %w", changeID, ErrNotFound)
	}
	return t.exportMutation(ctx, changeID, true, true)
}

// SetChangeProgress replaces the entire checkpoint. Readers see the old
// checkpoint with its step rows or the new checkpoint without them.
func (t *RevisionTx) SetChangeProgress(ctx context.Context, changeID string, progress []byte) error {
	if _, err := t.exec(ctx, `UPDATE changes SET progress = ? WHERE id = ?`, progress, changeID); err != nil {
		return fmt.Errorf("can't record the progress of change %s: %w", changeID, err)
	}
	if _, err := t.exec(ctx, `DELETE FROM change_step_progress WHERE change_id = ?`, changeID); err != nil {
		return fmt.Errorf("can't clear the checkpointed steps of change %s: %w", changeID, err)
	}
	return t.markDrainProgress(ctx, changeID)
}

// SetChangeState moves a change on. appliedAt is recorded when set.
func (t *RevisionTx) SetChangeState(ctx context.Context, changeID, state, errText string, appliedAt time.Time) error {
	var applied sql.NullInt64
	if !appliedAt.IsZero() {
		applied = sql.NullInt64{Int64: millis(appliedAt), Valid: true}
	}
	res, err := t.exec(ctx, `UPDATE changes SET state = ?, error = ?, applied_at = COALESCE(?, applied_at) WHERE id = ?`,
		state, nullString(errText), applied, changeID)
	if err != nil {
		return fmt.Errorf("can't update change %s: %w", changeID, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	if err := t.exportMutation(ctx, changeID, true, true); err != nil {
		return err
	}
	if state != ChangeApplying {
		if _, err := t.exec(ctx, "DELETE FROM dns_write_intents WHERE change_id = ?", changeID); err != nil {
			return err
		}
		reason := "change_failed"
		if state == ChangeDiscarded {
			reason = "change_discarded"
		}
		return t.ReleasePreviewSeeds(ctx, changeID, reason)
	}
	return nil
}

// changesIn lists the changes in a state, oldest first. The index
// changes_by_state answers it, as Resume runs it on every start, every
// connect and every wakeup.
const changesIn = `SELECT id FROM changes WHERE state = ? ORDER BY created_at, id`

// ChangesIn returns the IDs of changes in a state, oldest first.
func (t *Tx) ChangesIn(ctx context.Context, state string) ([]string, error) {
	rows, err := t.query(ctx, changesIn, state)
	if err != nil {
		return nil, fmt.Errorf("can't list changes: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var changeID string
		if err := rows.Scan(&changeID); err != nil {
			return nil, fmt.Errorf("can't list changes: %w", err)
		}
		out = append(out, changeID)
	}
	return out, rows.Err()
}

const resourceColumns = `r.id, r.kind, r.scope, r.name, r.revision, v.spec, v.spec IS NULL, v.change_id`

const latest = ` FROM resources r JOIN revisions v ON v.resource_id = r.id AND v.number = r.revision`

func scanResource(row interface{ Scan(...any) error }) (Resource, error) {
	var r Resource
	var deleted bool
	err := row.Scan(&r.ID, &r.Kind, &r.Scope, &r.Name, &r.Revision, &r.Spec, &deleted, &r.ChangeID)
	r.Spec = spec(r.Spec, deleted)
	return r, err
}

// spec returns a stored spec: nil only for a deletion. An empty message
// encodes to no bytes, which a driver may read back as nil.
func spec(b []byte, deleted bool) []byte {
	switch {
	case deleted:
		return nil
	case b == nil:
		return []byte{}
	}
	return b
}

func (t *Tx) getResource(ctx context.Context, what, where string, args ...any) (Resource, error) {
	r, err := scanResource(t.queryRow(ctx, `SELECT `+resourceColumns+latest+` WHERE `+where, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Resource{}, ErrNotFound
	}
	if err != nil {
		return Resource{}, fmt.Errorf("can't read %s: %w", what, err)
	}
	return r, nil
}

// GetResource returns a resource with its latest revision, or ErrNotFound
// if it was never managed.
func (t *Tx) GetResource(ctx context.Context, kind, scope, name string) (Resource, error) {
	return t.getResource(ctx, kind+" "+name, `r.kind = ? AND r.scope = ? AND r.name = ?`, kind, scope, name)
}

// GetResourceByID returns a resource with its latest revision, or
// ErrNotFound.
func (t *Tx) GetResourceByID(ctx context.Context, id string) (Resource, error) {
	return t.getResource(ctx, id, `r.id = ?`, id)
}

// Deletion is a revision that deleted a resource.
type Deletion struct {
	Number    int
	ChangeID  string
	CreatedAt time.Time
}

// DeletionsOf returns the revisions that deleted a resource, oldest first.
func (t *Tx) DeletionsOf(ctx context.Context, resourceID string) ([]Deletion, error) {
	rows, err := t.query(ctx, `SELECT number, change_id, created_at FROM revisions WHERE resource_id = ? AND spec IS NULL ORDER BY number`, resourceID)
	if err != nil {
		return nil, fmt.Errorf("can't read the deletions of %s: %w", resourceID, err)
	}
	defer rows.Close()
	var out []Deletion
	for rows.Next() {
		var d Deletion
		var at int64
		if err := rows.Scan(&d.Number, &d.ChangeID, &at); err != nil {
			return nil, fmt.Errorf("can't read the deletions of %s: %w", resourceID, err)
		}
		d.CreatedAt = fromMillis(at)
		out = append(out, d)
	}
	return out, rows.Err()
}

// RevisionChange returns the change that made a revision of a resource, or
// ErrNotFound.
func (t *Tx) RevisionChange(ctx context.Context, resourceID string, number int) (string, error) {
	var change string
	err := t.queryRow(ctx, `SELECT change_id FROM revisions WHERE resource_id = ? AND number = ?`, resourceID, number).Scan(&change)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("can't read revision %d of %s: %w", number, resourceID, err)
	}
	return change, nil
}

// ResourceCreatedBy reports whether the resource's current lifetime began in a
// change by actor with summary. Recreating a deleted name starts a new lifetime.
func (t *Tx) ResourceCreatedBy(ctx context.Context, resourceID, actor, summary string) (bool, error) {
	var found bool
	err := t.queryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM revisions r JOIN changes c ON c.id = r.change_id
		WHERE r.resource_id = ? AND r.number = (
			SELECT MIN(n.number) FROM revisions n
			WHERE n.resource_id = r.resource_id AND n.number > COALESCE((
				SELECT MAX(d.number) FROM revisions d WHERE d.resource_id = r.resource_id AND d.spec IS NULL
			), 0)
		) AND c.actor = ? AND c.summary = ?
	)`, resourceID, actor, summary).Scan(&found)
	if err != nil {
		return false, fmt.Errorf("can't read who created %s: %w", resourceID, err)
	}
	return found, nil
}

// DeletedSince returns resources of a kind with a revision that deleted them since a
// time, at most limit, the most recently deleted first.
func (t *Tx) DeletedSince(ctx context.Context, kind string, since time.Time, limit int) ([]string, error) {
	rows, err := t.query(ctx, `SELECT r.id FROM resources r JOIN revisions v ON v.resource_id = r.id
		WHERE r.kind = ? AND v.spec IS NULL AND v.created_at >= ?
		GROUP BY r.id ORDER BY MAX(v.created_at) DESC, r.id LIMIT ?`, kind, millis(since), limit)
	if err != nil {
		return nil, fmt.Errorf("can't list what was deleted: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("can't list what was deleted: %w", err)
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func (t *Tx) listResources(ctx context.Context, query string, args ...any) ([]Resource, error) {
	rows, err := t.query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("can't list resources: %w", err)
	}
	defer rows.Close()
	var out []Resource
	for rows.Next() {
		r, err := scanResource(rows)
		if err != nil {
			return nil, fmt.Errorf("can't list resources: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ListResources returns the resources that live in a scope, of one kind or
// of every kind when kind is empty, by kind and name. Deleted ones are
// left out.
func (t *Tx) ListResources(ctx context.Context, scope, kind string) ([]Resource, error) {
	return t.listResources(ctx, `SELECT `+resourceColumns+latest+`
		WHERE r.scope = ? AND (r.kind = ? OR ? = '') AND v.spec IS NOT NULL ORDER BY r.kind, r.name`, scope, kind, kind)
}

// ListDesiredAndDeployed includes earlier revisions that a server may still run.
func (t *Tx) ListDesiredAndDeployed(ctx context.Context, scope, kind string) ([]Resource, error) {
	return t.listResources(ctx, `SELECT r.id, r.kind, r.scope, r.name, v.number, v.spec, v.spec IS NULL, v.change_id
		FROM resources r JOIN revisions v ON v.resource_id = r.id
		WHERE r.scope = ? AND r.kind = ? AND v.spec IS NOT NULL
			AND (v.number = r.revision OR EXISTS (
				SELECT 1 FROM deployments d JOIN servers s ON s.id = d.server_id
				WHERE d.resource_id = r.id AND d.revision = v.number
					AND d.state IN (?, ?) AND s.revoked_at IS NULL
			))
		ORDER BY r.name, v.number`, scope, kind, DeploymentLive, DeploymentPending)
}

// ListKind returns the resources of a kind in every scope, by scope and name.
// Deleted ones are left out.
func (t *Tx) ListKind(ctx context.Context, kind string) ([]Resource, error) {
	return t.listResources(ctx, `SELECT `+resourceColumns+latest+`
		WHERE r.kind = ? AND v.spec IS NOT NULL ORDER BY r.scope, r.name`, kind)
}

// ScopedName is where a resource lives, and what it is called there.
type ScopedName struct {
	Scope, Name string
}

// EverManaged returns where each resource of a kind lives, and its name: all that
// were ever managed, deleted ones too, as what a deletion is still removing on a
// server was made here all the same. It reads no specs, so it costs little however
// many there are.
func (t *Tx) EverManaged(ctx context.Context, kind string) ([]ScopedName, error) {
	rows, err := t.query(ctx, `SELECT scope, name FROM resources WHERE kind = ?`, kind)
	if err != nil {
		return nil, fmt.Errorf("can't list %s resources: %w", kind, err)
	}
	defer rows.Close()
	var out []ScopedName
	for rows.Next() {
		var n ScopedName
		if err := rows.Scan(&n.Scope, &n.Name); err != nil {
			return nil, fmt.Errorf("can't list %s resources: %w", kind, err)
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// Superseded is a spec a resource had until a later revision replaced or
// deleted it.
type Superseded struct {
	ResourceID, Scope, Name string
	Revision                int // the revision that held Spec
	Spec                    []byte
	At                      time.Time // when the later revision was made
}

// SupersededSince returns the specs resources of a kind had until a revision
// made at since or later, oldest first: what they held, and gave up, that
// recently.
func (t *Tx) SupersededSince(ctx context.Context, kind string, since time.Time) ([]Superseded, error) {
	rows, err := t.query(ctx, `SELECT r.id, r.scope, r.name, prev.number, prev.spec, v.created_at
		FROM revisions v
		JOIN resources r ON r.id = v.resource_id
		JOIN revisions prev ON prev.resource_id = v.resource_id AND prev.number = v.number - 1
		WHERE r.kind = ? AND v.created_at >= ? AND prev.spec IS NOT NULL
		ORDER BY v.created_at, r.id, v.number`, kind, millis(since))
	if err != nil {
		return nil, fmt.Errorf("can't read what %s resources held: %w", kind, err)
	}
	defer rows.Close()
	var out []Superseded
	for rows.Next() {
		var s Superseded
		var at int64
		if err := rows.Scan(&s.ResourceID, &s.Scope, &s.Name, &s.Revision, &s.Spec, &at); err != nil {
			return nil, fmt.Errorf("can't read what %s resources held: %w", kind, err)
		}
		s.At = fromMillis(at)
		out = append(out, s)
	}
	return out, rows.Err()
}

// ListPlaced returns the resources a server should have: every one whose
// latest revision is deployed there, by kind, scope and name.
func (t *Tx) ListPlaced(ctx context.Context, server string) ([]Resource, error) {
	return t.listResources(ctx, `SELECT `+resourceColumns+latest+`
		JOIN deployments d ON d.resource_id = r.id AND d.revision = r.revision
		WHERE d.server_id = ? AND v.spec IS NOT NULL ORDER BY r.kind, r.scope, r.name`, server)
}

// PlacedRevisionTimes reports the latest saved change per scope of a kind
// placed on this server.
func (t *Tx) PlacedRevisionTimes(ctx context.Context, server, kind string) (map[string]time.Time, error) {
	rows, err := t.query(ctx, `SELECT r.scope, MAX(v.created_at)`+latest+`
		JOIN deployments d ON d.resource_id = r.id AND d.revision = r.revision
		WHERE d.server_id = ? AND r.kind = ? AND v.spec IS NOT NULL GROUP BY r.scope`, server, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]time.Time{}
	for rows.Next() {
		var scope string
		var at int64
		if err := rows.Scan(&scope, &at); err != nil {
			return nil, err
		}
		out[scope] = fromMillis(at)
	}
	return out, rows.Err()
}

// ListLive returns what a server runs as its latest revisions have it: every
// resource whose latest revision applied there and is live, by kind, scope and
// name. It's what the server's agent keeps as its desired state (ADR 0054).
func (t *Tx) ListLive(ctx context.Context, server string) ([]Resource, error) {
	return t.listResources(ctx, `SELECT `+resourceColumns+latest+`
		JOIN deployments d ON d.resource_id = r.id AND d.revision = r.revision
		WHERE d.server_id = ? AND d.state = ? AND v.spec IS NOT NULL ORDER BY r.kind, r.scope, r.name`, server, DeploymentLive)
}

// SpecAt says where a stored spec lives: in a revision of a resource, by
// its number, or in an item of a change, by its position. The secrets
// keeper binds a sealed spec to it, so one copied anywhere else, even to
// another revision of the same resource, doesn't open (ADR 0022).
type SpecAt struct {
	ResourceID string
	Kind       string
	// Revision is the revision's number, for a spec in a revision.
	Revision int
	// Change and Position name the change and the item's place in it, for
	// a spec a change asks for.
	Change   string
	Position int
}

// InRevision is where a revision keeps its spec.
func InRevision(resourceID, kind string, number int) SpecAt {
	return SpecAt{ResourceID: resourceID, Kind: kind, Revision: number}
}

// InComposeSource binds a sealed projection separately from the full revision.
func InComposeSource(resourceID, kind string, number int) SpecAt {
	return InRevision(resourceID, kind+".compose-source", number)
}

// ComposeSource reads only the projection that can be used to save a template.
func (t *Tx) ComposeSource(ctx context.Context, r Resource) ([]byte, error) {
	var source []byte
	err := t.queryRow(ctx, "SELECT compose_source FROM revisions WHERE resource_id = ? AND number = ?", r.ID, r.Revision).Scan(&source)
	return source, err
}

// InChange is where a change keeps the spec its item at position asks
// for.
func InChange(resourceID, kind, changeID string, position int) SpecAt {
	return SpecAt{ResourceID: resourceID, Kind: kind, Change: changeID, Position: position}
}

// ChangesWithRevisions says which of these changes wrote a revision, in one read.
func (t *Tx) ChangesWithRevisions(ctx context.Context, changeIDs []string) (map[string]bool, error) {
	out := make(map[string]bool, len(changeIDs))
	if len(changeIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(changeIDs))
	for i, id := range changeIDs {
		args[i] = id
	}
	rows, err := t.query(ctx, `SELECT DISTINCT change_id FROM revisions WHERE change_id IN (`+marks(len(args))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read which changes wrote revisions: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("can't read which changes wrote revisions: %w", err)
		}
		out[id] = true
	}
	return out, rows.Err()
}

// StoredSpec is a spec as the store keeps it, and where.
type StoredSpec struct {
	At   SpecAt
	Spec []byte
}

// NewRevision is the next revision of a resource.
type NewRevision struct {
	Kind, Scope, Name string
	// ID names the resource if this is its first revision.
	ID string
	// Number is the number the revision must get, which a sealed spec is
	// bound to; 0 takes the next, whatever it is.
	Number        int
	Spec          []byte // nil deletes
	ComposeSource []byte // sealed projection without environment or driver option values
	Change        string
	Position      int // of the change item asking for it
	At            time.Time
	// Uses is what the spec uses of others in its scope, by reference,
	// kept in the clear beside it.
	Uses []Use
}

// Use is one resource that a revision uses in its scope, such as a secret
// a service uses, by reference.
type Use struct {
	As       string // the name the user sees it as, such as DATABASE_URL
	Kind     string
	Name     string
	Revision int // the revision it is pinned to; 0 when it isn't
	// Scope is where it lives, when that isn't the user's own scope, as a link's
	// value from another environment does (ADR 0084). Empty is the user's own.
	Scope string
}

// AddRevision writes the next revision of a resource, creating the
// resource on its first.
func (t *RevisionTx) AddRevision(ctx context.Context, n NewRevision) (Revision, error) {
	r, err := t.GetResource(ctx, n.Kind, n.Scope, n.Name)
	switch {
	case errors.Is(err, ErrNotFound):
		r = Resource{ID: n.ID, Kind: n.Kind, Scope: n.Scope, Name: n.Name}
		if _, err := t.exec(ctx, `INSERT INTO resources (id, kind, scope, name, revision) VALUES (?, ?, ?, ?, 0)`,
			r.ID, n.Kind, n.Scope, n.Name); err != nil {
			return Revision{}, fmt.Errorf("can't record %s %s: %w", n.Kind, n.Name, err)
		}
	case err != nil:
		return Revision{}, err
	}
	r.Revision++
	if n.Number != 0 && n.Number != r.Revision {
		return Revision{}, fmt.Errorf("%s %s is at revision %d, so its next is %d, not %d: %w", n.Kind, n.Name, r.Revision-1, r.Revision, n.Number, ErrConflict)
	}
	r.Spec, r.ChangeID = n.Spec, n.Change
	if _, err := t.exec(ctx, `INSERT INTO revisions (resource_id, number, spec, change_id, position, created_at, compose_source) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		r.ID, r.Revision, n.Spec, n.Change, n.Position, millis(n.At), n.ComposeSource); err != nil {
		return Revision{}, fmt.Errorf("can't record a revision of %s %s: %w", n.Kind, n.Name, err)
	}
	if _, err := t.exec(ctx, `UPDATE resources SET revision = ? WHERE id = ?`, r.Revision, r.ID); err != nil {
		return Revision{}, fmt.Errorf("can't record a revision of %s %s: %w", n.Kind, n.Name, err)
	}
	for _, u := range n.Uses {
		if _, err := t.exec(ctx, `INSERT INTO revision_uses (resource_id, revision, scope, used_as, used_kind, used_name, used_revision, used_scope)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, r.ID, r.Revision, n.Scope, u.As, u.Kind, u.Name, u.Revision, u.Scope); err != nil {
			return Revision{}, fmt.Errorf("can't record what %s %s uses: %w", n.Kind, n.Name, err)
		}
	}
	if err := t.drainRevision(ctx, r); err != nil {
		t.exportErr = err
		return Revision{}, err
	}
	return Revision{Resource: r, CreatedAt: n.At}, nil
}

// Using is a resource whose latest revision uses another, and what it uses. Its
// Scope is the user's own, and Uses.Scope where what it uses lives, when that's
// another.
type Using struct {
	ID, Kind, Scope, Name string
	Revision              int // the user's latest revision
	Uses                  Use
}

// UsersOf returns what uses the resources in scope, at the users' latest
// revisions, by the user's kind and name, then the name each use is seen as: a
// user in scope itself, or one in another that names scope, as a link's value from
// another environment does. A deleted resource uses nothing. With kind set, it
// returns only the uses of that kind; with names set too, only of those names.
func (t *Tx) UsersOf(ctx context.Context, scope, kind string, names ...string) ([]Using, error) {
	query := `SELECT r.id, r.kind, r.scope, r.name, r.revision, u.used_as, u.used_kind, u.used_name, u.used_revision, u.used_scope
		FROM revision_uses u JOIN resources r ON r.id = u.resource_id AND r.revision = u.revision
		WHERE (u.used_scope = ? OR u.used_scope = '' AND u.scope = ?) AND (u.used_kind = ? OR ? = '')`
	args := []any{scope, scope, kind, kind}
	if len(names) > 0 {
		query += ` AND u.used_name IN (` + marks(len(names)) + `)`
		for _, n := range names {
			args = append(args, n)
		}
	}
	rows, err := t.query(ctx, query+` ORDER BY r.kind, r.name, u.used_as`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read what the resources of %s use: %w", scope, err)
	}
	defer rows.Close()
	var out []Using
	for rows.Next() {
		var u Using
		if err := rows.Scan(&u.ID, &u.Kind, &u.Scope, &u.Name, &u.Revision, &u.Uses.As, &u.Uses.Kind, &u.Uses.Name, &u.Uses.Revision, &u.Uses.Scope); err != nil {
			return nil, fmt.Errorf("can't read what the resources of %s use: %w", scope, err)
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

const revisionColumns = `r.id, r.kind, r.scope, r.name, v.number, v.spec, v.spec IS NULL, v.change_id, v.created_at`

func scanRevision(row interface{ Scan(...any) error }) (Revision, error) {
	var rev Revision
	var created int64
	var deleted bool
	err := row.Scan(&rev.ID, &rev.Kind, &rev.Scope, &rev.Name, &rev.Revision, &rev.Spec, &deleted, &rev.ChangeID, &created)
	rev.Spec, rev.CreatedAt = spec(rev.Spec, deleted), fromMillis(created)
	return rev, err
}

// GetRevision returns one revision of a resource, or ErrNotFound.
func (t *Tx) GetRevision(ctx context.Context, resourceID string, number int) (Revision, error) {
	rev, err := scanRevision(t.queryRow(ctx, `SELECT `+revisionColumns+`
		FROM revisions v JOIN resources r ON r.id = v.resource_id WHERE v.resource_id = ? AND v.number = ?`, resourceID, number))
	if errors.Is(err, sql.ErrNoRows) {
		return Revision{}, ErrNotFound
	}
	if err != nil {
		return Revision{}, fmt.Errorf("can't read revision %d of %s: %w", number, resourceID, err)
	}
	return rev, nil
}

// RevisionsIn returns every revision of every resource of a kind in a scope,
// deleted ones' too, by resource and then by number: what it has ever been, as an
// app's address reads the domains its routes ever had (ADR 0103).
func (t *Tx) RevisionsIn(ctx context.Context, scope, kind string) ([]Revision, error) {
	rows, err := t.query(ctx, `SELECT `+revisionColumns+`
		FROM revisions v JOIN resources r ON r.id = v.resource_id WHERE r.scope = ? AND r.kind = ? ORDER BY r.id, v.number`, scope, kind)
	if err != nil {
		return nil, fmt.Errorf("can't read the revisions of %s in %s: %w", kind, scope, err)
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read the revisions of %s in %s: %w", kind, scope, err)
		}
		out = append(out, rev)
	}
	return out, rows.Err()
}

// RevisionsOfKind returns every revision of every resource of a kind across all
// scopes, deleted ones' too, by resource and then by number.
func (t *Tx) RevisionsOfKind(ctx context.Context, kind string) ([]Revision, error) {
	rows, err := t.query(ctx, `SELECT `+revisionColumns+`
		FROM revisions v JOIN resources r ON r.id = v.resource_id WHERE r.kind = ? ORDER BY r.id, v.number`, kind)
	if err != nil {
		return nil, fmt.Errorf("can't read the revisions of %s: %w", kind, err)
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read the revisions of %s: %w", kind, err)
		}
		out = append(out, rev)
	}
	return out, rows.Err()
}

// RevisionsOf returns the revisions a change made, in the order it asked
// for them.
func (t *Tx) RevisionsOf(ctx context.Context, changeID string) ([]Revision, error) {
	rows, err := t.query(ctx, `SELECT `+revisionColumns+`
		FROM revisions v JOIN resources r ON r.id = v.resource_id WHERE v.change_id = ? ORDER BY v.position`, changeID)
	if err != nil {
		return nil, fmt.Errorf("can't read the revisions of %s: %w", changeID, err)
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read the revisions of %s: %w", changeID, err)
		}
		out = append(out, rev)
	}
	return out, rows.Err()
}

// PlaceRevision deploys a revision on servers, pending until each has it.
func (t *RevisionTx) PlaceRevision(ctx context.Context, resourceID string, revision int, servers []string, at time.Time) error {
	for _, s := range servers {
		if _, err := t.exec(ctx, `INSERT INTO deployments (resource_id, revision, server_id, state, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)`, resourceID, revision, s, DeploymentPending, millis(at), millis(at)); err != nil {
			return fmt.Errorf("can't place revision %d of %s on %s: %w", revision, resourceID, s, err)
		}
	}
	return nil
}

// SetDeploymentState records how a deployment's rollout went. Once one is
// live, the earlier revisions it replaces on that server are superseded.
// ErrNotFound means the revision was never placed on the server.
func (t *RevisionTx) SetDeploymentState(ctx context.Context, d Deployment) error {
	res, err := t.exec(ctx, `UPDATE deployments SET state = ?, error = ?, updated_at = ?, digest = CASE WHEN ? = '' THEN digest ELSE ? END,
		image_id = CASE WHEN ? = '' THEN image_id ELSE ? END
		WHERE resource_id = ? AND revision = ? AND server_id = ?`,
		d.State, nullString(d.Error), millis(d.UpdatedAt), d.Digest, d.Digest, d.LocalImageID, d.LocalImageID, d.ResourceID, d.Revision, d.Server)
	if err != nil {
		return fmt.Errorf("can't update the deployment of %s on %s: %w", d.ResourceID, d.Server, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("revision %d of %s on %s: %w", d.Revision, d.ResourceID, d.Server, ErrNotFound)
	}
	if d.State == DeploymentLive {
		return t.Supersede(ctx, d.ResourceID, d.Server, d.Revision, d.UpdatedAt)
	}
	return nil
}

// SetDeploymentDigest records what image a deployment ran. With onlyIfUnknown it
// leaves a digest that is there already.
func (t *RevisionTx) SetDeploymentDigest(ctx context.Context, resourceID string, revision int, server, digest string, onlyIfUnknown bool) error {
	_, err := t.exec(ctx, `UPDATE deployments SET digest = ?
		WHERE resource_id = ? AND revision = ? AND server_id = ? AND (digest = '' OR ?)`,
		digest, resourceID, revision, server, !onlyIfUnknown)
	if err != nil {
		return fmt.Errorf("can't record the image of %s on %s: %w", resourceID, server, err)
	}
	return nil
}

// Supersede marks a resource's live and pending deployments on a server
// from before revision as superseded: something later, or a deletion,
// has taken their place there.
func (t *RevisionTx) Supersede(ctx context.Context, resourceID, server string, revision int, at time.Time) error {
	if _, err := t.exec(ctx, `UPDATE deployments SET state = ?, updated_at = ?
		WHERE resource_id = ? AND server_id = ? AND revision < ? AND state IN (?, ?)`,
		DeploymentSuperseded, millis(at), resourceID, server, revision, DeploymentLive, DeploymentPending); err != nil {
		return fmt.Errorf("can't update the deployments of %s on %s: %w", resourceID, server, err)
	}
	return nil
}

// Placement returns the servers a revision was placed on, by ID.
func (t *Tx) Placement(ctx context.Context, resourceID string, revision int) ([]string, error) {
	deps, err := t.Deployments(ctx, resourceID, revision)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(deps))
	for i := range deps {
		out[i] = deps[i].Server
	}
	return out, nil
}

// Deployments returns where a revision of a resource was placed, by
// server ID, or every revision's when revision is 0, newest first.
func (t *Tx) Deployments(ctx context.Context, resourceID string, revision int) ([]Deployment, error) {
	rows, err := t.query(ctx, `SELECT resource_id, revision, server_id, state, error, digest, image_id, created_at, updated_at
		FROM deployments WHERE resource_id = ? AND (revision = ? OR ? = 0) ORDER BY revision DESC, server_id`,
		resourceID, revision, revision)
	if err != nil {
		return nil, fmt.Errorf("can't read the deployments of %s: %w", resourceID, err)
	}
	defer rows.Close()
	var out []Deployment
	for rows.Next() {
		var d Deployment
		var errText sql.NullString
		var created, updated int64
		if err := rows.Scan(&d.ResourceID, &d.Revision, &d.Server, &d.State, &errText, &d.Digest, &d.LocalImageID, &created, &updated); err != nil {
			return nil, fmt.Errorf("can't read the deployments of %s: %w", resourceID, err)
		}
		d.Error, d.CreatedAt, d.UpdatedAt = errText.String, fromMillis(created), fromMillis(updated)
		out = append(out, d)
	}
	return out, rows.Err()
}

// RevisionsGiven returns, of each of resourceIDs, the revisions that were ever
// placed on server, whatever became of them, in one query. What a server runs of a
// resource is one of these, or its latest.
func (t *Tx) RevisionsGiven(ctx context.Context, server string, resourceIDs []string) (map[string][]int, error) {
	out := make(map[string][]int, len(resourceIDs))
	if len(resourceIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(resourceIDs)+1)
	args = append(args, server)
	for _, id := range resourceIDs {
		args = append(args, id)
	}
	rows, err := t.query(ctx, `SELECT resource_id, revision FROM deployments
		WHERE server_id = ? AND resource_id IN (`+marks(len(resourceIDs))+`) ORDER BY resource_id, revision`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read what %s was given: %w", server, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		var revision int
		if err := rows.Scan(&id, &revision); err != nil {
			return nil, fmt.Errorf("can't read what %s was given: %w", server, err)
		}
		out[id] = append(out[id], revision)
	}
	return out, rows.Err()
}

// TakenOnName is a resource by its kind, scope and name, as TakenOn reads it.
type TakenOnName struct{ Kind, Scope, Name string }

// TakenOn says which of names a change that ran, or runs, took a container on as:
// every one but a change planned or discarded (ADR 0096). What such a resource runs
// may be that container still. One Dockwell has made again since counts too, which
// holds an older agent to more than it needs to, and fails closed.
func (t *Tx) TakenOn(ctx context.Context, names []TakenOnName) (map[TakenOnName]bool, error) {
	out := make(map[TakenOnName]bool, len(names))
	if len(names) == 0 {
		return out, nil
	}
	conds := make([]string, 0, len(names))
	args := make([]any, 0, 3*len(names))
	for _, n := range names {
		conds = append(conds, "(i.kind = ? AND i.scope = ? AND i.name = ?)")
		args = append(args, n.Kind, n.Scope, n.Name)
	}
	// Only what never ran is left out: one applying may have taken it on already,
	// and a failed one keeps its revisions until its rollback commits.
	args = append([]any{ChangePlanned, ChangeDiscarded}, args...)
	rows, err := t.query(ctx, `SELECT DISTINCT i.kind, i.scope, i.name FROM change_items i JOIN changes c ON c.id = i.change_id
		WHERE c.state NOT IN (?, ?) AND i.adopts <> '' AND (`+strings.Join(conds, " OR ")+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read which resources took a container on: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n TakenOnName
		if err := rows.Scan(&n.Kind, &n.Scope, &n.Name); err != nil {
			return nil, fmt.Errorf("can't read which resources took a container on: %w", err)
		}
		out[n] = true
	}
	return out, rows.Err()
}

// DeploymentsOf returns where each of a resource's revisions named was placed,
// by revision and then server, in one query.
func (t *Tx) DeploymentsOf(ctx context.Context, resourceID string, revisions []int) (map[int][]Deployment, error) {
	out := make(map[int][]Deployment, len(revisions))
	if len(revisions) == 0 {
		return out, nil
	}
	args := make([]any, 0, len(revisions)+1)
	args = append(args, resourceID)
	for _, n := range revisions {
		args = append(args, n)
	}
	rows, err := t.query(ctx, `SELECT resource_id, revision, server_id, state, error, digest, created_at, updated_at
		FROM deployments WHERE resource_id = ? AND revision IN (`+marks(len(revisions))+`) ORDER BY revision, server_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read the deployments of %s: %w", resourceID, err)
	}
	defer rows.Close()
	for rows.Next() {
		var d Deployment
		var errText sql.NullString
		var created, updated int64
		if err := rows.Scan(&d.ResourceID, &d.Revision, &d.Server, &d.State, &errText, &d.Digest, &created, &updated); err != nil {
			return nil, fmt.Errorf("can't read the deployments of %s: %w", resourceID, err)
		}
		d.Error, d.CreatedAt, d.UpdatedAt = errText.String, fromMillis(created), fromMillis(updated)
		out[d.Revision] = append(out[d.Revision], d)
	}
	return out, rows.Err()
}

// LatestDeployments returns where the latest revision of each of
// resourceIDs is placed, by resource ID, in one query.
func (t *Tx) LatestDeployments(ctx context.Context, resourceIDs []string) (map[string][]Deployment, error) {
	out := make(map[string][]Deployment, len(resourceIDs))
	if len(resourceIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(resourceIDs))
	for i, id := range resourceIDs {
		args[i] = id
	}
	rows, err := t.query(ctx, `SELECT d.resource_id, d.revision, d.server_id, d.state, d.error, d.digest, d.created_at, d.updated_at
		FROM deployments d JOIN resources r ON r.id = d.resource_id AND r.revision = d.revision
		WHERE d.resource_id IN (`+marks(len(args))+`) ORDER BY d.resource_id, d.server_id`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read the deployments of services: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var d Deployment
		var errText sql.NullString
		var created, updated int64
		if err := rows.Scan(&d.ResourceID, &d.Revision, &d.Server, &d.State, &errText, &d.Digest, &created, &updated); err != nil {
			return nil, fmt.Errorf("can't read the deployments of services: %w", err)
		}
		d.Error, d.CreatedAt, d.UpdatedAt = errText.String, fromMillis(created), fromMillis(updated)
		out[d.ResourceID] = append(out[d.ResourceID], d)
	}
	return out, rows.Err()
}

// ChangeOrigins reads the changes named, in one query. Each has only its
// ID, actor, state and what it reverts.
func (t *Tx) ChangeOrigins(ctx context.Context, changeIDs []string) (map[string]Change, error) {
	out := make(map[string]Change, len(changeIDs))
	if len(changeIDs) == 0 {
		return out, nil
	}
	args := make([]any, len(changeIDs))
	for i, id := range changeIDs {
		args[i] = id
	}
	rows, err := t.query(ctx, `SELECT id, actor, state, reverts FROM changes WHERE id IN (`+marks(len(args))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("can't read changes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var c Change
		var reverts sql.NullString
		if err := rows.Scan(&c.ID, &c.Actor, &c.State, &reverts); err != nil {
			return nil, fmt.Errorf("can't read changes: %w", err)
		}
		c.Reverts = reverts.String
		out[c.ID] = c
	}
	return out, rows.Err()
}

// PageRevisions returns at most limit of a resource's revisions, newest
// first, from before revision before, or from its latest when before is 0.
func (t *Tx) PageRevisions(ctx context.Context, resourceID string, before, limit int) ([]Revision, error) {
	rows, err := t.query(ctx, `SELECT `+revisionColumns+`
		FROM revisions v JOIN resources r ON r.id = v.resource_id
		WHERE v.resource_id = ? AND (v.number < ? OR ? = 0) ORDER BY v.number DESC LIMIT ?`, resourceID, before, before, limit)
	if err != nil {
		return nil, fmt.Errorf("can't read the revisions of %s: %w", resourceID, err)
	}
	defer rows.Close()
	var out []Revision
	for rows.Next() {
		rev, err := scanRevision(rows)
		if err != nil {
			return nil, fmt.Errorf("can't read the revisions of %s: %w", resourceID, err)
		}
		out = append(out, rev)
	}
	return out, rows.Err()
}

// PlacedAdoptions maps original Engine IDs to resources still placed on the
// server. A deleted revision ends the adoption, even if its resource is later
// recreated under the same name. Callers match these IDs against a current
// Engine read.
func (t *Tx) PlacedAdoptions(ctx context.Context, server string) (map[string]string, error) {
	rows, err := t.query(ctx, `SELECT a.adopts, r.id
		FROM deployments d
		JOIN resources r ON r.id = d.resource_id AND r.revision = d.revision
		JOIN change_items a ON a.resource_id = r.id AND a.adopts <> ''
		JOIN revisions v ON v.resource_id = r.id AND v.change_id = a.change_id
		JOIN deployments original ON original.resource_id = r.id AND original.revision = v.number AND original.server_id = d.server_id
		JOIN changes c ON c.id = a.change_id
		WHERE d.server_id = ? AND c.state = ?
		  AND NOT EXISTS (SELECT 1 FROM revisions gone WHERE gone.resource_id = r.id AND gone.number > v.number AND gone.spec IS NULL)
		ORDER BY v.number`, server, ChangeApplied)
	if err != nil {
		return nil, fmt.Errorf("can't read placed container adoptions: %w", err)
	}
	defer rows.Close()
	out := make(map[string]string)
	for rows.Next() {
		var containerID, resourceID string
		if err := rows.Scan(&containerID, &resourceID); err != nil {
			return nil, err
		}
		out[containerID] = resourceID
	}
	return out, rows.Err()
}

// DockerDeployment contains the identities and sealed spec of a retained image deployment.
type DockerDeployment struct {
	ResourceID           string
	Revision             int
	Kind, Name           string
	Digest, LocalImageID string
	Spec                 []byte
}

// RetainedDockerDeployments reads live, pending and recently replaced images.
func (t *Tx) RetainedDockerDeployments(ctx context.Context, server string, since time.Time) ([]DockerDeployment, error) {
	rows, err := t.query(ctx, `SELECT d.resource_id, d.revision, r.kind, r.name, d.digest, d.image_id, v.spec
		FROM deployments d JOIN resources r ON r.id = d.resource_id
		JOIN revisions v ON v.resource_id = d.resource_id AND v.number = d.revision
		WHERE d.server_id = ? AND v.spec IS NOT NULL AND r.kind IN ('service', 'container') AND
		(d.state IN (?, ?) OR d.updated_at >= ?)
		ORDER BY d.resource_id, d.revision DESC LIMIT 3001`, server, DeploymentLive, DeploymentPending, millis(since))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DockerDeployment
	for rows.Next() {
		if len(out) == 3000 {
			return nil, errors.New("too many retained deployments to review Docker cleanup")
		}
		var d DockerDeployment
		if err := rows.Scan(&d.ResourceID, &d.Revision, &d.Kind, &d.Name, &d.Digest, &d.LocalImageID, &d.Spec); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// PageProjectResources returns live resources of a project and kind in name order.
func (t *Tx) PageProjectResources(ctx context.Context, scope, kind, after, query string, limit int) ([]Resource, error) {
	query = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(query)
	return t.listResources(ctx, `SELECT `+resourceColumns+latest+`
		WHERE r.scope = ? AND r.kind = ? AND r.name > ? AND LOWER(r.name) LIKE ? ESCAPE '!'
		AND v.spec IS NOT NULL ORDER BY r.name LIMIT ?`, scope, kind, after, "%"+query+"%", limit)
}
