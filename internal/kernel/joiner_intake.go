package kernel

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/intake"
)

// joinerEvent is a receipted HRIS joiner event waiting to be applied to
// its JOIN-<id> case. The queue is rebuilt from hris.event receipts, and an
// event leaves it only on its hris.event.applied receipt, so a restart
// resumes where the last run stopped.
type joinerEvent struct {
	Key, Type, AssociateID, CaseID string
	Data                           map[string]any
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// pendingJoinerEvents lists the joiner events not yet applied, in order.
func (a *App) pendingJoinerEvents() []joinerEvent {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []joinerEvent
	for _, e := range a.joinerQueue {
		if !a.hrisApplied[e.Key] {
			out = append(out, e)
		}
	}
	return out
}

// markApplied receipts that an event's effect on its case is done.
func (a *App) markApplied(ev joinerEvent, outcome string) {
	_ = a.emit(core.Receipt{
		CaseID: ev.CaseID, Action: "hris.event.applied", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"key": ev.Key, "type": ev.Type, "outcome": outcome},
	})
}

// processJoinerEvents applies queued joiner events. One that cannot be
// applied yet (package inactive, HRIS unreachable) stays queued for the
// next tick. Events for one case are applied in order.
func (a *App) processJoinerEvents() {
	blocked := map[string]bool{}
	for _, ev := range a.pendingJoinerEvents() {
		if blocked[ev.CaseID] {
			continue
		}
		if !a.applyJoinerEvent(ev) {
			blocked[ev.CaseID] = true
		}
	}
}

// applyJoinerEvent reports whether the event was applied.
func (a *App) applyJoinerEvent(ev joinerEvent) bool {
	switch ev.Type {
	case intake.JoinerPending:
		if _, ok := a.Case(ev.CaseID); ok {
			a.markApplied(ev, "case already open")
			return true
		}
		if p, ok := a.PackageByName("onboarding"); !ok || !p.Active || a.hrisSrc == nil {
			return false
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		as, err := a.hrisSrc.Get(ctx, ev.AssociateID)
		cancel()
		if err != nil {
			log.Printf("intake: joiner %s: HRIS read failed, will retry: %v", ev.AssociateID, err)
			return false
		}
		doj, _ := ev.Data["doj"].(string)
		if doj == "" {
			doj = fdate(as.DOJ)
		}
		err = a.OpenJoinerCase(JoinerInput{
			CaseID: ev.CaseID, EmployeeID: ev.AssociateID, Name: as.Name, PersonalEmail: as.PersonalEmail,
			ManagerID: as.L1ManagerID, Location: as.Location, DOJ: doj,
			Band: as.Band, L1Unit: as.L1Unit, ContractType: as.ContractType, Source: "hris", HRISKey: ev.Key,
		})
		if errors.Is(err, ErrJoinerRefused) {
			it := core.InDoubtItem{
				ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: ev.CaseID, OwnerRole: "hrops", Open: true,
				Created: time.Now().UTC(), Reason: "joiner case not opened: " + err.Error(),
			}
			_ = a.emit(core.Receipt{CaseID: ev.CaseID, Action: "indoubt.opened", ActorType: "system", ActorID: "intake",
				Data: map[string]any{"item": it, "reason": it.Reason}})
			a.markApplied(ev, "refused: sent to HR Ops")
			return true
		}
		if err != nil {
			log.Printf("intake: joiner %s: case not opened, will retry: %v", ev.AssociateID, err)
			return false
		}
		a.markApplied(ev, "case opened")
		return true
	default:
		// Other joiner events are applied by their own handlers (DOJ change,
		// withdrawal); until one exists the event waits, unapplied.
		return a.applyJoinerChange(ev)
	}
}

// applyJoinerChange applies a change to an open joiner case. An event type
// with no handler yet stays queued, unapplied.
func (a *App) applyJoinerChange(ev joinerEvent) bool {
	switch ev.Type {
	case intake.JoinerDOJChanged:
		return a.applyDOJChange(ev)
	case intake.JoinerWithdrawn:
		return a.applyWithdrawal(ev)
	case intake.SeparationLWDChanged, intake.SeparationRevoked, intake.SeparationTerminated:
		return a.applySeparationChange(ev)
	}
	return false
}

// applyDOJChange (A1): the case takes the new DOJ, its dated steps are
// re-planned, an existing laptop ticket gets an update intent on the same
// ticket (never a second ticket), and a DOJ within the urgent window is
// flagged; whatever is already due then runs at once.
func (a *App) applyDOJChange(ev joinerEvent) bool {
	c, ok := a.Case(ev.CaseID)
	if !ok {
		a.markApplied(ev, "no case for this joiner")
		return true
	}
	newDOJ, _ := ev.Data["new"].(string)
	nd, err := parseDate(newDOJ)
	if err == nil && c.Status != core.CaseOpen && c.Facts["withdrawn"] != true &&
		nd.After(a.today()) && caseStepStatus(c, "enable") == core.StepDone {
		// The case closed with the account enabled; nothing reopens it on
		// a guess. HR Ops decides.
		a.openCaseInDoubt(c.ID, fmt.Sprintf(
			"the date of joining moved to %s after the account was enabled and the case closed: the account is enabled before the joining day; disable it by hand or confirm the date with HR",
			newDOJ))
		a.markApplied(ev, "case closed with the account enabled: sent to HR Ops")
		return true
	}
	if err != nil || c.Status != core.CaseOpen || newDOJ == factStr(c, "joining_date") {
		a.markApplied(ev, "nothing to change")
		return true
	}
	today := a.today()
	facts := map[string]any{"joining_date": newDOJ, "previous_joining_date": factStr(c, "joining_date"),
		"late_joiner": nd.Before(today), "urgent": false}
	urgent := !nd.Before(today) && a.calendar.WorkingDaysBetween(today, nd) <= a.joiners.UrgentWithin
	if urgent {
		facts["urgent"] = true
	}
	workday, why := a.calendar.IsWorkingDay(nd)
	if !workday {
		facts["doj_non_working"] = why
	} else {
		facts["doj_non_working"] = ""
	}
	// The same ticket, updated: one instance per DOJ change. The instance
	// names the change (new DOJ and event key), so a DOJ moved back to a
	// date seen before updates the ticket again, while the same change
	// re-applied after a restart finds its own intent and sends nothing.
	inst := dojChangeInstance(newDOJ, ev.Key)
	ticket := a.committedRef(c.ID, "it_ticket")
	if ticket != "" {
		facts["ticket_update_ticket"] = ticket
		// The readiness check re-reads the ticket through this update's
		// intent from now on: the create's values are superseded.
		facts["current:it_ticket"] = "ticket_update@" + inst
	}
	if err := a.emit(core.Receipt{
		CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"facts": facts, "hris_key": ev.Key, "note": "date of joining changed in the HRIS"},
	}); err != nil {
		return false
	}
	if urgent {
		_ = a.emit(core.Receipt{CaseID: c.ID, Action: "joiner.urgent", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"joining_date": newDOJ, "within_working_days": a.joiners.UrgentWithin,
				"note": "new date of joining is close: due steps run at once"}})
	}
	if !workday {
		it := core.InDoubtItem{
			ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: c.ID, OwnerRole: "hrops", Open: true,
			Created: time.Now().UTC(),
			Reason: fmt.Sprintf("new date of joining %s is not a working day in the %s calendar (%s): confirm the date with HR",
				newDOJ, a.calendar.Name, why),
		}
		_ = a.emit(core.Receipt{CaseID: c.ID, Action: "indoubt.opened", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"item": it, "reason": it.Reason}})
	}
	if ticket != "" {
		if def, ok := a.stepDef(c.ID, "ticket_update@"+inst); ok && def.Effect != nil {
			cc, _ := a.Case(c.ID)
			a.setStep(c.ID, def.ID, core.StepRunning, "agent:dispatcher", false, "", "date of joining changed to "+newDOJ)
			a.runEffect(cc, def)
		}
	}
	// The same Admin row, its Date updated (A1): one instance per DOJ change.
	if a.seatCardRef(c.ID) != "" {
		if def, ok := a.stepDef(c.ID, "seat_card_update@"+inst); ok && def.Effect != nil {
			cc, _ := a.Case(c.ID)
			a.setStep(c.ID, def.ID, core.StepRunning, "agent:dispatcher", false, "", "date of joining changed to "+newDOJ)
			a.runEffect(cc, def)
		}
	}
	if nd.After(today) {
		a.disableEarlyAccount(c.ID, inst, newDOJ)
	}
	a.replanAdminTask(c.ID)
	a.markApplied(ev, "date of joining changed to "+newDOJ)
	a.Evaluate(c.ID) // re-plans the dated steps' timers from the new DOJ
	return true
}

// disableEarlyAccount (A1): the date of joining moved later than today
// after the account was enabled. The account is disabled again through
// the dispatch path (an intent, a read-back, a receipt), and the DOJ-gated
// enable, with the readiness check before it, is re-armed for the new
// date in a new round. An enable whose outcome is not established, or a
// disable that cannot be confirmed, goes to HR Ops, and the enable is then
// not re-armed: the account may still be enabled early.
func (a *App) disableEarlyAccount(caseID, inst, newDOJ string) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	if caseStepStatus(c, "enable") != core.StepDone {
		if a.unsettledIntent(c.ID, "enable") {
			a.openCaseInDoubt(c.ID, fmt.Sprintf(
				"the date of joining moved to %s while the outcome of enabling the account is not established: the account may be enabled before the joining day; check the directory",
				newDOJ))
		}
		return
	}
	def, ok := a.stepDef(c.ID, "account_disable@"+inst)
	if !ok || def.Effect == nil {
		a.openCaseInDoubt(c.ID, fmt.Sprintf(
			"the date of joining moved to %s after the account was enabled, and this package has no step to disable it: the account is enabled before the joining day; disable it by hand",
			newDOJ))
		return
	}
	if caseStepStatus(c, def.ID) != core.StepDone {
		a.setStep(c.ID, def.ID, core.StepRunning, "agent:dispatcher", false, "",
			"date of joining moved to "+newDOJ+" after the account was enabled")
		a.runEffect(c, def)
		c, _ = a.Case(caseID)
	}
	if caseStepStatus(c, def.ID) != core.StepDone {
		a.openCaseInDoubt(c.ID, fmt.Sprintf(
			"the date of joining moved to %s after the account was enabled, and disabling it could not be confirmed: the account may be enabled before the joining day; check the directory and disable it by hand",
			newDOJ))
		return
	}
	round := 1
	if r, err := strconv.Atoi(factStr(c, "round:enable")); err == nil {
		round = r
	}
	if err := a.emit(core.Receipt{
		CaseID: c.ID, Action: "case.updated", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"facts": map[string]any{"round:enable": strconv.Itoa(round + 1), "current:account": def.ID},
			"note": "account disabled again: it is enabled on the new date of joining " + newDOJ},
	}); err != nil {
		return
	}
	for _, id := range []string{"day1_check", "enable"} {
		a.setStep(c.ID, id, core.StepPending, "system:intake", false, "",
			"re-armed: the date of joining moved to "+newDOJ)
	}
}

// openCaseInDoubt opens an HR Ops item on a case, tied to no step.
func (a *App) openCaseInDoubt(caseID, reason string) {
	it := core.InDoubtItem{
		ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: caseID, OwnerRole: "hrops", Open: true,
		Created: time.Now().UTC(), Reason: reason,
	}
	_ = a.emit(core.Receipt{CaseID: caseID, Action: "indoubt.opened", ActorType: "system", ActorID: "intake",
		Data: map[string]any{"item": it, "reason": it.Reason}})
}

func caseStepStatus(c *core.Case, stepID string) core.StepStatus {
	if st := c.Steps[stepID]; st != nil {
		return st.Status
	}
	return ""
}

// dojChangeInstance is the step-instance suffix for one DOJ change.
func dojChangeInstance(newDOJ, eventKey string) string {
	k := eventKey
	if len(k) > 8 {
		k = k[:8]
	}
	return newDOJ + "." + k
}

// committedRef is the target's id for a step's committed effect, or "".
func (a *App) committedRef(caseID, stepID string) string {
	for _, in := range a.ledger.All() {
		if in.CaseID == caseID && in.StepID == stepID && in.State == core.IntentCommitted && in.ExternalRef != "" {
			return in.ExternalRef
		}
	}
	return ""
}

func stepTimerID(caseID, stepID string) string { return "TMR-" + caseID + "-" + stepID }

// dojOffset parses a step's "at": "doj" is the joining day, "doj-N" N
// working days before it.
func dojOffset(at string) (int, bool) {
	if at == "doj" {
		return 0, true
	}
	rest, ok := strings.CutPrefix(at, "doj-")
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(rest)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// dojDue is the date a DOJ-dated step falls due, and how it was derived.
func (a *App) dojDue(doj string, n int) (string, string, error) {
	d, err := parseDate(doj)
	if err != nil {
		return "", "", err
	}
	if n == 0 {
		return doj, "on the date of joining " + doj, nil
	}
	return fdate(a.calendar.SubWorkingDays(d, n)),
		fmt.Sprintf("%d working days before the date of joining %s (%s calendar)", n, doj, a.calendar.Name), nil
}

// planDOJStep makes sure a pending DOJ-dated step has its timer at the
// date the case's DOJ gives, and returns that date. The second value is
// false for steps not dated from the DOJ.
func (a *App) planDOJStep(c *core.Case, def StepDef) (string, bool) {
	n, ok := dojOffset(def.At)
	if !ok {
		return "", false
	}
	due, basis, err := a.dojDue(factStr(c, "joining_date"), n)
	if err != nil {
		return "9999-12-31", true // no usable DOJ: never run on a guess
	}
	_ = a.SetTimer(Timer{ID: stepTimerID(c.ID, def.ID), CaseID: c.ID, StepID: def.ID, Kind: "step", Due: due, Basis: basis})
	return due, true
}
