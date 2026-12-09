// SPDX-License-Identifier: AGPL-3.0-only

package gitproviders

import (
	"context"
	"errors"
	"net/url"
	"strings"

	resourcev1 "github.com/dockwell/dockwell/gen/dockwell/resource/v1alpha1"
	"github.com/dockwell/dockwell/internal/control/githooks"
	"github.com/dockwell/dockwell/internal/control/gitlab"
	"github.com/dockwell/dockwell/internal/resource/gitlabconnection"
	"github.com/dockwell/dockwell/internal/resource/service"
	"github.com/dockwell/dockwell/internal/store"
)

var _ githooks.GitLabConnections = (*Handler)(nil)

// GitLabPushTarget finds the scoped connection with the most specific path.
func (h *Handler) GitLabPushTarget(ctx context.Context, repoURL, serviceID string) (string, *store.GitHookRegistration, error) {
	var name string
	var target *store.GitHookRegistration
	best := -1
	err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		project, err := projectOf(ctx, tx, serviceID)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		all, err := h.allGitLab(ctx, tx)
		if err != nil {
			return err
		}
		for _, c := range all {
			base, prefix := c.spec.GetInstanceUrl(), c.spec.GetPathPrefix()
			if len(prefix) <= best || !gitlabconnection.Reaches(c.spec, project) {
				continue
			}
			path := gitLabPushProject(base, repoURL)
			if path == "" || !gitlab.MatchesPrefix(path, prefix) {
				continue
			}
			name, best = c.r.Name, len(prefix)
			target = &store.GitHookRegistration{
				ConnectionID: c.r.ID, ConnectionRevision: c.r.Revision, InstanceURL: base, ProjectPath: path,
			}
		}
		return nil
	})
	if target != nil {
		h.mu.Lock()
		check, ok := h.gitlabChecks[target.ConnectionID]
		h.mu.Unlock()
		if ok && check.revision == target.ConnectionRevision &&
			(check.statusScopeMissing || check.capabilities != nil && !check.capabilities.GetPostStatuses()) {
			target.Reason = githooks.GitLabHookScopeMissing
		}
	}
	return name, target, err
}

func gitLabPushProject(base, raw string) string {
	if !service.IsSSHRepository(raw) {
		return gitlab.ProjectPath(base, raw)
	}
	ssh, err := service.ParseSSHRepository(raw)
	web, parseErr := url.Parse(base)
	if err != nil || parseErr != nil || !strings.EqualFold(web.Hostname(), ssh.Host) {
		return ""
	}
	web.Path = strings.TrimRight(web.Path, "/") + "/" + strings.TrimPrefix(ssh.RepoPath, "/")
	return gitlab.ProjectPath(base, web.String())
}

// GitLabPushToken uses the current connection only while its origin and project
// reach still match. Removal can fall back to the sealed revision used at
// registration, at the original origin, to clean up after a connection is gone.
func (h *Handler) GitLabPushToken(ctx context.Context, reg store.GitHookRegistration) (string, error) {
	var token string
	err := h.cfg.DB.View(ctx, func(tx *store.Tx) error {
		conn, err := tx.GetResourceByID(ctx, reg.ConnectionID)
		if err != nil {
			return err
		}
		project := ""
		if !reg.Removing {
			project, err = projectOf(ctx, tx, reg.ServiceID)
			if err != nil {
				return err
			}
		}
		if conn.Spec != nil {
			msg, err := h.cfg.Keeper.Decode(ctx, tx, store.InRevision(conn.ID, conn.Kind, conn.Revision), conn.Spec)
			if err != nil {
				return err
			}
			if spec, ok := msg.(*resourcev1.GitLabConnection); ok && spec.GetInstanceUrl() == reg.InstanceURL &&
				(reg.Removing || gitlabconnection.Reaches(spec, project) && gitlab.MatchesPrefix(reg.ProjectPath, spec.GetPathPrefix())) {
				token = spec.GetToken()
				return nil
			}
		}
		if !reg.Removing {
			return store.ErrNotFound
		}
		rev, err := tx.GetRevision(ctx, conn.ID, reg.ConnectionRevision)
		if err != nil {
			return err
		}
		msg, err := h.cfg.Keeper.Decode(ctx, tx, store.InRevision(conn.ID, conn.Kind, rev.Revision), rev.Spec)
		if err != nil {
			return err
		}
		if spec, ok := msg.(*resourcev1.GitLabConnection); ok && spec.GetInstanceUrl() == reg.InstanceURL {
			token = spec.GetToken()
		}
		return nil
	})
	return token, err
}
