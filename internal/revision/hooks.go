// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"google.golang.org/protobuf/proto"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/control/place"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// A deploy-on-push hook acts for the person who made it (ADR 0046): what the
// engine keeps of that.

// forgetHooks deletes the deploy-on-push hook of a resource change deletes, with
// a line in the audit log for each, as turning one off has.
func forgetHooks(ctx context.Context, tx *store.RevisionTx, resourceID, changeID string, by By, at time.Time, appRemoved bool) error {
	gone, err := tx.DeleteGitHooksFor(ctx, resourceID)
	if err != nil {
		return err
	}
	for i := range gone {
		if err := tx.RecordGitHookRevision(ctx, changeID, gone[i].ID, resourceID, "delete"); err != nil {
			return err
		}
		reason := " deleted as its app changed source, in "
		if appRemoved {
			reason = " deleted with its app, in "
		}
		if err := tx.RecordEvent(ctx, store.Event{
			ID: id.New(id.Event), At: at, Actor: by.Actor, Surface: by.Via, Action: "git_hook.delete",
			Subject: gone[i].UserID, Target: resourceID, Detail: "hook " + gone[i].ID + reason + changeID,
		}); err != nil {
			return err
		}
	}
	return nil
}

// isHook reports a caller's token that is a deploy-on-push hook's stand-in, by
// its ID, so a refusal names the hook, not an API token (ADR 0071).
func isHook(tokenID string) bool {
	return strings.HasPrefix(tokenID, id.GitHook+"_")
}

// actsFor is who a change by actor acts for, to record on it: a deploy-on-push
// hook's maker, who is the caller its steps carry, or nobody for any other actor.
func actsFor(ctx context.Context, actor string) string {
	if !strings.HasPrefix(actor, "hook:") {
		return ""
	}
	if caller, ok := place.CallerFrom(ctx); ok {
		return caller.UserID
	}
	return ""
}

// GitHookEdit is the sealed plan's non-secret provider intent. Credentials are
// generated only when the proposer applies the plan.
type GitHookEdit struct {
	ServiceID, Action, Mode, Role, Connection, URLPrefix, HookID, PreviousRole string
	Base                                                                       int
	SecretAt                                                                   time.Time
	Generation                                                                 int64
	Registration                                                               *store.GitHookRegistration
	Resumes                                                                    []GitHookResume `json:",omitempty"`
}

type hookPlanContextKey struct{}

// WithGitHookPlan binds the auth package's credential mutation to its review.
func WithGitHookPlan(ctx context.Context, planID string) context.Context {
	return context.WithValue(ctx, hookPlanContextKey{}, planID)
}

func readGitHookPlan(ctx context.Context, tx *store.Tx, changeID, actor, serviceID, action string) (store.Change, *Plan, error) {
	if changeID == "" {
		return store.Change{}, nil, fault.New(ErrStale, "review the webhook plan before applying. From the CLI, run it with --review-hook, then pass --plan-id")
	}
	c, err := tx.GetChange(ctx, changeID)
	if err != nil {
		return c, nil, err
	}
	var plan Plan
	if err := json.Unmarshal(c.Plan, &plan); err != nil {
		return c, nil, err
	}
	edit := plan.GitHook
	if c.State != store.ChangePlanned || c.Actor != actor || edit == nil ||
		edit.ServiceID != serviceID || edit.Action != action {
		return c, nil, fault.New(ErrStale, "this webhook plan cannot be applied. Review it again")
	}
	return c, &plan, nil
}

// GitHookPlan reads a review belonging to this caller for the requested action.
func (e *Engine) GitHookPlan(ctx context.Context, changeID, actor, serviceID, action string) (GitHookEdit, error) {
	var edit GitHookEdit
	err := e.db.View(ctx, func(tx *store.Tx) error {
		_, plan, err := readGitHookPlan(ctx, tx, changeID, actor, serviceID, action)
		if err == nil {
			edit = *plan.GitHook
		}
		return err
	})
	return edit, err
}

// PlanGitHook saves the review before any credential or provider work changes.
func (e *Engine) PlanGitHook(ctx context.Context, actor string, app store.Resource, edit GitHookEdit) (*Plan, error) {
	now, change := e.now(), id.New(id.Change)
	edit.ServiceID, edit.Base = app.ID, app.Revision
	via := gitHookSurface(ctx)
	var plan *Plan
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		prior, err := tx.GitHookOf(ctx, app.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if edit.HookID == "" {
			edit.HookID, edit.SecretAt, edit.PreviousRole = prior.ID, prior.SecretAt, prior.Role
			if edit.Mode == "" {
				edit.Mode = prior.Via
			}
		} else if prior.ID == edit.HookID {
			edit.SecretAt = prior.SecretAt
		}
		if edit.Action == "create" && prior.ID != "" {
			return store.ErrConflict
		}
		if edit.HookID != "" {
			r, err := tx.GitHookRegistration(ctx, edit.HookID)
			if err == nil {
				edit.Generation = r.Generation
				if edit.Action == "resume" {
					resume, err := describeGitHookResume(ctx, tx.Tx, &r)
					if err != nil {
						return err
					}
					edit.Resumes, edit.Connection = []GitHookResume{resume}, resume.Connection
				}
				if edit.Action == "rotate" && r.Held {
					return fault.New(ErrStale, "this GitLab webhook is on hold. Resume it before rotating its secret")
				}
				if edit.Action == "rotate" && r.Generation != r.SyncedGeneration {
					return fault.New(ErrStale, "resolve the current GitLab webhook change before rotating")
				}
			} else if !errors.Is(err, store.ErrNotFound) {
				return err
			}
		}
		if edit.Action == "resume" && len(edit.Resumes) == 0 {
			return fault.New(ErrStale, "the GitLab webhook is gone. Review the current work")
		}
		words := changesummary.New(changesummary.GitHook, map[string]string{"verb": edit.Action, "name": app.Name})
		summary := changesummary.English(words)
		ref := resource.Ref{Kind: resource.Kind(app.Kind), Scope: app.Scope, Name: app.Name}
		plan = &Plan{
			Change: change, Summary: summary, SummaryMessage: words, Fingerprint: change, GitHook: &edit,
			Notes: []Note{{
				Reason: "git_hook_lifecycle", Message: gitHookPlanEffect(edit.Action, edit.Mode), Ref: ref,
				Names: []string{edit.Action, edit.Mode}, Named: true,
			}},
			Resources: []ResourcePlan{{
				ID: app.ID, Ref: ref, Action: resource.ActionUpdate,
				NoUndo: "A webhook change cannot restore old credentials. Review deploy on push from the app's source.",
			}},
		}
		if len(edit.Resumes) != 0 {
			plan.Notes = []Note{edit.Resumes[0].note()}
		}
		return saveGitHookPlan(ctx, tx, plan, actor, via, now, []store.Resource{app})
	})
	return plan, err
}

func saveGitHookPlan(ctx context.Context, tx *store.RevisionTx, plan *Plan, actor, via string, now time.Time, apps []store.Resource) error {
	c := store.Change{
		ID: plan.Change, Summary: plan.Summary, Actor: actor, State: store.ChangePlanned, CreatedAt: now, ProposedVia: via,
		Fingerprint: plan.Fingerprint, FingerprintScheme: fingerprintKeyed,
	}
	for _, app := range apps {
		c.Items = append(c.Items, store.ChangeItem{ResourceID: app.ID, Kind: app.Kind, Scope: app.Scope, Name: app.Name, BaseRevision: app.Revision})
	}
	var err error
	if c.Plan, err = json.Marshal(plan); err != nil {
		return err
	}
	return tx.CreateChange(ctx, c)
}

// RecordGitHookChange applies only the reviewed intent and records the local
// credential mutation and provider intent in one transaction.
func (e *Engine) RecordGitHookChange(ctx context.Context, actor, serviceID, action, _ string, _ int, write func(*store.Tx) error) error {
	change, _ := ctx.Value(hookPlanContextKey{}).(string)
	now, via := e.now(), gitHookSurface(ctx)
	return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		c, plan, err := readGitHookPlan(ctx, tx.Tx, change, actor, serviceID, action)
		if err != nil {
			return err
		}
		edit := plan.GitHook
		app, err := tx.GetResourceByID(ctx, serviceID)
		if err != nil {
			return err
		}
		if app.Revision != edit.Base {
			return fault.New(ErrStale, "the app changed. Review deploy on push again")
		}
		previous, err := tx.GitHookOf(ctx, serviceID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if action != "resume" && action != "retry" && action != "forget" &&
			(previous.ID != edit.HookID || !previous.SecretAt.Equal(edit.SecretAt) || previous.Role != edit.PreviousRole) {
			return fault.New(ErrStale, "the webhook changed. Review deploy on push again")
		}
		if edit.Generation != 0 {
			reg, err := tx.GitHookRegistration(ctx, edit.HookID)
			if err != nil {
				return err
			}
			if reg.Generation != edit.Generation || action == "rotate" && (reg.Held || reg.Generation != reg.SyncedGeneration) {
				return fault.New(ErrStale, "the GitLab webhook changed. Review deploy on push again")
			}
		}
		if edit.Registration != nil {
			conn, err := tx.GetResourceByID(ctx, edit.Registration.ConnectionID)
			if err != nil {
				return err
			}
			if conn.Spec == nil || conn.Revision != edit.Registration.ConnectionRevision {
				return fault.New(ErrStale, "the GitLab connection changed. Review deploy on push again")
			}
		}
		if action == "resume" {
			if err := checkGitHookResumes(ctx, tx.Tx, edit.Resumes); err != nil {
				return err
			}
		}
		if err := tx.StartApplying(ctx, change, actor, via, []byte(`{"steps":[]}`), now); err != nil {
			return err
		}
		if err := write(tx.Tx); err != nil {
			return err
		}
		hookID := edit.HookID
		if action == "create" || action == "manual" {
			hook, err := tx.GitHookOf(ctx, serviceID)
			if err != nil {
				return err
			}
			hookID = hook.ID
		}
		if err := tx.RecordGitHookRevision(ctx, change, hookID, serviceID, action); err != nil {
			return err
		}
		return finishGitHookChange(ctx, tx, c, actor, via, now)
	})
}

func finishGitHookChange(ctx context.Context, tx *store.RevisionTx, c store.Change, actor, via string, now time.Time) error {
	if err := tx.SetChangeState(ctx, c.ID, store.ChangeApplied, "", now); err != nil {
		return err
	}
	return tx.RecordEvent(ctx, store.Event{
		ID: id.New(id.Event), At: now, Actor: actor, Surface: via, Action: "change.applied", Subject: c.ID, Detail: c.Summary,
	})
}

func gitHookSurface(ctx context.Context) string {
	if caller, ok := place.CallerFrom(ctx); ok && caller.TokenID == "" {
		return ViaPanel
	}
	return ViaAPI
}

func gitHookPlanEffect(action, mode string) string {
	switch action {
	case "retry":
		return "Dockwell retries the GitLab webhook change."
	case "forget":
		return "Dockwell forgets this removal. Remove the webhook in GitLab to stop deliveries there."
	case "manual":
		return "Dockwell retires the GitLab webhook and gives you a new URL and one-time secret."
	case "role":
		if mode == store.RoleAdmin {
			return "Pushes can deploy into protected environments without waiting for approval."
		}
		return "Pushes wait for approval in protected environments."
	case "create":
		if mode == "gitlab" {
			return "Dockwell registers a push webhook in GitLab with TLS verification."
		}
		return "Pushes to the app's branch can plan a deploy."
	case "rotate":
		if mode == "gitlab" {
			return "Dockwell updates the GitLab webhook with a new secret."
		}
		return "The old secret stops working. Copy the new secret to the repository webhook."
	default:
		if mode == "gitlab" {
			return "Dockwell refuses further deliveries and removes the webhook from GitLab."
		}
		return "Dockwell refuses further deliveries."
	}
}

func gitHookSourceChanged(current, desired proto.Message) bool {
	before, ok := current.(*resourcev1.Service)
	if !ok || before.GetBuild().GetGit() == nil {
		return false
	}
	after, _ := desired.(*resourcev1.Service)
	from, to := before.GetBuild().GetGit(), after.GetBuild().GetGit()
	return to == nil || from.GetUrl() != to.GetUrl() ||
		strings.TrimPrefix(from.GetRef(), "refs/heads/") != strings.TrimPrefix(to.GetRef(), "refs/heads/")
}

func (e *Engine) gitHookNotes(ctx context.Context, items []item, notes []Note) ([]Note, error) {
	var changing []*item
	for i := range items {
		it := &items[i]
		if it.id != "" && gitHookSourceChanged(it.current, it.spec) {
			changing = append(changing, it)
		}
	}
	if len(changing) == 0 {
		return notes, nil
	}
	err := e.db.View(ctx, func(tx *store.Tx) error {
		for _, it := range changing {
			hook, err := tx.GitHookOf(ctx, it.id)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			message := "Deploy on push turns off for this source."
			if hook.Via == store.ViaGitLab {
				message = "Deploy on push turns off for this source. Dockwell removes its webhook from GitLab."
			}
			notes = append(notes, Note{Reason: "git_hook_source_changed", Message: message, Ref: it.ref, Names: []string{hook.Via}, Named: true})
		}
		return nil
	})
	return notes, err
}
