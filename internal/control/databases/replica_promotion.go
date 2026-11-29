// SPDX-License-Identifier: AGPL-3.0-only

package databases

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	v1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

// PromoteDatabaseReplica plans a fenced transition to the chosen standby.
func (h *Handler) PromoteDatabaseReplica(ctx context.Context, req *connect.Request[v1.PromoteDatabaseReplicaRequest]) (*connect.Response[v1.PromoteDatabaseReplicaResponse], error) {
	m := req.Msg
	db, err := h.replicaDatabase(ctx, m.GetId(), m.GetProject(), m.GetEnvironment())
	if err != nil {
		return nil, err
	}
	r, err := h.findReplica(ctx, db, m.GetServer())
	if err != nil {
		return nil, err
	}
	if len(db.servers) != 1 || db.servers[0].ID != r.spec.GetPrimaryServer() || r.spec.GetPromoted() {
		return nil, replicaProblem("replica_primary_changed", "The database's primary placement changed. Review the current replica placements before promoting")
	}
	old := db.servers[0]
	online := h.replicaOnline(old.ID)
	state, err := h.replicaCall(ctx, r.spec.GetServer(), db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, r.spec, "")
	if state.GetState() == "target_fenced" {
		return nil, replicaProblem("replica_target_fenced", "The standby mounts fenced data, so it cannot become the primary. Remove the replica and seed it on a fresh volume")
	}
	if err != nil || !state.GetInRecovery() || state.GetAddress() == "" {
		return nil, replicaProblem("replica_unready", "The standby did not confirm it is in recovery. Start it before promoting")
	}
	var primary *agentv1.PostgresReplicaResult
	if online {
		primary, err = h.replicaCall(ctx, old.ID, db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, r.spec, "")
		if err != nil || state.GetState() != "streaming" || primary.LagBytes == nil {
			return nil, replicaProblem("replica_not_streaming", "The standby is disconnected from the primary, so its writes cannot drain safely. Restore streaming on the private network before promoting")
		}
	} else if r.spec.GetPrimaryVolume() == "" {
		return nil, replicaProblem("replica_primary_offline", "The old primary is away and its data volume was not recorded. Reconnect it before promoting")
	}
	if h.replicaEngine == nil {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan replica promotion. Check its fleet mesh")
	}
	planner, ok := h.changes.(replicaPlanner)
	if !ok {
		return nil, replicaProblem("replicas_unavailable", "This control plane cannot plan replica promotion. Check its fleet mesh")
	}
	next := proto.CloneOf(r.spec)
	next.Promoted, next.PrimaryAway = true, !online
	if online {
		probe := proto.CloneOf(next)
		probe.PrimaryContainer = ""
		current, err := h.replicaCall(ctx, old.ID, db.ref.Scope, agentv1.PostgresReplicaCall_OPERATION_INSPECT_PRIMARY, probe, "")
		if err != nil || current.GetPrimaryVolume() != next.GetPrimaryVolume() || current.GetPrimaryVolume() == "" {
			return nil, replicaProblem("replica_primary_changed", "The primary's volume changed or cannot be confirmed. Check the current primary before promoting")
		}
		next.PrimaryContainer = current.GetContainer()
	}
	next.StaleConfirm = !online && h.staleStandby(state)
	edits, notes, err := h.promotionEdits(ctx, db, r, next, state.GetAddress())
	if err != nil {
		return nil, h.fail(ctx, err)
	}
	ref := resource.Ref{Kind: pgreplica.Kind, Scope: db.ref.Scope, Name: r.row.Name}
	edits = append([]revision.Edit{{Ref: ref, Spec: next, Base: r.row.Revision, Servers: []string{next.GetServer()}}}, edits...)
	target := h.replicaServerName(ctx, next.GetServer())
	notes = append([]revision.Note{{
		Reason: "postgres_replica_promote", Ref: ref,
		Message: fmt.Sprintf("Fence %s and preserve its volume. Promote PostgreSQL on %s, which becomes the primary and takes over its backups", old.Name, target),
	}}, notes...)
	if !online {
		notes = append(notes, revision.Note{
			Reason: "postgres_replica_primary_away", Ref: ref,
			Message: old.Name + " is unreachable and may still accept writes. Promotion may lose writes that did not reach the standby. Dockwell fences the old data and restarts linked apps there when the server reconnects",
		}, revision.Note{Reason: "postgres_replica_freshness", Ref: ref, Message: h.standbyFreshness(state)})
	} else {
		notes = append(notes, revision.Note{
			Reason: "postgres_replica_drain", Ref: ref,
			Message: fmt.Sprintf("Replay lag at review was %d bytes. Apply blocks new writes on %s and waits up to 25 seconds for replay through the final WAL position", primary.GetLagBytes(), old.Name),
		})
	}
	change, err := planner.Planned(ctx, func(by revision.By) (*revision.Plan, error) {
		return h.replicaEngine.Propose(ctx, revision.Proposal{
			Summary: "Promote the PostgreSQL replica on " + target, Actor: by.Actor, Via: by.Via, Edits: edits, Notes: notes,
			Records: h.recordReplicaPlan(by, ref, "Promote the PostgreSQL replica on "+target),
		})
	})
	if err != nil {
		return nil, err
	}
	return connect.NewResponse(&v1.PromoteDatabaseReplicaResponse{Change: change}), nil
}

const staleStandbyAfter = 5 * time.Minute

func (h *Handler) staleStandby(state *agentv1.PostgresReplicaResult) bool {
	return state.GetReceivedLsn() == "" || state.GetReplayUnix() == 0 || h.now().Sub(time.Unix(state.GetReplayUnix(), 0)) > staleStandbyAfter
}

func (h *Handler) standbyFreshness(state *agentv1.PostgresReplicaResult) string {
	position := cmp.Or(state.GetReceivedLsn(), "unknown")
	message := "Last WAL position received: " + position + ". Last replayed write: unknown"
	if state.GetReplayUnix() != 0 {
		at := time.Unix(state.GetReplayUnix(), 0)
		age := max(h.now().Sub(at).Round(time.Second), 0)
		message = fmt.Sprintf("Last WAL position received: %s. Last replayed write: %s ago (%s)", position, age, at.UTC().Format(time.RFC3339))
	}
	return message
}

func promotionLayout(db *placed, major int) error {
	found, ok := database.FromSpec(db.spec)
	if !ok || found.Volume == "" || found.External || found.Target != found.Engine.Volume(major) || len(db.spec.GetApp().GetMounts()) != 1 ||
		len(db.spec.GetApp().GetNetworks())+len(db.spec.GetApp().GetExternalNetworks())+len(db.spec.GetApp().GetPorts()) > 0 {
		return replicaProblem("replica_primary_layout", "This primary has custom storage, ports or networks, so failover cannot safely move it. Turn off external access, use the default private network, and keep only the managed PostgreSQL data volume")
	}
	return nil
}

func (h *Handler) promotionEdits(ctx context.Context, db *placed, selected replicaStoreRow, p *spec.PostgresReplica, endpoint string) ([]revision.Edit, []revision.Note, error) {
	scope := db.ref.Scope
	rows, err := h.replicas(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	if slices.ContainsFunc(rows, func(r replicaStoreRow) bool { return r.row.ID != selected.row.ID && !r.spec.GetPromoted() }) {
		return nil, nil, replicaProblem("replica_other_standbys", "Other standbys still follow this timeline. Remove them before promoting, then add them to the new primary")
	}
	if err := promotionLayout(db, int(p.GetMajor())); err != nil {
		return nil, nil, err
	}
	found, _ := database.FromSpec(db.spec)
	oldVolume := found.Volume
	if endpoint == "" {
		return nil, nil, errors.New("the standby did not report its private address")
	}
	app := proto.CloneOf(db.spec)
	app.Revisions = nil
	app.GetApp().Mounts[0].Source = &spec.Mount_Volume{Volume: p.GetSlot()}
	if app.GetApp().Env == nil {
		app.GetApp().Env = map[string]string{}
	}
	app.GetApp().Env["PGDATA"] = found.Target + "/dockwell-data"
	app.GetApp().PostgresPrimaryAddress = endpoint
	edits := []revision.Edit{
		{Ref: resource.Ref{Kind: "volume", Scope: scope, Name: p.GetSlot()}, Spec: &spec.Volume{Driver: "local"}, MustCreate: true, Servers: []string{p.GetServer()}},
		{Ref: db.ref, Spec: app, Base: db.revision, Servers: []string{p.GetServer()}},
	}
	var notes []revision.Note
	err = h.db.View(ctx, func(tx *store.Tx) error {
		for _, kind := range []resource.Kind{database.UserKind, database.LogicalKind} {
			rows, err := tx.ListResources(ctx, scope, string(kind))
			if err != nil {
				return err
			}
			for _, row := range rows {
				account := &spec.PostgresReplicaAccount{Name: row.Name}
				var value proto.Message
				if kind == database.UserKind {
					var user spec.DatabaseUser
					if err := proto.Unmarshal(row.Spec, &user); err != nil {
						return err
					}
					if user.GetService() != db.ref.Name {
						continue
					}
					account.Kind = &spec.PostgresReplicaAccount_User{User: &user}
					value = &user
				} else {
					var logical spec.LogicalDatabase
					if err := proto.Unmarshal(row.Spec, &logical); err != nil {
						return err
					}
					if logical.GetService() != db.ref.Name {
						continue
					}
					account.Kind = &spec.PostgresReplicaAccount_Database{Database: &logical}
					value = &logical
				}
				p.Accounts = append(p.Accounts, account)
				edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: kind, Scope: scope, Name: row.Name}, Base: row.Revision, Spec: value, Servers: []string{p.GetServer()}})
			}
		}
		policies, err := tx.ListResources(ctx, scope, string(backuppolicy.Kind))
		if err != nil {
			return err
		}
		for _, row := range policies {
			var policy spec.BackupPolicy
			if err := proto.Unmarshal(row.Spec, &policy); err != nil {
				return err
			}
			if policy.GetVolume() == oldVolume {
				policy.Volume = p.GetSlot()
				edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: backuppolicy.Kind, Scope: scope, Name: row.Name}, Base: row.Revision, Spec: &policy})
			}
		}
		appEdits, appNotes, err := h.repointReplicaLinks(ctx, tx, db, p, endpoint)
		edits, notes = append(edits, appEdits...), append(notes, appNotes...)
		return err
	})
	return edits, notes, err
}

func (h *Handler) repointReplicaLinks(ctx context.Context, tx *store.Tx, db *placed, p *spec.PostgresReplica, address string) ([]revision.Edit, []revision.Note, error) {
	links, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, nil, err
	}
	var edits []revision.Edit
	apps := map[string]bool{}
	values := map[string]*spec.Variable{}
	oldAddress := db.spec.GetApp().GetPostgresPrimaryAddress()
	for _, row := range links {
		var l spec.Link
		if err := proto.Unmarshal(row.Spec, &l); err != nil {
			return nil, nil, err
		}
		if l.GetService() != db.ref.Name || cmp.Or(l.GetMeetsEnvironment(), row.Scope) != db.ref.Scope {
			continue
		}
		if row.Scope != db.ref.Scope {
			return nil, nil, replicaProblem("replica_external_links", "An app links to this primary from another environment. Its private link must be moved before promotion")
		}
		if l.GetReplicaServer() == p.GetServer() {
			l.ReplicaServer = ""
			edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: "link", Scope: row.Scope, Name: row.Name}, Base: row.Revision, Spec: &l})
		}
		names := make(map[string]string)
		for _, set := range l.GetSets() {
			switch set.GetPart() {
			case spec.LinkPart_LINK_PART_HOST:
				names[set.GetName()] = address
			case spec.LinkPart_LINK_PART_ADDRESS:
				names[set.GetName()] = fmt.Sprintf("%s:%d", address, p.GetPort())
			default:
				// Only the endpoint parts change.
			}
			if set.GetPart() != spec.LinkPart_LINK_PART_URL {
				continue
			}
			url, err := tx.GetResource(ctx, string(variable.SecretKind), row.Scope, set.GetName())
			if err != nil {
				return nil, nil, err
			}
			decoded, rejected, err := h.keeper.DecodeEach(ctx, tx, []store.StoredSpec{{At: store.InRevision(url.ID, url.Kind, url.Revision), Spec: url.Spec}})
			if err != nil {
				return nil, nil, err
			}
			if rejected[0] != nil {
				return nil, nil, rejected[0]
			}
			for _, part := range decoded[0].(*spec.Secret).GetFrom().GetTemplate().GetNames() {
				if !part.GetSecret() {
					names[part.GetName()] = ""
				}
			}
		}
		for name, value := range names {
			r, err := tx.GetResource(ctx, string(variable.VariableKind), row.Scope, name)
			if err != nil {
				return nil, nil, err
			}
			var v spec.Variable
			if err := proto.Unmarshal(r.Spec, &v); err != nil {
				return nil, nil, err
			}
			if value == "" {
				switch {
				case v.GetValue() == db.ref.Name:
					value = address
				case strings.HasPrefix(v.GetValue(), db.ref.Name+":"):
					value = address + strings.TrimPrefix(v.GetValue(), db.ref.Name)
				case oldAddress != "" && v.GetValue() == oldAddress:
					value = address
				case oldAddress != "" && strings.HasPrefix(v.GetValue(), oldAddress+":"):
					value = address + strings.TrimPrefix(v.GetValue(), oldAddress)
				default:
					continue
				}
			}
			if v.GetFrom() != nil {
				return nil, nil, replicaProblem("replica_custom_link", "An app's database endpoint is a custom mapping. Review that link before promoting")
			}
			if values[name] == nil {
				v.Value = value
				values[name] = &v
				edits = append(edits, revision.Edit{Ref: resource.Ref{Kind: variable.VariableKind, Scope: row.Scope, Name: name}, Base: r.Revision, Spec: values[name]})
			}
		}
		for _, set := range l.GetSets() {
			kind := variable.VariableKind
			if set.GetPart() == spec.LinkPart_LINK_PART_URL || set.GetPart() == spec.LinkPart_LINK_PART_PASSWORD {
				kind = variable.SecretKind
			}
			users, err := tx.UsersOf(ctx, row.Scope, string(kind), set.GetName())
			if err != nil {
				return nil, nil, err
			}
			for i := range users {
				user := &users[i]
				if user.Kind == "service" && user.Name != db.ref.Name {
					apps[user.Name] = true
				}
			}
		}
	}
	var notes []revision.Note
	if len(apps) > 0 {
		names := slices.Sorted(maps.Keys(apps))
		notes = append(notes, revision.Note{
			Reason: "postgres_replica_apps", Ref: db.ref, Names: names,
			Message: fmt.Sprintf("Repoint and restart linked apps %s so they use the new primary", strings.Join(names, ", ")),
		})
	}
	return edits, notes, nil
}

func (h *Handler) checkPromotion(ctx context.Context, scope string, p *spec.PostgresReplica) error {
	if p.GetPrimaryAway() == h.replicaOnline(p.GetPrimaryServer()) {
		return fault.New(revision.ErrPlanChanged, "the old primary's connection changed. Review a new plan so Dockwell can account for its writes")
	}
	read, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_STATUS, p, "")
	if err != nil || !read.GetInRecovery() || read.GetAddress() == "" {
		return fault.New(revision.ErrPlanChanged, "the standby is no longer ready for promotion. Restore it and review a new plan")
	}
	if !p.GetPrimaryAway() {
		primary, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PRIMARY_STATUS, p, "")
		if err != nil || read.GetState() != "streaming" || primary.LagBytes == nil {
			return fault.New(revision.ErrPlanChanged, "the standby stopped streaming. Restore the private connection and review a new plan")
		}
	} else if !p.GetStaleConfirm() && h.staleStandby(read) {
		return fault.New(revision.ErrPlanChanged, "the standby's last replay is now more than five minutes old or unknown. Review a new plan to confirm the risk")
	}
	if p.GetPrimaryAway() == h.replicaOnline(p.GetPrimaryServer()) {
		return fault.New(revision.ErrPlanChanged, "the old primary reconnected or went away during the checks. Review a new plan before promoting")
	}
	return nil
}

func (h *Handler) promoteReplica(ctx context.Context, scope string, p *spec.PostgresReplica) (string, error) {
	if !p.GetPrimaryAway() {
		if _, err := h.replicaCall(ctx, p.GetPrimaryServer(), scope, agentv1.PostgresReplicaCall_OPERATION_FENCE, p, ""); err != nil {
			return "", err
		}
	}
	if _, err := h.replicaCall(ctx, p.GetServer(), scope, agentv1.PostgresReplicaCall_OPERATION_PROMOTE, p, ""); err != nil {
		return "", err
	}
	if p.GetPrimaryAway() {
		if err := h.queueReplicaJob(ctx, agentv1.PostgresReplicaCall_OPERATION_FENCE, p.GetPrimaryServer(), scope, p); err != nil {
			return "", err
		}
		return "Promoted the standby. Dockwell will retry fencing the old primary when its agent reconnects", nil
	}
	return "Fenced the old primary and promoted the standby. Both volumes are kept", nil
}
