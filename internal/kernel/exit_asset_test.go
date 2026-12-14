package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

func (e *exitEnv) task(t *testing.T, stepID string) *core.Task {
	t.Helper()
	for _, role := range []string{"leaver", "it", "manager", "admin", "hrops", "payroll"} {
		for _, tk := range e.a.TasksFor(role, "") {
			if tk.CaseID == e.caseID && tk.StepID == stepID {
				return tk
			}
		}
	}
	for _, uid := range []string{"riya", "arjun", "kavita"} {
		for _, tk := range e.a.TasksFor("", uid) {
			if tk.CaseID == e.caseID && tk.StepID == stepID {
				return tk
			}
		}
	}
	return nil
}

func (e *exitEnv) obligation(id string) *core.Obligation {
	for _, ob := range e.a.ObligationsFor(e.caseID) {
		if ob.ID == id {
			return ob
		}
	}
	return nil
}

// toFF takes the case through the access cut-off and the read-back, so
// the settlement is computed and staged.
func (e *exitEnv) toFF(t *testing.T) {
	t.Helper()
	e.waitStep(t, "revoke_card", core.StepDone)
	adminEdits(t, e.srv, e.revokeRow(t)["id"].(string), map[string]any{"status": "Done"})
	e.handover(t)
	e.at(t, e.lwd, "18:00")
	e.a.Tick()
	e.waitStep(t, "revoke_sessions", core.StepDone)
	e.at(t, "2026-12-21", "09:00")
	e.a.Tick()
	e.waitStep(t, "clearance", core.StepDone)
	e.waitStep(t, "ff_stage", core.StepDone)
}

// 6.2: the laptop return is two events, each a person's: the employee
// declares it returned, IT acknowledges it. The asset clock closes on
// IT's acknowledgement only, never on the declaration.
func TestAssetReturnTwoEvents(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "asset_ticket", core.StepDone)
	ob := e.obligation("OB-" + e.caseID + "-asset")
	if ob == nil || ob.DueDate != "2026-12-18" || ob.Status == core.ClockClosed {
		t.Fatalf("asset clock = %+v", ob)
	}
	decl, ack := e.task(t, "asset_declare"), e.task(t, "asset_ack")
	if decl == nil || decl.UserID != "riya" || ack == nil || ack.Role != "it" || ack.UserID != "" {
		t.Fatalf("tasks: declare %+v, ack %+v", decl, ack)
	}
	if err := e.a.CompleteTask(ack.ID, "riya", ""); err == nil {
		t.Fatal("the leaver acknowledged IT's task")
	}
	if err := e.a.CompleteTask(decl.ID, "riya", "left it at the IT desk"); err != nil {
		t.Fatal(err)
	}
	if n := receiptCount(t, e.a, "asset.declared"); n != 1 {
		t.Fatalf("asset.declared receipts = %d", n)
	}
	if ob := e.obligation("OB-" + e.caseID + "-asset"); ob.Status == core.ClockClosed {
		t.Fatal("the declaration closed the asset clock")
	}
	if err := e.a.CompleteTask(ack.ID, "imran", "laptop received"); err != nil {
		t.Fatal(err)
	}
	if ob := e.obligation("OB-" + e.caseID + "-asset"); ob.Status != core.ClockClosed {
		t.Fatalf("asset clock after IT's acknowledgement = %s", ob.Status)
	}
	if s := e.step("asset_ack"); s != core.StepDone {
		t.Fatalf("asset_ack = %s", s)
	}
}

// D2, D12: IT has not acknowledged the laptop and the employee has not
// declared it. F&F proceeds (computed and staged); the asset obligation
// escalates on its own ladder, counted from the day it falls due.
func TestD2D12FFDoesNotWaitForLaptop(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "asset_ticket", core.StepDone)
	ack := e.task(t, "asset_ack")
	if ack == nil {
		t.Fatal("no IT task")
	}
	if tm, ok := e.a.TimerByID(ladderTimerID(ack.ID, "reminder")); !ok || tm.Due != "2026-12-21" {
		t.Fatalf("reminder timer = %+v, %v; want due 2026-12-21 (LWD + 1 working day)", tm, ok)
	}
	e.toFF(t)
	if s := e.step("ff_compute"); s != core.StepDone {
		t.Fatalf("ff_compute = %s while the laptop is out", s)
	}
	if s := e.step("asset_ack"); s != core.StepWaiting {
		t.Fatalf("asset_ack = %s, want waiting", s)
	}
	if n := receiptCount(t, e.a, "escalation.reminder"); n < 1 {
		t.Fatal("the asset obligation did not escalate on 21 Dec")
	}
	if ob := e.obligation("OB-" + e.caseID + "-asset"); ob.Status == core.ClockClosed {
		t.Fatal("asset clock closed without IT")
	}
}
