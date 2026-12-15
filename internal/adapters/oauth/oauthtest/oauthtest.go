// Package oauthtest is a token endpoint for adapter tests: each grant
// returns tok-1, tok-2, ...; Fail makes it answer a documented OAuth error.
package oauthtest

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"counterfoil/internal/adapters/oauth"
)

// Server is a token endpoint.
type Server struct {
	*httptest.Server
	mu    sync.Mutex
	n     int
	fail  string
	Calls int
}

// New starts a token endpoint closed with the test.
func New(t *testing.T) *Server {
	s := &Server{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.Calls++
		w.Header().Set("Content-Type", "application/json")
		if s.fail != "" {
			w.WriteHeader(400)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": s.fail, "error_description": "refused by the test"})
			return
		}
		s.n++
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": fmt.Sprintf("tok-%d", s.n), "token_type": "Bearer", "expires_in": 3600})
	}))
	t.Cleanup(s.Close)
	return s
}

// Fail makes every later grant answer code ("" restores success).
func (s *Server) Fail(code string) {
	s.mu.Lock()
	s.fail = code
	s.mu.Unlock()
}

// Current is the last token issued ("" before any).
func (s *Server) Current() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n == 0 {
		return ""
	}
	return fmt.Sprintf("tok-%d", s.n)
}

// Manager is a refresh-token manager against this endpoint.
func (s *Server) Manager() *oauth.Manager {
	return oauth.RefreshToken(s.URL, "test-client", "test-secret", "test-refresh", "", nil)
}
