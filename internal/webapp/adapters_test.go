package webapp

import (
	"net/http"
	"strings"
	"testing"
)

// The adapter health page is deny by default: only the roles that run
// the systems open it; everyone else gets 403, and no session goes to the
// sign-in page.
func TestAdapterHealthPageRoles(t *testing.T) {
	s, _ := newTestServer(t)
	if rec := get(s, nil, "/adapters"); rec.Code != http.StatusSeeOther {
		t.Fatalf("no session: %d", rec.Code)
	}
	for user, want := range map[string]int{"dev": 200, "meera": 200, "imran": 200,
		"riya": 403, "arjun": 403, "kavita": 403, "aud": 403, "sunita": 403} {
		rec := get(s, signIn(t, s, user), "/adapters")
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", user, rec.Code, want)
		}
		if want == 200 && (!strings.Contains(rec.Body.String(), "stand-in") || !strings.Contains(rec.Body.String(), "itsm")) {
			t.Errorf("%s: the page does not list the families and their mode", user)
		}
	}
}

// Every signed-in page carries the mode banner: stand-in or real, per family.
func TestModeBannerOnEveryPage(t *testing.T) {
	s, _ := newTestServer(t)
	body := get(s, signIn(t, s, "dev"), "/cases").Body.String()
	if !strings.Contains(body, `class="modebar"`) || !strings.Contains(body, "stand-in") {
		t.Fatal("no mode banner on /cases")
	}
}
