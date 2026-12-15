package kernel

import (
	"testing"

	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// Drills for spec §8 rows A4 and F1–F11 not proved elsewhere. Every system
// here is the stand-in (mock server) or the fault injector: the real Admin
// workbook, Zoho Desk and Entra need TBO's tenants, so these prove the
// kernel's handling, not the vendors' behaviour.

func itemFor(a *App, caseID, stepID string) *core.InDoubtItem {
	for _, it := range a.InDoubt(true) {
		if it.CaseID == caseID && it.StepID == stepID {
			return it
		}
	}
	return nil
}

// A4: IT's system says done (201) but holds no ticket. In doubt, never
// retried, never counted as done.
func TestA4ITSaysDoneNoRecordInDoubt(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "79101", "B3", "Employee", "2026-12-24")
	if code := mockPost(t, srv, "/admin/itsm/lie?on=1", nil); code >= 400 {
		t.Fatalf("lie mode: %d", code)
	}
	confirmKit(t, a, id)
	if st := stepStatus(a, id, "it_ticket"); st != core.StepInDoubt {
		t.Fatalf("it_ticket = %s", st)
	}
	if it := itemFor(a, id, "it_ticket"); it == nil {
		t.Fatal("no in-doubt item")
	}
	if n := countAction(a, "effect.retried"); n != 0 {
		t.Fatalf("a false OK was retried %d times", n)
	}
}

// F1: a person deletes our row. Read-back finds none: in doubt for the
// Admin owner; Counterfoil never adds it again.
func TestF1RowDeletedNeverReAdded(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "79201")
	row := sheetRowFor(t, srv, "79201")
	if code := mockPost(t, srv, "/sheet/delete", map[string]any{"id": row["id"]}); code != 200 {
		t.Fatalf("delete: %d", code)
	}
	a.Tick()
	a.Tick()
	if it := itemFor(a, id, "seat_card_check"); it == nil || it.OwnerRole != "admin" {
		t.Fatalf("item = %+v", it)
	}
	if n := len(sheetRows(t, srv)); n != 0 {
		t.Fatalf("rows = %d: a row was re-added", n)
	}
}

// F2: Admin sorts, filters and adds rows of their own. No effect: our row
// is matched by Ref, never by position.
func TestF2AdminOwnRowsNoEffect(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "79202")
	for _, n := range []string{"Visitor pass", "Spare desk"} {
		if code := mockPost(t, srv, "/sheet/rows", map[string]any{"name": n, "status": "Done", "seat_no": "X", "card_no": "Y"}); code != 201 {
			t.Fatalf("add row: %d", code)
		}
	}
	a.Tick()
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepRunning {
		t.Fatalf("Admin's own Done rows completed our step: %s", st)
	}
	adminEdits(t, srv, sheetRowFor(t, srv, "79202")["id"].(string), map[string]any{"status": "Done", "seat_no": "G-9", "card_no": "C-79202"})
	a.Tick()
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepDone {
		t.Fatalf("seat_card_check = %s", st)
	}
	if n := len(sheetRows(t, srv)); n != 3 {
		t.Fatalf("rows = %d", n)
	}
}

// F3: someone edits our Ref cell. Same as F1 for our row; the row with a
// Ref we never issued is listed on the board and otherwise ignored.
func TestF3RefEditedInDoubtAndListed(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "79203")
	adminEdits(t, srv, sheetRowFor(t, srv, "79203")["id"].(string), map[string]any{"ref": "typo-ref"})
	a.Tick()
	if it := itemFor(a, id, "seat_card_check"); it == nil || it.OwnerRole != "admin" {
		t.Fatalf("item = %+v", it)
	}
	if b := a.Readiness(); len(b.Unknown) != 1 || b.Unknown[0].Ref != "typo-ref" {
		t.Fatalf("unknown = %+v", b.Unknown)
	}
	if n := len(sheetRows(t, srv)); n != 1 {
		t.Fatalf("rows = %d", n)
	}
}

// F4: the workbook cannot be reached (file moved, table renamed). The
// request waits PENDING, the board shows a banner, nothing is lost; once
// the sheet is back, reconciliation adds exactly one row. On the stand-in
// the mock's "unreachable" switch plays the moved file.
func TestF4SheetUnreachableWaitsPending(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "79204", "B3", "Employee", "2026-12-24")
	mockPost(t, srv, "/admin/sheet/down?on=1", nil)
	confirmKit(t, a, id)
	var in core.Intent
	for _, x := range a.ledger.All() {
		if x.Action == "cards.issue" {
			in = x
		}
	}
	if in.State != core.IntentPending {
		t.Fatalf("cards.issue = %s, want PENDING", in.State)
	}
	if st := stepStatus(a, id, "seat_card"); st != core.StepRunning {
		t.Fatalf("seat_card = %s", st)
	}
	if b := a.Readiness(); b.SheetErr == "" {
		t.Fatal("no banner while the sheet is unreachable")
	}
	mockPost(t, srv, "/admin/sheet/down?on=0", nil)
	a.ReconcilePending()
	if n := len(sheetRows(t, srv)); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	if st := stepStatus(a, id, "seat_card"); st != core.StepDone {
		t.Fatalf("seat_card = %s", st)
	}
}

// F5: a write fails while the file is busy. One careful retry; a lost
// reply finds the row already there (no second row); a write that keeps
// failing goes in doubt. Faults come from the fault injector.
func TestF5BusyWriteRetriedThenInDoubt(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	inj, ok := a.Fault("standin")
	if !ok {
		t.Fatal("no fault injector")
	}
	// Third Party: no ticket, no account, so the row is the first write.
	run := func(empID string, fl fault.Fault) string {
		id := joinerFromHRIS(t, a, f, empID, "B3", "Third Party", "2026-12-24")
		if err := inj.Set(fl); err != nil {
			t.Fatal(err)
		}
		confirmKit(t, a, id)
		inj.Clear()
		return id
	}
	id := run("79205", fault.Fault{Mode: fault.TimeoutBeforeSend, Remaining: 1})
	if st := stepStatus(a, id, "seat_card"); st != core.StepDone || sheetRowFor(t, srv, "79205") == nil {
		t.Fatalf("after one busy write: seat_card = %s", st)
	}
	id = run("79206", fault.Fault{Mode: fault.DropReplyAfterSend, Remaining: 1})
	if st := stepStatus(a, id, "seat_card"); st != core.StepDone {
		t.Fatalf("after a lost reply: seat_card = %s", st)
	}
	sheetRowFor(t, srv, "79206") // fails on a second row
	id = run("79207", fault.Fault{Mode: fault.TimeoutBeforeSend})
	if st := stepStatus(a, id, "seat_card"); st != core.StepInDoubt {
		t.Fatalf("after a write that keeps failing: seat_card = %s", st)
	}
	if sheetRowFor(t, srv, "79207") != nil {
		t.Fatal("a row appeared for a write that never reached the sheet")
	}
}

// F6: two rows carry our Ref (copy-paste). In doubt; never picks one.
func TestF6DuplicateRefInDoubt(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "79208")
	row := sheetRowFor(t, srv, "79208")
	copyRow := map[string]any{}
	for k, v := range row {
		if k != "id" {
			copyRow[k] = v
		}
	}
	copyRow["status"], copyRow["seat_no"], copyRow["card_no"] = "Done", "G-1", "C-1"
	mockPost(t, srv, "/sheet/rows", copyRow)
	a.Tick()
	if it := itemFor(a, id, "seat_card_check"); it == nil || it.OwnerRole != "admin" {
		t.Fatalf("item = %+v", it)
	}
	if c := mustCase(t, a, id); factStr(c, "card_no") != "" {
		t.Fatal("a card number was taken from one of the copies")
	}
}

// F10: Admin overwrites one of Counterfoil's columns. Reported and the row
// flagged; never silently rewritten.
func TestF10CounterfoilColumnOverwrittenFlagged(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "79209")
	rowID := sheetRowFor(t, srv, "79209")["id"].(string)
	adminEdits(t, srv, rowID, map[string]any{"date": "2026-12-31"})
	a.Tick()
	a.Tick()
	it := itemFor(a, id, "seat_card_check")
	if it == nil || it.OwnerRole != "hrops" {
		t.Fatalf("item = %+v", it)
	}
	if r := sheetRowFor(t, srv, "79209"); r["date"] != "2026-12-31" {
		t.Fatalf("row rewritten: %+v", r)
	}
}

// F11: the delegated login (shared with Teams) expires after the row was
// added. The check waits, nothing is lost or put in doubt; when the login
// is renewed the row is read again. Real token expiry needs Microsoft
// Graph: on the stand-in the mock's "unreachable" switch plays it.
func TestF11LoginExpiredWaitsNothingLost(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "79210")
	rowID := sheetRowFor(t, srv, "79210")["id"].(string)
	mockPost(t, srv, "/admin/sheet/down?on=1", nil)
	a.Tick()
	a.Tick()
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepRunning {
		t.Fatalf("seat_card_check = %s, want still running", st)
	}
	if c := mustCase(t, a, id); c.Facts["sheet_unreachable"] != true {
		t.Fatalf("facts = %+v", c.Facts)
	}
	if b := a.Readiness(); b.SheetErr == "" {
		t.Fatal("no banner")
	}
	mockPost(t, srv, "/admin/sheet/down?on=0", nil)
	adminEdits(t, srv, rowID, map[string]any{"status": "Done", "seat_no": "G-3", "card_no": "C-79210"})
	a.Tick()
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepDone {
		t.Fatalf("seat_card_check = %s", st)
	}
}

// I10: the joiner's ticket fails (the ITSM stand-in says created and
// stores nothing) and the account is then created. They are independent
// intents: the account stands, nothing is rolled back, and the failed
// ticket is the case's one open in-doubt item.
func TestI10AccountCreatedTicketFailedNoRollback(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "79110", "B3", "Employee", "2026-12-24")
	if code := mockPost(t, srv, "/admin/itsm/lie?on=1", nil); code >= 400 {
		t.Fatalf("lie mode: %d", code)
	}
	confirmKit(t, a, id)
	if st := stepStatus(a, id, "it_ticket"); st != core.StepInDoubt {
		t.Fatalf("it_ticket = %s, want in doubt", st)
	}
	setToday(t, a, "2026-12-21") // T-3: the account is created
	if st := stepStatus(a, id, "account"); st != core.StepDone {
		t.Fatalf("account = %s, want done: a failed ticket must not hold the account", st)
	}
	acct := recordFor(t, srv, "directory/users", "79110")
	if acct == nil || acct["status"] == "deleted" {
		t.Fatalf("account = %+v, want it to stand", acct)
	}
	var ticket, account core.Intent
	for _, x := range a.ledger.All() {
		if x.CaseID != id {
			continue
		}
		switch x.Action {
		case "itsm.ticket.create":
			ticket = x
		case "directory.account.create":
			account = x
		case "directory.account.delete", "directory.account.disable", "itsm.ticket.cancel":
			t.Fatalf("%s was sent: a success was rolled back", x.Action)
		}
	}
	if ticket.Key == "" || account.Key == "" || ticket.Key == account.Key {
		t.Fatalf("intents ticket=%q account=%q, want two independent intents", ticket.Key, account.Key)
	}
	if ticket.State != core.IntentInDoubt || account.State != core.IntentCommitted {
		t.Fatalf("ticket = %s, account = %s", ticket.State, account.State)
	}
	var open []string
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && it.Open {
			open = append(open, it.StepID)
		}
	}
	if len(open) != 1 || open[0] != "it_ticket" {
		t.Fatalf("open in-doubt items on %v, want only it_ticket", open)
	}
}
