package kernel

import (
	"fmt"
	"sort"

	"counterfoil/internal/core"
)

// ChangeManager records a new manager for an employee (G3), the way the
// HRIS's reporting line would change it. Work created from now on is
// owned from the new line. Open manager tasks on the employee's open cases
// move to a checked successor (holds the role, access on, never the case's
// subject); a manager decision moves only to a new manager who may take it
// (mayTakeDecision), else it stays and HR Ops gets an item. Each move has
// a receipt. It runs under workMu, as a decision is recorded, so no
// decision is decided by its old approver while it moves.
func (a *App) ChangeManager(by, empID, managerEmpID string) error {
	u, ok := a.User(by)
	if !ok || (u.Role != "hrops" && u.Role != "hradmin") {
		return fmt.Errorf("REFUSED: only HR Ops or HR Admin change a reporting line")
	}
	if u.EmpID != "" && u.EmpID == empID {
		return fmt.Errorf("REFUSED: no one changes their own reporting line")
	}
	emp, ok := a.Employee(empID)
	if !ok {
		return fmt.Errorf("unknown employee %s", empID)
	}
	if managerEmpID == "" || managerEmpID == empID {
		return fmt.Errorf("REFUSED: an employee cannot be their own manager")
	}
	a.workMu.Lock()
	defer a.workMu.Unlock()
	if err := a.emit(core.Receipt{Action: "employee.manager.changed", ActorType: "human", ActorID: by,
		Data: map[string]any{"employee_id": empID, "from": emp.ManagerID, "to": managerEmpID}}); err != nil {
		return err
	}
	emp, _ = a.Employee(empID)
	mrdef := ReservedDef{ApproverRole: "manager"}
	newManager := a.resolveApprover(emp, mrdef)
	why := fmt.Sprintf("%s's manager changed to %s (reporting line)", emp.Name, managerEmpID)
	a.mu.Lock()
	var tasks []core.Task
	var aps []core.Approval
	for _, t := range a.tasks {
		if c := a.cases[t.CaseID]; c != nil && c.EmployeeID == empID && c.Status == core.CaseOpen && t.Open && t.Role == "manager" {
			tasks = append(tasks, *t)
		}
	}
	for _, ap := range a.approvals {
		if c := a.cases[ap.CaseID]; c != nil && c.EmployeeID == empID && c.Status == core.CaseOpen && ap.Status == core.ApprovalOpen {
			aps = append(aps, *ap)
		}
	}
	a.mu.Unlock()
	sort.Slice(tasks, func(i, j int) bool { return tasks[i].ID < tasks[j].ID })
	sort.Slice(aps, func(i, j int) bool { return aps[i].ID < aps[j].ID })
	for _, t := range tasks {
		to, _ := a.taskSuccessor(empID, "", t.Role, empID)
		if to == t.UserID {
			continue
		}
		if to == "" {
			a.openCaseInDoubt(t.CaseID, fmt.Sprintf(
				"task %s (%s): %s, and no one qualifies to take it (the manager role in the new line or HR Ops, access on, not the case's subject): it was not reassigned; HR Ops decides",
				t.ID, t.StepID, why))
			continue
		}
		_ = a.emit(core.Receipt{CaseID: t.CaseID, StepID: t.StepID, Action: "task.reassigned", ActorType: "system",
			ActorID: "kernel", Data: map[string]any{"task_id": t.ID, "from": t.UserID, "to": to, "why": why}})
	}
	for _, ap := range aps {
		rdef, _ := a.ReservedByID(ap.ReservedID)
		if rdef.ApproverRole != "manager" || ap.ApproverID == newManager {
			continue // only a manager's decision follows the reporting line
		}
		nu, ok := a.User(newManager)
		if !ok || !a.mayTakeDecision(ap.CaseID, nu, rdef) {
			a.openCaseInDoubt(ap.CaseID, fmt.Sprintf(
				"approval %s (%s): %s, and the new line has no manager who may take it (the manager role, access on, not the case's subject, opener or an earlier decider): it stays with %s; HR Ops decides",
				ap.ID, ap.ReservedID, why, a.userName(ap.ApproverID)))
			continue
		}
		_ = a.emit(core.Receipt{CaseID: ap.CaseID, StepID: ap.StepID, Action: "approval.reassigned", ActorType: "system",
			ActorID: "kernel", Data: map[string]any{"approval_id": ap.ID, "from": ap.ApproverID, "to": newManager, "why": why}})
	}
	return nil
}
