package kernel

import (
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/mocksrv"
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
	drillEvidence(t, b)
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

// A flood of forged webhooks cannot fill the chain: at most one refusal
// receipt per 10-minute window, the rest counted into one aggregate
// receipt once the window closes, no per-body memory, and a valid signed
// webhook is still handled.
func TestForgedWebhookFloodBounded(t *testing.T) {
	e, clk := newSweepEnv(t)
	id, env := e.sent(t)
	refusals := func() (n, counted int) {
		for _, r := range e.a.Receipts(0, "") {
			if r.Action == "esign.webhook.refused" {
				n++
				c, _ := r.Data["count"].(float64)
				counted += int(c)
			}
		}
		return
	}
	for i := 0; i < 1000; i++ {
		body := []byte(fmt.Sprintf(`{"data":{"envelopeId":"%s","n":%d}}`, env, i))
		h := http.Header{}
		h.Set("X-DocuSign-Signature-1", mocksrv.ConnectSignature("wrong-key", body))
		if code, _ := e.a.ESignHook(body, h); code != 401 {
			t.Fatalf("forged post %d = %d", i, code)
		}
	}
	if n, _ := refusals(); n != 1 {
		t.Fatalf("refusal receipts in one window = %d, want 1", n)
	}
	// A valid signed webhook is still handled.
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	if stepStatus(e.a, id, "signature") != core.StepDone {
		t.Fatal("a valid webhook was not handled after the flood")
	}
	// The window closes: one aggregate receipt accounts for every refusal.
	clk.Set(sweepT0.Add(11 * time.Minute))
	e.a.Tick()
	n, counted := refusals()
	if n != 2 || counted != 1000 {
		t.Fatalf("after the window: %d receipts counting %d refusals, want 2 and 1000", n, counted)
	}
}

// A read that finds the envelope unchanged writes no receipt: the sweep
// receipt names what it read, and only a status change is receipted per
// envelope.
func TestEnvelopeReadReceiptOnlyOnChange(t *testing.T) {
	e, clk := newSweepEnv(t)
	id, env := e.sent(t)
	for _, m := range []int{0, 20, 40} {
		clk.Set(sweepT0.Add(time.Duration(m) * time.Minute))
		e.a.Tick()
	}
	if got := e.reads(t, env); got != 3 {
		t.Fatalf("reads = %d, want 3", got)
	}
	if n := countReceipts(e.a, id, "esign.envelope.read"); n != 0 {
		t.Fatalf("read receipts for an unchanged envelope = %d, want 0", n)
	}
	if n := countAction(e.a, "esign.sweep"); n != 3 {
		t.Fatalf("sweep receipts = %d, want 3", n)
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=delivered&webhook=none")
	clk.Set(sweepT0.Add(60 * time.Minute))
	e.a.Tick()
	if n := countReceipts(e.a, id, "esign.envelope.read"); n != 1 {
		t.Fatalf("read receipts after a status change = %d, want 1", n)
	}
}

// signedHook posts a verified Connect message claiming status for env.
func (e *hookEnv) signedHook(t *testing.T, env, status, changed string) int {
	t.Helper()
	body := []byte(`{"event":"envelope-` + status + `","data":{"envelopeId":"` + env +
		`","envelopeSummary":{"status":"` + status + `","statusChangedDateTime":"` + changed + `"}}}`)
	h := http.Header{}
	h.Set("X-DocuSign-Signature-1", mocksrv.ConnectSignature(testConnectKey, body))
	code, _ := e.a.ESignHook(body, h)
	return code
}

// A webhook prompts a read only within the per-envelope 15-minute budget,
// unless it reports a status change, which is read at once.
func TestWebhookReadRespectsBudget(t *testing.T) {
	e, clk := newSweepEnv(t)
	_, env := e.sent(t)
	e.a.Tick() // T0: sweep read 1
	clk.Set(sweepT0.Add(5 * time.Minute))
	if code := e.signedHook(t, env, "sent", "2026-12-15T09:05:00Z"); code != 200 {
		t.Fatalf("code %d", code)
	}
	if got := e.reads(t, env); got != 1 {
		t.Fatalf("a webhook with no status change read inside the budget: reads = %d, want 1", got)
	}
	clk.Set(sweepT0.Add(6 * time.Minute))
	if code := e.signedHook(t, env, "delivered", "2026-12-15T09:06:00Z"); code != 200 {
		t.Fatalf("code %d", code)
	}
	if got := e.reads(t, env); got != 2 {
		t.Fatalf("a webhook reporting a status change was not read: reads = %d, want 2", got)
	}
	clk.Set(sweepT0.Add(25 * time.Minute))
	e.signedHook(t, env, "sent", "2026-12-15T09:25:00Z")
	if got := e.reads(t, env); got != 3 {
		t.Fatalf("a webhook past the budget was not read: reads = %d, want 3", got)
	}
}

// The budget survives a restart for webhook reads too: a webhook-prompted
// read is on record, so the restarted sweep does not poll early.
func TestWebhookReadBudgetSurvivesRestart(t *testing.T) {
	e, clk := newSweepEnv(t)
	_, env := e.sent(t)
	clk.Set(sweepT0.Add(time.Minute))
	e.signedHook(t, env, "delivered", "2026-12-15T09:01:00Z") // read 1, status claimed changed
	cfg := e.a.Config()
	if err := e.a.Close(); err != nil {
		t.Fatal(err)
	}
	clk.Set(sweepT0.Add(10 * time.Minute))
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	drillEvidence(t, b)
	b.Tick()
	if got := e.reads(t, env); got != 1 {
		t.Fatalf("restart polled early: reads = %d, want 1", got)
	}
}
