// SPDX-License-Identifier: AGPL-3.0-only

package catalogapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	dockwellv1 "github.com/dockwell/dockwell/gen/dockwell/v1"
	"github.com/dockwell/dockwell/internal/revision"
	"github.com/dockwell/dockwell/internal/store"
)

const settingPinRepair = "catalog.pin-repair-1101"

type pinRepairCheck struct {
	Revision    int
	KeptRelease string                  `json:",omitempty"`
	Dismissed   *revision.CatalogOrigin `json:",omitempty"`
	RetryAt     time.Time               `json:",omitzero"`
}

func pinRepairKey(project string) string { return settingPinRepair + "/" + project }

// pinRepairRelease identifies the catalog release the decision was about. Edits
// to inputs, companions and ways of meeting needs can keep the same release.
func pinRepairRelease(pin *resourcev1.CatalogPin) string {
	return fmt.Sprintf("%q %q %q %q %q %q %d %x", pin.GetCatalog(), pin.GetRepository(), pin.GetPath(), pin.GetCommit(),
		pin.GetEntry(), pin.GetVersion(), pin.GetRelease(), sha256.Sum256(pin.GetFile()))
}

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
	if c.State == store.ChangePlanned || c.State == store.ChangeDiscarded {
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

// setPinRepairNotice reads only the saved decision and the live plan. An app page
// never walks history, and stops offering a plan as soon as it becomes stale.
func setPinRepairNotice(ctx context.Context, tx *store.Tx, install *dockwellv1.CatalogInstall) error {
	project, pin := install.GetProjectId(), install.GetPin()
	key := pinRepairKey(project)
	offer, err := readPinRepairOffer(ctx, tx, key)
	if err != nil {
		return err
	}
	if offer.state == store.ChangePlanned {
		p, err := tx.GetResourceByID(ctx, project)
		if err != nil {
			return err
		}
		current, err := offer.current(ctx, tx, p.Revision)
		if err != nil {
			return err
		}
		if current {
			install.OriginRepairChange = proto.String(offer.change)
			install.OriginRepairCatalog = proto.String(offer.origin.Source.Name)
			return nil
		}
	}
	if !ownPin(pin) {
		return nil
	}
	checked, err := readPinRepairCheck(ctx, tx, key)
	if err != nil {
		return err
	}
	if checked.KeptRelease != "" && checked.KeptRelease == pinRepairRelease(pin) {
		install.OriginRepairChange = proto.String("")
	}
	return nil
}

// checkPinRepair retires a discarded or stale offer at startup. A person's
// discard follows the evidence in the plan. Dockwell's own retirement of a
// stale plan makes no decision on the person's behalf.
func (f *Follower) checkPinRepair(ctx context.Context, p store.Resource) (pinRepairCheck, bool, error) {
	key := pinRepairKey(p.ID)
	var checked pinRepairCheck
	var offer pinRepairOffer
	var current bool
	var dismissed bool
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
		if offer.state == store.ChangeDiscarded && offer.origin != nil && offer.origin.RelabelledBy != "" {
			event, found, err := tx.LatestEvent(ctx, "change.discarded", offer.change, "")
			if err != nil {
				return err
			}
			dismissed = found && event.Actor != "" && event.Actor != revision.SystemActor
		}
		checked, err = readPinRepairCheck(ctx, tx, key)
		return err
	})
	if err != nil || current || offer.state == store.ChangeApplying {
		return checked, true, err
	}
	if offer.change != "" {
		if offer.state == store.ChangePlanned {
			err := f.engine.Discard(ctx, offer.change, revision.By{Actor: revision.SystemActor, Via: revision.ViaAutomatic})
			if errors.Is(err, revision.ErrNotPlanned) {
				return checked, true, nil // its state moved while we read it
			}
			if err != nil {
				return checked, true, err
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
				checked.Dismissed = offer.origin
				// The receipt belongs to the evidence, even if the project has
				// advanced since this scan read its revision.
				return writePinRepairCheck(ctx, tx, key, checked)
			}
			return nil
		}); err != nil {
			return checked, true, err
		}
	}
	done := checked.Revision == p.Revision && (checked.RetryAt.IsZero() || f.h.sources.now().Before(checked.RetryAt))
	return checked, done, nil
}
