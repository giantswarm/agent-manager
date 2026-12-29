// Package githosttest is a GitLab for tests, over TLS with its own CA: what it
// answers about a token and to the first request of a clone.
package githosttest

import (
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// Token is an access token and the projects it reaches.
type Token struct {
	Scopes    []string
	ExpiresAt string
	Projects  []string
}

// Server is the instance. Change Tokens and Down through Set.
type Server struct {
	URL    string
	Host   string
	CAFile string

	mu       sync.Mutex
	tokens   map[string]Token
	status   int
	location string
	requests []string
}

// New starts an instance without a token.
func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{tokens: map[string]Token{}}
	srv := httptest.NewTLSServer(http.HandlerFunc(s.serve))
	t.Cleanup(srv.Close)
	s.URL, s.Host = srv.URL, strings.TrimPrefix(srv.URL, "https://")
	s.CAFile = filepath.Join(t.TempDir(), "ca.crt")
	if err := os.WriteFile(s.CAFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	return s
}

// Grant makes token valid; Revoke makes GitLab refuse it, as it refuses an
// expired one.
func (s *Server) Grant(token string, t Token) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tokens[token] = t
}

// Revoke is the end of token.
func (s *Server) Revoke(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.tokens, token)
}

// Answer makes every answer status, with location when it redirects; 0 ends
// it.
func (s *Server) Answer(status int, location string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status, s.location = status, location
}

// Requests are the paths asked for so far.
func (s *Server) Requests() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = append(s.requests, r.URL.Path)
	if s.status != 0 {
		if s.location != "" {
			w.Header().Set("Location", s.location)
		}
		w.WriteHeader(s.status)
		return
	}
	if r.URL.Path == "/api/v4/personal_access_tokens/self" {
		token, ok := s.tokens[r.Header.Get("PRIVATE-TOKEN")]
		if !ok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"active": true, "revoked": false, "expires_at": token.ExpiresAt, "scopes": token.Scopes})
		return
	}
	project, found := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/"), ".git/info/refs")
	if !found || r.URL.Query().Get("service") != "git-upload-pack" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	_, password, _ := r.BasicAuth()
	token, ok := s.tokens[password]
	switch {
	case !ok:
		w.WriteHeader(http.StatusUnauthorized)
	case !slices.Contains(token.Projects, project):
		// GitLab's answer to a group or project token, valid as it is.
		w.WriteHeader(http.StatusUnauthorized)
	}
}
