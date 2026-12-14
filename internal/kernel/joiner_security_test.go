package kernel

import (
	"bytes"
	"net/http"
	"strings"
	"testing"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// Two joiners with the same name never share an address: the next suffix
// is taken (spec A8), and addresses already on file are skipped. Real
// Entra (ObjectConflict on UPN) needs a tenant: proved here on the stand-in
// directory, which refuses a taken address with 409.
func TestA8SameNameJoinersGetDistinctUPNs(t *testing.T) {
	a, _ := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	in1 := joiner("72001", "B3", "Technology", "Employee", "2027-01-20")
	in2 := joiner("72002", "B3", "Technology", "Employee", "2027-01-20")
	openJoiner(t, a, in1)
	openJoiner(t, a, in2)
	e1, _ := a.Employee("72001")
	e2, _ := a.Employee("72002")
	if e1.Email != "asha.verma@corp.example" || e2.Email != "asha.verma2@corp.example" {
		t.Fatalf("UPNs = %s, %s", e1.Email, e2.Email)
	}
	// riya.sharma and riya.sharma2 are already held by employees on file.
	in3 := joiner("72003", "B3", "Technology", "Employee", "2027-01-20")
	in3.Name = "Riya Sharma"
	openJoiner(t, a, in3)
	if e3, _ := a.Employee("72003"); e3.Email != "riya.sharma3@corp.example" {
		t.Fatalf("UPN = %s, want riya.sharma3@corp.example", e3.Email)
	}
}

// A name with no usable letters gives no address: refused, never guessed.
func TestEmptyUPNRefused(t *testing.T) {
	a, _ := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	in := joiner("72004", "B3", "Technology", "Employee", "2027-01-20")
	in.Name = "Ω —"
	if err := a.OpenJoinerCase(in); err == nil {
		t.Fatal("a joiner with no usable name was opened")
	}
	// From the HRIS the same record goes to HR Ops instead of retrying forever.
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	b, _ := newJoinerApp(t, withHRIS(f))
	f.put("72005", "B3", "Technology", "Employee", "2027-01-20")
	f.recs["72005"] = func() hris.Associate { x := f.recs["72005"]; x.Name = "Ω"; return x }()
	_ = b.IngestEvent(pendingEvent("72005", "2027-01-20"))
	b.Tick()
	b.Tick()
	n := 0
	for _, it := range b.InDoubt(true) {
		if it.CaseID == "JOIN-72005" && it.OwnerRole == "hrops" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("in-doubt items for the refused joiner = %d, want 1", n)
	}
}

// Directory effects are keyed on the employee id, and the directory
// refuses to enable an account that belongs to someone else.
func TestDirectoryKeyedOnEmployeeID(t *testing.T) {
	a, srv := newJoinerApp(t)
	for _, act := range []string{"directory.account.create", "directory.account.enable"} {
		_, spec, err := a.adapters.Resolve(act)
		if err != nil || len(spec.IdentityFields) != 1 || spec.IdentityFields[0] != "employee_id" {
			t.Fatalf("%s identity fields = %v, %v", act, spec.IdentityFields, err)
		}
	}
	body := []byte(`{"email":"riya.sharma@corp.example","employee_id":"72999"}`)
	resp, err := http.Post(srv.URL+"/directory/enable", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("enable of another person's account = %d, want 409", resp.StatusCode)
	}
}

// Access is enabled only once readiness is attributed, even on the DOJ.
func TestEnableWaitsForReadiness(t *testing.T) {
	a, srv := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	setLie(t, srv.URL, "mail")
	c := openJoiner(t, a, joiner("72006", "B3", "Technology", "Employee", "2026-12-16"))
	tk := openTaskFor(t, a, c.ID, "kit_confirm")
	if err := a.CompleteTask(tk.ID, "dev", ""); err != nil {
		t.Fatal(err)
	}
	setToday(t, a, "2026-12-16")
	if st := stepStatus(a, c.ID, "welcome_mail"); st != core.StepInDoubt {
		t.Fatalf("mail = %s, want in doubt", st)
	}
	if st := stepStatus(a, c.ID, "enable"); st != core.StepPending {
		t.Fatalf("enable = %s while readiness is not attributed", st)
	}
}

// The duplicate-record check works on the personal address the offer
// carries and on addresses already on file.
func TestStartOnboardingDuplicateCheck(t *testing.T) {
	a, _ := newJoinerApp(t)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	in := OfferInput{Name: "Kiran Rao", Email: "kiran.rao@mail.example", Title: "Analyst",
		ManagerID: "EMP-0870", Location: "Gurugram", JoiningDate: "2026-12-30", MonthlyGross: 90000}
	if _, err := a.StartOnboarding("dev", in); err != nil {
		t.Fatal(err)
	}
	in.Name = "Kiran R. Rao"
	in.Email = "  KIRAN.RAO@mail.example "
	if _, err := a.StartOnboarding("dev", in); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("second offer with the same personal address: %v", err)
	}
	in.Email = "riya.sharma@corp.example"
	if _, err := a.StartOnboarding("dev", in); err == nil {
		t.Fatal("an address already held by an employee was accepted")
	}
	// The same check guards HRIS joiners.
	j := joiner("72007", "B3", "Technology", "Employee", "2027-01-20")
	j.PersonalEmail = "kiran.rao@mail.example"
	if err := a.OpenJoinerCase(j); err == nil || !strings.Contains(err.Error(), "duplicate") {
		t.Fatalf("HRIS joiner with a personal address already on file: %v", err)
	}
}
