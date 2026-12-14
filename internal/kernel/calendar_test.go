package kernel

import (
	"path/filepath"
	"testing"
	"time"

	"counterfoil/internal/adapters/adaptertest"
)

func mustDate(t *testing.T, s string) string {
	t.Helper()
	if _, err := parseDate(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func dateOf(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := parseDate(s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func testCalendar(t *testing.T) *Calendar {
	t.Helper()
	c, err := LoadCalendar(filepath.Join("..", "..", "rules", "calendar.json"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// The Gurugram calendar in config skips weekends and its listed holidays.
func TestCalendarSkipsWeekendsAndHolidays(t *testing.T) {
	c := testCalendar(t)
	if ok, why := c.IsWorkingDay(dateOf(t, "2027-01-01")); ok || why == "" {
		t.Fatalf("2027-01-01 should be a holiday in the Gurugram calendar, got ok=%v why=%q", ok, why)
	}
	if ok, why := c.IsWorkingDay(dateOf(t, "2026-12-19")); ok || why != "Saturday" {
		t.Fatalf("2026-12-19 is a Saturday, got ok=%v why=%q", ok, why)
	}
	// Thu 24 Dec + 2 working days: Fri 25 Dec (holiday), Sat, Sun skipped
	// -> Mon 28 Dec, Tue 29 Dec.
	if got := fdate(c.AddWorkingDays(dateOf(t, "2026-12-24"), 2)); got != "2026-12-29" {
		t.Fatalf("AddWorkingDays = %s, want 2026-12-29", got)
	}
	// Mon 4 Jan 2027 - 3 working days: Fri 1 Jan is a holiday, the weekend
	// is skipped -> Thu 31 Dec, Wed 30 Dec, Tue 29 Dec.
	if got := fdate(c.SubWorkingDays(dateOf(t, "2027-01-04"), 3)); got != "2026-12-29" {
		t.Fatalf("SubWorkingDays = %s, want 2026-12-29", got)
	}
	if n := c.WorkingDaysBetween(dateOf(t, "2026-12-24"), dateOf(t, "2026-12-29")); n != 2 {
		t.Fatalf("WorkingDaysBetween = %d, want 2", n)
	}
}

// A missing calendar file falls back to weekends only: the engine still
// runs, and the file is what HR edits.
func TestCalendarMissingFileDefaults(t *testing.T) {
	c, err := LoadCalendar(filepath.Join(t.TempDir(), "none.json"))
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := c.IsWorkingDay(dateOf(t, "2027-01-01")); !ok {
		t.Fatal("with no calendar file, 2027-01-01 (a Friday) is a working day")
	}
	if ok, _ := c.IsWorkingDay(dateOf(t, "2027-01-02")); ok {
		t.Fatal("Saturday is never a working day")
	}
}

// Timers are receipts: a restart rebuilds them from the chain, a due
// timer fires once, and a fired timer never fires again after a restart.
func TestTimersSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	reg := func() *App {
		return newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), dir)
	}
	a := reg()
	if err := a.SetTimer(Timer{ID: "TMR-X-1", CaseID: "X", Kind: "test", Due: mustDate(t, "2026-12-16"), Basis: "test"}); err != nil {
		t.Fatal(err)
	}
	// Setting the same timer again is a no-op.
	if err := a.SetTimer(Timer{ID: "TMR-X-1", CaseID: "X", Kind: "test", Due: "2026-12-16", Basis: "test"}); err != nil {
		t.Fatal(err)
	}
	if n := countAction(a, "timer.set"); n != 1 {
		t.Fatalf("timer.set receipts = %d, want 1", n)
	}
	a.Tick()
	if tm, _ := a.TimerByID("TMR-X-1"); tm.Status != TimerSet {
		t.Fatalf("timer fired early: %+v", tm)
	}
	_ = a.Close()

	b := reg()
	tm, ok := b.TimerByID("TMR-X-1")
	if !ok || tm.Due != "2026-12-16" || tm.Status != TimerSet {
		t.Fatalf("timer not rebuilt on restart: %+v ok=%v", tm, ok)
	}
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-16")
	b.Tick()
	b.Tick()
	if n := countAction(b, "timer.fired"); n != 1 {
		t.Fatalf("timer.fired receipts = %d, want 1", n)
	}
	_ = b.Close()

	c := reg()
	c.Tick()
	if n := countAction(c, "timer.fired"); n != 1 {
		t.Fatalf("after restart timer.fired receipts = %d, want 1", n)
	}
	if tm, _ := c.TimerByID("TMR-X-1"); tm.Status != TimerFired {
		t.Fatalf("status after restart = %s", tm.Status)
	}
}

// Re-planning a timer moves its due date; cancelling stops it.
func TestTimerReplanAndCancel(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	_ = a.SetTimer(Timer{ID: "T1", CaseID: "X", Kind: "test", Due: "2026-12-15"})
	_ = a.SetTimer(Timer{ID: "T1", CaseID: "X", Kind: "test", Due: "2026-12-18"})
	_ = a.SetTimer(Timer{ID: "T2", CaseID: "X", Kind: "test", Due: "2026-12-15"})
	if err := a.CancelTimer("T2", "no longer needed"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a.Tick()
	if n := countAction(a, "timer.fired"); n != 0 {
		t.Fatalf("re-planned or cancelled timer fired: %d", n)
	}
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-18")
	a.Tick()
	if tm, _ := a.TimerByID("T1"); tm.Status != TimerFired {
		t.Fatalf("T1 = %+v", tm)
	}
	if tm, _ := a.TimerByID("T2"); tm.Status != TimerCancelled {
		t.Fatalf("T2 = %+v", tm)
	}
}
