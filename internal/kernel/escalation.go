package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sort"
	"time"

	"counterfoil/internal/core"
)

// The escalation ladder (spec §5, A and D). When a task is assigned (T):
//
//	T+1 working day  reminder to the owner, with a one-click acknowledgement
//	T+2              the owner and the owner's head (reporting line)
//	T+3              flagged on the HR Ops board; a named person decides
//
// Each rung is a timer, so the ladder survives a restart. The ladder only
// ever notifies and flags: silence never completes, approves or decides
// anything.

// EscalationRules is rules/escalation.json.
type EscalationRules struct {
	ReminderAfter    int    `json:"reminder_after"`     // working days after T
	HeadAfter        int    `json:"head_after"`         // working days after T
	BoardAfter       int    `json:"board_after"`        // working days after T
	HeadFallbackRole string `json:"head_fallback_role"` // when no head is on file
	Note             string `json:"note,omitempty"`
}

// LoadEscalation reads the ladder timings. A missing file gives the spec
// defaults (1, 2, 3 working days; the HR administrator as fallback head).
func LoadEscalation(path string) (*EscalationRules, error) {
	b, err := os.ReadFile(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		b = nil
	case err != nil:
		return nil, err
	}
	return parseEscalation(b, path)
}

// parseEscalation checks ladder timings; nil gives the defaults.
func parseEscalation(b []byte, path string) (*EscalationRules, error) {
	e := &EscalationRules{}
	if b != nil {
		if err := json.Unmarshal(b, e); err != nil {
			return nil, fmt.Errorf("escalation %s: %w", path, err)
		}
	}
	if e.ReminderAfter == 0 && e.HeadAfter == 0 && e.BoardAfter == 0 {
		e.ReminderAfter, e.HeadAfter, e.BoardAfter = 1, 2, 3
	}
	if e.HeadFallbackRole == "" {
		e.HeadFallbackRole = "hradmin"
	}
	if e.ReminderAfter < 1 || e.HeadAfter <= e.ReminderAfter || e.BoardAfter <= e.HeadAfter {
		return nil, fmt.Errorf("escalation %s: want 1 <= reminder_after < head_after < board_after, got %d, %d, %d",
			path, e.ReminderAfter, e.HeadAfter, e.BoardAfter)
	}
	return e, nil
}

// Escalation returns the ladder timings in force.
func (a *App) Escalation() *EscalationRules { return a.ladder() }

var ladderRungs = []string{"reminder", "head", "board"}

func ladderTimerID(taskID, rung string) string { return "ESC-" + taskID + "-" + rung }

// startEscalation plans the ladder for a newly assigned task.
func (a *App) startEscalation(t core.Task) { a.startEscalationFrom(t, a.today()) }

// startEscalationFrom plans (or re-plans) the ladder counted from day T.
func (a *App) startEscalationFrom(t core.Task, today time.Time) {
	esc := a.escFor(t.CaseID) // the ladder the case opened with
	after := map[string]int{"reminder": esc.ReminderAfter, "head": esc.HeadAfter, "board": esc.BoardAfter}
	for _, rung := range ladderRungs {
		n := after[rung]
		_ = a.SetTimer(Timer{
			ID: ladderTimerID(t.ID, rung), CaseID: t.CaseID, StepID: t.StepID, TaskID: t.ID,
			Kind: "escalation." + rung, Due: fdate(a.cal().AddWorkingDays(today, n)),
			Basis: fmt.Sprintf("T+%d working days from %s (%s calendar)", n, fdate(today), a.cal().Name),
		})
	}
}

// stopEscalation cancels the rungs that have not fired.
func (a *App) stopEscalation(taskID, reason string) {
	for _, rung := range ladderRungs {
		_ = a.CancelTimer(ladderTimerID(taskID, rung), reason)
	}
}

// taskOwner is the named person a task belongs to: its user, or else the
// first person (by id) holding its role.
func (a *App) taskOwner(t core.Task) string {
	if t.UserID != "" {
		return t.UserID
	}
	var ids []string
	for _, u := range a.Users() {
		if u.Role == t.Role {
			ids = append(ids, u.ID)
		}
	}
	sort.Strings(ids)
	if len(ids) == 0 {
		return ""
	}
	return ids[0]
}

// headOf returns the head of a person from the reporting line on file (the
// owner's manager, as a signed-in person when there is one), else the first
// person holding the configured fallback role. The second value says which.
func (a *App) headOf(userID string) (string, string) {
	if u, ok := a.User(userID); ok && u.EmpID != "" {
		if e, ok := a.Employee(u.EmpID); ok && e.ManagerID != "" {
			for _, m := range a.Users() {
				if m.EmpID == e.ManagerID {
					return m.ID, "reporting line"
				}
			}
			return e.ManagerID, "reporting line (no sign-in on file)"
		}
	}
	return a.taskOwner(core.Task{Role: a.ladder().HeadFallbackRole}), "no head on file: fallback role " + a.ladder().HeadFallbackRole
}

// escalate runs one fired rung. A task that is closed or acknowledged has
// nothing left to escalate.
func (a *App) escalate(tm Timer) {
	t, ok := a.taskByID(tm.TaskID)
	if !ok || !t.Open || a.taskAcknowledged(t.ID) {
		return
	}
	owner := a.taskOwner(*t)
	rung := tm.Kind[len("escalation."):]
	data := map[string]any{"task_id": t.ID, "rung": rung, "due": tm.Due, "basis": tm.Basis}
	switch rung {
	case "reminder":
		data["to"] = []string{owner}
		data["acknowledge"] = "/tasks/" + t.ID + "/ack"
		data["note"] = "reminder: " + t.Title
	case "head":
		head, src := a.headOf(owner)
		data["to"] = []string{owner, head}
		data["head_source"] = src
		data["note"] = "not acknowledged: escalated to the owner and the owner's head"
	case "board":
		data["to"] = []string{"role:hrops"}
		data["note"] = "flagged on the HR Ops board; a named person decides"
	default:
		return
	}
	if err := a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "escalation." + rung, ActorType: "system", ActorID: "escalation",
		Data: data,
	}); err != nil || rung != "board" {
		return
	}
	// The board item is a decision for a named person. Resolving it records
	// what they decided; it never completes the task by itself.
	it := core.InDoubtItem{
		ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: t.CaseID, OwnerRole: "hrops", Open: true,
		Created: time.Now().UTC(),
		Reason: fmt.Sprintf("task %s (%s) owned by %s has had no acknowledgement for %d working days; decide who acts",
			t.ID, t.Title, a.userName(owner), a.escFor(t.CaseID).BoardAfter),
	}
	_ = a.emit(core.Receipt{
		CaseID: t.CaseID, Action: "indoubt.opened", ActorType: "system", ActorID: "escalation",
		Data: map[string]any{"item": it, "reason": it.Reason, "task_id": t.ID},
	})
}

// AcknowledgeTask is the one-click acknowledgement: the owner has seen the
// task. It stops the ladder; it does not complete the task.
func (a *App) AcknowledgeTask(taskID, userID string) error {
	t, ok := a.taskByID(taskID)
	if !ok || !t.Open {
		return fmt.Errorf("no open task %s", taskID)
	}
	if err := a.mayActOnTask(*t, userID); err != nil {
		return err
	}
	if err := a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "task.acknowledged", ActorType: "human", ActorID: userID,
		Data: map[string]any{"task_id": t.ID},
	}); err != nil {
		return err
	}
	a.stopEscalation(t.ID, "acknowledged by "+userID)
	return nil
}

// mayActOnTask applies the task ownership rule: the task's own person, or
// its role when it has no person.
func (a *App) mayActOnTask(t core.Task, userID string) error {
	u, _ := a.User(userID)
	if t.UserID != "" && t.UserID != userID {
		return fmt.Errorf("this task belongs to %s", a.userName(t.UserID))
	}
	if t.UserID == "" && u.Role != t.Role {
		return fmt.Errorf("this task belongs to the %s role", t.Role)
	}
	return nil
}

func (a *App) taskAcknowledged(taskID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.acked[taskID]
}
