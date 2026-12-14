package webapp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/kernel"
	"counterfoil/internal/mocksrv"
)

// newBoardServer runs the kernel against the stand-in systems, with one
// synthetic joiner whose Admin row Admin marked Cannot do.
func newBoardServer(t *testing.T) (*Server, *kernel.App) {
	t.Helper()
	root := filepath.Join("..", "..")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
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
	if err := app.Activate("onboarding", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	if err := app.OpenJoinerCase(kernel.JoinerInput{
		CaseID: "JOIN-79001", EmployeeID: "79001", Name: "Kiran Bose", PersonalEmail: "kiran.79001@mail.example",
		ManagerID: "EMP-0870", Location: "Gurugram", DOJ: "2026-12-24", MonthlyGross: 98765,
		Band: "B3", L1Unit: "Technology", ContractType: "Employee", Source: "test",
	}); err != nil {
		t.Fatal(err)
	}
	for _, tk := range app.TasksFor("hrops", "dev") {
		if tk.CaseID == "JOIN-79001" {
			if err := app.CompleteTask(tk.ID, "dev", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	resp, err := http.Get(srv.URL + "/cards/requests")
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&rows)
	resp.Body.Close()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v", rows)
	}
	b, _ := json.Marshal(map[string]any{"id": rows[0]["id"], "status": "Cannot do", "admin_note": "no seat free"})
	if r, err := http.Post(srv.URL+"/sheet/edit", "application/json", bytes.NewReader(b)); err != nil || r.StatusCode != 200 {
		t.Fatalf("edit: %v", err)
	}
	app.Tick()
	s, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	return s, app
}

// 3.8 and §6: HR Ops sees each joiner's steps and Admin's Cannot do row in
// red; the Admin desk sees its rows with only Name, DOJ, unit and location,
// never the personal address, the salary or a case link; other roles are
// refused.
func TestReadinessBoardRoles(t *testing.T) {
	s, _ := newBoardServer(t)
	hr := get(s, signIn(t, s, "dev"), "/readiness")
	if hr.Code != 200 {
		t.Fatalf("hrops: %d", hr.Code)
	}
	body := hr.Body.String()
	for _, want := range []string{"JOIN-79001", "Kiran Bose", "Cannot do", "no seat free", "red"} {
		if !strings.Contains(body, want) {
			t.Fatalf("hrops board lacks %q", want)
		}
	}
	ad := get(s, signIn(t, s, "sunita"), "/readiness")
	if ad.Code != 200 {
		t.Fatalf("admin: %d", ad.Code)
	}
	body = ad.Body.String()
	if !strings.Contains(body, "Kiran Bose") || !strings.Contains(body, "Technology") {
		t.Fatal("admin board lacks its row")
	}
	for _, bad := range []string{"kiran.79001@mail.example", "98765", "98,765", "/cases/", "EMP-0870"} {
		if strings.Contains(body, bad) {
			t.Fatalf("admin board shows %q", bad)
		}
	}
	mg := get(s, signIn(t, s, "arjun"), "/readiness")
	if mg.Code != 200 || !strings.Contains(mg.Body.String(), "Kiran Bose") {
		t.Fatalf("manager of the joiner: %d", mg.Code)
	}
	// §6: a manager sees Name, DOJ, role and case status, not Admin's note,
	// the location or the seat and card.
	for _, bad := range []string{"no seat free", "Gurugram", "kiran.79001@mail.example", "98765"} {
		if strings.Contains(mg.Body.String(), bad) {
			t.Fatalf("manager board shows %q", bad)
		}
	}
	for _, u := range []string{"riya", "kavita"} {
		if rec := get(s, signIn(t, s, u), "/readiness"); rec.Code != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403", u, rec.Code)
		}
	}
}
