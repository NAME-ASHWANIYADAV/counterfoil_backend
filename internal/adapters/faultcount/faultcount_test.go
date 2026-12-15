package faultcount

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

// target is an in-memory system that keeps every record it is sent (a
// second send makes a second record). blind makes Find and ReadBack see
// nothing, as a target with no way to look up our reference would.
type target struct {
	mu    sync.Mutex
	recs  []string // refs, one per stored record
	blind bool
}

func (g *target) Name() string { return "counting" }
func (g *target) Contract() adapters.Contract {
	return adapters.Contract{Adapter: "counting", Mode: adapters.ModeStandin, Actions: map[string]adapters.ActionSpec{
		"x.create": {Idempotency: adapters.IdemSearchBeforeCreate, ReadBack: adapters.ReadBackByRef, Evidence: core.EvAttributed}}}
}
func (g *target) n(ref string) int {
	c := 0
	for _, r := range g.recs {
		if r == ref {
			c++
		}
	}
	return c
}
func (g *target) Find(_ context.Context, in core.Intent) (adapters.Record, bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.blind || g.n(core.Short(in.Key)) == 0 {
		return nil, false, nil
	}
	return adapters.Record{"id": core.Short(in.Key)}, true, nil
}
func (g *target) Send(_ context.Context, in core.Intent) (adapters.Reply, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.recs = append(g.recs, core.Short(in.Key))
	return adapters.Reply{Status: 201, ID: core.Short(in.Key)}, nil
}
func (g *target) ReadBack(_ context.Context, in core.Intent, _ adapters.Reply) (adapters.Verdict, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.blind || g.n(core.Short(in.Key)) == 0 {
		return adapters.Verdict{State: adapters.StateNotApplied}, nil
	}
	return adapters.Verdict{State: adapters.StateApplied, Evidence: core.EvAttributed}, nil
}
func (g *target) Health(context.Context) adapters.Health { return adapters.Health{OK: true} }
func (g *target) count() int                             { g.mu.Lock(); defer g.mu.Unlock(); return len(g.recs) }

func newTarget(blind bool) (*target, Target) {
	g := &target{blind: blind}
	return g, Target{
		Adapter: g,
		Double:  "in-memory counting target",
		Intent: func(i int) core.Intent {
			args := map[string]any{"n": float64(i)}
			return core.Intent{Key: core.IntentKey("C", "s", "x.create", args), Action: "x.create", Args: args}
		},
		Records: func() (int, error) { return g.count(), nil },
	}
}

func TestEveryModeNoDuplicateOnASeeingTarget(t *testing.T) {
	for _, mode := range Modes {
		_, tg := newTarget(false)
		r, err := Run(context.Background(), tg, mode, 10)
		if err != nil {
			t.Fatal(err)
		}
		if r.Runs != 10 || r.Duplicates != 0 || r.Converged != 10 || r.Missing != 0 {
			t.Errorf("%s: %+v", mode, r)
		}
		if mode == fault.FakeSuccessNoSend && (r.Lies != 10 || r.Caught != 10) {
			t.Errorf("fake success: lies %d caught %d, want 10 and 10", r.Lies, r.Caught)
		}
		if mode != fault.FakeSuccessNoSend && r.Lies != 0 {
			t.Errorf("%s counted lies: %+v", mode, r)
		}
	}
}

// A target the protocol cannot read is the case the counts exist for:
// a dropped reply then leads a person's retry to a second record, and the
// harness must report it rather than hide it.
func TestBlindTargetDuplicatesAreCounted(t *testing.T) {
	_, tg := newTarget(true)
	r, err := Run(context.Background(), tg, fault.DropReplyAfterSend, 5)
	if err != nil {
		t.Fatal(err)
	}
	if r.Duplicates != 5 {
		t.Fatalf("duplicates = %d, want 5: %+v", r.Duplicates, r)
	}
}

func TestSlowReadbackIsNotResent(t *testing.T) {
	g, tg := newTarget(false)
	r, err := Run(context.Background(), tg, fault.SlowReadback, 4)
	if err != nil {
		t.Fatal(err)
	}
	if r.Duplicates != 0 || g.count() != 4 || r.Unknown != 4 {
		t.Fatalf("slow read-back: %+v, records %d (each first read times out and is read again, never resent)", r, g.count())
	}
}

func TestUnknownModeRefused(t *testing.T) {
	_, tg := newTarget(false)
	if _, err := Run(context.Background(), tg, "explode", 1); err == nil {
		t.Fatal("unknown mode accepted")
	}
}

func TestMarker(t *testing.T) {
	r := Result{Adapter: "zoho_desk", Double: "httptest double", Mode: fault.DropReplyAfterSend, Runs: 20, Converged: 20}
	line := r.Marker()
	for _, want := range []string{"cfoil-fault ", "adapter=zoho_desk", "mode=drop_reply_after_send", "runs=20", "duplicates=0"} {
		if !strings.Contains(line, want) {
			t.Errorf("marker %q lacks %q", line, want)
		}
	}
	if fmt.Sprint(len(Modes)) != "4" {
		t.Fatalf("modes = %v", Modes)
	}
}

// The control for cfoil faults: the same runs against a target the
// protocol cannot read (no Find, no read-back). It shows the counts can
// see a duplicate; the adapters' rows are read against it.
func TestFaultCounts(t *testing.T) {
	for _, mode := range Modes {
		_, tg := newTarget(true)
		tg.Double = "control: in-memory target with no Find and no read-back"
		r, err := Run(context.Background(), tg, mode, Runs)
		if err != nil {
			t.Fatal(err)
		}
		r.Adapter = "control_blind"
		t.Log(r.Marker())
		if mode == fault.DropReplyAfterSend && r.Duplicates == 0 {
			t.Fatal("the control shows no duplicate under a dropped reply")
		}
	}
}
