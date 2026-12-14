package hris

import "testing"

func synthAssoc(id, status, l1, l2, mgr string, notice bool) Associate {
	return Associate{ID: id, Name: "Synthetic " + id, Status: status, ContractType: "Employee",
		L1Unit: l1, L2Unit: l2, L1ManagerID: mgr, IsOnNotice: notice}
}

// 6.6: personas are picked from the workbook by role, by associate ID
// only: the leaver is on notice, the manager is the leaver's L1, and each
// desk comes from its own unit. Inactive rows, a revoked separation and a
// non-employee are never picked.
func TestSuggestPersonas(t *testing.T) {
	as := map[string]Associate{}
	add := func(a Associate) { as[a.ID] = a }
	add(synthAssoc("70002", "Active", "Engg", "Software Engineering", "70100", true))
	add(synthAssoc("70001", "Inactive", "Engg", "Software Engineering", "70100", true))
	rev := synthAssoc("70000", "Active", "Engg", "Software Engineering", "70100", true)
	rev.SeparationRevokeReason = "stayed"
	add(rev)
	add(synthAssoc("70100", "Active", "Engg", "Software Engineering", "70200", false))
	add(synthAssoc("70300", "Active", "Finance & Accounts", "Controllership", "70200", false))
	add(synthAssoc("70400", "Active", "People Success", "HR Operations", "70200", false))
	add(synthAssoc("70500", "Active", "People Success", "Corporate HR", "70200", false))
	add(synthAssoc("70600", "Active", "Others", "IT Operations", "70200", false))
	tp := synthAssoc("70699", "Active", "Admin", "Administration", "70200", false)
	tp.ContractType = "Third Party"
	add(tp)
	add(synthAssoc("70700", "Active", "Admin", "Administration", "70200", false))
	got := SuggestPersonas(as)
	want := map[string]string{"leaver": "70002", "manager": "70100", "payroll": "70300", "hrops": "70400",
		"hradmin": "70500", "it": "70600", "admin": "70700"}
	for role, id := range want {
		if got[role] != id {
			t.Fatalf("%s = %q, want %s (all: %v)", role, got[role], id, got)
		}
	}
	if _, ok := got["auditor"]; ok {
		t.Fatal("the auditor is outside the HRIS file")
	}
}
