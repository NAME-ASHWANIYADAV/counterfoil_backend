package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// D11: a leaver's manager task goes to someone holding the manager role.
// Here the leaver's own manager signs in as HR Admin, so the task goes to
// HR Ops (who decides), never to a person without the role.
func TestD11ManagerTaskNeedsManagerRole(t *testing.T) {
	e := newUsersEnv(t, `{"id": "neha", "name": "Neha Kapoor", "role": "hradmin", "title": "Director", "pin": "9911", "emp_id": "EMP-0100"}`)
	id, err := e.a.StartResignation(exitEmp, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	e.caseID = id
	e.lwd = "2026-12-31"
	e.waitStep(t, "accept", core.StepWaiting)
	e.accept(t)
	e.waitStep(t, "handover", core.StepWaiting)
	tk := e.task(t, "handover")
	if tk == nil || tk.UserID != "arjun" {
		t.Fatalf("handover = %+v", tk)
	}
	e.leave(t, "EXIT-ARJUN", "EMP-0870")
	got, _ := e.a.taskByID(tk.ID)
	if got.UserID == "neha" || got.UserID == "arjun" {
		t.Fatalf("handover task held by %q after Arjun's access went off", got.UserID)
	}
	if u, _ := e.a.User(got.UserID); u.Role != "manager" && u.Role != "hrops" {
		t.Fatalf("handover task went to %q (%s)", got.UserID, u.Role)
	}
}

// D11: once a person's access is off, new work is never routed to them:
// a later resignation of their report goes to the next manager in line.
func TestD11NoNewWorkForALeaverWhoseAccessIsOff(t *testing.T) {
	e := newUsersEnv(t, `{"id": "neha", "name": "Neha Kapoor", "role": "manager", "title": "Director", "pin": "9911", "emp_id": "EMP-0100"}`)
	e.leave(t, "EXIT-ARJUN", "EMP-0870")
	id, err := e.a.StartResignation(exitEmp, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	var ap *core.Approval
	waitFor(t, "RSV-1", func() bool { ap = approvalOn(e.a, id); return ap != nil })
	if ap.ApproverID != "neha" {
		t.Fatalf("RSV-1 approver = %q, want neha (Arjun's access is off)", ap.ApproverID)
	}
}

// D11: with the only payroll holder's access off, a new RSV-6 has no
// approver: HR Ops gets an item instead of a decision nobody can take.
func TestD11NoQualifiedApproverGoesToHROps(t *testing.T) {
	e := newUsersEnv(t)
	e.leave(t, "EXIT-KAVITA", "EMP-0412")
	c := openTestCase(t, e.a, "EXIT-RIYA", "exits", exitEmp)
	def, _ := e.a.stepDef(c.ID, "ff_approve")
	e.a.createApproval(c, def)
	for _, ap := range e.a.ApprovalsFor("kavita") {
		if ap.CaseID == c.ID {
			t.Fatal("RSV-6 went to a payroll approver whose access is off")
		}
	}
	if !e.hropsItemOn(c.ID, "no one") {
		t.Fatal("no HR Ops item for a decision with no qualified approver")
	}
}

// D11: the HR Ops fallback is checked like any successor: never the
// leaver, the task case's subject, or someone whose access is off. With
// no one left, the task stays put and HR Ops gets an item.
func TestD11HROpsFallbackIsChecked(t *testing.T) {
	e := newUsersEnv(t)
	c := openTestCase(t, e.a, "EXIT-RIYA", "exits", exitEmp)
	tk := core.Task{ID: "TK-9001", CaseID: c.ID, StepID: "handover", Role: "manager", UserID: "dev", Open: true}
	if err := e.a.emit(core.Receipt{CaseID: c.ID, StepID: "handover", Action: "task.created", ActorType: "system",
		Data: map[string]any{"task": tk}}); err != nil {
		t.Fatal(err)
	}
	// Dev (the only HR Ops user, EMP-0533) leaves.
	e.leave(t, "EXIT-DEV", "EMP-0533")
	got, _ := e.a.taskByID(tk.ID)
	if got.UserID != "dev" {
		t.Fatalf("task moved to %q; no one qualified", got.UserID)
	}
	if !e.hropsItemOn(c.ID, "no one qualifies") {
		t.Fatal("no HR Ops item for the task no one could take")
	}
	if to, _ := e.a.leaverSuccessor("EMP-0870", "arjun", "it", "EMP-0533"); to != "" && to == "dev" {
		t.Fatal("a task went to its own case's subject")
	}
}
