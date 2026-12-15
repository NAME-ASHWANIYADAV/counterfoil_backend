package kernel

import (
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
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

// A target that keeps rate limiting past the settle window goes to a
// person: the intent is in doubt, never dropped and never sent blindly.
func TestRateLimitedPastSettleWindowGoesInDoubt(t *testing.T) {
	f := newFake(exitsFields, nil)
	for i := 0; i < 50; i++ {
		f.SendErrs = append(f.SendErrs, limited(10*time.Millisecond))
	}
	a, c, def := fakeExitApp(t, f, "EXIT-RL3")
	a.cfg.SettleWait = 20 * time.Millisecond // settle window: 80 ms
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
	f.SendErrs = []error{limited(time.Hour)}
	a, c, def := fakeExitApp(t, f, "EXIT-RL5")
	a.runEffect(c, def)
	a.ReconcilePending()
	in := onlyIntent(t, a)
	if in.State != core.IntentPending || f.SendCount != 1 {
		t.Fatalf("intent = %s, SendCount %d; want PENDING, one send", in.State, f.SendCount)
	}
}
