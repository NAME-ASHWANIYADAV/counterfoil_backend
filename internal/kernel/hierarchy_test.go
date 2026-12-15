package kernel

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"counterfoil/internal/core"
)

// withUsers adds users to the shipped rules/users.json, ahead of the others.
func withUsers(t *testing.T, extra ...core.User) func(*Config) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "rules", "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	var us []core.User
	if err := json.Unmarshal(b, &us); err != nil {
		t.Fatal(err)
	}
	out, _ := json.Marshal(append(extra, us...))
	p := filepath.Join(t.TempDir(), "users.json")
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
	return func(c *Config) { c.UsersPath = p }
}

// G3: no one changes their own reporting line, whatever their role.
func TestG3RefusesChangingOwnLine(t *testing.T) {
	e := newExitEnvNoAccept(t, withUsers(t, core.User{ID: "hx", Name: "HR on file", Role: "hrops", PIN: "1212", EmpID: "EMP-2217"}))
	if err := e.a.ChangeManager("hx", "EMP-2217", "EMP-0870"); err == nil {
		t.Fatal("HR Ops changed their own reporting line")
	}
	if n := receiptCount(t, e.a, "employee.manager.changed"); n != 0 {
		t.Fatalf("employee.manager.changed receipts = %d", n)
	}
}

// G3: a manager decision moves only to a new manager who may take it (here
// one who already decided on the case): else it stays and HR Ops decides.
func TestG3DecisionNotMovedToIneligibleManager(t *testing.T) {
	e := newExitEnvNoAccept(t, withSecondManager(t))
	ap := approvalOn(e.a, e.caseID)
	if ap == nil || ap.ApproverID != "arjun" {
		t.Fatalf("RSV-1 approval = %+v", ap)
	}
	if err := e.a.emit(core.Receipt{CaseID: e.caseID, Action: "approval.decided", ActorType: "human", ActorID: "sanjay",
		Data: map[string]any{"approval_id": "AP-EARLIER", "status": "granted"}}); err != nil {
		t.Fatal(err)
	}
	if err := e.a.ChangeManager("dev", exitEmp, "EMP-0100"); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.a.Approval(ap.ID); got.ApproverID != "arjun" {
		t.Fatalf("the decision moved to %s, an earlier decider", got.ApproverID)
	}
	if n := receiptCount(t, e.a, "approval.reassigned"); n != 0 {
		t.Fatalf("approval.reassigned receipts = %d", n)
	}
	if !e.hropsItemOn(e.caseID, ap.ID) {
		t.Fatalf("no HR Ops item: %+v", e.a.InDoubt(true))
	}
}

// G3: with no manager in the new line, a moved task goes to a checked
// successor: never the case's own subject, even when they hold HR Ops.
func TestG3TaskNeverMovedToCaseSubject(t *testing.T) {
	e := newExitEnv(t, "2026-12-18", withUsers(t, core.User{ID: "aaa", Name: "Subject as HR", Role: "hrops", PIN: "1111", EmpID: exitEmp}))
	tk := e.task(t, "handover")
	if tk == nil || tk.UserID != "arjun" {
		t.Fatalf("handover = %+v", tk)
	}
	if err := e.a.ChangeManager("dev", exitEmp, "EMP-2217"); err != nil {
		t.Fatal(err)
	}
	for _, r := range e.a.Receipts(0, e.caseID) {
		if r.Action == "task.reassigned" && str(r.Data, "task_id") == tk.ID && str(r.Data, "to") == "aaa" {
			t.Fatal("the task went to the case's own subject")
		}
	}
}
