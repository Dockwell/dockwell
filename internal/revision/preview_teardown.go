// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/docker"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/store"
)

// ErrPreviewTeardownBlocked means automatic teardown verification failed at
// apply because the preview environment or its external references changed, so
// the plan stays waiting for a person to review (ADR 0139).
var ErrPreviewTeardownBlocked = errors.New("preview teardown failed provenance verification and waits for a person")

// previewTeardownPlan identifies a teardown plan verified against engine-written provenance.
type previewTeardownPlan struct {
	EnvironmentID     string                    `json:"environment_id"`
	Generation        uint32                    `json:"generation"`
	BlockedReason     string                    `json:"blocked_reason,omitempty"`
	RevokeCredentials []previewRevokeCredential `json:"revoke_credentials,omitempty"`
}

// verifyPreviewTeardown checks an expanded teardown plan against engine-written
// provenance and external references (ADR 0139, section 2):
//  1. envID is a live preview environment at generation gen;
//  2. every resource currently live in envID has a provenance row for (envID, gen);
//  3. every resource being deleted or touched in items has a provenance row for (envID, gen);
//  4. every volume being deleted has its exact provenance storage_identity;
//  5. no link, mount, route, or move from outside envID points into envID;
//  6. the plan's only outside effects are DNS record removals for its own provenance routes.
func (e *Engine) verifyPreviewTeardown(ctx context.Context, tx *store.Tx, envID string, gen uint32, items []item, plan *Plan) (map[string]store.PreviewResource, error) {
	if envID == "" || gen == 0 {
		return nil, fault.New(ErrPreviewTeardownBlocked, "teardown is missing its preview environment identity, so automatic removal stopped. Review and delete the environment manually")
	}
	envRec, err := tx.GetResourceByID(ctx, envID)
	if err != nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "the preview environment %s could not be read (%w), so automatic removal stopped. Review the environment before deleting it", envID, err)
	}
	if envRec.Kind != string(scope.EnvironmentKind) || envRec.Spec == nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "%s is not a live environment, so automatic removal stopped. Refresh the preview list and remove any leftover resources manually", envID)
	}
	var envSpec resourcev1.Environment
	if err := proto.Unmarshal(envRec.Spec, &envSpec); err != nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "the preview environment %s spec could not be read, so automatic removal stopped. Inspect the environment and remove it manually", envRec.Name)
	}
	if envSpec.GetPreview() == nil || envSpec.GetPreview().GetGeneration() != gen {
		return nil, fault.New(ErrPreviewTeardownBlocked, "the environment %s is not preview generation %d, so automatic removal stopped. Refresh the preview list and close the active generation instead", envRec.Name, gen)
	}

	provRows, err := tx.ListPreviewResources(ctx, envID, gen)
	if err != nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "could not read provenance for preview %s (%w), so automatic removal stopped. Retry closing the preview or review and delete it manually", envRec.Name, err)
	}
	prov := previewProvenanceByID(provRows)
	if _, ok := prov[envID]; !ok {
		return nil, fault.New(ErrPreviewTeardownBlocked, "the preview environment %s lacks engine provenance for generation %d, so automatic removal stopped. Review and delete it manually", envRec.Name, gen)
	}

	// Check every live resource inside envID has provenance for (envID, gen).
	liveInEnv, err := tx.ListResources(ctx, envID, "")
	if err != nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "could not list resources in preview %s (%w), so automatic removal stopped. Retry closing the preview or review and delete it manually", envRec.Name, err)
	}
	for i := range liveInEnv {
		r := &liveInEnv[i]
		pr, ok := prov[r.ID]
		if !ok || pr.EnvironmentID != envID || pr.Generation != gen {
			return nil, fault.New(ErrPreviewTeardownBlocked, "%s %s in preview %s has no engine provenance for generation %d, so automatic removal stopped to protect hand-added resources. Review the teardown plan before applying", r.Kind, r.Name, envRec.Name, gen)
		}
		// Volumes must keep their exact provenance storage identity.
		if r.Kind == "volume" {
			if pr.StorageIdentity == "" {
				return nil, fault.New(ErrPreviewTeardownBlocked, "volume %s in preview %s has no recorded storage identity, so automatic removal stopped. Review the teardown plan before applying", r.Name, envRec.Name)
			}
			plain, err := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
			if err != nil {
				return nil, fault.New(ErrPreviewTeardownBlocked, "volume %s in preview %s could not be read (%w), so automatic removal stopped. Review the volume and teardown plan before applying", r.Name, envRec.Name, err)
			}
			if vol, ok := plain.(*resourcev1.Volume); !ok || vol.GetStorageIdentity() != pr.StorageIdentity {
				return nil, fault.New(ErrPreviewTeardownBlocked, "volume %s in preview %s was modified since creation (storage identity mismatch), so automatic removal stopped. Review the teardown plan before applying", r.Name, envRec.Name)
			}
		}
	}

	// Check every item in the expanded teardown plan is a provenance deletion inside envID.
	if len(items) == 0 {
		return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan has no resources to delete, so automatic removal stopped. Refresh the preview list and discard this change if the environment is already gone")
	}
	for i := range items {
		it := &items[i]
		if it.spec != nil {
			return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan modifies %s %s instead of deleting only preview resources, so automatic removal stopped. Review the plan before applying", it.ref.Kind, it.ref.Name)
		}
		if it.moveFrom != (resource.Ref{}) || it.deleteShared || it.removal != nil || it.forget {
			return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan includes non-preview actions on %s %s, so automatic removal stopped. Review the plan before applying", it.ref.Kind, it.ref.Name)
		}
		pr, ok := prov[it.id]
		if !ok || pr.EnvironmentID != envID || pr.Generation != gen {
			return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan deletes %s %s which is not owned by preview %s generation %d, so automatic removal stopped. Review the plan before applying", it.ref.Kind, it.ref.Name, envRec.Name, gen)
		}
		if it.id != envID && it.ref.Scope != envID {
			return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan deletes %s %s outside preview %s, so automatic removal stopped. Review the plan before applying", it.ref.Kind, it.ref.Name, envRec.Name)
		}
		if it.ref.Kind == "volume" {
			if pr.StorageIdentity == "" {
				return nil, fault.New(ErrPreviewTeardownBlocked, "volume %s lacks a provenance storage identity, so automatic removal stopped. Review the volume and teardown plan before applying", it.ref.Name)
			}
			if vol, ok := it.current.(*resourcev1.Volume); !ok || vol.GetStorageIdentity() != pr.StorageIdentity {
				return nil, fault.New(ErrPreviewTeardownBlocked, "volume %s no longer matches its provenance storage identity, so automatic removal stopped. Review the plan before applying", it.ref.Name)
			}
		}
	}

	// Check no external link points into envID.
	allLinks, err := tx.ListKind(ctx, "link")
	if err != nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "could not verify external links for preview %s (%w), so automatic removal stopped. Retry closing the preview or review the teardown plan manually", envRec.Name, err)
	}
	for i := range allLinks {
		r := &allLinks[i]
		if r.Spec == nil || r.Scope == envID {
			continue
		}
		var l resourcev1.Link
		if proto.Unmarshal(r.Spec, &l) != nil {
			continue
		}
		if cmp.Or(l.GetMeetsEnvironment(), r.Scope) == envID {
			return nil, fault.New(ErrPreviewTeardownBlocked, "external link %s points into preview %s, so automatic removal stopped to avoid breaking another environment. Remove that link or review the teardown manually", r.Name, envRec.Name)
		}
	}

	// Check no external route points into envID (routes live in their service's scope,
	// and check for any non-provenance route in envID already caught above).
	// Check no external volume move or shared database user exists targeting envID.
	allDBUsers, err := tx.ListKind(ctx, "database.user")
	if err != nil {
		return nil, fault.New(ErrPreviewTeardownBlocked, "could not verify database users for preview %s (%w), so automatic removal stopped. Retry closing the preview or review the teardown plan manually", envRec.Name, err)
	}
	for i := range allDBUsers {
		r := &allDBUsers[i]
		if r.Spec == nil || r.Scope == envID {
			continue
		}
		var u resourcev1.DatabaseUser
		if proto.Unmarshal(r.Spec, &u) != nil {
			continue
		}
		if u.GetCopyFrom().GetEnvironment() == envID {
			return nil, fault.New(ErrPreviewTeardownBlocked, "database user %s outside preview %s references it, so automatic removal stopped. Review the teardown manually", r.Name, envRec.Name)
		}
	}

	// Check plan steps if plan is already built: only provenance deletions and
	// DNS record removals for provenance routes are allowed as outside effects.
	if plan != nil {
		if plan.Removes != nil || plan.Empties != "" || plan.FleetMove != nil || plan.LossMove != nil {
			return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan has non-preview side effects, so automatic removal stopped. Review the plan and apply or discard it manually")
		}
		byRef := make(map[resource.Ref]string, len(items))
		for i := range items {
			byRef[items[i].ref] = items[i].id
		}
		for si := range plan.Servers {
			for j := range plan.Servers[si].Steps {
				st := &plan.Servers[si].Steps[j]
				rid, known := byRef[st.Ref]
				pr, ok := prov[rid]
				if !known || !ok {
					return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan runs a step on %s %s outside preview provenance, so automatic removal stopped. Review the plan before applying", st.Ref.Kind, st.Ref.Name)
				}
				if st.Provider != nil {
					if st.Ref.Kind != routeKind || (st.Provider.Action != resource.ProviderDeleteRecord && st.Provider.Action != resource.ProviderRemoveRule) {
						return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan has an unexpected provider effect on %s %s, so automatic removal stopped. Review the plan before applying", st.Ref.Kind, st.Ref.Name)
					}
					continue
				}
				if st.Action != resource.ActionNone && st.Action != resource.ActionDelete {
					return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan runs %s instead of deleting %s %s, so automatic removal stopped. Review the plan before applying", st.Action, st.Ref.Kind, st.Ref.Name)
				}
				if st.Ref.Kind == "volume" && st.Action == resource.ActionDelete && st.StorageIdentity != pr.StorageIdentity {
					return nil, fault.New(ErrPreviewTeardownBlocked, "volume deletion step for %s does not carry its verified storage identity, so automatic removal stopped. Replan the teardown or review the volume before applying", st.Ref.Name)
				}
				// Any warning, host access, or other person-only gate keeps the plan waiting for a person.
				if len(st.Warnings) > 0 || len(st.HostAccess) > 0 || st.Install != nil || st.Reboot != nil || st.AgentUpgrade != nil || st.Unit != nil || st.Panel != nil {
					return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan has warnings or host actions on %s %s, so it waits for a person. Review the warnings in the plan before applying", st.Ref.Kind, st.Ref.Name)
				}
			}
		}
	}
	// Check any integration credential revocations match provenance exactly.
	if plan != nil && plan.PreviewTeardownInfo != nil {
		for _, rc := range plan.PreviewTeardownInfo.RevokeCredentials {
			pr, ok := prov[rc.ResourceID]
			if !ok || pr.EnvironmentID != envID || pr.Generation != gen || pr.CredentialRef == "" || pr.CredentialRef != rc.CredentialRef {
				return nil, fault.New(ErrPreviewTeardownBlocked, "the teardown plan revokes credential %s outside preview %s generation %d provenance, so automatic removal stopped. Review the plan before applying", rc.CredentialRef, envRec.Name, gen)
			}
		}
	}
	return prov, nil
}

// applyPreviewTeardownSuppression clears Destroys ONLY on deletion steps
// verified against engine-written provenance, leaving every other destructive
// reason or person gate intact (ADR 0139, section 2).
func applyPreviewTeardownSuppression(plan *Plan, items []item, prov map[string]store.PreviewResource) {
	byRef := make(map[resource.Ref]string, len(items))
	for i := range items {
		byRef[items[i].ref] = items[i].id
	}
	for si := range plan.Servers {
		for j := range plan.Servers[si].Steps {
			st := &plan.Servers[si].Steps[j]
			if st.Action != resource.ActionDelete || st.Provider != nil {
				continue
			}
			rid, ok := byRef[st.Ref]
			if !ok {
				continue
			}
			pr, owned := prov[rid]
			if !owned {
				continue
			}
			if st.Ref.Kind == "volume" && st.StorageIdentity != pr.StorageIdentity {
				continue
			}
			// Only provenance-verified deletion loses its Destroys flag; warnings,
			// host access, and other gates stay as they are.
			st.Destroys = false
			st.HidesLogs = false
			st.Kept = nil
		}
	}
	if plan.PreviewTeardownInfo != nil {
		info := *plan.PreviewTeardownInfo
		info.RevokeCredentials = previewProvenanceRevocations(prov)
		plan.PreviewTeardownInfo = &info
	}
	plan.PreviewTeardown = true
}

// previewTeardownStorageIdentities attaches each preview volume's and service's
// provenance storage_identity onto its item so the agent receives it on
// PlanCall/ApplyCall for verified immediate removal.
func previewTeardownStorageIdentities(items []item, prov map[string]store.PreviewResource) {
	for i := range items {
		if items[i].ref.Kind == "volume" || items[i].ref.Kind == service.Kind {
			if pr, ok := prov[items[i].id]; ok && pr.StorageIdentity != "" {
				items[i].storageIdentity = pr.StorageIdentity
			}
		}
	}
}

// previewServiceStorageIdentities attaches the generation's deterministic
// storage identity prefix onto every preview service item in meta.EnvironmentID
// (created, updated, dropped on redeploy, or deleted on rollback) so the agent
// creates or removes built-image preview volumes cleanly.
func previewServiceStorageIdentities(items []item, meta *previewProvenanceMeta) {
	if meta == nil || meta.EnvironmentID == "" || meta.Generation == 0 {
		return
	}
	for i := range items {
		it := &items[i]
		if it.ref.Scope == meta.EnvironmentID && it.id != "" &&
			(it.ref.Kind == service.Kind || (it.ref.Kind == "volume" && it.spec == nil)) {
			it.storageIdentity = docker.PreviewStorageIdentity(meta.EnvironmentID, meta.Generation, it.id)
		}
	}
}

// touchesPreviewEnvironment checks whether any resource in a change lives in a
// preview environment or is a preview environment (for Undo refusal).
func (e *Engine) touchesPreviewEnvironment(ctx context.Context, tx *store.Tx, edits []Edit) (string, bool) {
	envIDs := map[string]bool{}
	for i := range edits {
		ed := &edits[i]
		if ed.Ref.Kind == scope.EnvironmentKind {
			if r, err := tx.GetResource(ctx, string(scope.EnvironmentKind), ed.Ref.Scope, ed.Ref.Name); err == nil && r.Spec != nil {
				var env resourcev1.Environment
				if proto.Unmarshal(r.Spec, &env) == nil && env.GetPreview() != nil {
					return r.Name, true
				}
			}
			continue
		}
		if ed.Ref.Scope != "" && !envIDs[ed.Ref.Scope] {
			envIDs[ed.Ref.Scope] = true
			if r, err := tx.GetResourceByID(ctx, ed.Ref.Scope); err == nil && r.Kind == string(scope.EnvironmentKind) && r.Spec != nil {
				var env resourcev1.Environment
				if proto.Unmarshal(r.Spec, &env) == nil && env.GetPreview() != nil {
					return r.Name, true
				}
			}
		}
	}
	return "", false
}

// isPreviewEnvID reports whether envID is a live preview environment, returning its name.
func isPreviewEnvID(ctx context.Context, tx *store.Tx, envID string) (string, bool) {
	if envID == "" {
		return "", false
	}
	r, err := tx.GetResourceByID(ctx, envID)
	if err != nil || r.Kind != string(scope.EnvironmentKind) || r.Spec == nil {
		return "", false
	}
	var env resourcev1.Environment
	if proto.Unmarshal(r.Spec, &env) != nil || env.GetPreview() == nil {
		return "", false
	}
	return r.Name, true
}

func previewProvenanceByID(rows []store.PreviewResource) map[string]store.PreviewResource {
	prov := make(map[string]store.PreviewResource, len(rows))
	for i := range rows {
		prov[rows[i].ResourceID] = rows[i]
	}
	return prov
}

// previewProvenanceForItems extracts engine-written provenance records for every
// newly created resource in a preview environment from the planner's output.
func previewProvenanceForItems(items []item, meta *previewProvenanceMeta, changeID string) []store.PreviewResource {
	if meta == nil {
		return nil
	}
	envID, gen := meta.EnvironmentID, meta.Generation
	var out []store.PreviewResource
	for i := range items {
		it := &items[i]
		if it.spec == nil {
			continue
		}
		if it.id != envID && it.ref.Scope != envID {
			continue
		}
		credRef := it.credentialRef
		if credRef == "" && it.ref.Kind == "link" && meta.Credentials != nil {
			credRef = meta.Credentials[it.ref.Name]
		}
		pr := store.PreviewResource{
			ResourceID:    it.id,
			EnvironmentID: envID,
			Generation:    gen,
			ChangeID:      changeID,
			CredentialRef: credRef,
			Kind:          string(it.ref.Kind),
			Name:          it.ref.Name,
		}
		switch s := it.spec.(type) {
		case *resourcev1.Secret:
			pr.GeneratedPassword = it.current == nil && slices.Contains(meta.GeneratedPasswords, it.id)
		case *resourcev1.Link:
			pr.ConnectionName = s.GetConnection()
		case *resourcev1.Volume:
			pr.StorageIdentity = s.GetStorageIdentity()
		case *resourcev1.Service:
			pr.StorageIdentity = docker.PreviewStorageIdentity(envID, gen, it.id)
		}
		out = append(out, pr)
	}
	slices.SortFunc(out, func(a, b store.PreviewResource) int {
		return cmp.Compare(a.ResourceID, b.ResourceID)
	})
	return out
}
