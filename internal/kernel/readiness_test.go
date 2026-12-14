package kernel

import (
	"testing"

	"counterfoil/internal/hris"
)

// The board: open rows, Cannot do rows (F9, red), a card number on two
// people (F7, red on both, nothing changed in the sheet) and a row whose
// Ref Counterfoil never issued (F3, listed and otherwise ignored).
func TestF3F7F9ReadinessBoard(t *testing.T) {
	f := &fakeHRIS{recs: map[string]hris.Associate{}}
	a, srv := newJoinerApp(t, withHRIS(f))
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-14")
	ids := map[string]string{}
	for _, id := range []string{"78001", "78002", "78003", "78004"} {
		ids[id] = joinerFromHRIS(t, a, f, id, "B3", "Employee", "2026-12-24")
		confirmKit(t, a, ids[id])
	}
	for _, id := range []string{"78001", "78002"} {
		adminEdits(t, srv, sheetRowFor(t, srv, id)["id"].(string),
			map[string]any{"status": "Done", "seat_no": "S-" + id, "card_no": "C-777"})
	}
	adminEdits(t, srv, sheetRowFor(t, srv, "78003")["id"].(string),
		map[string]any{"status": "Cannot do", "admin_note": "no seat free"})
	if code := mockPost(t, srv, "/sheet/rows", map[string]any{"ref": "not-ours-1", "name": "Someone else"}); code != 201 {
		t.Fatalf("add row: %d", code)
	}
	a.Tick()
	b := a.Readiness()
	if b.SheetErr != "" {
		t.Fatal(b.SheetErr)
	}
	if len(b.Open) != 1 || b.Open[0].EmployeeID != "78004" {
		t.Fatalf("open rows = %+v", b.Open)
	}
	if len(b.CannotDo) != 1 || b.CannotDo[0].EmployeeID != "78003" || b.CannotDo[0].AdminNote != "no seat free" {
		t.Fatalf("cannot do = %+v", b.CannotDo)
	}
	if len(b.Clashes) != 1 || b.Clashes[0].CardNo != "C-777" || len(b.Clashes[0].Holders) != 2 {
		t.Fatalf("clashes = %+v", b.Clashes)
	}
	if len(b.Unknown) != 1 || b.Unknown[0].Ref != "not-ours-1" {
		t.Fatalf("unknown = %+v", b.Unknown)
	}
	red := map[string]bool{}
	for _, r := range b.Rows {
		red[r.EmployeeID] = r.Red
	}
	if !red["78001"] || !red["78002"] || !red["78003"] || red["78004"] {
		t.Fatalf("red = %+v", red)
	}
	// Never fixed automatically: both rows still hold the same card.
	for _, id := range []string{"78001", "78002"} {
		if sheetRowFor(t, srv, id)["card_no"] != "C-777" {
			t.Fatal("the clash was changed in the sheet")
		}
	}
}
