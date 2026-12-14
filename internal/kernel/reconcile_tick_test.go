package kernel

import (
	"context"
	"testing"
	"time"

	"counterfoil/internal/core"
)

// beginSentIntent records a PENDING intent for the exits asset ticket and
// sends it through the fake, as if the process lost the reply (a timeout)
// and never settled it.
func beginSentIntent(t *testing.T, a *App, c *core.Case, def StepDef) string {
	t.Helper()
	ad, spec, err := a.adapters.Resolve(def.Effect.Action)
	if err != nil {
		t.Fatal(err)
	}
	args := a.effectArgs(c, def)
	key := core.IntentKey(c.ID, def.ID, def.Effect.Action, spec.IdentityArgs(args))
	in, began, err := a.ledger.Begin(core.Intent{Key: key, CaseID: c.ID, StepID: def.ID,
		Action: def.Effect.Action, Target: ad.Name(), Args: args})
	if err != nil || !began {
		t.Fatalf("ledger begin: began=%v err=%v", began, err)
	}
	if _, err := ad.Send(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	return key
}

// A write left PENDING (for example after a timeout) is reconciled by the
// engine tick once it is older than the settle window, without a restart,
// and nothing is sent again.
func TestTickReconcilesStalePending(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-RT1")
	a.cfg.SettleWait = 20 * time.Millisecond
	key := beginSentIntent(t, a, c, def)

	time.Sleep(40 * time.Millisecond)
	a.Tick()

	got, _ := a.ledger.Get(key)
	if got.State != core.IntentCommitted {
		t.Fatalf("after tick state = %s, want COMMITTED (note: %s)", got.State, got.Note)
	}
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d, want 1", f.SendCount)
	}
	if n := receiptCount(t, a, "effect.reconciled"); n != 1 {
		t.Fatalf("effect.reconciled receipts = %d, want 1", n)
	}
}

// A PENDING intent younger than the settle window is left to its dispatch.
func TestTickLeavesFreshPending(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-RT2")
	a.cfg.SettleWait = time.Hour
	key := beginSentIntent(t, a, c, def)

	a.Tick()

	if got, _ := a.ledger.Get(key); got.State != core.IntentPending {
		t.Fatalf("state = %s, want PENDING (inside the settle window)", got.State)
	}
}

// The tick never reconciles an intent while its own dispatch holds it.
func TestTickSkipsIntentInFlight(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-RT3")
	a.cfg.SettleWait = 20 * time.Millisecond
	key := beginSentIntent(t, a, c, def)
	if !a.claimIntent(key) {
		t.Fatal("claim failed")
	}
	time.Sleep(40 * time.Millisecond)
	a.Tick()
	if got, _ := a.ledger.Get(key); got.State != core.IntentPending {
		t.Fatalf("state = %s, want PENDING while its dispatch holds it", got.State)
	}
	a.releaseIntent(key)
	a.Tick()
	if got, _ := a.ledger.Get(key); got.State != core.IntentCommitted {
		t.Fatalf("after release state = %s, want COMMITTED", got.State)
	}
}

// A dispatch that finds its own intent already held does not reconcile it
// a second time.
func TestRunEffectSkipsIntentHeldElsewhere(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-RT4")
	key := beginSentIntent(t, a, c, def)
	a.claimIntent(key)
	a.runEffect(c, def)
	if got, _ := a.ledger.Get(key); got.State != core.IntentPending {
		t.Fatalf("state = %s, want PENDING (another dispatch holds it)", got.State)
	}
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d, want 1", f.SendCount)
	}
}
