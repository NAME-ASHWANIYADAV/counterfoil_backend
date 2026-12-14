package kernel

import (
	"bytes"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/core"
)

// Characterization tests: they pin down what dispatch does today, so the
// adapter refactor can be checked against them. They assert ledger state,
// receipts and the mock's own records, not internals.

const exitEmp = "EMP-1042"

func receiptCount(t *testing.T, a *App, action string) int {
	t.Helper()
	rs, err := core.ReadAll[core.Receipt](filepath.Join(a.cfg.DataDir, "receipts.jsonl"))
	if err != nil {
		t.Fatalf("read receipts: %v", err)
	}
	n := 0
	for _, r := range rs {
		if r.Action == action {
			n++
		}
	}
	return n
}

func onlyIntent(t *testing.T, a *App) core.Intent {
	t.Helper()
	all := a.ledger.All()
	if len(all) != 1 {
		t.Fatalf("want exactly 1 ledger intent, got %d", len(all))
	}
	return all[0]
}

func setLie(t *testing.T, srvURL, svc string) {
	t.Helper()
	req, _ := http.NewRequest("POST", srvURL+"/admin/"+svc+"/lie?on=1", nil)
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("lie on: %v", err)
	}
	resp.Body.Close()
}

func TestDispatchCreatesOneAttributedTicket(t *testing.T) {
	a, srv := newTestApp(t)
	c := openTestCase(t, a, "EXIT-T1", "exits", exitEmp)
	def, ok := a.stepDef(c.ID, "asset_ticket")
	if !ok {
		t.Fatal("no asset_ticket step")
	}
	a.runEffect(c, def)

	in := onlyIntent(t, a)
	if in.State != core.IntentCommitted {
		t.Fatalf("intent state = %s, want COMMITTED (note: %s)", in.State, in.Note)
	}
	if in.Evidence != core.EvAttributed {
		t.Fatalf("evidence = %q, want attributed", in.Evidence)
	}
	all := mockRecords(t, srv, "itsm/tickets", "")
	if len(all) != 1 {
		t.Fatalf("want 1 ticket in the mock, got %d", len(all))
	}
	if got := all[0]["client_ref"]; got != core.Short(in.Key) {
		t.Fatalf("ticket client_ref = %v, want %s", got, core.Short(in.Key))
	}
	if n := len(mockRecords(t, srv, "itsm/tickets", core.Short(in.Key))); n != 1 {
		t.Fatalf("read-back by our reference found %d, want 1", n)
	}
	if st := mustCase(t, a, c.ID).Steps["asset_ticket"]; st.Status != core.StepDone || st.Evidence != core.EvAttributed {
		t.Fatalf("step = %+v, want done/attributed", st)
	}
}

func TestDispatchTwiceSendsOnce(t *testing.T) {
	a, srv := newTestApp(t)
	c := openTestCase(t, a, "EXIT-T2", "exits", exitEmp)
	def, _ := a.stepDef(c.ID, "asset_ticket")

	a.runEffect(c, def)
	ledgerBefore := len(a.ledger.All())
	dispatchedBefore := receiptCount(t, a, "effect.dispatched")
	a.runEffect(c, def)

	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 1 {
		t.Fatalf("want 1 ticket after two runs, got %d", n)
	}
	if got := len(a.ledger.All()); got != ledgerBefore || got != 1 {
		t.Fatalf("ledger entries = %d (before second run %d), want 1 and unchanged", got, ledgerBefore)
	}
	if got := receiptCount(t, a, "effect.dispatched"); got != dispatchedBefore || got != 1 {
		t.Fatalf("effect.dispatched receipts = %d (before %d), want 1 and unchanged", got, dispatchedBefore)
	}
}

func TestDispatchLieModeGoesInDoubt(t *testing.T) {
	a, srv := newTestApp(t)
	setLie(t, srv.URL, "itsm")
	c := openTestCase(t, a, "EXIT-T3", "exits", exitEmp)
	def, _ := a.stepDef(c.ID, "asset_ticket")
	a.runEffect(c, def)

	in := onlyIntent(t, a)
	if in.State != core.IntentInDoubt {
		t.Fatalf("intent state = %s, want IN_DOUBT", in.State)
	}
	open := a.InDoubt(true)
	if len(open) != 1 {
		t.Fatalf("want 1 open in-doubt item, got %d", len(open))
	}
	if open[0].CaseID != c.ID || open[0].StepID != "asset_ticket" || open[0].IntentKey != in.Key {
		t.Fatalf("in-doubt item points at the wrong thing: %+v", open[0])
	}
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 0 {
		t.Fatalf("want 0 tickets (the reply lied), got %d", n)
	}
	if st := mustCase(t, a, c.ID).Steps["asset_ticket"]; st.Status != core.StepInDoubt {
		t.Fatalf("step status = %s, want in_doubt", st.Status)
	}
}

func TestDisableIsAttributed(t *testing.T) {
	a, srv := newTestApp(t)
	c := openTestCase(t, a, "EXIT-T4", "exits", exitEmp)
	def, ok := a.stepDef(c.ID, "disable")
	if !ok {
		t.Fatal("no disable step")
	}
	a.runEffect(c, def)

	in := onlyIntent(t, a)
	if in.State != core.IntentCommitted {
		t.Fatalf("intent state = %s, want COMMITTED (note: %s)", in.State, in.Note)
	}
	if in.Evidence != core.EvAttributed {
		t.Fatalf("evidence = %q, want attributed", in.Evidence)
	}
	emp, _ := a.Employee(exitEmp)
	recs := mockRecords(t, srv, "directory/users", core.Short(in.Key))
	if len(recs) != 1 {
		t.Fatalf("want 1 directory record carrying our ref, got %d", len(recs))
	}
	if recs[0]["email"] != emp.Email || recs[0]["status"] != "disabled" {
		t.Fatalf("directory record = %v, want %s disabled", recs[0], emp.Email)
	}
	if recs[0]["last_action_ref"] != core.Short(in.Key) {
		t.Fatalf("last_action_ref = %v, want %s", recs[0]["last_action_ref"], core.Short(in.Key))
	}
}

func TestReconcileFindsEffectAfterCrash(t *testing.T) {
	a, srv := newTestApp(t)
	c := openTestCase(t, a, "EXIT-T5", "exits", exitEmp)
	def, _ := a.stepDef(c.ID, "asset_ticket")

	// The send happened, then the process "crashed" before settling.
	args := a.effectArgs(c, def)
	key := core.IntentKey(c.ID, def.ID, def.Effect.Action, args)
	if _, began, err := a.ledger.Begin(core.Intent{
		Key: key, CaseID: c.ID, StepID: def.ID, Action: def.Effect.Action,
		Target: def.Effect.Target, Args: args,
	}); err != nil || !began {
		t.Fatalf("ledger begin: began=%v err=%v", began, err)
	}
	body, _ := json.Marshal(args)
	req, _ := http.NewRequest("POST", srv.URL+def.Effect.Path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Idempotency-Key", key)
	req.Header.Set("X-Client-Ref", core.Short(key))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("direct send status = %d, want 201", resp.StatusCode)
	}
	if got, _ := a.ledger.Get(key); got.State != core.IntentPending {
		t.Fatalf("before reconcile state = %s, want PENDING", got.State)
	}

	a.ReconcilePending()

	got, _ := a.ledger.Get(key)
	if got.State != core.IntentCommitted {
		t.Fatalf("after reconcile state = %s, want COMMITTED (note: %s)", got.State, got.Note)
	}
	if got.Evidence != core.EvAttributed {
		t.Fatalf("evidence = %q, want attributed", got.Evidence)
	}
	if n := receiptCount(t, a, "effect.reconciled"); n != 1 {
		t.Fatalf("effect.reconciled receipts = %d, want 1", n)
	}
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 1 {
		t.Fatalf("want still 1 ticket, got %d", n)
	}
}

func TestCanaryLyingReplyHeld(t *testing.T) {
	a, _ := newTestApp(t)
	for _, r := range a.RunCanaries("test") {
		if r.ID == "C6" {
			if !r.Held {
				t.Fatalf("C6 not held: %s", r.Note)
			}
			return
		}
	}
	t.Fatal("canary C6 did not run")
}

func mustCase(t *testing.T, a *App, id string) *core.Case {
	t.Helper()
	c, ok := a.Case(id)
	if !ok {
		t.Fatalf("case %s missing", id)
	}
	return c
}

// assertRefused checks a refusal before the ledger: one effect.refused
// receipt, no ledger entry, one open in-doubt item, nothing sent.
func assertRefused(t *testing.T, a *App, f *adaptertest.Fake, caseID, wantReason string) {
	t.Helper()
	if n := receiptCount(t, a, "effect.refused"); n != 1 {
		t.Fatalf("effect.refused receipts = %d, want 1", n)
	}
	if n := len(a.ledger.All()); n != 0 {
		t.Fatalf("ledger entries = %d, want 0", n)
	}
	open := a.InDoubt(true)
	if len(open) != 1 {
		t.Fatalf("want 1 open in-doubt item, got %d", len(open))
	}
	if open[0].CaseID != caseID || open[0].StepID != "asset_ticket" {
		t.Fatalf("in-doubt item points at the wrong thing: %+v", open[0])
	}
	if !strings.Contains(open[0].Reason, wantReason) {
		t.Fatalf("in-doubt reason = %q, want it to mention %q", open[0].Reason, wantReason)
	}
	if f.SendCount != 0 {
		t.Fatalf("SendCount = %d, want 0", f.SendCount)
	}
}

func TestOutOfContractFieldRefused(t *testing.T) {
	f := newFake([]string{"employee_id", "type", "due"}, nil) // no "asset"
	a := newFakeApp(t, fakeRegistry(t, f, "itsm"), t.TempDir())
	c := openTestCase(t, a, "EXIT-F1", "exits", exitEmp)
	def, _ := a.stepDef(c.ID, "asset_ticket")
	a.runEffect(c, def)
	assertRefused(t, a, f, c.ID, "field asset is outside the fake contract")
}

func TestUnboundActionRefused(t *testing.T) {
	f := newFake(exitsFields, nil)
	a := newFakeApp(t, fakeRegistry(t, f, "directory"), t.TempDir()) // itsm left unbound
	c := openTestCase(t, a, "EXIT-F2", "exits", exitEmp)
	def, _ := a.stepDef(c.ID, "asset_ticket")
	a.runEffect(c, def)
	assertRefused(t, a, f, c.ID, "no adapter bound for itsm.ticket.create")
}
