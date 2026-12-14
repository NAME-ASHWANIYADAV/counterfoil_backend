package webapp

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/kernel"
	"counterfoil/internal/mocksrv"
)

// newOfferServer is a server whose esign family goes to a fake, with the
// offers package active and one offer drafted by HR Ops.
func newOfferServer(t *testing.T, opts ...func(*kernel.Config)) (*Server, *kernel.App, string) {
	t.Helper()
	f := adaptertest.New("esignfake", "esign.envelope.create", "esign.envelope.void", "esign.envelope.correct", "hris.offer.update")
	spec := f.Spec.Actions["esign.envelope.create"]
	spec.WriteFields = []string{"employee_id", "offer_ref", "signer_name", "signer_email", "document_hash", "template_version", "subject"}
	f.Spec.Actions["esign.envelope.create"] = spec
	reg := adapters.NewRegistry(adapters.Bindings{Format: adapters.BindingsFormat, Families: map[string]string{"esign": f.Name(), "hris": f.Name()}})
	if err := reg.Register(f); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join("..", "..")
	cfg := kernel.Config{
		DataDir: t.TempDir(), SignerURL: "http://127.0.0.1:1",
		ExtDir:     filepath.Join(root, "extensions"),
		PolicyPath: filepath.Join(root, "policy", "reserved.json"),
		RulesPath:  filepath.Join(root, "rules", "rulepack.json"), UsersPath: filepath.Join(root, "rules", "users.json"),
		EmployeesPath: filepath.Join(root, "rules", "employees.json"), DispatchTimeout: 2 * time.Second, Registry: reg,
	}
	for _, o := range opts {
		o(&cfg)
	}
	app, err := kernel.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := app.Activate("offers", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	id, err := app.StartOffer("dev", kernel.OfferDraft{
		AssociateID: "59729", Name: "Asha Verma", PersonalEmail: "asha.verma@mail.example",
		Title: "Software Engineer", Location: "Gurugram", ManagerID: "EMP-0870",
		JoiningDate: "2027-01-11", MonthlyGross: 125000,
	})
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	return s, app, id
}

// Offer pages are deny by default: HR Ops drafts and edits; HR Ops and HR
// Admin read the document; no other role opens any of them.
func TestOfferPagesRoles(t *testing.T) {
	s, _, id := newOfferServer(t)
	for _, user := range []string{"meera", "arjun", "kavita", "aud", "sunita", "riya"} {
		c := signIn(t, s, user)
		for _, p := range []string{"/offers/new", "/offers/" + id + "/edit"} {
			if rec := get(s, c, p); rec.Code != http.StatusForbidden {
				t.Fatalf("%s GET %s = %d, want 403", user, p, rec.Code)
			}
		}
	}
	for _, user := range []string{"arjun", "kavita", "aud", "sunita", "riya"} {
		if rec := get(s, signIn(t, s, user), "/offers/"+id+"/document"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s read the offer document: %d", user, rec.Code)
		}
	}
	for _, user := range []string{"dev", "meera"} {
		rec := get(s, signIn(t, s, user), "/offers/"+id+"/document")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Asha Verma") {
			t.Fatalf("%s GET document = %d", user, rec.Code)
		}
		if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "sandbox") {
			t.Fatal("the offer document is served without a sandbox")
		}
	}
	if rec := get(s, signIn(t, s, "dev"), "/offers/new"); rec.Code != http.StatusOK {
		t.Fatalf("hrops GET /offers/new = %d", rec.Code)
	}
}

// /hooks/docusign takes no session (DocuSign has none): it is
// authenticated by the Connect HMAC alone, and an unsigned call is 401,
// never a page and never a redirect to the login.
func TestDocuSignHookNeedsHMACNotSession(t *testing.T) {
	s, _, _ := newOfferServer(t)
	for _, c := range []*http.Cookie{nil, signIn(t, s, "dev")} {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/docusign", strings.NewReader(`{"data":{"envelopeId":"x"}}`))
		if c != nil {
			req.AddCookie(c)
		}
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unsigned webhook = %d, want 401", rec.Code)
		}
	}
	if rec := get(s, nil, "/hooks/docusign"); rec.Code == http.StatusOK {
		t.Fatal("GET /hooks/docusign answered")
	}
}

const hookTestKey = "webapp-test-connect-key" // a test value, not a secret

// hookPost posts body to /hooks/docusign; sign=false sends a forged
// signature (made with another key).
func hookPost(s *Server, remote, xff string, body []byte, sign bool) int {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/hooks/docusign", strings.NewReader(string(body)))
	req.RemoteAddr = remote
	if xff != "" {
		req.Header.Set("X-Forwarded-For", xff)
	}
	key := "not-the-key"
	if sign {
		key = hookTestKey
	}
	req.Header.Set("X-DocuSign-Signature-1", mocksrv.ConnectSignature(key, body))
	s.Handler().ServeHTTP(rec, req)
	return rec.Code
}

// countingBody records whether the handler read the request body.
type countingBody struct {
	r    io.Reader
	read int
}

func (b *countingBody) Read(p []byte) (int, error) { n, err := b.r.Read(p); b.read += n; return n, err }

func withHookKey(c *kernel.Config) { c.ConnectHMAC = hookTestKey }

// /hooks/docusign checks the Connect HMAC first; only requests that fail
// it count against their source's limit, so signed webhooks never use up
// a source's budget and forged traffic from one source limits only it.
func TestDocuSignHookLimitsOnlyFailedHMAC(t *testing.T) {
	s, _, _ := newOfferServer(t, withHookKey)
	body := []byte(`{"data":{"envelopeId":"x"}}`)
	for i := 0; i < 2*hookPerMinute; i++ {
		if code := hookPost(s, "203.0.113.7:40000", "", body, true); code != http.StatusOK {
			t.Fatalf("signed webhook %d = %d, want 200 (signed posts are not counted)", i, code)
		}
	}
	limited := 0
	for i := 0; i < hookPerMinute+20; i++ {
		if hookPost(s, "203.0.113.7:40000", "", body, false) == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 20 {
		t.Fatalf("limited %d forged posts, want 20", limited)
	}
	if code := hookPost(s, "203.0.113.7:40000", "", body, true); code != http.StatusOK {
		t.Fatalf("a signed webhook from the limited source = %d, want 200", code)
	}
	if code := hookPost(s, "203.0.113.8:40000", "", body, true); code != http.StatusOK {
		t.Fatalf("a signed webhook from a fresh source = %d, want 200", code)
	}
	if code := hookPost(s, "203.0.113.8:40000", "", body, false); code != http.StatusUnauthorized {
		t.Fatalf("another address = %d, want 401 (not limited)", code)
	}
}

// A post with no signature header is refused before its body is read; a
// signed post is always verified, so a source whose unverified budget
// 1,000 forged posts exhausted still gets a correctly signed webhook
// through; the body read is capped at a realistic Connect payload size.
func TestDocuSignHookVerifiesBeforeLimiting(t *testing.T) {
	s, _, _ := newOfferServer(t, withHookKey)
	post := func(remote string, body []byte, sig string) (int, int) {
		cb := &countingBody{r: strings.NewReader(string(body))}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/hooks/docusign", cb)
		req.RemoteAddr = remote
		if sig != "" {
			req.Header.Set("X-DocuSign-Signature-1", sig)
		}
		s.Handler().ServeHTTP(rec, req)
		return rec.Code, cb.read
	}
	big := []byte(`{"data":{"envelopeId":"x"},"pad":"` + strings.Repeat("a", 64<<10) + `"}`)
	if code, read := post("192.0.2.1:1", big, ""); code != http.StatusUnauthorized || read != 0 {
		t.Fatalf("unsigned post = %d after reading %d bytes, want 401 and nothing read", code, read)
	}
	forged := mocksrv.ConnectSignature("not-the-key", big)
	refused := 0
	for i := 0; i < 1000; i++ {
		if code, _ := post("192.0.2.2:1", big, forged); code == http.StatusTooManyRequests {
			refused++
		}
	}
	if refused != 1000-hookPerMinute {
		t.Fatalf("forged flood: %d refused with 429, want %d", refused, 1000-hookPerMinute)
	}
	small := []byte(`{"data":{"envelopeId":"x"}}`)
	if code, _ := post("192.0.2.2:1", small, mocksrv.ConnectSignature(hookTestKey, small)); code != http.StatusOK {
		t.Fatalf("a signed webhook from the flooded source = %d, want 200", code)
	}
	huge := []byte(`{"pad":"` + strings.Repeat("a", hookMaxBody) + `"}`)
	code, read := post("192.0.2.4:1", huge, mocksrv.ConnectSignature(hookTestKey, huge))
	if code != http.StatusRequestEntityTooLarge || read > hookMaxBody+1 {
		t.Fatalf("oversized post = %d after reading %d bytes, want 413 and at most %d read", code, read, hookMaxBody+1)
	}
}

// IPv6 sources are grouped by /64: one host can hold a whole /64, so
// rotating the low bits buys no fresh budget.
func TestDocuSignHookGroupsIPv6By64(t *testing.T) {
	s, _, _ := newOfferServer(t, withHookKey)
	limited := 0
	for i := 0; i < hookPerMinute+10; i++ {
		if hookPost(s, fmt.Sprintf("[2001:db8:1:2::%x]:443", i+1), "", []byte(`{}`), false) == http.StatusTooManyRequests {
			limited++
		}
	}
	if limited != 10 {
		t.Fatalf("limited %d posts across one /64, want 10", limited)
	}
	if code := hookPost(s, "[2001:db8:1:3::1]:443", "", []byte(`{}`), false); code != http.StatusUnauthorized {
		t.Fatalf("another /64 = %d, want 401", code)
	}
}

// When the limiter is full, a new source is refused rather than evicting
// a source still inside its window (which would reset that source's count).
func TestDocuSignHookFullLimiterRefusesNewSources(t *testing.T) {
	s, _, _ := newOfferServer(t, withHookKey)
	for i := 0; i < hookPerMinute; i++ {
		hookPost(s, "203.0.113.9:1", "", []byte(`{}`), false)
	}
	for i := 0; i < hookMaxSources; i++ {
		hookPost(s, fmt.Sprintf("198.51.%d.%d:1", i/250, i%250), "", []byte(`{}`), false)
	}
	if n := s.hookLimiter.size(); n > hookMaxSources {
		t.Fatalf("limiter holds %d sources, cap %d", n, hookMaxSources)
	}
	if code := hookPost(s, "203.0.113.9:1", "", []byte(`{}`), false); code != http.StatusTooManyRequests {
		t.Fatalf("a source at its limit = %d after the map filled, want 429 (it was evicted)", code)
	}
	if code := hookPost(s, "192.0.2.200:1", "", []byte(`{}`), false); code != http.StatusTooManyRequests {
		t.Fatalf("a new source with the limiter full = %d, want 429", code)
	}
	if code := hookPost(s, "192.0.2.200:1", "", []byte(`{"data":{"envelopeId":"x"}}`), true); code != http.StatusOK {
		t.Fatalf("a signed webhook with the limiter full = %d, want 200", code)
	}
}

// X-Forwarded-For names the client only behind a trusted proxy
// (CFOIL_TRUSTED_PROXY, set on Render); otherwise the socket address does,
// and a forged header buys no fresh budget.
func TestDocuSignHookClientAddress(t *testing.T) {
	t.Setenv("CFOIL_TRUSTED_PROXY", "")
	s, _, _ := newOfferServer(t, withHookKey)
	for i := 0; i < hookPerMinute; i++ {
		hookPost(s, "10.0.0.1:1", fmt.Sprintf("198.51.100.%d", i%250), []byte(`{}`), false)
	}
	if code := hookPost(s, "10.0.0.1:1", "198.51.100.251", []byte(`{}`), false); code != http.StatusTooManyRequests {
		t.Fatalf("without a trusted proxy X-Forwarded-For was honoured: %d", code)
	}
	t.Setenv("CFOIL_TRUSTED_PROXY", "1")
	s2, _, _ := newOfferServer(t, withHookKey)
	for i := 0; i < hookPerMinute; i++ {
		hookPost(s2, "10.0.0.1:1", "203.0.113.50", []byte(`{}`), false)
	}
	if code := hookPost(s2, "10.0.0.1:1", "203.0.113.50", []byte(`{}`), false); code != http.StatusTooManyRequests {
		t.Fatalf("the forwarded client was not limited: %d", code)
	}
	if code := hookPost(s2, "10.0.0.1:1", "203.0.113.51", []byte(`{}`), false); code != http.StatusUnauthorized {
		t.Fatalf("another forwarded client behind the same proxy = %d, want 401", code)
	}
	if code := hookPost(s2, "10.0.0.1:1", "6.6.6.6, 203.0.113.50", []byte(`{}`), false); code != http.StatusTooManyRequests {
		t.Fatalf("a client-supplied leftmost entry was trusted over the proxy's: %d", code)
	}
}

// The withdraw and correct routes are HR Ops only (deny by default):
// every other role is refused and nothing changes.
func TestOfferChangeRoutesRoles(t *testing.T) {
	s, app, id := newOfferServer(t)
	for _, path := range []string{"/offers/" + id + "/withdraw", "/offers/" + id + "/correct"} {
		for _, user := range []string{"meera", "arjun", "kavita", "aud", "sunita", "riya"} {
			rec := httptest.NewRecorder()
			req := httptest.NewRequest("POST", path, strings.NewReader("reason=x&email=new%40mail.example"))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.AddCookie(signIn(t, s, user))
			s.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden {
				t.Fatalf("%s POST %s = %d, want 403", user, path, rec.Code)
			}
		}
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", path, strings.NewReader("reason=x"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		s.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/login" {
			t.Fatalf("anonymous POST %s = %d, want a redirect to the login", path, rec.Code)
		}
	}
	if c, _ := app.Case(id); c.Status != "open" || c.Facts["withdraw_reason"] != nil {
		t.Fatal("a refused request changed the offer")
	}
}
