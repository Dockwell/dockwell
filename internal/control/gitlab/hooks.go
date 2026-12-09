// SPDX-License-Identifier: AGPL-3.0-only

package gitlab

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// ProjectHook is the non-secret part of a GitLab project webhook.
type ProjectHook struct {
	ID  int64  `json:"id"`
	URL string `json:"url"`
}

type hookSettings struct {
	URL       string `json:"url"`
	Token     string `json:"token"`
	Push      bool   `json:"push_events"`
	VerifySSL bool   `json:"enable_ssl_verification"`
}

func hookPath(project string) string {
	return "/api/v4/projects/" + url.PathEscape(project) + "/hooks"
}

// FindProjectHook finds a hook by its URL, including on a restart after POST
// succeeded and before Dockwell could record the provider's ID.
func (c *Client) FindProjectHook(ctx context.Context, base, token, project, hookURL string) (ProjectHook, error) {
	path := hookPath(project)
	for page := 1; page <= 100; page++ {
		var list []ProjectHook
		headers, err := c.callWithHeaders(ctx, http.MethodGet, base, path+"?per_page=100&page="+strconv.Itoa(page), token, nil, &list)
		if err != nil {
			return ProjectHook{}, err
		}
		for _, hook := range list {
			if hook.URL == hookURL && hook.ID > 0 {
				return hook, nil
			}
		}
		if len(list) < 100 && strings.TrimSpace(headers.Get("X-Next-Page")) == "" {
			return ProjectHook{}, nil
		}
	}
	return ProjectHook{}, errors.New("GitLab returned too many pages of project hooks")
}

// SaveProjectHook adds or updates push delivery with TLS certificate validation.
func (c *Client) SaveProjectHook(ctx context.Context, base, token, project, hookURL, secret string, hookID int64) (ProjectHook, error) {
	method, path := http.MethodPost, hookPath(project)
	if hookID > 0 {
		method, path = http.MethodPut, path+"/"+strconv.FormatInt(hookID, 10)
	}
	var got ProjectHook
	err := c.call(ctx, method, base, path, token, hookSettings{hookURL, secret, true, true}, &got)
	if err == nil && got.ID <= 0 {
		return ProjectHook{}, errors.New("GitLab did not return the project hook ID")
	}
	return got, err
}

// DeleteProjectHook removes the matching project webhook.
func (c *Client) DeleteProjectHook(ctx context.Context, base, token, project string, hookID int64) error {
	err := c.call(ctx, http.MethodDelete, base, hookPath(project)+"/"+strconv.FormatInt(hookID, 10), token, nil, nil)
	var refusal *Error
	if errors.As(err, &refusal) && refusal.Status == http.StatusNotFound {
		return nil
	}
	return err
}

// TestProjectHook asks GitLab to deliver a sample push.
func (c *Client) TestProjectHook(ctx context.Context, base, token, project string, hookID int64) error {
	return c.call(ctx, http.MethodPost, base, hookPath(project)+"/"+strconv.FormatInt(hookID, 10)+"/test/push_events", token, nil, nil)
}

// ProjectWebhooksURL is the project's webhook settings on its configured host.
func ProjectWebhooksURL(base, project string) string {
	segments := strings.Split(project, "/")
	for i := range segments {
		segments[i] = url.PathEscape(segments[i])
	}
	return strings.TrimRight(base, "/") + "/" + strings.Join(segments, "/") + "/-/hooks"
}
