package kernel

import (
	"sort"
	"time"

	"counterfoil/internal/core"
)

// The clearance board (6.3): for each open exit case, who has cleared,
// who has not, and since when, as each system's own record (or the
// person's receipt) shows it. The board reads; it fixes nothing.

// ClearanceItem is one thing a leaver clears.
type ClearanceItem struct {
	Label    string    `json:"label"`
	Source   string    `json:"source"` // the system or person the state comes from
	Status   string    `json:"status"` // the step's status
	Cleared  bool      `json:"cleared"`
	Evidence string    `json:"evidence,omitempty"`
	Since    time.Time `json:"since"` // when it reached its current state
	Note     string    `json:"note,omitempty"`
}

// ClearanceRow is one leaver.
type ClearanceRow struct {
	CaseID, EmployeeID, Name string
	LWD                      string
	Terminated               bool
	Items                    []ClearanceItem
	Open                     int
	WagesDue, WagesStatus    string
}

// Clearance is the board.
type Clearance struct {
	Today string
	Rows  []ClearanceRow
}

var clearanceItems = []struct{ step, label, source string }{
	{"disable", "Account disabled", "directory"},
	{"revoke_sessions", "Sessions revoked", "directory"},
	{"card_check", "Access card (Revoke row)", "Admin's sheet"},
	{"asset_declare", "Laptop declared returned", "the employee"},
	{"asset_ack", "Laptop acknowledged by IT", "IT"},
	{"handover", "Handover", "the manager"},
	{"clearance", "Read-back after the last working day", "each system's own record"},
	{"ff_status", "F&F paid", "MYND payroll (stand-in)"},
}

// Clearance builds the board from the cases and their receipts.
func (a *App) Clearance() Clearance {
	b := Clearance{Today: fdate(a.today())}
	for _, c := range a.Cases() {
		if c.Package != "exits" || c.Status != core.CaseOpen {
			continue
		}
		emp, _ := a.Employee(c.EmployeeID)
		row := ClearanceRow{CaseID: c.ID, EmployeeID: c.EmployeeID, Name: emp.Name, LWD: exitDate(c), Terminated: terminated(c)}
		since := map[string]time.Time{}
		for _, r := range a.Receipts(0, c.ID) {
			if r.Action == "step.status" {
				if t, ok := since[r.StepID]; !ok || r.TS.After(t) {
					since[r.StepID] = r.TS
				}
			}
		}
		for _, it := range clearanceItems {
			st := c.Steps[it.step]
			if st == nil {
				continue
			}
			ci := ClearanceItem{Label: it.label, Source: it.source, Status: string(st.Status),
				Cleared: st.Status == core.StepDone, Evidence: st.Evidence, Since: since[it.step]}
			if ci.Since.IsZero() {
				ci.Since = c.OpenedAt
			}
			if it.step == "ff_status" {
				ci.Note = factStr(c, "payroll_status")
				if r := factStr(c, "payroll_reason"); ci.Note == "Rejected" && r != "" {
					ci.Note += ": " + r
				}
				if s := factStr(c, "payroll_statement"); s != "" {
					ci.Note += " · statement " + s
				}
			}
			if !ci.Cleared {
				row.Open++
			}
			row.Items = append(row.Items, ci)
		}
		for _, ob := range a.ObligationsFor(c.ID) {
			if ob.RuleID == "final_wages" {
				row.WagesDue, row.WagesStatus = ob.DueDate, string(ob.Status)
			}
		}
		b.Rows = append(b.Rows, row)
	}
	sort.Slice(b.Rows, func(i, j int) bool {
		if b.Rows[i].LWD != b.Rows[j].LWD {
			return b.Rows[i].LWD < b.Rows[j].LWD
		}
		return b.Rows[i].CaseID < b.Rows[j].CaseID
	})
	return b
}
