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
	RelabelledBy string                `json:",omitempty"` // the project change that first recorded the wrong origin
	RecordedAs   CatalogSourceLocation `json:",omitzero"`
}

// CatalogSourceLocation is the store a relabelled pin currently names.
type CatalogSourceLocation struct {
	Source     resource.Ref
	Repository string
	Path       string
}

// Check verifies the source in the same store snapshot as a plan that uses it.
func (o *CatalogOrigin) Check(ctx context.Context, tx *store.Tx) error {
	if o == nil {
		return nil
	}
	if err := checkRepairSource(ctx, tx, o.Source, o.Repository, o.Path, false); err != nil {
		return err
	}
	if s := o.RecordedAs; s.Source.Name != "" {
		return checkRepairSource(ctx, tx, s.Source, s.Repository, s.Path, true)
	}
	return nil
}

func checkRepairSource(ctx context.Context, tx *store.Tx, source resource.Ref, repository, path string, recorded bool) error {
	r, err := tx.GetResource(ctx, string(catalogsource.Kind), source.Scope, source.Name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	spec := &resourcev1.CatalogSource{}
	if r.Spec != nil {
		// A catalog source spec is never sealed. Its URL names a public repository.
		if err := proto.Unmarshal(r.Spec, spec); err != nil {
			return err
		}
		if spec.GetRepository() == repository && spec.GetPath() == path {
			return nil
		}
	}
	if recorded {
		if r.Spec == nil {
			return fault.New(ErrStale, "the catalog %s was removed, so this repair can no longer be checked. Discard the plan", source.Name)
		}
		return fault.New(ErrStale, "the catalog %s now reads a different repository or folder, so this repair can no longer be checked. Discard the plan", source.Name)
	}
	return fault.New(ErrStale, "the catalog %s no longer reads the repository and folder recorded in the repair. Restore the source before reviewing a repair", source.Name)
}
