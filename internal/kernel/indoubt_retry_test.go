package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// openItemOn returns the open in-doubt item on a case's step, or nil.
func openItemOn(a *App, caseID, stepID string) *core.InDoubtItem {
	for _, it := range a.InDoubt(true) {
		if it.CaseID == caseID && it.StepID == stepID {
			return it
		}
	}
	return nil
}

// The envelope landed, but its read-back missed it, so the send went in
// doubt. A retry ordered from the in-doubt queue looks for the envelope by
// our reference first: it is found, and nothing is sent again.
func TestInDoubtRetryFindsBeforeSending(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a, f := newOfferApp(t)
	f.LagCalls = 1 // the first read-back after the send misses the record
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, a, id)
	waitFor(t, "the send in doubt", func() bool { return openItemOn(a, id, "approve_send") != nil })
	it := openItemOn(a, id, "approve_send")
	if err := a.ResolveInDoubt(it.ID, "dev", "retry", "checked"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d, want 1: the retry sent a second envelope", f.SendCount)
	}
	if countReceipts(a, id, "effect.found_existing") != 1 {
		t.Fatal("the retry did not find the envelope by our reference before sending")
	}
}

// Nothing landed. A retry on the reserved envelope send does not reuse the
// spent mandate: HR Admin is asked again, and only that fresh mandate
// releases the send, which still looks for an existing envelope first.
func TestInDoubtRetryOnReservedStepNeedsFreshMandate(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a, f := newOfferApp(t)
	f.Lie = true // replies 201, stores nothing
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, a, id)
	waitFor(t, "the send in doubt", func() bool { return openItemOn(a, id, "approve_send") != nil })
	f.Lie = false
	it := openItemOn(a, id, "approve_send")
	if err := a.ResolveInDoubt(it.ID, "dev", "retry", "nothing there"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a fresh approval", func() bool { return openApproval(a, id) != nil })
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d before the fresh approval, want 1", f.SendCount)
	}
	approveOffer(t, a, id)
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	if f.SendCount != 2 || f.Count() != 1 {
		t.Fatalf("SendCount = %d, records = %d; want 2 sends and one envelope", f.SendCount, f.Count())
	}
	if n := countReceipts(a, id, "mandate.used"); n != 2 {
		t.Fatalf("mandate.used = %d, want 2 (one per approval)", n)
	}
}
