package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/core"
)

// 6.8: the probation reminder is added purely as data. HR pastes the
// package into the editor; it is checked and dry-run, activated by two
// people, runs on its date, and is rolled back; the case it opened keeps
// running on its own version.
func TestProbationReminderRehearsal(t *testing.T) {
	a, _ := newTestApp(t)
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "rehearsal", "probation-reminder.package.json"))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := a.PackageByName("probation"); ok {
		t.Fatal("the probation package is already on disk; it must come through the editor")
	}
	// EMP-1042 (synthetic) joined 2023-03-01: probation ends 2023-09-01,
	// the manager is reminded on 2023-08-25.
	t.Setenv("CFOIL_DEMO_DATE", "2023-08-24")
	ch, err := a.ProposeChange("dev", "package", "probation", doc)
	if err != nil {
		t.Fatal(err)
	}
	dry := strings.Join(ch.DryRun, "\n")
	if !strings.Contains(dry, "EMP-1042") || !strings.Contains(dry, "2023-09-01") {
		t.Fatalf("dry run does not name tomorrow's reminder:\n%s", dry)
	}
	if !strings.Contains(strings.Join(ch.Diff, "\n"), "+ step") {
		t.Fatalf("diff = %v", ch.Diff)
	}
	a.Tick()
	if len(casesOf(a, "probation")) != 0 {
		t.Fatal("a proposed package opened a case")
	}
	if err := a.ConfirmChange(ch.ID, "meera", "5529", ch.Hash); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CFOIL_DEMO_DATE", "2023-08-25")
	a.Tick()
	a.Tick() // one case per person and date, not one per tick
	cs := casesOf(a, "probation")
	if len(cs) != 1 || cs[0].EmployeeID != "EMP-1042" || cs[0].Facts["probation_end"] != "2023-09-01" {
		t.Fatalf("probation cases = %+v", cs)
	}
	if !strings.Contains(factStr(cs[0], "probation_basis"), "rule pack") {
		t.Fatalf("basis = %q", factStr(cs[0], "probation_basis"))
	}
	var tk *core.Task
	waitFor(t, "the manager's reminder", func() bool {
		for _, x := range a.TasksFor("manager", "arjun") {
			if x.CaseID == cs[0].ID {
				tk = x
			}
		}
		return tk != nil
	})
	// Rollback retires the package: no new case opens, the running one
	// keeps its version and finishes.
	rb, err := a.ProposeRollback("dev", "package", "probation")
	if err != nil {
		t.Fatal(err)
	}
	if !rb.Retire {
		t.Fatalf("rollback of a new package = %+v, want retire", rb)
	}
	if err := a.ConfirmChange(rb.ID, "meera", "5529", rb.Hash); err != nil {
		t.Fatal(err)
	}
	if p, _ := a.PackageByName("probation"); p.Active {
		t.Fatal("the package is still active after its rollback")
	}
	// EMP-0870 (synthetic) joined 2019-06-10: reminded on 2019-12-03.
	t.Setenv("CFOIL_DEMO_DATE", "2019-12-03")
	a.Tick()
	if len(casesOf(a, "probation")) != 1 {
		t.Fatal("a retired package opened a case")
	}
	if err := a.CompleteTask(tk.ID, "arjun", "confirmed"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the running case to close", func() bool {
		c, _ := a.Case(cs[0].ID)
		return c.Status == core.CaseClosed
	})
}

func casesOf(a *App, pkg string) []*core.Case {
	var out []*core.Case
	for _, c := range a.Cases() {
		if c.Package == pkg {
			out = append(out, c)
		}
	}
	return out
}
