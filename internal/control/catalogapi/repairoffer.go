// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"google.golang.org/protobuf/proto"

	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const settingPinRepair = "catalog.pin-repair-1101"

type pinRepairCheck struct {
	Revision int
	Kept     bool      `json:",omitempty"`
	RetryAt  time.Time `json:",omitzero"`
}

func pinRepairKey(project string) string { return settingPinRepair + "/" + project }

func readPinRepairCheck(ctx context.Context, tx *store.Tx, key string) (pinRepairCheck, error) {
	var checked pinRepairCheck
	b, err := tx.GetSetting(ctx, key+"/check")
	if errors.Is(err, store.ErrNotFound) {
		return checked, nil
	}
	if err != nil {
		return checked, err
	}
	err = json.Unmarshal(b, &checked)
	return checked, err
}

func writePinRepairCheck(ctx context.Context, tx *store.Tx, key string, checked pinRepairCheck) error {
	b, err := json.Marshal(checked)
	if err != nil {
		return err
	}
	return tx.PutSetting(ctx, key+"/check", b)
}

func savePinRepairCheck(ctx context.Context, tx *store.Tx, p store.Resource, checked pinRepairCheck) error {
	live, err := tx.GetResourceByID(ctx, p.ID)
	if err != nil || live.Revision != p.Revision {
		return err
	}
	return writePinRepairCheck(ctx, tx, pinRepairKey(p.ID), checked)
}

type pinRepairOffer struct {
	change string
	state  string
	base   int
	origin *revision.CatalogOrigin
}

func readPinRepairOffer(ctx context.Context, tx *store.Tx, key string) (pinRepairOffer, error) {
	var offer pinRepairOffer
	id, err := tx.GetSetting(ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		return offer, nil
	}
	if err != nil {
		return offer, err
	}
	offer.change = string(id)
	c, err := tx.GetChange(ctx, offer.change)
	if errors.Is(err, store.ErrNotFound) {
		return offer, nil // retire a plan that no longer exists
	}
	if err != nil {
		return offer, err
	}
	offer.state = c.State
	if len(c.Items) == 1 {
		offer.base = c.Items[0].BaseRevision
	}
	if c.State == store.ChangePlanned {
		plan, err := revision.DecodePlan(c.Plan)
		if err != nil {
			return offer, err
		}
		offer.origin = plan.CatalogOrigin
	}
	return offer, nil
}

func (o pinRepairOffer) current(ctx context.Context, tx *store.Tx, base int) (bool, error) {
	if o.state != store.ChangePlanned || o.base != base || o.origin == nil {
		return false, nil
	}
	err := o.origin.Check(ctx, tx)
	if errors.Is(err, revision.ErrStale) {
		return false, nil
	}
	return err == nil, err
}

// pinRepairNotice reads only the saved decision and the live plan. An app page
// never walks history, and stops offering a plan as soon as it becomes stale.
func pinRepairNotice(ctx context.Context, tx *store.Tx, project string) (*string, error) {
	key := pinRepairKey(project)
	offer, err := readPinRepairOffer(ctx, tx, key)
	if err != nil {
		return nil, err
	}
	checked, err := readPinRepairCheck(ctx, tx, key)
	if err != nil || (offer.state != store.ChangePlanned && !checked.Kept) {
		return nil, err
	}
	p, err := tx.GetResourceByID(ctx, project)
	if err != nil {
		return nil, err
	}
	current, err := offer.current(ctx, tx, p.Revision)
	if err != nil {
		return nil, err
	}
	if current {
		return proto.String(offer.change), nil
	}
	if checked.Kept && checked.Revision == p.Revision {
		return proto.String(""), nil
	}
	return nil, nil
}

// checkPinRepair retires a discarded or stale offer at startup. A discard of a
// current plan is the person's decision for that revision. A stale plan needs
// a new decision based on the current revision and source.
func (f *Follower) checkPinRepair(ctx context.Context, p store.Resource) (bool, error) {
	key := pinRepairKey(p.ID)
	var checked pinRepairCheck
	var offer pinRepairOffer
	var current bool
	err := f.h.db.View(ctx, func(tx *store.Tx) (err error) {
		if offer, err = readPinRepairOffer(ctx, tx, key); err != nil {
			return err
		}
		if offer.change != "" {
			live, err := tx.GetResourceByID(ctx, p.ID)
			if err != nil {
				return err
			}
			if live.Revision != p.Revision {
				current = true // leave any offer for the newer revision to its own scan
				return nil
			}
		}
		if current, err = offer.current(ctx, tx, p.Revision); err != nil || current {
			return err
		}
		checked, err = readPinRepairCheck(ctx, tx, key)
		return err
	})
	if err != nil || current || offer.state == store.ChangeApplying {
		return true, err
	}
	if offer.change != "" {
		dismissed := offer.state == store.ChangeDiscarded && offer.base == p.Revision
		if offer.state == store.ChangePlanned {
			err := f.engine.Discard(ctx, offer.change, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
			if errors.Is(err, revision.ErrNotPlanned) {
				return true, nil // its state moved while we read it
			}
			if err != nil {
				return true, err
			}
		}
		if err := f.h.db.Update(ctx, func(tx *store.Tx) error {
			latest, err := tx.GetSetting(ctx, key)
			if errors.Is(err, store.ErrNotFound) || (err == nil && string(latest) != offer.change) {
				return nil
			}
			if err != nil {
				return err
			}
			if err := tx.DeleteSetting(ctx, key); err != nil {
				return err
			}
			if dismissed {
				return savePinRepairCheck(ctx, tx, p, pinRepairCheck{Revision: p.Revision})
			}
			return nil
		}); err != nil {
			return true, err
		}
		if dismissed {
			return true, nil
		}
	}
	return checked.Revision == p.Revision && (checked.RetryAt.IsZero() || f.h.sources.now().Before(checked.RetryAt)), nil
}
