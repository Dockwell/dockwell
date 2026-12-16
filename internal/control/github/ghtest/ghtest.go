// SPDX-License-Identifier: AGPL-3.0-only

// Package ghtest is a stand-in for GitHub, its pages and its API at one address,
// for the panel's end-to-end test of connecting GitHub as an App (ADR 0098), which
// reaches no GitHub (DOCKWELL_TEST_GITHUB). It makes the App a manifest asks for,
// installs it on acme, and serves acme's repositories from a Git server it is
// pointed at, to the installation's token alone, as a private repository is. It
// checks every JWT against the App's key, and sends a push to the App's webhook,
// signed with its secret, when a test asks. It is never part of a release.
package ghtest

import (
	"bytes"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// What the stand-in makes: one App, on one account, with one token.
const (
	appID        = 42
	installation = 7
	account      = "acme"
	token        = "ghs_e2e"
)

// Repository is one of acme's repositories, served from the Git server.
type Repository struct {
	// FullName is as GitHub names it, such as "acme/web".
	FullName string `json:"full_name"`
	// Path is where the Git server serves it, such as "web.git".
	Path    string `json:"path"`
	Private bool   `json:"private"`
	// DefaultBranch is its default branch, such as "main".
	DefaultBranch string `json:"default_branch"`
}

// CheckRun is a check run recorded by the stand-in.
type CheckRun struct {
	ID         int64  `json:"id"`
	Repo       string `json:"repo"`
	Name       string `json:"name"`
	HeadSHA    string `json:"head_sha"`
	ExternalID string `json:"external_id"`
	DetailsURL string `json:"details_url"`
	Status     string `json:"status"`
	Conclusion string `json:"conclusion"`
	Title      string `json:"title"`
	Summary    string `json:"summary"`
	HTMLURL    string `json:"html_url"`
}

// PullRequest is a pull request held by the stand-in for preview tests and e2e (ADR 0139).
type PullRequest struct {
	Repo        string     `json:"repo"`
	Number      uint32     `json:"number"`
	State       string     `json:"state"` // "open" or "closed"
	Title       string     `json:"title"`
	Draft       bool       `json:"draft"`
	Merged      bool       `json:"merged"`
	Author      string     `json:"author"`
	AuthorID    int64      `json:"author_id"`
	Branch      string     `json:"branch"`
	HeadSHA     string     `json:"head_sha"`
	BaseRepoID  int64      `json:"base_repo_id"`
	HeadRepoID  int64      `json:"head_repo_id"`
	Labels      []string   `json:"labels"`
	Files       []string   `json:"files"`
	ClosedAt    *time.Time `json:"closed_at,omitempty"`
	UpdatedAt   *time.Time `json:"updated_at,omitempty"`
	HTMLURL     string     `json:"html_url,omitempty"`
	SenderLogin string     `json:"sender_login,omitempty"`
	SenderID    int64      `json:"sender_id,omitempty"`
}

// IssueComment is a pull request comment recorded by the stand-in (ADR 0139).
type IssueComment struct {
	ID          int64  `json:"id"`
	Repo        string `json:"repo"`
	Number      uint32 `json:"number"`
	Body        string `json:"body"`
	HTMLURL     string `json:"html_url"`
	AuthorLogin string `json:"author_login,omitempty"`
	AuthorType  string `json:"author_type,omitempty"`
	AppID       int64  `json:"app_id,omitempty"`
	AppSlug     string `json:"app_slug,omitempty"`
}

// OAuthUser is the GitHub user authenticated by the stand-in's user OAuth flow.
type OAuthUser struct {
	ID    int64  `json:"id"`
	Login string `json:"login"`
}

// Server is the stand-in.
type Server struct {
	key *rsa.PrivateKey

	mu sync.Mutex
	// git is the Git server acme's repositories are served from.
	git   *url.URL
	repos []Repository
	// codes are the manifests GitHub was posted, by the code it sent back.
	codes map[string]manifest
	// app is the App made, once a code is traded for it.
	app *manifest
	// secret is the App's webhook secret.
	secret string
	// clientSecret is the App's OAuth client secret returned by convert().
	clientSecret string
	// callbackURLs holds registered OAuth user-authorization callback URLs (set
	// from manifest callback_urls or explicitly via SetCallbackURLs).
	callbackURLs []string
	// oauthUser is who /login/oauth/authorize signs in next.
	oauthUser OAuthUser
	// oauthCodes maps one-time OAuth codes to the user they authenticate.
	oauthCodes map[string]OAuthUser
	// oauthTokens maps short-lived user access tokens to the user they authenticate.
	oauthTokens map[string]OAuthUser
	// permissions granted to the App and installation.
	permissions map[string]string
	// checkRuns recorded via POST/PATCH /repos/:owner/:repo/check-runs.
	checkRuns []CheckRun
	nextCheck int64
	// comments recorded via POST/PATCH /repos/:owner/:repo/issues/:pr/comments.
	comments    []IssueComment
	nextComment int64
	// dropNextCheckResponse creates the check run on POST and then answers 503
	// so tests can verify duplicate-free recovery after a lost response.
	dropNextCheckResponse bool
	// repoCheckErrors simulates repo-specific check-run errors (e.g. archived 403)
	// while the installation still holds checks: write.
	repoCheckErrors map[string]repoCheckErr
	// prs holds pull requests keyed by lowercase repo full name -> PR number.
	prs map[string]map[uint32]*PullRequest
	// failNextPRRead causes the next GET /pulls or GET /pulls/:n to fail with 503.
	failNextPRRead bool
}

type repoCheckErr struct {
	status  int
	message string
}

// manifest is what GitHub reads of a manifest posted to it.
type manifest struct {
	Name         string            `json:"name"`
	Redirect     string            `json:"redirect_url"`
	CallbackURLs []string          `json:"callback_urls"`
	Setup        string            `json:"setup_url"`
	Permissions  map[string]string `json:"default_permissions"`
	Hook         struct {
		URL string `json:"url"`
	} `json:"hook_attributes"`
	owner string
}

// New makes the stand-in, with the App's key made already.
func New() (*Server, error) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, err
	}
	return &Server{ //nolint:gosec // a test's made-up secret
		key:          k,
		codes:        map[string]manifest{},
		secret:       "e2e-webhook-secret",
		clientSecret: "e2e-client-secret",
		oauthUser:    OAuthUser{ID: 1001, Login: "octocat"},
		oauthCodes:   map[string]OAuthUser{},
		oauthTokens:  map[string]OAuthUser{},
		permissions:  map[string]string{"contents": "read", "metadata": "read", "checks": "write", "pull_requests": "write"},
		nextCheck:    500,
		nextComment:  900,
		prs:          map[string]map[uint32]*PullRequest{},
	}, nil
}

// SetPermissions replaces the permissions granted to the App and installation.
func (s *Server) SetPermissions(perms map[string]string) {
	s.mu.Lock()
	s.permissions = mapsCopy(perms)
	s.mu.Unlock()
}

// DropNextCheckRunResponse causes the next POST /check-runs to record the check
// run and then answer 503, simulating a lost response or restart before recording.
func (s *Server) DropNextCheckRunResponse() {
	s.mu.Lock()
	s.dropNextCheckResponse = true
	s.mu.Unlock()
}

// SetRepoCheckRunError forces POST /repos/:repo/check-runs to fail with status
// and message (pass status 0 to clear).
func (s *Server) SetRepoCheckRunError(repo string, status int, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repoCheckErrors == nil {
		s.repoCheckErrors = map[string]repoCheckErr{}
	}
	if status == 0 {
		delete(s.repoCheckErrors, repo)
		return
	}
	s.repoCheckErrors[repo] = repoCheckErr{status: status, message: message}
}

// SetRepos replaces the repositories listed by installation 7.
func (s *Server) SetRepos(repos []Repository) {
	s.mu.Lock()
	s.repos = slices.Clone(repos)
	s.mu.Unlock()
}

// SeedCode registers a manifest conversion code directly for Go tests.
func (s *Server) SeedCode(code, slug string) {
	s.mu.Lock()
	s.codes[code] = manifest{Name: slug, owner: account, Permissions: mapsCopy(s.permissions)}
	s.mu.Unlock()
}

// CheckRuns returns a snapshot of all recorded check runs.
func (s *Server) CheckRuns() []CheckRun {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.checkRuns)
}

// Comments returns a snapshot of all recorded PR comments.
func (s *Server) Comments() []IssueComment {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.comments)
}

// DeleteComment removes a recorded PR comment by ID (for lost-comment tests).
func (s *Server) DeleteComment(id int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.comments = slices.DeleteFunc(s.comments, func(c IssueComment) bool { return c.ID == id })
}

// SeedComment injects a comment directly (for testing comments posted by other users).
func (s *Server) SeedComment(c IssueComment) int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	if c.ID == 0 {
		s.nextComment++
		c.ID = s.nextComment
	}
	if c.HTMLURL == "" {
		c.HTMLURL = fmt.Sprintf("https://github.com/%s/pull/%d#issuecomment-%d", c.Repo, c.Number, c.ID)
	}
	s.comments = append(s.comments, c)
	return c.ID
}

// SetCallbackURLs sets the stand-in App's registered user-authorization callback URLs.
func (s *Server) SetCallbackURLs(urls []string) {
	s.mu.Lock()
	s.callbackURLs = slices.Clone(urls)
	s.mu.Unlock()
}

// SetOAuthUser configures which GitHub user /login/oauth/authorize authenticates.
func (s *Server) SetOAuthUser(id int64, login string) {
	s.mu.Lock()
	s.oauthUser = OAuthUser{ID: id, Login: login}
	s.mu.Unlock()
}

// ClientSecret returns the stand-in App's OAuth client secret.
func (s *Server) ClientSecret() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientSecret
}

// SeedOAuthCode registers an OAuth authorization code for Go tests.
func (s *Server) SeedOAuthCode(code string, u OAuthUser) {
	s.mu.Lock()
	if s.oauthCodes == nil {
		s.oauthCodes = map[string]OAuthUser{}
	}
	s.oauthCodes[code] = u
	s.mu.Unlock()
}

// ServeHTTP answers as GitHub's pages and API would.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case r.Method == http.MethodPost && p == "/_repos":
		s.setRepos(w, r)
	case r.Method == http.MethodPost && p == "/_push":
		s.push(w, r)
	case r.Method == http.MethodPost && p == "/_pr":
		s.handleSeedPR(w, r)
	case r.Method == http.MethodPost && p == "/_permissions":
		s.setPermissions(w, r)
	case r.Method == http.MethodGet && p == "/_check-runs":
		s.mu.Lock()
		runs := slices.Clone(s.checkRuns)
		s.mu.Unlock()
		write(w, runs)
	case r.Method == http.MethodGet && p == "/_comments":
		s.mu.Lock()
		comments := slices.Clone(s.comments)
		s.mu.Unlock()
		write(w, comments)
	case r.Method == http.MethodPost && p == "/_user":
		var u OAuthUser
		if err := json.NewDecoder(r.Body).Decode(&u); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		s.SetOAuthUser(u.ID, u.Login)
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && p == "/login/oauth/authorize":
		s.handleOAuthAuthorize(w, r)
	case r.Method == http.MethodPost && p == "/login/oauth/access_token":
		s.handleOAuthToken(w, r)
	case r.Method == http.MethodGet && p == "/user":
		s.handleGetUser(w, r)
	case r.Method == http.MethodPost && (p == "/settings/apps/new" || strings.HasPrefix(p, "/organizations/") && strings.HasSuffix(p, "/settings/apps/new")):
		s.made(w, r)
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/apps/") && strings.HasSuffix(p, "/installations/new"):
		s.installed(w, r)
	case r.Method == http.MethodPost && strings.HasPrefix(p, "/app-manifests/") && strings.HasSuffix(p, "/conversions"):
		s.convert(w, strings.TrimSuffix(strings.TrimPrefix(p, "/app-manifests/"), "/conversions"))
	case p == "/installation/repositories":
		if !s.byToken(r) {
			refuse(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		s.listRepos(w)
	case strings.HasPrefix(p, "/repos/") && strings.Contains(p, "/check-runs"):
		if !s.byToken(r) {
			refuse(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		s.handleCheckRuns(w, r)
	case strings.HasPrefix(p, "/repos/") && strings.Contains(p, "/issues/"):
		if !s.byToken(r) {
			refuse(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		s.handleIssueComments(w, r)
	case strings.HasPrefix(p, "/repos/") && strings.Contains(p, "/pulls"):
		if !s.byToken(r) {
			refuse(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		s.handlePulls(w, r)
	case strings.HasPrefix(p, "/repos/") && r.Method == http.MethodGet && strings.Count(strings.TrimPrefix(p, "/repos/"), "/") == 1:
		if !s.byToken(r) {
			refuse(w, http.StatusUnauthorized, "Bad credentials")
			return
		}
		s.handleGetRepo(w, r)
	case strings.HasPrefix(p, "/app"):
		if !s.asApp(r) {
			refuse(w, http.StatusUnauthorized, "A JSON web token could not be decoded")
			return
		}
		s.asTheApp(w, r)
	default:
		s.gitProxy(w, r)
	}
}

func refuse(w http.ResponseWriter, code int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"message":%q}`, message)
}

func write(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// setRepos points the stand-in at a Git server and the repositories it serves:
// {"git": "http://127.0.0.1:41234", "repositories": [...]}.
func (s *Server) setRepos(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Git          string       `json:"git"`
		Repositories []Repository `json:"repositories"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	u, err := url.Parse(body.Git)
	if err != nil || u.Host == "" {
		http.Error(w, "git names no server", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.git, s.repos = u, body.Repositories
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

// made is GitHub's page that makes an App from a manifest: it sends the browser
// back to the manifest's redirect_url with a code and the state it came with, as
// pressing Create on GitHub's page does.
func (s *Server) made(w http.ResponseWriter, r *http.Request) {
	var m manifest
	if err := json.Unmarshal([]byte(r.FormValue("manifest")), &m); err != nil || m.Redirect == "" {
		http.Error(w, "the manifest can't be read", http.StatusUnprocessableEntity)
		return
	}
	m.owner = account
	code := rand.Text()
	s.mu.Lock()
	s.codes[code] = m
	s.mu.Unlock()
	back := m.Redirect + "?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(r.URL.Query().Get("state"))
	http.Redirect(w, r, back, http.StatusFound)
}

// installed is GitHub's page that installs the App: it installs it on acme, on the
// repositories the stand-in serves, and sends the browser to the App's setup_url.
func (s *Server) installed(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	app := s.app
	s.mu.Unlock()
	if app == nil {
		http.Error(w, "no App was made", http.StatusNotFound)
		return
	}
	http.Redirect(w, r, fmt.Sprintf("%s?installation_id=%d&setup_action=install", app.Setup, installation), http.StatusFound)
}

// convert trades a code for the App, once.
func (s *Server) convert(w http.ResponseWriter, code string) {
	s.mu.Lock()
	m, ok := s.codes[code]
	delete(s.codes, code)
	if ok {
		s.app = &m
		if len(m.CallbackURLs) > 0 {
			s.callbackURLs = slices.Clone(m.CallbackURLs)
		}
	}
	secret := s.secret
	clientSecret := s.clientSecret
	s.mu.Unlock()
	if !ok {
		refuse(w, http.StatusNotFound, "Not Found")
		return
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(s.key)})
	write(w, map[string]any{
		"id": appID, "slug": "dockwell-e2e", "client_id": "Iv1.e2e", "client_secret": clientSecret,
		"webhook_secret": secret, "pem": string(key), "owner": map[string]string{"login": m.owner, "type": "Organization"},
	})
}

// asApp checks a request's JWT is signed with the App's key.
func (s *Server) asApp(r *http.Request) bool {
	jwt, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	parts := strings.Split(jwt, ".")
	if !ok || len(parts) != 3 {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return false
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	return rsa.VerifyPKCS1v15(&s.key.PublicKey, crypto.SHA256, sum[:], sig) == nil
}

// byToken checks a request carries the installation's token.
func (s *Server) byToken(r *http.Request) bool {
	a := r.Header.Get("Authorization")
	return a == "Bearer "+token || a == "token "+token
}

// asTheApp answers the App's own calls, made with its JWT.
func (s *Server) asTheApp(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	in := fmt.Sprintf("/app/installations/%d", installation)
	switch {
	case p == "/app":
		s.mu.Lock()
		perms := mapsCopy(s.permissions)
		s.mu.Unlock()
		write(w, map[string]any{"id": appID, "slug": "dockwell-e2e", "permissions": perms})
	case p == "/app/hook/deliveries":
		// Nothing undelivered: the panel reaches as far as GitHub needs.
		write(w, []any{})
	case p == "/app/hook/config" && r.Method == http.MethodPatch:
		var body struct {
			Secret string `json:"secret"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Secret != "" {
			s.mu.Lock()
			s.secret = body.Secret
			s.mu.Unlock()
		}
		write(w, map[string]any{})
	case p == in && r.Method == http.MethodGet:
		s.mu.Lock()
		perms := mapsCopy(s.permissions)
		s.mu.Unlock()
		write(w, map[string]any{
			"id": installation, "app_id": appID, "repository_selection": "selected",
			"permissions": perms,
			"account":     map[string]string{"login": account, "type": "Organization"},
		})
	case p == in && r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case p == in+"/access_tokens" && r.Method == http.MethodPost:
		var body struct {
			Permissions map[string]string `json:"permissions"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		s.mu.Lock()
		perms := mapsCopy(s.permissions)
		s.mu.Unlock()
		for k, want := range body.Permissions {
			if perms[k] != want && (want != "read" || perms[k] != "write") {
				refuse(w, http.StatusUnprocessableEntity, "The permissions requested are not granted to this installation.")
				return
			}
		}
		write(w, map[string]any{"token": token, "expires_at": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)})
	default:
		refuse(w, http.StatusNotFound, "Not Found")
	}
}

// listRepos lists acme's repositories the installation reaches.
func (s *Server) listRepos(w http.ResponseWriter) {
	s.mu.Lock()
	repos := s.repos
	s.mu.Unlock()
	list := make([]map[string]any, 0, len(repos))
	for i, r := range repos {
		list = append(list, map[string]any{
			"id": 100 + i, "full_name": r.FullName, "private": r.Private, "default_branch": r.DefaultBranch,
		})
	}
	write(w, map[string]any{"total_count": len(list), "repositories": list})
}

// gitProxy serves acme's repositories over Git's smart HTTP from the Git server, a
// private one only with the installation's token, as Basic x-access-token.
func (s *Server) gitProxy(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	git, repos := s.git, s.repos
	s.mu.Unlock()
	for _, repo := range repos {
		rest, ok := strings.CutPrefix(r.URL.Path, "/"+repo.FullName+".git")
		if !ok {
			rest, ok = strings.CutPrefix(r.URL.Path, "/"+repo.FullName)
		}
		if !ok || (rest != "" && !strings.HasPrefix(rest, "/")) || git == nil {
			continue
		}
		if repo.Private {
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+token))
			if r.Header.Get("Authorization") != want {
				w.Header().Set("WWW-Authenticate", `Basic realm="GitHub"`)
				http.Error(w, "Repository not found.", http.StatusUnauthorized)
				return
			}
		}
		proxy := httputil.NewSingleHostReverseProxy(git)
		r.URL.Path = "/" + repo.Path + rest
		r.Header.Del("Authorization")
		proxy.ServeHTTP(w, r)
		return
	}
	refuse(w, http.StatusNotFound, "Not Found")
}

// push sends the App's webhook a push to repo's ref, which now names after, as
// GitHub does: /_push?repo=acme/web&ref=refs/heads/main&after=<commit>. It answers
// with the status the webhook gave.
func (s *Server) push(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	s.mu.Lock()
	app, secret := s.app, s.secret
	s.mu.Unlock()
	if app == nil {
		http.Error(w, "no App was made", http.StatusNotFound)
		return
	}
	web := "http://" + r.Host + "/" + q.Get("repo")
	body, _ := json.Marshal(map[string]any{
		"ref": q.Get("ref"), "after": q.Get("after"),
		"repository":   map[string]any{"full_name": q.Get("repo"), "html_url": web, "clone_url": web + ".git"},
		"installation": map[string]any{"id": installation},
	})
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, app.Hook.URL, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "push")
	req.Header.Set("X-GitHub-Delivery", rand.Text())
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	w.WriteHeader(res.StatusCode)
}

func mapsCopy(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func (s *Server) setPermissions(w http.ResponseWriter, r *http.Request) {
	var perms map[string]string
	if err := json.NewDecoder(r.Body).Decode(&perms); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	s.permissions = perms
	s.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleCheckRuns(w http.ResponseWriter, r *http.Request) {
	// Paths:
	//   POST  /repos/{owner}/{repo}/check-runs
	//   PATCH /repos/{owner}/{repo}/check-runs/{id}
	//   GET   /repos/{owner}/{repo}/commits/{sha}/check-runs
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if len(parts) < 3 {
		refuse(w, http.StatusNotFound, "Not Found")
		return
	}
	repo := parts[0] + "/" + parts[1]
	s.mu.Lock()
	hasChecks := s.permissions["checks"] == "write"
	s.mu.Unlock()
	if !hasChecks {
		refuse(w, http.StatusForbidden, "Resource not accessible by integration")
		return
	}
	switch {
	case r.Method == http.MethodGet && len(parts) == 5 && parts[2] == "commits" && parts[4] == "check-runs":
		sha := parts[3]
		name := r.URL.Query().Get("check_name")
		s.mu.Lock()
		var matching []map[string]any
		for i := range s.checkRuns {
			cr := &s.checkRuns[i]
			if strings.EqualFold(cr.Repo, repo) && cr.HeadSHA == sha && (name == "" || cr.Name == name) {
				matching = append(matching, map[string]any{
					"id": cr.ID, "name": cr.Name, "external_id": cr.ExternalID,
					"html_url": cr.HTMLURL, "status": cr.Status, "conclusion": cr.Conclusion,
				})
			}
		}
		s.mu.Unlock()
		write(w, map[string]any{"total_count": len(matching), "check_runs": matching})
	case r.Method == http.MethodPost && len(parts) == 3 && parts[2] == "check-runs":
		var body struct {
			Name       string `json:"name"`
			HeadSHA    string `json:"head_sha"`
			DetailsURL string `json:"details_url"`
			ExternalID string `json:"external_id"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Output     struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			} `json:"output"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			refuse(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.mu.Lock()
		if repoErr, ok := s.repoCheckErrors[repo]; ok {
			s.mu.Unlock()
			refuse(w, repoErr.status, repoErr.message)
			return
		}
		s.nextCheck++
		cr := CheckRun{
			ID: s.nextCheck, Repo: repo, Name: body.Name, HeadSHA: body.HeadSHA,
			ExternalID: body.ExternalID, DetailsURL: body.DetailsURL,
			Status: body.Status, Conclusion: body.Conclusion,
			Title: body.Output.Title, Summary: body.Output.Summary,
			HTMLURL: fmt.Sprintf("https://github.com/%s/runs/%d", repo, s.nextCheck),
		}
		s.checkRuns = append(s.checkRuns, cr)
		drop := s.dropNextCheckResponse
		s.dropNextCheckResponse = false
		s.mu.Unlock()
		if drop {
			refuse(w, http.StatusServiceUnavailable, "Service Unavailable")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": cr.ID, "name": cr.Name, "external_id": cr.ExternalID,
			"html_url": cr.HTMLURL, "status": cr.Status, "conclusion": cr.Conclusion,
		})
	case r.Method == http.MethodPatch && len(parts) == 4 && parts[2] == "check-runs":
		idNum, err := strconv.ParseInt(parts[3], 10, 64)
		if err != nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		var body struct {
			DetailsURL string `json:"details_url"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
			Output     struct {
				Title   string `json:"title"`
				Summary string `json:"summary"`
			} `json:"output"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			refuse(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range s.checkRuns {
			if s.checkRuns[i].ID != idNum {
				continue
			}
			if body.DetailsURL != "" {
				s.checkRuns[i].DetailsURL = body.DetailsURL
			}
			if body.Status != "" {
				s.checkRuns[i].Status = body.Status
			}
			if body.Conclusion != "" {
				s.checkRuns[i].Conclusion = body.Conclusion
			}
			if body.Output.Title != "" {
				s.checkRuns[i].Title = body.Output.Title
			}
			if body.Output.Summary != "" {
				s.checkRuns[i].Summary = body.Output.Summary
			}
			cr := &s.checkRuns[i]
			write(w, map[string]any{
				"id": cr.ID, "name": cr.Name, "external_id": cr.ExternalID,
				"html_url": cr.HTMLURL, "status": cr.Status, "conclusion": cr.Conclusion,
			})
			return
		}
		refuse(w, http.StatusNotFound, "Not Found")
	default:
		refuse(w, http.StatusNotFound, "Not Found")
	}
}

// SetPullRequest stores or updates a pull request in the stand-in for Go tests.
func (s *Server) SetPullRequest(pr PullRequest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.prs == nil {
		s.prs = map[string]map[uint32]*PullRequest{}
	}
	key := strings.ToLower(pr.Repo)
	if s.prs[key] == nil {
		s.prs[key] = map[uint32]*PullRequest{}
	}
	if pr.State == "" {
		pr.State = "open"
	}
	if pr.BaseRepoID == 0 {
		pr.BaseRepoID = s.repoIDLocked(pr.Repo)
	}
	if pr.HeadRepoID == 0 {
		pr.HeadRepoID = pr.BaseRepoID
	}
	if pr.Author == "" {
		pr.Author = "octocat"
	}
	if pr.HTMLURL == "" {
		pr.HTMLURL = fmt.Sprintf("https://github.com/%s/pull/%d", pr.Repo, pr.Number)
	}
	cp := pr
	s.prs[key][pr.Number] = &cp
}

// DeletePullRequest removes a pull request so GET returns 404.
func (s *Server) DeletePullRequest(repo string, number uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.prs[strings.ToLower(repo)]; m != nil {
		delete(m, number)
	}
}

// FailNextPRRead causes the next pull request API read to return 503.
func (s *Server) FailNextPRRead() {
	s.mu.Lock()
	s.failNextPRRead = true
	s.mu.Unlock()
}

func (s *Server) repoIDLocked(fullName string) int64 {
	for i, r := range s.repos {
		if strings.EqualFold(r.FullName, fullName) {
			return int64(100 + i)
		}
	}
	return 100
}

func (s *Server) handleGetRepo(w http.ResponseWriter, r *http.Request) {
	repo := strings.TrimPrefix(r.URL.Path, "/repos/")
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, rp := range s.repos {
		if strings.EqualFold(rp.FullName, repo) {
			write(w, map[string]any{
				"id": 100 + i, "full_name": rp.FullName, "private": rp.Private, "default_branch": rp.DefaultBranch,
			})
			return
		}
	}
	refuse(w, http.StatusNotFound, "Not Found")
}

func (s *Server) handlePulls(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if len(parts) < 3 || parts[2] != "pulls" {
		refuse(w, http.StatusNotFound, "Not Found")
		return
	}
	repo := parts[0] + "/" + parts[1]
	s.mu.Lock()
	perm := s.permissions["pull_requests"]
	hasPR := perm == "read" || perm == "write"
	failNow := s.failNextPRRead
	s.failNextPRRead = false
	s.mu.Unlock()
	if !hasPR {
		refuse(w, http.StatusForbidden, "Resource not accessible by integration")
		return
	}
	if failNow {
		refuse(w, http.StatusServiceUnavailable, "Service Unavailable")
		return
	}
	switch {
	case r.Method == http.MethodGet && len(parts) == 3:
		state := r.URL.Query().Get("state")
		if state == "" {
			state = "open"
		}
		s.mu.Lock()
		var list []map[string]any
		for _, pr := range s.prs[strings.ToLower(repo)] {
			if state == "all" || pr.State == state {
				list = append(list, prJSON(pr))
			}
		}
		s.mu.Unlock()
		if list == nil {
			list = []map[string]any{}
		}
		write(w, list)
	case r.Method == http.MethodGet && len(parts) == 4:
		num, err := strconv.ParseUint(parts[3], 10, 32)
		if err != nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		s.mu.Lock()
		pr := s.prs[strings.ToLower(repo)][uint32(num)]
		s.mu.Unlock()
		if pr == nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		write(w, prJSON(pr))
	case r.Method == http.MethodGet && len(parts) == 5 && parts[4] == "files":
		num, err := strconv.ParseUint(parts[3], 10, 32)
		if err != nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		s.mu.Lock()
		pr := s.prs[strings.ToLower(repo)][uint32(num)]
		var files []string
		if pr != nil {
			files = slices.Clone(pr.Files)
		}
		s.mu.Unlock()
		if pr == nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		out := make([]map[string]any, 0, len(files))
		for _, f := range files {
			out = append(out, map[string]any{"filename": f})
		}
		write(w, out)
	default:
		refuse(w, http.StatusNotFound, "Not Found")
	}
}

func prJSON(pr *PullRequest) map[string]any {
	labels := make([]map[string]string, 0, len(pr.Labels))
	for _, l := range pr.Labels {
		labels = append(labels, map[string]string{"name": l})
	}
	var headRepo any
	if pr.HeadRepoID != 0 {
		headRepo = map[string]any{"id": pr.HeadRepoID, "full_name": pr.Repo}
	}
	out := map[string]any{
		"number":   pr.Number,
		"state":    pr.State,
		"title":    pr.Title,
		"draft":    pr.Draft,
		"merged":   pr.Merged,
		"html_url": pr.HTMLURL,
		"user":     map[string]any{"id": pr.AuthorID, "login": pr.Author},
		"labels":   labels,
		"base": map[string]any{
			"ref":  "main",
			"repo": map[string]any{"id": pr.BaseRepoID, "full_name": pr.Repo},
		},
		"head": map[string]any{
			"ref":  pr.Branch,
			"sha":  pr.HeadSHA,
			"repo": headRepo,
		},
	}
	if pr.ClosedAt != nil {
		out["closed_at"] = pr.ClosedAt.UTC().Format(time.RFC3339)
	}
	if pr.UpdatedAt != nil {
		out["updated_at"] = pr.UpdatedAt.UTC().Format(time.RFC3339)
	} else {
		out["updated_at"] = time.Now().UTC().Format(time.RFC3339)
	}
	return out
}

// handleSeedPR stores/updates a PR in the stand-in and, if action is non-empty,
// delivers a signed pull_request webhook event to the App's webhook URL.
func (s *Server) handleSeedPR(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PullRequest
		Action  string `json:"action"`
		Deliver bool   `json:"deliver"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	s.SetPullRequest(body.PullRequest)
	if !body.Deliver && body.Action == "" {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	action := body.Action
	if action == "" {
		action = "opened"
	}
	s.mu.Lock()
	app, secret := s.app, s.secret
	stored := s.prs[strings.ToLower(body.Repo)][body.Number]
	s.mu.Unlock()
	if app == nil {
		http.Error(w, "no App was made", http.StatusNotFound)
		return
	}
	senderLogin := body.SenderLogin
	if senderLogin == "" {
		senderLogin = stored.Author
	}
	senderID := body.SenderID
	if senderID == 0 {
		senderID = stored.AuthorID
	}
	payload, _ := json.Marshal(map[string]any{
		"action":       action,
		"number":       stored.Number,
		"pull_request": prJSON(stored),
		"repository":   map[string]any{"id": stored.BaseRepoID, "full_name": stored.Repo},
		"installation": map[string]any{"id": installation},
		"sender":       map[string]any{"id": senderID, "login": senderLogin},
	})
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(payload)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, app.Hook.URL, bytes.NewReader(payload))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Event", "pull_request")
	req.Header.Set("X-GitHub-Delivery", rand.Text())
	req.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(mac.Sum(nil)))
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer res.Body.Close()
	w.WriteHeader(res.StatusCode)
}

func (s *Server) handleOAuthAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	redirectURI := q.Get("redirect_uri")
	state := q.Get("state")
	if redirectURI == "" {
		http.Error(w, "missing redirect_uri", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	allowed := slices.Clone(s.callbackURLs)
	s.mu.Unlock()
	if !slices.Contains(allowed, redirectURI) {
		http.Error(w, "redirect_uri is not associated with this application", http.StatusBadRequest)
		return
	}
	code := rand.Text()
	s.mu.Lock()
	if s.oauthCodes == nil {
		s.oauthCodes = map[string]OAuthUser{}
	}
	s.oauthCodes[code] = s.oauthUser
	s.mu.Unlock()
	parsedRedirect, err := url.Parse(redirectURI)
	if err != nil || (parsedRedirect.Scheme != "http" && parsedRedirect.Scheme != "https") {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	rq := parsedRedirect.Query()
	rq.Set("code", code)
	rq.Set("state", state)
	parsedRedirect.RawQuery = rq.Encode()
	http.Redirect(w, r, parsedRedirect.String(), http.StatusFound) //nolint:gosec // stand-in test OAuth server redirects back to the test panel callback
}

func (s *Server) handleOAuthToken(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		Code         string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		refuse(w, http.StatusBadRequest, err.Error())
		return
	}
	s.mu.Lock()
	expectedSecret := s.clientSecret
	u, ok := s.oauthCodes[body.Code]
	if ok {
		delete(s.oauthCodes, body.Code)
	}
	s.mu.Unlock()
	if body.ClientSecret != expectedSecret {
		write(w, map[string]string{"error": "incorrect_client_credentials", "error_description": "The client_id and/or client_secret passed are incorrect."})
		return
	}
	if !ok {
		write(w, map[string]string{"error": "bad_verification_code", "error_description": "The code passed is incorrect or expired."})
		return
	}
	tok := "ghu_" + rand.Text()
	s.mu.Lock()
	if s.oauthTokens == nil {
		s.oauthTokens = map[string]OAuthUser{}
	}
	s.oauthTokens[tok] = u
	s.mu.Unlock()
	write(w, map[string]string{"access_token": tok, "token_type": "bearer"})
}

func (s *Server) handleGetUser(w http.ResponseWriter, r *http.Request) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || tok == "" {
		refuse(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	s.mu.Lock()
	u, found := s.oauthTokens[tok]
	s.mu.Unlock()
	if !found {
		refuse(w, http.StatusUnauthorized, "Bad credentials")
		return
	}
	write(w, map[string]any{"id": u.ID, "login": u.Login})
}

func (s *Server) handleIssueComments(w http.ResponseWriter, r *http.Request) {
	// Paths:
	//   GET  /repos/{owner}/{repo}/issues/{pr}/comments
	//   POST /repos/{owner}/{repo}/issues/{pr}/comments
	//   PATCH /repos/{owner}/{repo}/issues/comments/{id}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/repos/"), "/")
	if len(parts) < 5 || parts[2] != "issues" {
		refuse(w, http.StatusNotFound, "Not Found")
		return
	}
	repo := parts[0] + "/" + parts[1]
	s.mu.Lock()
	perm := s.permissions["pull_requests"]
	s.mu.Unlock()
	if r.Method == http.MethodGet {
		if perm != "read" && perm != "write" {
			refuse(w, http.StatusForbidden, "Resource not accessible by integration")
			return
		}
		if len(parts) != 5 || parts[4] != "comments" {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		num, err := strconv.ParseUint(parts[3], 10, 32)
		if err != nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		s.mu.Lock()
		var out []map[string]any
		for _, c := range s.comments {
			if strings.EqualFold(c.Repo, repo) && uint64(c.Number) == num {
				out = append(out, issueCommentJSON(c))
			}
		}
		s.mu.Unlock()
		if out == nil {
			out = []map[string]any{}
		}
		write(w, out)
		return
	}
	if perm != "write" {
		refuse(w, http.StatusForbidden, "Resource not accessible by integration")
		return
	}
	switch {
	case r.Method == http.MethodPost && len(parts) == 5 && parts[4] == "comments":
		num, err := strconv.ParseUint(parts[3], 10, 32)
		if err != nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		var body struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			refuse(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.mu.Lock()
		s.nextComment++
		c := IssueComment{
			ID:          s.nextComment,
			Repo:        repo,
			Number:      uint32(num),
			Body:        body.Body,
			HTMLURL:     fmt.Sprintf("https://github.com/%s/pull/%d#issuecomment-%d", repo, num, s.nextComment),
			AuthorLogin: "dockwell-e2e[bot]",
			AuthorType:  "Bot",
			AppID:       appID,
			AppSlug:     "dockwell-e2e",
		}
		s.comments = append(s.comments, c)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(issueCommentJSON(c))
	case r.Method == http.MethodPatch && len(parts) == 5 && parts[3] == "comments":
		cid, err := strconv.ParseInt(parts[4], 10, 64)
		if err != nil {
			refuse(w, http.StatusNotFound, "Not Found")
			return
		}
		var body struct {
			Body string `json:"body"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			refuse(w, http.StatusUnprocessableEntity, err.Error())
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for i := range s.comments {
			if s.comments[i].ID == cid && strings.EqualFold(s.comments[i].Repo, repo) {
				s.comments[i].Body = body.Body
				c := s.comments[i]
				write(w, issueCommentJSON(c))
				return
			}
		}
		refuse(w, http.StatusNotFound, "Not Found")
	default:
		refuse(w, http.StatusNotFound, "Not Found")
	}
}

func issueCommentJSON(c IssueComment) map[string]any {
	m := map[string]any{
		"id":       c.ID,
		"body":     c.Body,
		"html_url": c.HTMLURL,
	}
	if c.AuthorLogin != "" {
		m["user"] = map[string]any{"login": c.AuthorLogin, "type": c.AuthorType}
	}
	if c.AppID > 0 {
		m["performed_via_github_app"] = map[string]any{"id": c.AppID, "slug": c.AppSlug}
	}
	return m
}
