package proof

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// testFuncs maps "pkg.TestName" for every test function in the
// repository's internal packages, read from source.
func testFuncs(t *testing.T) map[string]bool {
	t.Helper()
	re := regexp.MustCompile(`(?m)^func (Test[A-Za-z0-9_]+)\(t \*testing\.T\)`)
	out := map[string]bool{}
	root := filepath.Join("..", "..")
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, "_test.go") {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, filepath.Dir(p))
		pkg := filepath.ToSlash(rel)
		for _, m := range re.FindAllStringSubmatch(string(b), -1) {
			out[pkg+"."+m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestCaseIDs(t *testing.T) {
	for name, want := range map[string]string{
		"TestA1DOJChangeUrgent":                     "A1",
		"TestA10FarDOJTasksFromTMinus10":            "A10",
		"TestD1G5RuleEditNewCasesOnlyAndRollback":   "D1 G5",
		"TestF3F7F9ReadinessBoard":                  "F3 F7 F9",
		"TestD2D12FFDoesNotWaitForLaptop":           "D2 D12",
		"TestG6FieldLeak":                           "G6",
		"TestB3InjectedDuplicateWebhook":            "B3",
		"TestCanaryLyingReplyHeld":                  "",
		"TestExpiredTokenRefreshedOnce":             "",
		"TestD11ReservedApprovalUnassignableGoesTo": "D11",
	} {
		if got := strings.Join(CaseIDs(name), " "); got != want {
			t.Errorf("CaseIDs(%s) = %q, want %q", name, got, want)
		}
	}
}

// Every drill-named test in the drill packages belongs to a case in the
// catalog, every case has at least one test, and every explicit test the
// catalog names exists, so the table cannot drift from the code.
func TestCatalogMatchesTheTests(t *testing.T) {
	funcs := testFuncs(t)
	cases := map[string]Case{}
	for _, c := range Catalog() {
		if _, dup := cases[c.ID]; dup {
			t.Fatalf("case %s twice in the catalog", c.ID)
		}
		if c.Journey == "" || c.Proves == "" {
			t.Errorf("case %s has no journey or claim", c.ID)
		}
		cases[c.ID] = c
	}
	covered := map[string]int{}
	for k := range funcs {
		pkg, name, _ := strings.Cut(k, ".")
		if !namedPackage(pkg) {
			continue
		}
		for _, id := range CaseIDs(name) {
			if _, ok := cases[id]; !ok {
				t.Errorf("%s names case %s, which is not in the catalog", k, id)
			}
			covered[id]++
		}
	}
	for _, c := range cases {
		for _, ref := range c.Tests {
			if !funcs[ref.Pkg+"."+ref.Name] {
				t.Errorf("case %s names %s.%s, which does not exist", c.ID, ref.Pkg, ref.Name)
			}
			covered[c.ID]++
		}
		if covered[c.ID] == 0 && !c.NotDrilled {
			t.Errorf("case %s has no test", c.ID)
		}
		if covered[c.ID] > 0 && c.NotDrilled {
			t.Errorf("case %s is marked not drilled but has a test", c.ID)
		}
	}
}

func TestPatternRunsEveryCatalogTest(t *testing.T) {
	re := regexp.MustCompile(DrillPattern())
	for _, c := range Catalog() {
		for _, ref := range c.Tests {
			if !re.MatchString(ref.Name) {
				t.Errorf("pattern misses %s", ref.Name)
			}
		}
	}
	if !re.MatchString("TestA1DOJChangeUrgent") || re.MatchString("TestAdapterStatusPerFamilyX") {
		t.Fatal("pattern does not select drill names alone")
	}
}

func sampleResults() map[string]*Result {
	k := "counterfoil/internal/kernel"
	ev := func(n int, states string) string {
		return "    t.go:1: " + MarkerLine("cfoil-evidence", map[string]string{"receipts": strconv.Itoa(n), "intents": states, "in_doubt_open": "1"}) + "\n"
	}
	return map[string]*Result{
		Key(k, "TestD4AmountChangedAfterApprovalRefused"): {Package: k, Name: "TestD4AmountChangedAfterApprovalRefused", Status: StatusPass,
			Output: []string{ev(10, "COMMITTED:2"), ev(40, "COMMITTED:3,IN_DOUBT:1")}},
		Key(k, "TestD2D12FFDoesNotWaitForLaptop"): {Package: k, Name: "TestD2D12FFDoesNotWaitForLaptop", Status: StatusPass,
			Output: []string{ev(5, "COMMITTED:1")}},
		Key(k, "TestD5CreatedButNothingStoredCaughtByReadBack"): {Package: k, Name: "TestD5CreatedButNothingStoredCaughtByReadBack", Status: StatusFail},
		Key("counterfoil/internal/adapters/zoho_desk", "TestThrottled"): {Package: "counterfoil/internal/adapters/zoho_desk",
			Name: "TestThrottled", Status: StatusPass},
		Key(k, "TestUnrelated"): {Package: k, Name: "TestUnrelated", Status: StatusFail},
	}
}

func TestBuildReport(t *testing.T) {
	rep := BuildReport(sampleResults())
	row := func(id string) Row {
		for _, r := range rep.Rows {
			if r.Case.ID == id {
				return r
			}
		}
		t.Fatalf("no row %s", id)
		return Row{}
	}
	d4 := row("D4")
	if d4.Status() != StatusPass || d4.Receipts != 40 || d4.Intents["COMMITTED"] != 3 || d4.Intents["IN_DOUBT"] != 1 {
		t.Fatalf("D4 = %+v (evidence must be the largest marker of a test)", d4)
	}
	if row("D2").Pass != 1 || row("D12").Pass != 1 {
		t.Fatal("a test naming two cases counts for both")
	}
	if row("D5").Status() != StatusFail {
		t.Fatal("D5 failed")
	}
	i3 := row("I3")
	if i3.Pass != 1 || i3.NotRun == 0 || i3.Status() != StatusFail {
		t.Fatalf("I3 = %+v: a catalog test that did not run fails the case", i3)
	}
	if row("A1").Status() != StatusFail || row("A1").NotRun == 0 {
		t.Fatalf("a named case with no result fails: %+v", row("A1"))
	}
	if rep.Passed() >= rep.Total() || rep.Total() != len(Catalog())-rep.NotDrilled() {
		t.Fatalf("passed %d total %d", rep.Passed(), rep.Total())
	}
	txt := rep.Text()
	for _, want := range []string{"D4", "PASS", "FAIL", "40 receipts", "IN_DOUBT 1", "adapter test"} {
		if !strings.Contains(txt, want) {
			t.Errorf("table lacks %q:\n%s", want, txt)
		}
	}
	if md := rep.Markdown(); !strings.Contains(md, "| D4 |") {
		t.Errorf("markdown lacks the D4 row:\n%s", md)
	}
}
