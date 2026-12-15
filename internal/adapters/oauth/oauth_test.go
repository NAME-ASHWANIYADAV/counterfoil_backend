package oauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// tokenServer mimics a token endpoint: each grant returns tok-<n>, or the
// documented error body when fail is set.
type tokenServer struct {
	*httptest.Server
	calls atomic.Int32
	fail  atomic.Value // string: "" or an OAuth error code
	form  atomic.Value // last form seen
	code  int          // HTTP status for errors (Zoho can answer 200)
}

func newTokenServer(t *testing.T) *tokenServer {
	ts := &tokenServer{code: 400}
	ts.fail.Store("")
	ts.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			http.Error(w, "bad request", 400)
			return
		}
		_ = r.ParseForm()
		ts.form.Store(r.PostForm)
		n := ts.calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if code := ts.fail.Load().(string); code != "" {
			w.WriteHeader(ts.code)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": code, "error_description": "AADSTS70000: the grant is not valid"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"token_type": "Bearer", "expires_in": 3599,
			"access_token": "tok-" + string(rune('0'+n))})
	}))
	t.Cleanup(ts.Close)
	return ts
}

func TestClientCredentialsFormAndCache(t *testing.T) {
	ts := newTokenServer(t)
	m := ClientCredentials(ts.URL, "app-id", "s3cret", "https://graph.microsoft.com/.default", nil)
	for i := 0; i < 3; i++ {
		tok, err := m.Token(context.Background())
		if err != nil || tok != "tok-1" {
			t.Fatalf("token = %q, %v", tok, err)
		}
	}
	if n := ts.calls.Load(); n != 1 {
		t.Fatalf("token requests = %d, want 1 (cached)", n)
	}
	f := ts.form.Load().(url.Values)
	if f["grant_type"][0] != "client_credentials" || f["client_id"][0] != "app-id" || f["client_secret"][0] != "s3cret" || f["scope"][0] != "https://graph.microsoft.com/.default" {
		t.Fatalf("form = %v", f)
	}
}

func TestExpiredTokenIsFetchedAgain(t *testing.T) {
	ts := newTokenServer(t)
	now := time.Now()
	m := ClientCredentials(ts.URL, "a", "s", "x", nil)
	m.now = func() time.Time { return now }
	_, _ = m.Token(context.Background())
	now = now.Add(3599 * time.Second) // inside the early-refresh margin
	tok, _ := m.Token(context.Background())
	if tok != "tok-2" || ts.calls.Load() != 2 {
		t.Fatalf("token = %q after expiry, calls %d", tok, ts.calls.Load())
	}
}

func TestRefreshTokenGrantKeepsRotatedToken(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		seen = append(seen, r.PostForm.Get("refresh_token"))
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "at", "expires_in": 1, "refresh_token": "rt-2"})
	}))
	defer srv.Close()
	m := RefreshToken(srv.URL, "cid", "sec", "rt-1", "", nil)
	if _, err := m.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.Invalidate("at")
	if _, err := m.Token(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 || seen[0] != "rt-1" || seen[1] != "rt-2" {
		t.Fatalf("refresh tokens sent = %v", seen)
	}
}

// I1: a 401 refreshes the token once and repeats the request once; a
// second 401 is returned, never looped on.
func TestDoRefreshesOnceOn401(t *testing.T) {
	ts := newTokenServer(t)
	var api atomic.Int32
	var auths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.Add(1)
		auths = append(auths, r.Header.Get("Authorization"))
		if r.Header.Get("Authorization") == "Bearer tok-1" {
			w.WriteHeader(401)
			_, _ = w.Write([]byte(`{"error":{"code":"InvalidAuthenticationToken","message":"Access token has expired or is not yet valid."}}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()
	m := ClientCredentials(ts.URL, "a", "s", "x", nil)
	resp, err := m.Do(context.Background(), http.DefaultClient, func() (*http.Request, error) {
		return http.NewRequest("GET", srv.URL, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 200 || api.Load() != 2 || ts.calls.Load() != 2 {
		t.Fatalf("status %d, api calls %d, token calls %d", resp.StatusCode, api.Load(), ts.calls.Load())
	}
	if auths[1] != "Bearer tok-2" {
		t.Fatalf("retry used %q", auths[1])
	}

	// Always 401: exactly one refresh and one repeat.
	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) }))
	defer srv2.Close()
	before := ts.calls.Load()
	resp, err = m.Do(context.Background(), http.DefaultClient, func() (*http.Request, error) {
		return http.NewRequest("GET", srv2.URL, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 || ts.calls.Load()-before != 1 {
		t.Fatalf("status %d, refreshes %d", resp.StatusCode, ts.calls.Load()-before)
	}
}

// I2: invalid_grant (and Zoho's invalid_code, which may come inside HTTP
// 200) marks the grant revoked: health red, and no further token calls
// until Reset.
func TestRevokedGrantTurnsHealthRed(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
	}{{"invalid_grant", 400}, {"invalid_code", 200}, {"consent_required", 400}, {"interaction_required", 400}} {
		ts := newTokenServer(t)
		ts.code = tc.status
		ts.fail.Store(tc.code)
		m := RefreshToken(ts.URL, "cid", "sec", "rt", "", nil)
		_, err := m.Token(context.Background())
		if !errors.Is(err, ErrGrantRevoked) {
			t.Fatalf("%s: err = %v, want ErrGrantRevoked", tc.code, err)
		}
		var te *TokenError
		if !errors.As(err, &te) || te.Code != tc.code {
			t.Fatalf("%s: token error = %v", tc.code, err)
		}
		if ok, detail := m.Health(); ok || !strings.Contains(detail, tc.code) {
			t.Fatalf("%s: health ok=%v %q", tc.code, ok, detail)
		}
		_, _ = m.Token(context.Background())
		if n := ts.calls.Load(); n != 1 {
			t.Fatalf("%s: token calls after revoke = %d, want 1", tc.code, n)
		}
		ts.fail.Store("")
		m.Reset()
		if _, err := m.Token(context.Background()); err != nil {
			t.Fatalf("%s: after reset: %v", tc.code, err)
		}
		if ok, _ := m.Health(); !ok {
			t.Fatalf("%s: health still red after reset", tc.code)
		}
	}
}

// A transient token failure is an error but not a revoked grant.
func TestTransientTokenFailureIsNotRevoked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(503) }))
	defer srv.Close()
	m := ClientCredentials(srv.URL, "a", "s", "x", nil)
	_, err := m.Token(context.Background())
	if err == nil || errors.Is(err, ErrGrantRevoked) {
		t.Fatalf("err = %v", err)
	}
}

func TestJWTBearerSignsRS256(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	pemKey := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	parsed, err := ParseRSAPrivateKey(pemKey)
	if err != nil {
		t.Fatal(err)
	}
	var assertion string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		if r.PostForm.Get("grant_type") != "urn:ietf:params:oauth:grant-type:jwt-bearer" {
			w.WriteHeader(400)
			return
		}
		assertion = r.PostForm.Get("assertion")
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "ds", "token_type": "Bearer", "expires_in": 3600})
	}))
	defer srv.Close()
	now := time.Unix(1_800_000_000, 0)
	m := JWTBearer(srv.URL, JWTClaims{Issuer: "ik", Subject: "user-guid", Audience: "account-d.docusign.com", Scope: "signature impersonation"}, parsed, nil)
	m.now = func() time.Time { return now }
	if tok, err := m.Token(context.Background()); err != nil || tok != "ds" {
		t.Fatalf("token %q, %v", tok, err)
	}
	parts := strings.Split(assertion, ".")
	if len(parts) != 3 {
		t.Fatalf("assertion %q", assertion)
	}
	hb, _ := base64.RawURLEncoding.DecodeString(parts[0])
	cb, _ := base64.RawURLEncoding.DecodeString(parts[1])
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	var hdr, cl map[string]any
	_ = json.Unmarshal(hb, &hdr)
	_ = json.Unmarshal(cb, &cl)
	if hdr["alg"] != "RS256" || hdr["typ"] != "JWT" {
		t.Fatalf("header %v", hdr)
	}
	if cl["iss"] != "ik" || cl["sub"] != "user-guid" || cl["aud"] != "account-d.docusign.com" || cl["scope"] != "signature impersonation" ||
		cl["iat"].(float64) != 1_800_000_000 || cl["exp"].(float64) != 1_800_003_600 {
		t.Fatalf("claims %v", cl)
	}
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
}

// Secrets never appear in errors; Authorization values are redacted.
func TestErrorsAndRedactionCarryNoSecret(t *testing.T) {
	ts := newTokenServer(t)
	ts.fail.Store("invalid_client")
	m := ClientCredentials(ts.URL, "app", "VERY-SECRET", "x", nil)
	_, err := m.Token(context.Background())
	if err == nil || strings.Contains(err.Error(), "VERY-SECRET") {
		t.Fatalf("err = %v", err)
	}
	for _, s := range []string{"Authorization: Bearer abc.def.ghi", "authorization: Zoho-oauthtoken 1000.xyz", `"access_token":"abc123"`, "refresh_token=rt-9&x=1"} {
		got := Redact(s)
		for _, secret := range []string{"abc.def.ghi", "1000.xyz", "abc123", "rt-9"} {
			if strings.Contains(got, secret) {
				t.Fatalf("Redact(%q) = %q", s, got)
			}
		}
	}
}

func TestRetryAfter(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After", "7")
	if d := RetryAfter(h, time.Now()); d != 7*time.Second {
		t.Fatalf("seconds: %v", d)
	}
	now := time.Date(2026, 12, 15, 10, 0, 0, 0, time.UTC)
	h.Set("Retry-After", now.Add(30*time.Second).Format(http.TimeFormat))
	if d := RetryAfter(h, now); d != 30*time.Second {
		t.Fatalf("date: %v", d)
	}
	h.Del("Retry-After")
	if d := RetryAfter(h, now); d != 0 {
		t.Fatalf("none: %v", d)
	}
}

// I3: a 429 is honoured: a short Retry-After is waited out once; a long
// one comes back as RateLimited without a second send.
func TestDoLimitedHonoursRetryAfter(t *testing.T) {
	ts := newTokenServer(t)
	m := ClientCredentials(ts.URL, "a", "s", "x", nil)
	var calls atomic.Int32
	after := "0"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", after)
			w.WriteHeader(429)
			return
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	get := func() (*http.Request, error) { return http.NewRequest("GET", srv.URL, nil) }
	resp, err := DoLimited(context.Background(), m, nil, get, 2*time.Second)
	if err != nil || resp.StatusCode != 200 || calls.Load() != 2 {
		t.Fatalf("short wait: %v, calls %d", err, calls.Load())
	}
	resp.Body.Close()
	calls.Store(0)
	after = "120"
	_, err = DoLimited(context.Background(), m, nil, get, 2*time.Second)
	var rl *RateLimited
	if !errors.As(err, &rl) || rl.RetryAfter != 120*time.Second || calls.Load() != 1 {
		t.Fatalf("long wait: %v, calls %d", err, calls.Load())
	}
}
