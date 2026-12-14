package kernel

import (
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

// exitEnv is an exit case for EMP-1042 (a synthetic person in
// rules/employees.json), accepted by the manager with a bound last working
// day, over the mock server and a settable demo clock.
type exitEnv struct {
	a      *App
	srv    *httptest.Server
	clock  *testClock
	caseID string
	lwd    string
}

// at moves the demo date and the clock to day hh:mm IST.
func (e *exitEnv) at(t *testing.T, day, hhmm string) {
	t.Helper()
	e.clock.set(t, day, hhmm)
}

func (e *exitEnv) step(id string) core.StepStatus {
	c, _ := e.a.Case(e.caseID)
	return caseStepStatus(c, id)
}

func (e *exitEnv) waitStep(t *testing.T, id string, want core.StepStatus) {
	t.Helper()
	waitFor(t, id+" "+string(want), func() bool { return e.step(id) == want })
}

// newExitEnv opens the resignation on 2026-12-16 and has Arjun (the
// manager, RSV-1) accept it with the last working day lwd.
func newExitEnv(t *testing.T, lwd string, opts ...func(*Config)) *exitEnv {
	t.Helper()
	e := openExitEnv(t, lwd, opts...)
	e.accept(t)
	return e
}

// newExitEnvNoAccept opens the resignation on 2026-12-16 and leaves it
// waiting for the manager's RSV-1 decision.
func newExitEnvNoAccept(t *testing.T, opts ...func(*Config)) *exitEnv {
	t.Helper()
	return openExitEnv(t, "2026-12-18", opts...)
}

func openExitEnv(t *testing.T, lwd string, opts ...func(*Config)) *exitEnv {
	t.Helper()
	e := &exitEnv{clock: &testClock{}, lwd: lwd}
	e.at(t, "2026-12-16", "10:00")
	e.a, e.srv = newTestApp(t, append([]func(*Config){func(c *Config) { c.Now = e.clock.Now }}, opts...)...)
	id, err := e.a.StartResignation(exitEmp, e.lwd)
	if err != nil {
		t.Fatalf("StartResignation: %v", err)
	}
	e.caseID = id
	e.waitStep(t, "accept", core.StepWaiting)
	return e
}

// accept has Arjun (the manager, RSV-1) accept with the last working day.
func (e *exitEnv) accept(t *testing.T) {
	t.Helper()
	var ap *core.Approval
	for _, x := range e.a.ApprovalsFor("arjun") {
		if x.CaseID == e.caseID && x.Status == core.ApprovalOpen {
			ap = x
		}
	}
	if ap == nil {
		t.Fatal("no RSV-1 approval for the manager")
	}
	if err := e.a.DecideApproval(ap.ID, "arjun", "2201", true, map[string]any{"last_working_day": e.lwd}, "agreed"); err != nil {
		t.Fatalf("accept: %v", err)
	}
	e.waitStep(t, "accept", core.StepDone)
	e.a.Tick()
}

// timer is a copy of the timer with this id, nil when there is none.
func (e *exitEnv) timer(id string) *Timer {
	e.a.mu.Lock()
	defer e.a.mu.Unlock()
	if tm, ok := e.a.timers[id]; ok {
		cp := *tm
		return &cp
	}
	return nil
}

// handover has the manager confirm the handover.
func (e *exitEnv) handover(t *testing.T) {
	t.Helper()
	for _, tk := range e.a.TasksFor("manager", "arjun") {
		if tk.CaseID == e.caseID && tk.StepID == "handover" {
			if err := e.a.CompleteTask(tk.ID, "arjun", "handed over"); err != nil {
				t.Fatalf("handover: %v", err)
			}
			return
		}
	}
	t.Fatal("no handover task")
}

func (e *exitEnv) revokeRow(t *testing.T) map[string]any {
	t.Helper()
	for _, r := range sheetRows(t, e.srv) {
		if r["employee_id"] == exitEmp && r["type"] == "Revoke" {
			return r
		}
	}
	return nil
}

func (e *exitEnv) openItems(stepID string) []*core.InDoubtItem {
	var out []*core.InDoubtItem
	for _, it := range e.a.InDoubt(true) {
		if it.CaseID == e.caseID && it.StepID == stepID {
			out = append(out, it)
		}
	}
	return out
}

// 6.1: access goes off on the last working day at 18:00 IST, not before:
// the account disabled, then its sessions revoked as a step of its own,
// both attributed in the directory's own record. Each is planned as a
// timer on the record beforehand.
func TestExitAccessOffAtCutOff(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	if tm, ok := e.a.TimerByID(stepTimerID(e.caseID, "disable")); !ok || tm.Due != "2026-12-18" || !strings.Contains(tm.Basis, "18:00") {
		t.Fatalf("disable timer = %+v, %v", tm, ok)
	}
	e.at(t, "2026-12-18", "17:59")
	e.a.Tick()
	if s := e.step("disable"); s != core.StepPending {
		t.Fatalf("disable at 17:59 = %s, want pending", s)
	}
	e.at(t, "2026-12-18", "18:00")
	e.a.Tick()
	e.waitStep(t, "disable", core.StepDone)
	e.waitStep(t, "revoke_sessions", core.StepDone)
	emp, _ := e.a.Employee(exitEmp)
	rec, err := e.a.mockGet("/directory/users/" + emp.Email)
	if err != nil {
		t.Fatal(err)
	}
	if rec["status"] != "disabled" || rec["sessions"] != "revoked" {
		t.Fatalf("directory record = %v", rec)
	}
	for _, id := range []string{"disable", "revoke_sessions"} {
		in, ok := e.a.committedIntent(e.caseID, id)
		if !ok || in.Evidence != core.EvAttributed {
			t.Fatalf("%s intent = %+v, %v; want committed, attributed", id, in, ok)
		}
	}
}

// 6.1 (§3.5): the access card is a Revoke row in Admin's sheet with
// Counterfoil's columns only; it is done when Admin's row shows Done
// (observed), and Admin has a task until then.
func TestExitRevokeRowDoneByAdmin(t *testing.T) {
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "revoke_card", core.StepDone)
	row := e.revokeRow(t)
	if row == nil {
		t.Fatal("no Revoke row in the sheet")
	}
	if row["date"] != "2026-12-18" || row["request"] != "Open" || row["status"] != "" || row["card_no"] != "" {
		t.Fatalf("Revoke row = %v", row)
	}
	e.a.Tick()
	if s := e.step("card_check"); s != core.StepRunning {
		t.Fatalf("card_check = %s, want running", s)
	}
	var task *core.Task
	n := 0
	for _, tk := range e.a.TasksFor("admin", "") {
		if tk.CaseID == e.caseID && tk.StepID == "card_check" {
			task = tk
			n++
		}
	}
	if task == nil {
		t.Fatal("no Admin task for the Revoke row")
	}
	if n != 1 {
		t.Fatalf("Admin has %d tasks for the Revoke row, want 1", n)
	}
	adminEdits(t, e.srv, row["id"].(string), map[string]any{"status": "Done", "done_by": "Admin desk"})
	e.a.Tick()
	e.waitStep(t, "card_check", core.StepDone)
	c, _ := e.a.Case(e.caseID)
	if st := c.Steps["card_check"]; st.Evidence != core.EvObserved {
		t.Fatalf("card_check evidence = %q, want observed", st.Evidence)
	}
	if tk, _ := e.a.taskByID(task.ID); tk.Open {
		t.Fatal("Admin's task is still open")
	}
}

// 6.1 (D-9): one read-back at LWD+1 (the next working day), not before:
// each system's own record is read again.
func TestExitOneReadBackNextWorkingDay(t *testing.T) {
	e := newExitEnv(t, "2026-12-18") // a Friday
	e.waitStep(t, "revoke_card", core.StepDone)
	adminEdits(t, e.srv, e.revokeRow(t)["id"].(string), map[string]any{"status": "Done"})
	e.handover(t)
	e.at(t, "2026-12-18", "18:00")
	e.a.Tick()
	e.waitStep(t, "revoke_sessions", core.StepDone)
	e.waitStep(t, "card_check", core.StepDone)
	e.at(t, "2026-12-19", "10:00") // Saturday
	e.a.Tick()
	if s := e.step("clearance"); s != core.StepPending {
		t.Fatalf("clearance on Saturday = %s, want pending", s)
	}
	if tm, _ := e.a.TimerByID(stepTimerID(e.caseID, "clearance")); tm.Due != "2026-12-21" {
		t.Fatalf("read-back timer due %q, want 2026-12-21", tm.Due)
	}
	e.at(t, "2026-12-21", "09:00")
	e.a.Tick()
	e.waitStep(t, "clearance", core.StepDone)
	c, _ := e.a.Case(e.caseID)
	if sum := str(asMap(c.Facts), "clearance"); !strings.Contains(sum, "account disabled ✓") ||
		!strings.Contains(sum, "sessions revoked ✓") || !strings.Contains(sum, "Revoke row Done ✓") {
		t.Fatalf("read-back summary = %q", sum)
	}
}

// D10: the account is disabled but revoking its sessions fails: a step of
// its own with an in-doubt item of its own; the disable stands.
func TestD10SessionRevokeFailsOnItsOwn(t *testing.T) {
	a, _ := newTestApp(t)
	c := openTestCase(t, a, "EXIT-D10", "exits", exitEmp)
	dis, _ := a.stepDef(c.ID, "disable")
	a.runEffect(c, dis)
	inj, ok := a.Fault("standin")
	if !ok {
		t.Fatal("no fault injector")
	}
	if err := inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	rev, _ := a.stepDef(c.ID, "revoke_sessions")
	c, _ = a.Case(c.ID)
	a.runEffect(c, rev)
	c, _ = a.Case(c.ID)
	if s := caseStepStatus(c, "disable"); s != core.StepDone {
		t.Fatalf("disable = %s, want done", s)
	}
	if s := caseStepStatus(c, "revoke_sessions"); s != core.StepInDoubt {
		t.Fatalf("revoke_sessions = %s, want in doubt", s)
	}
	var items []string
	for _, it := range a.InDoubt(true) {
		if it.CaseID == c.ID {
			items = append(items, it.StepID)
		}
	}
	if strings.Join(items, ",") != "revoke_sessions" {
		t.Fatalf("open items on steps %v, want only revoke_sessions", items)
	}
}

func TestExitRulesDefaultsAndRefusals(t *testing.T) {
	r, err := LoadExitRules("does-not-exist.json")
	if err != nil || r.AccessOffAt != "18:00" || r.offAt != 18*60 {
		t.Fatalf("defaults = %+v, %v", r, err)
	}
	p := t.TempDir() + "/exits.json"
	for _, body := range []string{
		`{"format": "counterfoil.exits/v1", "access_off_at": "6pm"}`,
		`{"format": "other", "access_off_at": "18:00"}`,
		`{"format": "counterfoil.exits/v1", "asset_return_due_working_days": -1}`,
	} {
		writeFile(t, p, body)
		if _, err := LoadExitRules(p); err == nil {
			t.Fatalf("accepted %s", body)
		}
	}
}

func writeFile(t *testing.T, p, body string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// An earlier revoke (a rehire's previous exit) must not satisfy a new
// revoke's read-back: the sessions are revoked, the account re-enabled,
// and a new revoke whose send never lands is not reported applied.
func TestOldSessionRevokeDoesNotSatisfyNewOne(t *testing.T) {
	a, srv := newTestApp(t)
	emp, _ := a.Employee(exitEmp)
	c1 := openTestCase(t, a, "EXIT-OLD", "exits", exitEmp)
	rev, _ := a.stepDef(c1.ID, "revoke_sessions")
	a.runEffect(c1, rev)
	if s := caseStepStatus(mustCase(t, a, c1.ID), "revoke_sessions"); s != core.StepDone {
		t.Fatalf("first revoke = %s", s)
	}
	if code := mockPost(t, srv, "/directory/enable", map[string]any{"email": emp.Email}); code != 200 {
		t.Fatalf("re-enable: %d", code)
	}
	if rec, _ := a.mockGet("/directory/users/" + emp.Email); rec["sessions"] == "revoked" {
		t.Fatalf("re-enabled account still shows sessions revoked: %v", rec)
	}
	inj, _ := a.Fault("standin")
	if err := inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	c2 := openTestCase(t, a, "EXIT-NEW", "exits", exitEmp)
	rev2, _ := a.stepDef(c2.ID, "revoke_sessions")
	a.runEffect(c2, rev2)
	if s := caseStepStatus(mustCase(t, a, c2.ID), "revoke_sessions"); s == core.StepDone {
		t.Fatal("a revoke that never landed was reported applied")
	}
}

// The read-back of a revoke counts only the record carrying this
// intent's own reference: a stale "revoked" with another reference is not
// evidence.
func TestSessionRevokeReadBackNeedsOurRef(t *testing.T) {
	a, _ := newTestApp(t)
	c1 := openTestCase(t, a, "EXIT-OLD2", "exits", exitEmp)
	rev, _ := a.stepDef(c1.ID, "revoke_sessions")
	a.runEffect(c1, rev)
	inj, _ := a.Fault("standin")
	_ = inj.Set(fault.Fault{Mode: fault.FakeSuccessNoSend, Remaining: 1})
	c2 := openTestCase(t, a, "EXIT-NEW2", "exits", exitEmp)
	rev2, _ := a.stepDef(c2.ID, "revoke_sessions")
	a.runEffect(c2, rev2)
	if s := caseStepStatus(mustCase(t, a, c2.ID), "revoke_sessions"); s == core.StepDone {
		t.Fatal("an old revoke with another reference satisfied the new read-back")
	}
}
