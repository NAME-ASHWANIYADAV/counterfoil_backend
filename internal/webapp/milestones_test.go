package webapp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// Journey C pages are deny by default: the report opens for HR Ops, HR
// Admin and the Auditor only, and only HR Ops and HR Admin can run the scan.
func TestMilestonePagesRoleScoped(t *testing.T) {
	s, _ := newTestServer(t)
	for _, user := range []string{"sunita", "arjun", "riya", "kavita"} {
		c := signIn(t, s, user)
		if rec := get(s, c, "/milestones"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s GET /milestones = %d, want 403", user, rec.Code)
		}
	}
	for _, user := range []string{"dev", "meera", "aud"} {
		c := signIn(t, s, user)
		if rec := get(s, c, "/milestones?format=json"); rec.Code != http.StatusOK {
			t.Fatalf("%s GET /milestones = %d", user, rec.Code)
		}
		if rec := get(s, c, "/milestones"); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "Reported") {
			t.Fatalf("%s GET /milestones page = %d", user, rec.Code)
		}
	}
	run := func(user string) int {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest("POST", "/milestones/run?format=json", nil)
		req.AddCookie(signIn(t, s, user))
		s.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	if code := run("aud"); code != http.StatusForbidden {
		t.Fatalf("auditor run = %d, want 403", code)
	}
	// No roster and the package inactive here: refused, said plainly.
	if code := run("dev"); code != http.StatusConflict {
		t.Fatalf("HR Ops run = %d, want 409", code)
	}
}
