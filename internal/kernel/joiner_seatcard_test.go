package kernel

import (
	"net/http/httptest"
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// sheetRows reads every row of the stand-in Admin sheet.
func sheetRows(t *testing.T, srv *httptest.Server) []map[string]any {
	t.Helper()
	return mockRecords(t, srv, "cards/requests", "")
}

func sheetRowFor(t *testing.T, srv *httptest.Server, empID string) map[string]any {
	t.Helper()
	var out map[string]any
	n := 0
	for _, r := range sheetRows(t, srv) {
		if r["employee_id"] == empID {
			out = r
			n++
		}
	}
	if n > 1 {
		t.Fatalf("%d rows for %s", n, empID)
	}
	return out
}

// adminEdits plays a person editing cells of a row in the sheet.
func adminEdits(t *testing.T, srv *httptest.Server, rowID string, cells map[string]any) {
	t.Helper()
	body := map[string]any{"id": rowID}
	for k, v := range cells {
		body[k] = v
	}
	if code := mockPost(t, srv, "/sheet/edit", body); code != 200 {
		t.Fatalf("sheet edit %s: %d", rowID, code)
	}
}

func adminTaskFor(a *App, caseID string) *core.Task {
	for _, tk := range a.TasksFor("admin", "") {
		if tk.CaseID == caseID && tk.StepID == "seat_card_check" {
			return tk
		}
	}
	return nil
}

// seatCardJoiner opens a joiner (DOJ 24 Dec, today 14 Dec) and confirms the
// kit, so the Issue row is requested.
func seatCardJoiner(t *testing.T, id string) (*App, *httptest.Server, string) {
	t.Helper()
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	cid := joinerFromHRIS(t, a, f, id, "B3", "Employee", "2026-12-24")
	confirmKit(t, a, cid)
	return a, srv, cid
}

// 3.7: an Issue row with Counterfoil's columns only, a note to Admin, an
// Admin task due DOJ-2 working days; Done with a seat and card number is
// read back from Admin's columns as observed.
func TestSeatCardIssueRowReadBackObserved(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "77001")
	row := sheetRowFor(t, srv, "77001")
	if row == nil {
		t.Fatal("no Issue row")
	}
	want := map[string]any{"type": "Issue", "name": "Neha Joshi", "date": "2026-12-24", "location": "Gurugram",
		"unit": "Technology", "requested_on": "2026-12-14", "request": "Open"}
	for k, v := range want {
		if row[k] != v {
			t.Fatalf("row[%s] = %v, want %v (row %+v)", k, row[k], v, row)
		}
	}
	if row["ref"] == "" || row["ref"] == nil {
		t.Fatalf("row carries no Ref: %+v", row)
	}
	for _, col := range []string{"status", "seat_no", "card_no", "done_by", "done_on", "admin_note"} {
		if v, _ := row[col].(string); v != "" {
			t.Fatalf("Counterfoil wrote Admin's column %s = %q", col, v)
		}
	}
	_, spec, err := a.adapters.Resolve("cards.issue")
	if err != nil {
		t.Fatal(err)
	}
	if spec.CheckArgs(map[string]any{"employee_id": "77001", "seat_no": "S-1"}) == nil {
		t.Fatal("the contract lets Counterfoil write Admin's columns")
	}
	if st := mustCase(t, a, id).Steps["seat_card"]; st.Status != core.StepDone || st.Evidence != core.EvAttributed {
		t.Fatalf("seat_card = %+v", st)
	}
	var note map[string]any
	for _, m := range mockRecords(t, srv, "mail/messages", "") {
		if m["type"] == "admin_seat_card_request" {
			note = m
		}
	}
	if note == nil || note["email"] != "admin.desk@corp.example" || note["due"] != "2026-12-22" {
		t.Fatalf("note to Admin = %+v", note)
	}
	tk := adminTaskFor(a, id)
	if tk == nil {
		t.Fatal("no task for Admin")
	}
	if tm, _ := a.TimerByID(ladderTimerID(tk.ID, "reminder")); tm.Due != "2026-12-23" {
		t.Fatalf("ladder starts %s, want T+1 after the due date 2026-12-22", tm.Due)
	}
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepRunning {
		t.Fatalf("seat_card_check = %s before Admin acted", st)
	}

	adminEdits(t, srv, row["id"].(string), map[string]any{"status": "Done", "seat_no": "G-114", "card_no": "C-55012",
		"done_by": "Admin desk", "done_on": "2026-12-16"})
	a.Tick()
	st := mustCase(t, a, id).Steps["seat_card_check"]
	if st.Status != core.StepDone || st.Evidence != core.EvObserved {
		t.Fatalf("seat_card_check = %+v, want done/observed", st)
	}
	c := mustCase(t, a, id)
	if factStr(c, "seat_no") != "G-114" || factStr(c, "card_no") != "C-55012" {
		t.Fatalf("facts = %+v", c.Facts)
	}
	if adminTaskFor(a, id) != nil {
		t.Fatal("Admin task still open after Done")
	}
	if tm, _ := a.TimerByID(ladderTimerID(tk.ID, "reminder")); tm.Status != TimerCancelled {
		t.Fatalf("ladder not stopped: %s", tm.Status)
	}
}

// A1 on the Admin row: a DOJ change updates the same row's Date and sets
// Request = Changed; the due date and the ladder move with it.
func TestA1SeatCardDOJChangeUpdatesRowDate(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "77002")
	before := sheetRowFor(t, srv, "77002")
	if err := a.IngestEvent(dojChanged("77002", "2026-12-24", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	rows := sheetRows(t, srv)
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	r := rows[0]
	if r["id"] != before["id"] || r["ref"] != before["ref"] || r["date"] != "2027-01-20" || r["request"] != "Changed" {
		t.Fatalf("row = %+v", r)
	}
	n := 0
	for _, in := range a.ledger.All() {
		if in.Action == "cards.update" && in.State == core.IntentCommitted {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("committed cards.update = %d", n)
	}
	tk := adminTaskFor(a, id)
	if tk == nil {
		t.Fatal("Admin task gone")
	}
	// DOJ-2 of 20 Jan is 18 Jan: the reminder moves to 19 Jan.
	if tm, _ := a.TimerByID(ladderTimerID(tk.ID, "reminder")); tm.Due != "2027-01-19" {
		t.Fatalf("reminder = %s", tm.Due)
	}
}

// A2 on the Admin row: a withdrawal sets Request = Cancelled; the row is
// never deleted; the Admin task closes.
func TestA2SeatCardWithdrawalCancelsRow(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "77003")
	if err := a.IngestEvent(withdrawn("77003", "2026-12-24")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	r := sheetRowFor(t, srv, "77003")
	if r == nil || r["request"] != "Cancelled" {
		t.Fatalf("row = %+v", r)
	}
	if adminTaskFor(a, id) != nil {
		t.Fatal("Admin task still open")
	}
	if c := mustCase(t, a, id); c.Status != core.CaseClosed {
		t.Fatalf("case = %s", c.Status)
	}
}

// After the due date the escalation ladder runs; silence never completes
// the step.
func TestA5SeatCardLadderAfterDueNeverBySilence(t *testing.T) {
	a, _, id := seatCardJoiner(t, "77004")
	tk := adminTaskFor(a, id)
	setToday(t, a, "2026-12-23")
	got := false
	for _, r := range receiptsOf(a, "escalation.reminder") {
		if r.Data["task_id"] == tk.ID {
			got = true
		}
	}
	if !got {
		t.Fatal("no reminder after the due date")
	}
	setToday(t, a, "2026-12-29")
	if n := countAction(a, "escalation.board"); n == 0 {
		t.Fatal("no board flag at T+3")
	}
	if st := stepStatus(a, id, "seat_card_check"); st == core.StepDone {
		t.Fatal("silence completed the seat and card step")
	}
}

// F9: Admin marks Cannot do; HR Ops gets it with Admin's note.
func TestF9CannotDoGoesToHROps(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "77005")
	row := sheetRowFor(t, srv, "77005")
	adminEdits(t, srv, row["id"].(string), map[string]any{"status": "Cannot do", "admin_note": "no seat free on floor 3"})
	a.Tick()
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepInDoubt {
		t.Fatalf("seat_card_check = %s", st)
	}
	found := false
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && it.OwnerRole == "hrops" && it.StepID == "seat_card_check" {
			found = true
		}
	}
	if !found {
		t.Fatalf("no HR Ops item: %+v", a.InDoubt(true))
	}
	if c := mustCase(t, a, id); factStr(c, "seat_card_state") != "cannot_do" {
		t.Fatalf("facts = %+v", c.Facts)
	}
}

// F8: free text in Status ("ho gaya") is not done; Admin gets a note once.
func TestF8FreeTextStatusIsNotDone(t *testing.T) {
	a, srv, id := seatCardJoiner(t, "77006")
	row := sheetRowFor(t, srv, "77006")
	adminEdits(t, srv, row["id"].(string), map[string]any{"status": "ho gaya", "seat_no": "G-1", "card_no": "C-1"})
	a.Tick()
	a.Tick()
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepRunning {
		t.Fatalf("seat_card_check = %s, want still running", st)
	}
	if n := countAction(a, "sheet.flagged"); n != 1 {
		t.Fatalf("notes to Admin = %d, want 1", n)
	}
}

// Done for the seat and card means Admin's row shows Done with a seat and
// card number. Marking Admin's task done in Counterfoil is not evidence:
// it is refused and the step keeps waiting on the row.
func TestAdminTaskCannotBeMarkedDoneWithoutTheRow(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, _ := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "79311", "B3", "Employee", "2026-12-24")
	confirmKit(t, a, id)
	a.Tick()
	tk := adminTaskFor(a, id)
	if tk == nil {
		t.Fatal("no Admin task")
	}
	if err := a.CompleteTask(tk.ID, "sunita", "done"); err == nil {
		t.Fatal("Admin's task was marked done without the row showing Done")
	}
	if st := stepStatus(a, id, "seat_card_check"); st != core.StepRunning {
		t.Fatalf("seat_card_check = %s, want running", st)
	}
	if err := a.SkipTask(tk.ID, "sunita"); err == nil {
		t.Fatal("Admin's task was skipped")
	}
}
