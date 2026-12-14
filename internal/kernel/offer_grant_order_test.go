package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// A correction's address is checked and put on file before anything
// records a grant: when it cannot be put on file, no approval.decided or
// mandate.issued receipt is written and the approval stays undecided.
func TestCorrectionAddressOnFileBeforeGrantReceipts(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	if err := e.a.CorrectOfferAddress(id, "dev", "asha.fixed@mail.example"); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	decided, minted := countReceipts(e.a, id, "approval.decided"), countReceipts(e.a, id, "mandate.issued")
	_ = e.a.contacts.Close() // the contacts store cannot be written
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
		t.Fatal("granted although the address could not be put on file")
	}
	if countReceipts(e.a, id, "approval.decided") != decided || countReceipts(e.a, id, "mandate.issued") != minted {
		t.Fatal("a grant was receipted before the address was on file")
	}
	if got, _ := e.a.Approval(ap.ID); got.Status != core.ApprovalOpen {
		t.Fatalf("approval %s, want still open", got.Status)
	}
}

// Unwinding a grant that cannot complete takes the address back off file.
func TestUnwoundCorrectionAddressOffFile(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	const x = "asha.fixed2@mail.example"
	if err := e.a.CorrectOfferAddress(id, "dev", x); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	undo, err := e.a.grantChange(ap, "meera")
	if err != nil || undo == nil {
		t.Fatalf("grantChange: %v", err)
	}
	if e.a.offerEmail(id) != x || e.a.contactOwner(x) != "59729" {
		t.Fatal("the corrected address is not on file after the check")
	}
	e.a.unwindGrant(ap, undo, "test: the grant could not be recorded")
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("address on file %q after the unwind, want the original", got)
	}
	if owner := e.a.contactOwner(x); owner != "" {
		t.Fatalf("the unwound address is still on file for %s", owner)
	}
	if got, _ := e.a.Approval(ap.ID); got.Status != core.ApprovalWithdrawn {
		t.Fatalf("approval %s after the unwind, want withdrawn", got.Status)
	}
	if c, _ := e.a.Case(id); factStr(c, "pending_action") != "" || factStr(c, "correct_step") != "" {
		t.Fatal("the unwound correction is still pending")
	}
}
