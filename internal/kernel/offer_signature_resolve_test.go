package kernel

import (
	"testing"

	"counterfoil/internal/core"
)

// The signature step is done only when the e-signature system shows the
// envelope completed: a declined, voided or expired signature cannot be
// confirmed done from the in-doubt queue.
func TestSignatureConfirmedDoneOnlyWhenCompleted(t *testing.T) {
	for _, status := range []string{"declined", "expired", "voided"} {
		t.Run(status, func(t *testing.T) {
			e := newHookEnv(t)
			id, env := e.sent(t)
			e.admin(t, "/admin/esign/envelopes/"+env+"/status?status="+status)
			it := itemFor(e.a, id, "signature")
			if it == nil {
				t.Fatal("no in-doubt item")
			}
			if err := e.a.ResolveInDoubt(it.ID, "dev", "confirmed_done", "looked"); err == nil {
				t.Fatalf("a %s signature was confirmed done", status)
			}
			if st := stepStatus(e.a, id, "signature"); st != core.StepInDoubt {
				t.Fatalf("signature = %q, want still in doubt", st)
			}
			if st := stepStatus(e.a, id, "signed_doc"); st != core.StepPending {
				t.Fatalf("signed_doc = %q, want pending", st)
			}
		})
	}
	// Completed (signed before a withdrawal landed): HR may confirm it.
	e := newHookEnv(t)
	id, env := e.sent(t)
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
		t.Fatal(err)
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	it := itemFor(e.a, id, "signature")
	if err := e.a.ResolveInDoubt(it.ID, "dev", "confirmed_done", "honour the signed offer"); err != nil {
		t.Fatal(err)
	}
	if st := stepStatus(e.a, id, "signature"); st != core.StepDone {
		t.Fatalf("signature = %q, want done", st)
	}
}
