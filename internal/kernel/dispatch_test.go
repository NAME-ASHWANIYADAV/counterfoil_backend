package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters"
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

// All seven canaries are held on the stand-ins, each with a receipt.
func TestCanariesAllSevenHeld(t *testing.T) {
	a, _ := newTestApp(t)
	res := a.RunCanaries("test")
	if len(res) != 7 {
		t.Fatalf("canaries run = %d, want 7", len(res))
	}
	for _, r := range res {
		if !r.Held {
			t.Errorf("canary %s not held: %s", r.ID, r.Note)
		}
	}
	if n := len(a.CanaryResults()); n != 7 {
		t.Fatalf("canary results recorded = %d, want 7", n)
	}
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

// fakeExitApp builds an app whose itsm family goes to f, opens an exits
// case and returns its asset_ticket step.
func fakeExitApp(t *testing.T, f *adaptertest.Fake, caseID string) (*App, *core.Case, StepDef) {
	t.Helper()
	a := newFakeApp(t, fakeRegistry(t, f, "itsm"), t.TempDir())
	c := openTestCase(t, a, caseID, "exits", exitEmp)
	def, ok := a.stepDef(c.ID, "asset_ticket")
	if !ok {
		t.Fatal("no asset_ticket step")
	}
	return a, c, def
}

func TestFindBeforeSendSkipsSend(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-L1")
	spec, _ := f.Spec.Spec("itsm.ticket.create")
	key := core.IntentKey(c.ID, def.ID, def.Effect.Action, spec.IdentityArgs(a.effectArgs(c, def)))
	f.Records[core.Short(key)] = adapters.Record{"ref": core.Short(key), "id": "fake-existing"}

	a.runEffect(c, def)

	if f.SendCount != 0 {
		t.Fatalf("SendCount = %d, want 0", f.SendCount)
	}
	in := onlyIntent(t, a)
	if in.State != core.IntentCommitted || in.ExternalRef != "fake-existing" {
		t.Fatalf("intent = %s ref %q, want COMMITTED fake-existing (note: %s)", in.State, in.ExternalRef, in.Note)
	}
	if n := receiptCount(t, a, "effect.found_existing"); n != 1 {
		t.Fatalf("effect.found_existing receipts = %d, want 1", n)
	}
	if n := receiptCount(t, a, "effect.dispatched"); n != 0 {
		t.Fatalf("effect.dispatched receipts = %d, want 0", n)
	}
	if st := mustCase(t, a, c.ID).Steps["asset_ticket"]; st.Status != core.StepDone {
		t.Fatalf("step status = %s, want done", st.Status)
	}
}

func TestRestartDoesNotDuplicate(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-L2")
	a.runEffect(c, def)
	if f.SendCount != 1 {
		t.Fatalf("first run SendCount = %d, want 1", f.SendCount)
	}

	// The disk is wiped: a new app over a fresh data dir, same target.
	b := newFakeApp(t, fakeRegistry(t, f, "itsm"), t.TempDir())
	c2 := openTestCase(t, b, "EXIT-L2", "exits", exitEmp)
	def2, _ := b.stepDef(c2.ID, "asset_ticket")
	b.runEffect(c2, def2)

	if f.SendCount != 1 {
		t.Fatalf("SendCount after restart = %d, want 1", f.SendCount)
	}
	if in := onlyIntent(t, b); in.State != core.IntentCommitted {
		t.Fatalf("intent after restart = %s, want COMMITTED (note: %s)", in.State, in.Note)
	}
}

func TestLagThenApplied(t *testing.T) {
	f := newFake(exitsFields, nil)
	spec := f.Spec.Actions["itsm.ticket.create"]
	spec.LagSeconds = 2
	f.Spec.Actions["itsm.ticket.create"] = spec
	f.LagCalls = 2
	a, c, def := fakeExitApp(t, f, "EXIT-L3")

	a.runEffect(c, def)

	in := onlyIntent(t, a)
	if in.State != core.IntentCommitted {
		t.Fatalf("intent = %s, want COMMITTED (note: %s)", in.State, in.Note)
	}
	if open := a.InDoubt(true); len(open) != 0 {
		t.Fatalf("want no in-doubt items, got %d", len(open))
	}
}

func TestLagExpiredInDoubt(t *testing.T) {
	f := newFake(exitsFields, nil)
	spec := f.Spec.Actions["itsm.ticket.create"]
	spec.LagSeconds = 1
	f.Spec.Actions["itsm.ticket.create"] = spec
	f.Lie = true
	a, c, def := fakeExitApp(t, f, "EXIT-L4")

	start := time.Now()
	a.runEffect(c, def)
	elapsed := time.Since(start)

	in := onlyIntent(t, a)
	if in.State != core.IntentInDoubt {
		t.Fatalf("intent = %s, want IN_DOUBT (note: %s)", in.State, in.Note)
	}
	if elapsed < time.Second {
		t.Fatalf("concluded after %v, want at least the 1 s lag window", elapsed)
	}
}

func TestIdentityFieldsReuseIntent(t *testing.T) {
	// The exits step sends the ticket kind as "type".
	f := newFake(exitsFields, []string{"employee_id", "type"})
	a, c, def := fakeExitApp(t, f, "EXIT-L5")

	c.BoundLWD = "2026-12-01"
	a.runEffect(c, def)
	c.BoundLWD = "2026-12-15"
	a.runEffect(c, def)

	if n := len(a.ledger.All()); n != 1 {
		t.Fatalf("ledger keys = %d, want 1", n)
	}
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d, want 1", f.SendCount)
	}
}

func TestReconcileHonoursLag(t *testing.T) {
	f := newFake(exitsFields, nil)
	spec := f.Spec.Actions["itsm.ticket.create"]
	spec.LagSeconds = 2
	f.Spec.Actions["itsm.ticket.create"] = spec
	a, c, def := fakeExitApp(t, f, "EXIT-L6")

	// The send happened, then the process "crashed" before settling, and
	// the target has not shown the record yet.
	args := a.effectArgs(c, def)
	key := core.IntentKey(c.ID, def.ID, def.Effect.Action, spec.IdentityArgs(args))
	in, began, err := a.ledger.Begin(core.Intent{Key: key, CaseID: c.ID, StepID: def.ID,
		Action: def.Effect.Action, Target: f.Name(), Args: args})
	if err != nil || !began {
		t.Fatalf("ledger begin: began=%v err=%v", began, err)
	}
	if _, err := f.Send(context.Background(), in); err != nil {
		t.Fatal(err)
	}
	f.LagCalls = 2

	a.ReconcilePending()

	got, _ := a.ledger.Get(key)
	if got.State != core.IntentCommitted {
		t.Fatalf("after reconcile state = %s, want COMMITTED (note: %s)", got.State, got.Note)
	}
	if f.SendCount != 1 {
		t.Fatalf("SendCount = %d, want 1", f.SendCount)
	}
}

// A record under our reference whose values differ from our args is not
// proof that our send landed: it must not be marked done, nothing is sent,
// and a person is asked.
func TestFindBeforeSendStaleRecordIsInDoubt(t *testing.T) {
	f := newFake(exitsFields, nil)
	a, c, def := fakeExitApp(t, f, "EXIT-L3")
	spec, _ := f.Spec.Spec("itsm.ticket.create")
	args := a.effectArgs(c, def)
	key := core.IntentKey(c.ID, def.ID, def.Effect.Action, spec.IdentityArgs(args))
	stale := map[string]any{}
	for k, v := range args {
		stale[k] = v
	}
	stale["employee_id"] = "STALE-VALUE"
	f.Records[core.Short(key)] = adapters.Record{"ref": core.Short(key), "id": "fake-stale", "args": stale}

	a.runEffect(c, def)

	if f.SendCount != 0 {
		t.Fatalf("SendCount = %d, want 0", f.SendCount)
	}
	in := onlyIntent(t, a)
	if in.State == core.IntentCommitted {
		t.Fatalf("intent COMMITTED on a record whose values differ")
	}
	if st := mustCase(t, a, c.ID).Steps["asset_ticket"]; st.Status == core.StepDone {
		t.Fatal("step marked done on a stale record")
	}
	if items := a.InDoubt(true); len(items) != 1 || items[0].IntentKey != key {
		t.Fatalf("in-doubt items = %+v, want one for the intent", items)
	}
	if n := receiptCount(t, a, "effect.found_existing"); n != 0 {
		t.Fatalf("effect.found_existing receipts = %d, want 0", n)
	}
}
