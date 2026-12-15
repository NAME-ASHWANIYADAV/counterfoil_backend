package kernel

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/core"
)

// The metric scenarios (7.4): one completed workflow per journey on the
// stand-ins, every person acting on the day they are asked. Each logs a
// cfoil-metric line that cfoil metrics turns into docs/METRICS.md. The
// figures are read from the run's own receipts.

// journeyMetrics reads a journey's figures from its cases' receipts.
func journeyMetrics(t *testing.T, a *App, journey string, caseIDs []string, wall time.Duration, extra map[string]string) {
	t.Helper()
	m := map[string]int{}
	for _, id := range caseIDs {
		c, ok := a.Case(id)
		if !ok {
			t.Fatalf("no case %s", id)
		}
		m["cases"]++
		if c.Status == core.CaseClosed {
			m["closed"]++
		}
		last := map[string]core.Receipt{}
		rs := a.Receipts(0, id) // newest first
		for i := len(rs) - 1; i >= 0; i-- {
			r := rs[i]
			switch {
			case r.Action == "step.status":
				last[r.StepID] = r
			case r.Action == "effect.dispatched":
				m["effects"]++
			case r.Action == "effect.readback" || r.Action == "effect.found_existing" || r.Action == "effect.reconciled":
				m["evidence_"+r.Evidence]++
			case r.Action == "indoubt.opened":
				m["in_doubt"]++
			}
			if r.ActorType == "human" {
				m["human:"+r.Action]++
				switch r.Action {
				case "case.opened", "approval.decided", "task.done":
					// a person's own act: opening, deciding, completing or
					// declining a task; receipts derived from it
					// (mandate.issued, step.status) are not counted again
					m["touches"]++
				}
			}
		}
		for _, r := range last {
			switch st, _ := r.Data["status"].(string); st {
			case "done":
				m["steps_done"]++
				if ht, _ := r.Data["human_touch"].(bool); ht {
					m["steps_human"]++
				}
			case "skipped":
				m["steps_skipped"]++
			}
		}
		p, _ := a.PackageByName(c.Package)
		m["steps_declared"] += len(p.Manifest.Steps)
		extra["package"] = c.Package + "@" + p.Manifest.Version
	}
	calls, tokens := a.ModelSpend()
	kv := map[string]string{"journey": journey, "wall_ms": fmt.Sprint(wall.Milliseconds()),
		"model_calls": fmt.Sprint(calls), "model_tokens": fmt.Sprint(tokens)}
	var touches []string
	for k, v := range m {
		if strings.HasPrefix(k, "human:") {
			touches = append(touches, fmt.Sprintf("%s:%d", strings.TrimPrefix(k, "human:"), v))
			continue
		}
		kv[k] = fmt.Sprint(v)
	}
	kv["human_by_action"] = strings.Join(sortedStrings(touches), ",")
	for k, v := range extra {
		kv[k] = v
	}
	var b strings.Builder
	b.WriteString("cfoil-metric")
	for _, k := range sortedKeysOf(kv) {
		fmt.Fprintf(&b, " %s=%s", k, strings.ReplaceAll(kv[k], " ", "%20"))
	}
	t.Log(b.String())
}

func sortedKeysOf(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return sortedStrings(out)
}

func sortedStrings(s []string) []string {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
	return s
}

// Journey A: intake ten working days before the DOJ; HR Ops confirms the
// kit the day it is asked; Admin fills the row the day it appears. Ready
// is the first day the pre-joining steps all stand done; the case closes
// once the account is enabled on the DOJ.
func TestMetricsJourneyA(t *testing.T) {
	start := time.Now()
	a, srv := newJoinerApp(t)
	const intake, doj = "2026-12-14", "2026-12-29"
	t.Setenv("CFOIL_DEMO_DATE", intake)
	c := openJoiner(t, a, joiner("70011", "B3", "Technology", "Employee", doj))
	pre := []string{"kit_confirm", "it_ticket", "account", "seat_card", "seat_card_check", "welcome_mail", "day1_check"}
	ready := ""
	day, _ := time.Parse("2006-01-02", intake)
	end, _ := time.Parse("2006-01-02", doj)
	for ; !day.After(end); day = day.Add(24 * time.Hour) {
		setToday(t, a, fdate(day))
		if tk := openTaskFor(t, a, c.ID, "kit_confirm"); tk != nil {
			if err := a.CompleteTask(tk.ID, "dev", "kit ok"); err != nil {
				t.Fatal(err)
			}
			a.Tick()
		}
		for _, r := range sheetRows(t, srv) {
			if r["employee_id"] == "70011" && str(r, "status") == "" {
				adminEdits(t, srv, r["id"].(string), map[string]any{"status": "Done", "seat_no": "G-11", "card_no": "C-70011"})
				a.Tick()
			}
		}
		a.Tick()
		all := true
		for _, s := range pre {
			if stepStatus(a, c.ID, s) != core.StepDone {
				all = false
			}
		}
		if all && ready == "" {
			ready = fdate(day)
		}
	}
	waitFor(t, "the joiner case closed", func() bool { cc, _ := a.Case(c.ID); return cc.Status == core.CaseClosed })
	if ready == "" {
		t.Fatal("never ready before the DOJ")
	}
	in, _ := time.Parse("2006-01-02", intake)
	rd, _ := time.Parse("2006-01-02", ready)
	journeyMetrics(t, a, "A", []string{c.ID}, time.Since(start), map[string]string{
		"outside": "Admin fills the seat and card row in their own sheet",
		"intake":  intake, "doj": doj, "ready": ready,
		"wd_intake_to_ready":  fmt.Sprint(a.cal().WorkingDaysBetween(in, rd)),
		"wd_ready_before_doj": fmt.Sprint(a.cal().WorkingDaysBetween(rd, end)),
	})
}

// Journey B: HR Ops drafts, HR Admin approves under RSV-2, the candidate
// signs in the e-signature stand-in, the signed PDF is stored and the HRIS
// stand-in written back; the case closes.
func TestMetricsJourneyB(t *testing.T) {
	start := time.Now()
	e, _, _ := newWriteBackEnv(t)
	id, _ := e.completed(t)
	waitFor(t, "the offer case closed", func() bool { c, _ := e.a.Case(id); return c.Status == core.CaseClosed })
	journeyMetrics(t, e.a, "B", []string{id}, time.Since(start), map[string]string{"outside": "the candidate signs in the e-signature service"})
}

// Journey C: one day's scan over three people with a milestone; one mail
// each and one digest.
func TestMetricsJourneyC(t *testing.T) {
	start := time.Now()
	roster := newFakeRoster(
		person(t, "90101", "Synthetic One", "1990-12-16", "2020-03-01"),
		person(t, "90102", "Synthetic Two", "1985-03-01", "2021-12-16"),
		person(t, "90103", "Synthetic Three", "1992-12-16", "2024-06-01"),
	)
	e := newMilestoneApp(t, roster, "2026-12-16", "09:30").withMailboxes(t)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	waitFor(t, "the day's cases closed", func() bool {
		ids = ids[:0]
		for _, c := range e.a.Cases() {
			if c.Package == "milestones" {
				ids = append(ids, c.ID)
			}
		}
		for _, id := range ids {
			if c, _ := e.a.Case(id); c.Status != core.CaseClosed {
				return false
			}
		}
		return len(ids) >= len(run.Sent)
	})
	journeyMetrics(t, e.a, "C", ids, time.Since(start), map[string]string{"mails_sent": fmt.Sprint(len(run.Sent))})
}

// Journey D: a resignation tendered in chat, accepted by the manager
// (RSV-1), the laptop declared and acknowledged, Admin's Revoke row done,
// the handover confirmed, access off at 18:00 on the LWD, F&F staged,
// released by the payroll approver (RSV-6) and Paid in the MYND stand-in;
// the letters issue and the leaver declines the survey; the case closes.
func TestMetricsJourneyD(t *testing.T) {
	start := time.Now()
	e := newExitEnv(t, "2026-12-18")
	e.waitStep(t, "asset_ticket", core.StepDone)
	if err := e.a.CompleteTask(e.task(t, "asset_declare").ID, "riya", "left it at the IT desk"); err != nil {
		t.Fatal(err)
	}
	if err := e.a.CompleteTask(e.task(t, "asset_ack").ID, "imran", "laptop received"); err != nil {
		t.Fatal(err)
	}
	e.toFF(t)
	e.releaseFF(t)
	e.myndStatus(t, e.myndInput(t), "Paid", "")
	e.a.Tick()
	e.waitStep(t, "ff_status", core.StepDone)
	for i := 0; i < 5; i++ {
		e.a.Tick()
	}
	// The leaver declines the optional exit survey.
	if err := e.a.SkipTask(e.task(t, "survey").ID, "riya"); err != nil {
		t.Fatal(err)
	}
	e.a.Tick()
	waitFor(t, "the exit case closed", func() bool { c, _ := e.a.Case(e.caseID); return c.Status == core.CaseClosed })
	journeyMetrics(t, e.a, "D", []string{e.caseID}, time.Since(start), map[string]string{
		"outside": "Admin marks the Revoke row done in their own sheet; payroll marks the F&F paid in MYND"})
}
