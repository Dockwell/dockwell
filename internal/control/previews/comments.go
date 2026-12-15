// SPDX-License-Identifier: AGPL-3.0-only

package previews

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/dockwell/dockwell/internal/control/github"
	"github.com/dockwell/dockwell/internal/store"
)

// previewCommentMarker returns the hidden HTML marker embedded in a PR's single
// Dockwell preview comment so Dockwell finds and edits it in place even if the
// stored comment_id is lost (ADR 0139, section 6).
func previewCommentMarker(sourceEnvID string, pr uint32) string {
	return fmt.Sprintf("<!-- dockwell-preview:%s:pr:%d -->", sourceEnvID, pr)
}

// syncPreviewComment posts or edits the single Dockwell preview comment for p
// on GitHub when the installation grants pull_requests: write. Best-effort: a
// transient GitHub error or missing permission is logged and never fails preview
// reconciliation or deployment.
func (h *Handler) syncPreviewComment(ctx context.Context, p store.Preview) {
	if h == nil || h.gh == nil || p.PullRequest == 0 || p.BaseRepositoryID == 0 {
		return
	}
	resolved, _, err := h.gh.ResolvePreviewRepo(ctx, p.ProjectID, p.BaseRepositoryID, 0)
	if err != nil || resolved == nil || resolved.App == nil {
		return
	}
	if !github.HasPullRequestsWrite(resolved.Permissions) {
		return
	}
	existingID := p.CommentID
	if existingID == 0 && h.db != nil {
		// Reuse any comment ID already created by an earlier generation of this PR
		// so every pull request keeps exactly one comment edited in place.
		_ = h.db.View(ctx, func(tx *store.Tx) error {
			all, err := tx.ListPreviews(ctx, store.PreviewFilter{
				SourceEnvironmentID: p.SourceEnvironmentID,
				IncludeClosed:       true,
			})
			if err != nil {
				return err
			}
			for i := range all {
				if all[i].PullRequest == p.PullRequest && all[i].CommentID > 0 {
					existingID = all[i].CommentID
					return nil
				}
			}
			return nil
		})
	}

	marker := previewCommentMarker(p.SourceEnvironmentID, p.PullRequest)
	body := h.formatPreviewComment(p, marker)
	got, _, err := resolved.App.UpsertPreviewComment(
		ctx,
		resolved.InstallationID,
		resolved.RepositoryID,
		resolved.FullName,
		p.PullRequest,
		existingID,
		marker,
		body,
	)
	if err != nil {
		h.logger.WarnContext(ctx, "could not update pull request preview comment",
			slog.String("preview", p.ID), slog.Uint64("pr", uint64(p.PullRequest)), slog.String("error", err.Error()))
		return
	}
	if h.db != nil && got.ID > 0 && (got.ID != p.CommentID || got.HTMLURL != p.CommentURL) {
		_ = h.db.Update(ctx, func(tx *store.Tx) error {
			return tx.UpdatePreviewComment(ctx, p.ID, got.ID, got.HTMLURL)
		})
	}
}

func (h *Handler) formatPreviewComment(p store.Preview, marker string) string {
	var b strings.Builder
	b.WriteString(marker)
	b.WriteString("\n### Dockwell preview\n\n")

	commit := shortSHA(cmp.Or(p.Commit, p.HeadCommit))
	head := shortSHA(cmp.Or(p.HeadCommit, p.Commit))
	caps := store.SplitPreviewCapabilities(p.Capabilities)
	hasShared := slices.Contains(caps, "shared-values")

	switch p.State {
	case store.PreviewActive:
		fmt.Fprintf(&b, "**Status:** Active (`%s`)\n", commit)
		if len(p.URLs) > 0 {
			b.WriteString("\n")
			for _, u := range p.URLs {
				fmt.Fprintf(&b, "- %s\n", u)
			}
		}
		if head != "" && commit != "" && head != commit {
			fmt.Fprintf(&b, "\nA newer commit (`%s`) is waiting for approval.\n", head)
		}
	case store.PreviewDeploying:
		fmt.Fprintf(&b, "**Status:** Deploying (`%s`)\n", commit)
	case store.PreviewWaiting:
		fmt.Fprintf(&b, "**Status:** Waiting for approval (`%s`)\n", head)
		if p.WaitingReason != "" {
			fmt.Fprintf(&b, "\n%s\n", p.WaitingReason)
		}
	case store.PreviewClosing:
		b.WriteString("**Status:** Closing\n")
	case store.PreviewTeardownBlocked:
		b.WriteString("**Status:** Teardown waiting for review\n")
		if p.WaitingReason != "" {
			fmt.Fprintf(&b, "\n%s\n", p.WaitingReason)
		}
	case store.PreviewClosed:
		b.WriteString("**Status:** Closed\n")
	case store.PreviewExpired:
		b.WriteString("**Status:** Expired\n")
	default:
		fmt.Fprintf(&b, "**Status:** %s\n", p.State)
	}

	if hasShared && !store.PreviewIsClosed(p.State) {
		b.WriteString("\nShared values enabled for this generation.\n")
	}

	if h.panelURL != nil {
		if base := strings.TrimRight(strings.TrimSpace(h.panelURL()), "/"); base != "" && p.ProjectID != "" {
			fmt.Fprintf(&b, "\n[View in Dockwell](%s/projects/%s)\n", base, p.ProjectID)
		}
	}
	return b.String()
}
