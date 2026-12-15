package kernel

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// I13: every effect receipt says whether its system is a stand-in or the
// real one, so a reader of the record can tell.
func TestEffectReceiptsCarryMode(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.SendErrs = []error{limited(30 * time.Millisecond)}
	a, c, def := fakeExitApp(t, f, "EXIT-MODE1")
	a.runEffect(c, def)
	time.Sleep(60 * time.Millisecond)
	a.cfg.SettleWait = time.Millisecond
	a.reconcileStale()
	seen := map[string]bool{}
	for _, r := range a.Receipts(0, c.ID) {
		if !strings.HasPrefix(r.Action, "effect.") {
			continue
		}
		seen[r.Action] = true
		if r.Data["mode"] != adapters.ModeStandin || r.Data["adapter"] != f.Name() {
			t.Errorf("%s receipt: mode %v adapter %v", r.Action, r.Data["mode"], r.Data["adapter"])
		}
	}
	for _, k := range []string{"effect.dispatched", "effect.queued", "effect.retried", "effect.readback"} {
		if !seen[k] {
			t.Errorf("no %s receipt", k)
		}
	}
}

// AdapterStatus lists each bound family with its adapter, mode and health.
func TestAdapterStatusPerFamily(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, _, _ := fakeExitApp(t, f, "EXIT-MODE2")
	st := a.AdapterStatus(context.Background())
	if len(st) != 1 || st[0].Family != "itsm" || st[0].Adapter != f.Name() || st[0].Mode != adapters.ModeStandin || !st[0].OK {
		t.Fatalf("status = %+v", st)
	}
	if m := a.Modes(); len(m) != 1 || m[0].Mode != adapters.ModeStandin {
		t.Fatalf("modes = %+v", m)
	}
}

// realOnly is a real-mode adapter with no direct read: a live read under
// its binding must not quietly read the stand-ins instead.
type realOnly struct{ adapters.Adapter }

func (r realOnly) Contract() adapters.Contract {
	c := r.Adapter.Contract()
	c.Mode = adapters.ModeReal
	return c
}

func TestLiveReadsGoThroughTheBoundAdapter(t *testing.T) {
	f := newFake(exitsFields, nil)
	f.Spec.Actions["directory.disable"] = f.Spec.Actions["itsm.ticket.create"]
	b := adapters.Bindings{Format: adapters.BindingsFormat, Families: map[string]string{"directory": "fake", "itsm": "fake"}}
	reg := adapters.NewRegistry(b)
	if err := reg.Register(realOnly{f}); err != nil {
		t.Fatal(err)
	}
	a := newFakeApp(t, reg, t.TempDir())
	_, err := a.LiveDirectory("asha.verma@cfoil.example")
	if err == nil || !strings.Contains(err.Error(), "no direct read") {
		t.Fatalf("err = %v, want a refusal to read the stand-ins under a real binding", err)
	}
	if _, found, err := a.LiveDirectoryLookup("asha.verma@cfoil.example"); found || err == nil {
		t.Fatalf("lookup: found=%v err=%v; must be unknown, never absent", found, err)
	}
	if errors.Is(err, adapters.ErrNotFound) {
		t.Fatal("an unreadable target was reported as absent")
	}
	_ = core.Short
}
