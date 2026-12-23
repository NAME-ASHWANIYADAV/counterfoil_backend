package webapp

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"counterfoil/internal/core"
)

func get(s *Server, c *http.Cookie, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", path, nil)
	if c != nil {
		req.AddCookie(c)
	}
	s.Handler().ServeHTTP(rec, req)
	return rec
}

// Visibility is deny by default: a role not named in spec §6 sees nothing,
// and the Admin desk sees no case or person outside its own work.
func TestVisibilityDenyByDefault(t *testing.T) {
	s, app := newTestServer(t)
	emp, _ := app.Employee("EMP-1042")
	c := &core.Case{ID: "EXIT-0001", Package: "exits", EmployeeID: emp.ID}
	for _, role := range []string{"admin", "it", "", "someone-new"} {
		u := core.User{ID: "x", Role: role}
		if canSeeEmployee(u, emp) {
			t.Fatalf("role %q sees employee %s", role, emp.ID)
		}
		if s.canSeeCase(u, c) {
			t.Fatalf("role %q sees case %s", role, c.ID)
		}
	}
	for _, role := range []string{"hrops", "hradmin", "auditor", "payroll"} {
		if !canSeeEmployee(core.User{Role: role}, emp) || !s.canSeeCase(core.User{Role: role}, c) {
			t.Fatalf("role %q lost access", role)
		}
	}
	// A leaver sees only their own record.
	if !canSeeEmployee(core.User{Role: "leaver", EmpID: "EMP-1042"}, emp) ||
		canSeeEmployee(core.User{Role: "leaver", EmpID: "EMP-0870"}, emp) {
		t.Fatal("leaver scope wrong")
	}
}

// The Admin persona cannot open an unrelated case, receipt, approval or
// employee page; its own work page opens.
func TestAdminPersonaScoped(t *testing.T) {
	s, app := newTestServer(t)
	if _, err := app.StartResignation("EMP-1042", ""); err != nil {
		t.Fatal(err)
	}
	var caseID string
	for _, c := range app.Cases() {
		caseID = c.ID
	}
	c := signIn(t, s, "sunita")
	for _, path := range []string{"/cases/" + caseID, "/receipts/1", "/approvals/AP-0001", "/people/EMP-1042", "/people", "/cases", "/clocks"} {
		if rec := get(s, c, path); rec.Code != http.StatusForbidden {
			t.Fatalf("admin GET %s = %d, want 403", path, rec.Code)
		}
	}
	if rec := get(s, c, "/work"); rec.Code != http.StatusOK {
		t.Fatalf("admin GET /work = %d", rec.Code)
	}
}

// 6.6: the persona picker names each persona's row of the HRIS file, by
// associate ID only.
func TestLoginShowsPersonaRows(t *testing.T) {
	s, app := newTestServer(t)
	body := get(s, nil, "/login").Body.String()
	for u, id := range app.PersonaRows() {
		if !strings.Contains(body, "HRIS row "+id) {
			t.Fatalf("login page lacks %s's row %s", u, id)
		}
	}
}

// A manager opens a counterfoil only when its case is one they can see:
// their own team's, never another team's.
func TestManagerReceiptScoped(t *testing.T) {
	s, app := newTestServer(t)
	own, err := app.StartResignation("EMP-1042", "") // Arjun's report
	if err != nil {
		t.Fatal(err)
	}
	other, err := app.StartResignation("EMP-2217", "") // another team
	if err != nil {
		t.Fatal(err)
	}
	seqFor := func(caseID string) int64 {
		for seq := int64(1); seq < 500; seq++ {
			if rc, ok := app.ReceiptBySeq(seq); ok && rc.CaseID == caseID {
				return seq
			}
		}
		t.Fatalf("no receipt for %s", caseID)
		return 0
	}
	c := signIn(t, s, "arjun")
	if rec := get(s, c, "/receipts/"+strconv.FormatInt(seqFor(other), 10)); rec.Code != http.StatusForbidden {
		t.Fatalf("manager GET other team's receipt = %d, want 403", rec.Code)
	}
	if rec := get(s, c, "/receipts/"+strconv.FormatInt(seqFor(own), 10)); rec.Code != http.StatusOK {
		t.Fatalf("manager GET own team's receipt = %d, want 200", rec.Code)
	}
}
