package kernel

import (
	"net/http/httptest"
	"strings"
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// enabledJoiner runs a joiner to its joining day: the account is enabled.
func enabledJoiner(t *testing.T, id string) (*App, string, func(string) map[string]any) {
	a, _, caseID, acct := enabledJoinerSrv(t, id)
	return a, caseID, acct
}

func enabledJoinerSrv(t *testing.T, id string) (*App, *httptest.Server, string, func(string) map[string]any) {
	t.Helper()
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	caseID := joinerFromHRIS(t, a, f, id, "B3", "Employee", "2026-12-24")
	confirmKit(t, a, caseID)
	setToday(t, a, "2026-12-21")
	setToday(t, a, "2026-12-23")
	setToday(t, a, "2026-12-24")
	if st := stepStatus(a, caseID, "enable"); st != core.StepDone {
		t.Fatalf("enable = %s on the joining day", st)
	}
	acct := func(empID string) map[string]any { return recordFor(t, srv, "directory/users", empID) }
	if r := acct(id); r == nil || r["status"] != "enabled" {
		t.Fatalf("account = %+v, want enabled", r)
	}
	return a, srv, caseID, acct
}

// A1 after the account is enabled: the DOJ moves later. The account is
// disabled again through the dispatch path (an intent, a read-back), and
// the DOJ-gated enable runs again on the new date.
func TestA1LaterDOJAfterEnableDisablesAndReenables(t *testing.T) {
	a, id, acct := enabledJoiner(t, "73101")
	if err := a.IngestEvent(dojChanged("73101", "2026-12-24", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	if r := acct("73101"); r["status"] != "disabled" || r["enabled"] != false {
		t.Fatalf("account = %+v, want disabled before the new DOJ", r)
	}
	var disables []core.Intent
	for _, in := range a.ledger.All() {
		if in.Action == "directory.account.disable" {
			disables = append(disables, in)
		}
	}
	if len(disables) != 1 || disables[0].State != core.IntentCommitted || disables[0].Args["employee_id"] != "73101" {
		t.Fatalf("disable intents = %+v", disables)
	}
	if st := stepStatus(a, id, "enable"); st != core.StepPending {
		t.Fatalf("enable = %s, want pending until the new DOJ", st)
	}
	if tm, _ := a.TimerByID(stepTimerID(id, "enable")); tm.Due != "2027-01-20" {
		t.Fatalf("enable re-planned to %s, want 2027-01-20", tm.Due)
	}
	setToday(t, a, "2027-01-19")
	if r := acct("73101"); r["status"] != "disabled" {
		t.Fatalf("account = %+v before the new DOJ", r)
	}
	setToday(t, a, "2027-01-20")
	if st := stepStatus(a, id, "enable"); st != core.StepDone {
		t.Fatalf("enable = %s on the new DOJ", st)
	}
	if r := acct("73101"); r["status"] != "enabled" {
		t.Fatalf("account = %+v, want enabled on the new DOJ", r)
	}
}

// A1 after the account is enabled, and the disable cannot be confirmed:
// HR Ops gets an in-doubt item saying the account may be enabled early.
func TestA1LaterDOJAfterEnableUnconfirmedDisableGoesToHROps(t *testing.T) {
	a, id, _ := enabledJoiner(t, "73102")
	setLie(t, a.cfg.MocksURL, "directory")
	if err := a.IngestEvent(dojChanged("73102", "2026-12-24", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	found := false
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && it.Open && strings.Contains(it.Reason, "enabled") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no open in-doubt item about the enabled account: %+v", a.InDoubt(true))
	}
	if st := stepStatus(a, id, "enable"); st != core.StepDone {
		t.Fatalf("enable = %s; it must not be re-armed while the account may still be enabled", st)
	}
}

// A1 after the case closed with the account enabled: nothing reopens the
// case on a guess; HR Ops gets an item saying the account is enabled early.
func TestA1LaterDOJAfterCaseClosedGoesToHROps(t *testing.T) {
	a, srv, id, acct := enabledJoinerSrv(t, "73103")
	row := sheetRowFor(t, srv, "73103")
	adminEdits(t, srv, row["id"].(string), map[string]any{"status": "Done", "seat_no": "G-114", "card_no": "C-55012",
		"done_by": "Admin desk", "done_on": "2026-12-16"})
	a.Tick()
	if c, _ := a.Case(id); c.Status == core.CaseOpen {
		t.Fatalf("case still open: %+v", c.Steps)
	}
	if err := a.IngestEvent(dojChanged("73103", "2026-12-24", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	found := false
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && strings.Contains(it.Reason, "enabled") {
			found = true
		}
	}
	if !found {
		t.Fatal("no HR Ops item for an account enabled before the new date of joining")
	}
	if r := acct("73103"); r["status"] != "enabled" {
		t.Fatalf("account = %+v; a closed case sends nothing", r)
	}
}
