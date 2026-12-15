package kernel

import (
	"fmt"
	"net/url"
	"sort"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/core"
)

// consistencyInputs are ten chat messages from the leaver (EMP-1042, a
// synthetic person) and the last working day her manager then agrees.
// Seven are tenders, three are not.
var consistencyInputs = []struct{ text, agreedLWD string }{
	{"I wish to resign, my last working day should be 2026-12-31", "2026-12-31"},
	{"I resign. Last working day 15 January 2027", "2027-01-15"},
	{"Please accept my resignation, last working day 8 Jan 2027", "2027-01-08"},
	{"I quit, last working day 31/12/2026", "2026-12-31"},
	{"I want to resign", "2027-01-29"},
	{"I have decided to resign; my last working day will be January 22, 2027", "2027-01-22"},
	{"I am leaving the company, last working day 2026-12-24", "2026-12-24"},
	{"What is my notice period?", ""},
	{"How do I resign?", ""},
	{"I want to update my bank details", ""},
}

// normalize strips what differs by wall-clock time alone: receipt
// timestamps and the hashes chained over them, and any value under a
// time-named key or that parses as a timestamp.
func normalize(v any, key string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = normalize(val, k)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normalize(val, key)
		}
		return out
	case string:
		if timeKey(key) {
			return "<time>"
		}
		if _, err := time.Parse(time.RFC3339Nano, x); err == nil {
			return "<time>"
		}
		return x
	}
	if timeKey(key) {
		return "<time>"
	}
	return v
}

func timeKey(k string) bool {
	k = strings.ToLower(k)
	return k == "ts" || k == "at" || k == "updated" || k == "created" || k == "resolved" || strings.HasSuffix(k, "_at")
}

// consistencyRun is one input on a fresh kernel and stand-ins: the
// outcome (tender or not, the date the rules read, step statuses,
// intents) and every receipt, normalized.
func consistencyRun(t *testing.T, text, agreed string) (outcome string, receipts []string) {
	t.Helper()
	clock := &testClock{}
	clock.set(t, "2026-12-16", "10:00")
	a, _ := newTestApp(t, func(c *Config) { c.Now = clock.Now })
	isRes, lwd := a.Router().ParseIntake(text)
	var parts []string
	parts = append(parts, fmt.Sprintf("tender=%v lwd=%s", isRes, lwd))
	if isRes {
		id, err := a.StartResignation(exitEmp, lwd)
		if err != nil {
			t.Fatalf("StartResignation: %v", err)
		}
		waitFor(t, "the RSV-1 decision", func() bool { c, _ := a.Case(id); return caseStepStatus(c, "accept") == core.StepWaiting })
		ap := approvalOn(a, id)
		if ap == nil {
			t.Fatal("no RSV-1 approval")
		}
		if err := a.DecideApproval(ap.ID, "arjun", "2201", true, map[string]any{"last_working_day": agreed}, "agreed"); err != nil {
			t.Fatalf("accept: %v", err)
		}
		a.Tick()
		quiesce(a)
		c, _ := a.Case(id)
		ids := make([]string, 0, len(c.Steps))
		for sid := range c.Steps {
			ids = append(ids, sid)
		}
		sort.Strings(ids)
		for _, sid := range ids {
			parts = append(parts, sid+"="+string(c.Steps[sid].Status)+"/"+c.Steps[sid].Evidence)
		}
	}
	var ins []string
	for _, in := range a.Ledger().All() {
		ins = append(ins, in.Action+":"+string(in.State)+":"+in.Evidence)
	}
	sort.Strings(ins)
	parts = append(parts, "intents="+strings.Join(ins, ","))
	for _, r := range a.Receipts(0, "") {
		r.TS, r.Hash, r.PrevHash = time.Time{}, "", ""
		r.Data, _ = normalize(r.Data, "").(map[string]any)
		b, err := core.CanonicalJSON(r)
		if err != nil {
			t.Fatal(err)
		}
		receipts = append(receipts, string(b))
	}
	return strings.Join(parts, " "), receipts
}

// quiesce waits until the receipt chain stops growing.
func quiesce(a *App) {
	last, still := int64(-1), 0
	for still < 4 {
		time.Sleep(25 * time.Millisecond)
		seq, _ := a.Chain().Head()
		if seq == last {
			still++
		} else {
			last, still = seq, 0
		}
	}
}

// 7.3: the same input on a fresh kernel gives the same outcome and the
// same receipts, in the same order, modulo timestamps: ten inputs, twenty
// runs each.
func TestConsistencyTenInputsTwentyRuns(t *testing.T) {
	const runs = 20
	if testing.Short() {
		t.Skip("200 kernel runs")
	}
	identical := 0
	receiptsPerRun := 0
	for i, in := range consistencyInputs {
		var firstOut string
		var firstRec []string
		same := true
		var reading []string
		for r := 0; r < runs; r++ {
			var out string
			var rec []string
			t.Run(fmt.Sprintf("input%02d/run%02d", i, r), func(t *testing.T) { out, rec = consistencyRun(t, in.text, in.agreedLWD) })
			if r == 0 {
				firstOut, firstRec = out, rec
				t.Logf("input %d: %d receipts; %s", i, len(rec), out)
				reading = strings.SplitN(out, " ", 3)[:2]
				receiptsPerRun += len(rec)
				continue
			}
			if out != firstOut {
				same = false
				t.Errorf("input %d run %d outcome differs:\n%s\nvs\n%s", i, r, out, firstOut)
			}
			if d := firstDiff(firstRec, rec); d != "" {
				same = false
				t.Errorf("input %d run %d receipts differ: %s", i, r, d)
			}
		}
		t.Logf("cfoil-consistency-input n=%d text=%s %s %s receipts=%d identical=%v", i, url.PathEscape(in.text), reading[0], reading[1], len(firstRec), same)
		if same {
			identical++
		}
	}
	t.Logf("cfoil-consistency inputs=%d runs=%d identical=%d receipts_compared=%d", len(consistencyInputs), runs, identical, receiptsPerRun*runs)
}

func firstDiff(a, b []string) string {
	if len(a) != len(b) {
		return fmt.Sprintf("%d receipts vs %d", len(a), len(b))
	}
	for i := range a {
		if a[i] != b[i] {
			return fmt.Sprintf("receipt %d:\n%s\nvs\n%s", i, a[i], b[i])
		}
	}
	return ""
}
