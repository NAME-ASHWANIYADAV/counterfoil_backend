package kernel

import (
	"fmt"

	"counterfoil/internal/core"
)

// ChangeManager records a new manager for an employee (G3), the way the
// HRIS's reporting line would change it. Work created from now on is
// owned from the new line; open manager tasks and manager decisions on
// the employee's open cases move to the new manager, each with a receipt.
func (a *App) ChangeManager(by, empID, managerEmpID string) error {
	u, ok := a.User(by)
	if !ok || (u.Role != "hrops" && u.Role != "hradmin") {
		return fmt.Errorf("REFUSED: only HR Ops or HR Admin change a reporting line")
	}
	emp, ok := a.Employee(empID)
	if !ok {
		return fmt.Errorf("unknown employee %s", empID)
	}
	if managerEmpID == "" || managerEmpID == empID {
		return fmt.Errorf("REFUSED: an employee cannot be their own manager")
	}
	if err := a.emit(core.Receipt{Action: "employee.manager.changed", ActorType: "human", ActorID: by,
		Data: map[string]any{"employee_id": empID, "from": emp.ManagerID, "to": managerEmpID}}); err != nil {
		return err
	}
	emp, _ = a.Employee(empID)
	to := a.resolveApprover(emp, ReservedDef{ApproverRole: "manager"})
	if to == "" {
		to = a.taskOwner(core.Task{Role: "hrops"})
	}
	why := fmt.Sprintf("%s's manager changed to %s (reporting line)", emp.Name, managerEmpID)
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.mu.Lock()
	var tasks []core.Task
	var aps []core.Approval
	for _, t := range a.tasks {
		if c := a.cases[t.CaseID]; c != nil && c.EmployeeID == empID && c.Status == core.CaseOpen && t.Open && t.Role == "manager" && t.UserID != to {
			tasks = append(tasks, *t)
		}
	}
	for _, ap := range a.approvals {
		if c := a.cases[ap.CaseID]; c != nil && c.EmployeeID == empID && ap.Status == core.ApprovalOpen && ap.ApproverID != to {
			aps = append(aps, *ap)
		}
	}
	a.mu.Unlock()
	for _, t := range tasks {
		_ = a.emit(core.Receipt{CaseID: t.CaseID, StepID: t.StepID, Action: "task.reassigned", ActorType: "system",
			ActorID: "kernel", Data: map[string]any{"task_id": t.ID, "from": t.UserID, "to": to, "why": why}})
	}
	for _, ap := range aps {
		r, _ := a.ReservedByID(ap.ReservedID)
		if nu, ok := a.User(to); r.ApproverRole != "manager" || !ok || nu.Role != "manager" {
			continue // a manager's decision moves only to a manager
		}
		_ = a.emit(core.Receipt{CaseID: ap.CaseID, StepID: ap.StepID, Action: "approval.reassigned", ActorType: "system",
			ActorID: "kernel", Data: map[string]any{"approval_id": ap.ID, "from": ap.ApproverID, "to": to, "why": why}})
	}
	return nil
}
