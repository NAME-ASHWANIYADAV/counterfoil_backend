package webapp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/intake"
	"counterfoil/internal/kernel"
)

func newTestServer(t *testing.T) (*Server, *kernel.App) {
	t.Helper()
	f := adaptertest.New("fake", "itsm.ticket.create")
	b := adapters.Bindings{Format: adapters.BindingsFormat, Families: map[string]string{"itsm": f.Name()}}
	reg := adapters.NewRegistry(b)
	if err := reg.Register(f); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join("..", "..")
	app, err := kernel.New(kernel.Config{
		DataDir:         t.TempDir(),
		SignerURL:       "http://127.0.0.1:1",
		ExtDir:          filepath.Join(root, "extensions"),
		PolicyPath:      filepath.Join(root, "policy", "reserved.json"),
		RulesPath:       filepath.Join(root, "rules", "rulepack.json"),
		UsersPath:       filepath.Join(root, "rules", "users.json"),
		EmployeesPath:   filepath.Join(root, "rules", "employees.json"),
		DispatchTimeout: 2 * time.Second,
		Registry:        reg,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	s, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	return s, app
}

func signIn(t *testing.T, s *Server, user string) *http.Cookie {
	t.Helper()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/login", strings.NewReader(url.Values{"user": {user}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	s.Handler().ServeHTTP(rec, req)
	for _, c := range rec.Result().Cookies() {
		if c.Name == "cfoil_sid" {
			return c
		}
	}
	t.Fatalf("no session for %s", user)
	return nil
}

func postRelease(s *Server, c *http.Cookie) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/indoubt/release-held", nil)
	req.AddCookie(c)
	s.Handler().ServeHTTP(rec, req)
	return rec
}

func heldEvent() intake.Event {
	return intake.Event{
		Key: intake.EventKey(intake.JoinerPending, "59729", "2026-12-21"), Type: intake.JoinerPending,
		AssociateID: "59729", Data: map[string]any{"doj": "2026-12-21"},
	}
}

func receiptsNamed(app *kernel.App, action string) int {
	n := 0
	for _, r := range app.Receipts(0, "") {
		if r.Action == action {
			n++
		}
	}
	return n
}

func TestReleaseHeldRoleCheck(t *testing.T) {
	s, app := newTestServer(t)
	if err := app.HoldEvents([]intake.Event{heldEvent()}); err != nil {
		t.Fatal(err)
	}
	// Roles other than HR Ops / HR admin are refused and nothing moves.
	for _, role := range []string{"leaver", "manager", "payroll", "auditor"} {
		for _, u := range app.Users() {
			if u.Role != role {
				continue
			}
			if rec := postRelease(s, signIn(t, s, u.ID)); rec.Code != http.StatusForbidden {
				t.Fatalf("%s: status %d, want 403", role, rec.Code)
			}
			break
		}
	}
	if len(app.HeldEvents()) != 1 || receiptsNamed(app, "hris.events.released") != 0 {
		t.Fatal("a refused request released events")
	}
}

func TestReleaseHeldByHROps(t *testing.T) {
	s, app := newTestServer(t)
	if err := app.HoldEvents([]intake.Event{heldEvent()}); err != nil {
		t.Fatal(err)
	}
	c := signIn(t, s, "dev")
	// The held count and a release button show on the in-doubt page.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/indoubt", nil)
	req.AddCookie(c)
	s.Handler().ServeHTTP(rec, req)
	if body := rec.Body.String(); !strings.Contains(body, "/indoubt/release-held") {
		t.Fatal("in-doubt page has no release button for held events")
	}
	if rec := postRelease(s, c); rec.Code != http.StatusSeeOther {
		t.Fatalf("status %d, want 303", rec.Code)
	}
	if len(app.HeldEvents()) != 0 {
		t.Fatal("events still held")
	}
	var by string
	for _, r := range app.Receipts(0, "") {
		if r.Action == "hris.events.released" {
			by = r.ActorID
		}
	}
	if by != "dev" {
		t.Fatalf("release receipt actor = %q, want dev", by)
	}
	if receiptsNamed(app, "hris.event") != 1 {
		t.Fatal("released event was not ingested")
	}
}
