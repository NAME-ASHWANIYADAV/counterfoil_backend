package kernel

import (
	"strings"
	"testing"

	"counterfoil/internal/core"
)

// B8: the candidate signs while HR Admin's void approval is still open.
// The system withdraws that approval with a receipt; it shows as
// withdrawn and can never be granted; the change is no longer pending.
func TestB8CompletedWithdrawsOpenVoidApproval(t *testing.T) {
	for _, kind := range []string{"withdrawal", "revision"} {
		t.Run(kind, func(t *testing.T) {
			e := newHookEnv(t)
			id, env := e.sent(t)
			if kind == "withdrawal" {
				if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
					t.Fatal(err)
				}
			} else {
				d := offerDraft()
				d.MonthlyGross = 133000
				if err := e.a.ReviseOffer(id, "dev", d); err != nil {
					t.Fatal(err)
				}
			}
			ap := openApproval(e.a, id)
			if ap == nil || !strings.HasPrefix(ap.StepID, "void@") {
				t.Fatalf("open approval %+v, want the void", ap)
			}
			e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
			got, _ := e.a.Approval(ap.ID)
			if got.Status != core.ApprovalWithdrawn {
				t.Fatalf("void approval %s, want withdrawn", got.Status)
			}
			if countReceipts(e.a, id, "approval.withdrawn") != 1 {
				t.Fatal("the withdrawal of the approval was not receipted once")
			}
			if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
				t.Fatal("a withdrawn approval was granted")
			}
			c, _ := e.a.Case(id)
			if factStr(c, "pending_action") != "" || factStr(c, "void_step") != "" {
				t.Fatalf("the %s is still pending", kind)
			}
			if st := stepStatus(e.a, id, ap.StepID); st != core.StepSkipped {
				t.Fatalf("%s = %q, want skipped", ap.StepID, st)
			}
			it := itemFor(e.a, id, "signature")
			if it == nil || it.OwnerID != "dev" {
				t.Fatalf("item %+v: want the named owner to decide", it)
			}
			if rec := e.envelopeRecord(t, env); rec["status"] != "completed" {
				t.Fatalf("envelope %v, want completed (nothing voided)", rec["status"])
			}
			if n := countReceipts(e.a, id, "mandate.issued"); n != 1 {
				t.Fatalf("mandates = %d, want 1 (only the send)", n)
			}
		})
	}
}
