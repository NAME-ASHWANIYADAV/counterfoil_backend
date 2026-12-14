package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// An exit clock's status (open, at risk, breached) is read against the
// app's clock, the same one the exit steps use, not the machine's date.
func TestExitClockStatusUsesAppClock(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	id := "OB-" + e.caseID + "-wages"
	wages := e.obligation(id)
	if wages == nil {
		t.Fatal("no wages clock")
	}
	due := wages.DueDate
	for _, c := range []struct {
		day  string
		want core.ClockStatus
	}{
		{"2026-12-16", core.ClockOpen},
		{prevDay(t, due), core.ClockAtRisk},
		{nextDay(t, due), core.ClockBreached},
		{"2026-12-16", core.ClockOpen},
	} {
		e.at(t, c.day, "10:00")
		e.a.Tick()
		if got := e.obligation(id).Status; got != c.want {
			t.Fatalf("on %s (due %s) wages clock = %s, want %s", c.day, due, got, c.want)
		}
	}
	// Closing it on time is judged on the app's clock as well.
	e.at(t, prevDay(t, due), "10:00")
	e.a.tryCloseClocks(core.Receipt{CaseID: e.caseID, Action: "payment.paid", Evidence: core.EvAttributed})
	for _, r := range e.a.Receipts(0, e.caseID) {
		if r.Action == "obligation.closed" && str(r.Data, "obligation_id") == id {
			if on, _ := r.Data["on_time"].(bool); !on {
				t.Fatalf("closed on %s, before its due date %s, but on_time = false", prevDay(t, due), due)
			}
			return
		}
	}
	t.Fatal("wages clock did not close")
}

func prevDay(t *testing.T, s string) string { return fdate(mustDay(t, s).Add(-day)) }
func nextDay(t *testing.T, s string) string { return fdate(mustDay(t, s).Add(day)) }
