// SPDX-License-Identifier: AGPL-3.0-only

package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

// PullRequest is a GitHub pull request as preview reconciliation reads it (ADR 0139).
type PullRequest struct {
	Number    uint32     `json:"number"`
	State     string     `json:"state"` // "open" or "closed"
	Title     string     `json:"title"`
	Draft     bool       `json:"draft"`
	Merged    bool       `json:"merged"`
	HTMLURL   string     `json:"html_url"`
	ClosedAt  *time.Time `json:"closed_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	User      struct {
		ID    int64  `json:"id"`
		Login string `json:"login"`
	} `json:"user"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
	Base struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"base"`
	Head struct {
		Ref  string `json:"ref"`
		SHA  string `json:"sha"`
		Repo *struct {
			ID       int64  `json:"id"`
			FullName string `json:"full_name"`
		} `json:"repo"`
	} `json:"head"`
}

// HeadRepositoryID returns the head repository's numeric ID, or 0 if the fork
// repository was deleted on GitHub.
func (p *PullRequest) HeadRepositoryID() int64 {
	if p == nil || p.Head.Repo == nil {
		return 0
	}
	return p.Head.Repo.ID
}

// IsFork reports whether the pull request head comes from a different repository
// than its base.
func (p *PullRequest) IsFork() bool {
	if p == nil {
		return false
	}
	return p.HeadRepositoryID() != p.Base.Repo.ID
}

// GetPullRequest reads one pull request by number using a token scoped solely
// to repository with pull_requests: read (ADR 0139, section 1).
func (a *App) GetPullRequest(ctx context.Context, installation, repository int64, fullName string, number uint32) (*PullRequest, Rate, error) {
	tok, err := a.Token(ctx, installation, []int64{repository}, PullRequests)
	if err != nil {
		return nil, Rate{}, err
	}
	path := "/repos/" + escapePath(fullName) + "/pulls/" + strconv.FormatUint(uint64(number), 10)
	var pr PullRequest
	rate, _, err := call(ctx, a.Client, http.MethodGet, a.url(path), "Bearer "+tok, nil, &pr, nil)
	if err != nil {
		return nil, rate, err
	}
	return &pr, rate, nil
}

// ListOpenPullRequests returns all open pull requests on fullName. Any page
// failure returns an error so callers never mistake a partial listing for a
// closed pull request (ADR 0139, section 1).
func (a *App) ListOpenPullRequests(ctx context.Context, installation, repository int64, fullName string) ([]PullRequest, Rate, error) {
	tok, err := a.Token(ctx, installation, []int64{repository}, PullRequests)
	if err != nil {
		return nil, Rate{}, err
	}
	var out []PullRequest
	var lastRate Rate
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/repos/%s/pulls?state=open&per_page=%d&page=%d", escapePath(fullName), pageSize, page)
		var batch []PullRequest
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
	// If we hit maxPages and GitHub still returned a full page, the list may be
	// truncated: return an error so callers do not treat missing PRs as closed.
	return nil, lastRate, errors.New("open pull request list reached the page cap and may be incomplete")
}

// ListPullRequestFiles returns up to 50 changed file paths for a pull request,
// shown on the preview approval sheet (ADR 0139, section 8).
func (a *App) ListPullRequestFiles(ctx context.Context, installation, repository int64, fullName string, number uint32) ([]string, Rate, error) {
	tok, err := a.Token(ctx, installation, []int64{repository}, PullRequests)
	if err != nil {
		return nil, Rate{}, err
	}
	path := fmt.Sprintf("/repos/%s/pulls/%d/files?per_page=50", escapePath(fullName), number)
	var got []struct {
		Filename string `json:"filename"`
	}
	rate, _, err := call(ctx, a.Client, http.MethodGet, a.url(path), "Bearer "+tok, nil, &got, nil)
	if err != nil {
		return nil, rate, err
	}
	out := make([]string, 0, len(got))
	for _, f := range got {
		if f.Filename != "" {
			out = append(out, f.Filename)
		}
	}
	return out, rate, nil
}

// CheckRepositoryReadable verifies that installation still reads repository by
// its numeric ID. Used to confirm a 404 on GetPullRequest means the pull request
// is gone rather than the installation losing access (ADR 0139, section 1).
func (a *App) CheckRepositoryReadable(ctx context.Context, installation, repository int64, fullName string) (bool, Rate, error) {
	tok, err := a.Token(ctx, installation, []int64{repository}, Metadata)
	if err != nil {
		return false, Rate{}, err
	}
	path := "/repos/" + escapePath(fullName)
	var repo Repository
	rate, _, err := call(ctx, a.Client, http.MethodGet, a.url(path), "Bearer "+tok, nil, &repo, nil)
	if err != nil {
		var ge *Error
		if errors.As(err, &ge) && (ge.NotFound() || ge.Status == http.StatusForbidden || ge.Status == http.StatusUnauthorized) {
			return false, rate, nil
		}
		return false, rate, err
	}
	return repo.ID == repository, rate, nil
}
