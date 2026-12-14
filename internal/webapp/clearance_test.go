package webapp

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/kernel"
	"counterfoil/internal/mocksrv"
)

// newClearanceServer runs the kernel against the stand-ins with one exit
// case (a synthetic person in rules/employees.json) accepted by the manager.
func newClearanceServer(t *testing.T) (*Server, *kernel.App, string) {
	t.Helper()
	root := filepath.Join("..", "..")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-16")
	app, err := kernel.New(kernel.Config{
		DataDir: t.TempDir(), MocksURL: srv.URL, SignerURL: "http://127.0.0.1:1",
		ExtDir:          filepath.Join(root, "extensions"),
		PolicyPath:      filepath.Join(root, "policy", "reserved.json"),
		RulesPath:       filepath.Join(root, "rules", "rulepack.json"),
		UsersPath:       filepath.Join(root, "rules", "users.json"),
		EmployeesPath:   filepath.Join(root, "rules", "employees.json"),
		DispatchTimeout: 2 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = app.Close() })
	id, err := app.StartResignation("EMP-1042", "2026-12-18")
	if err != nil {
		t.Fatal(err)
	}
	var ap *core.Approval
	for i := 0; i < 250 && ap == nil; i++ {
		for _, x := range app.ApprovalsFor("arjun") {
			if x.CaseID == id {
				ap = x
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ap == nil {
		t.Fatal("no RSV-1 approval")
	}
	if err := app.DecideApproval(ap.ID, "arjun", "2201", true, map[string]any{"last_working_day": "2026-12-18"}, "ok"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 250; i++ {
		if c, _ := app.Case(id); c.Steps["revoke_card"].Status == core.StepDone {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	app.Tick()
	s, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	return s, app, id
}

// 6.3: the F&F owner (and HR) sees who has cleared, who has not, and since
// when; payroll is labelled the MYND stand-in; no salary or personal
// address is on the board; other roles are refused.
func TestClearanceBoardRoles(t *testing.T) {
	s, _, id := newClearanceServer(t)
	for _, u := range []string{"kavita", "dev", "meera", "aud"} {
		rec := get(s, signIn(t, s, u), "/clearance")
		if rec.Code != 200 {
			t.Fatalf("%s: %d", u, rec.Code)
		}
		body := rec.Body.String()
		for _, want := range []string{id, "Riya Sharma", "Account disabled", "Sessions revoked", "Access card",
			"Laptop", "F&amp;F", "MYND payroll (stand-in)", "not cleared", "since"} {
			if !strings.Contains(body, want) {
				t.Fatalf("%s's board lacks %q", u, want)
			}
		}
		for _, bad := range []string{"160000", "1,60,000", "riya.sharma@"} {
			if strings.Contains(body, bad) {
				t.Fatalf("%s's board shows %q", u, bad)
			}
		}
	}
	for _, u := range []string{"riya", "arjun", "sunita", "imran"} {
		if rec := get(s, signIn(t, s, u), "/clearance"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403", u, rec.Code)
		}
	}
}
