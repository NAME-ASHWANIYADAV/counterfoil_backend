package kernel

import (
	"net/http/httptest"
	"path/filepath"
	"testing"

	"counterfoil/internal/core"
)

func testJoinerRules(t *testing.T) *JoinerRules {
	t.Helper()
	jr, err := LoadJoinerRules(filepath.Join("..", "..", "rules", "joiners.json"))
	if err != nil {
		t.Fatal(err)
	}
	return jr
}

// newJoinerApp is a kernel over the mock server with the onboarding
// package activated by two named people.
func newJoinerApp(t *testing.T, opts ...func(*Config)) (*App, *httptest.Server) {
	t.Helper()
	a, srv := newTestApp(t, opts...)
	if err := a.Activate("onboarding", "meera", "dev"); err != nil {
		t.Fatalf("activate onboarding: %v", err)
	}
	return a, srv
}

// synthetic joiner; the values are made up.
func joiner(id, band, unit, contract, doj string) JoinerInput {
	return JoinerInput{
		CaseID: "JOIN-" + id, EmployeeID: id, Name: "Asha Verma", PersonalEmail: "asha." + id + "@mail.example",
		ManagerID: "EMP-0870", Location: "Gurugram", DOJ: doj,
		Band: band, L1Unit: unit, ContractType: contract, Source: "test",
	}
}

func openJoiner(t *testing.T, a *App, in JoinerInput) *core.Case {
	t.Helper()
	if err := a.OpenJoinerCase(in); err != nil {
		t.Fatalf("open joiner: %v", err)
	}
	c, ok := a.Case(in.CaseID)
	if !ok {
		t.Fatalf("no case %s", in.CaseID)
	}
	return c
}

func openTaskFor(t *testing.T, a *App, caseID, stepID string) *core.Task {
	t.Helper()
	for _, tk := range a.TasksFor("hrops", "dev") {
		if tk.CaseID == caseID && tk.StepID == stepID {
			return tk
		}
	}
	return nil
}

func stepStatus(a *App, caseID, stepID string) core.StepStatus {
	c, ok := a.Case(caseID)
	if !ok || c.Steps[stepID] == nil {
		return ""
	}
	return c.Steps[stepID].Status
}

func TestKitRulesFromConfig(t *testing.T) {
	jr := testJoinerRules(t)
	if k, ok := jr.MatchKit("B3", "Technology", "Employee"); !ok || k.ID != "tech-dev" {
		t.Fatalf("B3 Technology = %+v %v", k, ok)
	}
	if k, ok := jr.MatchKit("b5", "Finance", "Employee"); !ok || k.ID != "standard" {
		t.Fatalf("b5 Finance = %+v %v", k, ok)
	}
	if k, ok := jr.MatchKit("TBD", "Technology", "Employee"); ok {
		t.Fatalf("Band TBD matched %+v; it must go to HR Ops", k)
	}
	if e, listed := jr.EligibilityFor("third party"); !listed || e.Kit || e.Account {
		t.Fatalf("Third Party = %+v %v", e, listed)
	}
	if got := jr.UPN("Asha  K. Verma"); got != "asha.verma@corp.example" {
		t.Fatalf("UPN = %s", got)
	}
}

// The joiner journey end to end on the vendor-neutral actions: a default
// kit from the rules, HR Ops confirms it, then a ticket, a disabled account
// and the joining mail, each read back from the target; the readiness check;
// the account enabled.
func TestJoinerPackageV2Runs(t *testing.T) {
	a, srv := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	c := openJoiner(t, a, joiner("70001", "B3", "Technology", "Employee", "2026-12-16"))
	if got := factStr(c, "kit_proposal"); got != "tech-dev" {
		t.Fatalf("kit proposal = %q", got)
	}
	tk := openTaskFor(t, a, c.ID, "kit_confirm")
	if tk == nil {
		t.Fatal("no kit confirmation task for HR Ops")
	}
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 0 {
		t.Fatalf("ticket raised before HR Ops confirmed the kit: %d", n)
	}
	if err := a.CompleteTask(tk.ID, "dev", "kit ok"); err != nil {
		t.Fatal(err)
	}
	// The readiness check runs on DOJ-1 and the enable on the DOJ.
	setToday(t, a, "2026-12-15")
	setToday(t, a, "2026-12-16")
	tickets := mockRecords(t, srv, "itsm/tickets", "")
	if len(tickets) != 1 || tickets[0]["asset"] != "tech-dev" || tickets[0]["employee_id"] != "70001" {
		t.Fatalf("tickets = %+v", tickets)
	}
	acct := mockRecords(t, srv, "directory/users", "")
	var found map[string]any
	for _, r := range acct {
		if r["employee_id"] == "70001" {
			found = r
		}
	}
	if found == nil || found["email"] != "asha.verma@corp.example" {
		t.Fatalf("account = %+v", found)
	}
	var mail []map[string]any
	for _, m := range mockRecords(t, srv, "mail/messages", "") {
		if m["type"] == "joining_formalities" {
			mail = append(mail, m)
		}
	}
	if len(mail) != 1 || mail[0]["email"] != "asha.70001@mail.example" {
		t.Fatalf("mail = %+v", mail)
	}
	for _, s := range []string{"it_ticket", "account", "welcome_mail", "day1_check", "enable"} {
		if st := stepStatus(a, c.ID, s); st != core.StepDone {
			t.Fatalf("step %s = %s", s, st)
		}
	}
	if found2 := mockRecords(t, srv, "directory/users", ""); func() bool {
		for _, r := range found2 {
			if r["employee_id"] == "70001" {
				return r["status"] == "enabled"
			}
		}
		return false
	}() == false {
		t.Fatal("account not enabled")
	}
	// The personal address stays out of the receipts.
	for _, r := range a.Receipts(0, "") {
		for _, v := range r.Data {
			if s, ok := v.(string); ok && s == "asha.70001@mail.example" {
				t.Fatalf("personal email in receipt %s", r.Action)
			}
		}
	}
	// The case closes once Admin's row shows Done with a seat and card.
	if cc, _ := a.Case(c.ID); cc.Status == core.CaseClosed {
		t.Fatal("case closed before Admin filled the row")
	}
	row := sheetRowFor(t, srv, "70001")
	adminEdits(t, srv, row["id"].(string), map[string]any{"status": "Done", "seat_no": "G-2", "card_no": "C-70001"})
	a.Tick()
	if cc, _ := a.Case(c.ID); cc.Status != core.CaseClosed {
		t.Fatalf("case status = %s", cc.Status)
	}
}

// A9: no kit rule matches (Band TBD): nothing is guessed, HR Ops must
// choose a kit the rules know.
func TestA9NoKitRuleHROpsChooses(t *testing.T) {
	a, srv := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	c := openJoiner(t, a, joiner("70002", "TBD", "Technology", "Employee", "2026-12-16"))
	if got := factStr(c, "kit_proposal"); got != "" {
		t.Fatalf("a kit was guessed: %q", got)
	}
	tk := openTaskFor(t, a, c.ID, "kit_confirm")
	if tk == nil {
		t.Fatal("no task for HR Ops")
	}
	if err := a.CompleteTask(tk.ID, "dev", "fine"); err == nil {
		t.Fatal("confirmed with no kit chosen")
	}
	if err := a.ConfirmKit(tk.ID, "dev", "gold-plated"); err == nil {
		t.Fatal("accepted a kit the rules do not know")
	}
	if err := a.ConfirmKit(tk.ID, "riya", "standard"); err == nil {
		t.Fatal("someone outside HR Ops chose the kit")
	}
	if err := a.ConfirmKit(tk.ID, "dev", "standard"); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	tickets := mockRecords(t, srv, "itsm/tickets", "")
	if len(tickets) != 1 || tickets[0]["asset"] != "standard" {
		t.Fatalf("tickets = %+v", tickets)
	}
	if cc, _ := a.Case(c.ID); factStr(cc, "kit") != "standard" || factStr(cc, "kit_confirmed_by") != "dev" {
		t.Fatalf("facts = %+v", cc.Facts)
	}
}

// S13: eligibility per contract type comes from config. A third party gets
// no kit and no account; a consultant gets an account but no kit.
func TestContractTypeEligibility(t *testing.T) {
	a, srv := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	tp := openJoiner(t, a, joiner("70003", "B3", "Technology", "Third Party", "2026-12-16"))
	co := openJoiner(t, a, joiner("70004", "B3", "Technology", "Consultant", "2026-12-16"))
	for _, c := range []*core.Case{tp, co} {
		tk := openTaskFor(t, a, c.ID, "kit_confirm")
		if tk == nil {
			t.Fatalf("%s: no task", c.ID)
		}
		if factStr(c, "kit_proposal") != "none" {
			t.Fatalf("%s: proposal = %q, want none", c.ID, factStr(c, "kit_proposal"))
		}
		if err := a.CompleteTask(tk.ID, "dev", ""); err != nil {
			t.Fatal(err)
		}
	}
	a.Tick()
	if n := len(mockRecords(t, srv, "itsm/tickets", "")); n != 0 {
		t.Fatalf("tickets for ineligible joiners: %d", n)
	}
	// The enable waits for the readiness check (DOJ-1) before it is judged.
	setToday(t, a, "2026-12-15")
	for _, s := range []string{"it_ticket", "account", "enable"} {
		if st := stepStatus(a, tp.ID, s); st != core.StepSkipped {
			t.Fatalf("third party %s = %s, want skipped", s, st)
		}
	}
	if st := stepStatus(a, co.ID, "it_ticket"); st != core.StepSkipped {
		t.Fatalf("consultant ticket = %s", st)
	}
	if st := stepStatus(a, co.ID, "account"); st != core.StepDone {
		t.Fatalf("consultant account = %s", st)
	}
	if st := stepStatus(a, tp.ID, "welcome_mail"); st != core.StepDone {
		t.Fatalf("third party mail = %s", st)
	}
}
