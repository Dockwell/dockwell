// SPDX-License-Identifier: AGPL-3.0-only

package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

// IssueComment is a GitHub pull request (issue) comment (ADR 0139, section 6).
type IssueComment struct {
	ID      int64  `json:"id"`
	Body    string `json:"body"`
	HTMLURL string `json:"html_url"`
	User    *struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user,omitempty"`
	PerformedViaGitHubApp *struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	} `json:"performed_via_github_app,omitempty"`
}

// isOwnComment reports whether c was authored by this GitHub App, preventing
// marker-recovery from adopting or editing another user's comment (M1).
func (a *App) isOwnComment(c IssueComment) bool {
	if c.PerformedViaGitHubApp != nil && c.PerformedViaGitHubApp.ID > 0 {
		return a.ID > 0 && c.PerformedViaGitHubApp.ID == a.ID
	}
	if a.Slug != "" && c.User != nil && c.User.Login != "" {
		return strings.EqualFold(c.User.Login, a.Slug+"[bot]")
	}
	return false
}

// ListIssueComments returns comments on pull request number using a token
// scoped to repository with pull_requests: read.
func (a *App) ListIssueComments(ctx context.Context, installation, repository int64, fullName string, number uint32) ([]IssueComment, Rate, error) {
	tok, err := a.Token(ctx, installation, []int64{repository}, PullRequests)
	if err != nil {
		return nil, Rate{}, err
	}
	var out []IssueComment
	var lastRate Rate
	for page := 1; page <= 10; page++ {
		path := fmt.Sprintf("/repos/%s/issues/%d/comments?per_page=%d&page=%d", escapePath(fullName), number, pageSize, page)
		var batch []IssueComment
		rate, _, err := call(ctx, a.Client, http.MethodGet, a.url(path), "Bearer "+tok, nil, &batch, nil)
		lastRate = rate
		if err != nil {
			return nil, lastRate, err
		}
		out = append(out, batch...)
		if len(batch) < pageSize {
			return out, lastRate, nil
		}
	}
	return out, lastRate, nil
}

// CreateIssueComment posts a new comment on pull request number using a token
// scoped to repository with pull_requests: write.
func (a *App) CreateIssueComment(ctx context.Context, installation, repository int64, fullName string, number uint32, body string) (IssueComment, Rate, error) {
	tok, err := a.TokenWith(ctx, installation, []int64{repository}, map[Permission]string{PullRequests: "write"})
	if err != nil {
		return IssueComment{}, Rate{}, err
	}
	path := fmt.Sprintf("/repos/%s/issues/%d/comments", escapePath(fullName), number)
	var got IssueComment
	rate, _, err := call(ctx, a.Client, http.MethodPost, a.url(path), "Bearer "+tok, map[string]string{"body": body}, &got, nil)
	if err != nil {
		return IssueComment{}, rate, err
	}
	return got, rate, nil
}

// UpdateIssueComment edits an existing pull request comment in place using a
// token scoped to repository with pull_requests: write.
func (a *App) UpdateIssueComment(ctx context.Context, installation, repository int64, fullName string, commentID int64, body string) (IssueComment, Rate, error) {
	tok, err := a.TokenWith(ctx, installation, []int64{repository}, map[Permission]string{PullRequests: "write"})
	if err != nil {
		return IssueComment{}, Rate{}, err
	}
	path := fmt.Sprintf("/repos/%s/issues/comments/%s", escapePath(fullName), strconv.FormatInt(commentID, 10))
	var got IssueComment
	rate, _, err := call(ctx, a.Client, http.MethodPatch, a.url(path), "Bearer "+tok, map[string]string{"body": body}, &got, nil)
	if err != nil {
		return IssueComment{}, rate, err
	}
	return got, rate, nil
}

// UpsertPreviewComment keeps one Dockwell preview comment per pull request:
//  1. If existingCommentID > 0, edit it in place; if GitHub reports 404, fall through.
//  2. If marker != "", scan the PR's comments for marker and edit the matching comment.
//  3. Otherwise create a new comment carrying marker in body.
func (a *App) UpsertPreviewComment(ctx context.Context, installation, repository int64, fullName string, number uint32, existingCommentID int64, marker, body string) (IssueComment, Rate, error) {
	if existingCommentID > 0 {
		got, rate, err := a.UpdateIssueComment(ctx, installation, repository, fullName, existingCommentID, body)
		if err == nil {
			return got, rate, nil
		}
		var ge *Error
		if !errors.As(err, &ge) || !ge.NotFound() {
			return IssueComment{}, rate, err
		}
	}
	if marker != "" {
		comments, rate, err := a.ListIssueComments(ctx, installation, repository, fullName, number)
		if err != nil {
			return IssueComment{}, rate, err
		}
		for i := len(comments) - 1; i >= 0; i-- {
			if a.isOwnComment(comments[i]) && strings.Contains(comments[i].Body, marker) {
				return a.UpdateIssueComment(ctx, installation, repository, fullName, comments[i].ID, body)
			}
		}
	}
	return a.CreateIssueComment(ctx, installation, repository, fullName, number, body)
}
