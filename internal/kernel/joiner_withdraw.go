package kernel

import (
	"fmt"
	"strings"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/intake"
)

// withdrawnInstance is the instance suffix of the compensation steps: a
// case is withdrawn once.
const withdrawnInstance = "@withdrawn"

// applyWithdrawal (A2): the candidate withdrew. Every step not yet done
// stops (its timer and task too), and each effect that already landed is
// compensated by its own step: an intent, a read-back and a receipt each.
// The package names the compensations (trigger joiner.withdrawn); each
// compensates the step it depends on. An effect whose outcome is not
// established goes to HR Ops: it is never compensated on a guess.
func (a *App) applyWithdrawal(ev joinerEvent) bool {
	c, ok := a.Case(ev.CaseID)
	if !ok {
		a.markApplied(ev, "no case for this joiner")
		return true
	}
	if c.Status != core.CaseOpen {
		a.markApplied(ev, "case not open")
		return true
	}
	if c.Facts["withdrawn"] != true {
		facts := map[string]any{"withdrawn": true, "withdrawn_on": fdate(a.today())}
		if t := a.committedRef(c.ID, "it_ticket"); t != "" {
			facts["withdraw_ticket"] = t
		}
		if err := a.emit(core.Receipt{
			CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"facts": facts, "hris_key": ev.Key, "note": "the candidate withdrew (HRIS)"},
		}); err != nil {
			return false
		}
		a.stopJoinerWork(c.ID, "the candidate withdrew")
	}
	for _, def := range a.StepDefs(c) {
		if def.Trigger != intake.JoinerWithdrawn || def.Effect == nil || len(def.DependsOn) == 0 {
			continue
		}
		from := def.DependsOn[0]
		if a.committedRef(c.ID, from) == "" {
			if a.unsettledIntent(c.ID, from) {
				it := core.InDoubtItem{
					ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: c.ID, OwnerRole: "hrops", Open: true,
					Created: time.Now().UTC(),
					Reason:  fmt.Sprintf("the candidate withdrew while the outcome of %s is not established: check the target and undo it by hand if it landed", from),
				}
				_ = a.emit(core.Receipt{CaseID: c.ID, Action: "indoubt.opened", ActorType: "system", ActorID: "intake",
					Data: map[string]any{"item": it, "reason": it.Reason}})
			}
			continue
		}
		inst, ok := a.stepDef(c.ID, def.ID+withdrawnInstance)
		if !ok {
			continue
		}
		cc, _ := a.Case(c.ID)
		if st := cc.Steps[inst.ID]; st != nil && st.Status == core.StepDone {
			continue
		}
		a.setStep(c.ID, inst.ID, core.StepRunning, "agent:dispatcher", false, "", "compensating "+from+": the candidate withdrew")
		a.runEffect(cc, inst)
	}
	a.markApplied(ev, "candidate withdrew")
	a.closeIfWithdrawn(c.ID)
	return true
}

// unsettledIntent reports whether a step has an intent still PENDING or
// IN DOUBT.
func (a *App) unsettledIntent(caseID, stepID string) bool {
	for _, in := range a.ledger.All() {
		if in.CaseID == caseID && in.StepID == stepID && (in.State == core.IntentPending || in.State == core.IntentInDoubt || in.State == core.IntentRetry) {
			return true
		}
	}
	return false
}

// stopJoinerWork skips every step that has not finished, cancels its timer
// and closes its open tasks (stopping their escalation).
func (a *App) stopJoinerWork(caseID, why string) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	for _, def := range a.StepDefs(c) {
		if def.Trigger != "" {
			continue
		}
		_ = a.CancelTimer(stepTimerID(caseID, def.ID), why)
		st := c.Steps[def.ID]
		if st == nil {
			continue
		}
		switch st.Status {
		case core.StepPending, core.StepWaiting, core.StepRunning:
			a.setStep(caseID, def.ID, core.StepSkipped, "system:intake", false, "", why)
		}
	}
	for _, t := range a.openTasksFor(caseID) {
		_ = a.emit(core.Receipt{
			CaseID: caseID, StepID: t.StepID, Action: "task.done", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"task_id": t.ID, "skipped": true, "note": why},
		})
		a.stopEscalation(t.ID, why)
	}
}

func (a *App) openTasksFor(caseID string) []core.Task {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []core.Task
	for _, t := range a.tasks {
		if t.Open && t.CaseID == caseID {
			out = append(out, *t)
		}
	}
	return out
}

// closeIfWithdrawn closes a withdrawn case once every compensation it
// started is done (or a person cancelled it).
func (a *App) closeIfWithdrawn(caseID string) {
	c, ok := a.Case(caseID)
	if !ok || c.Status != core.CaseOpen || c.Facts["withdrawn"] != true {
		return
	}
	done := 0
	for id, st := range c.Steps {
		if !strings.HasSuffix(id, withdrawnInstance) {
			continue
		}
		if st.Status != core.StepDone && st.Status != core.StepSkipped {
			return
		}
		if st.Status == core.StepDone {
			done++
		}
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: "close", Action: "case.closed", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"statement": fmt.Sprintf("candidate withdrew: %d compensation(s) confirmed by read-back", done),
			"retention": "joiner-records (policy)"}})
}

// oldAccount (A11) returns the status of a directory account already held
// for this employee id under the joiner's work address (a rehire), or "".
// An unreadable directory returns "": the create itself then refuses a
// taken address and goes to a person.
func (a *App) oldAccount(emp core.Employee) string {
	if a.cfg.MocksURL == "" || emp.Email == "" {
		return ""
	}
	rec, found, err := a.LiveDirectoryLookup(emp.Email)
	if err != nil || !found || str(rec, "employee_id") != emp.ID {
		return ""
	}
	return firstNonEmpty(str(rec, "status"), "unknown")
}
