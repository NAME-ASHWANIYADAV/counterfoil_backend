package proof

import (
	"context"
	"fmt"
	"sort"
	"strings"
)

// JourneyMetric is one journey's completed workflow, as its metric
// scenario test (internal/kernel/metrics_test.go) measured it.
type JourneyMetric struct {
	Journey, Package, Outside                          string
	Cases, Closed, StepsDone, StepsHuman, StepsSkipped int
	StepsDeclared, Touches, Effects, Attributed        int
	ModelCalls, ModelTokens, WallMS                    int
	kv                                                 map[string]string
}

// Int returns a journey-specific figure.
func (j JourneyMetric) Int(k string) int { return atoi(j.kv[k]) }

// Str returns a journey-specific value.
func (j JourneyMetric) Str(k string) string { return j.kv[k] }

// Depth is steps done without a person over steps done.
func (j JourneyMetric) Depth() string {
	if j.StepsDone == 0 {
		return "no step done"
	}
	auto := j.StepsDone - j.StepsHuman
	return fmt.Sprintf("%d of %d (%d%%)", auto, j.StepsDone, (100*auto+j.StepsDone/2)/j.StepsDone)
}

// Metrics is everything docs/METRICS.md reports.
type Metrics struct {
	Generated, Commit string
	Drills            Report
	Faults            FaultReport
	Journeys          []JourneyMetric
	Consistency       map[string]string
	ConsistencyInputs []map[string]string
	Intent            map[string]string
	IntentMisses      []string
	IntentFalse       []string
}

// MetricPattern selects the metric, consistency and intent tests.
const MetricPattern = "^(TestMetricsJourney[A-Z]|TestConsistencyTenInputsTwentyRuns|TestResignationIntentPrecisionRecall)$"

// ParseMetrics reads the metric markers of a run.
func ParseMetrics(res map[string]*Result) Metrics {
	var m Metrics
	keys := make([]string, 0, len(res))
	for k := range res {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		r := res[k]
		for _, kv := range Markers(r.Output, "cfoil-metric") {
			m.Journeys = append(m.Journeys, JourneyMetric{Journey: kv["journey"], Package: kv["package"], Outside: kv["outside"],
				Cases: atoi(kv["cases"]), Closed: atoi(kv["closed"]), StepsDone: atoi(kv["steps_done"]), StepsHuman: atoi(kv["steps_human"]),
				StepsSkipped: atoi(kv["steps_skipped"]), StepsDeclared: atoi(kv["steps_declared"]), Touches: atoi(kv["touches"]),
				Effects: atoi(kv["effects"]), Attributed: atoi(kv["evidence_attributed"]), ModelCalls: atoi(kv["model_calls"]),
				ModelTokens: atoi(kv["model_tokens"]), WallMS: atoi(kv["wall_ms"]), kv: kv})
		}
		if c := Markers(r.Output, "cfoil-consistency"); len(c) > 0 {
			m.Consistency = c[0]
		}
		m.ConsistencyInputs = append(m.ConsistencyInputs, Markers(r.Output, "cfoil-consistency-input")...)
		if c := Markers(r.Output, "cfoil-intent"); len(c) > 0 {
			m.Intent = c[0]
		}
		for _, line := range r.Output {
			if _, s, ok := strings.Cut(line, "missed tender: "); ok {
				m.IntentMisses = append(m.IntentMisses, strings.Trim(strings.TrimSpace(s), `"`))
			}
			if _, s, ok := strings.Cut(line, "false positive: "); ok {
				m.IntentFalse = append(m.IntentFalse, strings.Trim(strings.TrimSpace(s), `"`))
			}
		}
	}
	sort.SliceStable(m.Journeys, func(i, j int) bool { return m.Journeys[i].Journey < m.Journeys[j].Journey })
	return m
}

// RunMetrics runs the drills, the fault counts and the metric tests in dir.
func RunMetrics(ctx context.Context, dir string) (Metrics, error) {
	drills, err := RunDrills(ctx, dir)
	if err != nil {
		return Metrics{}, err
	}
	faults, err := RunFaults(ctx, dir)
	if err != nil {
		return Metrics{}, err
	}
	res, err := RunGoTest(ctx, dir, MetricPattern, "./internal/kernel")
	if err != nil {
		return Metrics{}, err
	}
	for _, r := range res {
		if r.Status != StatusPass {
			return Metrics{}, fmt.Errorf("metric test %s did not pass (%s)", r.Name, r.Status)
		}
	}
	m := ParseMetrics(res)
	m.Drills, m.Faults = drills, faults
	return m, nil
}

var journeyNames = map[string]string{"A": "A joiner readiness", "B": "B e-signature (offer)", "C": "C milestones (one day)", "D": "D exit"}

func jname(j string) string {
	if n, ok := journeyNames[j]; ok {
		return n
	}
	return j
}

// Headline is the short summary printed by cfoil metrics.
func (m Metrics) Headline() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%s\n", m.Drills.Summary(), m.Faults.Summary())
	if m.Consistency != nil {
		fmt.Fprintf(&b, "consistency: %s of %s inputs gave identical outcomes and receipts over %s runs each\n",
			m.Consistency["identical"], m.Consistency["inputs"], m.Consistency["runs"])
	}
	if m.Intent != nil {
		fmt.Fprintf(&b, "resignation intent (rules only): precision %s, recall %s on %s labelled lines\n", m.Intent["precision"], m.Intent["recall"], m.Intent["n"])
	}
	for _, j := range m.Journeys {
		fmt.Fprintf(&b, "journey %s: automation depth %s; %d human touch(es) in Counterfoil; model spend %s per completed workflow",
			j.Journey, j.Depth(), j.Touches, inrModel(j.ModelTokens))
		if j.Journey == "A" {
			fmt.Fprintf(&b, "; ready %d working days after intake, on DOJ-%d", j.Int("wd_intake_to_ready"), j.Int("wd_ready_before_doj"))
		}
		b.WriteString("\n")
	}
	return b.String()
}

// RenderMetrics writes docs/METRICS.md.
func RenderMetrics(m Metrics) string {
	var b strings.Builder
	w := func(format string, a ...any) { fmt.Fprintf(&b, format, a...) }
	w("# Counterfoil metrics\n\n")
	w("Generated by `cfoil metrics` on %s at commit `%s`. Do not edit by hand: run `go run ./cmd/cfoil metrics` again.\n\n", m.Generated, m.Commit)
	w("Every figure here is measured by a test in this repository and states its method and inputs. All runs use the ")
	w("stand-ins (`cfoil mocks`, in-process) and httptest doubles built from each vendor's public API documentation, ")
	w("synthetic people only, no network and no model key. The real systems are not connected yet: the team's Phase 0 ")
	w("accounts (Zoho Desk, Entra, Microsoft 365, DocuSign, the Admin workbook on SharePoint) are still pending, and ")
	w("MYND has published no API. These are measurements of this prototype, not a forecast for TBO's tenant.\n\n")

	w("## Headline\n\n| Figure | Value | Method and inputs |\n|---|---|---|\n")
	w("| Drills | %d of %d register cases pass, over %d tests | `cfoil drills`: every A–G, I and canary test, `go test -json`; see Drills below |\n",
		m.Drills.Passed(), m.Drills.Total(), m.Drills.Tests)
	cd, cn := m.Faults.Control()
	w("| Duplicates under fault injection | %d in %d runs | %d adapter/action pairs × 4 fault modes × 20 runs; control without Find or read-back: %d in %d dropped-reply runs |\n",
		m.Faults.Duplicates(), m.Faults.Runs(), m.Faults.Adapters(), cd, cn)
	w("| Lying replies caught | %d of %d | `fake_success_no_send` runs: a 2xx reply with nothing stored, read back as not applied |\n", m.Faults.Caught(), m.Faults.Lies())
	if m.Consistency != nil {
		w("| Consistency | %s of %s inputs identical over %s runs | fresh kernel and stand-ins per run; outcome and every receipt compared in order, timestamps and hashes removed; %s receipts compared |\n",
			m.Consistency["identical"], m.Consistency["inputs"], m.Consistency["runs"], m.Consistency["receipts_compared"])
	}
	if m.Intent != nil {
		w("| Resignation intent, rules only | precision %s, recall %s | %s synthetic labelled chat lines; `Router.ParseIntake` with no model |\n",
			m.Intent["precision"], m.Intent["recall"], m.Intent["n"])
	}
	for _, j := range m.Journeys {
		w("| Automation depth, %s | %s steps | steps completed with no person's touch over steps completed, one workflow, from its receipts |\n", jname(j.Journey), j.Depth())
	}
	w("\n")

	w("## Automation depth\n\n")
	w("Method: one completed workflow per journey (`TestMetricsJourney*` in `internal/kernel/metrics_test.go`), every person ")
	w("acting on the day they are asked. For each case, the last `step.status` receipt of each step: *done* steps, and of those ")
	w("the ones whose receipt carries `human_touch` (a person completed or decided the step). Steps of paths not taken ")
	w("(a DOJ change, a withdrawal, a cancellation) stay pending or skipped and are not counted as automated.\n\n")
	w("| Journey | Package | Workflows completed | Steps declared | Steps done | Done with no person | Skipped by design | External writes (all read back attributed) |\n|---|---|---|---|---|---|---|---|\n")
	for _, j := range m.Journeys {
		w("| %s | %s | %d of %d | %d | %d | %s | %d | %d (%d attributed) |\n", jname(j.Journey), j.Package, j.Closed, j.Cases,
			j.StepsDeclared, j.StepsDone, j.Depth(), j.StepsSkipped, j.Effects, j.Attributed)
	}
	w("\nThe C row is one day's scan over three synthetic people with a milestone: one case per mail and one for the digest.\n\n")

	w("## Human touches\n\n")
	w("Method: receipts with `actor_type` human that are a person's own act (`case.opened`, `approval.decided`, `task.done`); ")
	w("receipts derived from those (the mandate an approval mints, the step it completes) are not counted again. Work people ")
	w("do in their own tools, outside Counterfoil, is listed beside it from the scenario, not measured. One-off touches that ")
	w("are not per workflow are left out: activating a package version (two people, once) and HR approving a greeting template.\n\n")
	w("| Journey | Touches in Counterfoil | Outside Counterfoil (scenario) |\n|---|---|---|\n")
	for _, j := range m.Journeys {
		out := j.Outside
		if out == "" {
			out = "none"
		}
		w("| %s | %d | %s |\n", jname(j.Journey), j.Touches, out)
	}
	w("\n")

	w("## ₹ per completed workflow\n\n")
	w("Method: the marginal spend Counterfoil itself causes per completed workflow, read from the model meter (`model.call` ")
	w("receipts; `App.ModelSpend`). Licences TBO already holds (Zoho Desk, Microsoft 365, DocuSign), hosting and people's time ")
	w("are not included; the external writes per workflow are listed so they can be priced against those plans.\n\n")
	w("| Journey | Model calls | Model tokens | ₹ model spend | External writes |\n|---|---|---|---|---|\n")
	for _, j := range m.Journeys {
		w("| %s | %d | %d | %s | %d |\n", jname(j.Journey), j.ModelCalls, j.ModelTokens, inrModel(j.ModelTokens), j.Effects)
	}
	w("\n₹0.00 because the runs use no model: dates, money, approvers and routing are rules, and the model is optional ")
	w("(chat and in-doubt drafts). With a key, spend is tokens × the provider's price, metered on the dashboard.\n\n")

	w("## Time to ready (journey A)\n\n")
	for _, j := range m.Journeys {
		if j.Journey != "A" {
			continue
		}
		w("Method: a synthetic joiner opened on %s with DOJ %s; the demo clock is moved one day at a time and the scheduler ticked; ",
			j.Str("intake"), j.Str("doj"))
		w("HR Ops confirms the kit and Admin fills the seat and card row on the day each is asked. *Ready* is the first day ")
		w("the pre-joining steps (kit, IT ticket, account, seat and card row and its check, welcome mail, day-1 check) all stand done. ")
		w("Working days use `rules/calendar.json` (the configured holidays).\n\n")
		w("- Ready on %s: %d working days after intake, on DOJ-%d (the day-1 check is scheduled for DOJ-1, so the schedule sets this floor, not processing).\n",
			j.Str("ready"), j.Int("wd_intake_to_ready"), j.Int("wd_ready_before_doj"))
		w("- The account is enabled on the DOJ itself and the case then closes.\n")
		w("- Kernel time for the whole run on the stand-ins: %d ms (not elapsed business time).\n\n", j.WallMS)
	}

	w("## Fault injection\n\n")
	w("Method: %s\n\n", FaultMethod)
	b.WriteString(m.Faults.Markdown())
	w("\n%s\n\n", m.Faults.Summary())

	w("## Consistency\n\n")
	if m.Consistency != nil {
		w("Method: `TestConsistencyTenInputsTwentyRuns` (`internal/kernel/consistency_test.go`). Ten chat lines from one synthetic ")
		w("leaver (seven tenders in different date forms, three questions or other requests), each run twenty times on a fresh ")
		w("kernel, data directory and stand-in, with the demo clock fixed. A tender is accepted by the manager with a fixed date and ")
		w("the run is read once the receipt chain stops growing. Compared: the rules' reading (tender, date), every step's status and ")
		w("evidence, the intents by state, and every receipt in order with its timestamp, hash and time-valued fields removed.\n\n")
		w("Result: %s of %s inputs identical across %s runs; %s receipts compared.\n\n", m.Consistency["identical"], m.Consistency["inputs"],
			m.Consistency["runs"], m.Consistency["receipts_compared"])
		if len(m.ConsistencyInputs) > 0 {
			w("| # | Chat line (synthetic) | Read by the rules | Receipts per run | Identical over the runs |\n|---|---|---|---|---|\n")
			for _, in := range m.ConsistencyInputs {
				reading := "not a tender"
				if in["tender"] == "true" {
					reading = "tender, no date (the manager sets it)"
					if in["lwd"] != "" {
						reading = "tender, last working day " + in["lwd"]
					}
				}
				w("| %s | %s | %s | %s | %s |\n", in["n"], strings.ReplaceAll(in["text"], "|", "/"), reading, in["receipts"], map[string]string{"true": "yes", "false": "no"}[in["identical"]])
			}
			w("\nA line read as a tender with no date although it names one is a gap in the date rules (each such reading is still the same on every run).\n\n")
		}
	}

	w("## Resignation intent: precision and recall\n\n")
	if m.Intent != nil {
		w("Method: `TestResignationIntentPrecisionRecall` (`internal/kernel/intent_eval_test.go`). The rules-only detector ")
		w("(`Router.ParseIntake`: keywords, then a question is never a tender) on %s synthetic chat lines labelled by hand before ", m.Intent["n"])
		w("the first measurement and not tuned to it: 20 tenders, including soft ones the rules are not meant to see, and 20 lines that are not.\n\n")
		w("| | Tender | Not a tender |\n|---|---|---|\n| Read as a tender | %s | %s |\n| Not read as a tender | %s | %s |\n\n",
			m.Intent["tp"], m.Intent["fp"], m.Intent["fn"], m.Intent["tn"])
		w("Precision %s, recall %s. A false positive only stages a confirmation card: the employee's own click is the tender, ", m.Intent["precision"], m.Intent["recall"])
		w("and a named manager decides acceptance. A missed soft tender is what the agent reads when a model key is set; its ")
		w("accuracy is not measured here (no key in these runs).\n\n")
		if len(m.IntentMisses) > 0 {
			w("Missed tenders: %s.\n\n", quoteList(m.IntentMisses))
		}
		if len(m.IntentFalse) > 0 {
			w("False positives: %s.\n\n", quoteList(m.IntentFalse))
		}
	}

	w("## Drills\n\n")
	w("Method: `cfoil drills` runs every test named for a register case (`TestA1…` to `TestG6…` in `internal/kernel` and ")
	w("`internal/webapp`) and the listed integration and canary tests, with `go test -json`, and reads the evidence each kernel ")
	w("logs before it closes (receipt count, intents by state, open in-doubt items, summed over a case's tests). A case passes ")
	w("when every one of its tests passes. Register: `docs/superpowers/specs/2026-12-14-tbo-integration-design.md` §8.\n\n")
	b.WriteString(m.Drills.Markdown())
	w("\n%s\n\n", m.Drills.Summary())

	w("## What these numbers do not show\n\n")
	w("- Behaviour against the vendors' real sandboxes: the spikes exist (`internal/adapters/spikes`, `-tags integration`) and have not run, for want of accounts.\n")
	w("- Read-back lag: declared lag windows are not exercised by the fault counts (the doubles answer at once).\n")
	w("- Crashes of the process itself: covered by the D6 and I11 drills, not counted here.\n")
	w("- A target that commits after our deadline is outside the fault model and can still duplicate.\n")
	w("- TBO's own volumes, people and timings: every input is synthetic.\n")
	return b.String()
}

// inrModel is the model spend: ₹0.00 at zero tokens; otherwise the
// tokens need the provider's price, which this repository does not hold.
func inrModel(tokens int) string {
	if tokens == 0 {
		return "₹0.00"
	}
	return fmt.Sprintf("%d tokens × the provider's price", tokens)
}

func quoteList(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = "“" + s + "”"
	}
	return strings.Join(q, "; ")
}
