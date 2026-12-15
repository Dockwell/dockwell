// SPDX-License-Identifier: AGPL-3.0-only

package github

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/dockwell/dockwell/internal/control/github/ghtest"
)

func TestAuthorizeAndExchangeUserCode(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	gh, err := ghtest.New()
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)

	authURL := AuthorizeUserURL(srv.URL, "Iv1.e2e", "https://panel.example.com/profile/github/linked", "st_123")
	if !strings.Contains(authURL, "/login/oauth/authorize?") || !strings.Contains(authURL, "client_id=Iv1.e2e") || !strings.Contains(authURL, "state=st_123") {
		t.Fatalf("unexpected authorize URL: %s", authURL)
	}

	gh.SeedOAuthCode("code-good", ghtest.OAuthUser{ID: 9090, Login: "dev-user"})
	u, err := ExchangeUserCode(ctx, srv.Client(), srv.URL, srv.URL, "Iv1.e2e", gh.ClientSecret(), "code-good", "https://panel.example.com/profile/github/linked")
	if err != nil {
		t.Fatalf("ExchangeUserCode: %v", err)
	}
	if u.ID != 9090 || u.Login != "dev-user" {
		t.Fatalf("user = %+v, want {9090 dev-user}", u)
	}

	// Reusing the one-time code or passing a bad client secret fails.
	if _, err := ExchangeUserCode(ctx, srv.Client(), srv.URL, srv.URL, "Iv1.e2e", gh.ClientSecret(), "code-good", "https://panel.example.com/profile/github/linked"); err == nil {
		t.Fatal("expected error reusing consumed OAuth code")
	}
	gh.SeedOAuthCode("code-bad-sec", ghtest.OAuthUser{ID: 9090, Login: "dev-user"})
	if _, err := ExchangeUserCode(ctx, srv.Client(), srv.URL, srv.URL, "Iv1.e2e", "wrong-secret", "code-bad-sec", "https://panel.example.com/profile/github/linked"); err == nil {
		t.Fatal("expected error with wrong client secret")
	}
}

func TestUpsertPreviewCommentEditsInPlaceAndRecoversByMarker(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	gh, err := ghtest.New()
	if err != nil {
		t.Fatal(err)
	}
	gh.SetRepos([]ghtest.Repository{{FullName: "acme/web", Path: "web.git", Private: true, DefaultBranch: "main"}})
	srv := httptest.NewServer(gh)
	t.Cleanup(srv.Close)

	gh.SeedCode("c1", "dockwell-e2e")
	conv, err := Convert(ctx, srv.Client(), srv.URL, "c1")
	if err != nil {
		t.Fatal(err)
	}
	key, err := ParseKey([]byte(conv.PEM))
	if err != nil {
		t.Fatal(err)
	}
	app := &App{ID: conv.ID, Key: key, Base: srv.URL, Client: srv.Client()}

	marker := "<!-- dockwell-preview:env_1:pr:42 -->"
	first, _, err := app.UpsertPreviewComment(ctx, 7, 100, "acme/web", 42, 0, marker, marker+"\nWaiting")
	if err != nil {
		t.Fatalf("create comment: %v", err)
	}
	second, _, err := app.UpsertPreviewComment(ctx, 7, 100, "acme/web", 42, first.ID, marker, marker+"\nActive")
	if err != nil {
		t.Fatalf("update comment: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("updated comment ID = %d, want %d", second.ID, first.ID)
	}
	// Lost comment_id (0) finds the existing comment by hidden marker and edits in place.
	third, _, err := app.UpsertPreviewComment(ctx, 7, 100, "acme/web", 42, 0, marker, marker+"\nClosed")
	if err != nil {
		t.Fatalf("recover by marker: %v", err)
	}
	if third.ID != first.ID || len(gh.Comments()) != 1 || !strings.Contains(gh.Comments()[0].Body, "Closed") {
		t.Fatalf("comments = %+v, want 1 comment %d with Closed", gh.Comments(), first.ID)
	}
	// Missing pull_requests: write is refused cleanly.
	gh.SetPermissions(map[string]string{"contents": "read", "metadata": "read", "pull_requests": "read"})
	app.Forget(7)
	if _, _, err := app.UpsertPreviewComment(ctx, 7, 100, "acme/web", 42, first.ID, marker, marker+"\nDenied"); err == nil {
		t.Fatal("expected error posting comment without pull_requests: write")
	}
}
