package kernel

import (
	"fmt"
	"sort"
	"time"

	"counterfoil/internal/core"
)

// The scheduler holds date timers. A timer exists only as receipts
// (timer.set, timer.fired, timer.cancelled), so a restart rebuilds every
// timer from the chain: nothing is planned only in memory. A timer only
// ever triggers work or a notice; it never decides or approves anything.

// TimerStatus is where a timer stands.
type TimerStatus string

const (
	TimerSet       TimerStatus = "set"
	TimerFired     TimerStatus = "fired"
	TimerCancelled TimerStatus = "cancelled"
)

// Timer is one dated trigger. Due is a calendar date (YYYY-MM-DD) read
// against the demo clock; it fires on the first tick on or after that day.
type Timer struct {
	ID     string      `json:"id"`
	CaseID string      `json:"case_id,omitempty"`
	StepID string      `json:"step_id,omitempty"`
	TaskID string      `json:"task_id,omitempty"`
	Kind   string      `json:"kind"` // step | escalation.* | test
	Due    string      `json:"due"`
	Basis  string      `json:"basis,omitempty"` // how the date was derived
	Status TimerStatus `json:"status"`
}

// today is the date every joiner rule treats as today: the demo clock
// (CFOIL_DEMO_DATE), else today's date in IST. serve refuses to start on
// an invalid CFOIL_DEMO_DATE, so the fallback only covers tests and tools.
func (a *App) today() time.Time {
	t, err := core.DemoToday()
	if err != nil {
		y, m, d := time.Now().UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	}
	return t
}

// Calendar is the working-day calendar (rules/calendar.json).
func (a *App) Calendar() *Calendar { return a.calendar }

// SetTimer plans a timer, or re-plans it when its due date changes. Setting
// a timer that already stands with the same due date is a no-op.
func (a *App) SetTimer(t Timer) error {
	if _, err := parseDate(t.Due); err != nil {
		return fmt.Errorf("timer %s: due date: %w", t.ID, err)
	}
	a.mu.Lock()
	old, ok := a.timers[t.ID]
	a.mu.Unlock()
	if ok && old.Due == t.Due && old.Status != TimerCancelled {
		return nil
	}
	t.Status = TimerSet
	return a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "timer.set", ActorType: "system", ActorID: "scheduler",
		Data: map[string]any{"timer": t, "replanned": ok},
	})
}

// CancelTimer stops a timer that has not fired.
func (a *App) CancelTimer(id, reason string) error {
	a.mu.Lock()
	var t Timer
	live, ok := a.timers[id]
	if ok {
		t = *live // read under the lock; replay changes the live timer
	}
	a.mu.Unlock()
	if !ok || t.Status != TimerSet {
		return nil
	}
	return a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "timer.cancelled", ActorType: "system", ActorID: "scheduler",
		Data: map[string]any{"timer_id": id, "reason": reason},
	})
}

// TimerByID returns a copy of one timer.
func (a *App) TimerByID(id string) (Timer, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.timers[id]
	if !ok {
		return Timer{}, false
	}
	return *t, true
}

// TimersFor lists a case's timers, by due date.
func (a *App) TimersFor(caseID string) []Timer {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []Timer
	for _, t := range a.timers {
		if caseID == "" || t.CaseID == caseID {
			out = append(out, *t)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Due != out[j].Due {
			return out[i].Due < out[j].Due
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// applyTimer folds a timer receipt into state. Called with a.mu held.
func (a *App) applyTimer(r core.Receipt) {
	d := r.Data
	switch r.Action {
	case "timer.set":
		if t, ok := asJSON[Timer](d["timer"]); ok {
			t.Status = TimerSet
			a.timers[t.ID] = &t
		}
	case "timer.fired":
		if t := a.timers[str(d, "timer_id")]; t != nil {
			t.Status = TimerFired
		}
	case "timer.cancelled":
		if t := a.timers[str(d, "timer_id")]; t != nil {
			t.Status = TimerCancelled
		}
	}
}

// fireTimer marks one timer fired, once. It reports whether this call
// fired it.
func (a *App) fireTimer(id string) bool {
	a.timerMu.Lock()
	defer a.timerMu.Unlock()
	t, ok := a.TimerByID(id)
	if !ok || t.Status != TimerSet {
		return false
	}
	err := a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "timer.fired", ActorType: "system", ActorID: "scheduler",
		Data: map[string]any{"timer_id": id, "kind": t.Kind, "due": t.Due},
	})
	return err == nil
}

// runTimers fires every timer due on or before today and hands each to the
// handler for its kind.
func (a *App) runTimers() {
	today := fdate(a.today())
	for _, t := range a.TimersFor("") {
		if t.Status != TimerSet || t.Due > today {
			continue
		}
		if !a.fireTimer(t.ID) {
			continue
		}
		a.onTimer(t)
	}
}

// onTimer is the work a fired timer triggers.
func (a *App) onTimer(t Timer) {
	switch t.Kind {
	case "step":
		a.Evaluate(t.CaseID)
	case "escalation.reminder", "escalation.head", "escalation.board":
		a.escalate(t)
	}
}
