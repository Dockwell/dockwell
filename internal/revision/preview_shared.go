// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/resource/alert"
	"github.com/dockwell/dockwell/internal/resource/backuppolicy"
	"github.com/dockwell/dockwell/internal/resource/connection"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/resource/variable"
	"github.com/dockwell/dockwell/internal/scope"
	"github.com/dockwell/dockwell/internal/seal"
	"github.com/dockwell/dockwell/internal/store"
)

// PreviewSharedKind names the three kinds of source values an admin may mark
// "Shared with previews" (ADR 0139, section 7). Registry logins and deploy keys
// are never shared.
const (
	PreviewSharedVariable   = "variable"
	PreviewSharedSecret     = "secret"
	PreviewSharedConnection = "connection"
)

// ErrPreviewCredentialAlreadyRevoked lets a provider confirm success after a
// previous call completed but its acknowledgement was lost.
var ErrPreviewCredentialAlreadyRevoked = errors.New("preview credential already revoked")

// PreviewCredentialManager issues and revokes per-preview integration credentials
// tracked in preview_resources provenance (ADR 0099, ADR 0139).
type PreviewCredentialManager interface {
	Issue(ctx context.Context, connectionName, previewEnvID string, generation uint32) (credRef string, ok bool, err error)
	Revoke(ctx context.Context, connectionName, credentialRef string) error
}

// purposeSealer is implemented by *secrets.Keeper and *seal.Key adapters to seal
// preview_shared_values records under the install's key with a bound purpose.
type purposeSealer interface {
	SealPurpose(purpose string, plaintext []byte) []byte
	OpenPurpose(purpose string, sealed []byte) ([]byte, error)
}

// SetPreviewSealer configures a *seal.Key for sealing preview_shared_values
// records when Engine was constructed without a *secrets.Keeper.
func (e *Engine) SetPreviewSealer(k *seal.Key) { e.previewSealer = k }

// SetPreviewCredentials configures per-preview integration credential issuance
// and teardown revocation (ADR 0099, ADR 0139).
func (e *Engine) SetPreviewCredentials(m PreviewCredentialManager) { e.previewCreds = m }

// SetOnSourceProtected registers a callback fired after an environment becomes
// protected so the previews controller can plan and apply removing shared values
// from active previews of that source environment (ADR 0139, section 7).
func (e *Engine) SetOnSourceProtected(fn func(ctx context.Context, sourceEnvID string)) {
	e.onSourceProtected = fn
}

// PreviewSharedRecord is the JSON payload sealed inside preview_shared_values.sealed_record.
type PreviewSharedRecord struct {
	ID                  string `json:"id"`
	ProjectID           string `json:"project_id"`
	SourceEnvironmentID string `json:"source_environment_id"`
	Kind                string `json:"kind"`
	Name                string `json:"name"`
	SourceProtected     bool   `json:"source_protected"`
	CreatedBy           string `json:"created_by"`
}

// PreviewSharedValueInfo is the decoded metadata of one active sharing mark
// (never contains secret values).
type PreviewSharedValueInfo struct {
	ID                  string
	ProjectID           string
	SourceEnvironmentID string
	Kind                string
	Name                string
	SourceProtected     bool
	CreatedBy           string
	CreatedAt           int64 // Unix milliseconds
}

// previewShareOp is persisted on Plan so commitOwned creates or revokes the
// sealed preview_shared_values row and writes its audit event atomically inside e.db.Revise.
type previewShareOp struct {
	Create      *store.PreviewSharedValue `json:"create,omitempty"`
	RevokeID    string                    `json:"revoke_id,omitempty"`
	ProjectID   string                    `json:"project_id,omitempty"`
	SourceEnvID string                    `json:"source_env_id,omitempty"`
	Kind        string                    `json:"kind,omitempty"`
	Name        string                    `json:"name,omitempty"`
}

// PreviewShareValueRequest asks to plan marking or unmarking one source value as
// shared with same-repository previews authorized with shared-values.
type PreviewShareValueRequest struct {
	ProjectID           string
	SourceEnvironmentID string
	Kind                string // "variable", "secret", or "connection"
	Name                string
	Shared              bool
	Summary             string
	By                  By
}

// PreviewStripSharedValuesRequest asks to plan removing shared values from one
// live preview environment after its source environment became protected.
type PreviewStripSharedValuesRequest struct {
	PreviewEnvID string
	SourceName   string
	By           By
}

func previewSharedPurpose(markID, sourceEnvID string) string {
	return "preview.shared_value:" + markID + ":" + sourceEnvID
}

func (e *Engine) sealPreviewShared(rec PreviewSharedRecord) ([]byte, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	purpose := previewSharedPurpose(rec.ID, rec.SourceEnvironmentID)
	if e.previewSealer != nil {
		return e.previewSealer.Seal(purpose, raw), nil
	}
	if ps, ok := e.sealer.(purposeSealer); ok && ps != nil {
		return ps.SealPurpose(purpose, raw), nil
	}
	return nil, errors.New("preview shared value sealer is not configured on this control plane")
}

func (e *Engine) openPreviewShared(row store.PreviewSharedValue) (PreviewSharedRecord, error) {
	purpose := previewSharedPurpose(row.ID, row.SourceEnvironmentID)
	var (
		plain []byte
		err   error
	)
	switch {
	case e.previewSealer != nil:
		plain, err = e.previewSealer.Open(purpose, row.SealedRecord)
	case e.sealer != nil:
		if ps, ok := e.sealer.(purposeSealer); ok && ps != nil {
			plain, err = ps.OpenPurpose(purpose, row.SealedRecord)
		} else {
			return PreviewSharedRecord{}, errors.New("preview shared value sealer is not configured on this control plane")
		}
	default:
		return PreviewSharedRecord{}, errors.New("preview shared value sealer is not configured on this control plane")
	}
	if err != nil {
		return PreviewSharedRecord{}, fmt.Errorf("can't open preview shared value %s: %w", row.ID, err)
	}
	var rec PreviewSharedRecord
	if err := json.Unmarshal(plain, &rec); err != nil {
		return PreviewSharedRecord{}, fmt.Errorf("can't read preview shared value %s: %w", row.ID, err)
	}
	if rec.ID != row.ID || rec.SourceEnvironmentID != row.SourceEnvironmentID || rec.ProjectID != row.ProjectID || rec.SourceProtected != row.SourceProtected {
		return PreviewSharedRecord{}, fmt.Errorf("preview shared value %s failed integrity binding check", row.ID)
	}
	return rec, nil
}

// PlanPreviewShareValue plans creating or revoking a sealed preview_shared_values
// mark and updating PreviewPolicy.shared_value_ids in one revision (ADR 0139, section 7).
func (e *Engine) PlanPreviewShareValue(ctx context.Context, req PreviewShareValueRequest) (*Plan, *PreviewSharedValueInfo, error) {
	kind := strings.TrimSpace(strings.ToLower(req.Kind))
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, nil, fault.New(ErrInvalid, "name the variable, secret, or connection to share with previews")
	}
	switch kind {
	case PreviewSharedVariable, PreviewSharedSecret, PreviewSharedConnection:
	case "registry.login", "registry_login", "git.deploy_key", "deploy_key":
		return nil, nil, fault.New(ErrInvalid, "registry logins and deploy keys are never shared with previews")
	default:
		return nil, nil, fault.New(ErrInvalid, "only a variable, secret, or connection can be shared with previews, not %q", req.Kind)
	}

	var (
		srcRec       store.Resource
		srcSpec      resourcev1.Environment
		srcProtected bool
		orgID        string
		connEdit     *Edit
		existingIDs  []string
		existingRec  map[string]PreviewSharedRecord
	)
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var err error
		org, err := tx.Organization(ctx)
		if err != nil {
			return err
		}
		orgID = org.ID
		srcRec, err = tx.GetResourceByID(ctx, req.SourceEnvironmentID)
		if err != nil || srcRec.Kind != string(scope.EnvironmentKind) || srcRec.Spec == nil {
			return fault.New(ErrNotFound, "source environment %s was not found", req.SourceEnvironmentID)
		}
		if err := proto.Unmarshal(srcRec.Spec, &srcSpec); err != nil {
			return err
		}
		if srcSpec.GetPreview() != nil {
			return fault.New(ErrInvalid, "environment %s is a preview environment and cannot share values with previews", srcRec.Name)
		}
		if req.ProjectID != "" && srcRec.Scope != req.ProjectID {
			return fault.New(ErrNotFound, "source environment %s was not found in project %s", req.SourceEnvironmentID, req.ProjectID)
		}
		req.ProjectID = srcRec.Scope
		srcProtected = scope.ProtectedSpec(srcRec.Name, srcRec.Spec)

		// Load active marks currently referenced by the policy.
		existingIDs = slices.Clone(srcSpec.GetPreviews().GetSharedValueIds())
		existingRec = make(map[string]PreviewSharedRecord, len(existingIDs))
		for _, mid := range existingIDs {
			row, merr := tx.GetPreviewSharedValue(ctx, mid)
			if merr != nil || row.RevokedAt != nil || row.SourceEnvironmentID != srcRec.ID {
				continue
			}
			if opened, oerr := e.openPreviewShared(row); oerr == nil {
				existingRec[mid] = opened
			}
		}

		if !req.Shared {
			if kind == PreviewSharedConnection {
				// L1: when unsharing a connection, clear ConnectionSpec.shared_with_previews
				// if no other source environment still shares it with previews.
				cr, cerr := tx.GetResource(ctx, string(variable.ConnectionKind), orgID, name)
				if cerr == nil && cr.Spec != nil {
					if dec, derr := e.decode(ctx, tx, store.InRevision(cr.ID, cr.Kind, cr.Revision), cr.Spec); derr == nil {
						if cs, ok := dec.(*resourcev1.ConnectionSpec); ok && cs.GetSharedWithPreviews() {
							stillSharedElsewhere := false
							if allEnvs, lerr := tx.ListKind(ctx, string(scope.EnvironmentKind)); lerr == nil {
								for i := range allEnvs {
									if allEnvs[i].ID == srcRec.ID || allEnvs[i].Spec == nil {
										continue
									}
									var otherEnv resourcev1.Environment
									if proto.Unmarshal(allEnvs[i].Spec, &otherEnv) != nil {
										continue
									}
									otherProt := scope.ProtectedSpec(allEnvs[i].Name, allEnvs[i].Spec)
									for _, mid := range otherEnv.GetPreviews().GetSharedValueIds() {
										row, rerr := tx.GetPreviewSharedValue(ctx, mid)
										if rerr != nil || row.RevokedAt != nil || row.SourceEnvironmentID != allEnvs[i].ID || row.SourceProtected != otherProt {
											continue
										}
										if rec, oerr := e.openPreviewShared(row); oerr == nil && rec.Kind == PreviewSharedConnection && rec.Name == name {
											stillSharedElsewhere = true
											break
										}
									}
									if stillSharedElsewhere {
										break
									}
								}
							}
							if !stillSharedElsewhere {
								nextConn := proto.CloneOf(cs)
								nextConn.SharedWithPreviews = false
								connEdit = &Edit{
									Ref:  resource.Ref{Kind: variable.ConnectionKind, Scope: orgID, Name: name},
									Spec: nextConn,
									Base: cr.Revision,
								}
							}
						}
					}
				}
			}
			return nil
		}

		// Verify the named value exists and is eligible to be shared.
		switch kind {
		case PreviewSharedSecret:
			r, serr := tx.GetResource(ctx, string(variable.SecretKind), srcRec.ID, name)
			if serr != nil || r.Spec == nil {
				return fault.New(ErrNotFound, "secret %s was not found in environment %s", name, srcRec.Name)
			}
		case PreviewSharedVariable:
			found := false
			if r, verr := tx.GetResource(ctx, string(variable.VariableKind), srcRec.ID, name); verr == nil && r.Spec != nil {
				found = true
			}
			if !found {
				// L2: hidden inline variables on a service MUST be keyed as "service/KEY"
				// so marking one service's value never shares another service's variable of
				// the same name.
				wantSvc, wantKey, hasSlash := strings.Cut(name, "/")
				if !hasSlash || wantSvc == "" || wantKey == "" {
					return fault.New(ErrNotFound, "variable %s was not found in environment %s; to share a service's hidden inline variable, name it as service/KEY", name, srcRec.Name)
				}
				svcs, serr := tx.ListResources(ctx, srcRec.ID, string(service.Kind))
				if serr != nil {
					return serr
				}
				for i := range svcs {
					if svcs[i].Spec == nil || svcs[i].Name != wantSvc {
						continue
					}
					dec, derr := e.decode(ctx, tx, store.InRevision(svcs[i].ID, svcs[i].Kind, svcs[i].Revision), svcs[i].Spec)
					if derr != nil {
						continue
					}
					svcSpec, ok := dec.(*resourcev1.Service)
					if !ok || svcSpec.GetApp() == nil {
						continue
					}
					if _, exists := svcSpec.GetApp().GetEnv()[wantKey]; exists {
						found = true
						break
					}
				}
			}
			if !found {
				return fault.New(ErrNotFound, "variable %s was not found in environment %s", name, srcRec.Name)
			}
		case PreviewSharedConnection:
			cr, cerr := tx.GetResource(ctx, string(variable.ConnectionKind), orgID, name)
			if cerr != nil || cr.Spec == nil {
				return fault.New(ErrNotFound, "connection %s was not found", name)
			}
			dec, derr := e.decode(ctx, tx, store.InRevision(cr.ID, cr.Kind, cr.Revision), cr.Spec)
			if derr != nil {
				return derr
			}
			cs, ok := dec.(*resourcev1.ConnectionSpec)
			if !ok {
				return fault.New(ErrNotFound, "connection %s was not found", name)
			}
			if !connection.Reaches(cs, req.ProjectID) {
				return fault.New(ErrInvalid, "connection %s does not reach project %s, so it cannot be shared with its previews. Update the connection's reach first", name, req.ProjectID)
			}
			// Connections used by backups or alerts never serve apps or previews (ADR 0099).
			if err := e.checkConnectionEligibleForPreviews(ctx, tx, name); err != nil {
				return err
			}
			if !cs.GetSharedWithPreviews() {
				nextConn := proto.CloneOf(cs)
				nextConn.SharedWithPreviews = true
				connEdit = &Edit{
					Ref:  resource.Ref{Kind: variable.ConnectionKind, Scope: orgID, Name: name},
					Spec: nextConn,
					Base: cr.Revision,
				}
			}
		}
		return nil
	}); err != nil {
		return nil, nil, err
	}

	nextEnv := proto.CloneOf(&srcSpec)
	if nextEnv.Previews == nil {
		nextEnv.Previews = &resourcev1.PreviewPolicy{}
	}
	var (
		op   *previewShareOp
		info *PreviewSharedValueInfo
	)
	now := e.clockNow()

	if req.Shared {
		for _, mid := range existingIDs {
			rec, ok := existingRec[mid]
			if ok && rec.Kind == kind && rec.Name == name && rec.SourceProtected == srcProtected {
				return nil, nil, fault.New(ErrAlreadyExists, "%s %s is already shared with previews on %s", kind, name, srcRec.Name)
			}
		}
		markID := id.New(id.PreviewSharedValue)
		rec := PreviewSharedRecord{
			ID:                  markID,
			ProjectID:           req.ProjectID,
			SourceEnvironmentID: srcRec.ID,
			Kind:                kind,
			Name:                name,
			SourceProtected:     srcProtected,
			CreatedBy:           req.By.Actor,
		}
		sealed, err := e.sealPreviewShared(rec)
		if err != nil {
			return nil, nil, err
		}
		row := store.PreviewSharedValue{
			ID:                  markID,
			ProjectID:           req.ProjectID,
			SourceEnvironmentID: srcRec.ID,
			SourceProtected:     srcProtected,
			SealedRecord:        sealed,
			CreatedBy:           req.By.Actor,
			CreatedAt:           now,
		}
		op = &previewShareOp{
			Create:      &row,
			ProjectID:   req.ProjectID,
			SourceEnvID: srcRec.ID,
			Kind:        kind,
			Name:        name,
		}
		nextEnv.Previews.SharedValueIds = append(slices.Clone(existingIDs), markID)
		info = &PreviewSharedValueInfo{
			ID:                  markID,
			ProjectID:           req.ProjectID,
			SourceEnvironmentID: srcRec.ID,
			Kind:                kind,
			Name:                name,
			SourceProtected:     srcProtected,
			CreatedBy:           req.By.Actor,
			CreatedAt:           now.UnixMilli(),
		}
	} else {
		var foundID string
		var keptIDs []string
		for _, mid := range existingIDs {
			rec, ok := existingRec[mid]
			if ok && rec.Kind == kind && rec.Name == name && foundID == "" {
				foundID = mid
				continue
			}
			keptIDs = append(keptIDs, mid)
		}
		if foundID == "" {
			return nil, nil, fault.New(ErrNotFound, "%s %s is not currently shared with previews on %s", kind, name, srcRec.Name)
		}
		op = &previewShareOp{
			RevokeID:    foundID,
			ProjectID:   req.ProjectID,
			SourceEnvID: srcRec.ID,
			Kind:        kind,
			Name:        name,
		}
		nextEnv.Previews.SharedValueIds = keptIDs
		info = &PreviewSharedValueInfo{
			ID:                  foundID,
			ProjectID:           req.ProjectID,
			SourceEnvironmentID: srcRec.ID,
			Kind:                kind,
			Name:                name,
			SourceProtected:     srcProtected,
		}
	}

	edits := []Edit{{
		Ref:          resource.Ref{Kind: scope.EnvironmentKind, Scope: req.ProjectID, Name: srcRec.Name},
		Spec:         nextEnv,
		Base:         srcRec.Revision,
		previewOwned: true,
	}}
	if connEdit != nil {
		edits = append(edits, *connEdit)
	}
	action := "share"
	if !req.Shared {
		action = "unshare"
	}
	summary := strings.TrimSpace(req.Summary)
	if summary == "" {
		if req.Shared {
			summary = fmt.Sprintf("Share %s %s with previews on %s", kind, name, srcRec.Name)
		} else {
			summary = fmt.Sprintf("Stop sharing %s %s with previews on %s", kind, name, srcRec.Name)
		}
	}
	prop := Proposal{
		Summary: summary,
		SummaryMessage: changesummary.New(changesummary.SharePreviewValue, map[string]string{
			"action":      action,
			"kind":        kind,
			"name":        name,
			"environment": srcRec.Name,
		}),
		Actor:          req.By.Actor,
		Via:            req.By.Via,
		Edits:          edits,
		previewShareOp: op,
	}
	plan, err := e.propose(ctx, prop, "", true)
	if err != nil {
		return nil, nil, err
	}
	return plan, info, nil
}

// ListPreviewSharedValues returns the active, valid sharing marks referenced by
// sourceEnvID's PreviewPolicy whose protection level still matches the source
// environment's current protection (ADR 0139, section 7).
func (e *Engine) ListPreviewSharedValues(ctx context.Context, sourceEnvID string) ([]PreviewSharedValueInfo, error) {
	var out []PreviewSharedValueInfo
	err := e.db.View(ctx, func(tx *store.Tx) error {
		srcRec, err := tx.GetResourceByID(ctx, sourceEnvID)
		if err != nil || srcRec.Kind != string(scope.EnvironmentKind) || srcRec.Spec == nil {
			return fault.New(ErrNotFound, "source environment %s was not found", sourceEnvID)
		}
		var srcSpec resourcev1.Environment
		if err := proto.Unmarshal(srcRec.Spec, &srcSpec); err != nil {
			return err
		}
		ids := srcSpec.GetPreviews().GetSharedValueIds()
		if len(ids) == 0 {
			return nil
		}
		curProt := scope.ProtectedSpec(srcRec.Name, srcRec.Spec)
		for _, mid := range ids {
			row, err := tx.GetPreviewSharedValue(ctx, mid)
			if err != nil || row.RevokedAt != nil || row.SourceEnvironmentID != sourceEnvID || row.SourceProtected != curProt {
				continue
			}
			rec, err := e.openPreviewShared(row)
			if err != nil {
				continue
			}
			out = append(out, PreviewSharedValueInfo{
				ID:                  row.ID,
				ProjectID:           row.ProjectID,
				SourceEnvironmentID: row.SourceEnvironmentID,
				Kind:                rec.Kind,
				Name:                rec.Name,
				SourceProtected:     row.SourceProtected,
				CreatedBy:           row.CreatedBy,
				CreatedAt:           row.CreatedAt.UnixMilli(),
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b PreviewSharedValueInfo) int {
		if c := cmp.Compare(a.Kind, b.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

// CountActivePreviewSharedValues returns the number of active valid sharing
// marks on sourceEnvID without exposing their names to callers who may only read
// environments.
func (e *Engine) CountActivePreviewSharedValues(ctx context.Context, sourceEnvID string) int {
	list, err := e.ListPreviewSharedValues(ctx, sourceEnvID)
	if err != nil {
		return 0
	}
	return len(list)
}

func (e *Engine) checkConnectionEligibleForPreviews(ctx context.Context, tx *store.Tx, connName string) error {
	dests, err := tx.ListKind(ctx, string(backuppolicy.DestinationKind))
	if err != nil {
		return err
	}
	for i := range dests {
		if dests[i].Spec == nil {
			continue
		}
		dec, derr := e.decode(ctx, tx, store.InRevision(dests[i].ID, dests[i].Kind, dests[i].Revision), dests[i].Spec)
		if derr != nil {
			continue
		}
		if d, ok := dec.(*resourcev1.BackupDestination); ok && d.GetConnection() == connName {
			return fault.New(ErrInvalid, "connection %s is used by backup destination %s and cannot be shared with previews", connName, dests[i].Name)
		}
	}
	channels, err := tx.ListKind(ctx, string(alert.ChannelKind))
	if err != nil {
		return err
	}
	for i := range channels {
		if channels[i].Spec == nil {
			continue
		}
		dec, derr := e.decode(ctx, tx, store.InRevision(channels[i].ID, channels[i].Kind, channels[i].Revision), channels[i].Spec)
		if derr != nil {
			continue
		}
		if ch, ok := dec.(*resourcev1.AlertChannel); ok && ch.GetEmail().GetConnection() == connName {
			return fault.New(ErrInvalid, "connection %s is used by alert channel %s and cannot be shared with previews", connName, channels[i].Name)
		}
	}
	return nil
}

// loadedSharedValues holds the decoded set of active shared values eligible for
// a same-repository generation authorized with shared-values.
type loadedSharedValues struct {
	variables   map[string]bool
	secrets     map[string]bool
	connections map[string]bool
}

func (e *Engine) loadEligibleSharedValues(ctx context.Context, tx *store.Tx, projectID, sourceEnvID string, sourceProtected bool, pol *resourcev1.PreviewPolicy) (loadedSharedValues, error) {
	out := loadedSharedValues{
		variables:   map[string]bool{},
		secrets:     map[string]bool{},
		connections: map[string]bool{},
	}
	if pol == nil || len(pol.GetSharedValueIds()) == 0 {
		return out, nil
	}
	for _, mid := range pol.GetSharedValueIds() {
		row, err := tx.GetPreviewSharedValue(ctx, mid)
		if err != nil || row.RevokedAt != nil || row.ProjectID != projectID || row.SourceEnvironmentID != sourceEnvID || row.SourceProtected != sourceProtected {
			continue
		}
		rec, err := e.openPreviewShared(row)
		if err != nil {
			return loadedSharedValues{}, err
		}
		switch rec.Kind {
		case PreviewSharedVariable:
			out.variables[rec.Name] = true
		case PreviewSharedSecret:
			out.secrets[rec.Name] = true
		case PreviewSharedConnection:
			out.connections[rec.Name] = true
		}
	}
	return out, nil
}

// A password belongs to this generation only while its current value is
// still the one the planner created. A name can be reused by a shared secret.
func previewGeneratedPasswords(ctx context.Context, tx *store.Tx, env string, generation uint32) (map[string]string, error) {
	rows, err := tx.ListPreviewResources(ctx, env, generation)
	if err != nil {
		return nil, err
	}
	passwords := map[string]string{}
	for i := range rows {
		row := &rows[i]
		if row.GeneratedPassword && row.Kind == string(variable.SecretKind) {
			passwords[row.ResourceID] = row.ChangeID
		}
	}
	return passwords, nil
}

// computePreviewStripEdits derives the exact edits needed to remove all shared
// values from previewEnvID's live store state:
//   - "shared-values" from Environment.preview.capabilities;
//   - connection links (l.GetConnection() != "") and connection-backed vars/secrets;
//   - secrets not generated by previewEnvID's own intra-environment links;
//   - hidden inline env keys on preview services (keys absent from ShownEnv);
//   - service bindings referencing stripped secrets or connection-backed variables.
//
// Plain variables, shown inline env values, and secrets generated by the
// preview's own intra-environment links are always kept. Both
// PreviewHoldsSourceSharedValues and PlanPreviewStripSharedValues derive from
// this single function so detection and stripping cannot drift.
func (e *Engine) computePreviewStripEdits(ctx context.Context, tx *store.Tx, previewEnvID string) (envRec store.Resource, previewSpec *resourcev1.Environment, edits []Edit, envLive bool, err error) {
	envRec, err = tx.GetResourceByID(ctx, previewEnvID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return store.Resource{}, nil, nil, false, nil
		}
		return store.Resource{}, nil, nil, false, err
	}
	if envRec.Kind != string(scope.EnvironmentKind) || envRec.Spec == nil {
		return envRec, nil, nil, false, nil
	}
	previewSpec = &resourcev1.Environment{}
	if err := proto.Unmarshal(envRec.Spec, previewSpec); err != nil {
		return envRec, nil, nil, false, err
	}
	ps := previewSpec.GetPreview()
	if ps == nil {
		return envRec, previewSpec, nil, false, nil
	}

	if slices.Contains(ps.GetCapabilities(), "shared-values") {
		strippedEnv := proto.CloneOf(previewSpec)
		var strippedCaps []string
		for _, c := range strippedEnv.GetPreview().GetCapabilities() {
			if c != "shared-values" {
				strippedCaps = append(strippedCaps, c)
			}
		}
		if len(strippedCaps) == 0 {
			strippedCaps = []string{"deploy"}
		}
		strippedEnv.Preview.Capabilities = strippedCaps
		edits = append(edits, Edit{
			Ref:          resource.Ref{Kind: scope.EnvironmentKind, Scope: envRec.Scope, Name: envRec.Name},
			Spec:         strippedEnv,
			ID:           envRec.ID,
			Base:         envRec.Revision,
			previewOwned: true,
		})
	}

	passwords, err := previewGeneratedPasswords(ctx, tx, previewEnvID, ps.GetGeneration())
	if err != nil {
		return envRec, previewSpec, nil, true, err
	}
	services, err := tx.ListResources(ctx, previewEnvID, string(service.Kind))
	if err != nil {
		return envRec, previewSpec, nil, true, err
	}
	var dropEdits []Edit

	links, err := tx.ListResources(ctx, previewEnvID, "link")
	if err != nil {
		return envRec, previewSpec, nil, true, err
	}
	for i := range links {
		r := links[i]
		if r.Spec == nil {
			continue
		}
		var l resourcev1.Link
		if proto.Unmarshal(r.Spec, &l) != nil {
			continue
		}
		if l.GetConnection() != "" {
			dropEdits = append(dropEdits, Edit{
				Ref:          resource.Ref{Kind: "link", Scope: previewEnvID, Name: r.Name},
				Spec:         nil,
				ID:           r.ID,
				Base:         r.Revision,
				previewOwned: true,
			})
		}
	}

	ownLinkSecrets := map[string]bool{}
	secrets, err := tx.ListResources(ctx, previewEnvID, string(variable.SecretKind))
	if err != nil {
		return envRec, previewSpec, nil, true, err
	}
	for i := range secrets {
		r := secrets[i]
		if r.Spec == nil {
			continue
		}
		if change, generated := passwords[r.ID]; generated && change == r.ChangeID {
			ownLinkSecrets[r.Name] = true
		} else {
			dropEdits = append(dropEdits, Edit{
				Ref:          resource.Ref{Kind: variable.SecretKind, Scope: previewEnvID, Name: r.Name},
				Spec:         nil,
				ID:           r.ID,
				Base:         r.Revision,
				previewOwned: true,
			})
		}
	}

	droppedVars := map[string]bool{}
	vars, err := tx.ListResources(ctx, previewEnvID, string(variable.VariableKind))
	if err != nil {
		return envRec, previewSpec, nil, true, err
	}
	for i := range vars {
		r := vars[i]
		if r.Spec == nil {
			continue
		}
		dec, derr := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if derr != nil {
			return envRec, previewSpec, nil, true, derr
		}
		vs, _ := dec.(*resourcev1.Variable)
		if vs != nil && vs.GetFrom().GetConnection() != nil {
			droppedVars[r.Name] = true
			dropEdits = append(dropEdits, Edit{
				Ref:          resource.Ref{Kind: variable.VariableKind, Scope: previewEnvID, Name: r.Name},
				Spec:         nil,
				ID:           r.ID,
				Base:         r.Revision,
				previewOwned: true,
			})
		}
	}

	var serviceEdits []Edit
	for i := range services {
		r := services[i]
		if r.Spec == nil {
			continue
		}
		dec, derr := e.decode(ctx, tx, store.InRevision(r.ID, r.Kind, r.Revision), r.Spec)
		if derr != nil {
			return envRec, previewSpec, nil, true, derr
		}
		svc, ok := dec.(*resourcev1.Service)
		if !ok || svc == nil {
			continue
		}
		dst := proto.CloneOf(svc)
		svcChanged := false
		if app := dst.GetApp(); app != nil && len(app.GetEnv()) > 0 {
			shown := make(map[string]bool, len(dst.GetShownEnv()))
			for _, k := range dst.GetShownEnv() {
				shown[k] = true
			}
			for k := range app.GetEnv() {
				if !shown[k] {
					delete(app.Env, k)
					svcChanged = true
				}
			}
		}
		for as, secName := range dst.GetSecrets() {
			actual := cmp.Or(secName, as)
			if !ownLinkSecrets[actual] {
				delete(dst.Secrets, as)
				svcChanged = true
			}
		}
		for as, varName := range dst.GetVariables() {
			actual := cmp.Or(varName, as)
			if droppedVars[actual] {
				delete(dst.Variables, as)
				svcChanged = true
			}
		}
		if svcChanged {
			servers, perr := tx.Placement(ctx, r.ID, r.Revision)
			if perr != nil {
				return envRec, previewSpec, nil, true, perr
			}
			serviceEdits = append(serviceEdits, Edit{
				Ref:          resource.Ref{Kind: service.Kind, Scope: previewEnvID, Name: r.Name},
				Spec:         dst,
				ID:           r.ID,
				Base:         r.Revision,
				Servers:      servers,
				Run:          true,
				previewOwned: true,
			})
		}
	}

	slices.SortFunc(serviceEdits, func(a, b Edit) int { return cmp.Compare(a.Ref.Name, b.Ref.Name) })
	slices.SortFunc(dropEdits, func(a, b Edit) int {
		if c := cmp.Compare(a.Ref.Kind, b.Ref.Kind); c != 0 {
			return c
		}
		return cmp.Compare(a.Ref.Name, b.Ref.Name)
	})
	edits = append(edits, serviceEdits...)
	edits = append(edits, dropEdits...)
	return envRec, previewSpec, edits, true, nil
}

// PlanPreviewStripSharedValues plans removing all shared values from a live
// preview environment after its source environment became protected (ADR 0139, section 7).
func (e *Engine) PlanPreviewStripSharedValues(ctx context.Context, req PreviewStripSharedValuesRequest) (*Plan, error) {
	if req.PreviewEnvID == "" {
		return nil, fault.New(ErrInvalid, "choose the preview to remove shared values from")
	}
	if err := e.backfillPreviewCredentials(ctx, req.PreviewEnvID); err != nil {
		return nil, err
	}
	var (
		previewEnv  store.Resource
		previewSpec *resourcev1.Environment
		srcEnv      store.Resource
		srcSpec     resourcev1.Environment
		edits       []Edit
		serverName  string
	)
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		var envLive bool
		var err error
		previewEnv, previewSpec, edits, envLive, err = e.computePreviewStripEdits(ctx, tx, req.PreviewEnvID)
		if err != nil {
			return err
		}
		if !envLive {
			if previewEnv.ID != "" && previewEnv.Spec != nil && previewSpec.GetPreview() == nil {
				return fault.New(ErrInvalid, "environment %s is not a preview environment", previewEnv.Name)
			}
			return fault.New(ErrNotFound, "preview environment %s was not found", req.PreviewEnvID)
		}
		srcEnv, err = tx.GetResourceByID(ctx, previewSpec.GetPreview().GetSourceEnvironmentId())
		if err != nil || srcEnv.Spec == nil {
			return fault.New(ErrNotFound, "source environment for preview %s was not found", previewEnv.Name)
		}
		if err := proto.Unmarshal(srcEnv.Spec, &srcSpec); err != nil {
			return err
		}
		if pol := srcSpec.GetPreviews(); pol != nil && pol.GetServer() != "" {
			if srv, err := tx.GetServer(ctx, pol.GetServer()); err == nil {
				serverName = srv.Name
			} else {
				serverName = pol.GetServer()
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	policy := srcSpec.GetPreviews()
	if policy == nil || policy.GetServer() == "" {
		return nil, fault.New(ErrInvalid, "preview policy on %s has no preview server configured", srcEnv.Name)
	}
	if err := e.checkPreviewAgent(policy.GetServer(), serverName); err != nil {
		return nil, err
	}
	if len(edits) == 0 {
		return &Plan{}, nil
	}
	ps := previewSpec.GetPreview()
	sourceName := cmp.Or(req.SourceName, srcEnv.Name)
	summary := fmt.Sprintf("Remove shared values from preview %s after %s became protected", previewEnv.Name, sourceName)
	prop := Proposal{
		Summary: summary,
		SummaryMessage: changesummary.New(changesummary.RemovePreviewSharedValues, map[string]string{
			"preview": previewEnv.Name,
			"source":  sourceName,
		}),
		Actor:                    cmp.Or(req.By.Actor, SystemActor),
		Via:                      cmp.Or(req.By.Via, ViaAutomatic),
		Edits:                    edits,
		previewProvenance:        &previewProvenanceMeta{EnvironmentID: previewEnv.ID, Generation: ps.GetGeneration()},
		previewStripSharedValues: true,
	}
	return e.propose(ctx, prop, "", true)
}

// PreviewHoldsSourceSharedValues reports whether previewEnvID is live and holds
// any shared value that PlanPreviewStripSharedValues would actually remove. It
// reports both true when the preview can't be read.
// Derived directly from computePreviewStripEdits so detection and stripping
// cannot drift.
func (e *Engine) PreviewHoldsSourceSharedValues(ctx context.Context, previewEnvID, _ string) (envLive, holdsShared bool) {
	if e == nil || e.db == nil || previewEnvID == "" {
		return false, false
	}
	if err := e.backfillPreviewCredentials(ctx, previewEnvID); err != nil {
		return true, true
	}
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		_, _, edits, live, err := e.computePreviewStripEdits(ctx, tx, previewEnvID)
		if err != nil {
			return err
		}
		envLive = live
		holdsShared = len(edits) > 0
		return nil
	}); err != nil {
		// Fail closed: a preview that can't be read is treated as still holding
		// shared values, so the owed strip stays recorded and is retried.
		e.logger.WarnContext(ctx, "can't read preview to check for shared values; will retry",
			"environment", previewEnvID, "error", err)
		return true, true
	}
	return envLive, holdsShared
}

// Strip, teardown and retries share the same slot until the acknowledgement
// is durable. Recheck after claiming it: an older plan may still list a
// credential another caller already revoked.
func (e *Engine) revokePreviewCredential(ctx context.Context, rc previewRevokeCredential) error {
	_, err, _ := e.previewRevocations.Do(rc.ResourceID, func() (any, error) {
		var row store.PreviewResource
		if err := e.db.View(ctx, func(tx *store.Tx) error {
			var err error
			row, err = tx.GetPreviewResource(ctx, rc.ResourceID)
			return err
		}); err != nil || row.CredentialRef == "" {
			return nil, err
		}
		if row.CredentialRef != rc.CredentialRef {
			return nil, errors.New("the preview credential has changed")
		}
		if e.previewCreds == nil {
			return nil, errors.New("the preview credential provider is unavailable")
		}
		if err := e.previewCreds.Revoke(ctx, cmp.Or(row.ConnectionName, rc.ConnectionName), row.CredentialRef); err != nil && !errors.Is(err, ErrPreviewCredentialAlreadyRevoked) {
			return nil, err
		}
		return nil, e.db.Update(ctx, func(tx *store.Tx) error {
			return tx.ClearPreviewResourceCredential(ctx, rc.ResourceID)
		})
	})
	return err
}

// RetryPreviewCredentialRevocations retries failed strip and teardown
// revocations and returns how many still need a retry.
func (e *Engine) RetryPreviewCredentialRevocations(ctx context.Context, envID string, gen uint32) (int, error) {
	if e == nil || e.db == nil || envID == "" {
		return 0, nil
	}
	if err := e.backfillPreviewCredentials(ctx, envID); err != nil {
		return 0, err
	}
	var pending []store.PreviewResource
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		rows, err := tx.ListPreviewResources(ctx, envID, gen)
		if err != nil {
			return err
		}
		// Older teardowns recorded only a preview-wide warning. A live
		// generation can still have unrelated credentials in use.
		p, err := tx.GetPreviewByEnvironment(ctx, envID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		teardown := p.Generation == gen && p.WaitingReasonCode == "credential_revoke_failed"
		for i := range rows {
			if rows[i].CredentialRef != "" && (rows[i].RevokePending || teardown) {
				pending = append(pending, rows[i])
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if len(pending) == 0 {
		return 0, nil
	}
	if e.previewCreds == nil {
		return len(pending), nil
	}
	remaining := 0
	for i := range pending {
		pr := &pending[i]
		rc := previewRevokeCredential{ResourceID: pr.ResourceID, ConnectionName: cmp.Or(pr.ConnectionName, pr.Name), CredentialRef: pr.CredentialRef}
		if err := e.revokePreviewCredential(ctx, rc); err != nil {
			e.logger.DebugContext(ctx, "retry revoking preview integration credential failed; will retry automatically",
				"connection", rc.ConnectionName, "error", err)
			remaining++
		}
	}
	return remaining, nil
}

// PlanStripSharedValuesForSource plans removing shared values from every live
// preview environment built from sourceEnvID that currently holds shared values
// (ADR 0139, section 7).
func (e *Engine) PlanStripSharedValuesForSource(ctx context.Context, sourceEnvID string, by By) ([]*Plan, error) {
	var (
		sourceName string
		targets    []string
	)
	if err := e.db.View(ctx, func(tx *store.Tx) error {
		if r, err := tx.GetResourceByID(ctx, sourceEnvID); err == nil {
			sourceName = r.Name
		}
		envs, err := tx.ListKind(ctx, string(scope.EnvironmentKind))
		if err != nil {
			return err
		}
		for i := range envs {
			if envs[i].Spec == nil {
				continue
			}
			var es resourcev1.Environment
			if proto.Unmarshal(envs[i].Spec, &es) != nil {
				continue
			}
			ps := es.GetPreview()
			if ps == nil || ps.GetSourceEnvironmentId() != sourceEnvID {
				continue
			}
			_, _, edits, live, err := e.computePreviewStripEdits(ctx, tx, envs[i].ID)
			if err == nil && live && len(edits) > 0 {
				targets = append(targets, envs[i].ID)
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	var plans []*Plan
	for _, envID := range targets {
		p, err := e.PlanPreviewStripSharedValues(ctx, PreviewStripSharedValuesRequest{
			PreviewEnvID: envID,
			SourceName:   sourceName,
			By:           by,
		})
		if err != nil {
			return plans, err
		}
		if p != nil && !p.Empty() {
			plans = append(plans, p)
		}
	}
	return plans, nil
}

// stripOpenPreviewSharedOnProtection clears open-made shared_value_ids from an
// Environment spec transitioning from open to protected, and returns a plan Note.
func stripOpenPreviewSharedOnProtection(ctx context.Context, tx *store.Tx, items []item) []Note {
	var notes []Note
	for i := range items {
		it := &items[i]
		if it.ref.Kind != scope.EnvironmentKind || it.current == nil || it.spec == nil {
			continue
		}
		before, okB := it.current.(*resourcev1.Environment)
		after, okA := it.spec.(*resourcev1.Environment)
		if !okB || !okA {
			continue
		}
		if scope.Protected(it.ref.Name, before) || !scope.Protected(it.ref.Name, after) {
			continue
		}
		pol := after.GetPreviews()
		if pol == nil || len(pol.GetSharedValueIds()) == 0 {
			continue
		}
		var kept []string
		dropped := 0
		for _, mid := range pol.GetSharedValueIds() {
			row, err := tx.GetPreviewSharedValue(ctx, mid)
			if err == nil && row.RevokedAt == nil && row.SourceProtected {
				kept = append(kept, mid)
			} else {
				dropped++
			}
		}
		if dropped > 0 {
			cloned := proto.CloneOf(after)
			cloned.Previews.SharedValueIds = kept
			it.spec = cloned
			notes = append(notes, Note{
				Reason:  "preview_shared_values_revoked",
				Ref:     it.ref,
				Names:   []string{it.ref.Name},
				Message: fmt.Sprintf("Protecting %s stops %d preview sharing mark(s) made while it was open and plans removing shared values from active previews.", it.ref.Name, dropped),
			})
		}
	}
	return notes
}

// newlyProtectedEnvironments returns IDs of environments transitioning from open
// to protected in items.
func newlyProtectedEnvironments(items []item) []string {
	var out []string
	for i := range items {
		it := &items[i]
		if it.ref.Kind != scope.EnvironmentKind || it.current == nil || it.spec == nil || it.id == "" {
			continue
		}
		before, okB := it.current.(*resourcev1.Environment)
		after, okA := it.spec.(*resourcev1.Environment)
		if !okB || !okA {
			continue
		}
		if !scope.Protected(it.ref.Name, before) && scope.Protected(it.ref.Name, after) {
			out = append(out, it.id)
		}
	}
	return out
}

// A strip only revokes credentials for links it actually deletes. As with
// teardown, take the provider and credential from this generation's provenance.
func (e *Engine) previewStripCredentials(ctx context.Context, meta *previewProvenanceMeta, items []item) ([]previewRevokeCredential, error) {
	prov := map[string]store.PreviewResource{}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for i := range items {
			it := &items[i]
			if it.ref.Kind != linkKind || it.ref.Scope != meta.EnvironmentID || it.spec != nil {
				continue
			}
			row, err := tx.GetPreviewResource(ctx, it.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if row.EnvironmentID == meta.EnvironmentID && row.Generation == meta.Generation && row.Kind == string(linkKind) {
				prov[row.ResourceID] = row
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return previewProvenanceRevocations(prov), nil
}

// previewRevokeCredential is one verified per-preview integration credential
// to revoke on a strip or teardown, from engine-written provenance (ADR 0139).
type previewRevokeCredential struct {
	ResourceID     string `json:"resource_id"`
	ConnectionName string `json:"connection_name"`
	CredentialRef  string `json:"credential_ref"`
}

func previewProvenanceRevocations(prov map[string]store.PreviewResource) []previewRevokeCredential {
	var out []previewRevokeCredential
	for id := range prov {
		pr := prov[id]
		if pr.CredentialRef == "" {
			continue
		}
		out = append(out, previewRevokeCredential{
			ResourceID:     pr.ResourceID,
			ConnectionName: cmp.Or(pr.ConnectionName, pr.Name),
			CredentialRef:  pr.CredentialRef,
		})
	}
	slices.SortFunc(out, func(a, b previewRevokeCredential) int {
		return cmp.Compare(a.ResourceID, b.ResourceID)
	})
	return out
}
