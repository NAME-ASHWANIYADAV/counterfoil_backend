package kernel

import (
	"time"

	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/intake"
)

func dojChanged(id, old, new string) intake.Event {
	return intake.Event{Key: intake.EventKey(intake.JoinerDOJChanged, id, new), Type: intake.JoinerDOJChanged,
		AssociateID: id, Data: map[string]any{"old": old, "new": new}}
}

// confirmKit completes the case's kit confirmation task.
func confirmKit(t *testing.T, a *App, caseID string) {
	t.Helper()
	tk := openTaskFor(t, a, caseID, "kit_confirm")
	if tk == nil {
		t.Fatal("no kit task")
	}
	if err := a.CompleteTask(tk.ID, "dev", ""); err != nil {
		t.Fatal(err)
	}
}

// A1 before the ticket exists: the timers are re-planned from the new DOJ
// and nothing is sent.
func TestA1DOJChangeBeforeTicketReplansTimers(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "73001", "B3", "Employee", "2027-01-20")
	if err := a.IngestEvent(dojChanged("73001", "2027-01-20", "2027-01-27")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	if c, _ := a.Case(id); factStr(c, "joining_date") != "2027-01-27" {
		t.Fatalf("joining date = %s", factStr(c, "joining_date"))
	}
	// Republic Day (26 Jan) is skipped too.
	if tm, _ := a.TimerByID(stepTimerID(id, "kit_confirm")); tm.Due != "2027-01-12" {
		t.Fatalf("kit_confirm re-planned to %s, want 2027-01-12", tm.Due)
	}
	if tm, _ := a.TimerByID(stepTimerID(id, "enable")); tm.Due != "2027-01-27" {
		t.Fatalf("enable re-planned to %s", tm.Due)
	}
	setToday(t, a, "2027-01-06")
	if openTaskFor(t, a, id, "kit_confirm") != nil {
		t.Fatal("task created on the old T-10")
	}
	setToday(t, a, "2027-01-12")
	confirmKit(t, a, id)
	tickets := mockRecords(t, srv, "itsm/tickets", "")
	if len(tickets) != 1 || tickets[0]["due"] != "2027-01-27" {
		t.Fatalf("tickets = %+v", tickets)
	}
	if n := countAction(a, "effect.dispatched"); n == 0 {
		t.Fatal("nothing dispatched")
	}
	for _, in := range a.ledger.All() {
		if in.Action == "itsm.ticket.update" {
			t.Fatal("an update was sent for a ticket that did not exist")
		}
	}
}

// A1 after the ticket exists: the same ticket is updated (an update
// intent, read back), no second ticket, and a restart sends nothing again.
func TestA1DOJChangeUpdatesSameTicket(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "73002", "B3", "Employee", "2026-12-24")
	confirmKit(t, a, id)
	if st := stepStatus(a, id, "account"); st != core.StepPending {
		t.Fatalf("account = %s before T-3", st)
	}
	if err := a.IngestEvent(dojChanged("73002", "2026-12-24", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	a.Tick()
	tickets := mockRecords(t, srv, "itsm/tickets", "")
	if len(tickets) != 1 || tickets[0]["due"] != "2027-01-20" {
		t.Fatalf("tickets = %+v, want one ticket due 2027-01-20", tickets)
	}
	var updates []core.Intent
	for _, in := range a.ledger.All() {
		if in.Action == "itsm.ticket.update" {
			updates = append(updates, in)
		}
	}
	if len(updates) != 1 || updates[0].State != core.IntentCommitted || updates[0].Args["ticket_id"] != tickets[0]["id"] {
		t.Fatalf("update intents = %+v", updates)
	}
	if tm, _ := a.TimerByID(stepTimerID(id, "account")); tm.Due != "2027-01-15" {
		t.Fatalf("account re-planned to %s, want 2027-01-15", tm.Due)
	}
	if c, _ := a.Case(id); c.Facts["urgent"] == true {
		t.Fatal("a later DOJ is not urgent")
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
	if n := countAction(b, "hris.event.applied"); n != 2 {
		t.Fatalf("hris.event.applied = %d, want 2", n)
	}
}

// A1 with the new DOJ within 3 working days: flagged urgent, and what is
// already due runs at once.
func TestA1DOJChangeUrgent(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2027-01-06")
	id := joinerFromHRIS(t, a, f, "73003", "B3", "Employee", "2027-01-20")
	confirmKit(t, a, id)
	if err := a.IngestEvent(dojChanged("73003", "2027-01-20", "2027-01-11")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	c, _ := a.Case(id)
	if c.Facts["urgent"] != true || countAction(a, "joiner.urgent") != 1 {
		t.Fatalf("not flagged urgent: %+v", c.Facts)
	}
	if st := stepStatus(a, id, "account"); st != core.StepDone {
		t.Fatalf("account = %s, want done at once (T-3 of the new DOJ is today)", st)
	}
	tickets := mockRecords(t, srv, "itsm/tickets", "")
	if len(tickets) != 1 || tickets[0]["due"] != "2027-01-11" || tickets[0]["priority"] != "urgent" {
		t.Fatalf("tickets = %+v", tickets)
	}
}

// A DOJ moved A->B->A->B after the ticket exists: each move is its own
// event (keyed on the transition and the record's updated_at), and the
// ticket ends on the last date, not on the one before.
func TestA1DOJMovedBackAndForthEndsOnLastDate(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "73004", "B3", "Employee", "2026-12-24")
	confirmKit(t, a, id)
	day := func(s string) time.Time { d, _ := time.Parse(time.DateOnly, s); return d }
	prev := hris.Associate{ID: "73004", Status: "Pending", DOJ: day("2026-12-24"), UpdatedAt: day("2026-12-14")}
	for i, d := range []string{"2027-01-20", "2026-12-24", "2027-01-20"} {
		cur := prev
		cur.DOJ, cur.UpdatedAt = day(d), prev.UpdatedAt.Add(time.Hour)
		evs := intake.Diff(&prev, cur)
		if len(evs) != 1 {
			t.Fatalf("move %d: events = %+v", i+1, evs)
		}
		if err := a.IngestEvent(evs[0]); err != nil {
			t.Fatal(err)
		}
		a.Tick()
		prev = cur
	}
	if n := countAction(a, "hris.event.applied"); n != 4 {
		t.Fatalf("hris.event.applied = %d, want 4 (pending + three moves)", n)
	}
	if c, _ := a.Case(id); factStr(c, "joining_date") != "2027-01-20" {
		t.Fatalf("joining date = %s", factStr(c, "joining_date"))
	}
	tickets := mockRecords(t, srv, "itsm/tickets", "")
	if len(tickets) != 1 || tickets[0]["due"] != "2027-01-20" {
		t.Fatalf("tickets = %+v, want one ticket due 2027-01-20", tickets)
	}
}
