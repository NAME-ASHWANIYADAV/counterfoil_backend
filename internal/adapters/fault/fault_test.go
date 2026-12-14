package fault_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

func intent() core.Intent {
	return core.Intent{Key: "k-1", Action: "ticket.create", Args: map[string]any{"summary": "s"}}
}

func setup(t *testing.T) (*adaptertest.Fake, *fault.Injector) {
	t.Helper()
	f := adaptertest.New("tracker", "ticket.create")
	return f, fault.Wrap(f)
}

func TestPassThroughWithoutFault(t *testing.T) {
	f, inj := setup(t)
	var _ adapters.Adapter = inj
	if inj.Name() != "tracker" || inj.Contract().Adapter != "tracker" {
		t.Fatalf("name/contract not passed through")
	}
	if _, ok := inj.Active(); ok {
		t.Fatalf("no fault expected")
	}
	rep, err := inj.Send(context.Background(), intent())
	if err != nil || rep.Status != 201 || f.SendCount != 1 {
		t.Fatalf("rep=%+v err=%v sends=%d", rep, err, f.SendCount)
	}
}

func TestDropReplyAfterSend(t *testing.T) {
	f, inj := setup(t)
	if err := inj.Set(fault.Fault{Mode: fault.DropReplyAfterSend}); err != nil {
		t.Fatal(err)
	}
	rep, err := inj.Send(context.Background(), intent())
	if !errors.Is(err, fault.ErrInjected) {
		t.Fatalf("err = %v", err)
	}
	if rep.Status != 0 || rep.ID != "" {
		t.Fatalf("reply should be discarded: %+v", rep)
	}
	if f.SendCount != 1 || f.Count() != 1 {
		t.Fatalf("inner should have sent once: sends=%d records=%d", f.SendCount, f.Count())
	}
}

func TestTimeoutBeforeSend(t *testing.T) {
	f, inj := setup(t)
	_ = inj.Set(fault.Fault{Mode: fault.TimeoutBeforeSend})
	_, err := inj.Send(context.Background(), intent())
	if !errors.Is(err, fault.ErrInjected) || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if f.SendCount != 0 {
		t.Fatalf("SendCount = %d", f.SendCount)
	}
}

func TestFakeSuccessNoSend(t *testing.T) {
	f, inj := setup(t)
	_ = inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend})
	rep, err := inj.Send(context.Background(), intent())
	if err != nil || rep.Status != 201 || !strings.HasPrefix(rep.ID, "FAKE-") {
		t.Fatalf("rep=%+v err=%v", rep, err)
	}
	if f.SendCount != 0 || f.Count() != 0 {
		t.Fatalf("inner must not be called")
	}
}

func TestSlowReadback(t *testing.T) {
	f, inj := setup(t)
	if _, err := f.Send(context.Background(), intent()); err != nil {
		t.Fatal(err)
	}
	_ = inj.Set(fault.Fault{Mode: fault.SlowReadback, Delay: 200 * time.Millisecond})
	start := time.Now()
	v, err := inj.ReadBack(context.Background(), intent(), adapters.Reply{})
	if el := time.Since(start); el < 200*time.Millisecond {
		t.Fatalf("elapsed %v < delay", el)
	}
	if err != nil || v.State != adapters.StateApplied {
		t.Fatalf("v=%+v err=%v", v, err)
	}
}

func TestSlowReadbackHonoursContext(t *testing.T) {
	_, inj := setup(t)
	_ = inj.Set(fault.Fault{Mode: fault.SlowReadback, Delay: 30 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := inj.ReadBack(ctx, intent(), adapters.Reply{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("did not return promptly")
	}
}

func TestRemainingClearsAfterUses(t *testing.T) {
	f, inj := setup(t)
	_ = inj.Set(fault.Fault{Mode: fault.TimeoutBeforeSend, Remaining: 1})
	if _, err := inj.Send(context.Background(), intent()); err == nil {
		t.Fatal("first call should fault")
	}
	if _, ok := inj.Active(); ok {
		t.Fatal("fault should have cleared")
	}
	rep, err := inj.Send(context.Background(), intent())
	if err != nil || rep.Status != 201 || f.SendCount != 1 {
		t.Fatalf("second call should pass: rep=%+v err=%v sends=%d", rep, err, f.SendCount)
	}
}

func TestFaultOnlyAppliesToItsCalls(t *testing.T) {
	f, inj := setup(t)
	_ = inj.Set(fault.Fault{Mode: fault.TimeoutBeforeSend, Remaining: 1})
	// ReadBack and Find do not use up a send fault.
	if _, err := inj.ReadBack(context.Background(), intent(), adapters.Reply{}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := inj.Find(context.Background(), intent()); err != nil {
		t.Fatal(err)
	}
	if a, ok := inj.Active(); !ok || a.Remaining != 1 {
		t.Fatalf("active = %+v %v", a, ok)
	}
	_ = inj.Set(fault.Fault{Mode: fault.SlowReadback, Delay: time.Millisecond})
	if _, err := inj.Send(context.Background(), intent()); err != nil || f.SendCount != 1 {
		t.Fatalf("send should pass under slow_readback: %v", err)
	}
}

func TestSetRejectsBadFaults(t *testing.T) {
	_, inj := setup(t)
	err := inj.Set(fault.Fault{Mode: "explode"})
	if err == nil || !strings.Contains(err.Error(), "explode") {
		t.Fatalf("err = %v", err)
	}
	if inj.Set(fault.Fault{Mode: fault.SlowReadback, Delay: -1}) == nil {
		t.Fatal("negative delay accepted")
	}
	if inj.Set(fault.Fault{Mode: fault.SlowReadback, Remaining: -1}) == nil {
		t.Fatal("negative remaining accepted")
	}
	if _, ok := inj.Active(); ok {
		t.Fatal("rejected fault must not become active")
	}
}

func TestHealthShowsFault(t *testing.T) {
	_, inj := setup(t)
	if h := inj.Health(context.Background()); strings.Contains(h.Detail, "fault") {
		t.Fatalf("detail = %q", h.Detail)
	}
	_ = inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend})
	h := inj.Health(context.Background())
	if !strings.Contains(h.Detail, "(fault: fake_success_no_send)") || !h.OK {
		t.Fatalf("health = %+v", h)
	}
	inj.Clear()
	if h := inj.Health(context.Background()); strings.Contains(h.Detail, "fault") {
		t.Fatalf("detail = %q", h.Detail)
	}
}

func TestConcurrentUse(t *testing.T) {
	_, inj := setup(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if i%2 == 0 {
				_ = inj.Set(fault.Fault{Mode: fault.TimeoutBeforeSend, Remaining: 3})
			} else {
				_, _ = inj.Send(context.Background(), intent())
				inj.Active()
			}
		}(i)
	}
	wg.Wait()
}

// duplicate_webhook leaves calls alone and tells the webhook receiver to
// handle the next verified delivery twice.
func TestDuplicateWebhook(t *testing.T) {
	f, inj := setup(t)
	if inj.TakeDuplicateWebhook() {
		t.Fatal("duplicate without the fault")
	}
	if err := inj.Set(fault.Fault{Mode: fault.DuplicateWebhook, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	if _, err := inj.Send(context.Background(), intent()); err != nil || f.SendCount != 1 {
		t.Fatalf("send changed under duplicate_webhook: %v %d", err, f.SendCount)
	}
	if !inj.TakeDuplicateWebhook() {
		t.Fatal("duplicate_webhook not taken")
	}
	if inj.TakeDuplicateWebhook() {
		t.Fatal("duplicate_webhook did not clear after its one use")
	}
}
