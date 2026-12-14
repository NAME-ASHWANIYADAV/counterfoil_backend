package kernel

import (
	"strings"
	"testing"
	"time"

	"counterfoil/internal/core"
)

func testRules(t *testing.T) *RulePack {
	t.Helper()
	rp, err := LoadRules("../../rules/rulepack.json")
	if err != nil {
		t.Fatal(err)
	}
	return rp
}

// Working-day arithmetic: Fri 20 Nov 2026 + 2 working days skips the
// weekend AND the sample holiday on Tue 24 Nov, landing on Wed 25 Nov.
func TestFinalWagesClockSkipsNonWorkingDays(t *testing.T) {
	rp := testRules(t)
	start, _ := time.Parse("2006-01-02", "2026-11-20")
	due, skipped := rp.AddWorkingDays(start, rp.FinalWages.WorkingDays)
	if got := due.Format("2006-01-02"); got != "2026-11-25" {
		t.Fatalf("due = %s, want 2026-11-25 (skipped: %v)", got, skipped)
	}
	if len(skipped) != 3 {
		t.Fatalf("want 3 skipped days (Sat, Sun, holiday), got %v", skipped)
	}
}

// The settlement is rule-computed and every line carries a citation.
func TestFFLinesAreCited(t *testing.T) {
	rp := testRules(t)
	emp := core.Employee{ID: "E", JoinDate: "2023-03-01", MonthlyGross: 160000,
		BasicShare: 0.4, LeaveBalanceDays: 8}
	ff, err := rp.ComputeFF(emp, "2026-11-20", true, 320000)
	if err != nil {
		t.Fatal(err)
	}
	if ff.GratuityEligible {
		t.Fatal("3.7 years of service must not be gratuity-eligible under the demo rule")
	}
	for _, l := range ff.Lines {
		if strings.TrimSpace(l.Cite) == "" {
			t.Fatalf("line %q has no citation", l.Label)
		}
	}
}

// The admission check refuses approval-by-silence and an unapproved
// reserved effect — the rules a hostile package would trip.
func TestCheckRefusesHostilePackage(t *testing.T) {
	m := &Manifest{Format: "counterfoil.package/v1", Name: "hostile", Version: "0",
		Steps: []StepDef{
			{ID: "a", N: 1, Kind: core.StepApproval, Reserved: "RSV-9", ApproverRole: "manager",
				TimeoutApprove: 48},
			{ID: "b", N: 2, Kind: core.StepEffect, Auto: true,
				Effect: &EffectDef{Action: "payroll.release", Target: "payroll",
					ReadBack:         ReadBack{Strategy: "attributed", Collection: "payroll/payments"},
					RequiredEvidence: "attributed"}},
		}}
	res := CheckManifest(m, func(action string) (ReservedDef, bool) {
		if action == "payroll.release" {
			return ReservedDef{ID: "RSV-6", Action: action}, true
		}
		return ReservedDef{}, false
	})
	if res.Errors < 2 {
		t.Fatalf("want at least 2 errors (silence rule, unmandated reserved effect), got %d: %+v",
			res.Errors, res.Findings)
	}
	if res.Cert != "" {
		t.Fatal("a refused package must not get a certificate")
	}
}

// A clock only closes on evidence at its declared level.
func TestEvidenceRanking(t *testing.T) {
	if evidenceAtLeast(core.EvReplyOnly, core.EvAttributed) {
		t.Fatal("a bare reply must never satisfy an attributed clock")
	}
	if !evidenceAtLeast(core.EvAttributed, core.EvObserved) {
		t.Fatal("attributed satisfies observed")
	}
}

func phase1Resolver(t *testing.T) func(string) error {
	t.Helper()
	resolve, err := BindingResolver("../../integrations")
	if err != nil {
		t.Fatal(err)
	}
	return resolve
}

func floorLookup(t *testing.T) func(string) (ReservedDef, bool) {
	t.Helper()
	floor, err := LoadReserved("../../policy/reserved.json")
	if err != nil {
		t.Fatal(err)
	}
	return func(action string) (ReservedDef, bool) {
		for _, r := range floor {
			if r.Action != "" && r.Action == action {
				return r, true
			}
		}
		return ReservedDef{}, false
	}
}

// An effect whose action has no bound contract is refused at admission.
func TestCheckRefusesUnboundAction(t *testing.T) {
	m := &Manifest{Format: "counterfoil.package/v1", Name: "unbound", Version: "0",
		Steps: []StepDef{
			{ID: "a", N: 1, Title: "unknown", Kind: core.StepEffect, Auto: true,
				Effect: &EffectDef{Action: "hr.unknown.thing", Target: "hr",
					ReadBack:         ReadBack{Strategy: "attributed", Collection: "hr/things"},
					RequiredEvidence: "attributed"}},
		}}
	res := CheckManifestWith(m, floorLookup(t), phase1Resolver(t))
	found := false
	for _, f := range res.Findings {
		if f.Rule == "unbound-action" && f.Severity == "error" {
			found = true
		}
	}
	if !found {
		t.Fatalf("want an unbound-action error, got %+v", res.Findings)
	}
	if res.Cert != "" {
		t.Fatal("a refused package must not get a certificate")
	}
}

// The shipped packages resolve every external action under the Phase 1 bindings.
func TestShippedPackagesAreBound(t *testing.T) {
	resolve := phase1Resolver(t)
	for _, name := range []string{"exits", "onboarding", "offers"} {
		m, err := LoadManifest("../../extensions/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if res := CheckManifestWith(m, floorLookup(t), resolve); res.Errors != 0 {
			t.Fatalf("%s: %d errors: %+v", name, res.Errors, res.Findings)
		}
	}
}
