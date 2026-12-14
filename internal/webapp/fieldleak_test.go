package webapp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/kernel"
	"counterfoil/internal/mocksrv"
)

type leakClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *leakClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.t }
func (c *leakClock) set(t *testing.T, day, hhmm string) {
	t.Helper()
	ist, _ := time.LoadLocation("Asia/Kolkata")
	at, err := time.ParseInLocation("2006-01-02 15:04", day+" "+hhmm, ist)
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	c.t = at
	c.mu.Unlock()
	t.Setenv("CFOIL_DEMO_DATE", day)
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for i := 0; i < 750; i++ {
		if ok() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// newLeakServer has an exit case for EMP-1042 (synthetic) taken to its
// staged settlement, and a joiner case for 79001 (synthetic) with IT and
// Admin work, so every role has something to look at.
func newLeakServer(t *testing.T) (*Server, *kernel.App) {
	t.Helper()
	root := filepath.Join("..", "..")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)
	clk := &leakClock{}
	clk.set(t, "2026-12-16", "10:00")
	app, err := kernel.New(kernel.Config{
		DataDir: t.TempDir(), MocksURL: srv.URL, SignerURL: "http://127.0.0.1:1",
		ExtDir:          filepath.Join(root, "extensions"),
		PolicyPath:      filepath.Join(root, "policy", "reserved.json"),
		RulesPath:       filepath.Join(root, "rules", "rulepack.json"),
		UsersPath:       filepath.Join(root, "rules", "users.json"),
		EmployeesPath:   filepath.Join(root, "rules", "employees.json"),
		DispatchTimeout: 2 * time.Second,
		Now:             clk.Now,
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
	id, err := app.StartResignation("EMP-1042", "2026-12-18")
	if err != nil {
		t.Fatal(err)
	}
	var ap *core.Approval
	waitUntil(t, "RSV-1 approval", func() bool {
		for _, x := range app.ApprovalsFor("arjun") {
			if x.CaseID == id {
				ap = x
			}
		}
		return ap != nil
	})
	if err := app.DecideApproval(ap.ID, "arjun", "2201", true, map[string]any{"last_working_day": "2026-12-18"}, "ok"); err != nil {
		t.Fatal(err)
	}
	step := func(sid string) core.StepStatus {
		c, _ := app.Case(id)
		if st := c.Steps[sid]; st != nil {
			return st.Status
		}
		return ""
	}
	waitUntil(t, "revoke_card", func() bool { return step("revoke_card") == core.StepDone })
	resp, err := http.Get(srv.URL + "/cards/requests")
	if err != nil {
		t.Fatal(err)
	}
	var rows []map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&rows)
	resp.Body.Close()
	for _, row := range rows {
		if row["type"] == "Revoke" {
			b, _ := json.Marshal(map[string]any{"id": row["id"], "status": "Done"})
			if r, err := http.Post(srv.URL+"/sheet/edit", "application/json", bytes.NewReader(b)); err != nil || r.StatusCode != 200 {
				t.Fatalf("sheet edit: %v", err)
			}
		}
	}
	var handover *core.Task
	waitUntil(t, "handover task", func() bool {
		for _, tk := range app.TasksFor("manager", "arjun") {
			if tk.CaseID == id && tk.StepID == "handover" {
				handover = tk
			}
		}
		return handover != nil
	})
	if err := app.CompleteTask(handover.ID, "arjun", "handed over"); err != nil {
		t.Fatal(err)
	}
	clk.set(t, "2026-12-18", "18:00")
	app.Tick()
	waitUntil(t, "revoke_sessions", func() bool { return step("revoke_sessions") == core.StepDone })
	clk.set(t, "2026-12-21", "09:00")
	app.Tick()
	waitUntil(t, "ff_stage", func() bool { return step("ff_stage") == core.StepDone })
	s, err := New(app)
	if err != nil {
		t.Fatal(err)
	}
	return s, app
}

// detectors are the ways a field's value can show on a page. Values too
// generic to find by text (a 0.4 basic share) are listed in leakUnchecked.
func detectors(e core.Employee) map[string][]string {
	d := map[string][]string{
		"email":              {e.Email},
		"manager_id":         {e.ManagerID},
		"location":           {e.Location},
		"join_date":          {e.JoinDate, kernel.FDisplay(e.JoinDate)},
		"monthly_gross_inr":  {strconv.FormatFloat(e.MonthlyGross, 'f', 0, 64), inrText(e.MonthlyGross)},
		"leave_balance_days": {fmt.Sprintf("%.1f days", e.LeaveBalanceDays), fmt.Sprintf(">%.1f<", e.LeaveBalanceDays)},
		"card_id":            {e.CardID},
		"payroll_id":         {e.PayrollID},
		"assets":             e.Assets,
		"title":              {e.Title},
		"name":               {e.Name},
	}
	return d
}

var leakUnchecked = map[string]string{
	"id":          "an identifier every role may see",
	"basic_share": "a small fraction that is never rendered and too generic to find by text",
}

func inrText(f float64) string {
	s := strconv.FormatFloat(f, 'f', 0, 64)
	if len(s) <= 3 {
		return "₹" + s
	}
	head, tail := s[:len(s)-3], s[len(s)-3:]
	var parts []string
	for len(head) > 2 {
		parts = append([]string{head[len(head)-2:]}, parts...)
		head = head[:len(head)-2]
	}
	if head != "" {
		parts = append([]string{head}, parts...)
	}
	return "₹" + strings.Join(parts, ",") + "," + tail
}

// fillRoute turns a registered GET pattern into the concrete paths to
// fetch. A pattern the test cannot fill fails the test, so a new route is
// never skipped silently.
func fillRoute(t *testing.T, s *Server, app *kernel.App, pattern string) []string {
	t.Helper()
	p := strings.TrimPrefix(pattern, "GET ")
	p = strings.TrimSuffix(p, "{$}")
	if !strings.Contains(p, "{") {
		return []string{p}
	}
	var ids []string
	switch {
	case strings.HasPrefix(p, "/cases/"), strings.HasPrefix(p, "/settlement/"), strings.HasPrefix(p, "/letter/"),
		strings.HasPrefix(p, "/offers/"):
		for _, c := range app.Cases() {
			ids = append(ids, c.ID)
		}
	case strings.HasPrefix(p, "/approvals/"):
		for _, u := range app.Users() {
			for _, ap := range app.ApprovalsFor(u.ID) {
				ids = append(ids, ap.ID)
			}
		}
	case strings.HasPrefix(p, "/receipts/"):
		for _, r := range app.Receipts(0, "") {
			ids = append(ids, strconv.FormatInt(r.Seq, 10))
		}
	case strings.HasPrefix(p, "/people/"):
		for _, e := range app.Employees() {
			ids = append(ids, e.ID)
		}
		ids = append(ids, "79001")
	case strings.HasPrefix(p, "/survey/"):
		for _, u := range app.Users() {
			for _, tk := range app.TasksFor(u.Role, u.ID) {
				ids = append(ids, tk.ID)
			}
		}
	default:
		t.Fatalf("G6: no way to fill route %q; add it to fillRoute", pattern)
	}
	i, j := strings.Index(p, "{"), strings.Index(p, "}")
	var out []string
	for _, id := range ids {
		out = append(out, p[:i]+id+p[j+1:])
	}
	return out
}

// G6: walk every GET route as every persona, plain and as JSON, and check
// that no field outside the persona's allowlist in policy/fields.json
// appears: no employee field, no settlement line, no joiner's personal
// address or salary.
func TestG6FieldLeak(t *testing.T) {
	s, app := newLeakServer(t)
	fp := app.FieldPolicy()
	c, _ := app.Case("JOIN-79001")
	if c == nil {
		t.Fatal("no joiner case")
	}
	var exitCase *core.Case
	for _, x := range app.Cases() {
		if x.Package == "exits" {
			exitCase = x
		}
	}
	ff, ok := kernel.AsFF(exitCase.Facts["ff"])
	if !ok || len(ff.Lines) == 0 {
		t.Fatal("no staged settlement on the exit case")
	}
	var ffText []string
	for _, l := range ff.Lines {
		if l.Amount > 1000 {
			ffText = append(ffText, kernel.FormatINR(l.Amount))
		}
	}
	ffText = append(ffText, kernel.FormatINR(ff.Total))
	// The total as a step note or approval fact writes it (₹123456.00).
	ffText = append(ffText, fmt.Sprintf("%.2f", ff.Total))
	joinerText := []string{"kiran.79001@mail.example", "98765", "98,765"}

	fields := reflect.TypeOf(core.Employee{})
	for i := 0; i < fields.NumField(); i++ {
		tag := strings.Split(fields.Field(i).Tag.Get("json"), ",")[0]
		if _, ok := detectors(core.Employee{})[tag]; !ok && leakUnchecked[tag] == "" {
			t.Fatalf("employee field %s has no leak detector", tag)
		}
	}
	routes := s.GetRoutes()
	if len(routes) < 30 {
		t.Fatalf("only %d GET routes registered", len(routes))
	}
	walked := 0
	for _, u := range app.Users() {
		ck := signIn(t, s, u.ID)
		// A value the viewer may see in one place (their own location,
		// say) is not a leak when another record shares it.
		mayShow := map[string]bool{}
		for _, e := range app.Employees() {
			own := u.EmpID != "" && u.EmpID == e.ID
			if fp.Allows(u.Role, own, "id") {
				mayShow[e.ID] = true
			}
			for field, vals := range detectors(e) {
				if fp.Allows(u.Role, own, field) {
					for _, v := range vals {
						mayShow[v] = true
					}
				}
			}
		}
		for _, pat := range routes {
			if pat == "GET /logout" {
				continue
			}
			for _, path := range fillRoute(t, s, app, pat) {
				for _, q := range []string{"", "?format=json"} {
					rec := get(s, ck, path+q)
					if rec.Code != 200 {
						continue
					}
					walked++
					body := rec.Body.String()
					for _, e := range app.Employees() {
						own := u.EmpID != "" && u.EmpID == e.ID
						for field, vals := range detectors(e) {
							if fp.Allows(u.Role, own, field) {
								continue
							}
							for _, v := range vals {
								if v != "" && !mayShow[v] && strings.Contains(body, v) {
									t.Errorf("G6: %s (%s) GET %s shows %s of %s (%q)", u.ID, u.Role, path+q, field, e.ID, v)
								}
							}
						}
					}
					own := u.EmpID != "" && u.EmpID == exitCase.EmployeeID
					if !fp.Allows(u.Role, own, "case.ff") {
						for _, v := range ffText {
							if strings.Contains(body, v) {
								t.Errorf("G6: %s (%s) GET %s shows a settlement line (%q)", u.ID, u.Role, path+q, v)
							}
						}
					}
					for i, v := range joinerText {
						if f := []string{"email", "monthly_gross_inr", "monthly_gross_inr"}[i]; !fp.Allows(u.Role, false, f) {
							if strings.Contains(body, v) {
								t.Errorf("G6: %s (%s) GET %s shows the joiner's %q", u.ID, u.Role, path+q, v)
							}
						}
					}
				}
			}
		}
	}
	if walked < 100 {
		t.Fatalf("only %d pages opened", walked)
	}
}

// §6: an unknown role is allowed no field at all.
func TestFieldPolicyDenyByDefault(t *testing.T) {
	_, app := newTestServer(t)
	fp := app.FieldPolicy()
	for _, f := range []string{"id", "name", "email", "monthly_gross_inr", "case.ff"} {
		if fp.Allows("someone-new", false, f) || fp.Allows("", true, f) {
			t.Fatalf("an unknown role may see %s", f)
		}
	}
	for _, role := range []string{"it", "admin", "manager"} {
		for _, f := range []string{"monthly_gross_inr", "email", "leave_balance_days", "payroll_id", "case.ff"} {
			if fp.Allows(role, false, f) {
				t.Fatalf("%s may see %s", role, f)
			}
		}
	}
}

// G6: a record that merely references the viewer (as its manager or
// approver) is not the viewer's own: its own-only fields stay hidden.
func TestG6ReferenceIsNotOwnership(t *testing.T) {
	s, app := newLeakServer(t)
	arjun, _ := app.User("arjun")
	report, _ := app.Employee("EMP-1042")
	mgr, _ := app.Employee("EMP-0870")
	var exitCase *core.Case
	for _, c := range app.Cases() {
		if c.Package == "exits" {
			exitCase = c
		}
	}
	ff, _ := kernel.AsFF(exitCase.Facts["ff"])
	rcs := app.Receipts(0, exitCase.ID)
	type view struct {
		E        core.Employee
		Manager  core.Employee
		Approver core.Employee
		FF       *kernel.FFFacts
		Receipts []core.Receipt
	}
	got := s.filterFor(arjun, view{E: report, Manager: mgr, Approver: mgr, FF: &ff, Receipts: rcs}).(view)
	if got.FF != nil {
		t.Fatal("the report's settlement shows to their manager")
	}
	for _, r := range got.Receipts {
		if r.Data != nil {
			t.Fatalf("receipt %d's body shows to the manager", r.Seq)
		}
	}
	if got.E.MonthlyGross != 0 || got.E.Email != "" {
		t.Fatalf("report's own-only fields show: %+v", got.E)
	}
	if got.Manager.MonthlyGross == 0 {
		t.Fatal("the manager's own record lost its own fields")
	}
	// The case's subject sees their own settlement and receipts.
	riya, _ := app.User("riya")
	type caseView struct {
		C        *core.Case `field:"subject"`
		FF       *kernel.FFFacts
		Receipts []core.Receipt
	}
	own := s.filterFor(riya, caseView{C: exitCase, FF: &ff, Receipts: rcs}).(caseView)
	if own.FF == nil || len(own.Receipts) == 0 || own.Receipts[0].Data == nil {
		t.Fatal("the subject lost their own settlement or receipts")
	}
	// A struct without a designated subject is nobody's own.
	type untagged struct {
		Emp core.Employee
		FF  *kernel.FFFacts
	}
	if u := s.filterFor(riya, untagged{Emp: report, FF: &ff}).(untagged); u.FF != nil {
		t.Fatal("ownership was inherited from an untagged sibling")
	}
}
