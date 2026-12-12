// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	agentv1 "github.com/dockwell/dockwell/gen/dockwell/agent/v1"
	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/database"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/human"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

const (
	fleetRetention      = 7 * 24 * time.Hour
	fleetFinalBudget    = 15 * time.Minute
	fleetFinalPackLimit = 20 * time.Minute
	fleetImportLimit    = time.Hour
	fleetReconnectLimit = 2 * time.Minute
)

// FleetMove describes the reviewed endpoints and managed volumes of a move.
type FleetMove struct {
	Service        resource.Ref
	Source, Target string
	Volumes        []resource.Ref
	Carried        []resource.Ref     `json:",omitempty"`
	CacheUsers     []resource.Ref     `json:",omitempty"`
	CacheReaders   []fleetCacheReader `json:",omitempty"`
	Bytes          int64
	Endpoint       string    `json:",omitempty"`
	ReturnUntil    time.Time `json:",omitzero"`
}

func fleetMoveIn(p *planRead) *FleetMove {
	if p == nil || p.plan == nil {
		return nil
	}
	return p.plan.FleetMove
}

// PlanFleetMove reviews a relocation of a service and its exclusively used volumes.
// Passing a change ID requests the reverse move before its retained data expires.
func (e *Engine) PlanFleetMove(ctx context.Context, ref resource.Ref, target, back string, by By) (*Plan, error) {
	if !installAdmin(ctx) {
		return nil, fault.New(ErrNeedsRole, "only an install admin can move a service's data between servers")
	}
	var move FleetMove
	var remoteReaders bool
	var edits []Edit
	var notes []Note
	var sourceName, targetName string
	var linked bool
	var oldAddress, previousEndpoint string
	var restoreCache bool
	err := e.db.View(ctx, func(tx *store.Tx) error {
		it, err := e.load(ctx, tx, ref)
		if err != nil {
			return err
		}
		svc, _ := it.current.(*spec.Service)
		if svc.GetApp() == nil || len(it.placed) != 1 || svc.GetBuild() != nil || svc.GetRuntime() != nil ||
			resource.RunIntent(svc) == spec.DesiredRunState_DESIRED_RUN_STATE_PAUSED ||
			resource.RunIntent(svc) == spec.DesiredRunState_DESIRED_RUN_STATE_STOPPED {
			return fault.New(ErrInvalid, "moving data needs a running image service on one server. Check the service and its deployment")
		}
		source := it.placed[0]
		var returnUntil time.Time
		if back != "" {
			old, err := tx.GetChange(ctx, back)
			if err != nil {
				return err
			}
			previous := fleetMoveIn(readPlan(old))
			if old.State != store.ChangeApplied || IsRollback(old) || previous == nil || previous.Service != ref || previous.Target != source {
				return fault.New(ErrInvalid, "this move no longer matches where the service runs. Choose a server to review a new move")
			}
			if err := e.withinUndoWindow(old); err != nil {
				return err
			}
			if target != "" && target != previous.Source {
				return fault.New(ErrInvalid, "the return server differs from the previous move. Choose one move to review")
			}
			target = previous.Source
			restoreCache = len(previous.CacheUsers) != 0
			if restoreCache {
				previousEndpoint, err = e.cacheReturnEndpoint(ctx, tx, ref, old.Items)
				if err != nil {
					return err
				}
			}
			returnUntil = old.AppliedAt.Add(fleetRetention)
		}
		if target == "" || source == target {
			return fault.New(ErrInvalid, "choose a different server for the service")
		}
		from, err := fleetServer(ctx, tx, source)
		if err != nil {
			return err
		}
		to, err := fleetServer(ctx, tx, target)
		if err != nil {
			return err
		}
		sourceName, targetName = from.Name, to.Name
		fleet, err := e.fleetOf(ctx, tx)
		if err != nil {
			return err
		}
		for _, s := range fleet {
			if s.ID != target {
				continue
			}
			if s.Cordoned || !s.Connected {
				return fault.New(ErrInvalid, "%s cannot take the service now. Choose a connected server taking new workloads", s.Name)
			}
			arch := svc.GetArchitectures()
			if len(arch) > 0 && !slices.Contains(arch, s.Architecture) {
				return fault.New(ErrInvalid, "%s has a different architecture. Choose a compatible server", s.Name)
			}
		}
		move = FleetMove{Service: ref, Source: source, Target: target, ReturnUntil: returnUntil}
		volumes := map[resource.Ref]bool{}
		for _, mount := range svc.GetApp().GetMounts() {
			if mount.GetHostPath() != "" {
				return fault.New(ErrInvalid, "%s mounts a server folder. Move that data to a managed volume first", ref.Name)
			}
			if mount.GetVolume() == "" {
				continue
			}
			if mount.GetExternal() {
				return fault.New(ErrInvalid, "%s mounts external storage. Use an exclusively managed local volume before moving", ref.Name)
			}
			vr := resource.Ref{Kind: volumeKind, Scope: ref.Scope, Name: mount.GetVolume()}
			if volumes[vr] {
				continue
			}
			volumes[vr] = true
			vol, err := e.load(ctx, tx, vr)
			if err != nil {
				return err
			}
			v, _ := vol.current.(*spec.Volume)
			if v == nil || len(vol.placed) != 1 || vol.placed[0] != source || len(v.GetOptions()) > 0 ||
				(v.GetDriver() != "" && v.GetDriver() != "local") {
				return fault.New(ErrInvalid, "%s needs an exclusively placed managed local volume. Check the storage used by %s", ref.Name, vr.Name)
			}
			users, err := tx.UsersOf(ctx, vr.Scope, string(vr.Kind), vr.Name)
			if err != nil {
				return err
			}
			for i := range users {
				u := &users[i]
				if u.ID != it.id && u.Kind != string(policyKind) {
					return fault.New(ErrInvalid, "%s also uses %s. Move the shared data separately", u.Name, vr.Name)
				}
			}
			move.Volumes = append(move.Volumes, vr)
			edits = append(edits, Edit{Ref: vr, Spec: v, Base: vol.base, Servers: []string{target}})
		}
		if len(move.Volumes) == 0 {
			return fault.New(ErrInvalid, "%s has no managed volumes to copy. Use placement to move a stateless service", ref.Name)
		}
		replicas, err := tx.ListResources(ctx, ref.Scope, "database.replica")
		if err != nil {
			return err
		}
		for _, row := range replicas {
			var replica spec.PostgresReplica
			if err := proto.Unmarshal(row.Spec, &replica); err != nil {
				return err
			}
			if replica.GetService() == ref.Name && !replica.GetPromoted() {
				return &FleetMoveReplicaError{Service: ref.Name}
			}
		}

		if engine := database.Recognise(svc.GetApp().GetImage()); engine != nil && engine.KeyValue() {
			var accounts []Edit
			move.CacheUsers, accounts, err = e.fleetCacheUsers(ctx, tx, ref, source, target)
			if err != nil {
				return err
			}
			edits = append(edits, accounts...)
			if len(move.CacheUsers) != 0 {
				names := make([]string, 0, len(move.CacheUsers))
				for _, user := range move.CacheUsers {
					names = append(names, user.Name)
				}
				notes = append(notes, Note{
					Reason: "fleet_move_cache_early_writes", Ref: ref,
					Message: "Unmanaged clients can reach the destination during the move. Their writes there are lost if the move rolls back",
				}, Note{
					Reason: "fleet_move_cache_accounts", Ref: ref, Names: names,
					Message: fmt.Sprintf("Move cache users %s and keep their passwords", human.List(names)),
				})
			}
		}
		// Account data travels with the volume. Managed link endpoints are
		// revised below once the destination can supply its mesh address.
		users, err := tx.UsersOf(ctx, ref.Scope, string(ref.Kind), ref.Name)
		if err != nil {
			return err
		}
		for i := range users {
			u := &users[i]
			switch u.Kind {
			case string(routeKind), string(linkKind):
			case "database.user", "database.logical":
				accountRef := resource.Ref{Kind: resource.Kind(u.Kind), Scope: u.Scope, Name: u.Name}
				if slices.Contains(move.Carried, accountRef) || slices.Contains(move.CacheUsers, accountRef) {
					continue
				}
				account, err := e.load(ctx, tx, accountRef)
				if err != nil {
					return err
				}
				move.Carried = append(move.Carried, account.ref)
				edits = append(edits, Edit{Ref: account.ref, Spec: account.current, Base: account.base, Servers: []string{target}})
			case "database.replica":
				return &FleetMoveReplicaError{Service: ref.Name}
			default:
				return fault.New(ErrInvalid, "%s depends on %s. Review the connection to the service before moving it", u.Name, ref.Name)
			}
		}
		links, err := tx.ListKind(ctx, string(linkKind))
		if err != nil {
			return err
		}
		for i := range links {
			row := &links[i]
			var link spec.Link
			if err := proto.Unmarshal(row.Spec, &link); err != nil {
				return err
			}
			if link.GetService() != ref.Name || cmp.Or(link.GetMeetsEnvironment(), row.Scope) != ref.Scope {
				continue
			}
			// Each reader of the link keeps its database where it goes, so every
			// server one runs on needs a working path to the target (ADR 0134).
			readers, err := remoteLinkReaders(ctx, tx, row, &link, target, it.id)
			if err != nil {
				return err
			}
			if svc.GetApp().GetHostNetwork() || len(svc.GetApp().GetNetworks())+len(svc.GetApp().GetExternalNetworks()) > 0 {
				return fault.New(ErrInvalid, "%s links to %s on a custom network. Use the managed mesh bridge before moving", row.Name, ref.Name)
			}
			if len(readers) > 0 {
				remoteReaders = true
				if database.CacheLink(link.GetEngine()) {
					if cacheDefaultUser(&link) {
						first := slices.Sorted(maps.Keys(readers))[0]
						app, err := tx.GetResource(ctx, string(serviceKind), row.Scope, first)
						if err != nil {
							return err
						}
						return &CacheMoveReaderError{Reader: first, ReaderID: app.ID, Environment: row.Scope, Target: targetName, TargetID: target, Cache: ref.Name}
					}
					problems, err := cacheCutoverProblems(ctx, tx, row.Scope, &link, ref, svc.GetApp(), it.id, targetName, e.revokesCacheSessions(target))
					if err != nil {
						return err
					}
					if len(problems) > 0 {
						problem := problems[0]
						if problem.Reason == "promotion_cache_agent" {
							return &FleetCacheAgentError{Server: target, Name: targetName, Why: problem.Message}
						}
						return fault.New(ErrInvalid, "%s", problem.Message)
					}
				}
				if err := e.readersReach(ctx, tx, &link, readers, target, ref.Name, row.Scope != ref.Scope); err != nil {
					return err
				}
				notes = appendLinkPasswordNote(notes, linkPasswordNote(ref, &link))
				topology, err := mongoLinkTopology(ctx, tx, link.GetEngine(), it.id, it.base, svc.GetApp())
				if err != nil {
					return err
				}
				if topology != "" {
					return fault.New(ErrInvalid, "%s %s. %s before moving it", ref.Name, topology, database.MongoStandaloneLink)
				}
			}
			if account := (resource.Ref{Kind: database.UserKind, Scope: ref.Scope, Name: link.GetUser()}); slices.Contains(move.CacheUsers, account) {
				if err := move.addCacheReaders(ctx, tx, row, &link, it.id, svc.GetApp()); err != nil {
					return err
				}
			}
			linked = true
		}
		oldAddress = svc.GetApp().GetPostgresPrimaryAddress()
		routes, err := e.routesTo(ctx, tx, it)
		if err != nil {
			return err
		}
		for _, name := range svc.GetApp().GetNetworks() {
			nr := resource.Ref{Kind: "network", Scope: ref.Scope, Name: name}
			n, err := e.load(ctx, tx, nr)
			if err != nil {
				return err
			}
			network, _ := n.current.(*spec.Network)
			if network == nil {
				return fault.New(ErrInvalid, "the network %s must be managed on the target before moving", name)
			}
			if !slices.Contains(n.placed, target) {
				edits = append(edits, Edit{Ref: nr, Spec: network, Base: n.base, Servers: append(slices.Clone(n.placed), target)})
			}
		}
		edits = append(edits, Edit{Ref: ref, Spec: svc, Base: it.base, Servers: []string{target}})
		for i := range routes {
			route := &routes[i]
			if len(route.placed) != 1 || route.placed[0] != source {
				return fault.New(ErrInvalid, "%s has a route outside the source server. Review its routing before the move", ref.Name)
			}
			edits = append(edits, Edit{Ref: route.ref, Spec: route.current, Base: route.base, Servers: []string{target}})
			notes = append(notes, Note{
				Reason: "fleet_move_route", Ref: route.ref, Names: []string{targetName},
				Message: fmt.Sprintf("%s follows the service after its health check. If you manage DNS yourself, update its record to %s", route.ref.Name, targetName),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if restoreCache && previousEndpoint == "" && remoteReaders {
		return nil, &FleetCacheReturnError{Target: move.Target, Name: targetName}
	}
	var returning []Edit
	if restoreCache {
		returning, err = e.reverse(ctx, back)
		if err != nil {
			return nil, err
		}
	}
	if linked || oldAddress != "" {
		reply, err := e.fleetVolume(ctx, move.Target, &agentv1.FleetVolumeCall{
			Operation:   agentv1.FleetVolumeCall_OPERATION_ENDPOINT,
			Environment: ref.Scope, PeerServer: move.Source, Service: ref.Name, ExpectedEndpoint: previousEndpoint,
		})
		if err != nil {
			if previousEndpoint != "" {
				return nil, &FleetCacheReturnError{Target: move.Target, Name: targetName, cause: err}
			}
			return nil, err
		}
		if previousEndpoint != "" && reply.GetEndpoint() != previousEndpoint {
			return nil, &FleetCacheReturnError{Target: move.Target, Name: targetName}
		}
		if reply.GetEndpoint() == "" {
			return nil, fault.New(ErrInvalid, "%s could not reserve a private endpoint for %s. Check its private network or choose a different destination", targetName, ref.Name)
		}
		move.Endpoint = reply.GetEndpoint()
		for i := range edits {
			ed := &edits[i]
			if ed.Ref == ref {
				if svc, ok := ed.Spec.(*spec.Service); ok {
					n := proto.CloneOf(svc)
					n.GetApp().PostgresPrimaryAddress = reply.GetEndpoint()
					ed.Spec = n
				}
			}
		}
		if linked && !restoreCache {
			err = e.db.View(ctx, func(tx *store.Tx) error {
				next, notice, err := RepointServiceLinks(ctx, tx, ref, oldAddress, reply.GetEndpoint(), 0, "", e.decode)
				edits, notes = append(edits, next...), append(notes, notice...)
				return err
			})
			if err != nil {
				return nil, err
			}
		}

	}
	if restoreCache {
		edits = returnFleetCache(returning, edits)
	}

	mounts := make([]string, 0, len(move.Volumes))
	for _, v := range move.Volumes {
		mounts = append(mounts, v.Name)
	}
	for _, volume := range move.Volumes {
		r, err := e.fleetVolume(ctx, move.Source, &agentv1.FleetVolumeCall{
			Operation:   agentv1.FleetVolumeCall_OPERATION_MEASURE,
			Environment: volume.Scope, Volume: volume.Name, PeerServer: target, Service: ref.Name, MountedVolumes: mounts,
		})
		if err != nil {
			return nil, err
		}
		if r.GetDataBytes() < 0 || r.GetDataBytes() > (1<<60)-move.Bytes {
			return nil, fault.New(ErrInvalid, "the measured volume size is too large to plan. Check the volume")
		}
		move.Bytes += r.GetDataBytes()
	}
	if err := e.fleetMoveRoom(ctx, &move); err != nil {
		return nil, err
	}
	rate, err := e.measureFleetRate(ctx, &move)
	if err != nil {
		return nil, err
	}
	archive := move.sourceRoom()
	seconds := archive/rate + 1
	if seconds > int64(fleetFinalBudget/time.Second) {
		return nil, fault.New(ErrInvalid, "the final copy of %s at %s/s would exceed the %s transfer budget while the service is stopped. Reduce the volume or choose a destination with a faster private link", human.Size(move.Bytes), human.Size(rate), human.Duration(fleetFinalBudget))
	}
	// Only the mesh rate is measured. Use conservative local throughput
	// estimates for compression, extraction and disk verification/swap.
	pack := fleetLocalTime(archive, 16<<20)
	unpack := fleetLocalTime(archive, 4<<20)
	importTime := fleetLocalTime(archive, 16<<20)
	if pack > fleetFinalPackLimit || unpack+importTime > fleetImportLimit {
		return nil, fault.New(ErrInvalid, "the estimated local work for %s exceeds the budget while the service is stopped. Reduce the volume before moving", human.Size(move.Bytes))
	}
	size := human.Size(move.Bytes)
	disruption := human.Duration(time.Duration(seconds) * time.Second)
	notes = append(notes, Note{
		Reason: "fleet_move_copy", Ref: ref, Names: []string{size, sourceName, targetName},
		Message: fmt.Sprintf("Copy %s while %s runs on %s. Connections pause during the final copy and health check on %s", size, ref.Name, sourceName, targetName),
	},
		Note{
			Reason: "fleet_move_estimate", Ref: ref,
			Names:   []string{disruption, human.Size(rate), human.Duration(pack), human.Duration(unpack), human.Duration(importTime)},
			Message: fmt.Sprintf("While the service is stopped, allow about %s to pack, %s to transfer at the measured %s/s, %s to unpack and %s to verify and install the files, plus startup and the health check", human.Duration(pack), disruption, human.Size(rate), human.Duration(unpack), human.Duration(importTime)),
		},
		Note{
			Reason: "fleet_move_disk", Ref: ref, Names: []string{targetName, human.Size(move.Bytes * 3), sourceName, human.Size(move.sourceRoom())},
			Message: fmt.Sprintf("%s needs about %s for archives and unpacked files. %s needs about %s to stage its archives", targetName, human.Size(move.Bytes*3), sourceName, human.Size(move.sourceRoom())),
		},
		Note{
			Reason: "fleet_move_return", Ref: ref, Names: []string{sourceName},
			Message: fmt.Sprintf("The old volumes stay on %s for 7 days. Move back copies the latest data before starting there", sourceName),
		})
	return e.Propose(ctx, Proposal{
		Summary: fmt.Sprintf("Move %s to %s", ref.Name, targetName), Actor: by.Actor, Via: by.Via,
		Edits: edits, Notes: notes, FleetMove: &move,
	})
}

func fleetLocalTime(size, rate int64) time.Duration {
	return time.Duration(size/rate+1) * time.Second
}

func (e *Engine) fleetVolume(ctx context.Context, server string, ask *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	a, online := e.agents.Agent(server)
	if !online || a == nil {
		return nil, fault.New(ErrOffline, "a server disconnected. Check both servers in the private network")
	}
	m, ok := a.(interface {
		FleetVolume(context.Context, *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error)
	})
	if !ok {
		return nil, fault.New(ErrInvalid, "both agents need a version that can move volumes. Update the agents and try again")
	}
	res, err := m.FleetVolume(ctx, ask)
	var explained *resource.ServerError
	if errors.As(err, &explained) {
		return nil, &AgentError{Server: explained.Server, Doing: "check or copy the volume", Err: err}
	}
	return res, err
}

func (e *Engine) fleetMoveRoom(ctx context.Context, move *FleetMove) error {
	r, err := e.fleetVolume(ctx, move.Target, &agentv1.FleetVolumeCall{Operation: agentv1.FleetVolumeCall_OPERATION_ROOM, PeerServer: move.Source})
	if err != nil {
		return err
	}
	if move.Bytes > r.GetFreeBytes()/3 {
		return fault.New(ErrInvalid, "the target needs about %s of free disk space. Free space or choose another server", human.Size(move.Bytes*3))
	}
	r, err = e.fleetVolume(ctx, move.Source, &agentv1.FleetVolumeCall{Operation: agentv1.FleetVolumeCall_OPERATION_ROOM, PeerServer: move.Target, SpoolOnly: true})
	if err != nil {
		return err
	}
	if move.sourceRoom() > r.GetFreeBytes() {
		return fault.New(ErrInvalid, "the source needs about %s of free disk space to stage its archives. Free space on the source before moving", human.Size(move.sourceRoom()))
	}
	if move.Endpoint != "" {
		r, err := e.fleetVolume(ctx, move.Target, &agentv1.FleetVolumeCall{
			Operation: agentv1.FleetVolumeCall_OPERATION_ENDPOINT, PeerServer: move.Source,
			Environment: move.Service.Scope, Service: move.Service.Name, ExpectedEndpoint: move.Endpoint,
		})
		if err != nil {
			return err
		}
		if r.GetEndpoint() != move.Endpoint {
			return fault.New(ErrPlanChanged, "the destination could not hold the reviewed private address. Review the move again")
		}
	}
	return nil
}

func (m *FleetMove) sourceRoom() int64 { return m.Bytes + m.Bytes/10 + (1 << 20) }

func (e *Engine) copyFleetVolumes(ctx context.Context, change string, move *FleetMove, final bool) error {
	for _, ref := range move.Volumes {
		if err := e.copyFleetVolume(ctx, change, move, ref, final); err != nil {
			return fmt.Errorf("copying %s: %w", ref.Name, err)
		}
	}
	return nil
}

func (e *Engine) copyFleetVolume(ctx context.Context, change string, move *FleetMove, ref resource.Ref, final bool) error {
	if e.sealer == nil {
		return errors.New("the control plane cannot secure the volume transfer ticket")
	}
	transferID := fleetTransferID(change, ref)
	ticket := e.sealer.Digest(change, fmt.Appendf(nil, "fleet-volume:%s:%s:%s:%t", transferID, move.Source, move.Target, final))
	_, err := e.transferFleetArchive(ctx, move, ref, transferID, ticket, final, false)
	return err
}

func fleetTransferID(change string, ref resource.Ref) string {
	return fmt.Sprintf("%x", sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s", change, ref.Scope, ref.Name)))
}

func (e *Engine) releaseFleetPartials(ctx context.Context, change string, move *FleetMove) {
	for _, ref := range move.Volumes {
		call, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		err := e.closeFleetVolume(call, move.Target, fleetTransferID(change, ref))
		cancel()
		if err != nil {
			e.logger.WarnContext(ctx, "can't remove a staged transfer after rollback", "change", change, "error", err)
		}
	}
}

func (e *Engine) closeFleetVolume(ctx context.Context, server, transfer string) error {
	_, err := e.fleetVolume(ctx, server, &agentv1.FleetVolumeCall{Operation: agentv1.FleetVolumeCall_OPERATION_CLOSE, TransferId: transfer})
	return err
}

func (e *Engine) measureFleetRate(ctx context.Context, move *FleetMove) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	ticket := make([]byte, sha256.Size)
	if _, err := rand.Read(ticket); err != nil {
		return 0, err
	}
	start := time.Now()
	size, err := e.transferFleetArchive(ctx, move, resource.Ref{}, fmt.Sprintf("%x", sha256.Sum256(ticket)), ticket, false, true)
	if err != nil {
		return 0, err
	}
	elapsed := max(time.Since(start), time.Millisecond)
	return min(16<<20, max(1, int64(float64(size)/elapsed.Seconds()))), nil
}

func (e *Engine) callFleetVolume(ctx context.Context, server string, ask *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	out, err := e.fleetVolume(ctx, server, ask)
	if !fleetStreamLost(err) {
		return out, err
	}
	retry, cancel := context.WithTimeout(ctx, fleetReconnectLimit)
	defer cancel()
	for delay := 250 * time.Millisecond; ; delay = min(2*delay, 5*time.Second) {
		if err := waitFleetVolume(retry, delay); err != nil {
			return nil, fmt.Errorf("waiting for the data move's agent: %w", err)
		}
		out, err = e.fleetVolume(retry, server, ask)
		if !fleetStreamLost(err) {
			return out, err
		}
	}
}

func fleetStreamLost(err error) bool {
	return errors.Is(err, ErrOffline) || errors.Is(err, resource.ErrNotConnected) || errors.Is(err, resource.ErrLost)
}

func waitFleetVolume(ctx context.Context, delay time.Duration) error {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func (e *Engine) pollFleetVolume(ctx context.Context, server string, ask *agentv1.FleetVolumeCall) (*agentv1.FleetVolumeResult, error) {
	for {
		r, err := e.callFleetVolume(ctx, server, ask)
		if err != nil || !r.GetPreparing() {
			return r, err
		}
		if err := waitFleetVolume(ctx, 500*time.Millisecond); err != nil {
			return nil, err
		}
	}
}

func (e *Engine) transferFleetArchive(ctx context.Context, move *FleetMove, ref resource.Ref, transferID string, ticket []byte, final, sample bool) (int64, error) {
	// Close also covers an operation whose result could not reach the control plane.
	closeOn := func(server string) {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		_ = e.closeFleetVolume(cleanup, server, transferID)
	}
	defer closeOn(move.Source)
	publish := &agentv1.FleetVolumeCall{
		Operation:  agentv1.FleetVolumeCall_OPERATION_PUBLISH,
		TransferId: transferID, Ticket: ticket, Environment: ref.Scope, Volume: ref.Name, PeerServer: move.Target, FinalCopy: final, MeasureLink: sample,
	}
	packCtx := ctx
	if final {
		var cancel context.CancelFunc
		packCtx, cancel = context.WithTimeout(ctx, fleetFinalPackLimit+fleetReconnectLimit)
		defer cancel()
	}
	p, err := e.pollFleetVolume(packCtx, move.Source, publish)
	if err != nil {
		return 0, err
	}
	transferCtx := ctx
	if final {
		var cancel context.CancelFunc
		transferCtx, cancel = context.WithTimeout(ctx, fleetFinalBudget+fleetReconnectLimit)
		defer cancel()
	}
	req := &agentv1.FleetVolumeCall{
		Operation: agentv1.FleetVolumeCall_OPERATION_RECEIVE, TransferId: transferID, Ticket: ticket,
		Environment: ref.Scope, Volume: ref.Name, PeerServer: move.Source, ArchiveBytes: p.GetArchiveBytes(), DataBytes: p.GetDataBytes(), Checksum: p.GetChecksum(), FinalCopy: final, MeasureLink: sample, ChunkBytes: 32 << 20,
	}
	var offset int64
	for {
		received, err := e.callFleetVolume(transferCtx, move.Target, req)
		if err != nil {
			return 0, err
		}
		if bytes.Equal(received.GetChecksum(), req.GetChecksum()) {
			break
		}
		if received.GetOffset() <= offset || received.GetOffset() >= p.GetArchiveBytes() {
			return 0, errors.New("the target did not advance or verify the volume copy. Check the transfer and review again")
		}
		offset = received.GetOffset()
		still, err := e.pollFleetVolume(transferCtx, move.Source, publish)
		if err != nil {
			return 0, err
		}
		if still.GetArchiveBytes() != p.GetArchiveBytes() || !bytes.Equal(still.GetChecksum(), p.GetChecksum()) {
			return 0, errors.New("the archive changed while copying. Review the move again")
		}
	}
	if final {
		defer closeOn(move.Target)
		req.Operation = agentv1.FleetVolumeCall_OPERATION_IMPORT
		importCtx, cancel := context.WithTimeout(ctx, fleetImportLimit+fleetReconnectLimit)
		defer cancel()
		imported, err := e.pollFleetVolume(importCtx, move.Target, req)
		if err != nil {
			return 0, err
		}
		if !bytes.Equal(imported.GetChecksum(), req.GetChecksum()) {
			return 0, errors.New("the target did not confirm the imported volume. Check the transfer and review again")
		}
	}
	return p.GetArchiveBytes(), nil
}

func fleetMoveOrder(m *FleetMove, rollback bool, server string, step *resource.Step) int {
	switch {
	case rollback && server == m.Target && step.Ref == m.Service && step.Action == resource.ActionDelete:
		return 0
	case rollback && server == m.Target && slices.Contains(m.CacheUsers, step.Ref):
		return 1
	case rollback && len(m.CacheUsers) != 0 && server == m.Source && step.Ref == m.Service:
		return 2
	case rollback:
		return 3
	case server == m.Target && (step.Ref.Kind == volumeKind || step.Ref.Kind == "network") && step.Action == resource.ActionCreate:
		return 0
	case server == m.Source && step.Ref == m.Service && step.Action == resource.ActionDelete:
		return 1
	case server == m.Target && step.Ref == m.Service:
		return 2
	case server == m.Target && slices.Contains(m.CacheUsers, step.Ref):
		return 3
	case server == m.Source && slices.Contains(m.CacheUsers, step.Ref):
		return 5
	case server == m.Source && step.Ref.Kind == volumeKind:
		return 6
	default:
		return 4
	}
}

func (e *Engine) validateFleetMoveSteps(ctx context.Context, p *Plan) error {
	m := p.FleetMove
	if m == nil {
		return nil
	}
	if !m.ReturnUntil.IsZero() && !e.now().Before(m.ReturnUntil) {
		return fault.New(ErrCantUndo, "the retained volumes expired. Review a new move to copy the current data")
	}
	for i := range m.CacheReaders {
		reader := &m.CacheReaders[i]
		if _, err := e.cacheReaderAgent(ctx, reader.Server); err != nil {
			return err
		}
	}
	before, after := p.step(m.Source, m.Service), p.step(m.Target, m.Service)
	if before == nil || before.Action != resource.ActionDelete || after == nil || after.Action != resource.ActionCreate {
		return fault.New(ErrInvalid, "the source and target containers do not match the move. Check both deployments and review again")
	}
	for _, ref := range m.Volumes {
		source, target := p.step(m.Source, ref), p.step(m.Target, ref)
		if source == nil || source.Action != resource.ActionDelete || target == nil || target.Action != resource.ActionCreate {
			return fault.New(ErrInvalid, "%s has unexpected storage on one of the servers. Check the volume and review the move again", ref.Name)
		}
	}
	return nil
}

func moveForRollback(p *planRead) *planRead {
	m := fleetMoveIn(p)
	if m == nil {
		return nil
	}
	return &planRead{plan: &Plan{FleetMove: m}}
}

func fleetCutover(m *FleetMove, p *Progress) bool {
	if m == nil || p == nil {
		return false
	}
	if len(m.CacheUsers) != 0 {
		return p.FleetCacheCutover
	}
	return slices.ContainsFunc(p.Steps, func(step StepProgress) bool {
		return step.Ref == m.Service && step.Server == m.Target && step.Action == resource.ActionCreate && step.State == StepDone
	})
}

func (e *Engine) recordMoveCleanup(ctx context.Context, c store.Change, m *FleetMove, pending, failures map[string]string) error {
	server := ""
	for _, candidate := range slices.Sorted(maps.Keys(pending)) {
		if server == "" {
			server = candidate
		}
		if _, online := e.agents.Agent(candidate); online {
			server = candidate
			break
		}
	}
	condition := spec.AlertRule_CONDITION_SERVER_UNREACHABLE
	variant := "fleet_move_cleanup"
	detail := fmt.Sprintf("%s is healthy on its destination. Cleanup waits for %s to reconnect.", m.Service.Name, pending[server])
	var why string
	if _, online := e.agents.Agent(server); online {
		condition = spec.AlertRule_CONDITION_CHANGE_FAILED
		variant = "fleet_move_cleanup_retry"
		why = cmp.Or(failures[server], "the cleanup step could not continue")
		detail = fmt.Sprintf("%s is healthy on its destination. Cleanup on %s failed: %s. Retry cleanup from the alert.", m.Service.Name, pending[server], why)
	}
	facts, err := json.Marshal(map[string]string{"variant": variant, "server": pending[server], "where": why})
	if err != nil {
		return err
	}
	return e.db.Update(ctx, func(tx *store.Tx) error {
		a := store.Alert{
			ID: id.New(id.Alert), RuleID: store.FleetMoveAlertRule, RuleName: "Fleet move cleanup", Thing: c.ID,
			Condition: int32(condition), Severity: int32(spec.AlertRule_SEVERITY_WARNING),
			SubjectID: c.ID, SubjectName: m.Service.Name, ServerID: server, Title: "Service moved, cleanup pending",
			Detail: detail, Path: "/changes/" + c.ID, Facts: string(facts), OpenedAt: e.now(),
		}
		open, err := tx.OpenAlerts(ctx)
		if err != nil {
			return err
		}
		for i := range open {
			if open[i].RuleID == a.RuleID && open[i].Thing == c.ID {
				if old := open[i]; old.Condition == a.Condition && old.ServerID == a.ServerID && old.SubjectID == a.SubjectID && old.Detail == a.Detail && old.Facts == a.Facts {
					return nil
				}
				a.ID = open[i].ID
				return tx.UpdateAlertDetails(ctx, a)
			}
		}
		return tx.OpenAlert(ctx, a)
	})
}

func (e *Engine) fleetCleanupPending(ctx context.Context, change string) (bool, error) {
	var c store.Change
	err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		c, err = tx.GetChange(ctx, change)
		return err
	})
	if err != nil || c.State != store.ChangeApplying || IsRollback(c) {
		return false, err
	}
	move := fleetMoveIn(readPlan(c))
	if move == nil {
		return false, nil
	}
	p, err := decodeProgress(c.Progress)
	return err == nil && fleetCutover(move, &p), err
}

// RetryFleetMoveCleanup asks the engine to finish an already healthy move.
func (e *Engine) RetryFleetMoveCleanup(ctx context.Context, change string) error {
	if !installAdmin(ctx) {
		return fault.New(ErrNeedsRole, "only an install admin can retry fleet move cleanup")
	}
	pending, err := e.fleetCleanupPending(ctx, change)
	if err != nil {
		return err
	}
	if !pending {
		return fault.New(ErrInvalid, "this change has no pending fleet move cleanup")
	}
	if !e.enter() {
		return ErrInterrupted
	}
	go func() {
		defer e.exit()
		if err := e.resumeChanges(context.WithoutCancel(ctx), []string{change}, false); err != nil {
			e.logger.Warn("can't retry fleet move cleanup", "change", change, "error", err)
		}
	}()
	return nil
}

// scheduleFleetCleanup retries an applying move without waking unrelated changes.
func (e *Engine) scheduleFleetCleanup(change string) {
	e.scheduleApplyingRetry(change, e.retryFleetCleanup)
}

func (e *Engine) scheduleApplyingRetry(change string, retry func(context.Context, string) bool) {
	e.pmu.Lock()
	if e.cleanupRetry == nil {
		e.cleanupRetry = make(map[string]bool)
	}
	if e.cleanupRetry[change] {
		e.pmu.Unlock()
		return
	}
	e.cleanupRetry[change] = true
	e.pmu.Unlock()
	go func() {
		defer func() {
			e.pmu.Lock()
			delete(e.cleanupRetry, change)
			e.pmu.Unlock()
		}()
		for delay := 2 * time.Second; ; delay = min(2*delay, time.Minute) {
			timer := time.NewTimer(delay)
			select {
			case <-e.halted.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			if !e.enter() {
				return
			}
			keep := retry(e.halted, change)
			e.exit()
			if !keep {
				return
			}
		}
	}()
}

func (e *Engine) retryFleetCleanup(ctx context.Context, change string) bool {
	pending, err := e.fleetCleanupPending(ctx, change)
	if err == nil && !pending {
		return false
	}
	if err == nil {
		err = e.resumeChanges(ctx, []string{change}, false)
	}
	if err != nil && ctx.Err() == nil {
		e.logger.WarnContext(ctx, "can't retry fleet move cleanup", "change", change, "error", err)
	}
	return true
}

func resolveFleetAlerts(ctx context.Context, tx *store.Tx, rule, thing string, now time.Time) error {
	open, err := tx.OpenAlerts(ctx)
	if err != nil {
		return err
	}
	for i := range open {
		if open[i].RuleID == rule && open[i].Thing == thing {
			if err := tx.ResolveAlert(ctx, open[i].ID, now, "recovered", false); err != nil {
				return err
			}
		}
	}
	return nil
}

// HasFleetMove reports whether apply needs the reviewed fingerprint.
func (p *Plan) HasFleetMove() bool { return p != nil && p.FleetMove != nil }

// FleetMoveStatus reports whether the service can offer Move and its current
// return change. The full planner rechecks the layout, storage and peer path.
func (e *Engine) FleetMoveStatus(ctx context.Context, serviceID string) (bool, string, time.Time, error) {
	var eligible bool
	var back string
	var until time.Time
	err := e.db.View(ctx, func(tx *store.Tx) error {
		r, err := tx.GetResourceByID(ctx, serviceID)
		if err != nil {
			return err
		}
		decoded, err := e.decode(ctx, tx, store.InRevision(serviceID, r.Kind, r.Revision), r.Spec)
		if err != nil {
			return err
		}
		svc, _ := decoded.(*spec.Service)
		placed, err := tx.Placement(ctx, serviceID, r.Revision)
		if err != nil {
			return err
		}
		eligible = len(placed) == 1 && svc.GetBuild() == nil && svc.GetRuntime() == nil &&
			slices.ContainsFunc(svc.GetApp().GetMounts(), func(m *spec.Mount) bool { return m.GetVolume() != "" }) &&
			!slices.ContainsFunc(svc.GetApp().GetMounts(), func(m *spec.Mount) bool { return m.GetHostPath() != "" })
		if !eligible {
			return nil
		}
		for before := 0; ; {
			page, err := tx.PageRevisions(ctx, serviceID, before, 32)
			if err != nil {
				return err
			}
			if len(page) == 0 {
				return nil
			}
			for i := range page {
				previous := &page[i]
				if e.now().Sub(previous.CreatedAt) > fleetRetention {
					return nil
				}
				c, err := tx.GetChange(ctx, previous.ChangeID)
				if err != nil {
					return err
				}
				m := fleetMoveIn(readPlan(c))
				if m == nil || IsRollback(c) || c.State != store.ChangeApplied {
					continue
				}
				if m.Target == placed[0] && e.withinUndoWindow(c) == nil {
					back, until = c.ID, c.AppliedAt.Add(fleetRetention)
				}
				return nil
			}
			before = page[len(page)-1].Revision
		}
	})
	return eligible, back, until, err
}

func carryFleetMoveAccounts(items []item, move *FleetMove, reverse bool) {
	if move == nil {
		return
	}
	source := move.Source
	if reverse {
		source = move.Target
	}
	for i := range items {
		it := &items[i]
		if slices.Contains(move.Carried, it.ref) {
			it.replicaRetired, it.replicaCarried = source, true
		}
	}
}
