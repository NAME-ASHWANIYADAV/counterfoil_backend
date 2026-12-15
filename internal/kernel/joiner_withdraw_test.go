package kernel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/intake"
)

func withdrawn(id, doj string) intake.Event {
	return intake.Event{Key: intake.EventKey(intake.JoinerWithdrawn, id, doj), Type: intake.JoinerWithdrawn,
		AssociateID: id, Data: map[string]any{"doj": doj}}
}

// mockPost posts JSON to the mock server and returns the status code.
func mockPost(t *testing.T, srv *httptest.Server, path string, body map[string]any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	resp, err := http.Post(srv.URL+path, "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

func recordFor(t *testing.T, srv *httptest.Server, collection, empID string) map[string]any {
	t.Helper()
	for _, r := range mockRecords(t, srv, collection, "") {
		if r["employee_id"] == empID {
			return r
		}
	}
	return nil
}

// A2: the candidate withdraws after the ticket and the account exist. The
// ticket is closed with a note, the account deleted; each compensation has
// its own intent and read-back receipt; the case closes; a restart sends
// nothing again.
func TestA2WithdrawalCompensatesEachWithReceipt(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "75001", "B3", "Employee", "2026-12-24")
	confirmKit(t, a, id)
	setToday(t, a, "2026-12-21") // T-3: the account is created
	if st := stepStatus(a, id, "account"); st != core.StepDone {
		t.Fatalf("account = %s", st)
	}
	if err := a.IngestEvent(withdrawn("75001", "2026-12-24")); err != nil {
		t.Fatal(err)
	}
	a.Tick()

	tk := recordFor(t, srv, "itsm/tickets", "75001")
	if tk == nil || tk["status"] != "closed" || tk["note"] == nil {
		t.Fatalf("ticket = %+v, want closed with a note", tk)
	}
	acct := recordFor(t, srv, "directory/users", "75001")
	if acct == nil || acct["status"] != "deleted" {
		t.Fatalf("account = %+v, want deleted", acct)
	}
	for _, act := range []string{"itsm.ticket.cancel", "directory.account.delete"} {
		var got []core.Intent
		for _, in := range a.ledger.All() {
			if in.Action == act {
				got = append(got, in)
			}
		}
		if len(got) != 1 || got[0].State != core.IntentCommitted {
			t.Fatalf("%s intents = %+v", act, got)
		}
		n := 0
		for _, r := range a.Receipts(0, id) {
			if r.Action == "effect.readback" && r.StepID == got[0].StepID {
				n++
			}
		}
		if n != 1 {
			t.Fatalf("%s: %d read-back receipts, want 1", act, n)
		}
	}
	c, _ := a.Case(id)
	if c.Status != core.CaseClosed || c.Facts["withdrawn"] != true {
		t.Fatalf("case = %s facts %+v", c.Status, c.Facts)
	}
	if st := stepStatus(a, id, "enable"); st != core.StepSkipped {
		t.Fatalf("enable = %s, want skipped", st)
	}
	if tm, _ := a.TimerByID(stepTimerID(id, "enable")); tm.Status != TimerCancelled {
		t.Fatalf("enable timer = %s", tm.Status)
	}
	// Nothing more runs on the joining day.
	setToday(t, a, "2026-12-24")
	if acct := recordFor(t, srv, "directory/users", "75001"); acct["status"] != "deleted" {
		t.Fatalf("account after DOJ = %+v", acct)
	}

	cfg := a.cfg
	_ = a.Close()
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	drillEvidence(t, b)
	b.ReconcilePending()
	b.Tick()
	if n := len(b.ledger.All()); n != len(a.ledger.All()) {
		t.Fatalf("restart added intents: %d -> %d", len(a.ledger.All()), n)
	}
}

// A2 before anything was sent: nothing to compensate, nothing is sent, the
// case closes as withdrawn.
func TestA2WithdrawalBeforeAnySendSendsNothing(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, _ := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "75002", "B3", "Employee", "2027-01-20")
	if err := a.IngestEvent(withdrawn("75002", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	if n := len(a.ledger.All()); n != 0 {
		t.Fatalf("intents = %d, want 0", n)
	}
	if c, _ := a.Case(id); c.Status != core.CaseClosed {
		t.Fatalf("case = %s", c.Status)
	}
	setToday(t, a, "2027-01-06")
	if openTaskFor(t, a, id, "kit_confirm") != nil {
		t.Fatal("a task was created for a withdrawn joiner")
	}
}

// A11: a rehire whose old account is still in the directory (disabled).
// Counterfoil neither re-enables it nor creates a second one: HR Ops decides.
func TestA11RehireWithOldAccountInDoubt(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	if code := mockPost(t, srv, "/directory/users", map[string]any{
		"email": "neha.joshi@corp.example", "employee_id": "76001", "name": "Neha Joshi"}); code != 201 {
		t.Fatalf("seed old account: %d", code)
	}
	id := joinerFromHRIS(t, a, f, "76001", "B3", "Employee", "2026-12-24")
	var item *core.InDoubtItem
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && strings.Contains(it.Reason, "rehire") {
			item = it
		}
	}
	if item == nil || item.OwnerRole != "hrops" || item.StepID != "account" {
		t.Fatalf("no rehire item for HR Ops: %+v", a.InDoubt(true))
	}
	confirmKit(t, a, id)
	setToday(t, a, "2026-12-24")
	for _, in := range a.ledger.All() {
		if strings.HasPrefix(in.Action, "directory.") {
			t.Fatalf("directory intent %s sent before HR decided", in.Action)
		}
	}
	if acct := recordFor(t, srv, "directory/users", "76001"); acct["status"] != "disabled" {
		t.Fatalf("old account = %+v", acct)
	}
}
