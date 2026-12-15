package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// A decision reassigned while its old approver is deciding it: the decide
// re-checks the approver under workMu, so the old approver's decision is
// refused and nothing is granted.
func TestDecideRefusedWhenReassignedMidDecide(t *testing.T) {
	e := newExitEnvNoAccept(t, withSecondManager(t))
	ap := approvalOn(e.a, e.caseID)
	if ap == nil || ap.ApproverID != "arjun" {
		t.Fatalf("RSV-1 approval = %+v", ap)
	}
	e.a.beforeDecideLock = func() {
		if err := e.a.ChangeManager("dev", exitEmp, "EMP-0100"); err != nil {
			t.Errorf("ChangeManager: %v", err)
		}
	}
	err := e.a.DecideApproval(ap.ID, "arjun", "2201", true, nil, "ok")
	e.a.beforeDecideLock = nil
	if err == nil {
		t.Fatal("the old approver decided a decision that had moved to another manager")
	}
	if got, _ := e.a.Approval(ap.ID); got.ApproverID != "sanjay" || got.Status != core.ApprovalOpen {
		t.Fatalf("approval after the race = %+v", got)
	}
	if n := receiptCount(t, e.a, "approval.decided"); n != 0 {
		t.Fatalf("approval.decided receipts = %d, want 0", n)
	}
}

// The same race on an offer correction: the old approver's decide is
// refused before any grant side effect, so the decision stays open with
// its new approver, who can still grant it.
func TestDecideRaceLeavesNewApproversGrantIntact(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	const x = "asha.race@mail.example"
	if err := e.a.CorrectOfferAddress(id, "dev", x); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if ap == nil || ap.ApproverID != "meera" {
		t.Fatalf("correction approval = %+v", ap)
	}
	e.a.beforeDecideLock = func() {
		if err := e.a.emit(core.Receipt{CaseID: id, StepID: ap.StepID, Action: "approval.reassigned", ActorType: "system",
			ActorID: "kernel", Data: map[string]any{"approval_id": ap.ID, "from": "meera", "to": "kavita", "why": "test"}}); err != nil {
			t.Error(err)
		}
	}
	err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, "")
	e.a.beforeDecideLock = nil
	if err == nil {
		t.Fatal("the old approver granted a decision that had moved")
	}
	got, _ := e.a.Approval(ap.ID)
	if got.Status != core.ApprovalOpen || got.ApproverID != "kavita" {
		t.Fatalf("approval after the lost race = %+v", got)
	}
	if c, _ := e.a.Case(id); factStr(c, "pending_action") == "" {
		t.Fatal("the lost race abandoned the pending correction")
	}
	if err := e.a.DecideApproval(ap.ID, "kavita", "3307", true, nil, ""); err != nil {
		t.Fatalf("the new approver could not grant: %v", err)
	}
	if got, _ := e.a.Approval(ap.ID); got.Status != core.ApprovalGranted {
		t.Fatalf("approval after the new approver's grant = %s", got.Status)
	}
}
