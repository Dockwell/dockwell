// SPDX-License-Identifier: AGPL-3.0-only

package revision

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/dockwell/dockwell/internal/changesummary"
	"github.com/dockwell/dockwell/internal/fault"
	"github.com/dockwell/dockwell/internal/id"
	"github.com/dockwell/dockwell/internal/resource"
	"github.com/dockwell/dockwell/internal/store"
)

// GitHookResume records the provider work reviewed for one held webhook.
type GitHookResume struct {
	HookID, ServiceID, ServiceName, Connection, Project, Action string
	ServiceRemoved                                              bool
	Generation                                                  int64
	ConnectionRevision                                          int
}

func describeGitHookResume(ctx context.Context, tx *store.Tx, reg *store.GitHookRegistration) (GitHookResume, error) {
	if !reg.Held {
		return GitHookResume{}, fault.New(ErrStale, "the GitLab webhook is no longer on hold. Review the current work")
	}
	resume := GitHookResume{
		HookID: reg.HookID, ServiceID: reg.ServiceID, Project: reg.ProjectPath, Generation: reg.Generation,
		Connection: reg.InstanceURL, Action: "register",
	}
	conn, err := tx.GetResourceByID(ctx, reg.ConnectionID)
	if err == nil {
		resume.Connection, resume.ConnectionRevision = conn.Name, conn.Revision
	} else if !errors.Is(err, store.ErrNotFound) {
		return resume, err
	}
	app, err := tx.GetResourceByID(ctx, reg.ServiceID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return resume, err
	}
	resume.ServiceName, resume.ServiceRemoved = app.Name, app.Spec == nil
	switch {
	case reg.Removing:
		resume.Action = "remove"
	case reg.InSync():
		resume.Action = "keep"
	case reg.HasPendingSecret:
		resume.Action = "rotate"
	}
	return resume, nil
}

func (r GitHookResume) note() Note {
	var message string
	switch r.Action {
	case "keep":
		message = fmt.Sprintf("Dockwell lifts the hold for %s and leaves the webhook in GitLab as it is.", r.Project)
	case "remove":
		message = fmt.Sprintf("Dockwell removes the webhook from %s on GitLab.", r.Project)
	case "rotate":
		message = fmt.Sprintf("Dockwell sends this control plane's pending secret to %s on GitLab. Another control plane using the old secret will stop accepting pushes.", r.Project)
	default:
		message = fmt.Sprintf("Dockwell registers the webhook on %s in GitLab, or replaces the secret on the one already there. A control plane still using the old secret will stop accepting pushes.", r.Project)
	}
	return Note{Reason: "git_hook_resume", Message: message, Names: []string{r.Action, r.Project, r.Connection}, Named: true}
}

func checkGitHookResumes(ctx context.Context, tx *store.Tx, resumes []GitHookResume) error {
	if len(resumes) == 0 {
		return fault.New(ErrStale, "review which GitLab webhooks will resume before applying")
	}
	for _, expected := range resumes {
		reg, err := tx.GitHookRegistration(ctx, expected.HookID)
		if err != nil {
			return err
		}
		current, err := describeGitHookResume(ctx, tx, &reg)
		if err != nil {
			return err
		}
		if current != expected {
			return fault.New(ErrStale, "the GitLab webhook work changed. Review it again")
		}
	}
	return nil
}

// PlanGitHookResumes records every held webhook in one install-wide review.
func (e *Engine) PlanGitHookResumes(ctx context.Context, actor string) (*Plan, error) {
	now, change := e.now(), id.New(id.Change)
	edit := &GitHookEdit{Action: "resume_all", Mode: store.ViaGitLab}
	words := changesummary.New(changesummary.GitHook, map[string]string{"verb": edit.Action})
	plan := &Plan{Change: change, Fingerprint: change, GitHook: edit, SummaryMessage: words, Summary: changesummary.English(words)}
	err := e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		held, err := tx.HeldGitHookRegistrations(ctx)
		if err != nil {
			return err
		}
		if len(held) == 0 {
			return fault.New(ErrStale, "there are no GitLab webhooks on hold")
		}
		apps := make([]store.Resource, 0, len(held))
		seen := make(map[string]bool, len(held))
		for i := range held {
			reg := &held[i]
			resume, err := describeGitHookResume(ctx, tx.Tx, reg)
			if err != nil {
				return err
			}
			edit.Resumes = append(edit.Resumes, resume)
			plan.Notes = append(plan.Notes, resume.note())
			if seen[reg.ServiceID] {
				continue
			}
			seen[reg.ServiceID] = true
			app, err := tx.GetResourceByID(ctx, reg.ServiceID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			apps = append(apps, app)
			plan.Resources = append(plan.Resources, ResourcePlan{
				ID: app.ID, Ref: resource.Ref{Kind: resource.Kind(app.Kind), Scope: app.Scope, Name: app.Name}, Action: resource.ActionUpdate,
				NoUndo: "A webhook change cannot restore old credentials. Review deploy on push from the app's source.",
			})
		}
		connection := edit.Resumes[0].Connection
		if !slices.ContainsFunc(edit.Resumes, func(resume GitHookResume) bool { return resume.Connection != connection }) {
			edit.Connection = connection
		}
		return saveGitHookPlan(ctx, tx, plan, actor, gitHookSurface(ctx), now, apps)
	})
	return plan, err
}

// ApplyGitHookResumes lifts the reviewed holds together. The worker observes
// them only after the transaction commits.
func (e *Engine) ApplyGitHookResumes(ctx context.Context, actor, change string, overlapUntil time.Time) error {
	now, via := e.now(), gitHookSurface(ctx)
	return e.db.Revise(ctx, func(tx *store.RevisionTx) error {
		c, plan, err := readGitHookPlan(ctx, tx.Tx, change, actor, "", "resume_all")
		if err != nil {
			return err
		}
		resumes := plan.GitHook.Resumes
		if err := checkGitHookResumes(ctx, tx.Tx, resumes); err != nil {
			return err
		}
		if err := tx.StartApplying(ctx, change, actor, via, []byte(`{"steps":[]}`), now); err != nil {
			return err
		}
		for _, resume := range resumes {
			if err := tx.ResumeGitHookRegistration(ctx, resume.HookID, overlapUntil); err != nil {
				return err
			}
			if err := tx.RecordGitHookRevision(ctx, change, resume.HookID, resume.ServiceID, "resume"); err != nil {
				return err
			}
		}
		return finishGitHookChange(ctx, tx, c, actor, via, now)
	})
}
