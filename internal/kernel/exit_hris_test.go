package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/intake"
)

// hrisEvent ingests one separation event for the case's person and lets
// the tick apply it.
func (e *exitEnv) hrisEvent(t *testing.T, typ, value string, data map[string]any) {
	t.Helper()
	ev := intake.Event{Key: intake.EventKey(typ, exitEmp, value), Type: typ, AssociateID: exitEmp, Data: data}
	if err := e.a.IngestEvent(ev); err != nil {
		t.Fatal(err)
	}
	e.a.Tick()
}

func (e *exitEnv) directory(t *testing.T) map[string]any {
	t.Helper()
	emp, _ := e.a.Employee(exitEmp)
	rec, err := e.a.mockGet("/directory/users/" + emp.Email)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// D9: a termination takes access off at once, not at 18:00 on the LWD.
func TestD9TerminationAccessOffAtOnce(t *testing.T) {
	e := newExitEnv(t, "2026-12-31")
	e.at(t, "2026-12-16", "11:00")
	e.hrisEvent(t, intake.SeparationTerminated, "2026-12-16", map[string]any{"exit": "2026-12-16"})
	e.waitStep(t, "disable", core.StepDone)
	e.waitStep(t, "revoke_sessions", core.StepDone)
	if rec := e.directory(t); rec["status"] != "disabled" || rec["sessions"] != "revoked" {
		t.Fatalf("directory = %v", rec)
	}
	c, _ := e.a.Case(e.caseID)
	if !terminated(c) || exitDate(c) != "2026-12-16" {
		t.Fatalf("case facts = %v", c.Facts)
	}
}

// D7: the LWD moves later before access is off: access-off, the Revoke
// row and the open clocks are re-timed to the new date.
func TestD7LWDChangeRetimesAccess(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "revoke_card", core.StepDone)
	oldDue := e.obligation("OB-" + e.caseID + "-wages").DueDate
	e.hrisEvent(t, intake.SeparationLWDChanged, "2026-12-24", map[string]any{"old": "2026-12-18", "new": "2026-12-24"})
	c, _ := e.a.Case(e.caseID)
	if c.BoundLWD != "2026-12-24" {
		t.Fatalf("bound LWD = %q", c.BoundLWD)
	}
	if tm, _ := e.a.TimerByID(stepTimerID(e.caseID, "disable")); tm.Due != "2026-12-24" {
		t.Fatalf("disable timer due %q, want 2026-12-24", tm.Due)
	}
	if ob := e.obligation("OB-" + e.caseID + "-wages"); ob.DueDate == oldDue || ob.DueDate <= "2026-12-24" {
		t.Fatalf("wages clock due %q (was %q)", ob.DueDate, oldDue)
	}
	if row := e.revokeRow(t); row["date"] != "2026-12-24" || row["request"] != "Changed" {
		t.Fatalf("Revoke row = %v", row)
	}
	e.at(t, "2026-12-18", "18:30")
	e.a.Tick()
	if s := e.step("disable"); s != core.StepPending {
		t.Fatalf("disable on the old LWD = %s, want pending", s)
	}
}

// D7: an extension after the account was disabled: Counterfoil never
// re-enables it; re-enabling needs HR approval, so HR Ops gets the item.
func TestD7ExtensionAfterDisableNeedsHR(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.at(t, "2026-12-18", "18:00")
	e.a.Tick()
	e.waitStep(t, "revoke_sessions", core.StepDone)
	e.hrisEvent(t, intake.SeparationLWDChanged, "2026-12-31", map[string]any{"old": "2026-12-18", "new": "2026-12-31"})
	if rec := e.directory(t); rec["status"] != "disabled" {
		t.Fatalf("directory = %v; the account was re-enabled", rec)
	}
	found := false
	for _, it := range e.a.InDoubt(true) {
		if it.CaseID == e.caseID && it.OwnerRole == "hrops" && strings.Contains(it.Reason, "HR approval") {
			found = true
		}
	}
	if !found {
		t.Fatal("no HR Ops item for re-enabling a disabled account")
	}
}

// D8: the resignation is revoked before the LWD: everything is cancelled
// (approvals, tasks, timers, clocks, the Revoke row and the laptop ticket)
// and the account is untouched.
func TestD8RevokedBeforeLWDCancelsEverything(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "revoke_card", core.StepDone)
	e.waitStep(t, "asset_ticket", core.StepDone)
	ticket := e.a.committedRef(e.caseID, "asset_ticket")
	e.hrisEvent(t, intake.SeparationRevoked, "2026-12-16", map[string]any{"separation_approved": "2026-12-16"})
	c, _ := e.a.Case(e.caseID)
	if c.Status != core.CaseClosed {
		t.Fatalf("case status = %s, want closed", c.Status)
	}
	if rec := e.directory(t); rec["status"] != "active" {
		t.Fatalf("directory = %v; the account was touched", rec)
	}
	if row := e.revokeRow(t); row["request"] != "Cancelled" {
		t.Fatalf("Revoke row = %v, want Request Cancelled (never deleted)", row)
	}
	if tk := mockRecords(t, e.srv, "itsm/tickets", ""); len(tk) == 0 {
		t.Fatal("no tickets")
	} else {
		for _, r := range tk {
			if r["id"] == ticket && r["status"] != "closed" {
				t.Fatalf("laptop ticket = %v", r)
			}
		}
	}
	for _, role := range []string{"leaver", "manager", "it", "admin"} {
		for _, tk := range e.a.TasksFor(role, "") {
			if tk.CaseID == e.caseID {
				t.Fatalf("open task left: %+v", tk)
			}
		}
	}
	for _, tk := range append(e.a.TasksFor("", "riya"), e.a.TasksFor("", "arjun")...) {
		if tk.CaseID == e.caseID {
			t.Fatalf("open task left: %+v", tk)
		}
	}
	for _, ob := range e.a.ObligationsFor(e.caseID) {
		if ob.Status != core.ClockClosed {
			t.Fatalf("clock left open: %+v", ob)
		}
	}
	for _, tm := range e.a.TimersFor(e.caseID) {
		if tm.Status == TimerSet {
			t.Fatalf("timer left set: %+v", tm)
		}
	}
	if s := e.step("disable"); s == core.StepDone {
		t.Fatal("disable ran")
	}
}

// D11: a leaver who approves or owns work on other cases: once their
// access is off, it is reassigned to their manager, with receipts; with
// no manager signed in, to HR Ops, saying so.
func TestD11LeaverWorkReassigned(t *testing.T) {
	e := newUsersEnv(t, `{"id": "neha", "name": "Neha Kapoor", "role": "manager", "title": "Director", "pin": "9911", "emp_id": "EMP-0100"}`)
	// Riya's resignation waits for Arjun (RSV-1); then Arjun leaves.
	riyaCase, err := e.a.StartResignation(exitEmp, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "RSV-1 for Arjun", func() bool { return len(e.a.ApprovalsFor("arjun")) == 1 })
	ap := e.a.ApprovalsFor("arjun")[0]
	arjun := openTestCase(t, e.a, "EXIT-ARJUN", "exits", "EMP-0870")
	dis, _ := e.a.stepDef(arjun.ID, "disable")
	e.a.runEffect(arjun, dis)
	e.a.Tick()
	got, _ := e.a.Approval(ap.ID)
	if got.ApproverID != "neha" {
		t.Fatalf("approval %s approver = %q, want neha (Arjun's manager)", ap.ID, got.ApproverID)
	}
	if n := receiptCount(t, e.a, "approval.reassigned"); n != 1 {
		t.Fatalf("approval.reassigned receipts = %d", n)
	}
	e.a.Tick()
	if n := receiptCount(t, e.a, "approval.reassigned"); n != 1 {
		t.Fatalf("reassigned again on the next tick: %d", n)
	}
	if err := e.a.DecideApproval(ap.ID, "neha", "9911", true, nil, "ok"); err != nil {
		t.Fatalf("the new approver cannot decide: %v", err)
	}
	_ = riyaCase
}

// newUsersEnv is an app over the mock server whose users file adds extra
// (synthetic) users to rules/users.json.
func newUsersEnv(t *testing.T, extra ...string) *exitEnv {
	t.Helper()
	dir := t.TempDir()
	users, err := os.ReadFile(filepath.Join("..", "..", "rules", "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	us := string(users)
	for _, x := range extra {
		us = strings.Replace(us, "[", "[\n  "+x+",", 1)
	}
	writeFile(t, filepath.Join(dir, "users.json"), us)
	e := &exitEnv{clock: &testClock{}}
	e.at(t, "2026-12-16", "10:00")
	e.a, e.srv = newTestApp(t, func(c *Config) { c.Now = e.clock.Now; c.UsersPath = filepath.Join(dir, "users.json") })
	return e
}

// leave takes a person's access off on an exit case of their own and lets
// the tick reassign what they hold.
func (e *exitEnv) leave(t *testing.T, caseID, empID string) {
	t.Helper()
	c := openTestCase(t, e.a, caseID, "exits", empID)
	e.a.setStep(c.ID, "disable", core.StepDone, "agent:dispatcher", false, core.EvAttributed, "access off (test)")
	e.a.Tick()
}

// rsv6For gives Riya's case an open RSV-6 approval held by userID.
func (e *exitEnv) rsv6For(t *testing.T, userID string) (*core.Case, *core.Approval) {
	t.Helper()
	c := openTestCase(t, e.a, "EXIT-RIYA", "exits", exitEmp)
	def, _ := e.a.stepDef(c.ID, "ff_approve")
	e.a.createApproval(c, def)
	e.a.mu.Lock()
	var id string
	for _, ap := range e.a.approvals {
		if ap.CaseID == c.ID {
			id = ap.ID
		}
	}
	e.a.mu.Unlock()
	if err := e.a.emit(core.Receipt{CaseID: c.ID, Action: "approval.reassigned", ActorType: "system",
		Data: map[string]any{"approval_id": id, "to": userID}}); err != nil {
		t.Fatal(err)
	}
	ap, ok := e.a.Approval(id)
	if !ok || ap.ApproverID != userID {
		t.Fatalf("no RSV-6 approval for %s", userID)
	}
	return c, ap
}

func (e *exitEnv) hropsItemOn(caseID, contains string) bool {
	for _, it := range e.a.InDoubt(true) {
		if it.CaseID == caseID && it.OwnerRole == "hrops" && strings.Contains(it.Reason, contains) {
			return true
		}
	}
	return false
}

// D11 and RSV-1: the leaver's manager holds no manager role: nobody in the
// line qualifies, so the approval is not moved; HR Ops decides.
func TestD11ManagerApprovalNeedsManagerRole(t *testing.T) {
	e := newUsersEnv(t, `{"id": "neha", "name": "Neha Kapoor", "role": "hradmin", "title": "Director", "pin": "9911", "emp_id": "EMP-0100"}`)
	riyaCase, err := e.a.StartResignation(exitEmp, "2026-12-31")
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "RSV-1 for Arjun", func() bool { return len(e.a.ApprovalsFor("arjun")) == 1 })
	ap := e.a.ApprovalsFor("arjun")[0]
	e.leave(t, "EXIT-ARJUN", "EMP-0870")
	if got, _ := e.a.Approval(ap.ID); got.ApproverID != "arjun" {
		t.Fatalf("approval moved to %q, who holds no manager role", got.ApproverID)
	}
	if !e.hropsItemOn(riyaCase, "no one qualifies") {
		t.Fatal("no HR Ops item for the unassignable approval")
	}
}

// D11 and RSV-6: a reserved payroll approval goes only to another holder
// of the payroll role, never to the leaver's manager line.
func TestD11ReservedApprovalKeepsItsRole(t *testing.T) {
	e := newUsersEnv(t,
		`{"id": "neha", "name": "Neha Kapoor", "role": "manager", "title": "Director", "pin": "9911", "emp_id": "EMP-0100"}`,
		`{"id": "omar", "name": "Omar Siddiqui", "role": "payroll", "title": "Payroll Officer", "pin": "9922", "emp_id": ""}`)
	_, ap := e.rsv6For(t, "kavita")
	e.leave(t, "EXIT-KAVITA", "EMP-0412")
	if got, _ := e.a.Approval(ap.ID); got.ApproverID != "omar" {
		t.Fatalf("RSV-6 approval moved to %q, want omar (payroll role)", got.ApproverID)
	}
}

// D11: with no other payroll holder, the RSV-6 approval is not moved.
func TestD11ReservedApprovalUnassignableGoesToHROps(t *testing.T) {
	e := newUsersEnv(t)
	c, ap := e.rsv6For(t, "kavita")
	e.leave(t, "EXIT-KAVITA", "EMP-0412")
	if got, _ := e.a.Approval(ap.ID); got.ApproverID != "kavita" {
		t.Fatalf("RSV-6 approval moved to %q", got.ApproverID)
	}
	if !e.hropsItemOn(c.ID, "no one qualifies") {
		t.Fatal("no HR Ops item")
	}
}

// D11: the only other payroll holder is the case's own subject: excluded
// (no self-approval), so HR Ops decides.
func TestD11NeverReassignsToTheCaseSubject(t *testing.T) {
	e := newUsersEnv(t, `{"id": "riyap", "name": "Riya Sharma", "role": "payroll", "title": "Payroll", "pin": "9933", "emp_id": "EMP-1042"}`)
	c, ap := e.rsv6For(t, "kavita")
	e.leave(t, "EXIT-KAVITA", "EMP-0412")
	if got, _ := e.a.Approval(ap.ID); got.ApproverID == "riyap" {
		t.Fatal("the approval went to the case's own subject")
	}
	if !e.hropsItemOn(c.ID, "no one qualifies") {
		t.Fatal("no HR Ops item")
	}
}

// An approver who is the case's own subject can never decide it.
func TestDecideRefusesTheCaseSubject(t *testing.T) {
	e := newUsersEnv(t, `{"id": "riyap", "name": "Riya Sharma", "role": "payroll", "title": "Payroll", "pin": "9933", "emp_id": "EMP-1042"}`)
	_, ap := e.rsv6For(t, "kavita")
	if err := e.a.emit(core.Receipt{CaseID: ap.CaseID, Action: "approval.reassigned", ActorType: "system",
		Data: map[string]any{"approval_id": ap.ID, "from": "kavita", "to": "riyap"}}); err != nil {
		t.Fatal(err)
	}
	err := e.a.DecideApproval(ap.ID, "riyap", "9933", true, nil, "")
	if err == nil || !strings.Contains(err.Error(), "own case") {
		t.Fatalf("decide by the case subject: %v", err)
	}
}
