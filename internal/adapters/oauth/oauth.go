// Package oauth gets and caches access tokens for the real adapters, with
// the standard library only. Three grants, each from public documentation:
//
//   - client credentials (Microsoft identity platform, app-only Graph)
//   - refresh token (Zoho accounts; Microsoft delegated sign-in)
//   - JWT bearer, RS256 (DocuSign's JWT grant)
//
// A token is cached until shortly before it expires. Do sends a request
// with the token and, on a 401, fetches a new token once and repeats the
// request once (I1). A grant the server says is no longer valid
// (invalid_grant, Zoho's invalid_code, consent_required,
// interaction_required) marks the manager revoked: Health turns red and no
// further token request is made until Reset (I2), so a revoked grant is
// never hammered and never silently replaced.
//
// Secrets and tokens never appear in an error this package returns.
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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrGrantRevoked is wrapped by every error from a manager whose grant
// the token server refused as no longer valid.
var ErrGrantRevoked = errors.New("the grant was refused as no longer valid; a person must sign in or re-consent")

// earlyRefresh is how long before its expiry a cached token is replaced.
const earlyRefresh = 60 * time.Second

// TokenError is an OAuth error answer from a token endpoint (RFC 6749
// §5.2): its code and description, never the request's secrets.
type TokenError struct {
	Status      int
	Code        string
	Description string
}

func (e *TokenError) Error() string {
	d := e.Description
	if len(d) > 200 {
		d = d[:200]
	}
	if d == "" {
		return fmt.Sprintf("token endpoint answered %d: %s", e.Status, e.Code)
	}
	return fmt.Sprintf("token endpoint answered %d: %s (%s)", e.Status, e.Code, Redact(d))
}

// Unwrap makes a revoking code match ErrGrantRevoked.
func (e *TokenError) Unwrap() error {
	if revokes(e.Code) {
		return ErrGrantRevoked
	}
	return nil
}

func revokes(code string) bool {
	switch code {
	case "invalid_grant", "invalid_code", "consent_required", "interaction_required":
		return true
	}
	return false
}

// JWTClaims are the claims of a JWT bearer assertion (DocuSign: iss is
// the integration key, sub the user's GUID, aud the auth host without
// scheme).
type JWTClaims struct {
	Issuer   string
	Subject  string
	Audience string
	Scope    string
	Lifetime time.Duration // default one hour
}

// Manager gets, caches and refreshes the access token for one grant.
type Manager struct {
	grant    string // client_credentials | refresh_token | jwt_bearer
	tokenURL string
	clientID string
	secret   string
	scope    string
	claims   JWTClaims
	key      *rsa.PrivateKey
	client   *http.Client
	now      func() time.Time
	// Scheme is the Authorization scheme Do sends ("Bearer" by default;
	// Zoho documents "Zoho-oauthtoken").
	Scheme string

	mu      sync.Mutex
	refresh string // the refresh token; replaced when the server rotates it
	token   string
	expires time.Time
	revoked error // the refusal that revoked the grant
	lastErr string
	lastOK  time.Time
	store   string // where a rotated refresh token is kept ("" = memory only)
	seed    string // SHA-256 of the refresh token the manager was started with
	saveErr string
}

func newManager(grant, tokenURL string, hc *http.Client) *Manager {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Manager{grant: grant, tokenURL: tokenURL, client: hc, now: time.Now, Scheme: "Bearer"}
}

// ClientCredentials is the client credentials grant with a shared secret.
func ClientCredentials(tokenURL, clientID, secret, scope string, hc *http.Client) *Manager {
	m := newManager("client_credentials", tokenURL, hc)
	m.clientID, m.secret, m.scope = clientID, secret, scope
	return m
}

// RefreshToken is the refresh token grant. A rotated refresh token in the
// answer replaces the one held, in memory, and in the local file PersistTo
// names. An empty secret is a public client's: none is sent.
func RefreshToken(tokenURL, clientID, secret, refresh, scope string, hc *http.Client) *Manager {
	m := newManager("refresh_token", tokenURL, hc)
	m.clientID, m.secret, m.refresh, m.scope = clientID, secret, refresh, scope
	return m
}

// JWTBearer is the JWT bearer grant (RFC 7523) with an RS256 assertion.
func JWTBearer(tokenURL string, c JWTClaims, key *rsa.PrivateKey, hc *http.Client) *Manager {
	m := newManager("jwt_bearer", tokenURL, hc)
	m.claims, m.key = c, key
	return m
}

// storedRefresh is the local file a rotated refresh token is kept in.
type storedRefresh struct {
	Seed         string `json:"seed_sha256"`
	RefreshToken string `json:"refresh_token"`
	Saved        string `json:"saved"`
}

func seedHash(rt string) string {
	sum := sha256.Sum256([]byte(rt))
	return fmt.Sprintf("%x", sum)
}

// PersistTo keeps the refresh token the server rotates in the file at
// path (mode 0600, written through a temporary file and a rename), and
// loads a token saved there earlier: a restart does not lose a rotated
// token. The saved token is used only when it was rotated from the token
// this manager was started with; a new sign-in (a new value in the
// environment) wins. The token is never logged; an error names the path
// only.
func (m *Manager) PersistTo(path string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.grant != "refresh_token" {
		return errors.New("oauth: only a refresh token grant has a token to keep")
	}
	m.store = path
	m.seed = seedHash(m.refresh)
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("oauth: read the saved refresh token at %s: %v", path, errors.Unwrap(err))
	}
	var sr storedRefresh
	if json.Unmarshal(b, &sr) != nil {
		return fmt.Errorf("oauth: the saved refresh token at %s is not readable; it is ignored", path)
	}
	if sr.Seed == m.seed && sr.RefreshToken != "" {
		m.refresh = sr.RefreshToken
	}
	return nil
}

// saveLocked writes the current refresh token to the store, if any.
func (m *Manager) saveLocked() {
	if m.store == "" {
		return
	}
	err := func() error {
		if err := os.MkdirAll(filepath.Dir(m.store), 0o700); err != nil {
			return err
		}
		b, _ := json.Marshal(storedRefresh{Seed: m.seed, RefreshToken: m.refresh, Saved: m.now().UTC().Format(time.RFC3339)})
		tmp, err := os.CreateTemp(filepath.Dir(m.store), ".refresh-*")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if err := tmp.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
			tmp.Close()
			return err
		}
		if _, err := tmp.Write(b); err != nil {
			tmp.Close()
			return err
		}
		if err := tmp.Close(); err != nil {
			return err
		}
		return os.Rename(tmp.Name(), m.store)
	}()
	m.saveErr = ""
	if err != nil {
		m.saveErr = "cannot write " + m.store
	}
}

// ParseRSAPrivateKey reads a PEM RSA private key (PKCS #1 or PKCS #8).
func ParseRSAPrivateKey(pemBytes []byte) (*rsa.PrivateKey, error) {
	b, _ := pem.Decode(pemBytes)
	if b == nil {
		return nil, errors.New("oauth: no PEM block in the private key")
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, errors.New("oauth: the private key is neither PKCS #1 nor PKCS #8 RSA")
	}
	rk, ok := k.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New("oauth: the private key is not an RSA key")
	}
	return rk, nil
}

// Token returns a valid access token, from the cache when it has one.
func (m *Manager) Token(ctx context.Context) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.revoked != nil {
		return "", m.revoked
	}
	if m.token != "" && m.now().Before(m.expires.Add(-earlyRefresh)) {
		return m.token, nil
	}
	return m.fetchLocked(ctx)
}

// Invalidate drops the cached token if it is still tok, so the next Token
// fetches a new one.
func (m *Manager) Invalidate(tok string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.token == tok {
		m.token = ""
	}
}

// Reset clears a revoked state (after a person has signed in again and
// the new grant is in place).
func (m *Manager) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.revoked, m.token, m.lastErr = nil, "", ""
}

// SetRefreshToken replaces the refresh token and clears a revoked state.
func (m *Manager) SetRefreshToken(rt string) {
	m.mu.Lock()
	m.refresh = rt
	m.mu.Unlock()
	m.Reset()
}

// Health reports whether the grant works, with a reason when it does not.
func (m *Manager) Health() (bool, string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case m.revoked != nil:
		return false, m.revoked.Error()
	case m.saveErr != "":
		return false, "the rotated refresh token could not be saved locally (a restart would lose it): " + m.saveErr
	case m.lastErr != "":
		return false, "last token request failed: " + m.lastErr
	case m.lastOK.IsZero():
		return true, "no token requested yet"
	}
	return true, "token obtained " + m.lastOK.UTC().Format(time.RFC3339)
}

func (m *Manager) fetchLocked(ctx context.Context) (string, error) {
	form := url.Values{}
	switch m.grant {
	case "client_credentials":
		form.Set("grant_type", "client_credentials")
		form.Set("client_id", m.clientID)
		form.Set("client_secret", m.secret)
		form.Set("scope", m.scope)
	case "refresh_token":
		form.Set("grant_type", "refresh_token")
		form.Set("client_id", m.clientID)
		if m.secret != "" { // a public client (device code sign-in) has none
			form.Set("client_secret", m.secret)
		}
		form.Set("refresh_token", m.refresh)
		if m.scope != "" {
			form.Set("scope", m.scope)
		}
	case "jwt_bearer":
		a, err := m.assertion()
		if err != nil {
			return "", err
		}
		form.Set("grant_type", "urn:ietf:params:oauth:grant-type:jwt-bearer")
		form.Set("assertion", a)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", m.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", errors.New("oauth: bad token URL")
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := m.client.Do(req)
	if err != nil {
		m.lastErr = "transport: " + Redact(err.Error())
		return "", fmt.Errorf("oauth: token request: %s", m.lastErr)
	}
	defer resp.Body.Close()
	var body struct {
		AccessToken  string          `json:"access_token"`
		RefreshToken string          `json:"refresh_token"`
		ExpiresIn    json.RawMessage `json:"expires_in"`
		Error        string          `json:"error"`
		Description  string          `json:"error_description"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body)
	// Zoho answers some refusals inside HTTP 200: an error field always wins.
	if body.Error != "" || resp.StatusCode != 200 || body.AccessToken == "" {
		code := body.Error
		if code == "" {
			code = "no_token"
		}
		te := &TokenError{Status: resp.StatusCode, Code: code, Description: body.Description}
		if revokes(code) {
			m.revoked = fmt.Errorf("oauth: %w", te)
			m.token = ""
			return "", m.revoked
		}
		m.lastErr = te.Error()
		return "", fmt.Errorf("oauth: %w", te)
	}
	secs, _ := strconv.Atoi(strings.Trim(string(body.ExpiresIn), `"`))
	if secs <= 0 {
		secs = 300
	}
	if body.RefreshToken != "" && m.grant == "refresh_token" {
		m.refresh = body.RefreshToken
		m.saveLocked()
	}
	m.token = body.AccessToken
	m.expires = m.now().Add(time.Duration(secs) * time.Second)
	m.lastErr, m.lastOK = "", m.now()
	return m.token, nil
}

func (m *Manager) assertion() (string, error) {
	if m.key == nil {
		return "", errors.New("oauth: no RSA key for the JWT grant")
	}
	life := m.claims.Lifetime
	if life <= 0 {
		life = time.Hour
	}
	now := m.now()
	hdr, _ := json.Marshal(map[string]string{"alg": "RS256", "typ": "JWT"})
	cl := map[string]any{"iss": m.claims.Issuer, "sub": m.claims.Subject, "aud": m.claims.Audience,
		"iat": now.Unix(), "exp": now.Add(life).Unix()}
	if m.claims.Scope != "" {
		cl["scope"] = m.claims.Scope
	}
	cb, _ := json.Marshal(cl)
	signing := base64.RawURLEncoding.EncodeToString(hdr) + "." + base64.RawURLEncoding.EncodeToString(cb)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, m.key, crypto.SHA256, sum[:])
	if err != nil {
		return "", errors.New("oauth: signing the assertion failed")
	}
	return signing + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Do sends the request newReq builds with the access token. On a 401 it
// drops the token, fetches a new one and sends a fresh request once more
// (I1); whatever that answers is returned. newReq is called once per send.
func (m *Manager) Do(ctx context.Context, hc *http.Client, newReq func() (*http.Request, error)) (*http.Response, error) {
	if hc == nil {
		hc = m.client
	}
	var resp *http.Response
	for try := 0; try < 2; try++ {
		tok, err := m.Token(ctx)
		if err != nil {
			return nil, err
		}
		req, err := newReq()
		if err != nil {
			return nil, err
		}
		req = req.WithContext(ctx)
		req.Header.Set("Authorization", m.Scheme+" "+tok)
		resp, err = hc.Do(req)
		if err != nil {
			return nil, errors.New(Redact(err.Error()))
		}
		if resp.StatusCode != http.StatusUnauthorized || try == 1 {
			return resp, nil
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		m.Invalidate(tok)
	}
	return resp, nil
}

// RateLimited is returned by an adapter whose target answered 429 (or
// said its credits are used up): nothing was done, and the caller should
// wait RetryAfter before asking again (I3).
type RateLimited struct {
	RetryAfter time.Duration
	Detail     string
}

func (e *RateLimited) Error() string {
	return fmt.Sprintf("rate limited (retry after %s): %s", e.RetryAfter, e.Detail)
}

// RetryAfter reads a Retry-After header: delay-seconds or an HTTP date.
// Zero when absent or unreadable.
func RetryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if n, err := strconv.Atoi(v); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil && t.After(now) {
		return t.Sub(now)
	}
	return 0
}

// Doer sends a request with a token (Manager.Do).
type Doer interface {
	Do(ctx context.Context, hc *http.Client, newReq func() (*http.Request, error)) (*http.Response, error)
}

// DoLimited is Do that honours a 429 (I3): when the target's Retry-After
// (one second when it gives none) is within maxWait and the context's
// deadline, it waits and sends once more; otherwise, or on a second 429,
// it returns *RateLimited and the caller queues the work.
func DoLimited(ctx context.Context, d Doer, hc *http.Client, newReq func() (*http.Request, error), maxWait time.Duration) (*http.Response, error) {
	for try := 0; ; try++ {
		resp, err := d.Do(ctx, hc, newReq)
		if err != nil || resp.StatusCode != http.StatusTooManyRequests {
			return resp, err
		}
		wait := RetryAfter(resp.Header, time.Now())
		if resp.Header.Get("Retry-After") == "" {
			wait = time.Second
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
		resp.Body.Close()
		dl, has := ctx.Deadline()
		if try > 0 || wait > maxWait || (has && time.Now().Add(wait).After(dl)) {
			return nil, &RateLimited{RetryAfter: wait, Detail: "the target answered 429 Too Many Requests"}
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

var redactions = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)(\S+\s+)?\S+`),
	regexp.MustCompile(`(?i)\b(bearer|zoho-oauthtoken)\s+[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`(?i)("?(access_token|refresh_token|client_secret|assertion|id_token)"?\s*[:=]\s*"?)[^"&\s,}]+`),
}

// Redact removes Authorization values, bearer tokens and token-shaped
// form or JSON fields from s, for logs and errors.
func Redact(s string) string {
	s = redactions[0].ReplaceAllString(s, "${1}[redacted]")
	s = redactions[1].ReplaceAllString(s, "${1} [redacted]")
	return redactions[2].ReplaceAllString(s, "${1}[redacted]")
}
