package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// After a rejected revision with a new address, the next revision never
// picks that rejected address up: revision keys are never reused, and a
// rejected revision's address is dropped.
func TestRejectedRevisionAddressNeverReused(t *testing.T) {
	e := newHookEnv(t)
	id, _ := e.sent(t)
	d := offerDraft()
	d.MonthlyGross = 132000
	d.PersonalEmail = "rejected.addr@mail.example"
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", false, nil, "no"); err != nil {
		t.Fatal(err)
	}
	d2 := offerDraft()
	d2.MonthlyGross = 136000 // the address on file is kept
	if err := e.a.ReviseOffer(id, "dev", d2); err != nil {
		t.Fatal(err)
	}
	ap2 := openApproval(e.a, id)
	if ap2 == nil || ap2.StepID == ap.StepID {
		t.Fatalf("approval %+v reuses the rejected revision's step %s", ap2, ap.StepID)
	}
	approveOpen(t, e.a, id)
	waitFor(t, "the revised document awaiting HR Admin", func() bool {
		ap := openApproval(e.a, id)
		return ap != nil && ap.StepID == "approve_send"
	})
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("address on file %q, want the original (the rejected one was put on file)", got)
	}
	if owner := e.a.contactOwner(d.PersonalEmail); owner != "" {
		t.Fatalf("the rejected address is on file for %s", owner)
	}
}

// The address a revision puts on file must be the one its draft binds by
// hash; any other address pending under the same key is refused.
func TestRevisionAddressBoundByHash(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	d := offerDraft()
	d.MonthlyGross = 137000
	d.PersonalEmail = "asha.new@mail.example"
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	c, _ := e.a.Case(id)
	if err := e.a.pendingContacts.Append(pendingContact{CaseID: id, Step: revStep(c), PersonalEmail: "swapped@mail.example"}); err != nil {
		t.Fatal(err)
	}
	approveOpen(t, e.a, id)
	waitFor(t, "the void landed", func() bool { rec := e.envelopeRecord(t, env); return rec["status"] == "voided" })
	waitFor(t, "the revision refused to the owner", func() bool {
		for _, it := range e.a.InDoubt(true) {
			if it.CaseID == id && it.OwnerID == "dev" {
				return true
			}
		}
		return false
	})
	if owner := e.a.contactOwner("swapped@mail.example"); owner != "" {
		t.Fatalf("an address the draft does not bind is on file for %s", owner)
	}
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("address on file %q, want the original", got)
	}
	if openApproval(e.a, id) != nil {
		t.Fatal("an approval opened for a revision whose address did not match its draft")
	}
	_ = core.CaseOpen
}
