package proof

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"text/tabwriter"
)

// FaultMethod says how the fault-injection counts are made
// (internal/adapters/faultcount). It is printed next to the numbers.
const FaultMethod = "per adapter and fault mode, N runs, each a fresh intent; the fault (internal/adapters/fault) " +
	"applies to that run's first send or first read-back only. Each run follows the dispatcher's order: " +
	"Find by our reference, one Send, ReadBack; a ReadBack error or timeout is read again (reconcile) and never " +
	"resent; not applied after a 2xx reply is a lying reply caught; not applied after a send error goes to a " +
	"person, whose Send again starts with Find. No automatic resend is modelled. Duplicates = records the " +
	"target holds after the run minus before, minus one, summed over runs. Declared lag windows are not waited " +
	"out (the doubles do not lag unless a test tells them to). Real adapters run against httptest doubles built " +
	"from each vendor's public API documentation, not against the vendors' sandboxes (no accounts yet). The " +
	"control row runs the same harness against a target with no Find and no read-back."

// faultModes is the report order of the fault modes.
var faultModes = []string{"drop_reply_after_send", "timeout_before_send", "fake_success_no_send", "slow_readback"}

// FaultRow is one adapter, action and fault mode.
type FaultRow struct {
	Adapter, Action, Double, Mode                                string
	Runs, Duplicates, Missing, Converged, Lies, Caught, ToPerson int
	Unknown                                                      int
	Passed                                                       bool // the test that logged it passed
}

// FaultReport is the fault-injection table.
type FaultReport struct{ Rows []FaultRow }

const controlAdapter = "control_blind"

// RunFaults runs every adapter package's TestFaultCounts in dir.
func RunFaults(ctx context.Context, dir string) (FaultReport, error) {
	res, err := RunGoTest(ctx, dir, "^TestFaultCounts$", "./internal/adapters/...")
	if err != nil {
		return FaultReport{}, err
	}
	return BuildFaultReport(res), nil
}

// BuildFaultReport reads the cfoil-fault markers.
func BuildFaultReport(res map[string]*Result) FaultReport {
	var rep FaultReport
	for _, r := range res {
		for _, m := range Markers(r.Output, "cfoil-fault") {
			rep.Rows = append(rep.Rows, FaultRow{Adapter: m["adapter"], Action: m["action"], Double: m["double"], Mode: m["mode"],
				Runs: atoi(m["runs"]), Duplicates: atoi(m["duplicates"]), Missing: atoi(m["missing"]), Converged: atoi(m["converged"]),
				Lies: atoi(m["lies"]), Caught: atoi(m["caught"]), ToPerson: atoi(m["to_person"]), Unknown: atoi(m["unknown"]),
				Passed: r.Status == StatusPass})
		}
	}
	order := map[string]int{}
	for i, m := range faultModes {
		order[m] = i
	}
	sort.SliceStable(rep.Rows, func(i, j int) bool {
		a, b := rep.Rows[i], rep.Rows[j]
		if (a.Adapter == controlAdapter) != (b.Adapter == controlAdapter) {
			return b.Adapter == controlAdapter
		}
		if a.Adapter != b.Adapter {
			return a.Adapter < b.Adapter
		}
		if a.Double != b.Double {
			return a.Double < b.Double
		}
		if a.Action != b.Action {
			return a.Action < b.Action
		}
		return order[a.Mode] < order[b.Mode]
	})
	return rep
}

func (r FaultReport) sum(f func(FaultRow) int) int {
	n := 0
	for _, row := range r.Rows {
		if row.Adapter != controlAdapter {
			n += f(row)
		}
	}
	return n
}

// Runs, Duplicates, Lies and Caught total the adapters' rows (not the
// control's).
func (r FaultReport) Runs() int       { return r.sum(func(x FaultRow) int { return x.Runs }) }
func (r FaultReport) Duplicates() int { return r.sum(func(x FaultRow) int { return x.Duplicates }) }
func (r FaultReport) Lies() int       { return r.sum(func(x FaultRow) int { return x.Lies }) }
func (r FaultReport) Caught() int     { return r.sum(func(x FaultRow) int { return x.Caught }) }

// Adapters counts the distinct adapter and target pairs measured.
func (r FaultReport) Adapters() int {
	set := map[string]bool{}
	for _, row := range r.Rows {
		if row.Adapter != controlAdapter {
			set[row.Adapter+"|"+row.Double+"|"+row.Action] = true
		}
	}
	return len(set)
}

// Control returns the control's duplicates under a dropped reply.
func (r FaultReport) Control() (dup, runs int) {
	for _, row := range r.Rows {
		if row.Adapter == controlAdapter && row.Mode == "drop_reply_after_send" {
			return row.Duplicates, row.Runs
		}
	}
	return 0, 0
}

// Summary is the one-line result.
func (r FaultReport) Summary() string {
	s := fmt.Sprintf("fault injection: %d runs over %d adapter/action pairs x %d modes: %d duplicates; %d of %d lying replies caught",
		r.Runs(), r.Adapters(), len(faultModes), r.Duplicates(), r.Caught(), r.Lies())
	if d, n := r.Control(); n > 0 {
		s += fmt.Sprintf(" (control without Find or read-back: %d duplicates in %d dropped-reply runs)", d, n)
	}
	return s
}

func lieCell(row FaultRow) string {
	if row.Lies == 0 {
		return "-"
	}
	return fmt.Sprintf("%d of %d", row.Caught, row.Lies)
}

// Text renders the table with its method.
func (r FaultReport) Text() string {
	var b strings.Builder
	tw := tabwriter.NewWriter(&b, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ADAPTER\tACTION\tTARGET\tMODE\tRUNS\tDUPLICATES\tLIES CAUGHT\tTO A PERSON")
	for _, row := range r.Rows {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%d\t%s\t%d\n", row.Adapter, row.Action, row.Double, row.Mode, row.Runs, row.Duplicates, lieCell(row), row.ToPerson)
	}
	_ = tw.Flush()
	fmt.Fprintf(&b, "\n%s\nmethod: %s\n", r.Summary(), FaultMethod)
	return b.String()
}

// Markdown renders the table for a document.
func (r FaultReport) Markdown() string {
	var b strings.Builder
	b.WriteString("| Adapter | Action | Target | Mode | Runs | Duplicates | Lying replies caught | To a person |\n|---|---|---|---|---|---|---|---|\n")
	for _, row := range r.Rows {
		fmt.Fprintf(&b, "| %s | %s | %s | %s | %d | %d | %s | %d |\n", row.Adapter, row.Action, row.Double, row.Mode, row.Runs, row.Duplicates, lieCell(row), row.ToPerson)
	}
	return b.String()
}
