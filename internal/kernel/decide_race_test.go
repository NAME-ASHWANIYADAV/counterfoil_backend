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
