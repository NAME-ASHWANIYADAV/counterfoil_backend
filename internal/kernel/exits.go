package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
	"counterfoil/internal/intake"
)

// Journey D, exit clearance (spec §5 D). Access goes off on the last
// working day at the cut-off (18:00 IST by default), or at once on a
// termination: the account is disabled, then its sessions are revoked as
// a step of its own, so a revoke that fails is its own in-doubt item
// (D10). The access card is a Revoke row in Admin's sheet, done when
// Admin's row shows Done. One read-back of each system's own record runs
// the working day after the last working day.

// ExitRules is rules/exits.json.
type ExitRules struct {
	Format string `json:"format"`
	Note   string `json:"note,omitempty"`
	// AccessOffAt is the time of day (IST, hh:mm) access goes off on the
	// last working day.
	AccessOffAt string `json:"access_off_at"`
	// AssetReturnDueWorkingDays: the laptop is due back this many working
	// days after the last working day (0: on the day).
	AssetReturnDueWorkingDays int `json:"asset_return_due_working_days"`

	offAt int // minutes after midnight
}

// LoadExitRules reads the exit timings. A missing file gives the spec
// defaults (access off at 18:00, laptop due on the last working day).
func LoadExitRules(path string) (*ExitRules, error) {
	r := &ExitRules{}
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		if err := json.Unmarshal(b, r); err != nil {
			return nil, fmt.Errorf("exits %s: %w", path, err)
		}
		if r.Format != "counterfoil.exits/v1" {
			return nil, fmt.Errorf("exits %s: format %q is not counterfoil.exits/v1", path, r.Format)
		}
	}
	m, err := clockMinutes(r.AccessOffAt, "18:00")
	if err != nil {
		return nil, fmt.Errorf("exits %s: access_off_at %w", path, err)
	}
	if r.AssetReturnDueWorkingDays < 0 {
		return nil, fmt.Errorf("exits %s: asset_return_due_working_days must not be negative", path)
	}
	r.offAt = m
	if r.AccessOffAt == "" {
		r.AccessOffAt = "18:00"
	}
	return r, nil
}

// Exits returns the exit timings in force.
func (a *App) Exits() *ExitRules { return a.exits }

// terminated reports whether the case's person was terminated (D9).
func terminated(c *core.Case) bool { return c.Facts["terminated"] == true }

// exitDate is the day access goes off: the termination date for a
// termination, else the bound last working day.
func exitDate(c *core.Case) string {
	if terminated(c) {
		if d := factStr(c, "terminated_on"); d != "" {
			return d
		}
	}
	return c.BoundLWD
}

// lwdOffset parses a step's "at": "lwd" is the cut-off on the last working
// day, "lwd+N" N working days after it (from the start of that day).
func lwdOffset(at string) (int, bool) {
	if at == "lwd" {
		return 0, true
	}
	rest, ok := strings.CutPrefix(at, "lwd+")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 1 {
		return 0, false
	}
	return n, true
}

// lwdStepReady plans a timer for an LWD-dated step (on the record before
// it runs) and reports whether the step may run now. The second value is
// false for steps not dated from the LWD. A termination takes access off
// at once, not at the cut-off (D9).
func (a *App) lwdStepReady(c *core.Case, def StepDef) (bool, bool) {
	n, ok := lwdOffset(def.At)
	if !ok {
		return false, false
	}
	if n == 0 && terminated(c) {
		return true, true
	}
	lwd := exitDate(c)
	d, err := parseDate(lwd)
	if err != nil {
		return false, true // no bound date: never run on a guess
	}
	due := lwd
	basis := fmt.Sprintf("on the last working day %s at %s IST (rules/exits.json)", lwd, a.exits.AccessOffAt)
	if n > 0 {
		due = fdate(a.cal().AddWorkingDays(d, n))
		basis = fmt.Sprintf("%d working day(s) after the last working day %s (%s calendar)", n, lwd, a.cal().Name)
	}
	_ = a.SetTimer(Timer{ID: stepTimerID(c.ID, def.ID), CaseID: c.ID, StepID: def.ID, Kind: "step", Due: due, Basis: basis})
	today := fdate(a.today())
	switch {
	case today < due:
		return false, true
	case today > due || n > 0:
		return true, true
	}
	return a.minuteIST() >= a.exits.offAt, true
}

// minuteIST is the time of day in IST on the app's clock, in minutes.
func (a *App) minuteIST() int {
	now := a.now().In(istZone)
	return now.Hour()*60 + now.Minute()
}

// revokeRowArgs are Counterfoil's columns of the access card's Revoke row.
func (a *App) revokeRowArgs(c *core.Case, emp core.Employee, args map[string]any) {
	args["type"] = "Revoke"
	args["name"] = emp.Name
	args["date"] = exitDate(c)
	args["location"] = emp.Location
	args["requested_on"] = fdate(a.today())
	args["request"] = "Open"
	args["request_note"] = fmt.Sprintf("access card %s to revoke on the last working day; mark the row Done once it is revoked", emp.CardID)
}

// adminRow describes the case's row in Admin's sheet: which step added it,
// which step checks it, and what Counterfoil wrote.
type adminRow struct {
	issueStep, checkStep string
	rowType, date, unit  string
	due                  string
	needSeatCard         bool // Done counts only with a seat and a card number
	title                string
}

func (a *App) adminRowFor(c *core.Case) adminRow {
	emp, _ := a.Employee(c.EmployeeID)
	if c.Package == "exits" {
		d := exitDate(c)
		return adminRow{issueStep: "revoke_card", checkStep: "card_check", rowType: "Revoke", date: d, due: d,
			title: fmt.Sprintf("Access card %s to revoke — %s (last working day %s)", emp.CardID, emp.Name, FDisplay(d))}
	}
	due := a.seatCardDue(c)
	return adminRow{issueStep: "seat_card", checkStep: "seat_card_check", rowType: "Issue",
		date: factStr(c, "joining_date"), unit: factStr(c, "l1_unit"), due: due, needSeatCard: true,
		title: fmt.Sprintf("Seat and access card — %s (joining %s; fill the row by %s)", emp.Name,
			FDisplay(factStr(c, "joining_date")), FDisplay(due))}
}

// accessReadBack is the one read-back at LWD+1: each access effect is
// read again from the target's own record, through its adapter, and
// Admin's Revoke row is read again from Admin's columns.
func (a *App) accessReadBack(c *core.Case) (bool, string) {
	okAll := true
	var notes []string
	for _, step := range []struct{ id, label string }{
		{"disable", "account disabled"}, {"revoke_sessions", "sessions revoked"},
	} {
		in, ok := a.committedIntent(c.ID, step.id)
		def, dok := a.stepDef(c.ID, step.id)
		if !ok || !dok || def.Effect == nil {
			okAll = false
			notes = append(notes, step.label+": no committed effect on record")
			continue
		}
		verdict, ev, _, note := a.readBack(in, def)
		if verdict == "applied" && evidenceAtLeast(ev, core.EvObserved) {
			notes = append(notes, fmt.Sprintf("%s ✓ (%s)", step.label, ev))
			continue
		}
		okAll = false
		notes = append(notes, fmt.Sprintf("%s NOT confirmed: %s", step.label, firstNonEmpty(note, verdict)))
	}
	if in, ok := a.committedIntent(c.ID, "revoke_card"); ok {
		rows, err := a.sheetRows(in.Action, core.Short(in.Key))
		var ours int
		done := false
		for _, r := range rows {
			if str(r, "ref") == core.Short(in.Key) {
				ours++
				done = strings.EqualFold(strings.TrimSpace(str(r, "status")), "Done")
			}
		}
		switch {
		case err != nil:
			okAll = false
			notes = append(notes, "access card: the Admin sheet could not be read")
		case ours == 1 && done:
			notes = append(notes, "access card Revoke row Done ✓ (observed)")
		default:
			okAll = false
			notes = append(notes, "access card Revoke row NOT Done")
		}
	} else {
		okAll = false
		notes = append(notes, "access card: no Revoke row on record")
	}
	return okAll, strings.Join(notes, " · ")
}

// ---------------------------------------------------------------- laptop

// The laptop return is an obligation of its own (D2, D12): a ticket, two
// events by two people (the employee declares it returned, IT acknowledges
// it back), its own clock and its own escalation ladder. Nothing on the
// F&F path depends on it, and silence never completes it.

// assetDue is the day the laptop falls due, for the two laptop tasks.
func (a *App) assetDue(c *core.Case, def StepDef) (string, bool) {
	if c.Package != "exits" || (def.Impl != "asset_declare" && def.Impl != "asset_ack") {
		return "", false
	}
	d, err := parseDate(exitDate(c))
	if err != nil {
		return "", false
	}
	return fdate(a.cal().AddWorkingDays(d, a.exits.AssetReturnDueWorkingDays)), true
}

// startAssetClock opens the laptop's clock at acceptance. It closes only
// on IT's acknowledgement (asset.acknowledged, observed by a person).
func (a *App) startAssetClock(c *core.Case) error {
	if c.Package != "exits" || len(c.Steps) == 0 || c.Steps["asset_ack"] == nil {
		return nil
	}
	due, ok := a.assetDue(c, StepDef{Impl: "asset_ack"})
	if !ok {
		return fmt.Errorf("no last working day to date the laptop return from")
	}
	return a.emit(core.Receipt{
		CaseID: c.ID, Action: "obligation.started", ActorType: "system",
		Data: map[string]any{"obligation": core.Obligation{
			ID: "OB-" + c.ID + "-asset", CaseID: c.ID, RuleID: "asset_return", Status: core.ClockOpen,
			Title: fmt.Sprintf("Laptop back with IT within %d working day(s) of the last working day; F&F does not wait for it",
				a.exits.AssetReturnDueWorkingDays),
			Basis:      "rules/exits.json (asset_return_due_working_days)",
			StartEvent: "separation.accepted", StartDate: c.BoundLWD, DueDate: due,
			EvidenceRequired: core.EvObserved, ClosesOnAction: "asset.acknowledged",
		}},
	})
}

// assetEvent receipts one of the laptop's two events when its task is done.
func (a *App) assetEvent(t core.Task, def StepDef, userID string) {
	action := map[string]string{"asset_declare": "asset.declared", "asset_ack": "asset.acknowledged"}[def.Impl]
	if action == "" {
		return
	}
	c, ok := a.Case(t.CaseID)
	if !ok {
		return
	}
	emp, _ := a.Employee(c.EmployeeID)
	data := map[string]any{"task_id": t.ID, "assets": strings.Join(emp.Assets, ", "),
		"ticket": a.committedRef(c.ID, "asset_ticket")}
	ev := ""
	if action == "asset.acknowledged" {
		ev = core.EvObserved // IT has the laptop in hand
		data["note"] = "IT acknowledged the laptop back"
	} else {
		data["note"] = "the employee declared the laptop returned; IT's acknowledgement closes the clock"
	}
	_ = a.emit(core.Receipt{CaseID: t.CaseID, StepID: t.StepID, Action: action, ActorType: "human",
		ActorID: userID, Evidence: ev, Data: data})
}

// ---------------------------------------------------------------- F&F status

// payrollSource names the payroll system in receipts and on screen.
const payrollSource = "MYND payroll stand-in (MYND publishes no API; status read by our reference)"

// payrollStatusCheck reads the staged F&F input's status from the payroll
// system by its id, on every tick while the step runs, and records only
// what changed. Paid (with a statement number, on the input released
// under our mandate) closes the final-wages clock through payment.paid.
// Rejected goes to the F&F owner with MYND's reason; the step keeps
// watching and the clock keeps running (D13).
func (a *App) payrollStatusCheck(caseID string, def StepDef) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	stage, ok := a.committedIntent(caseID, "ff_stage")
	if !ok || stage.ExternalRef == "" {
		a.openInDoubt(caseID, def.ID, "", "payroll", "no staged F&F input on record to read", nil)
		return
	}
	ad, _, err := a.adapters.Resolve(stage.Action)
	var getter adapters.Getter
	if err == nil {
		getter, ok = ad.(adapters.Getter)
	}
	if err != nil || !ok {
		a.openInDoubt(caseID, def.ID, "", "payroll", "the bound payroll adapter cannot read an F&F input's status", nil)
		return
	}
	ctx, cancel := a.opCtx()
	rec, err := getter.Get(ctx, stage.Action, stage.ExternalRef)
	cancel()
	if err != nil {
		if c.Facts["payroll_unreachable"] != true {
			a.updateFacts(caseID, def.ID, map[string]any{"payroll_unreachable": true})
		}
		return
	}
	status, stmt, reason := str(rec, "status"), str(rec, "statement_no"), str(rec, "reason")
	sig := status + "|" + stmt + "|" + reason
	if factStr(c, "payroll_seen") != sig {
		a.updateFacts(caseID, def.ID, map[string]any{"payroll_seen": sig, "payroll_status": status,
			"payroll_statement": stmt, "payroll_reason": reason, "payroll_unreachable": false,
			"payroll_source": payrollSource})
		if status == "Rejected" {
			a.toFFOwner(c, fmt.Sprintf(
				"MYND (stand-in) shows the F&F input %s Rejected: %s. The final-wages clock keeps running; correct the input in MYND, then the status is read again",
				stage.ExternalRef, firstNonEmpty(reason, "no reason given")))
		}
	}
	rel, released := a.committedIntent(caseID, "ff_approve")
	if status != "Paid" || stmt == "" || !released || str(rec, "release_ref") != core.Short(rel.Key) {
		return
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "payment.paid", ActorType: "agent",
		ActorID: "payroll_status", Evidence: core.EvAttributed,
		Data: map[string]any{"input_id": stage.ExternalRef, "statement_no": stmt, "amount_inr": rel.Args["amount_inr"],
			"mandate_id": rel.MandateID, "source": payrollSource}})
	a.markStepDone(caseID, def, "agent:payroll_status", false, core.EvAttributed,
		fmt.Sprintf("Paid in MYND (stand-in): statement %s, input %s released under our reference", stmt, stage.ExternalRef))
}

// toFFOwner opens an item for the case's named F&F owner (the RSV-6
// approver), tied to no step, so the watch goes on.
func (a *App) toFFOwner(c *core.Case, reason string) {
	emp, _ := a.Employee(c.EmployeeID)
	rdef, _ := a.ReservedByID("RSV-6")
	owner := a.resolveApprover(emp, rdef)
	it := core.InDoubtItem{
		ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: c.ID, OwnerRole: "payroll", OwnerID: owner,
		Open: true, Created: time.Now().UTC(), Reason: reason,
	}
	_ = a.emit(core.Receipt{CaseID: c.ID, Action: "indoubt.opened", ActorType: "agent", ActorID: "payroll_status",
		Data: map[string]any{"item": it, "reason": reason, "source": payrollSource}})
}

// ---------------------------------------------------------------- HRIS changes

// separationChange names the HRIS separation events applied to an open
// exit case (6.4): a changed LWD (D7), a revoked resignation (D8) and a
// termination (D9).
var separationChange = map[string]bool{
	intake.SeparationLWDChanged: true, intake.SeparationRevoked: true, intake.SeparationTerminated: true,
}

// openExitCase is the person's open exit case.
func (a *App) openExitCase(empID string) (*core.Case, bool) {
	for _, c := range a.Cases() {
		if c.Package == "exits" && c.EmployeeID == empID && c.Status == core.CaseOpen {
			return c, true
		}
	}
	return nil, false
}

// applySeparationChange applies one HRIS separation event to the person's
// open exit case; it reports whether the event was applied.
func (a *App) applySeparationChange(ev joinerEvent) bool {
	c, ok := a.openExitCase(ev.AssociateID)
	if !ok {
		if ev.Type == intake.SeparationTerminated {
			// No case to act through: a person decides; nothing is guessed.
			a.openCaseInDoubt("", fmt.Sprintf(
				"the HRIS shows associate %s terminated, and no exit case is open: Counterfoil changed no access; open the exit or disable access by hand",
				ev.AssociateID))
		}
		a.markApplied(ev, "no open exit case")
		return true
	}
	ev.CaseID = c.ID
	switch ev.Type {
	case intake.SeparationTerminated:
		a.applyTermination(c, ev)
	case intake.SeparationLWDChanged:
		a.applyLWDChange(c, ev)
	case intake.SeparationRevoked:
		a.applyRevoked(c, ev)
	}
	return true
}

func evDate(ev joinerEvent, k string) string {
	s, _ := ev.Data[k].(string)
	return s
}

// runNow starts a pending (or retriggered) effect step at once.
func (a *App) runNow(caseID, stepID, why string) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	def, ok := a.stepDef(caseID, stepID)
	if !ok || def.Effect == nil {
		return
	}
	if s := caseStepStatus(c, stepID); s != "" && s != core.StepPending {
		return
	}
	a.setStep(caseID, def.ID, core.StepRunning, "agent:dispatcher", false, "", why)
	c, _ = a.Case(caseID)
	a.runEffect(c, def)
}

// applyTermination (D9): access off at once, not at the cut-off.
func (a *App) applyTermination(c *core.Case, ev joinerEvent) {
	on := firstNonEmpty(evDate(ev, "exit"), fdate(a.today()))
	_ = a.emit(core.Receipt{CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"facts": map[string]any{"terminated": true, "terminated_on": on},
			"hris_key": ev.Key, "note": "terminated in the HRIS: access goes off at once"}})
	a.runNow(c.ID, "disable", "terminated in the HRIS: access off at once")
	a.runNow(c.ID, "revoke_sessions", "terminated in the HRIS: access off at once")
	// The card, the laptop and the clocks count from the termination
	// date too: Admin's Revoke row is moved to it, and the final-wages
	// clock runs from it, not from the later agreed date.
	if c, ok := a.Case(c.ID); ok {
		a.retimeExit(c, on, ev.Key, "terminated in the HRIS on "+on)
	}
	a.markApplied(ev, "terminated on "+on+": access off at once")
	a.Evaluate(c.ID)
}

// retimeExit moves what counts from the exit date (exitDate) to it: the
// open clocks, Admin's Revoke row, the laptop's ladder and Admin's task.
func (a *App) retimeExit(c *core.Case, date, evKey, why string) {
	a.retimeClocks(c)
	if a.adminRowRef(c) != "" {
		a.runNow(c.ID, "card_update@"+dojChangeInstance(date, evKey), why)
	}
	a.replanAdminTask(c.ID)
	for _, id := range []string{"asset_declare", "asset_ack"} {
		if t, ok := a.taskForStep(c.ID, id); ok && t.Open {
			if due, ok := a.assetDue(c, a.mustStepDef(c.ID, id)); ok {
				a.startEscalationFrom(t, a.ladderStart(due))
			}
		}
	}
}

// applyLWDChange (D7): access-off, the Revoke row and the open clocks are
// re-timed. An account already disabled is never re-enabled by
// Counterfoil: that needs HR approval, so HR Ops gets the item.
func (a *App) applyLWDChange(c *core.Case, ev joinerEvent) {
	newLWD := evDate(ev, "new")
	nd, err := parseDate(newLWD)
	if err != nil || newLWD == c.BoundLWD {
		a.markApplied(ev, "nothing to change")
		return
	}
	if c.BoundLWD == "" {
		_ = a.emit(core.Receipt{CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"facts": map[string]any{"hris_lwd": newLWD}, "hris_key": ev.Key,
				"note": "the HRIS last working day changed before acceptance; the approver's decision binds the date"}})
		a.markApplied(ev, "recorded before acceptance")
		return
	}
	if caseStepStatus(c, "disable") == core.StepDone || caseStepStatus(c, "disable") == core.StepRunning {
		if old, _ := parseDate(exitDate(c)); nd.After(old) {
			a.openCaseInDoubt(c.ID, fmt.Sprintf(
				"the last working day moved to %s after the account was disabled: Counterfoil does not re-enable it; re-enabling needs HR approval",
				newLWD))
		}
		a.markApplied(ev, "access already off: sent to HR Ops")
		return
	}
	old := c.BoundLWD
	if err := a.emit(core.Receipt{CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"bound_lwd": newLWD, "facts": map[string]any{"previous_lwd": old},
			"hris_key": ev.Key, "note": "last working day changed in the HRIS (buyout or extension)"}}); err != nil {
		return
	}
	c, _ = a.Case(c.ID)
	a.retimeExit(c, newLWD, ev.Key, "last working day changed to "+newLWD)
	a.markApplied(ev, "last working day changed to "+newLWD)
	a.Evaluate(c.ID) // re-plans the LWD-dated steps' timers
}

// retimeClocks moves each open clock of the case to its exit date (the
// new LWD, or the termination date).
func (a *App) retimeClocks(c *core.Case) {
	start := exitDate(c)
	lwd, err := parseDate(start)
	if err != nil {
		return
	}
	rp := a.rules
	for _, ob := range a.ObligationsFor(c.ID) {
		if ob.Status == core.ClockClosed {
			continue
		}
		due := ob.DueDate
		switch ob.RuleID {
		case "final_wages":
			d, _ := rp.AddWorkingDays(lwd, rp.FinalWages.WorkingDays)
			due = fdate(d)
		case "relieving_letter":
			due = fdate(lwd.Add(time.Duration(rp.RelievingLetter.Days) * day))
		case "gratuity":
			due = fdate(lwd.Add(time.Duration(rp.Gratuity.DueDays) * day))
		case "asset_return":
			due, _ = a.assetDue(c, StepDef{Impl: "asset_ack"})
		}
		if due == ob.DueDate {
			continue
		}
		nb := *ob
		nb.DueDate, nb.StartDate, nb.Status = due, start, core.ClockOpen
		note := "last working day changed in the HRIS"
		if terminated(c) {
			note = "terminated in the HRIS: the clock counts from the termination date"
		}
		_ = a.emit(core.Receipt{CaseID: c.ID, Action: "obligation.started", ActorType: "system",
			Data: map[string]any{"obligation": nb, "retimed_from": ob.DueDate, "note": note}})
	}
}

// taskForStep is the case's task for a step, open or not.
func (a *App) taskForStep(caseID, stepID string) (core.Task, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, t := range a.tasks {
		if t.CaseID == caseID && t.StepID == stepID {
			return *t, true
		}
	}
	return core.Task{}, false
}

// applyRevoked (D8): everything still open is cancelled, each with its
// receipt, and the case closes. The account is not touched; one already
// disabled is never re-enabled by Counterfoil (HR approval).
func (a *App) applyRevoked(c *core.Case, ev joinerEvent) {
	why := "the resignation was revoked in the HRIS"
	if s := caseStepStatus(c, "disable"); s == core.StepDone || s == core.StepRunning {
		a.openCaseInDoubt(c.ID, "the resignation was revoked after the account was disabled: Counterfoil does not re-enable it; re-enabling needs HR approval")
	}
	// From here no new task or approval opens on the case, so the sweep
	// below sees all of them (a step started on another goroutine either
	// finished creating its work first, or creates none).
	a.workMu.Lock()
	a.stopping[c.ID] = true
	a.workMu.Unlock()
	defer func() {
		a.workMu.Lock()
		delete(a.stopping, c.ID) // the case is closed by then
		a.workMu.Unlock()
	}()
	a.mu.Lock()
	var aps []core.Approval
	for _, ap := range a.approvals {
		if ap.CaseID == c.ID && ap.Status == core.ApprovalOpen {
			aps = append(aps, *ap)
		}
	}
	var tasks []core.Task
	for _, t := range a.tasks {
		if t.CaseID == c.ID && t.Open {
			tasks = append(tasks, *t)
		}
	}
	a.mu.Unlock()
	for i := range aps {
		a.withdrawApproval(&aps[i], why)
	}
	for _, t := range tasks {
		_ = a.emit(core.Receipt{CaseID: c.ID, StepID: t.StepID, Action: "task.done", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"task_id": t.ID, "cancelled": true, "note": why}})
		a.stopEscalation(t.ID, why)
	}
	inst := dojChangeInstance(fdate(a.today()), ev.Key)
	if a.adminRowRef(c) != "" {
		a.runNow(c.ID, "card_cancel@"+inst, why)
	}
	if a.committedRef(c.ID, "asset_ticket") != "" {
		a.runNow(c.ID, "asset_cancel@"+inst, why)
	}
	for _, ob := range a.ObligationsFor(c.ID) {
		if ob.Status != core.ClockClosed {
			_ = a.emit(core.Receipt{CaseID: c.ID, Action: "obligation.closed", ActorType: "system", ActorID: "intake",
				Data: map[string]any{"obligation_id": ob.ID, "cancelled": true, "reason": why + ": nothing is owed"}})
		}
	}
	c, _ = a.Case(c.ID)
	for id, st := range c.Steps {
		if strings.Contains(id, "@") {
			continue
		}
		switch st.Status {
		case core.StepPending, core.StepWaiting, core.StepRunning:
			a.setStep(c.ID, id, core.StepSkipped, "system:intake", false, "", "cancelled: "+why)
		}
	}
	for _, tm := range a.TimersFor(c.ID) {
		_ = a.CancelTimer(tm.ID, why)
	}
	_ = a.emit(core.Receipt{CaseID: c.ID, Action: "case.closed", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"statement": "closed: " + why + "; open work cancelled, the account untouched",
			"hris_key": ev.Key, "retention": retentionFor(c.Package)}})
	a.markApplied(ev, "resignation revoked: case closed")
}

// reassignLeaverWork (D11): once a leaver's access is off, the approvals
// and tasks they hold on other cases go to their manager (the first one in
// the reporting line with a sign-in), else to HR Ops, each with a receipt.
func (a *App) reassignLeaverWork(c *core.Case) {
	if c.Package != "exits" || caseStepStatus(c, "disable") != core.StepDone || c.Facts["work_reassigned"] == true {
		return
	}
	var leaver string
	for _, u := range a.Users() {
		if u.EmpID != "" && u.EmpID == c.EmployeeID {
			leaver = u.ID
		}
	}
	// No task or approval is created while the leaver's work is swept,
	// so none is left behind with them.
	a.workMu.Lock()
	defer a.workMu.Unlock()
	if leaver != "" {
		a.mu.Lock()
		var aps []core.Approval
		for _, ap := range a.approvals {
			if ap.ApproverID == leaver && ap.Status == core.ApprovalOpen && ap.CaseID != c.ID {
				aps = append(aps, *ap)
			}
		}
		var tasks []core.Task
		for _, t := range a.tasks {
			if t.UserID == leaver && t.Open && t.CaseID != c.ID {
				tasks = append(tasks, *t)
			}
		}
		a.mu.Unlock()
		for _, ap := range aps {
			// A reserved decision keeps its own approver rule: resolved
			// again for that approval, never just the leaver's manager.
			nto, nwhy := a.approvalSuccessor(ap, leaver)
			if nto == "" {
				a.openCaseInDoubt(ap.CaseID, fmt.Sprintf(
					"approval %s (%s) is held by %s, whose access is off, and no one qualifies to take it (approver role, not the case's subject, opener or an earlier decider): it was not reassigned; HR Ops decides",
					ap.ID, ap.ReservedID, a.userName(leaver)))
				continue
			}
			_ = a.emit(core.Receipt{CaseID: ap.CaseID, StepID: ap.StepID, Action: "approval.reassigned", ActorType: "system",
				ActorID: "kernel", Data: map[string]any{"approval_id": ap.ID, "from": leaver, "to": nto, "why": nwhy}})
		}
		for _, t := range tasks {
			subject := ""
			if tc, ok := a.Case(t.CaseID); ok {
				subject = tc.EmployeeID
			}
			tto, twhy := a.leaverSuccessor(c.EmployeeID, leaver, t.Role, subject)
			if tto == "" {
				a.openCaseInDoubt(t.CaseID, fmt.Sprintf(
					"task %s (%s) is held by %s, whose access is off, and no one qualifies to take it (the task's role or HR Ops, access on, not the case's subject): it was not reassigned; HR Ops decides",
					t.ID, t.StepID, a.userName(leaver)))
				continue
			}
			_ = a.emit(core.Receipt{CaseID: t.CaseID, StepID: t.StepID, Action: "task.reassigned", ActorType: "system",
				ActorID: "kernel", Data: map[string]any{"task_id": t.ID, "from": leaver, "to": tto, "why": twhy}})
		}
	}
	_ = a.emit(core.Receipt{CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "kernel",
		Data: map[string]any{"facts": map[string]any{"work_reassigned": true}}})
}

// approvalSuccessor resolves an approval's approver again without the
// leaver: the reserved decision's own role (for a manager decision, a
// manager in the case subject's reporting line), never the case's subject,
// its opener or anyone who already decided on the case. "" when no one
// qualifies.
func (a *App) approvalSuccessor(ap core.Approval, leaver string) (string, string) {
	rdef, ok := a.ReservedByID(ap.ReservedID)
	c, cok := a.Case(ap.CaseID)
	if !ok || !cok {
		return "", ""
	}
	excluded := map[string]bool{leaver: true}
	opener := ""
	for _, r := range a.Receipts(0, c.ID) {
		switch r.Action {
		case "case.opened":
			opener = r.ActorID
		case "approval.decided":
			excluded[r.ActorID] = true
		}
	}
	eligible := func(u core.User) bool {
		return !excluded[u.ID] && u.ID != opener &&
			(u.EmpID == "" || (u.EmpID != c.EmployeeID && u.EmpID != opener && !a.AccessOff(u.EmpID)))
	}
	users := a.Users()
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	if rdef.ApproverRole == "manager" {
		emp, _ := a.Employee(c.EmployeeID)
		mid := emp.ManagerID
		for hop := 0; hop < 4 && mid != "" && mid != c.EmployeeID; hop++ {
			for _, u := range users {
				if u.EmpID == mid && u.Role == "manager" && eligible(u) {
					return u.ID, "the approver's access is off: reassigned to the next manager in the case's reporting line"
				}
			}
			m, ok := a.Employee(mid)
			if !ok {
				break
			}
			mid = m.ManagerID
		}
		return "", ""
	}
	for _, u := range users {
		if u.Role == rdef.ApproverRole && eligible(u) {
			return u.ID, "the approver's access is off: reassigned to another holder of the " + rdef.ApproverRole + " role"
		}
	}
	return "", ""
}

// leaverSuccessor is who takes one of a leaver's tasks, and why: someone
// holding the task's role, with access on, never the task case's subject.
// A manager's task goes to the first such manager in the leaver's
// reporting line; another role's task to another holder of that role.
// Else HR Ops.
func (a *App) leaverSuccessor(empID, leaver, role, subject string) (string, string) {
	id, how := a.taskSuccessor(empID, leaver, role, subject)
	switch how {
	case "line":
		return id, "the leaver's access is off: reassigned to their manager (reporting line)"
	case "role":
		return id, "the leaver's access is off: reassigned to another holder of the " + role + " role"
	case "hrops":
		return id, "the leaver's access is off and no one holding the task's role (in the reporting line, for a manager's task) qualifies: reassigned to HR Ops"
	}
	return "", ""
}

// taskSuccessor is who may take a task of the given role, and how they
// were found ("line", "role" or "hrops"): never exclude, never the task
// case's subject, access on, holding the role. A manager's task goes to
// the first such manager in empID's reporting line; another role's task
// to another holder of that role; else an HR Ops user checked the same
// way. "" when no one qualifies.
func (a *App) taskSuccessor(empID, exclude, role, subject string) (string, string) {
	users := a.Users()
	sort.Slice(users, func(i, j int) bool { return users[i].ID < users[j].ID })
	ok := func(u core.User, r string) bool {
		return u.ID != exclude && u.Role == r && (u.EmpID == "" || (u.EmpID != subject && !a.AccessOff(u.EmpID)))
	}
	if role == "manager" {
		emp, _ := a.Employee(empID)
		mid := emp.ManagerID
		for hop := 0; hop < 3 && mid != "" && mid != empID; hop++ {
			for _, u := range users {
				if u.EmpID == mid && ok(u, role) {
					return u.ID, "line"
				}
			}
			m, found := a.Employee(mid)
			if !found {
				break
			}
			mid = m.ManagerID
		}
	} else if role != "" && role != "leaver" {
		for _, u := range users {
			if ok(u, role) {
				return u.ID, "role"
			}
		}
	}
	for _, u := range users {
		if ok(u, "hrops") {
			return u.ID, "hrops"
		}
	}
	return "", ""
}
