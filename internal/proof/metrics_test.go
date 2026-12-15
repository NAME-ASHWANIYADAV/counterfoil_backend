package proof

import (
	"strings"
	"testing"
)

func metricOut(kv map[string]string) string {
	return "    m_test.go:1: " + MarkerLine("cfoil-metric", kv) + "\n"
}

func sampleMetricResults() map[string]*Result {
	k := Module + "/internal/kernel"
	return map[string]*Result{
		"a": {Package: k, Name: "TestMetricsJourneyA", Status: StatusPass, Output: []string{metricOut(map[string]string{
			"journey": "A", "package": "onboarding@2.2.0", "cases": "1", "closed": "1", "steps_done": "12", "steps_human": "1",
			"steps_declared": "18", "touches": "1", "effects": "6", "evidence_attributed": "6", "model_tokens": "0", "model_calls": "0",
			"wall_ms": "108", "intake": "2026-12-14", "doj": "2026-12-29", "ready": "2026-12-28", "wd_intake_to_ready": "9",
			"wd_ready_before_doj": "1", "outside": "Admin fills the row"})}},
		"c": {Package: k, Name: "TestMetricsJourneyC", Status: StatusPass, Output: []string{metricOut(map[string]string{
			"journey": "C", "package": "milestones@1.0.0", "cases": "4", "closed": "4", "steps_done": "8", "steps_skipped": "4",
			"steps_declared": "12", "effects": "4", "evidence_attributed": "4", "model_tokens": "0", "wall_ms": "94"})}},
		"k": {Package: k, Name: "TestConsistencyTenInputsTwentyRuns", Status: StatusPass, Output: []string{
			"    c_test.go:1: cfoil-consistency-input n=0 text=I%20resign tender=true lwd=2026-12-31 receipts=59 identical=true\n",
			"    c_test.go:1: cfoil-consistency inputs=10 runs=20 identical=10 receipts_compared=8440\n"}},
		"i": {Package: k, Name: "TestResignationIntentPrecisionRecall", Status: StatusPass, Output: []string{
			"    i_test.go:1: missed tender: \"Please start my exit process.\"\n",
			"    i_test.go:1: false positive: \"I quit smoking last week!\"\n",
			"    i_test.go:1: cfoil-intent n=40 tp=16 fp=6 fn=4 tn=14 precision=0.73 recall=0.80\n"}},
	}
}

func TestParseMetrics(t *testing.T) {
	m := ParseMetrics(sampleMetricResults())
	if len(m.Journeys) != 2 || m.Journeys[0].Journey != "A" || m.Journeys[1].Journey != "C" {
		t.Fatalf("journeys = %+v", m.Journeys)
	}
	a := m.Journeys[0]
	if a.Depth() != "11 of 12 (92%)" || a.Touches != 1 || a.Int("wd_intake_to_ready") != 9 {
		t.Fatalf("A = %+v depth %s", a, a.Depth())
	}
	if m.Consistency["identical"] != "10" || m.Intent["precision"] != "0.73" {
		t.Fatalf("consistency %v intent %v", m.Consistency, m.Intent)
	}
	if len(m.IntentMisses) != 1 || len(m.IntentFalse) != 1 || !strings.Contains(m.IntentMisses[0], "exit process") {
		t.Fatalf("misses %v false %v", m.IntentMisses, m.IntentFalse)
	}
}

func TestRenderMetricsStatesMethods(t *testing.T) {
	in := ParseMetrics(sampleMetricResults())
	in.Drills = BuildReport(sampleResults())
	in.Generated, in.Commit = "2026-12-22", "abc1234"
	doc := RenderMetrics(in)
	for _, want := range []string{"# Counterfoil metrics", "cfoil metrics", "abc1234", "## Automation depth", "## Human touches",
		"## ₹ per completed workflow", "## Time to ready", "## Fault injection", "## Consistency", "## Resignation intent",
		"## Drills", "Method", "11 of 12", "precision 0.73", "Please start my exit process.", "₹0.00", "tender, last working day 2026-12-31", "DOJ-1", "synthetic"} {
		if !strings.Contains(doc, want) {
			t.Errorf("document lacks %q", want)
		}
	}
	low := strings.ToLower(doc)
	for _, banned := range []string{"exactly once", "guarantee", "tamper-proof", "tamperproof"} {
		if strings.Contains(low, banned) {
			t.Errorf("document claims %q", banned)
		}
	}
}
