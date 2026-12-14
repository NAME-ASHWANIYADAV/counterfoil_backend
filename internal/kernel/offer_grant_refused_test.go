package kernel

import (
	"strings"
	"testing"

	"counterfoil/internal/core"
)

func wantWithdrawn(t *testing.T, a *App, apID string) {
	t.Helper()
	ap, _ := a.Approval(apID)
	if ap.Status != core.ApprovalWithdrawn {
		t.Fatalf("approval %s is %s, want withdrawn", apID, ap.Status)
	}
	if err := a.DecideApproval(apID, "meera", "5529", true, nil, ""); err == nil || !strings.Contains(err.Error(), "withdrawn") {
		t.Fatalf("deciding a withdrawn approval again: %v", err)
	}
}

// A correction refused at the grant does not leave its approval open: it
// is withdrawn, and the change is no longer pending.
func TestCorrectionRefusedAtGrantWithdrawsApproval(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	const x = "shared.addr@mail.example"
	if err := e.a.CorrectOfferAddress(id, "dev", x); err != nil {
		t.Fatal(err)
	}
	if err := e.a.contacts.Append(contactRecord{EmployeeID: "EMP-0999", PersonalEmail: x}); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
		t.Fatal("granted")
	}
	wantWithdrawn(t, e.a, ap.ID)
	if c, _ := e.a.Case(id); factStr(c, "pending_action") != "" {
		t.Fatal("the refused correction is still pending")
	}
	if countReceipts(e.a, id, "approval.decided") != 1 || countReceipts(e.a, id, "mandate.issued") != 1 {
		t.Fatal("the refused grant was receipted as a decision")
	}
}

// A revision whose new address someone else now owns is refused at the
// void's grant, before anything is voided; its approval is withdrawn.
func TestRevisionRefusedAtGrantWithdrawsApproval(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	d := offerDraft()
	d.MonthlyGross = 131000
	d.PersonalEmail = "asha.rev@mail.example"
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	if err := e.a.contacts.Append(contactRecord{EmployeeID: "EMP-0999", PersonalEmail: d.PersonalEmail}); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
		t.Fatal("a revision to an address someone else owns was granted")
	}
	wantWithdrawn(t, e.a, ap.ID)
	if rec := e.envelopeRecord(t, env); rec["status"] != "sent" {
		t.Fatalf("envelope %v, want still sent", rec["status"])
	}
	if c, _ := e.a.Case(id); factStr(c, "pending_action") != "" || stepStatus(e.a, id, "signature") != core.StepRunning {
		t.Fatal("the refused revision left the case changed")
	}
	if it := itemFor(e.a, id, ap.StepID); it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "EMP-0999") {
		t.Fatalf("item %+v: want the named owner told", it)
	}
}

// A void granted after the envelope is known completed is refused and
// withdrawn: nothing is voided once the candidate signed.
func TestVoidRefusedAtGrantOnceCompleted(t *testing.T) {
	e := newHookEnv(t)
	id, _ := e.sent(t)
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
		t.Fatal(err)
	}
	_ = e.a.emit(core.Receipt{CaseID: id, Action: "case.updated", ActorType: "agent", ActorID: "test",
		Data: map[string]any{"facts": map[string]any{"envelope_status": "completed"}}})
	ap := openApproval(e.a, id)
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
		t.Fatal("a void of a completed envelope was granted")
	}
	wantWithdrawn(t, e.a, ap.ID)
}
