package hris

import (
	"sort"
	"time"
)

// StaleReport lists records that contradict the demo date or themselves:
// a pending joiner whose DOJ has passed, a person on notice whose exit date
// has passed, and a person on notice with a revoke reason filled in (S12).
// Dates compare by calendar day. The result is ordered by Associate ID.
func StaleReport(assocs map[string]Associate, today time.Time) []Issue {
	y, m, d := today.Date()
	start := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	ids := make([]string, 0, len(assocs))
	for id := range assocs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []Issue
	for _, id := range ids {
		a := assocs[id]
		if a.Status == "Pending" && !a.DOJ.IsZero() && a.DOJ.Before(start) {
			out = append(out, Issue{AssociateID: id, Column: ColDOJ, Value: a.DOJ.Format(layoutDate), Problem: "pending joiner whose DOJ has passed"})
		}
		if a.IsOnNotice && !a.DateOfExit.IsZero() && a.DateOfExit.Before(start) {
			out = append(out, Issue{AssociateID: id, Column: ColDateOfExit, Value: a.DateOfExit.Format(layoutDate), Problem: "on notice but exit date has passed"})
		}
		if a.IsOnNotice && a.SeparationRevokeReason != "" {
			out = append(out, Issue{AssociateID: id, Column: ColRevokeReason, Value: a.SeparationRevokeReason, Problem: "on notice with a separation revoke reason (contradictory)"})
		}
	}
	return out
}
