// SPDX-License-Identifier: AGPL-3.0-only

package gltest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

type projectHook struct {
	ID        int64  `json:"id"`
	URL       string `json:"url"`
	Token     string `json:"token"`
	Push      bool   `json:"push_events"`
	VerifySSL bool   `json:"enable_ssl_verification"`
}

// ProjectHooks returns a test snapshot without credentials.
func (s *Server) ProjectHooks(project string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.hooks[project])
}

// DenyHooks has GitLab refuse hook access even when the token has api scope.
func (s *Server) DenyHooks(project string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denyHooks[project] = true
}

func (s *Server) handleHooks(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.EscapedPath(), "/api/v4/projects/")
	encoded, tail, _ := strings.Cut(path, "/hooks")
	project, err := url.PathUnescape(encoded)
	if err != nil {
		http.Error(w, "bad project", http.StatusBadRequest)
		return
	}
	tok, ok := s.auth(r)
	if !ok || !tok.Active || tok.Revoked {
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	s.mu.Lock()
	denied := s.denyHooks[project]
	s.mu.Unlock()
	if denied || !slices.Contains(tok.Scopes, "api") {
		writeJSON(w, http.StatusForbidden, map[string]string{"message": "private provider diagnostic"})
		return
	}
	if tail == "" && r.Method == http.MethodGet {
		s.mu.Lock()
		out := []projectHook{}
		for _, hook := range s.hooks[project] {
			hook.Token = ""
			out = append(out, hook)
		}
		s.mu.Unlock()
		writeJSON(w, http.StatusOK, out)
		return
	}
	hookID, route, _ := strings.Cut(strings.TrimPrefix(tail, "/"), "/")
	id, _ := strconv.ParseInt(hookID, 10, 64)
	if route == "test/push_events" && r.Method == http.MethodPost {
		s.deliverTestHook(w, r, project, id)
		return
	}
	if r.Method == http.MethodDelete && id > 0 {
		s.mu.Lock()
		delete(s.hooks[project], id)
		s.mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if r.Method != http.MethodPost && r.Method != http.MethodPut {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	var hook projectHook
	if err := json.NewDecoder(r.Body).Decode(&hook); err != nil || hook.URL == "" || hook.Token == "" || !hook.Push || !hook.VerifySSL {
		http.Error(w, "invalid push hook settings", http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	if s.hooks[project] == nil {
		s.hooks[project] = map[int64]projectHook{}
	}
	status := http.StatusOK
	if r.Method == http.MethodPost {
		s.nextID++
		id = s.nextID
		status = http.StatusCreated
	} else if _, found := s.hooks[project][id]; !found {
		s.mu.Unlock()
		w.WriteHeader(http.StatusNotFound)
		return
	}
	hook.ID = id
	s.hooks[project][id] = hook
	s.mu.Unlock()
	hook.Token = ""
	writeJSON(w, status, hook)
}

func (s *Server) deliverTestHook(w http.ResponseWriter, r *http.Request, project string, id int64) {
	s.mu.Lock()
	hook, found := s.hooks[project][id]
	var repo Project
	for _, p := range s.projects {
		if p.PathWithNamespace == project {
			repo = p
			break
		}
	}
	s.nextID++
	delivery := s.nextID
	s.mu.Unlock()
	if !found {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	panel, err := url.Parse(hook.URL)
	if err != nil || (panel.Hostname() != "localhost" && !net.ParseIP(panel.Hostname()).IsLoopback()) {
		http.Error(w, "test delivery needs a loopback panel", http.StatusBadRequest)
		return
	}
	body, err := json.Marshal(map[string]any{
		"ref":   "refs/heads/" + repo.DefaultBranch,
		"after": strings.Repeat("a", 40),
		"project": map[string]string{
			"web_url": repo.WebURL, "git_http_url": repo.WebURL + ".git", "default_branch": repo.DefaultBranch,
		},
	})
	if err != nil {
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	push, err := http.NewRequestWithContext(r.Context(), http.MethodPost, panel.String(), bytes.NewReader(body))
	if err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	push.Header.Set("Content-Type", "application/json")
	push.Header.Set("X-Gitlab-Event", "Push Hook")
	push.Header.Set("X-Gitlab-Event-UUID", fmt.Sprintf("test-%d", delivery))
	push.Header.Set("X-Gitlab-Token", hook.Token)
	client := &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	res, err := client.Do(push)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusAccepted {
		http.Error(w, "panel refused the test delivery", http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{})
}
