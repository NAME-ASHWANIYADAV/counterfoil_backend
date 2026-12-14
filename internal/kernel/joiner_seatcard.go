package kernel

import (
	"fmt"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// Seat and access card (spec §5A step 5, §3.5 and edge cases F1–F11).
// Counterfoil adds an Issue row to Admin's sheet (cards.issue) and a note
// to Admin; Admin fills their own columns. The row is matched by its Ref,
// never by position. Done means the row shows Status = Done with a seat and
// a card number, read from Admin's columns: evidence observed, since the
// card itself cannot be seen. Counterfoil never writes Admin's columns,
// never deletes a row and never re-adds one: anything it cannot settle goes
// to a person.

// seatCardDue is the date Admin's row falls due: due_working_days_before_doj
// working days before the case's DOJ.
func (a *App) seatCardDue(c *core.Case) string {
	due, _, err := a.dojDue(factStr(c, "joining_date"), a.joinerRules().AdminSheet.DueBefore)
	if err != nil {
		return ""
	}
	return due
}

// committedIntent is a step's committed intent.
func (a *App) committedIntent(caseID, stepID string) (core.Intent, bool) {
	for _, in := range a.ledger.All() {
		if in.CaseID == caseID && in.StepID == stepID && in.State == core.IntentCommitted {
			return in, true
		}
	}
	return core.Intent{}, false
}

// seatCardRef is the Ref of the case's Issue row: our reference on the
// committed cards.issue intent.
func (a *App) seatCardRef(caseID string) string {
	if in, ok := a.committedIntent(caseID, "seat_card"); ok {
		return core.Short(in.Key)
	}
	return ""
}

// adminRowRef is the Ref of the case's row in Admin's sheet (an Issue row
// for a joiner, a Revoke row for a leaver).
func (a *App) adminRowRef(c *core.Case) string {
	if in, ok := a.committedIntent(c.ID, a.adminRowFor(c).issueStep); ok {
		return core.Short(in.Key)
	}
	return ""
}

// sheetRows lists the sheet's rows carrying ref (every row when ref is "")
// through the adapter bound to action.
func (a *App) sheetRows(action, ref string) ([]adapters.Record, error) {
	ad, _, err := a.adapters.Resolve(action)
	if err != nil {
		return nil, err
	}
	l, ok := ad.(adapters.Lister)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot list rows", ad.Name())
	}
	ctx, cancel := a.opCtx()
	defer cancel()
	return l.List(ctx, action, ref)
}

// adminTask is the case's task for Admin, open or not.
func (a *App) adminTask(caseID string) (core.Task, bool) {
	check := "seat_card_check"
	if c, ok := a.Case(caseID); ok {
		check = a.adminRowFor(c).checkStep
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.tasks {
		if t.CaseID == caseID && t.StepID == check {
			return *t, true
		}
	}
	return core.Task{}, false
}

// ladderStart is the day the escalation ladder counts from for Admin's
// row: the due date, or today when that has passed.
func (a *App) ladderStart(due string) time.Time {
	d, err := parseDate(due)
	if err != nil || d.Before(a.today()) {
		return a.today()
	}
	return d
}

// ensureAdminTask gives Admin a task for the row, once. Its escalation
// ladder starts at the row's due date. The check and the creation hold
// workMu together: the tick and an effect's own Evaluate can check the row
// at once, and each would otherwise add a task.
func (a *App) ensureAdminTask(c *core.Case, def StepDef) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	if !a.mayStartWork(c.ID) {
		return
	}
	if _, ok := a.adminTask(c.ID); ok {
		return
	}
	row := a.adminRowFor(c)
	due := row.due
	t := core.Task{
		ID: fmt.Sprintf("TK-%04d", a.next("task")), CaseID: c.ID, StepID: def.ID, Role: "admin",
		Title: row.title, Open: true, Created: time.Now().UTC(),
	}
	_ = a.emit(core.Receipt{CaseID: c.ID, StepID: def.ID, Action: "task.created", ActorType: "agent",
		ActorID: "engine", Data: map[string]any{"task": t}})
	_ = a.emit(core.Receipt{CaseID: c.ID, StepID: def.ID, Action: "case.updated", ActorType: "agent",
		ActorID: "admin_row", Data: map[string]any{"facts": map[string]any{"seat_card_due": due}}})
	a.startEscalationFrom(t, a.ladderStart(due))
}

// replanAdminTask moves the row's due date and the ladder after a DOJ change.
func (a *App) replanAdminTask(caseID string) {
	t, ok := a.adminTask(caseID)
	c, _ := a.Case(caseID)
	if !ok || !t.Open || c == nil {
		return
	}
	due := a.adminRowFor(c).due
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: t.StepID, Action: "case.updated", ActorType: "agent",
		ActorID: "admin_row", Data: map[string]any{"facts": map[string]any{"seat_card_due": due}}})
	a.startEscalationFrom(t, a.ladderStart(due))
}

// closeAdminTask closes Admin's open task (the row settled it) and stops
// its ladder. The task is closed by what the row shows, never by silence.
func (a *App) closeAdminTask(caseID, why string) {
	t, ok := a.adminTask(caseID)
	if !ok || !t.Open {
		return
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: t.StepID, Action: "task.done", ActorType: "system",
		ActorID: "admin_row", Data: map[string]any{"task_id": t.ID, "note": why}})
	a.stopEscalation(t.ID, why)
}

func (a *App) updateFacts(caseID, stepID string, facts map[string]any) {
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: stepID, Action: "case.updated", ActorType: "agent",
		ActorID: "admin_row", Data: map[string]any{"facts": facts}})
}

// rowMismatch lists Counterfoil's columns whose cells no longer hold what
// Counterfoil wrote (F10).
func (a *App) rowMismatch(c *core.Case, row adapters.Record) []string {
	emp, _ := a.Employee(c.EmployeeID)
	row0 := a.adminRowFor(c)
	want := []struct{ col, v string }{
		{"employee_id", c.EmployeeID}, {"type", row0.rowType}, {"name", emp.Name},
		{"date", row0.date}, {"location", emp.Location}, {"unit", row0.unit},
	}
	var diffs []string
	for _, w := range want {
		if got := str(row, w.col); got != w.v {
			diffs = append(diffs, fmt.Sprintf("%s holds %q, Counterfoil wrote %q", w.col, got, w.v))
		}
	}
	return diffs
}

// adminRowCheck reads our row in Admin's sheet and grades it. It runs while
// the step is running, on every tick, and records only what changed.
func (a *App) adminRowCheck(caseID string, def StepDef) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	spec := a.adminRowFor(c)
	issue, ok := a.committedIntent(caseID, spec.issueStep)
	if !ok {
		a.openInDoubt(caseID, def.ID, "", "hrops", "no "+spec.rowType+" row on record to check", nil)
		return
	}
	a.ensureAdminTask(c, def)
	ref := core.Short(issue.Key)
	rows, err := a.sheetRows(issue.Action, ref)
	if err != nil {
		// F4, F11: the sheet cannot be read. The request waits; nothing is lost.
		if c.Facts["sheet_unreachable"] != true {
			a.updateFacts(caseID, def.ID, map[string]any{"sheet_unreachable": true,
				"sheet_error": "the Admin sheet could not be read; the request waits"})
		}
		return
	}
	if c.Facts["sheet_unreachable"] == true {
		a.updateFacts(caseID, def.ID, map[string]any{"sheet_unreachable": false, "sheet_error": ""})
	}
	var ours []adapters.Record
	for _, r := range rows {
		if str(r, "ref") == ref {
			ours = append(ours, r)
		}
	}
	switch {
	case len(ours) == 0:
		// F1, F3: deleted, or the Ref cell edited. Never re-added silently.
		a.openInDoubt(caseID, def.ID, "", "admin", fmt.Sprintf(
			"our row (Ref %s) is no longer in the Admin sheet: it was deleted or its Ref was edited. Counterfoil does not add it again; a person decides", ref), nil)
		return
	case len(ours) > 1:
		// F6: Counterfoil never picks one.
		a.openInDoubt(caseID, def.ID, "", "admin", fmt.Sprintf(
			"%d rows in the Admin sheet carry our Ref %s; Counterfoil never picks one, a person decides", len(ours), ref), nil)
		return
	}
	row := ours[0]
	if diffs := a.rowMismatch(c, row); len(diffs) > 0 {
		// F10: reported, never silently rewritten.
		a.openInDoubt(caseID, def.ID, "", "hrops", fmt.Sprintf(
			"Counterfoil's columns of row %s (Ref %s) were changed in the sheet: %s. Counterfoil does not rewrite them; a person decides",
			str(row, "id"), ref, strings.Join(diffs, "; ")), nil)
		return
	}
	status, seat, card := strings.TrimSpace(str(row, "status")), strings.TrimSpace(str(row, "seat_no")), strings.TrimSpace(str(row, "card_no"))
	switch {
	case strings.EqualFold(status, "Done") && !spec.needSeatCard:
		a.updateFacts(caseID, def.ID, map[string]any{"card_revoke_state": "done", "card_revoke_row": str(row, "id")})
		a.closeAdminTask(caseID, "Admin's row shows Done")
		a.markStepDone(caseID, def, "agent:admin_row", false, core.EvObserved, fmt.Sprintf(
			"row %s shows Done: the access card is revoked (observed in Admin's columns; the card itself cannot be seen)", str(row, "id")))
	case strings.EqualFold(status, "Done") && seat != "" && card != "":
		a.updateFacts(caseID, def.ID, map[string]any{"seat_no": seat, "card_no": card,
			"seat_card_state": "done", "seat_card_row": str(row, "id")})
		a.closeAdminTask(caseID, "Admin's row shows Done")
		a.markStepDone(caseID, def, "agent:admin_row", false, core.EvObserved, fmt.Sprintf(
			"row %s shows Done: seat %s, card %s (observed in Admin's columns; the card itself cannot be seen)", str(row, "id"), seat, card))
	case strings.EqualFold(status, "Cannot do"):
		// F9: to HR Ops with Admin's note; the joiner shows red on the board.
		a.updateFacts(caseID, def.ID, map[string]any{"seat_card_state": "cannot_do", "seat_card_row": str(row, "id")})
		a.closeAdminTask(caseID, "Admin marked Cannot do")
		a.openInDoubt(caseID, def.ID, "", "hrops", fmt.Sprintf(
			"Admin marked the seat and card request Cannot do (row %s): %s", str(row, "id"), firstNonEmpty(str(row, "admin_note"), "no note")), nil)
	case status != "" || seat != "" || card != "":
		// F8: only Done (with a seat and card) and Cannot do count.
		sig := status + "|" + seat + "|" + card
		if factStr(c, "sheet_flag") == sig {
			return
		}
		a.updateFacts(caseID, def.ID, map[string]any{"sheet_flag": sig, "seat_card_state": "not_done"})
		_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "sheet.flagged", ActorType: "agent", ActorID: "admin_row",
			Data: map[string]any{"to": []string{"role:admin"}, "row": str(row, "id"), "note": fmt.Sprintf(
				"row %s is not counted as done: Status %q (only Done with a seat and card number, or Cannot do, count)", str(row, "id"), status)}})
	}
}
