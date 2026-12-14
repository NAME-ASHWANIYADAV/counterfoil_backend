package kernel

import (
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/intake"
)

// D9: a termination before the agreed last working day moves the access
// card's Revoke row to the termination date (Admin would otherwise revoke
// the card on the old date), and the final-wages clock counts from the
// termination, not from the later date.
func TestD9TerminationRetimesCardRowAndWagesClock(t *testing.T) {
	e := newExitEnv(t, "2026-12-31")
	e.waitStep(t, "revoke_card", core.StepDone)
	oldDue := e.obligation("OB-" + e.caseID + "-wages").DueDate
	e.at(t, "2026-12-16", "11:00")
	e.hrisEvent(t, intake.SeparationTerminated, "2026-12-16", map[string]any{"exit": "2026-12-16"})
	e.waitStep(t, "revoke_sessions", core.StepDone)
	waitFor(t, "the Revoke row moved to the termination date", func() bool {
		row := e.revokeRow(t)
		return row != nil && row["date"] == "2026-12-16" && row["request"] == "Changed"
	})
	ob := e.obligation("OB-" + e.caseID + "-wages")
	d, _ := parseDate("2026-12-16")
	want, _ := e.a.rules.AddWorkingDays(d, e.a.rules.FinalWages.WorkingDays)
	if ob.DueDate != fdate(want) || ob.DueDate >= oldDue {
		t.Fatalf("wages clock due %q (was %q), want %q from the termination date", ob.DueDate, oldDue, fdate(want))
	}
}
