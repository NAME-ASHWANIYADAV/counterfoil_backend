package webapp

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func postForm(s *Server, c *http.Cookie, path string, v url.Values) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("POST", path, strings.NewReader(v.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if c != nil {
		req.AddCookie(c)
	}
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// 6.7: HR edits a rule set in the editor: HR Ops proposes and sees the
// dry-run diff, the maker cannot confirm, HR Admin confirms the hash with
// their PIN, and either rolls it back the same way. Other roles are
// refused.
func TestRuleEditorFlow(t *testing.T) {
	s, app := newTestServer(t)
	dev, meera := signIn(t, s, "dev"), signIn(t, s, "meera")
	if rec := get(s, dev, "/rules"); rec.Code != 200 || !strings.Contains(rec.Body.String(), "escalation") {
		t.Fatalf("hrops /rules = %d", rec.Code)
	}
	for _, u := range []string{"arjun", "riya", "kavita", "imran", "sunita"} {
		if rec := get(s, signIn(t, s, u), "/rules"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s /rules = %d", u, rec.Code)
		}
		if rec := postForm(s, signIn(t, s, u), "/rules/propose", url.Values{"kind": {"rules"}, "target": {"escalation"}, "doc": {"{}"}}); rec.Code != http.StatusForbidden {
			t.Fatalf("%s propose = %d", u, rec.Code)
		}
	}
	if rec := get(s, signIn(t, s, "aud"), "/rules"); rec.Code != 200 {
		t.Fatalf("auditor /rules = %d", rec.Code)
	}
	doc := strings.Replace(app.RuleDoc("escalation"), `"reminder_after": 1`, `"reminder_after": 2`, 1)
	doc = strings.Replace(doc, `"head_after": 2`, `"head_after": 3`, 1)
	doc = strings.Replace(doc, `"board_after": 3`, `"board_after": 4`, 1)
	postForm(s, dev, "/rules/propose", url.Values{"kind": {"rules"}, "target": {"escalation"}, "doc": {doc}})
	chs := app.Changes()
	if len(chs) != 1 {
		t.Fatalf("changes = %d", len(chs))
	}
	ch := chs[0]
	body := get(s, dev, "/rules").Body.String()
	for _, want := range []string{ch.ID, "reminder_after: 1 → 2", "reminded on", "waiting for a second person"} {
		if !strings.Contains(body, want) {
			t.Fatalf("editor lacks %q", want)
		}
	}
	postForm(s, dev, "/rules/confirm", url.Values{"id": {ch.ID}, "hash": {ch.Hash}, "pin": {"4418"}})
	if app.ActiveRuleVersion("escalation") != 1 {
		t.Fatal("the maker's confirmation took effect")
	}
	postForm(s, meera, "/rules/confirm", url.Values{"id": {ch.ID}, "hash": {ch.Hash}, "pin": {"5529"}})
	if app.ActiveRuleVersion("escalation") != 2 {
		t.Fatal("HR Admin's confirmation did not take effect")
	}
	postForm(s, dev, "/rules/rollback", url.Values{"kind": {"rules"}, "target": {"escalation"}})
	rb := app.Changes()[0]
	if rb.RollbackTo != 1 {
		t.Fatalf("rollback = %+v", rb)
	}
	postForm(s, meera, "/rules/confirm", url.Values{"id": {rb.ID}, "hash": {rb.Hash}, "pin": {"5529"}})
	if app.ActiveRuleVersion("escalation") != 3 || app.Escalation().ReminderAfter != 1 {
		t.Fatal("rollback did not take effect")
	}
}

// The editor gives the existing greeting versions and opt-outs a form.
func TestRuleEditorTemplatesAndOptOut(t *testing.T) {
	s, app := newTestServer(t)
	dev := signIn(t, s, "dev")
	tm := app.MilestoneTemplates()
	if len(tm) == 0 {
		t.Fatal("no greetings")
	}
	postForm(s, dev, "/rules/template", url.Values{"key": {tm[0].Key}, "subject": {"Happy day, {first_name}"}, "line": {"Warm wishes from all of us, {first_name}."}})
	// A greeting edit is a proposal: not in force until HR Admin confirms.
	if got := app.MilestoneTemplates()[0]; got.Version != tm[0].Version {
		t.Fatal("a greeting edit went live with one person")
	}
	ch := app.Changes()[0]
	if ch.Kind != "greeting" || ch.Target != tm[0].Key {
		t.Fatalf("change = %+v", ch)
	}
	postForm(s, signIn(t, s, "meera"), "/rules/confirm", url.Values{"id": {ch.ID}, "hash": {ch.Hash}, "pin": {"5529"}})
	if got := app.MilestoneTemplates()[0]; got.Version != tm[0].Version+1 {
		t.Fatalf("greeting version = %d after confirmation", got.Version)
	}
	if rec := postForm(s, dev, "/rules/optout", url.Values{"associate_id": {"90001"}, "event_type": {"birthday"}, "opt_out": {"1"}}); rec.Code != http.StatusSeeOther {
		t.Fatalf("opt-out = %d", rec.Code)
	}
	if receiptsNamed(app, "milestone.optout.set") != 1 {
		t.Fatal("no opt-out receipt")
	}
}

// 6.8: the probation reminder goes in through the editor's new-package
// form, as data, and is activated by a second person.
func TestRuleEditorNewPackage(t *testing.T) {
	s, app := newTestServer(t)
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "rehearsal", "probation-reminder.package.json"))
	if err != nil {
		t.Fatal(err)
	}
	dev, meera := signIn(t, s, "dev"), signIn(t, s, "meera")
	postForm(s, dev, "/rules/propose", url.Values{"kind": {"package"}, "doc": {string(doc)}})
	chs := app.Changes()
	if len(chs) != 1 || chs[0].Target != "probation" {
		t.Fatalf("changes = %+v", chs)
	}
	postForm(s, meera, "/rules/confirm", url.Values{"id": {chs[0].ID}, "hash": {chs[0].Hash}, "pin": {"5529"}})
	if p, ok := app.PackageByName("probation"); !ok || !p.Active {
		t.Fatal("the probation package is not active")
	}
	if body := get(s, dev, "/rules").Body.String(); !strings.Contains(body, "package: probation") {
		t.Fatal("the editor does not list the new package")
	}
}
