// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/store"
)

// Before 0087 the planner recorded the creating change, but neither which
// secrets it generated nor which provider issued a link's credentials. Use
// the original link revision, even after an edit or teardown. A later link
// cannot claim a shared secret that happens to have the same name.
func (e *Engine) backfillPreviewCredentials(ctx context.Context, env string) error {
	var generation uint32
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		generation, err = tx.UncheckedPreviewCredentials(ctx, env)
		return err
	}); err != nil || generation == 0 {
		return err
	}
	return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		gen, err := tx.UncheckedPreviewCredentials(ctx, env)
		if err != nil || gen != generation {
			return err
		}
		rows, err := tx.ListPreviewResources(ctx, env, gen)
		if err != nil {
			return err
		}
		type password struct{ name, change string }
		owned := make(map[password]bool)
		for i := range rows {
			row := &rows[i]
			switch row.Kind {
			case string(service.Kind):
				owned[password{previewRootSecret(env, row.Name), row.ChangeID}] = true
			case string(linkKind):
				rev, err := tx.GetRevision(ctx, row.ResourceID, 1)
				if errors.Is(err, store.ErrNotFound) {
					continue
				}
				if err != nil {
					return err
				}
				if rev.ChangeID != row.ChangeID || rev.Spec == nil || rev.Kind != row.Kind || rev.Scope != env {
					continue
				}
				spec, err := e.decode(ctx, tx.Tx, store.InRevision(rev.ID, rev.Kind, rev.Revision), rev.Spec)
				if err != nil {
					// An undecodable link proves nothing. Leave its passwords
					// unowned rather than block teardown and redeploys for good.
					continue
				}
				link, ok := spec.(*resourcev1.Link)
				if !ok {
					continue
				}
				if name := link.GetConnection(); name != "" {
					if row.ConnectionName == "" {
						if err := tx.BackfillPreviewCredential(ctx, row.ResourceID, name, false); err != nil {
							return err
						}
					}
					continue
				}
				for _, set := range link.GetSets() {
					if set.GetPart() == resourcev1.LinkPart_LINK_PART_PASSWORD {
						owned[password{set.GetName(), row.ChangeID}] = true
					}
				}
			}
		}
		for i := range rows {
			row := &rows[i]
			if row.Kind != string(variable.SecretKind) || row.GeneratedPassword || !owned[password{row.Name, row.ChangeID}] {
				continue
			}
			r, err := tx.GetResourceByID(ctx, row.ResourceID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if r.Spec != nil && r.ChangeID == row.ChangeID && r.Kind == row.Kind && r.Scope == env && r.Name == row.Name {
				if err := tx.BackfillPreviewCredential(ctx, row.ResourceID, "", true); err != nil {
					return err
				}
			}
		}
		return tx.MarkPreviewCredentialsChecked(ctx, env)
	})
}
