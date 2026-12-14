package kernel

import (
	"strings"
	"testing"

	"counterfoil/internal/core"
)

func (e *exitEnv) myndInput(t *testing.T) string {
	t.Helper()
	in, ok := e.a.committedIntent(e.caseID, "ff_stage")
	if !ok || in.Target != "mynd_payroll" || !strings.HasPrefix(in.ExternalRef, "FFI-") {
		t.Fatalf("ff_stage intent = %+v, %v; want committed through mynd_payroll", in, ok)
	}
	return in.ExternalRef
}

func (e *exitEnv) myndStatus(t *testing.T, id, status, reason string) {
	t.Helper()
	if code := mockPost(t, e.srv, "/mynd/admin/ff-inputs/"+id+"/status", map[string]any{"status": status, "reason": reason}); code != 200 {
		t.Fatalf("MYND status %s: %d", status, code)
	}
}

func (e *exitEnv) releaseFF(t *testing.T) {
	t.Helper()
	e.waitStep(t, "ff_approve", core.StepWaiting)
	for _, ap := range e.a.ApprovalsFor("kavita") {
		if ap.CaseID == e.caseID && ap.Status == core.ApprovalOpen {
			if ap.Request["args"].(map[string]any)["input_id"] != e.myndInput(t) {
				t.Fatalf("RSV-6 request does not bind the MYND input: %v", ap.Request)
			}
			if err := e.a.DecideApproval(ap.ID, "kavita", "3307", true, nil, "checked"); err != nil {
				t.Fatal(err)
			}
			e.waitStep(t, "ff_approve", core.StepDone)
			return
		}
	}
	t.Fatal("no RSV-6 approval for the payroll owner")
}

// 6.2a: payroll is bound to the MYND stand-in. The F&F input is staged
// with our reference, released only under the RSV-6 mandate, and the
// final-wages clock closes only when MYND's own record shows Paid with a
// statement number. Receipts name the stand-in.
func TestFFThroughMYNDStandin(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.toFF(t)
	id := e.myndInput(t)
	for _, r := range e.a.Receipts(0, e.caseID) {
		if r.Action == "effect.dispatched" && r.StepID == "ff_stage" &&
			(r.Data["adapter"] != "mynd_payroll" || r.Data["mode"] != "standin") {
			t.Fatalf("dispatch receipt = %v", r.Data)
		}
	}
	e.a.Tick()
	if s := e.step("ff_status"); s != core.StepRunning {
		t.Fatalf("ff_status = %s, want running", s)
	}
	e.releaseFF(t)
	wages := e.obligation("OB-" + e.caseID + "-wages")
	if wages.Status == core.ClockClosed {
		t.Fatal("the wages clock closed on the release, before MYND shows Paid")
	}
	e.myndStatus(t, id, "Paid", "")
	e.a.Tick()
	e.waitStep(t, "ff_status", core.StepDone)
	if ob := e.obligation("OB-" + e.caseID + "-wages"); ob.Status != core.ClockClosed {
		t.Fatalf("wages clock after Paid = %s", ob.Status)
	}
	paid := receiptsOfAction(e.a, "payment.paid")
	if len(paid) != 1 || paid[0].Evidence != core.EvAttributed || str(paid[0].Data, "statement_no") == "" ||
		!strings.Contains(str(paid[0].Data, "source"), "stand-in") {
		t.Fatalf("payment.paid = %+v", paid)
	}
}

// D13: MYND rejects the F&F input (a missing bank detail). The F&F owner
// gets an item with MYND's reason; the two-working-day clock keeps running
// and stays visible, and the kill switch does not pause it. A corrected
// input goes on to Paid.
func TestD13MYNDRejectsFFInput(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.toFF(t)
	id := e.myndInput(t)
	e.myndStatus(t, id, "Rejected", "missing bank detail")
	e.a.Tick()
	e.a.Tick() // one item per rejection, not one per tick
	var items []*core.InDoubtItem
	for _, it := range e.a.InDoubt(true) {
		if it.CaseID == e.caseID && strings.Contains(it.Reason, "Rejected") {
			items = append(items, it)
		}
	}
	if len(items) != 1 || items[0].OwnerID != "kavita" || !strings.Contains(items[0].Reason, "missing bank detail") ||
		!strings.Contains(items[0].Reason, "clock keeps running") {
		t.Fatalf("items = %+v", items)
	}
	if s := e.step("ff_status"); s != core.StepRunning {
		t.Fatalf("ff_status = %s, want still running", s)
	}
	if err := e.a.SetKillSwitch("meera", true, "all"); err != nil {
		t.Fatal(err)
	}
	wages := e.obligation("OB-" + e.caseID + "-wages")
	if wages == nil || wages.Status == core.ClockClosed {
		t.Fatalf("wages clock = %+v", wages)
	}
	// The clock is a legal one: the kill switch never pauses it.
	e.a.mu.Lock()
	e.a.obligations[wages.ID].DueDate = "2000-01-01"
	e.a.mu.Unlock()
	e.a.Tick()
	if ob := e.obligation(wages.ID); ob.Status != core.ClockBreached {
		t.Fatalf("wages clock with the kill switch on = %s, want breached", ob.Status)
	}
	if err := e.a.SetKillSwitch("meera", false, "all"); err != nil {
		t.Fatal(err)
	}
	e.myndStatus(t, id, "Received", "bank detail added")
	e.a.Tick()
	e.releaseFF(t)
	e.myndStatus(t, id, "Paid", "")
	e.a.Tick()
	e.waitStep(t, "ff_status", core.StepDone)
}
