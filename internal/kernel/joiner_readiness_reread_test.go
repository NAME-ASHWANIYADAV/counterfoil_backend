package kernel

import (
	"strings"
	"testing"

	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/core"
)

// onboardingFake is a fake adapter declaring every onboarding action, with
// the arguments the kernel sends for each.
func onboardingFake() *adaptertest.Fake {
	actions := []string{"itsm.ticket.create", "itsm.ticket.update", "itsm.ticket.cancel",
		"directory.account.create", "directory.account.enable", "directory.account.disable", "directory.account.delete",
		"mail.send", "cards.issue", "cards.update", "cards.cancel"}
	f := adaptertest.New("fake", actions...)
	for _, act := range actions {
		spec := f.Spec.Actions[act]
		spec.WriteFields = []string{"employee_id", "type", "name", "due", "asset", "email", "enabled", "ticket_id",
			"priority", "status", "note", "date", "location", "unit", "requested_on", "request", "request_note", "ref"}
		spec.IdentityFields = []string{"employee_id"}
		f.Spec.Actions[act] = spec
	}
	return f
}

// fakeJoiner opens a joiner (DOJ 24 Dec, today 14 Dec) over the fake
// adapter, confirms the kit and runs it to T-3: ticket, account and
// joining mail stand at attributed evidence.
func fakeJoiner(t *testing.T, id string) (*App, *adaptertest.Fake, string) {
	t.Helper()
	f := onboardingFake()
	a := newFakeApp(t, fakeRegistry(t, f, "itsm", "directory", "mail", "cards"), t.TempDir())
	if err := a.Activate("onboarding", "meera", "dev"); err != nil {
		t.Fatalf("activate onboarding: %v", err)
	}
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	c := openJoiner(t, a, joiner(id, "B3", "Technology", "Employee", "2026-12-24"))
	confirmKit(t, a, c.ID)
	setToday(t, a, "2026-12-21")
	for _, s := range []string{"it_ticket", "account", "welcome_mail"} {
		if st := mustCase(t, a, c.ID).Steps[s]; st.Status != core.StepDone || st.Evidence != core.EvAttributed {
			t.Fatalf("%s = %+v before the readiness check", s, st)
		}
	}
	return a, f, c.ID
}

func intentFor(t *testing.T, a *App, caseID, stepID string) core.Intent {
	t.Helper()
	for _, in := range a.ledger.All() {
		if in.CaseID == caseID && in.StepID == stepID {
			return in
		}
	}
	t.Fatalf("no intent for %s/%s", caseID, stepID)
	return core.Intent{}
}

// §5A step 7: the DOJ-1 readiness check re-reads each system. A ticket
// deleted after it was created fails readiness, though the step's stored
// evidence still says attributed.
func TestDay1CheckRereadsTargetDeletedRecordFails(t *testing.T) {
	a, f, id := fakeJoiner(t, "78001")
	ref := core.Short(intentFor(t, a, id, "it_ticket").Key)
	delete(f.Records, ref)
	setToday(t, a, "2026-12-23")
	st := mustCase(t, a, id).Steps["day1_check"]
	if st.Status == core.StepDone {
		t.Fatalf("day1_check = %+v, want not ready: the ticket is gone from the target", st)
	}
	found := false
	for _, it := range a.InDoubt(true) {
		if it.CaseID == id && it.StepID == "day1_check" && strings.Contains(it.Reason, "it_ticket") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no HR Ops item naming the ticket: %+v", a.InDoubt(true))
	}
	if stepStatus(a, id, "enable") == core.StepDone {
		t.Fatal("the account was enabled on a failed readiness check")
	}
}

// A DOJ-changed joiner whose ticket was updated: readiness re-reads the
// ticket through the update intent (the current one), not the superseded
// create intent whose due date the ticket no longer holds.
func TestDay1CheckRereadsCurrentIntentAfterDOJChange(t *testing.T) {
	a, f, id := fakeJoiner(t, "78002")
	if err := a.IngestEvent(dojChanged("78002", "2026-12-24", "2027-01-20")); err != nil {
		t.Fatal(err)
	}
	a.Tick()
	var upd core.Intent
	for _, in := range a.ledger.All() {
		if in.CaseID == id && in.Action == "itsm.ticket.update" {
			upd = in
		}
	}
	if upd.State != core.IntentCommitted {
		t.Fatalf("update intent = %+v", upd)
	}
	// The target's ticket now carries the new due date: the create
	// intent's values no longer match it.
	create := intentFor(t, a, id, "it_ticket")
	rec := f.Records[core.Short(create.Key)]
	args := rec["args"].(map[string]any)
	args["due"] = "2027-01-20"
	setToday(t, a, "2027-01-19")
	st := mustCase(t, a, id).Steps["day1_check"]
	if st.Status != core.StepDone {
		t.Fatalf("day1_check = %+v, want ready on the updated ticket", st)
	}
	setToday(t, a, "2027-01-20")
	if st := stepStatus(a, id, "enable"); st != core.StepDone {
		t.Fatalf("enable = %s on the new DOJ", st)
	}
}
