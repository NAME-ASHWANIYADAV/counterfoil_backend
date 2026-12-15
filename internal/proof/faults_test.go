package proof

import (
	"strconv"
	"strings"
	"testing"
)

func TestFaultReport(t *testing.T) {
	line := func(adapter, mode string, dup, lies, caught int) string {
		return "    f_test.go:1: " + MarkerLine("cfoil-fault", map[string]string{"adapter": adapter, "action": "itsm.ticket.create",
			"double": "httptest double, Zoho Desk v1", "mode": mode, "runs": "20", "duplicates": strconv.Itoa(dup), "lies": strconv.Itoa(lies),
			"caught": strconv.Itoa(caught), "converged": "20", "missing": "0", "to_person": "0", "unknown": "0"}) + "\n"
	}
	res := map[string]*Result{
		"a": {Package: "counterfoil/internal/adapters/zoho_desk", Name: "TestFaultCounts", Status: StatusPass,
			Output: []string{line("zoho_desk", "fake_success_no_send", 0, 20, 20), line("zoho_desk", "drop_reply_after_send", 0, 0, 0)}},
		"b": {Package: "counterfoil/internal/adapters/faultcount", Name: "TestFaultCounts", Status: StatusPass,
			Output: []string{line("control_blind", "drop_reply_after_send", 20, 0, 0)}},
	}
	rep := BuildFaultReport(res)
	if len(rep.Rows) != 3 || rep.Rows[0].Adapter != "zoho_desk" || rep.Rows[0].Mode != "drop_reply_after_send" {
		t.Fatalf("rows = %+v (adapters first, control last, modes in fault order)", rep.Rows)
	}
	if rep.Duplicates() != 0 || rep.Lies() != 20 || rep.Caught() != 20 || rep.Runs() != 40 {
		t.Fatalf("totals exclude the control: dup %d lies %d caught %d runs %d", rep.Duplicates(), rep.Lies(), rep.Caught(), rep.Runs())
	}
	txt := rep.Text()
	for _, want := range []string{"zoho_desk", "control_blind", "method:", "Find by our reference"} {
		if !strings.Contains(txt, want) {
			t.Errorf("text lacks %q:\n%s", want, txt)
		}
	}
	if !strings.Contains(rep.Markdown(), "| zoho_desk | itsm.ticket.create |") {
		t.Errorf("markdown:\n%s", rep.Markdown())
	}
}
