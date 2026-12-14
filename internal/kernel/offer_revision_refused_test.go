package kernel

import (
	"testing"
)

// A revision refused when it is applied, with no void requested (the
// envelope was already declined), does not leave the case blocked: the
// pending revision is cleared, its address dropped, and the envelope
// left as it was.
func TestRevisionRefusedWithoutVoidClearsPending(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=declined&reason=terms")
	if err := e.a.SetKillSwitch("meera", true, id); err != nil { // hold the follow-up
		t.Fatal(err)
	}
	d := offerDraft()
	d.MonthlyGross = 138000
	d.PersonalEmail = "asha.later@mail.example"
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.a.Case(id); factStr(c, "pending_action") != "revision" || factStr(c, "void_step") != "" {
		t.Fatal("want a pending revision with no void")
	}
	// Meanwhile someone else comes to own the address.
	if err := e.a.contacts.Append(contactRecord{EmployeeID: "EMP-0999", PersonalEmail: d.PersonalEmail}); err != nil {
		t.Fatal(err)
	}
	if err := e.a.SetKillSwitch("meera", false, id); err != nil {
		t.Fatal(err)
	}
	e.a.Evaluate(id)
	c, _ := e.a.Case(id)
	if factStr(c, "pending_action") != "" || c.Facts["revision_draft"] != "" {
		t.Fatalf("pending %q draft %v: the refused revision still blocks the case", factStr(c, "pending_action"), c.Facts["revision_draft"])
	}
	if e.a.pendingEmail(id, "rev"+factStr(c, "revise_round")) != "" {
		t.Fatal("the refused revision's address is still pending")
	}
	if rec := e.envelopeRecord(t, env); rec["status"] != "declined" {
		t.Fatalf("envelope %v, want unchanged (declined)", rec["status"])
	}
	if openApproval(e.a, id) != nil {
		t.Fatal("an approval opened for the refused revision")
	}
	if err := e.a.ReviseOffer(id, "dev", offerDraft()); err != nil && err.Error() != "nothing changed: the document is the same" {
		t.Fatalf("a new revision after the refusal: %v", err)
	}
}
