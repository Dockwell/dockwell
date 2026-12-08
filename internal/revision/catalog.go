// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/catalogsource"
	"github.com/dockwell/dockwell/internal/store"
)

// CatalogOrigin is the source a catalog pin repair restores. Its commit may
// advance while the plan waits for review, but its repository and folder must match.
type CatalogOrigin struct {
	Source       resource.Ref
	Repository   string
	Path         string
	RelabelledBy string `json:",omitempty"` // the project change that first recorded the wrong origin
}

// Check verifies the source in the same store snapshot as a plan that uses it.
func (o *CatalogOrigin) Check(ctx context.Context, tx *store.Tx) error {
	if o == nil {
		return nil
	}
	r, err := tx.GetResource(ctx, string(catalogsource.Kind), o.Source.Scope, o.Source.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	spec := &resourcev1.CatalogSource{}
	if r.Spec != nil {
		// A catalog source spec is never sealed. Its URL names a public repository.
		if err := proto.Unmarshal(r.Spec, spec); err != nil {
			return err
		}
		if spec.GetRepository() == o.Repository && spec.GetPath() == o.Path {
			return nil
		}
	}
	return fault.New(ErrStale, "the catalog %s no longer reads the original repository and folder. Restore the source before reviewing a repair", o.Source.Name)
}
