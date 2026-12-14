package kernel

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sort"
	"sync"
	"testing"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// fakeRoster is an HRIS source that can list the roster. Get can be made
// to answer differently from the listing (a change between scan and send).
type fakeRoster struct {
	mu     sync.Mutex
	recs   map[string]hris.Associate
	atSend map[string]hris.Associate // Get answers these instead, when set
	down   bool
}

func newFakeRoster(as ...hris.Associate) *fakeRoster {
	f := &fakeRoster{recs: map[string]hris.Associate{}, atSend: map[string]hris.Associate{}}
	for _, a := range as {
		f.recs[a.ID] = a
	}
	return f
}

func (f *fakeRoster) Get(_ context.Context, id string) (hris.Associate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return hris.Associate{}, fmt.Errorf("hris down")
	}
	if a, ok := f.atSend[id]; ok {
		return a, nil
	}
	a, ok := f.recs[id]
	if !ok {
		return a, fmt.Errorf("no employee with associate_id %q", id)
	}
	return a, nil
}

func (f *fakeRoster) Delta(_ context.Context, _ time.Time) ([]hris.Associate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.down {
		return nil, fmt.Errorf("hris down")
	}
	out := make([]hris.Associate, 0, len(f.recs))
	for _, a := range f.recs {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}

// set moves the demo date and the clock to day at hh:mm IST.
func (c *testClock) set(t *testing.T, day, hhmm string) {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", day+" "+hhmm, istZone)
	if err != nil {
		t.Fatal(err)
	}
	c.Set(at)
	t.Setenv("CFOIL_DEMO_DATE", day)
}

func mustDay(t *testing.T, s string) time.Time {
	t.Helper()
	d, err := time.Parse("2006-01-02", s)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

// person is a synthetic Active employee; the values are made up.
func person(t *testing.T, id, name, dob, doj string) hris.Associate {
	t.Helper()
	a := hris.Associate{ID: id, Name: name, Status: "Active", ContractType: "Employee",
		WorkEmail: "p" + id + "@tbo.example"}
	if dob != "" {
		a.DOB = mustDay(t, dob)
	}
	if doj != "" {
		a.DOJ = mustDay(t, doj)
	}
	return a
}

type msEnv struct {
	a      *App
	srv    *httptest.Server
	roster *fakeRoster
	clock  *testClock
	dir    string
}

// newMilestoneApp is a kernel over the mock server with a listing HRIS
// source and a settable clock, at day hh:mm IST.
func newMilestoneApp(t *testing.T, roster *fakeRoster, day, hhmm string) *msEnv {
	t.Helper()
	e := &msEnv{roster: roster, clock: &testClock{}, dir: t.TempDir()}
	e.clock.set(t, day, hhmm)
	e.a, e.srv = newTestApp(t, func(c *Config) {
		c.HRISSource = roster
		c.Now = e.clock.Now
		c.DataDir = e.dir
	})
	return e
}

func receiptsOfAction(a *App, action string) []core.Receipt {
	var out []core.Receipt
	for _, r := range a.Receipts(0, "") {
		if r.Action == action {
			out = append([]core.Receipt{r}, out...)
		}
	}
	return out
}

// 5.1: the month-day index finds the birthdays and service anniversaries
// that fall on a day; a joiner in their first year has no anniversary,
// and inactive or pending people are not indexed.
func TestMilestoneIndexByMonthDay(t *testing.T) {
	left := person(t, "90004", "Left Person", "1991-12-16", "2019-12-16")
	left.Status = "Inactive"
	pending := person(t, "90005", "Pending Person", "1992-12-16", "2026-12-16")
	pending.Status = "Pending"
	roster := []hris.Associate{
		person(t, "90001", "Asha One", "1990-12-16", "2020-03-01"),
		person(t, "90002", "Bala Two", "1985-06-01", "2021-12-16"),
		person(t, "90003", "Chen Three", "1993-01-01", "2026-12-16"), // joined this year
		left, pending,
	}
	r, err := LoadMilestoneRules("../../rules/milestones.json")
	if err != nil {
		t.Fatal(err)
	}
	got := eventIDs(r.eventsOn(newMSIndex(roster), mustDay(t, "2026-12-16")))
	want := []string{"MS-90001-birthday-2026", "MS-90002-work_anniversary-2026"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("events = %v, want %v", got, want)
	}
}

// 5.1: the scan runs once a day at 09:00 IST, not before, and not twice.
func TestMilestoneScanAtNineOnce(t *testing.T) {
	e := newMilestoneApp(t, newFakeRoster(person(t, "90001", "Asha One", "1990-12-16", "2020-03-01")), "2026-12-16", "08:59")
	e.a.Tick()
	if n := len(receiptsOfAction(e.a, "milestone.run.started")); n != 0 {
		t.Fatalf("runs before 09:00 = %d", n)
	}
	e.clock.set(t, "2026-12-16", "09:00")
	e.a.Tick()
	e.a.Tick()
	if n := len(receiptsOfAction(e.a, "milestone.run.completed")); n != 1 {
		t.Fatalf("completed runs = %d, want 1", n)
	}
}

// C7: the server is down at 09:00. The scan still runs later the same
// day; a day with no completed run is closed the next day with a receipt
// naming what was not sent, and a restart keeps that state.
func TestC7ServerDownCatchUpThenSkip(t *testing.T) {
	roster := newFakeRoster(
		person(t, "90001", "Asha One", "1990-12-16", "2020-03-01"),
		person(t, "90002", "Bala Two", "1990-12-17", "2020-03-01"),
	)
	e := newMilestoneApp(t, roster, "2026-12-16", "22:30") // down from 09:00 to 22:30
	e.a.Tick()
	if n := len(receiptsOfAction(e.a, "milestone.run.completed")); n != 1 {
		t.Fatalf("catch-up runs = %d, want 1", n)
	}
	// 17 Dec: down all day. 18 Dec, 08:00: the 17th is closed, skipped.
	e.clock.set(t, "2026-12-18", "08:00")
	e.a.Tick()
	closed := receiptsOfAction(e.a, "milestone.day.closed")
	if len(closed) != 1 || str(closed[0].Data, "date") != "2026-12-17" {
		t.Fatalf("closed days = %+v, want 2026-12-17", closed)
	}
	if ns := fmt.Sprint(closed[0].Data["not_sent"]); ns != "[MS-90002-birthday-2026]" {
		t.Fatalf("not_sent = %s", ns)
	}
	if _, err := e.a.RunMilestones("dev"); err != nil {
		t.Fatalf("today's run (18th, manual): %v", err)
	}
	// A restart rebuilds the run state: nothing closes or runs again.
	_ = e.a.Close()
	b := newFakeApp(t, e.a.adapters, e.dir)
	b.cfg.Now, b.roster = e.clock.Now, roster
	b.Tick()
	if n := len(receiptsOfAction(b, "milestone.day.closed")); n != 1 {
		t.Fatalf("closed after restart = %d, want 1", n)
	}
	if n := len(receiptsOfAction(b, "milestone.run.completed")); n != 2 {
		t.Fatalf("completed runs after restart = %d, want 2", n)
	}
}
