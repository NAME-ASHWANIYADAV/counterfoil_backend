package kernel

import (
	"strings"
	"testing"

	"counterfoil/internal/core"
)

const escV2 = `{"format": "counterfoil.escalation/v1", "reminder_after": 2, "head_after": 3, "board_after": 4, "head_fallback_role": "hradmin"}`

// proposeAndConfirm has Dev (HR Ops) propose and Meera (HR Admin) confirm
// the exact hash.
func proposeAndConfirm(t *testing.T, a *App, kind, target, doc string) *Change {
	t.Helper()
	ch, err := a.ProposeChange("dev", kind, target, []byte(doc))
	if err != nil {
		t.Fatalf("propose %s %s: %v", kind, target, err)
	}
	if err := a.ConfirmChange(ch.ID, "meera", "5529", ch.Hash); err != nil {
		t.Fatalf("confirm %s: %v", ch.ID, err)
	}
	return ch
}

// G1: the maker can never be the checker; a checker confirms only the
// exact hash proposed, with their PIN; HR Admin confirms, not anyone.
func TestG1MakerIsCheckerRefused(t *testing.T) {
	a, _ := newTestApp(t)
	ch, err := a.ProposeChange("dev", "rules", "escalation", []byte(escV2))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.ConfirmChange(ch.ID, "dev", "4418", ch.Hash); err == nil {
		t.Fatal("the maker confirmed their own change")
	}
	if err := a.ConfirmChange(ch.ID, "arjun", "2201", ch.Hash); err == nil {
		t.Fatal("a manager confirmed a rule change")
	}
	if err := a.ConfirmChange(ch.ID, "meera", "5529", strings.Repeat("0", 64)); err == nil {
		t.Fatal("confirmed a hash that was not proposed")
	}
	if err := a.ConfirmChange(ch.ID, "meera", "0000", ch.Hash); err == nil {
		t.Fatal("confirmed without the checker's PIN")
	}
	if got := a.ActiveRuleVersion("escalation"); got != 1 {
		t.Fatalf("escalation version %d after refusals, want 1", got)
	}
	if _, err := a.ProposeChange("arjun", "rules", "escalation", []byte(escV2)); err == nil {
		t.Fatal("a manager proposed a rule change")
	}
	if err := a.ConfirmChange(ch.ID, "meera", "5529", ch.Hash); err != nil {
		t.Fatal(err)
	}
	if err := a.ConfirmChange(ch.ID, "meera", "5529", ch.Hash); err == nil {
		t.Fatal("a change was activated twice")
	}
	if receiptCount(t, a, "change.refused") < 4 {
		t.Fatal("refusals left no receipts")
	}
}

// 6.7: an edit is checked before it can be proposed, and the proposal
// carries a dry-run diff.
func TestRuleEditCheckedWithDryRunDiff(t *testing.T) {
	a, _ := newTestApp(t)
	for _, bad := range []string{
		`{"reminder_after": 3, "head_after": 2, "board_after": 4}`,
		`not json`,
	} {
		if _, err := a.ProposeChange("dev", "rules", "escalation", []byte(bad)); err == nil {
			t.Fatalf("proposed a bad ladder %s", bad)
		}
	}
	if _, err := a.ProposeChange("dev", "rules", "nonsense", []byte(`{}`)); err == nil {
		t.Fatal("proposed an unknown rule set")
	}
	ch, err := a.ProposeChange("dev", "rules", "escalation", []byte(escV2))
	if err != nil {
		t.Fatal(err)
	}
	diff := strings.Join(ch.Diff, "\n")
	for _, want := range []string{"reminder_after: 1 → 2", "board_after: 3 → 4"} {
		if !strings.Contains(diff, want) {
			t.Fatalf("diff lacks %q:\n%s", want, diff)
		}
	}
	if len(ch.DryRun) == 0 || !strings.Contains(strings.Join(ch.DryRun, "\n"), "reminded on") {
		t.Fatalf("dry run = %v", ch.DryRun)
	}
	if ch.Version != 2 || ch.Status != "proposed" {
		t.Fatalf("change = %+v", ch)
	}
	if _, err := a.ProposeChange("dev", "rules", "escalation", []byte(a.RuleDoc("escalation"))); err == nil {
		t.Fatal("proposed the version already active")
	}
	// Every rule set HR edits loads and has a version 1.
	for _, k := range RuleSets() {
		if a.ActiveRuleVersion(k) != 1 || a.RuleDoc(k) == "" {
			t.Fatalf("rule set %s: version %d", k, a.ActiveRuleVersion(k))
		}
	}
}

// D1 and G5: a rule change applies to new cases only. A case opened before
// it keeps the version stamped when it opened, even for work created
// after the change; a case opened after it takes the new version.
// Rollback is a new version carrying the old content, by the same
// two-person rule.
func TestD1G5RuleEditNewCasesOnlyAndRollback(t *testing.T) {
	e := newExitEnvNoAccept(t)
	old := e.caseID
	proposeAndConfirm(t, e.a, "rules", "escalation", escV2)
	if got := e.a.ActiveRuleVersion("escalation"); got != 2 {
		t.Fatalf("active escalation version = %d", got)
	}
	if c, _ := e.a.Case(old); c.Versions["escalation"] != 1 {
		t.Fatalf("old case stamped %v", c.Versions)
	}
	if e.a.escFor(old).ReminderAfter != 1 {
		t.Fatal("the running case took the new ladder")
	}
	// Work the old case opens after the change still runs its own ladder.
	e.accept(t)
	var tk *core.Task
	waitFor(t, "IT's laptop task", func() bool { tk = e.task(t, "asset_ack"); return tk != nil })
	rem := e.timer("ESC-" + tk.ID + "-reminder")
	if rem == nil || !strings.Contains(rem.Basis, "T+1 ") {
		t.Fatalf("old case's reminder = %+v, want T+1", rem)
	}
	// A new case takes version 2.
	id, err := e.a.StartResignation("EMP-0870", "")
	if err != nil {
		t.Fatal(err)
	}
	if c, _ := e.a.Case(id); c.Versions["escalation"] != 2 || e.a.escFor(id).ReminderAfter != 2 {
		t.Fatalf("new case stamped %v", c.Versions)
	}
	// Rollback: version 3 with version 1's content, two people again.
	rb, err := e.a.ProposeRollback("dev", "rules", "escalation")
	if err != nil {
		t.Fatal(err)
	}
	if rb.Version != 3 || rb.RollbackTo != 1 {
		t.Fatalf("rollback = %+v", rb)
	}
	if err := e.a.ConfirmChange(rb.ID, "dev", "4418", rb.Hash); err == nil {
		t.Fatal("the maker confirmed their own rollback")
	}
	if err := e.a.ConfirmChange(rb.ID, "meera", "5529", rb.Hash); err != nil {
		t.Fatal(err)
	}
	if e.a.ActiveRuleVersion("escalation") != 3 || e.a.Escalation().ReminderAfter != 1 {
		t.Fatalf("after rollback: version %d, reminder %d", e.a.ActiveRuleVersion("escalation"), e.a.Escalation().ReminderAfter)
	}
	if e.a.escFor(id).ReminderAfter != 2 {
		t.Fatal("the rollback changed a running case's ladder")
	}
}

// The versions, their activations and each case's stamp are rebuilt from
// the receipts on a restart.
func TestRuleEditSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	a, _ := newTestApp(t, func(c *Config) { c.DataDir = dir })
	proposeAndConfirm(t, a, "rules", "escalation", escV2)
	pending, err := a.ProposeChange("dev", "rules", "calendar", []byte(strings.Replace(a.RuleDoc("calendar"),
		`"holidays": {`, `"holidays": {"2026-12-31": "Year-end shutdown (sample)",`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	b, _ := newTestApp(t, func(c *Config) { c.DataDir = dir })
	if b.ActiveRuleVersion("escalation") != 2 || b.Escalation().ReminderAfter != 2 {
		t.Fatal("the activated version did not survive a restart")
	}
	if ch, ok := b.Change(pending.ID); !ok || ch.Status != "proposed" || ch.Hash != pending.Hash {
		t.Fatalf("pending proposal after restart = %+v", ch)
	}
	if err := b.ConfirmChange(pending.ID, "meera", "5529", pending.Hash); err != nil {
		t.Fatal(err)
	}
	if ok, why := b.Calendar().IsWorkingDay(mustDay(t, "2026-12-31")); ok || !strings.Contains(why, "Year-end") {
		t.Fatalf("31 Dec working = %v (%s)", ok, why)
	}
}

// A greeting edit is a change like any other: it is in force only once a
// second person (HR Admin, not the maker) confirms its hash.
func TestGreetingEditNeedsTwoPeople(t *testing.T) {
	a, _ := newTestApp(t)
	tm := a.MilestoneTemplates()[0]
	doc := `{"subject": "Happy day, {first_name}", "line": "Warm wishes from all of us, {first_name}."}`
	if _, err := a.ProposeChange("dev", "greeting", tm.Key, []byte(`{"subject": "Born in {birth_year}", "line": ""}`)); err == nil {
		t.Fatal("proposed a greeting naming a birth year")
	}
	ch, err := a.ProposeChange("dev", "greeting", tm.Key, []byte(doc))
	if err != nil {
		t.Fatal(err)
	}
	if got := a.MilestoneTemplates()[0]; got.Version != tm.Version {
		t.Fatal("a proposed greeting is in force before it is confirmed")
	}
	if err := a.ConfirmChange(ch.ID, "dev", "4418", ch.Hash); err == nil {
		t.Fatal("the maker confirmed their own greeting")
	}
	if err := a.ConfirmChange(ch.ID, "meera", "5529", ch.Hash); err != nil {
		t.Fatal(err)
	}
	if got := a.MilestoneTemplates()[0]; got.Version != tm.Version+1 || got.Subject != "Happy day, {first_name}" {
		t.Fatalf("greeting after confirmation = %+v", got)
	}
}

// Every proposal records the version it was based on. Once one proposal
// for a target goes live, its open siblings are superseded and can no
// longer be confirmed: a later confirmation never silently overwrites or
// rolls back the other.
func TestChangeOnAStaleBaseRefused(t *testing.T) {
	a, _ := newTestApp(t)
	first, err := a.ProposeChange("dev", "rules", "escalation", []byte(escV2))
	if err != nil {
		t.Fatal(err)
	}
	other := strings.Replace(escV2, `"board_after": 4`, `"board_after": 5`, 1)
	second, err := a.ProposeChange("dev", "rules", "escalation", []byte(other))
	if err != nil {
		t.Fatal(err)
	}
	if first.Base != 1 || second.Base != 1 {
		t.Fatalf("bases = %d, %d; want 1", first.Base, second.Base)
	}
	if err := a.ConfirmChange(first.ID, "meera", "5529", first.Hash); err != nil {
		t.Fatal(err)
	}
	if ch, _ := a.Change(second.ID); ch.Status != "superseded" {
		t.Fatalf("sibling status = %s, want superseded", ch.Status)
	}
	if err := a.ConfirmChange(second.ID, "meera", "5529", second.Hash); err == nil {
		t.Fatal("confirmed a proposal based on a version no longer in force")
	}
	if a.Escalation().BoardAfter != 4 {
		t.Fatalf("board_after = %d, want 4", a.Escalation().BoardAfter)
	}
	// A rollback proposed on version 2 cannot land once version 2 is gone.
	rb, err := a.ProposeRollback("dev", "rules", "escalation")
	if err != nil {
		t.Fatal(err)
	}
	if rb.Base != 2 {
		t.Fatalf("rollback base = %d", rb.Base)
	}
	third := proposeAndConfirm(t, a, "rules", "escalation", other)
	if third.Base != 2 {
		t.Fatalf("third base = %d", third.Base)
	}
	if err := a.ConfirmChange(rb.ID, "meera", "5529", rb.Hash); err == nil {
		t.Fatal("a stale rollback was confirmed")
	}
	if a.Escalation().BoardAfter != 5 {
		t.Fatal("the stale rollback changed the ladder")
	}
}
