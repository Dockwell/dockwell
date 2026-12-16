// SPDX-License-Identifier: AGPL-3.0-only

package github

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/dockwell/dockwell/internal/netguard"
)

// UserIdentity is the verified GitHub user returned by GitHub App user
// authorization (ADR 0139, section 6). The short-lived user access token used
// to fetch it is discarded immediately and never persisted.
type UserIdentity struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// AuthorizeUserURL builds GitHub's user authorization URL for the App clientID.
// No extra OAuth scopes are requested: proving the numeric user ID needs only
// default GitHub App user identity authorization.
func AuthorizeUserURL(web, clientID, redirectURI, state string) string {
	base := strings.TrimSuffix(web, "/")
	q := url.Values{}
	q.Set("client_id", clientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("state", state)
	return base + "/login/oauth/authorize?" + q.Encode()
}

// ExchangeUserCode trades an OAuth authorization code for a temporary GitHub
// user access token, queries GET /user to prove the user's numeric GitHub ID
// and login, and discards the token before returning (ADR 0139, section 6).
func ExchangeUserCode(ctx context.Context, client Doer, webBase, apiBase, clientID, clientSecret, code, redirectURI string) (UserIdentity, error) {
	if code == "" || strings.ContainsAny(code, " \t\r\n") {
		return UserIdentity{}, errors.New("GitHub did not return an authorization code")
	}
	if clientID == "" || clientSecret == "" {
		return UserIdentity{}, errors.New("the connected GitHub App is missing its client ID or client secret for user linking")
	}
	payload, err := json.Marshal(map[string]string{
		"client_id":     clientID,
		"client_secret": clientSecret,
		"code":          code,
		"redirect_uri":  redirectURI,
	})
	if err != nil {
		return UserIdentity{}, err
	}
	tokenURL := strings.TrimSuffix(webBase, "/") + "/login/oauth/access_token"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, bytes.NewReader(payload))
	if err != nil {
		return UserIdentity{}, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Dockwell")
	res, err := client.Do(req)
	if err != nil {
		return UserIdentity{}, fmt.Errorf("can't reach GitHub: %s", netguard.Words(err))
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil {
		return UserIdentity{}, fmt.Errorf("can't read GitHub's answer: %s", netguard.Words(err))
	}
	if len(raw) > maxBody {
		return UserIdentity{}, fmt.Errorf("GitHub's answer is past %d MiB", maxBody>>20)
	}
	if res.StatusCode >= 300 {
		return UserIdentity{}, &Error{Status: res.StatusCode, Message: clip(string(raw))}
	}
	var tok struct {
		AccessToken      string `json:"access_token"`
		Error            string `json:"error"`
		ErrorDescription string `json:"error_description"`
	}
	if err := json.Unmarshal(raw, &tok); err != nil {
		return UserIdentity{}, fmt.Errorf("can't read GitHub's user authorization response: %w", err)
	}
	if tok.Error != "" {
		msg := tok.ErrorDescription
		if msg == "" {
			msg = tok.Error
		}
		return UserIdentity{}, &Error{Status: http.StatusBadRequest, Message: clip(msg)}
	}
	if tok.AccessToken == "" {
		return UserIdentity{}, errors.New("GitHub did not return an access token for the authorization code")
	}

	var user UserIdentity
	userURL := strings.TrimSuffix(apiBase, "/") + "/user"
	if _, _, err := call(ctx, client, http.MethodGet, userURL, "Bearer "+tok.AccessToken, nil, &user, nil); err != nil {
		return UserIdentity{}, err
	}
	// Discard token immediately; only the verified numeric ID and login are kept.
	tok.AccessToken = ""
	if user.ID <= 0 || user.Login == "" {
		return UserIdentity{}, errors.New("GitHub's user profile left out its numeric ID or login")
	}
	return user, nil
}
