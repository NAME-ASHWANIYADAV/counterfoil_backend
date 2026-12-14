package kernel

import (
	"os"
	"path/filepath"
	"testing"

	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/core"
)

func receiptsOf(a *App, action string) []core.Receipt {
	var out []core.Receipt
	for _, r := range a.Receipts(0, "") {
		if r.Action == action {
			out = append([]core.Receipt{r}, out...)
		}
	}
	return out
}

// escalatingTask opens an (inactive-package) case and an escalating task on
// it, created on the given demo date.
func escalatingTask(t *testing.T, a *App, created, role, userID string) core.Task {
	t.Helper()
	t.Setenv("CFOIL_DEMO_DATE", created)
	c := openTestCase(t, a, "JOIN-90001", "onboarding", exitEmp)
	def := StepDef{ID: "kit_confirm", Title: "Confirm the kit", Kind: core.StepHumanInput, Role: role, Escalate: true}
	a.createTask(c, def)
	for _, tk := range a.TasksFor(role, userID) {
		if tk.CaseID == c.ID {
			return *tk
		}
	}
	t.Fatal("task not created")
	return core.Task{}
}

func toList(r core.Receipt) []string {
	var out []string
	if xs, ok := r.Data["to"].([]any); ok {
		for _, x := range xs {
			s, _ := x.(string)
			out = append(out, s)
		}
	}
	return out
}

// T+1 reminder, T+2 owner and head, T+3 HR Ops board, counted in working
// days on the Gurugram calendar. The task is never closed by silence.
func TestA5EscalationLadderOnWorkingDays(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	// Thu 24 Dec: T+1 skips Christmas and the weekend.
	tk := escalatingTask(t, a, "2026-12-24", "hrops", "dev")

	for _, d := range []string{"2026-12-25", "2026-12-26", "2026-12-27"} {
		t.Setenv("CFOIL_DEMO_DATE", d)
		a.Tick()
	}
	if n := len(receiptsOf(a, "escalation.reminder")); n != 0 {
		t.Fatalf("reminder before T+1 working day: %d", n)
	}

	t.Setenv("CFOIL_DEMO_DATE", "2026-12-28")
	a.Tick()
	rem := receiptsOf(a, "escalation.reminder")
	if len(rem) != 1 || rem[0].Data["task_id"] != tk.ID || len(toList(rem[0])) != 1 || toList(rem[0])[0] != "dev" {
		t.Fatalf("reminder = %+v", rem)
	}
	if str(rem[0].Data, "acknowledge") == "" {
		t.Fatal("the reminder carries no one-click acknowledgement")
	}

	t.Setenv("CFOIL_DEMO_DATE", "2026-12-29")
	a.Tick()
	head := receiptsOf(a, "escalation.head")
	if len(head) != 1 {
		t.Fatalf("head escalation = %+v", head)
	}
	// dev's record has no manager on file: the configured fallback (the
	// HR administrator) is the head.
	if to := toList(head[0]); len(to) != 2 || to[0] != "dev" || to[1] != "meera" {
		t.Fatalf("head escalation to = %v, want [dev meera]", to)
	}

	t.Setenv("CFOIL_DEMO_DATE", "2026-12-30")
	a.Tick()
	if n := len(receiptsOf(a, "escalation.board")); n != 1 {
		t.Fatalf("board escalations = %d, want 1", n)
	}
	var flagged bool
	for _, it := range a.InDoubt(true) {
		if it.OwnerRole == "hrops" && it.CaseID == tk.CaseID && it.StepID == "" {
			flagged = true
		}
	}
	if !flagged {
		t.Fatal("T+3 did not flag the task on the HR Ops board")
	}

	// Silence approves nothing: the task is still open, nothing was
	// decided, and later ticks add no further rungs.
	t.Setenv("CFOIL_DEMO_DATE", "2027-01-08")
	a.Tick()
	if _, ok := a.taskByID(tk.ID); !ok {
		t.Fatal("task vanished")
	}
	if tt, _ := a.taskByID(tk.ID); !tt.Open {
		t.Fatal("silence closed the task")
	}
	for _, act := range []string{"task.done", "approval.decided", "mandate.issued"} {
		if n := countAction(a, act); n != 0 {
			t.Fatalf("%s receipts = %d after silence, want 0", act, n)
		}
	}
	if n := len(receiptsOf(a, "escalation.board")); n != 1 {
		t.Fatalf("board escalations = %d, want still 1", n)
	}
}

// The head comes from the reporting line when the owner's record has one.
func TestEscalationHeadFromReportingLine(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	c := openTestCase(t, a, "JOIN-90002", "onboarding", exitEmp)
	a.createTask(c, StepDef{ID: "x", Title: "Hand over", Kind: core.StepHumanInput, Role: "leaver", Escalate: true})
	for _, d := range []string{"2026-12-15", "2026-12-16"} {
		t.Setenv("CFOIL_DEMO_DATE", d)
		a.Tick()
	}
	head := receiptsOf(a, "escalation.head")
	if len(head) != 1 {
		t.Fatalf("head escalation = %+v", head)
	}
	// riya (EMP-1042) reports to EMP-0870, who signs in as arjun.
	if to := toList(head[0]); len(to) != 2 || to[0] != "riya" || to[1] != "arjun" {
		t.Fatalf("to = %v, want [riya arjun]", to)
	}
}

// The one-click acknowledgement stops the ladder; so does finishing the task.
func TestAcknowledgeStopsLadder(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	tk := escalatingTask(t, a, "2026-12-14", "hrops", "dev")
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a.Tick()
	if err := a.AcknowledgeTask(tk.ID, "riya"); err == nil {
		t.Fatal("someone other than the owner acknowledged the task")
	}
	if err := a.AcknowledgeTask(tk.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"2026-12-16", "2026-12-17", "2026-12-18"} {
		t.Setenv("CFOIL_DEMO_DATE", d)
		a.Tick()
	}
	if n := len(receiptsOf(a, "escalation.head")) + len(receiptsOf(a, "escalation.board")); n != 0 {
		t.Fatalf("ladder kept running after the acknowledgement: %d", n)
	}
	if tt, _ := a.taskByID(tk.ID); !tt.Open {
		t.Fatal("an acknowledgement is not completion")
	}
}

// The ladder survives a restart: its rungs are timers, and timers are receipts.
func TestEscalationSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	mk := func() *App {
		return newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), dir)
	}
	a := mk()
	escalatingTask(t, a, "2026-12-14", "hrops", "dev")
	_ = a.Close()
	b := mk()
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-17")
	b.Tick()
	if len(receiptsOf(b, "escalation.reminder")) != 1 || len(receiptsOf(b, "escalation.head")) != 1 ||
		len(receiptsOf(b, "escalation.board")) != 1 {
		t.Fatal("ladder did not resume after a restart")
	}
}

// Timings come from config.
func TestEscalationTimingsFromConfig(t *testing.T) {
	p := filepath.Join(t.TempDir(), "escalation.json")
	if err := os.WriteFile(p, []byte(`{"reminder_after":2,"head_after":4,"board_after":6,"head_fallback_role":"hrops"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	e, err := LoadEscalation(p)
	if err != nil {
		t.Fatal(err)
	}
	if e.ReminderAfter != 2 || e.HeadAfter != 4 || e.BoardAfter != 6 || e.HeadFallbackRole != "hrops" {
		t.Fatalf("got %+v", e)
	}
	d, err := LoadEscalation(filepath.Join(t.TempDir(), "none.json"))
	if err != nil || d.ReminderAfter != 1 || d.HeadAfter != 2 || d.BoardAfter != 3 {
		t.Fatalf("defaults = %+v, %v", d, err)
	}
	if err := os.WriteFile(p, []byte(`{"reminder_after":3,"head_after":2,"board_after":1}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEscalation(p); err == nil {
		t.Fatal("a ladder that runs backwards was accepted")
	}
}
