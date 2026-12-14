package kernel

import (
	"testing"

	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/intake"
)

func hrisEvent() intake.Event {
	return intake.Event{
		Key: intake.EventKey(intake.JoinerPending, "59729", "2026-12-21"), Type: intake.JoinerPending,
		AssociateID: "59729", Data: map[string]any{"doj": "2026-12-21"},
	}
}

func countAction(a *App, action string) int {
	n := 0
	for _, r := range a.Receipts(0, "") {
		if r.Action == action {
			n++
		}
	}
	return n
}

func TestIngestSameKeyTwice(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	for i := 0; i < 2; i++ {
		if err := a.IngestEvent(hrisEvent()); err != nil {
			t.Fatal(err)
		}
	}
	if n := countAction(a, "hris.event"); n != 1 {
		t.Fatalf("hris.event receipts = %d, want 1", n)
	}
	r := a.Receipts(1, "JOIN-59729")
	if len(r) != 1 || r[0].Data["key"] != hrisEvent().Key || r[0].Data["case_id"] != "JOIN-59729" || r[0].Data["type"] != intake.JoinerPending {
		t.Fatalf("receipt = %+v", r)
	}
}

func TestSeenKeysSurviveRestart(t *testing.T) {
	dir := t.TempDir()
	f := adaptertest.New("fake", "itsm.ticket.create")
	a := newFakeApp(t, fakeRegistry(t, f, "itsm"), dir)
	if err := a.IngestEvent(hrisEvent()); err != nil {
		t.Fatal(err)
	}
	_ = a.Close()
	b := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), dir)
	if !b.SeenHRISKey(hrisEvent().Key) {
		t.Fatal("seen key not restored on replay")
	}
	if err := b.IngestEvent(hrisEvent()); err != nil {
		t.Fatal(err)
	}
	if n := countAction(b, "hris.event"); n != 1 {
		t.Fatalf("hris.event receipts = %d, want 1", n)
	}
}

func TestHeldEventsReleased(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	if err := a.HoldEvents([]intake.Event{hrisEvent()}); err != nil {
		t.Fatal(err)
	}
	if h := a.HeldEvents(); len(h) != 1 {
		t.Fatalf("held = %v", h)
	}
	if err := a.ReleaseHeld("u-hr"); err != nil {
		t.Fatal(err)
	}
	if len(a.HeldEvents()) != 0 || countAction(a, "hris.event") != 1 {
		t.Fatalf("held %d, hris.event %d", len(a.HeldEvents()), countAction(a, "hris.event"))
	}
	r := a.Receipts(0, "")
	var rel bool
	for _, x := range r {
		if x.Action == "hris.events.released" && x.ActorType == "human" && x.ActorID == "u-hr" {
			rel = true
		}
	}
	if !rel {
		t.Fatal("no hris.events.released receipt by the human")
	}
}

func TestContradictionOpensInDoubtForHROps(t *testing.T) {
	a := newFakeApp(t, fakeRegistry(t, adaptertest.New("fake", "itsm.ticket.create"), "itsm"), t.TempDir())
	ev := intake.Event{
		Key: intake.EventKey(intake.SeparationContradiction, "53264", "2026-11-20"), Type: intake.SeparationContradiction,
		AssociateID: "53264", Data: map[string]any{"separation_approved": "2026-11-20", "exit": "2027-01-19"},
	}
	for i := 0; i < 2; i++ {
		if err := a.IngestEvent(ev); err != nil {
			t.Fatal(err)
		}
	}
	items := a.InDoubt(true)
	if len(items) != 1 || items[0].OwnerRole != "hrops" {
		t.Fatalf("in-doubt items = %+v, want one for hrops", items)
	}
	if items[0].CaseID != "" || items[0].StepID != "" {
		t.Fatalf("contradiction item must not be tied to a case step: %+v", items[0])
	}
	if err := a.ResolveInDoubt(items[0].ID, "dev", "cancelled", "checked with HR"); err != nil {
		t.Fatalf("hrops cannot close the item: %v", err)
	}
	if len(a.InDoubt(true)) != 0 {
		t.Fatal("item still open after resolve")
	}
	if n := countAction(a, "hris.event"); n != 1 {
		t.Fatalf("hris.event receipts = %d, want 1", n)
	}
}
