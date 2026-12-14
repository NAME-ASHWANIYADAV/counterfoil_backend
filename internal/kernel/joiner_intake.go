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

// applyJoinerChange is extended by later tasks; for now nothing applies.
func (a *App) applyJoinerChange(ev joinerEvent) bool { return false }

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
