// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/cloud"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/store"
)

// DatabaseRetiredCopy reads the record for a volume. For a promotion from before
// the inventory existed, use its committed placement and the old Docker name.
func DatabaseRetiredCopy(ctx context.Context, tx *store.Tx, row store.Resource, decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error)) (store.DatabaseRetiredCopy, error) {
	retired, err := tx.DatabaseRetiredCopy(ctx, row.ID)
	if err == nil && retired.Destroyed {
		return store.DatabaseRetiredCopy{}, store.ErrNotFound
	}
	if !errors.Is(err, store.ErrNotFound) {
		return retired, err
	}
	placements, err := tx.ListResources(ctx, row.Scope, string(pgreplica.Kind))
	if err != nil {
		return retired, err
	}
	target := volume.TargetOf(resource.Ref{Kind: volume.Kind, Scope: row.Scope, Name: row.Name})
	servers, err := tx.Placement(ctx, row.ID, row.Revision)
	if err != nil {
		return retired, err
	}
	for _, placement := range placements {
		value, err := decode(ctx, tx, store.InRevision(placement.ID, placement.Kind, placement.Revision), placement.Spec)
		if err != nil {
			return retired, err
		}
		rep, _ := value.(*spec.PostgresReplica)
		if rep.GetPromoted() && rep.GetPrimaryVolume() == target.Name && slices.Contains(servers, rep.GetPrimaryServer()) {
			// A volume with a reused resource ID can carry different data now.
			promotion, err := databasePromotionTime(ctx, tx, placement, decode)
			if err != nil {
				return retired, err
			}
			deletions, err := tx.DeletionsOf(ctx, row.ID)
			if err != nil {
				return retired, err
			}
			if slices.ContainsFunc(deletions, func(d store.Deletion) bool { return !d.CreatedAt.Before(promotion) }) {
				continue
			}
			return retiredDatabaseCopy(ctx, tx, row.ID, rep)
		}
	}
	return retired, store.ErrNotFound
}

func databasePromotionTime(ctx context.Context, tx *store.Tx, row store.Resource, decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error)) (time.Time, error) {
	latest, err := tx.GetRevision(ctx, row.ID, row.Revision)
	if err != nil {
		return time.Time{}, err
	}
	at := latest.CreatedAt
	for number := row.Revision - 1; number > 0; number-- {
		previous, err := tx.GetRevision(ctx, row.ID, number)
		if err != nil {
			return time.Time{}, err
		}
		if previous.Spec == nil {
			break
		}
		value, err := decode(ctx, tx, store.InRevision(row.ID, row.Kind, number), previous.Spec)
		if err != nil {
			return time.Time{}, err
		}
		rep, _ := value.(*spec.PostgresReplica)
		if !rep.GetPromoted() {
			break
		}
		at = previous.CreatedAt
	}
	return at, nil
}

func retiredDatabaseCopy(ctx context.Context, tx *store.Tx, volumeID string, rep *spec.PostgresReplica) (store.DatabaseRetiredCopy, error) {
	retired := store.DatabaseRetiredCopy{
		VolumeID: volumeID, DatabaseID: rep.GetDatabaseId(), ServerID: rep.GetPrimaryServer(), Slot: rep.GetSlot(),
		DatabaseName: rep.GetService(), Image: rep.GetImage(), VolumeCreated: rep.GetPrimaryVolumeCreated(),
	}
	server, err := tx.GetServer(ctx, retired.ServerID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return retired, err
	}
	retired.ServerName = server.Name
	return retired, nil
}

const retiredCopyBackfill = "database.retired-copies.backfilled"

// BackfillDatabaseRetiredCopies records data left by earlier promotions before
// any new revision can remove the replica rows that identify it.
func (e *Engine) BackfillDatabaseRetiredCopies(ctx context.Context) error {
	return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		if _, err := tx.GetSetting(ctx, retiredCopyBackfill); !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rows, err := tx.ListKind(ctx, string(pgreplica.Kind))
		if err != nil {
			return err
		}
		for _, row := range rows {
			value, err := e.decode(ctx, tx.Tx, store.InRevision(row.ID, row.Kind, row.Revision), row.Spec)
			if err != nil {
				return err
			}
			rep, _ := value.(*spec.PostgresReplica)
			if !rep.GetPromoted() {
				continue
			}
			if err := e.keepExistingDatabaseCopy(ctx, tx, row.Scope, rep); err != nil {
				return err
			}
		}
		return tx.PutSetting(ctx, retiredCopyBackfill, []byte("1"))
	})
}

func (e *Engine) keepExistingDatabaseCopy(ctx context.Context, tx *store.RevisionTx, scope string, rep *spec.PostgresReplica) error {
	row, err := DatabasePrimaryVolume(ctx, tx.Tx, scope, rep.GetPrimaryVolume())
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	retired, err := DatabaseRetiredCopy(ctx, tx.Tx, row, e.decode)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return tx.KeepDatabaseRetiredCopy(ctx, retired)
}

// DatabasePrimaryVolume finds a managed placement by its Docker volume name.
func DatabasePrimaryVolume(ctx context.Context, tx *store.Tx, scope, dockerName string) (store.Resource, error) {
	volumes, err := tx.ListResources(ctx, scope, string(volume.Kind))
	if err != nil {
		return store.Resource{}, err
	}
	for _, row := range volumes {
		if volume.TargetOf(resource.Ref{Kind: volume.Kind, Scope: row.Scope, Name: row.Name}).Name == dockerName {
			return row, nil
		}
	}
	return store.Resource{}, store.ErrNotFound
}

func (e *Engine) keepPromotedDatabaseCopies(ctx context.Context, tx *store.RevisionTx, items []item, rollback bool) error {
	for i := range items {
		it := &items[i]
		if !rollback && it.ref.Kind == volume.Kind && it.base > 0 && it.current == nil && it.spec != nil {
			if err := tx.ForgetDatabaseRetiredCopy(ctx, it.id); err != nil {
				return err
			}
		}
		rep, _ := it.spec.(*spec.PostgresReplica)
		prior, _ := it.current.(*spec.PostgresReplica)
		if prior.GetPromoted() && it.spec == nil {
			if err := e.keepExistingDatabaseCopy(ctx, tx, it.ref.Scope, prior); err != nil {
				return err
			}
		}
		if !rep.GetPromoted() || prior == nil || prior.GetPromoted() || rep.GetPrimaryVolume() == "" {
			continue
		}
		v, err := DatabasePrimaryVolume(ctx, tx.Tx, it.ref.Scope, rep.GetPrimaryVolume())
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		retired, err := retiredDatabaseCopy(ctx, tx.Tx, v.ID, rep)
		if err != nil {
			return err
		}
		if err := tx.KeepDatabaseRetiredCopy(ctx, retired); err != nil {
			return err
		}
	}
	return nil
}

const (
	retiredCopyDelete      = "database_retired_copy_delete"
	retiredCopyCloudDelete = "database_retired_copy_cloud_delete"
)

// DeletesDatabaseRetiredCopy says the reviewed plan destroys a former primary's data.
func (p *Plan) DeletesDatabaseRetiredCopy() bool {
	return slices.ContainsFunc(p.Notes, func(n Note) bool { return n.Reason == retiredCopyDelete || n.Reason == retiredCopyCloudDelete })
}

// RecordCloudServerDeletion commits the provider receipt with the state of the
// disks it destroyed. A retry after a crash can still use the provider asset
// to look up the server until this transaction commits.
func (e *Engine) RecordCloudServerDeletion(ctx context.Context, changeID, serverID string, receipt func(*store.Tx) error) error {
	return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		volumes, err := tx.DatabaseRetiredCopiesOnServer(ctx, serverID)
		if err != nil {
			return err
		}
		for _, volumeID := range volumes {
			row, err := tx.GetResourceByID(ctx, volumeID)
			if errors.Is(err, store.ErrNotFound) || err == nil && row.Spec == nil {
				continue
			}
			if err != nil {
				return err
			}
			servers, err := tx.Placement(ctx, row.ID, row.Revision)
			if err != nil {
				return err
			}
			// The server removal already took its placement out. If the same
			// volume name is used on another server, only the old copy is gone.
			if slices.ContainsFunc(servers, func(server string) bool { return server != serverID }) {
				continue
			}
			// A retired volume's deletion: no route or service.
			if _, err := writeRevision(ctx, keepsServing(tx), store.NewRevision{
				Kind: row.Kind, Scope: row.Scope, Name: row.Name, ID: row.ID, Number: row.Revision + 1,
				Change: changeID, At: e.now(),
			}, false, nil, e.now()); err != nil {
				return err
			}
		}
		if err := tx.DestroyDatabaseRetiredCopies(ctx, serverID); err != nil {
			return err
		}
		return receipt(tx.Tx)
	})
}

// retiredCopyNoteNames leaves live export advice out of the destructive approval.
func retiredCopyNoteNames(note *Note) []string {
	if note.Reason == retiredCopyCloudDelete {
		return note.Names[:min(2, len(note.Names))]
	}
	return note.Names
}

func (e *Engine) retiredCopyDeleteNotes(ctx context.Context, tx *store.Tx, items []item, removal *Removal) ([]Note, error) {
	var notes []Note
	cloudServers := map[string]bool{}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != cloud.ServerKind || it.spec != nil {
			continue
		}
		asset, err := tx.CloudAsset(ctx, it.id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if asset.ServerID == "" || cloudServers[asset.ServerID] {
			continue
		}
		cloudServers[asset.ServerID] = true
		volumes, err := tx.DatabaseRetiredCopiesOnServer(ctx, asset.ServerID)
		if err != nil {
			return nil, err
		}
		for _, volumeID := range volumes {
			row, err := tx.GetResourceByID(ctx, volumeID)
			if err != nil {
				return nil, err
			}
			retired, err := tx.DatabaseRetiredCopy(ctx, volumeID)
			if err != nil {
				return nil, err
			}
			server := cmp.Or(retired.ServerName, asset.Name)
			database := cmp.Or(retired.DatabaseName, retired.DatabaseID)
			note := Note{
				Reason: retiredCopyCloudDelete, Ref: resource.Ref{Kind: volume.Kind, Scope: row.Scope, Name: row.Name}, Names: []string{database, server},
				Message: fmt.Sprintf("Deleting %s at Hetzner destroys %s, the old primary's copy of %s. It may contain writes missing from the new primary.", server, row.Name, database),
			}
			fenced, err := retiredCopyFenced(ctx, tx, retired)
			if err != nil {
				return nil, err
			}
			agent, online := e.agents.Agent(asset.ServerID)
			exporter, capable := agent.(interface{ RetiredDatabaseExport() bool })
			if online && capable && exporter.RetiredDatabaseExport() && fenced && retired.HasExportIdentity() && removal != nil && !removal.Compromised {
				note.Names = append(note.Names, "export")
				note.Message += " Export it off the server first or keep the server."
			} else {
				note.Message += " Keep the server to preserve the data."
			}
			notes = append(notes, note)
		}
	}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != volume.Kind || it.current == nil || (it.spec != nil && len(it.placed) == 0) {
			continue
		}
		if it.spec != nil && !slices.ContainsFunc(it.placed, func(s string) bool { return !slices.Contains(it.servers, s) }) {
			continue
		}
		row := store.Resource{ID: it.id, Scope: it.ref.Scope, Name: it.ref.Name, Revision: it.base}
		retired, err := DatabaseRetiredCopy(ctx, tx, row, e.decode)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if cloudServers[retired.ServerID] || it.spec != nil && slices.Contains(it.servers, retired.ServerID) {
			continue
		}
		server := cmp.Or(retired.ServerName, retired.ServerID)
		database := cmp.Or(retired.DatabaseName, retired.DatabaseID)
		note := Note{Ref: it.ref, Names: []string{database, server}, Reason: retiredCopyDelete}
		if removal != nil && removal.Server == retired.ServerID && it.forget && it.spec != nil {
			continue
		}
		if slices.Contains(it.placed, retired.ServerID) {
			fenced, err := retiredCopyFenced(ctx, tx, retired)
			if err != nil {
				return nil, err
			}
			if !fenced {
				verb := "deleting"
				if it.spec != nil {
					verb = "moving"
				}
				return nil, fault.New(ErrInvalid, "Dockwell hasn't confirmed that the old primary is stopped on %s. Reconnect it before %s %s, or remove the server from the fleet to keep the data on its disk", server, verb, it.ref.Name)
			}
		}
		note.Message = fmt.Sprintf("Deletes %s, the old primary's copy of %s on %s. It may contain writes missing from the new primary. Export it first or keep the copy.", it.ref.Name, database, server)
		notes = append(notes, note)
	}
	return notes, nil
}

func retiredCopyFenced(ctx context.Context, tx *store.Tx, retired store.DatabaseRetiredCopy) (bool, error) {
	receipt, err := tx.GetSetting(ctx, store.DatabaseReplicaFenceKey(retired.DatabaseID, retired.Slot))
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	return string(receipt) == "fenced", err
}

func (e *Engine) keepDatabaseCopiesOnRemoval(ctx context.Context, tx *store.RevisionTx, items []item, removal *Removal) error {
	if removal == nil {
		return nil
	}
	for i := range items {
		it := &items[i]
		if it.ref.Kind != volume.Kind || !slices.Contains(it.placed, removal.Server) {
			continue
		}
		row := store.Resource{ID: it.id, Scope: it.ref.Scope, Name: it.ref.Name, Revision: it.base}
		retired, err := DatabaseRetiredCopy(ctx, tx.Tx, row, e.decode)
		if errors.Is(err, store.ErrNotFound) || err == nil && retired.ServerID != removal.Server {
			continue
		}
		if err != nil {
			return err
		}
		if !it.forget || it.spec == nil || slices.ContainsFunc(it.servers, func(s string) bool { return !slices.Contains(it.placed, s) }) {
			return fault.New(ErrPlanChanged, "%s now holds a stopped database copy. Review the server removal again", it.ref.Name)
		}
		if err := tx.KeepDatabaseRetiredCopy(ctx, retired); err != nil {
			return err
		}
	}
	return nil
}
