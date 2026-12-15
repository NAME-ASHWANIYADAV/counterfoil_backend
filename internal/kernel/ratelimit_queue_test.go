package kernel

import (
	"errors"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

func limited(d time.Duration) error {
	return &oauth.RateLimited{RetryAfter: d, Detail: "the target answered 429 Too Many Requests"}
}

// A send the target rate limited did nothing: the intent stays PENDING
// with a not-before time from Retry-After, no person is asked, and the
// tick leaves it alone until then (I3).
func TestRateLimitedSendIsQueued(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(400 * time.Millisecond)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL1")

	before := time.Now()
	a.runEffect(c, def)

	in := onlyIntent(t, a)
	if in.State != core.IntentPending {
		t.Fatalf("intent = %s, want PENDING (note: %s)", in.State, in.Note)
	}
	if in.NotBefore.Before(before.Add(350*time.Millisecond)) || in.QueuedAt.IsZero() {
		t.Fatalf("not_before = %v, queued_at = %v; want about Retry-After from now", in.NotBefore, in.QueuedAt)
	}
	if n := len(a.InDoubt(true)); n != 0 {
		t.Fatalf("in-doubt items = %d, want 0", n)
	}
	if n := receiptCount(t, a, "effect.queued"); n != 1 {
		t.Fatalf("effect.queued receipts = %d, want 1", n)
	}
	a.cfg.SettleWait = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	a.reconcileStale() // before not_before: nothing happens
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d before not_before, want 1", f.SendCount)
	}

	time.Sleep(time.Until(in.NotBefore) + 20*time.Millisecond)
	a.reconcileStale()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentCommitted {
		t.Fatalf("after Retry-After intent = %s, want COMMITTED (note: %s)", got.State, got.Note)
	}
	if f.SendCount != 2 || f.Count() != 1 {
		t.Fatalf("SendCount = %d, records = %d; want 2 sends and one record", f.SendCount, f.Count())
	}
	if st := mustCase(t, a, c.ID).Steps["asset_ticket"]; st.Status != core.StepDone {
		t.Fatalf("step = %s, want done", st.Status)
	}
}

// The queued retry finds before it sends: a record carrying our
// reference is committed and nothing is sent again.
func TestRateLimitedRetryFindsBeforeSending(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(50 * time.Millisecond)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL2")
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	f.Records[core.Short(in.Key)] = adapters.Record{"ref": core.Short(in.Key), "id": "fake-landed", "args": in.Args}

	time.Sleep(time.Until(in.NotBefore) + 20*time.Millisecond)
	a.reconcileStale()

	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentCommitted || got.ExternalRef != "fake-landed" {
		t.Fatalf("intent = %s ref %q, want COMMITTED fake-landed (note: %s)", got.State, got.ExternalRef, got.Note)
	}
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d, want 1: the retry sent again", f.SendCount)
	}
	if n := receiptCount(t, a, "effect.found_existing"); n != 1 {
		t.Fatalf("effect.found_existing = %d, want 1", n)
	}
}

// A target that keeps rate limiting past the queue window goes to a
// person: the intent is in doubt, never dropped and never sent blindly.
func TestRateLimitedPastQueueWindowGoesInDoubt(t *testing.T) {
	f := newFake(exitsFields, nil)
	for i := 0; i < 50; i++ {
		f.SendErrs = append(f.SendErrs, limited(10*time.Millisecond))
	}
	a, c, def := fakeExitApp(t, f, "EXIT-RL3")
	a.cfg.QueueWindow = 80 * time.Millisecond
	a.runEffect(c, def)
	in := onlyIntent(t, a)

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, _ := a.ledger.Get(in.Key)
		if got.State != core.IntentPending {
			break
		}
		time.Sleep(15 * time.Millisecond)
		a.reconcileStale()
	}
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentInDoubt || !strings.Contains(got.Note, "rate limited") {
		t.Fatalf("intent = %s (note: %s), want IN_DOUBT for a lasting rate limit", got.State, got.Note)
	}
	if f.SendCount < 2 || f.Count() != 0 {
		t.Fatalf("SendCount = %d, records = %d", f.SendCount, f.Count())
	}
	if openItemOn(a, c.ID, "asset_ticket") == nil {
		t.Fatal("no in-doubt item for a person")
	}
}

// A rate-limited look before sending sent nothing either: it is queued
// the same way, whatever the effect's retry safety.
func TestRateLimitedFindIsQueued(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.FindErrs = []error{limited(50 * time.Millisecond)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL4")
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	if in.State != core.IntentPending || in.NotBefore.IsZero() || f.SendCount != 0 {
		t.Fatalf("intent = %s not_before %v, SendCount %d; want PENDING, queued, nothing sent", in.State, in.NotBefore, f.SendCount)
	}
	time.Sleep(time.Until(in.NotBefore) + 20*time.Millisecond)
	a.reconcileStale()
	if got, _ := a.ledger.Get(in.Key); got.State != core.IntentCommitted || f.SendCount != 1 {
		t.Fatalf("intent = %s, SendCount %d; want COMMITTED after one send", got.State, f.SendCount)
	}
}

// A restart before not_before leaves the queued intent alone.
func TestReconcilePendingLeavesQueuedIntent(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(time.Minute)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL5")
	a.runEffect(c, def)
	a.ReconcilePending()
	in := onlyIntent(t, a)
	if in.State != core.IntentPending || f.SendCount != 1 {
		t.Fatalf("intent = %s, SendCount %d; want PENDING, one send", in.State, f.SendCount)
	}
}

// Retry-After is the target's to set: a wait past the queue window puts
// the intent in doubt at once, and nothing is queued for hours.
func TestRetryAfterPastQueueWindowIsInDoubtAtOnce(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(24 * time.Hour)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL6")
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	if in.State != core.IntentInDoubt || in.Queued || !in.NotBefore.IsZero() {
		t.Fatalf("intent = %s queued=%v not_before=%v; want IN_DOUBT and out of the queue", in.State, in.Queued, in.NotBefore)
	}
	if openItemOn(a, c.ID, "asset_ticket") == nil || f.SendCount != 1 {
		t.Fatalf("in-doubt item missing or SendCount = %d", f.SendCount)
	}
}

// The tick escalates a queued intent past the queue window whatever its
// not-before time says.
func TestQueuedPastWindowEscalatesRegardlessOfNotBefore(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(time.Minute)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL7")
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	a.cfg.QueueWindow = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	a.reconcileStale()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentInDoubt || got.Queued || f.SendCount != 1 {
		t.Fatalf("intent = %s queued=%v SendCount=%d; want IN_DOUBT, nothing sent again", got.State, got.Queued, f.SendCount)
	}
	if openItemOn(a, c.ID, "asset_ticket") == nil {
		t.Fatal("no in-doubt item")
	}
}

// The kill switch turned on while the intent waited: the queued retry is
// gated again and sends nothing.
func TestQueuedRetryIsGatedAgain(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(30 * time.Millisecond)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL8")
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	if err := a.SetKillSwitch("dev", true, "all"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Until(in.NotBefore) + 20*time.Millisecond)
	a.reconcileStale()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentInDoubt || got.Queued || f.SendCount != 1 {
		t.Fatalf("intent = %s queued=%v SendCount=%d; want IN_DOUBT, nothing sent", got.State, got.Queued, f.SendCount)
	}
	if !strings.Contains(got.Note, "kill switch") || receiptCount(t, a, "effect.refused") != 1 {
		t.Fatalf("note %q; want the gate's refusal receipted", got.Note)
	}
}

// The gate's other checks for a queued request: a recipient no longer on
// the allowlist, and a reserved action whose mandate is gone, expired,
// revoked or bound to other bytes.
func TestQueuedRefusalChecks(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, newFake(exitsFields, nil), "itsm"), t.TempDir())
	openTestCase(t, a, "C1", "exits", exitEmp)
	openTestCase(t, a, "C2", "exits", exitEmp)
	mail := core.Intent{Key: "k1", CaseID: "C1", Action: "mail.send", Args: map[string]any{"email": "someone@outside.invalid"}}
	if why := a.queuedRefusal(mail, adapters.ActionSpec{WriteFields: []string{"email"}}); why == "" {
		t.Fatal("a mail to a recipient off the allowlist passed the queued gate")
	}
	var reserved string
	for _, act := range []string{"payroll.release", "esign.envelope.create", "payroll.stage"} {
		if _, ok := a.Reserved(act); ok {
			reserved = act
			break
		}
	}
	if reserved == "" {
		t.Skip("no reserved action in the policy")
	}
	def, _ := a.Reserved(reserved)
	args := map[string]any{"amount_inr": 100.0}
	spec := adapters.ActionSpec{WriteFields: []string{"amount_inr"}}
	in := core.Intent{Key: "k2", CaseID: "C2", Action: reserved, Args: args, MandateID: "M-1"}
	if why := a.queuedRefusal(in, spec); !strings.Contains(why, "no valid mandate") {
		t.Fatalf("missing mandate: %q", why)
	}
	put := func(m core.Mandate) {
		a.mu.Lock()
		a.mandates[m.ID] = &m
		a.mu.Unlock()
	}
	good := core.Mandate{ID: "M-1", CaseID: "C2", ReservedID: def.ID, RequestHash: core.MustHashCanon(Envelope(reserved, args)),
		ExpiresAt: time.Now().Add(time.Hour), UsedAt: time.Now()}
	put(good)
	if why := a.queuedRefusal(in, spec); why != "" {
		t.Fatalf("a valid used mandate for these bytes was refused: %q", why)
	}
	exp := good
	exp.ExpiresAt = time.Now().Add(-time.Minute)
	put(exp)
	if why := a.queuedRefusal(in, spec); !strings.Contains(why, "expired") {
		t.Fatalf("expired mandate: %q", why)
	}
	other := good
	other.RequestHash = "different"
	put(other)
	if why := a.queuedRefusal(in, spec); !strings.Contains(why, "no longer matches") {
		t.Fatalf("changed bytes: %q", why)
	}
	put(good)
	_ = a.emit(core.Receipt{CaseID: "C2", Action: "mandate.revoked", ActorType: "system", ActorID: "gate",
		Data: map[string]any{"mandate_id": "M-1", "reason": "test"}})
	if why := a.queuedRefusal(in, spec); !strings.Contains(why, "revoked") {
		t.Fatalf("revoked mandate: %q", why)
	}
}

// A queued retry that was sent and then hit a transport error is out of
// the queue: the later reconcile reads back before any re-send, and the
// queue fields are cleared once it settles.
func TestQueueFieldsClearedAfterTheRetrySends(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(30 * time.Millisecond), errors.New("connection reset")}
	a, c, def := fakeExitApp(t, f, "EXIT-RL9")
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	time.Sleep(time.Until(in.NotBefore) + 20*time.Millisecond)
	a.reconcileStale()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentCommitted || got.Queued || !got.NotBefore.IsZero() || !got.QueuedAt.IsZero() {
		t.Fatalf("intent = %s queued=%v not_before=%v queued_at=%v; want COMMITTED with the queue cleared",
			got.State, got.Queued, got.NotBefore, got.QueuedAt)
	}
	if f.Count() != 1 {
		t.Fatalf("records = %d, want 1", f.Count())
	}
}

// queuedOffer starts an offer whose reserved envelope send the target rate
// limits: the intent waits in the queue holding its (used) mandate.
func queuedOffer(t *testing.T) (*App, *adaptertest.Fake, string, core.Intent) {
	t.Helper()
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a, f := newOfferApp(t)
	f.SendErrs = []error{limited(150 * time.Millisecond)}
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, a, id)
	var in core.Intent
	waitFor(t, "the envelope send queued", func() bool {
		for _, x := range a.ledger.All() {
			if x.CaseID == id && x.Queued {
				in = x
				return true
			}
		}
		return false
	})
	if in.MandateID == "" {
		t.Fatal("the queued reserved send holds no mandate")
	}
	return a, f, id, in
}

// Revoking a case's mandates stops a queued reserved send, though its
// mandate was already consumed when the intent began.
func TestRevokedMandateStopsQueuedSend(t *testing.T) {
	a, f, id, in := queuedOffer(t)
	a.revokeMandates(id, "the offer was edited")
	time.Sleep(time.Until(in.NotBefore) + 30*time.Millisecond)
	a.reconcileStale()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentInDoubt || f.SendCount != 1 {
		t.Fatalf("intent = %s (note %s), SendCount %d; want IN_DOUBT and nothing sent again", got.State, got.Note, f.SendCount)
	}
	if !strings.Contains(got.Note, "revoked") {
		t.Fatalf("note %q, want the revocation named", got.Note)
	}
}

// A case closed while its send waited sends nothing.
func TestClosedCaseStopsQueuedSend(t *testing.T) {
	a, f, id, in := queuedOffer(t)
	_ = a.emit(core.Receipt{CaseID: id, Action: "case.closed", ActorType: "system", ActorID: "test",
		Data: map[string]any{"note": "withdrawn"}})
	if c, _ := a.Case(id); c.Status == core.CaseOpen {
		t.Skip("case.closed does not close the case in this build")
	}
	time.Sleep(time.Until(in.NotBefore) + 30*time.Millisecond)
	a.reconcileStale()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentInDoubt || f.SendCount != 1 {
		t.Fatalf("intent = %s (note %s), SendCount %d; want IN_DOUBT and nothing sent again", got.State, got.Note, f.SendCount)
	}
}

// A target that has no idempotency key of its own (search_before_create)
// is kept from a duplicate only by Find. When Find fails, nothing is sent,
// whatever the step's retry_safe says: an earlier send may have landed.
// The intent waits PENDING for the reconciler's read-back.
func TestFindErrorOnSearchBeforeCreateSendsNothing(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.FindErrs = []error{errors.New("search answered 500")}
	a, c, def := fakeExitApp(t, f, "EXIT-FE1")
	if !def.Effect.RetrySafe {
		t.Fatal("the step must be retry-safe for this test")
	}
	a.runEffect(c, def)
	in := onlyIntent(t, a)
	if f.SendCount != 0 {
		t.Fatalf("SendCount = %d after a failed find, want 0", f.SendCount)
	}
	if in.State != core.IntentPending {
		t.Fatalf("intent = %s (note: %s), want PENDING for the reconciler", in.State, in.Note)
	}
	// The reconciler reads back by our reference before any send: a
	// record that landed earlier is committed, nothing is sent again.
	f.Records[core.Short(in.Key)] = adapters.Record{"ref": core.Short(in.Key), "id": "fake-landed", "args": in.Args}
	a.ReconcilePending()
	got, _ := a.ledger.Get(in.Key)
	if got.State != core.IntentCommitted || f.SendCount != 0 {
		t.Fatalf("after reconcile intent = %s, SendCount = %d (note: %s)", got.State, f.SendCount, got.Note)
	}
}
