package kernel

import (
	"context"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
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

// rulesFrom writes a milestones rule file and loads it.
func rulesFrom(t *testing.T, body string) *MilestoneRules {
	t.Helper()
	p := filepath.Join(t.TempDir(), "milestones.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := LoadMilestoneRules(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

const msRulesHead = `{"format": "counterfoil.milestones/v1", `

// C4: born on 29 February. In a common year the birthday falls on the
// day the rules name (28 February or 1 March); in a leap year, on the 29th.
func TestC4BornOn29February(t *testing.T) {
	leapling := []hris.Associate{person(t, "90010", "Dev Leap", "1996-02-29", "2020-06-01")}
	ix := newMSIndex(leapling)
	for _, tc := range []struct{ rule, day, want string }{
		{"feb28", "2027-02-28", "[MS-90010-birthday-2027]"},
		{"feb28", "2027-03-01", "[]"},
		{"mar1", "2027-02-28", "[]"},
		{"mar1", "2027-03-01", "[MS-90010-birthday-2027]"},
		{"feb28", "2028-02-29", "[MS-90010-birthday-2028]"},
		{"feb28", "2028-02-28", "[]"},
	} {
		r := rulesFrom(t, msRulesHead+`"feb29_in_common_years": "`+tc.rule+`", "events": [{"type": "birthday"}]}`)
		if got := fmt.Sprint(eventIDs(r.eventsOn(ix, mustDay(t, tc.day)))); got != tc.want {
			t.Fatalf("%s on %s: %s, want %s", tc.rule, tc.day, got, tc.want)
		}
	}
	if _, err := LoadMilestoneRules(writeTemp(t, msRulesHead+`"feb29_in_common_years": "mar2", "events": []}`)); err == nil {
		t.Fatal("an unknown 29 February rule loaded")
	}
}

// C5: a rehire's service years count from the Date Of Joining by default
// (the open question's default); the rules can count from the TBO Group
// date instead. Milestone years are marked.
func TestC5RehireServiceYears(t *testing.T) {
	rehire := person(t, "90011", "Esha Rehire", "1990-01-05", "2022-12-16")
	rehire.GroupDOJ = mustDay(t, "2016-12-16")
	ix := newMSIndex([]hris.Associate{rehire})
	day := mustDay(t, "2026-12-16")
	def := rulesFrom(t, msRulesHead+`"events": [{"type": "work_anniversary", "milestone_years": [1, 3, 5, 10, 15]}]}`)
	evs := def.eventsOn(ix, day)
	if len(evs) != 1 || evs[0].Years != 4 || evs[0].Milestone {
		t.Fatalf("default (DOJ): %+v, want 4 years, not a milestone year", evs)
	}
	grp := rulesFrom(t, msRulesHead+`"service_years_from": "group_doj", "events": [{"type": "work_anniversary", "milestone_years": [10]}]}`)
	evs = grp.eventsOn(ix, day)
	if len(evs) != 1 || evs[0].Years != 10 || !evs[0].Milestone {
		t.Fatalf("group DOJ: %+v, want 10 years, a milestone year", evs)
	}
}

// 5.2: an event rule names its offset, audience and channels; a manager
// reminder the day before is its own milestone with its own key.
func TestMilestoneRuleOffsetAudienceChannel(t *testing.T) {
	r := rulesFrom(t, msRulesHead+`"events": [
		{"type": "birthday", "audience": "employee", "channels": ["mail", "digest"]},
		{"type": "birthday", "audience": "manager", "offset_days": -1, "channels": ["mail"]}]}`)
	ix := newMSIndex([]hris.Associate{person(t, "90012", "Farah Day", "1990-12-17", "2020-01-01")})
	evs := r.eventsOn(ix, mustDay(t, "2026-12-16"))
	if fmt.Sprint(eventIDs(evs)) != "[MS-90012-birthday.manager-2026]" || evs[0].Audience != "manager" ||
		fmt.Sprint(evs[0].Channels) != "[mail]" {
		t.Fatalf("day before: %+v", evs)
	}
	evs = r.eventsOn(ix, mustDay(t, "2026-12-17"))
	if fmt.Sprint(eventIDs(evs)) != "[MS-90012-birthday-2026]" || fmt.Sprint(evs[0].Channels) != "[mail digest]" {
		t.Fatalf("on the day: %+v", evs)
	}
	for _, bad := range []string{
		`"events": [{"type": "birthday", "audience": "everyone"}]}`,
		`"events": [{"type": "birthday", "channels": ["fax"]}]}`,
		`"events": [{"type": "birthday"}, {"type": "birthday"}]}`,
		`"service_years_from": "contract", "events": []}`,
	} {
		if _, err := LoadMilestoneRules(writeTemp(t, msRulesHead+bad)); err == nil {
			t.Fatalf("bad rules loaded: %s", bad)
		}
	}
}

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "milestones.json")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}
