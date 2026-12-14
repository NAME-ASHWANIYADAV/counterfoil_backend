package kernel

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

// withSecondManager adds Sanjay (synthetic), a manager whose employee id
// is EMP-0100, Arjun's own manager, to a copy of rules/users.json.
func withSecondManager(t *testing.T) func(*Config) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "rules", "users.json"))
	if err != nil {
		t.Fatal(err)
	}
	var us []core.User
	if err := json.Unmarshal(b, &us); err != nil {
		t.Fatal(err)
	}
	us = append(us, core.User{ID: "sanjay", Name: "Sanjay Iyer", Role: "manager", Title: "Head of Engineering", PIN: "9963", EmpID: "EMP-0100"})
	out, _ := json.Marshal(us)
	p := filepath.Join(t.TempDir(), "users.json")
	if err := os.WriteFile(p, out, 0o644); err != nil {
		t.Fatal(err)
	}
	return func(c *Config) { c.UsersPath = p }
}

func approvalOn(a *App, caseID string) *core.Approval {
	for _, u := range a.Users() {
		for _, ap := range a.ApprovalsFor(u.ID) {
			if ap.CaseID == caseID && ap.Status == core.ApprovalOpen {
				return ap
			}
		}
	}
	return nil
}

// D3: the case says the account is off, the directory says it is on. The
// read-back the working day after the last working day does not close the
// step: it is in doubt, with HR Ops as its owner.
func TestD3DirectorySaysActiveInDoubtWithOwner(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "revoke_card", core.StepDone)
	adminEdits(t, e.srv, e.revokeRow(t)["id"].(string), map[string]any{"status": "Done"})
	e.handover(t)
	e.at(t, e.lwd, "18:00")
	e.a.Tick()
	e.waitStep(t, "revoke_sessions", core.StepDone)
	emp, _ := e.a.Employee(exitEmp)
	if code := mockPost(t, e.srv, "/directory/enable", map[string]any{"email": emp.Email}); code != 200 && code != 201 {
		t.Fatalf("re-enable in the directory: %d", code)
	}
	e.at(t, "2026-12-21", "09:00")
	e.a.Tick()
	e.waitStep(t, "clearance", core.StepInDoubt)
	items := e.openItems("clearance")
	if len(items) != 1 || items[0].OwnerRole != "hrops" || !strings.Contains(items[0].Reason, "account disabled NOT confirmed") {
		t.Fatalf("items = %+v", items)
	}
	if s := e.step("ff_compute"); s == core.StepDone {
		t.Fatal("the settlement went ahead on an unconfirmed access-off")
	}
}

// D4: the amount changes by one rupee after the payroll owner approved it.
// The gate re-hashes the request and refuses; nothing is released.
func TestD4AmountChangedAfterApprovalRefused(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.toFF(t)
	e.a.SetTamperNext(true)
	e.waitStep(t, "ff_approve", core.StepWaiting)
	ap := approvalOn(e.a, e.caseID)
	if ap == nil || ap.ApproverID != "kavita" {
		t.Fatalf("RSV-6 approval = %+v", ap)
	}
	if err := e.a.DecideApproval(ap.ID, "kavita", "3307", true, nil, "checked"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the refusal", func() bool { return receiptCount(t, e.a, "effect.refused") > 0 })
	if receiptCount(t, e.a, "demo.tamper") != 1 {
		t.Fatal("the amount was not changed")
	}
	if n := receiptCount(t, e.a, "payment.released"); n != 0 {
		t.Fatalf("payment.released receipts = %d, want 0", n)
	}
	var refused bool
	for _, r := range e.a.Receipts(0, e.caseID) {
		if r.Action == "effect.refused" && strings.Contains(strings.ToLower(str(r.Data, "reason")), "hash") {
			refused = true
		}
	}
	if !refused {
		t.Fatal("no refusal naming the hash")
	}
}

// D5: the target answers 201 Created and stores nothing. The read-back
// finds no record, so the step is in doubt, never done.
func TestD5CreatedButNothingStoredCaughtByReadBack(t *testing.T) {
	a, srv := newTestApp(t)
	c := openTestCase(t, a, "EXIT-D5", "exits", exitEmp)
	inj, ok := a.Fault("standin")
	if !ok {
		t.Fatal("no fault injector")
	}
	if err := inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	def, _ := a.stepDef(c.ID, "asset_ticket")
	a.runEffect(c, def)
	if s := caseStepStatus(mustCase(t, a, c.ID), "asset_ticket"); s != core.StepInDoubt {
		t.Fatalf("asset_ticket = %s, want in doubt", s)
	}
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 0 {
		t.Fatalf("tickets = %d, want 0", n)
	}
	if receiptCount(t, a, "effect.readback") != 0 {
		t.Fatal("a read-back receipt for an effect that was never stored")
	}
}

// G2: an approver is away. A delegate from config takes a new decision
// when they hold its reserved role; otherwise it stays with the named
// approver and escalates to HR Ops. Never approved by silence.
func TestG2ApproverOnLeaveDelegateElseEscalate(t *testing.T) {
	a, _ := newTestApp(t, withSecondManager(t))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-16")
	away := func(delegate string) string {
		return `{"format": "counterfoil.approvers/v1", "away": [{"user": "arjun", "from": "2026-12-15", "to": "2026-12-31", "delegate": "` + delegate + `"}]}`
	}
	proposeAndConfirm(t, a, "rules", "approvers", away("sanjay"))
	id, err := a.StartResignation(exitEmp, "")
	if err != nil {
		t.Fatal(err)
	}
	var ap *core.Approval
	waitFor(t, "RSV-1", func() bool { ap = approvalOn(a, id); return ap != nil })
	if ap.ApproverID != "sanjay" {
		t.Fatalf("approver = %s, want the delegate sanjay", ap.ApproverID)
	}
	if receiptCount(t, a, "approval.delegated") != 1 {
		t.Fatal("no receipt for the delegation")
	}
	// A delegate without the reserved role (HR Admin for a manager's
	// decision) is not used: the decision stays and escalates.
	b, _ := newTestApp(t, withSecondManager(t))
	proposeAndConfirm(t, b, "rules", "approvers", away("meera"))
	id3, err := b.StartResignation(exitEmp, "")
	if err != nil {
		t.Fatal(err)
	}
	var ap3 *core.Approval
	waitFor(t, "RSV-1", func() bool { ap3 = approvalOn(b, id3); return ap3 != nil })
	if ap3.ApproverID != "arjun" {
		t.Fatalf("approver = %s, want arjun kept", ap3.ApproverID)
	}
	var esc bool
	for _, it := range b.InDoubt(true) {
		if it.CaseID == id3 && it.OwnerRole == "hrops" && strings.Contains(it.Reason, "away") {
			esc = true
		}
	}
	if !esc {
		t.Fatalf("no HR Ops item for the away approver: %+v", b.InDoubt(true))
	}
}

// G3: the manager changes mid-case. Open manager tasks move to the new
// manager, each with a receipt; work created later goes to the new
// manager from the live hierarchy.
func TestG3ManagerChangesMidCase(t *testing.T) {
	e := newExitEnv(t, "2026-12-18", withSecondManager(t))
	tk := e.task(t, "handover")
	if tk == nil || tk.UserID != "arjun" {
		t.Fatalf("handover = %+v", tk)
	}
	tkID := tk.ID
	if err := e.a.ChangeManager("arjun", exitEmp, "EMP-0100"); err == nil {
		t.Fatal("a manager changed the reporting line")
	}
	if err := e.a.ChangeManager("dev", exitEmp, "EMP-0100"); err != nil {
		t.Fatal(err)
	}
	var got *core.Task
	for _, tk := range e.a.TasksFor("", "sanjay") {
		if tk.ID == tkID {
			got = tk
		}
	}
	if got == nil || got.UserID != "sanjay" {
		t.Fatalf("handover after the change = %+v", got)
	}
	var moved bool
	for _, r := range e.a.Receipts(0, e.caseID) {
		if r.Action == "task.reassigned" && str(r.Data, "task_id") == tk.ID && str(r.Data, "to") == "sanjay" {
			moved = true
		}
	}
	if !moved {
		t.Fatal("no receipt for the reassignment")
	}
	if emp, _ := e.a.Employee(exitEmp); emp.ManagerID != "EMP-0100" {
		t.Fatalf("manager on record = %s", emp.ManagerID)
	}
	if err := e.a.CompleteTask(tk.ID, "arjun", "done"); err == nil {
		t.Fatal("the old manager completed the moved task")
	}
}

// G4: the kill switch pauses agents: nothing new starts, not even the
// access cut-off. The legal clocks keep running and stay visible.
func TestG4KillSwitchPausesAgentsClocksRun(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	if err := e.a.SetKillSwitch("meera", true, "all"); err != nil {
		t.Fatal(err)
	}
	e.at(t, "2026-12-18", "18:30")
	e.a.Tick()
	if s := e.step("disable"); s == core.StepDone || s == core.StepRunning {
		t.Fatalf("disable = %s with the kill switch on", s)
	}
	e.at(t, "2026-12-23", "10:00")
	e.a.Tick()
	if ob := e.obligation("OB-" + e.caseID + "-wages"); ob == nil || ob.Status != core.ClockBreached {
		t.Fatalf("wages clock with the kill switch on = %+v", ob)
	}
	if err := e.a.SetKillSwitch("meera", false, "all"); err != nil {
		t.Fatal(err)
	}
	e.a.Tick()
	e.waitStep(t, "disable", core.StepDone)
}

// D6: a crash between the send and the commit, on the exit's access cut-
// off. The intent stays PENDING; reconciliation finds the directory's own
// record by our reference and commits it, with no second send.
func TestD6CrashBetweenSendAndCommitReconciled(t *testing.T) {
	a, srv := newTestApp(t)
	c := openTestCase(t, a, "EXIT-D6", "exits", exitEmp)
	def, _ := a.stepDef(c.ID, "disable")
	args := a.effectArgs(c, def)
	key := core.IntentKey(c.ID, def.ID, def.Effect.Action, args)
	if _, began, err := a.ledger.Begin(core.Intent{Key: key, CaseID: c.ID, StepID: def.ID, Action: def.Effect.Action,
		Target: def.Effect.Target, Args: args}); err != nil || !began {
		t.Fatalf("ledger begin: %v %v", began, err)
	}
	ad, _, err := a.adapters.Resolve(def.Effect.Action)
	if err != nil {
		t.Fatal(err)
	}
	// The send reaches the directory; the process dies before it settles.
	if _, err := ad.Send(context.Background(), core.Intent{Key: key, CaseID: c.ID, StepID: def.ID,
		Action: def.Effect.Action, Target: def.Effect.Target, Args: args}); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.ledger.Get(key); got.State != core.IntentPending {
		t.Fatalf("state before reconcile = %s", got.State)
	}
	a.ReconcilePending()
	if got, _ := a.ledger.Get(key); got.State != core.IntentCommitted {
		t.Fatalf("state after reconcile = %s (%s)", got.State, got.Note)
	}
	if receiptCount(t, a, "effect.reconciled") != 1 {
		t.Fatal("no effect.reconciled receipt")
	}
	emp, _ := a.Employee(exitEmp)
	var disabled int
	for _, r := range mockRecords(t, srv, "directory/users", "") {
		if r["email"] == emp.Email && r["enabled"] == false {
			disabled++
		}
	}
	if disabled != 1 {
		t.Fatalf("disabled directory records for the leaver = %d, want 1", disabled)
	}
}

// G2: an away entry made after a decision was created moves that open
// decision to the delegate too, with a receipt, under the same checks as
// a new one (the reserved role, never the case's subject).
func TestG2OpenDecisionMovesToDelegate(t *testing.T) {
	a, _ := newTestApp(t, withSecondManager(t))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-16")
	id, err := a.StartResignation(exitEmp, "")
	if err != nil {
		t.Fatal(err)
	}
	var ap *core.Approval
	waitFor(t, "RSV-1", func() bool { ap = approvalOn(a, id); return ap != nil })
	if ap.ApproverID != "arjun" {
		t.Fatalf("approver = %s", ap.ApproverID)
	}
	proposeAndConfirm(t, a, "rules", "approvers",
		`{"format": "counterfoil.approvers/v1", "away": [{"user": "arjun", "from": "2026-12-15", "to": "2026-12-31", "delegate": "sanjay"}]}`)
	a.Tick()
	got, _ := a.Approval(ap.ID)
	if got.ApproverID != "sanjay" {
		t.Fatalf("open decision approver = %s, want the delegate sanjay", got.ApproverID)
	}
	if receiptCount(t, a, "approval.delegated") != 1 {
		t.Fatal("no receipt for moving the open decision")
	}
	a.Tick()
	if receiptCount(t, a, "approval.delegated") != 1 {
		t.Fatal("moved again on the next tick")
	}
	if err := a.DecideApproval(ap.ID, "sanjay", "9963", true, nil, "ok"); err != nil {
		t.Fatalf("the delegate cannot decide: %v", err)
	}
}

// G2: a delegate without the role (HR Admin for a manager's decision) does
// not take an open decision: it stays, and HR Ops gets one item.
func TestG2OpenDecisionUnqualifiedDelegateEscalates(t *testing.T) {
	a, _ := newTestApp(t, withSecondManager(t))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-16")
	id, err := a.StartResignation(exitEmp, "")
	if err != nil {
		t.Fatal(err)
	}
	var ap *core.Approval
	waitFor(t, "RSV-1", func() bool { ap = approvalOn(a, id); return ap != nil })
	proposeAndConfirm(t, a, "rules", "approvers",
		`{"format": "counterfoil.approvers/v1", "away": [{"user": "arjun", "from": "2026-12-15", "to": "2026-12-31", "delegate": "meera"}]}`)
	a.Tick()
	a.Tick()
	if got, _ := a.Approval(ap.ID); got.ApproverID != "arjun" {
		t.Fatalf("open decision moved to %s, who holds no manager role", got.ApproverID)
	}
	n := 0
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && it.OwnerRole == "hrops" && strings.Contains(it.Reason, ap.ID) && strings.Contains(it.Reason, "away") {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("HR Ops items for the away approver = %d, want 1", n)
	}
}
