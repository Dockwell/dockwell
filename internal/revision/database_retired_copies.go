// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/pgreplica"
	"github.com/dockwell/dockwell/internal/resource/volume"
	"github.com/dockwell/dockwell/internal/store"
)

// DatabaseRetiredCopy reads the record for a volume. For a promotion from before
// the inventory existed, use its committed placement and the old Docker name.
func DatabaseRetiredCopy(ctx context.Context, tx *store.Tx, row store.Resource, decode func(context.Context, *store.Tx, store.SpecAt, []byte) (proto.Message, error)) (store.DatabaseRetiredCopy, error) {
	retired, err := tx.DatabaseRetiredCopy(ctx, row.ID)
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
			promotion, err := tx.GetRevision(ctx, placement.ID, placement.Revision)
			if err != nil {
				return retired, err
			}
			deletions, err := tx.DeletionsOf(ctx, row.ID)
			if err != nil {
				return retired, err
			}
			if slices.ContainsFunc(deletions, func(d store.Deletion) bool { return !d.CreatedAt.Before(promotion.CreatedAt) }) {
				continue
			}
			return retiredDatabaseCopy(ctx, tx, row.ID, rep)
		}
	}
	return retired, store.ErrNotFound
}

func retiredDatabaseCopy(ctx context.Context, tx *store.Tx, volumeID string, rep *spec.PostgresReplica) (store.DatabaseRetiredCopy, error) {
	retired := store.DatabaseRetiredCopy{
		VolumeID: volumeID, DatabaseID: rep.GetDatabaseId(), ServerID: rep.GetPrimaryServer(), Slot: rep.GetSlot(),
	}
	server, err := tx.GetServer(ctx, retired.ServerID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return retired, err
	}
	retired.ServerName = server.Name
	return retired, nil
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

func keepPromotedDatabaseCopies(ctx context.Context, tx *store.RevisionTx, items []item, rollback bool) error {
	for i := range items {
		it := &items[i]
		if !rollback && it.ref.Kind == volume.Kind && it.base > 0 && it.current == nil && it.spec != nil {
			if err := tx.ForgetDatabaseRetiredCopy(ctx, it.id); err != nil {
				return err
			}
		}
		rep, _ := it.spec.(*spec.PostgresReplica)
		prior, _ := it.current.(*spec.PostgresReplica)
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
