package hris

import (
	"sort"
	"strings"
)

// personaUnits names, per desk persona, the (L1 Unit, L2 Unit) its row
// comes from.
var personaUnits = []struct{ role, l1, l2 string }{
	{"payroll", "Finance & Accounts", "Controllership"},
	{"hrops", "People Success", "HR Operations"},
	{"hradmin", "People Success", "Corporate HR"},
	{"it", "Others", "IT Operations"},
	{"admin", "Admin", "Administration"},
}

// SuggestPersonas picks a workbook row for each demo role, by associate
// ID only: the leaver is an active employee on notice with no revoked
// separation (Engg first), the manager is that leaver's active L1, and
// each desk is the lowest-numbered active employee of its unit. The
// auditor is outside the HRIS file. It returns role -> associate ID.
func SuggestPersonas(as map[string]Associate) map[string]string {
	ids := make([]string, 0, len(as))
	for id := range as {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if len(ids[i]) != len(ids[j]) {
			return len(ids[i]) < len(ids[j])
		}
		return ids[i] < ids[j]
	})
	usable := func(a Associate) bool {
		return a.Status == "Active" && a.ContractType == "Employee" && !a.IsTerminated
	}
	out, taken := map[string]string{}, map[string]bool{}
	for _, engg := range []bool{true, false} {
		for _, id := range ids {
			a := as[id]
			m, hasMgr := as[a.L1ManagerID]
			if out["leaver"] != "" || !usable(a) || !a.IsOnNotice || a.SeparationRevokeReason != "" ||
				(engg && a.L1Unit != "Engg") || !hasMgr || !usable(m) || m.IsOnNotice {
				continue
			}
			out["leaver"], out["manager"] = a.ID, m.ID
			taken[a.ID], taken[m.ID] = true, true
		}
	}
	for _, pu := range personaUnits {
		for _, id := range ids {
			a := as[id]
			if usable(a) && !a.IsOnNotice && !taken[id] && strings.EqualFold(a.L1Unit, pu.l1) && strings.EqualFold(a.L2Unit, pu.l2) {
				out[pu.role], taken[id] = id, true
				break
			}
		}
	}
	return out
}
