package kernel

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/intake"
)

// fakeHRIS serves synthetic associate records by id.
type fakeHRIS struct {
	mu   sync.Mutex
	recs map[string]hris.Associate
	down bool
}

func (f *fakeHRIS) Get(_ context.Context, id string) (hris.Associate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return hris.Associate{}, fmt.Errorf("hris unreachable")
	}
	a, ok := f.recs[id]
	if !ok {
		return hris.Associate{}, &hris.RemoteError{Message: "no such associate"}
	}
	return a, nil
}

func (f *fakeHRIS) put(id, band, unit, contract, doj string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, _ := parseDate(doj)
	f.recs[id] = hris.Associate{
		ID: id, Name: "Neha Joshi", Status: "Pending", ContractType: contract, DOJ: d,
		PersonalEmail: "neha." + id + "@mail.example", L1ManagerID: "EMP-0870",
		L1Unit: unit, Band: band, Location: "Gurugram",
	}
}

func withHRIS(f *fakeHRIS) func(*Config) { return func(c *Config) { c.HRISSource = f } }

func pendingEvent(id, doj string) intake.Event {
	return intake.Event{Key: intake.EventKey(intake.JoinerPending, id, doj), Type: intake.JoinerPending,
		AssociateID: id, Data: map[string]any{"doj": doj}}
}

// joinerFromHRIS ingests a joiner.pending event and runs one tick.
func joinerFromHRIS(t *testing.T, a *App, f *fakeHRIS, id, band, contract, doj string) string {
	t.Helper()
	f.put(id, band, "Technology", contract, doj)
	if err := a.IngestEvent(pendingEvent(id, doj)); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	return "JOIN-" + id
}

func setToday(t *testing.T, a *App, d string) {
	t.Helper()
	t.Setenv("CFOIL_DEMO_DATE", d)
	a.Tick()
}

// An intake event opens JOIN-<id> once (A3), from the HRIS record.
func TestA3JoinerPendingOpensCaseOnce(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, _ := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "71001", "B3", "Employee", "2026-12-24")
	_ = a.IngestEvent(pendingEvent("71001", "2026-12-24"))
	a.Tick()
	c, ok := a.Case(id)
	if !ok || c.Package != "onboarding" || c.EmployeeID != "71001" || factStr(c, "joining_date") != "2026-12-24" {
		t.Fatalf("case = %+v ok=%v", c, ok)
	}
	if e, _ := a.Employee("71001"); e.Email != "neha.joshi@corp.example" || e.ManagerID != "EMP-0870" {
		t.Fatalf("employee = %+v (the UPN never comes from the personal address)", e)
	}
	if n := countAction(a, "case.opened"); n != 1 {
		t.Fatalf("case.opened = %d, want 1", n)
	}
	if n := countAction(a, "hris.event.applied"); n != 1 {
		t.Fatalf("hris.event.applied = %d, want 1", n)
	}
}

// The HRIS being down leaves the event waiting; the next tick opens the case.
func TestJoinerIntakeRetriesWhenHRISDown(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}, down: true}
	a, _ := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	joinerFromHRIS(t, a, f, "71002", "B3", "Employee", "2026-12-24")
	if _, ok := a.Case("JOIN-71002"); ok {
		t.Fatal("case opened without the HRIS record")
	}
	f.mu.Lock()
	f.down = false
	f.mu.Unlock()
	a.Tick()
	if _, ok := a.Case("JOIN-71002"); !ok {
		t.Fatal("case not opened once the HRIS was back")
	}
}

// A10: a far DOJ creates no task on intake. The kit confirmation, ticket
// and mail start at T-10 working days, the account at T-3, the readiness
// check at T-1 and the enable on the DOJ.
func TestA10FarDOJTasksFromTMinus10(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "71003", "B3", "Employee", "2027-01-20")
	if tk := openTaskFor(t, a, id, "kit_confirm"); tk != nil {
		t.Fatal("task created on intake for a far DOJ")
	}
	if st := stepStatus(a, id, "kit"); st != core.StepDone {
		t.Fatalf("kit rule = %s", st)
	}
	want := map[string]string{"kit_confirm": "2027-01-06", "it_ticket": "2027-01-06", "welcome_mail": "2027-01-06",
		"account": "2027-01-15", "day1_check": "2027-01-19", "enable": "2027-01-20"}
	for step, due := range want {
		tm, ok := a.TimerByID(stepTimerID(id, step))
		if !ok || tm.Due != due {
			t.Fatalf("timer %s = %+v, want due %s", step, tm, due)
		}
	}
	setToday(t, a, "2027-01-05")
	if openTaskFor(t, a, id, "kit_confirm") != nil {
		t.Fatal("task before T-10")
	}
	setToday(t, a, "2027-01-06")
	tk := openTaskFor(t, a, id, "kit_confirm")
	if tk == nil {
		t.Fatal("no task at T-10")
	}
	if err := a.CompleteTask(tk.ID, "dev", ""); err != nil {
		t.Fatal(err)
	}
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 1 {
		t.Fatalf("tickets = %d at T-10, want 1", n)
	}
	if st := stepStatus(a, id, "account"); st != core.StepPending {
		t.Fatalf("account = %s before T-3", st)
	}
	setToday(t, a, "2027-01-15")
	if st := stepStatus(a, id, "account"); st != core.StepDone {
		t.Fatalf("account = %s at T-3", st)
	}
	if st := stepStatus(a, id, "enable"); st != core.StepPending {
		t.Fatalf("enable = %s before the DOJ", st)
	}
	setToday(t, a, "2027-01-19")
	if st := stepStatus(a, id, "day1_check"); st != core.StepDone {
		t.Fatalf("readiness check = %s at T-1", st)
	}
	setToday(t, a, "2027-01-20")
	if st := stepStatus(a, id, "enable"); st != core.StepDone {
		t.Fatalf("enable = %s on the DOJ", st)
	}
}

// A7: the DOJ is already past at intake. The case is flagged late, and
// everything runs at once, but only after HR Ops confirms.
func TestA7LateJoinerAllAtOnceAfterConfirm(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "71004", "B3", "Employee", "2026-12-04")
	c, _ := a.Case(id)
	if c.Facts["late_joiner"] != true {
		t.Fatalf("late joiner not flagged: %+v", c.Facts)
	}
	tk := openTaskFor(t, a, id, "kit_confirm")
	if tk == nil || !strings.Contains(strings.ToLower(tk.Title), "late joiner") {
		t.Fatalf("task = %+v", tk)
	}
	a.Tick()
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 0 {
		t.Fatal("late joiner provisioned before HR confirmed")
	}
	if err := a.CompleteTask(tk.ID, "dev", ""); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	for _, s := range []string{"it_ticket", "account", "welcome_mail", "day1_check", "enable"} {
		if st := stepStatus(a, id, s); st != core.StepDone {
			t.Fatalf("%s = %s, want done at once", s, st)
		}
	}
}

// A6: a DOJ on a holiday is flagged to HR Ops; the clocks still count
// working days on the calendar.
func TestA6DOJOnHolidayFlagged(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, _ := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "71005", "B3", "Employee", "2027-01-01")
	var flag *core.InDoubtItem
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && it.StepID == "" && it.OwnerRole == "hrops" {
			flag = it
		}
	}
	if flag == nil || !strings.Contains(flag.Reason, "New Year") {
		t.Fatalf("no holiday flag for HR Ops: %+v", a.InDoubt(true))
	}
	if tm, _ := a.TimerByID(stepTimerID(id, "kit_confirm")); tm.Due != "2026-12-17" {
		t.Fatalf("kit_confirm due %s, want 2026-12-17 (10 working days before, skipping Christmas and weekends)", tm.Due)
	}
	if c, _ := a.Case(id); c.Status != core.CaseOpen {
		t.Fatal("the flag must not stop the case")
	}
}

// A joiner event that arrives while the package is inactive waits for
// activation; it is not lost.
func TestJoinerWaitsForActivation(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, _ := newTestApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	joinerFromHRIS(t, a, f, "71006", "B3", "Employee", "2026-12-24")
	if _, ok := a.Case("JOIN-71006"); ok {
		t.Fatal("case opened on an inactive package")
	}
	if err := a.Activate("onboarding", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	if _, ok := a.Case("JOIN-71006"); !ok {
		t.Fatal("case not opened after activation")
	}
}

// After a restart the case is not opened again and its timers stand.
func TestJoinerRestartKeepsCaseAndTimers(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, _ := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	id := joinerFromHRIS(t, a, f, "71007", "B3", "Employee", "2027-01-20")
	cfg := a.cfg
	_ = a.Close()
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	drillEvidence(t, b)
	b.Tick()
	if n := countAction(b, "case.opened"); n != 1 {
		t.Fatalf("case.opened = %d after restart", n)
	}
	if tm, ok := b.TimerByID(stepTimerID(id, "kit_confirm")); !ok || tm.Due != "2027-01-06" {
		t.Fatalf("timer after restart = %+v", tm)
	}
	t.Setenv("CFOIL_DEMO_DATE", "2027-01-06")
	b.Tick()
	if openTaskFor(t, b, id, "kit_confirm") == nil {
		t.Fatal("restarted engine did not create the task at T-10")
	}
}
