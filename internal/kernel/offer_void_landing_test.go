package kernel

import (
	"strings"
	"testing"

	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

// A void HR Admin approved that does not land goes in doubt to the
// offer's named owner with the revision draft kept. It is never closed by
// hand and never re-sent under the spent mandate: a retry opens a fresh
// approval, and only that approval's grant voids the envelope.
func TestFailedVoidGoesToOwnerRetryNeedsFreshApproval(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	d := offerDraft()
	d.MonthlyGross = 134000
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	inj, _ := e.a.Fault("esign_standin")
	if err := inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	ap := approveOpen(t, e.a, id)
	waitFor(t, "the void in doubt", func() bool { return stepStatus(e.a, id, ap.StepID) == core.StepInDoubt })
	it := itemFor(e.a, id, ap.StepID)
	if it == nil || it.OwnerID != "dev" {
		t.Fatalf("item %+v: want the named owner", it)
	}
	c, _ := e.a.Case(id)
	if factStr(c, "pending_action") != "revision" || c.Facts["revision_draft"] == nil || c.Facts["revision_draft"] == "" {
		t.Fatal("the revision draft was not kept")
	}
	if err := e.a.ResolveInDoubt(it.ID, "dev", "confirmed_done", "looked"); err == nil {
		t.Fatal("a void that did not land was confirmed done by hand")
	}
	if err := e.a.ResolveInDoubt(it.ID, "dev", "retry", ""); err != nil {
		t.Fatal(err)
	}
	fresh := openApproval(e.a, id)
	if fresh == nil || fresh.ID == ap.ID || fresh.StepID != ap.StepID {
		t.Fatalf("open approval %+v, want a fresh one on %s", fresh, ap.StepID)
	}
	if rec := e.envelopeRecord(t, env); rec["status"] != "sent" {
		t.Fatalf("envelope %v before the fresh grant, want sent", rec["status"])
	}
	approveOpen(t, e.a, id)
	waitFor(t, "the revised document awaiting HR Admin", func() bool {
		ap := openApproval(e.a, id)
		return ap != nil && ap.StepID == "approve_send"
	})
	if rec := e.envelopeRecord(t, env); rec["status"] != "voided" {
		t.Fatalf("envelope %v, want voided", rec["status"])
	}
	c, _ = e.a.Case(id)
	if factStr(c, "pending_action") != "" || c.Facts["offer_gross_inr"] != 134000.0 {
		t.Fatalf("revision not applied: pending %q gross %v", factStr(c, "pending_action"), c.Facts["offer_gross_inr"])
	}
}

// Cancelling a void that did not land abandons the change: nothing is
// voided, the draft is dropped, and HR Ops can request a change again.
func TestFailedVoidCancelledAbandonsChange(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
		t.Fatal(err)
	}
	inj, _ := e.a.Fault("esign_standin")
	if err := inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	ap := approveOpen(t, e.a, id)
	waitFor(t, "the void in doubt", func() bool { return stepStatus(e.a, id, ap.StepID) == core.StepInDoubt })
	it := itemFor(e.a, id, ap.StepID)
	if err := e.a.ResolveInDoubt(it.ID, "dev", "cancelled", "candidate kept"); err != nil {
		t.Fatal(err)
	}
	c, _ := e.a.Case(id)
	if factStr(c, "pending_action") != "" || c.Status != core.CaseOpen {
		t.Fatalf("pending %q status %s after the cancel", factStr(c, "pending_action"), c.Status)
	}
	if rec := e.envelopeRecord(t, env); rec["status"] != "sent" {
		t.Fatalf("envelope %v, want sent", rec["status"])
	}
	if err := e.a.WithdrawOffer(id, "dev", "role closed again"); err != nil {
		t.Fatalf("a new change after the cancel: %v", err)
	}
	if ap2 := openApproval(e.a, id); ap2 == nil || ap2.StepID != ap.StepID || ap2.ID == ap.ID {
		t.Fatalf("approval %+v, want a fresh void approval", ap2)
	}
	if !strings.HasPrefix(ap.StepID, "void@") {
		t.Fatal(ap.StepID)
	}
}
