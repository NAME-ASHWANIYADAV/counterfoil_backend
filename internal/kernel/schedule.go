package kernel

import (
	"fmt"
	"strings"
	"time"

	"counterfoil/internal/core"
)

// Schedule opens one case per person on a date computed from their
// record: date_from (the date of joining) plus the rule pack's months
// (add_months_rule), less days_before. A package declares it as data; the
// kernel scans once per day on the tick. The case records the computed
// date as fact and how it was derived as basis_fact.
type Schedule struct {
	Each          string `json:"each"`            // employee
	DateFrom      string `json:"date_from"`       // join_date
	AddMonthsRule string `json:"add_months_rule"` // a rule pack key, e.g. probation.months
	DaysBefore    int    `json:"days_before"`
	Fact          string `json:"fact"`       // e.g. probation_end
	BasisFact     string `json:"basis_fact"` // e.g. probation_basis
	Note          string `json:"note,omitempty"`
}

// ruleMonths reads a months rule from the rule pack.
func (a *App) ruleMonths(key string) (int, string, bool) {
	switch key {
	case "probation.months":
		return a.rules.Probation.Months, a.rules.Probation.Cite, a.rules.Probation.Months > 0
	}
	return 0, "", false
}

func (a *App) checkSchedule(s *Schedule) error {
	if s == nil {
		return nil
	}
	if s.Each != "employee" || s.DateFrom != "join_date" {
		return fmt.Errorf("schedule: each must be employee and date_from join_date")
	}
	if _, _, ok := a.ruleMonths(s.AddMonthsRule); !ok {
		return fmt.Errorf("schedule: the rule pack has no months rule %q", s.AddMonthsRule)
	}
	if s.DaysBefore < 0 || s.Fact == "" || s.BasisFact == "" {
		return fmt.Errorf("schedule: days_before >= 0, fact and basis_fact are required")
	}
	return nil
}

type scheduled struct {
	EmpID, Name string
	Date        time.Time // the computed date (e.g. probation end)
}

// people is everyone a schedule scans: the employee records and, when the
// HRIS roster is loaded, its active associates.
func (a *App) schedulePeople() []scheduled {
	var out []scheduled
	seen := map[string]bool{}
	for _, e := range a.Employees() {
		if d, err := parseDate(e.JoinDate); err == nil {
			out = append(out, scheduled{EmpID: e.ID, Name: e.Name, Date: d})
			seen[e.ID] = true
		}
	}
	if a.roster != nil {
		if roster, err := a.fetchRoster(); err == nil {
			for _, as := range roster {
				if as.Status == "Active" && !as.DOJ.IsZero() && !seen[as.ID] {
					out = append(out, scheduled{EmpID: as.ID, Name: as.Name, Date: as.DOJ})
				}
			}
		}
	}
	return out
}

// due lists the people whose case the schedule opens on day.
func (a *App) scheduleDue(s *Schedule, day time.Time) ([]scheduled, string) {
	months, cite, _ := a.ruleMonths(s.AddMonthsRule)
	basis := fmt.Sprintf("%s + %d months (%s, from the rule pack: %s); the HRIS file has no such column", s.DateFrom, months, s.AddMonthsRule, cite)
	var out []scheduled
	for _, p := range a.schedulePeople() {
		end := p.Date.AddDate(0, months, 0)
		if fdate(end.AddDate(0, 0, -s.DaysBefore)) == fdate(day) {
			p.Date = end
			out = append(out, p)
		}
	}
	return out, basis
}

func (a *App) packageDryRun(m *Manifest) []string {
	out := []string{fmt.Sprintf("%d steps; cases open only once two people activate it", len(m.Steps))}
	if m.Schedule == nil {
		return out
	}
	tm := a.today().Add(day)
	due, basis := a.scheduleDue(m.Schedule, tm)
	for _, p := range due {
		out = append(out, fmt.Sprintf("tomorrow (%s): a case for %s; %s %s", fdate(tm), p.EmpID, m.Schedule.Fact, fdate(p.Date)))
	}
	if len(due) == 0 {
		out = append(out, fmt.Sprintf("tomorrow (%s): no case", fdate(tm)))
	}
	return append(out, "the date is "+basis)
}

// runSchedules opens today's cases for every active package with a
// schedule, once per package and day.
func (a *App) runSchedules() {
	today := a.today()
	for _, p := range a.Packages() {
		s := p.Manifest.Schedule
		if !p.Active || s == nil {
			continue
		}
		key := p.Manifest.Name + "|" + fdate(today)
		a.mu.Lock()
		done := a.schedDone[key]
		a.schedDone[key] = true
		a.mu.Unlock()
		if done {
			continue
		}
		due, basis := a.scheduleDue(s, today)
		for _, who := range due {
			id := strings.ToUpper(p.Manifest.Name) + "-" + who.EmpID + "-" + fdate(who.Date)
			if _, exists := a.Case(id); exists {
				continue
			}
			c := core.Case{ID: id, Package: p.Manifest.Name, EmployeeID: who.EmpID, Status: core.CaseOpen,
				OpenedAt: time.Now().UTC(), Steps: map[string]*core.StepState{},
				Facts: map[string]any{s.Fact: fdate(who.Date), s.BasisFact: basis}}
			for _, st := range p.Manifest.Steps {
				c.Steps[st.ID] = &core.StepState{ID: st.ID, N: st.N, Status: core.StepPending}
			}
			if err := a.emit(core.Receipt{CaseID: id, Action: "case.opened", ActorType: "system", ActorID: "schedule",
				Data: map[string]any{"case": c, "note": fmt.Sprintf("opened by the %s package's schedule", p.Manifest.Name)}}); err != nil {
				continue
			}
			a.Evaluate(id)
		}
	}
}
