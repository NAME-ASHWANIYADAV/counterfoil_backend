package kernel

import (
	"sync"
	"testing"
	"time"

	"counterfoil/internal/core"
)

// testClock is the kernel's interval clock, moved by hand.
type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *testClock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

var sweepT0 = time.Date(2026, 12, 15, 9, 0, 0, 0, time.UTC)

func newSweepEnv(t *testing.T) (*hookEnv, *testClock) {
	t.Helper()
	clk := &testClock{t: sweepT0}
	e := newHookEnvWith(t, func(c *Config) { c.Now = clk.Now })
	return e, clk
}

func (e *hookEnv) reads(t *testing.T, env string) int {
	t.Helper()
	m, _ := esignStats(t, e.mocks)["status_reads"].(map[string]any)
	n, _ := m[env].(float64)
	return int(n)
}

// B2: the completion webhook is lost. The sweep, every 20 minutes, reads
// the envelope back and the offer converges.
func TestB2LostWebhookSweepConverges(t *testing.T) {
	e, clk := newSweepEnv(t)
	id, env := e.sent(t)
	e.a.Tick() // first sweep at T0: one read, still sent
	if got := e.reads(t, env); got != 1 {
		t.Fatalf("reads after the first sweep = %d, want 1", got)
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed&webhook=none")
	clk.Set(sweepT0.Add(10 * time.Minute))
	e.a.Tick()
	if stepStatus(e.a, id, "signature") != core.StepRunning || e.reads(t, env) != 1 {
		t.Fatal("swept before 20 minutes had passed")
	}
	clk.Set(sweepT0.Add(20 * time.Minute))
	e.a.Tick()
	if stepStatus(e.a, id, "signature") != core.StepDone {
		t.Fatal("the sweep did not converge on the lost webhook")
	}
	if got := e.reads(t, env); got != 2 {
		t.Fatalf("reads = %d, want 2", got)
	}
}

// B10: no envelope is polled more than once per 15 minutes, whether the
// last read came from a sweep or a webhook, and however often the tick
// runs.
func TestB10AtMostOncePer15Minutes(t *testing.T) {
	e, clk := newSweepEnv(t)
	_, env := e.sent(t)
	e.a.Tick() // T0: read 1
	clk.Set(sweepT0.Add(10 * time.Minute))
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=delivered") // webhook: read 2 at T+10
	for m := 11; m <= 24; m++ {
		clk.Set(sweepT0.Add(time.Duration(m) * time.Minute))
		e.a.Tick() // the sweep at T+20 skips: read 10 minutes ago
	}
	if got := e.reads(t, env); got != 2 {
		t.Fatalf("reads by T+24 = %d, want 2", got)
	}
	clk.Set(sweepT0.Add(40 * time.Minute))
	e.a.Tick() // next sweep: 30 minutes since the last read
	if got := e.reads(t, env); got != 3 {
		t.Fatalf("reads by T+40 = %d, want 3", got)
	}
}

// The sweep's timing survives a restart: it is rebuilt from receipts, so
// a restart does not poll an envelope early.
func TestSweepTimingSurvivesRestart(t *testing.T) {
	e, clk := newSweepEnv(t)
	_, env := e.sent(t)
	e.a.Tick() // T0: read 1
	cfg := e.a.Config()
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}
	clk.Set(sweepT0.Add(5 * time.Minute))
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	b.Tick()
	if got := e.reads(t, env); got != 1 {
		t.Fatalf("restart polled early: reads = %d, want 1", got)
	}
	clk.Set(sweepT0.Add(20 * time.Minute))
	b.Tick()
	if got := e.reads(t, env); got != 2 {
		t.Fatalf("reads after the restart's sweep = %d, want 2", got)
	}
}
