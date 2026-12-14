package hris

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

// baseRow is a synthetic, fully valid Master Data row.
func baseRow() map[string]string {
	return map[string]string{
		ColID:                 "90001",
		ColName:               "Asha Example",
		ColStatus:             "Active",
		ColContractType:       "Employee",
		ColDOJ:                "01-04-2024",
		ColGroupDOJ:           "01-04-2024",
		ColDOB:                "29-02-1992",
		ColAddedDate:          "20-03-2024",
		ColWorkEmail:          "asha.example@example.test",
		ColPersonalEmail:      "asha@example.test",
		ColL1Manager:          "90002",
		ColL2Manager:          "90003",
		ColBand:               "Band 1",
		ColLocation:           "Test Tower",
		ColIsOnNotice:         "No",
		ColIsTerminated:       "No",
		ColDateOfExit:         "",
		ColSeparationApproved: "",
		ColNoticeStart:        "",
		ColLastLogin:          "",
	}
}

func hasIssue(issues []Issue, col, substr string) bool {
	for _, is := range issues {
		if is.Column == col && strings.Contains(is.Problem, substr) {
			return true
		}
	}
	return false
}

func TestParseValidRow(t *testing.T) {
	a, issues := ParseAssociate(baseRow())
	if len(issues) != 0 {
		t.Fatalf("issues = %v", issues)
	}
	if !a.DOB.Equal(day(1992, 2, 29)) || a.ID != "90001" || a.Location != "Test Tower" || a.IsOnNotice {
		t.Fatalf("a = %+v", a)
	}
}

func TestParseInvalidDate(t *testing.T) {
	r := baseRow()
	r[ColDOJ] = "31-02-2000"
	a, issues := ParseAssociate(r)
	if !a.DOJ.IsZero() || !hasIssue(issues, ColDOJ, "invalid date") {
		t.Fatalf("DOJ=%v issues=%v", a.DOJ, issues)
	}
}

func TestParseBlankDOBIsMissing(t *testing.T) {
	r := baseRow()
	r[ColDOB] = "  "
	a, issues := ParseAssociate(r)
	if !a.DOB.IsZero() || !hasIssue(issues, ColDOB, "missing") {
		t.Fatalf("DOB=%v issues=%v", a.DOB, issues)
	}
}

func TestParseOptionalBlankIsSilent(t *testing.T) {
	_, issues := ParseAssociate(baseRow()) // exit, notice, last login all blank
	if len(issues) != 0 {
		t.Fatalf("issues = %v", issues)
	}
}

func TestParseNoticeStartFormat(t *testing.T) {
	r := baseRow()
	r[ColNoticeStart] = "07-Oct-26"
	a, issues := ParseAssociate(r)
	if len(issues) != 0 || !a.NoticeStart.Equal(day(2026, 10, 7)) {
		t.Fatalf("NoticeStart=%v issues=%v", a.NoticeStart, issues)
	}
	r[ColNoticeStart] = "07-10-2026" // right date, wrong format for this column
	if _, issues := ParseAssociate(r); !hasIssue(issues, ColNoticeStart, "invalid date") {
		t.Fatalf("issues = %v", issues)
	}
}

func TestParseLastLoginWithTime(t *testing.T) {
	r := baseRow()
	r[ColLastLogin] = "03-12-2026 20:41"
	a, issues := ParseAssociate(r)
	if len(issues) != 0 || !a.LastLogin.Equal(time.Date(2026, 12, 3, 20, 41, 0, 0, time.UTC)) {
		t.Fatalf("LastLogin=%v issues=%v", a.LastLogin, issues)
	}
}

func TestParseBadBoolean(t *testing.T) {
	r := baseRow()
	r[ColIsOnNotice] = "Maybe"
	if _, issues := ParseAssociate(r); !hasIssue(issues, ColIsOnNotice, "") {
		t.Fatalf("issues = %v", issues)
	}
}

func TestStaleReport(t *testing.T) {
	today := day(2026, 12, 4)
	assocs := map[string]Associate{
		"1": {ID: "1", Status: "Pending", DOJ: day(2026, 11, 13)},
		"2": {ID: "2", Status: "Pending", DOJ: day(2026, 12, 20)},
		"3": {ID: "3", Status: "Active", IsOnNotice: true, SeparationRevokeReason: "Changed mind"},
		"4": {ID: "4", Status: "Active", IsOnNotice: true, DateOfExit: day(2026, 12, 1)},
		"5": {ID: "5", Status: "Active", IsOnNotice: true, DateOfExit: day(2026, 12, 31)},
	}
	got := map[string]bool{}
	for _, is := range StaleReport(assocs, today) {
		got[is.AssociateID] = true
	}
	if !got["1"] || got["2"] || !got["3"] || !got["4"] || got["5"] {
		t.Fatalf("flagged = %v", got)
	}
}

func TestLoadWorkbookDuplicateID(t *testing.T) {
	cols := []string{ColID, ColName, ColStatus, ColDOJ, ColDOB, ColAddedDate}
	rows := [][]string{cols,
		{"90001", "Asha Example", "Active", "01-04-2024", "29-02-1992", "20-03-2024"},
		{"90001", "Ravi Sample", "Active", "01-05-2024", "01-01-1990", "20-04-2024"},
		{"90002", "Meera Test", "Pending", "13-11-2026", "02-02-1995", "01-11-2026"},
	}
	b := buildWorkbook(t, nil, testSheet{"Read Me", ""}, testSheet{MasterSheet, inlineRows(rows)})
	p := filepath.Join(t.TempDir(), "w.xlsx")
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	assocs, issues, err := LoadWorkbook(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(assocs) != 2 || assocs["90001"].Name != "Asha Example" {
		t.Fatalf("assocs = %v", assocs)
	}
	if !hasIssue(issues, ColID, "duplicate") {
		t.Fatalf("issues = %v", issues)
	}
}

// TestRealWorkbook runs only when CFOIL_HRIS_XLSX points at TBO's workbook.
// It prints counts only, never personal data.
func TestRealWorkbook(t *testing.T) {
	p := os.Getenv("CFOIL_HRIS_XLSX")
	if p == "" {
		t.Skip("CFOIL_HRIS_XLSX not set")
	}
	assocs, issues, err := LoadWorkbook(p)
	if err != nil {
		t.Fatal(err)
	}
	stale := StaleReport(assocs, time.Now().UTC())
	byCol := map[string]int{}
	for _, is := range issues {
		byCol[is.Column+": "+is.Problem]++
	}
	t.Logf("associates=%d issues=%d stale(today)=%d", len(assocs), len(issues), len(stale))
	for k, n := range byCol {
		t.Logf("  %4d  %s", n, k)
	}
	byProblem := map[string]int{}
	for _, is := range stale {
		byProblem[is.Problem]++
	}
	for k, n := range byProblem {
		t.Logf("  stale %4d  %s", n, k)
	}
}
