package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// rotatingServer issues a new refresh token on every grant (rt-<n>) and
// records the refresh tokens it was sent and the client secrets.
type rotatingServer struct {
	*httptest.Server
	mu      sync.Mutex
	n       int
	seen    []string
	secrets []string
}

func newRotatingServer(t *testing.T) *rotatingServer {
	rs := &rotatingServer{}
	rs.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		rs.mu.Lock()
		defer rs.mu.Unlock()
		rs.n++
		rs.seen = append(rs.seen, r.PostForm.Get("refresh_token"))
		_, has := r.PostForm["client_secret"]
		if has {
			rs.secrets = append(rs.secrets, r.PostForm.Get("client_secret"))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 3600,
			"refresh_token": "rotated-rt-" + string(rune('0'+rs.n))})
	}))
	t.Cleanup(rs.Close)
	return rs
}

// A rotated refresh token is written to the local file and a manager
// started later from the same seed (the variable in .env) uses it, so a
// restart does not lose it.
func TestRotatedRefreshTokenSurvivesRestart(t *testing.T) {
	rs := newRotatingServer(t)
	path := filepath.Join(t.TempDir(), "tokens", "m365.json")
	m := RefreshToken(rs.URL, "cid", "", "seed-rt", "", nil)
	if err := m.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), "rotated-rt-1") || strings.Contains(string(b), "seed-rt") {
		t.Fatalf("file holds %s; want the rotated token and only a hash of the seed", b)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
			t.Fatalf("file mode %v, want 0600", fi.Mode().Perm())
		}
	}

	// Restart: a new manager from the same .env value.
	m2 := RefreshToken(rs.URL, "cid", "", "seed-rt", "", nil)
	if err := m2.PersistTo(path); err != nil {
		t.Fatal(err)
	}
	if _, err := m2.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := rs.seen; len(got) != 2 || got[0] != "seed-rt" || got[1] != "rotated-rt-1" {
		t.Fatalf("refresh tokens sent = %v, want the seed then the rotated one", got)
	}
	// A public client sends no client secret.
	if len(rs.secrets) != 0 {
		t.Fatalf("client_secret sent %d times by a public client", len(rs.secrets))
	}
}

// A new sign-in (a new value in .env) wins over a token rotated from the
// old one.
func TestNewSeedWinsOverPersistedToken(t *testing.T) {
	rs := newRotatingServer(t)
	path := filepath.Join(t.TempDir(), "m365.json")
	m := RefreshToken(rs.URL, "cid", "", "old-seed", "", nil)
	_ = m.PersistTo(path)
	if _, err := m.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	m2 := RefreshToken(rs.URL, "cid", "", "new-seed", "", nil)
	_ = m2.PersistTo(path)
	if _, err := m2.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rs.seen[1] != "new-seed" {
		t.Fatalf("second manager sent %q, want the new seed", rs.seen[1])
	}
}

// A store that cannot be written turns health amber-red with a reason
// that names no token.
func TestUnwritableStoreIsReported(t *testing.T) {
	rs := newRotatingServer(t)
	dir := t.TempDir()
	blocker := filepath.Join(dir, "file")
	if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := RefreshToken(rs.URL, "cid", "", "seed-rt", "", nil)
	_ = m.PersistTo(filepath.Join(blocker, "sub", "m365.json")) // a file stands where a directory should
	if _, err := m.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	ok, why := m.Health()
	if ok || !strings.Contains(why, "could not be saved") || strings.Contains(why, "rotated-rt") {
		t.Fatalf("health = %v %q", ok, why)
	}
}
