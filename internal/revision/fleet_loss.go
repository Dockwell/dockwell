// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"

	spec "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/scheduler"
	"github.com/dockwell/dockwell/internal/store"
)

// placeAway is the scheduler operation used for a drain and a loss preview.
func (e *Engine) placeAway(ctx context.Context, tx *store.Tx, it item, leaving []string) (scheduler.Result, error) {
	ask, fleet, err := e.askFor(ctx, tx, it, leaving)
	if err != nil {
		return scheduler.Result{}, err
	}
	return scheduler.Place(ask, fleet)
}

// LossCandidate describes where a service can place a replacement replica
// once the source is known to be unable to run it.
type LossCandidate struct {
	Name, ID, Stays string
	Pinned          bool
	Targets         []scheduler.Choice
}

// PreviewFleetLoss reads candidate placements and changes no desired state.
// A loss of connectivity alone does not establish a fence.
func (e *Engine) PreviewFleetLoss(ctx context.Context, server string) ([]LossCandidate, error) {
	var out []LossCandidate
	e.warmPlaced(ctx, []string{server})
	err := e.db.View(ctx, func(tx *store.Tx) error {
		fleet, err := tx.ListServers(ctx)
		if err != nil || len(fleet) < 2 {
			return err
		}
		if _, err := fleetServer(ctx, tx, server); err != nil {
			return err
		}
		list, err := tx.ListPlaced(ctx, server)
		if err != nil {
			return err
		}
		for _, r := range list {
			if r.Kind != string(serviceKind) {
				continue
			}
			it, err := e.load(ctx, tx, resource.Ref{Kind: serviceKind, Scope: r.Scope, Name: r.Name})
			if err != nil {
				return err
			}
			svc, _ := it.current.(*spec.Service)
			if svc == nil {
				continue
			}
			row := LossCandidate{ID: it.id, Name: r.Name}
			if why, _ := e.stateful(ctx, it.ref, svc, it.placed, false); why != "" {
				row.Stays = why
			} else if svc.GetPlacement() == nil {
				row.Pinned = true
			} else {
				result, err := e.placeAway(ctx, tx, it, []string{server})
				var refusal *scheduler.Refusal
				switch {
				case errors.As(err, &refusal):
					row.Stays = refusal.Message
				case err != nil:
					return err
				default:
					row.Targets = result.Add
				}
			}
			out = append(out, row)
		}
		return nil
	})
	return out, err
}
