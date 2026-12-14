package kernel

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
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
	mu     sync.Mutex
	sleeps []time.Duration // pauses between mails (C9)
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
		c.Sleep = e.sleep
	})
	if err := e.a.Activate("milestones", "meera", "dev"); err != nil {
		t.Fatalf("activate milestones: %v", err)
	}
	return e
}

func (e *msEnv) sleep(d time.Duration) {
	e.mu.Lock()
	e.sleeps = append(e.sleeps, d)
	e.mu.Unlock()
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
	e.a.milestoneTick()
	if n := len(receiptsOfAction(e.a, "milestone.run.started")); n != 0 {
		t.Fatalf("runs before 09:00 = %d", n)
	}
	e.clock.set(t, "2026-12-16", "09:00")
	e.a.milestoneTick()
	e.a.milestoneTick()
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
	e.a.milestoneTick()
	if n := len(receiptsOfAction(e.a, "milestone.run.completed")); n != 1 {
		t.Fatalf("catch-up runs = %d, want 1", n)
	}
	// 17 Dec: down all day. 18 Dec, 08:00: the 17th is closed, skipped.
	e.clock.set(t, "2026-12-18", "08:00")
	e.a.milestoneTick()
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
	b.milestoneTick()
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

// mailbox creates a directory account in the mock, enabled or not.
func (e *msEnv) mailbox(t *testing.T, email string, enabled bool) {
	t.Helper()
	b, _ := json.Marshal(map[string]any{"email": email, "name": "x", "employee_id": "x", "enabled": enabled})
	resp, err := http.Post(e.srv.URL+"/directory/users", "application/json", bytes.NewReader(b))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 201 {
		t.Fatalf("mailbox %s: HTTP %d", email, resp.StatusCode)
	}
}

// withMailboxes gives every listed person an enabled mailbox.
func (e *msEnv) withMailboxes(t *testing.T) *msEnv {
	t.Helper()
	for _, a := range e.roster.recs {
		e.mailbox(t, a.WorkEmail, true)
	}
	return e
}

func skipReason(run MilestoneRun, caseID string) string {
	for _, s := range run.Skipped {
		if s.CaseID == caseID {
			return s.Reason
		}
	}
	return ""
}

func hasID(ids []string, id string) bool {
	for _, x := range ids {
		if x == id {
			return true
		}
	}
	return false
}

// C2: the person left between the scan and the send. Status is read again
// at send time; nothing is sent, and the skip is receipted.
func TestC2LeftBeforeSendSkipped(t *testing.T) {
	stays := person(t, "90020", "Gita Stays", "1990-12-16", "")
	leaves := person(t, "90021", "Hari Leaves", "1991-12-16", "")
	gone := person(t, "90022", "Ira Gone", "1992-12-16", "")
	gone.DateOfExit = mustDay(t, "2026-12-15")
	roster := newFakeRoster(stays, leaves, gone)
	e := newMilestoneApp(t, roster, "2026-12-16", "09:30").withMailboxes(t)
	left := leaves
	left.Status = "Inactive"
	roster.atSend["90021"] = left
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if !hasID(run.Eligible, "MS-90020-birthday-2026") || hasID(run.Eligible, "MS-90021-birthday-2026") || hasID(run.Eligible, "MS-90022-birthday-2026") {
		t.Fatalf("eligible = %v", run.Eligible)
	}
	if r := skipReason(run, "MS-90021-birthday-2026"); !strings.Contains(r, "not active") {
		t.Fatalf("leaver skip reason %q", r)
	}
	if r := skipReason(run, "MS-90022-birthday-2026"); !strings.Contains(r, "separated") {
		t.Fatalf("separated skip reason %q", r)
	}
	if n := len(receiptsOfAction(e.a, "milestone.skipped")); n != 2 {
		t.Fatalf("skip receipts = %d, want 2", n)
	}
}

// C3: an opt-out is per event type: a person who opted out of birthday
// greetings still gets the work anniversary.
func TestC3OptOutPerEventType(t *testing.T) {
	p := person(t, "90030", "Jai Private", "1990-12-16", "2020-12-16")
	e := newMilestoneApp(t, newFakeRoster(p), "2026-12-16", "09:30").withMailboxes(t)
	if err := e.a.SetMilestoneOptOut("sunita", "90030", "birthday", true); err == nil {
		t.Fatal("the Admin desk set an opt-out")
	}
	if err := e.a.SetMilestoneOptOut("dev", "90030", "birthday", true); err != nil {
		t.Fatal(err)
	}
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if r := skipReason(run, "MS-90030-birthday-2026"); !strings.Contains(r, "opted out") {
		t.Fatalf("birthday skip reason %q", r)
	}
	if !hasID(run.Eligible, "MS-90030-work_anniversary-2026") {
		t.Fatalf("eligible = %v, want the anniversary", run.Eligible)
	}
}

// C10: the mailbox is checked before sending: none yet, or disabled, is
// a skip; an enabled one is eligible.
func TestC10MailboxMissingOrDisabledSkipped(t *testing.T) {
	ok := person(t, "90040", "Kiran Ready", "1990-12-16", "")
	none := person(t, "90041", "Lata New", "1990-12-16", "")
	off := person(t, "90042", "Mohan Off", "1990-12-16", "")
	e := newMilestoneApp(t, newFakeRoster(ok, none, off), "2026-12-16", "09:30")
	e.mailbox(t, ok.WorkEmail, true)
	e.mailbox(t, off.WorkEmail, false)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Eligible) != "[MS-90040-birthday-2026]" {
		t.Fatalf("eligible = %v", run.Eligible)
	}
	if r := skipReason(run, "MS-90041-birthday-2026"); !strings.Contains(r, "no mailbox") {
		t.Fatalf("no-mailbox reason %q", r)
	}
	if r := skipReason(run, "MS-90042-birthday-2026"); !strings.Contains(r, "disabled") {
		t.Fatalf("disabled reason %q", r)
	}
}

// C12: a person on notice is still an employee: greeted by default; the
// rules can turn that off. A contract type outside the rules is skipped.
func TestC12OnNoticeSentByDefault(t *testing.T) {
	notice := person(t, "90050", "Nina Notice", "1990-12-16", "")
	notice.IsOnNotice = true
	notice.DateOfExit = mustDay(t, "2027-01-15")
	vendor := person(t, "90051", "Omar Vendor", "1990-12-16", "")
	vendor.ContractType = "Third Party"
	e := newMilestoneApp(t, newFakeRoster(notice, vendor), "2026-12-16", "09:30").withMailboxes(t)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Eligible) != "[MS-90050-birthday-2026]" {
		t.Fatalf("eligible = %v, want the person on notice", run.Eligible)
	}
	if r := skipReason(run, "MS-90051-birthday-2026"); !strings.Contains(r, "contract type") {
		t.Fatalf("contract type reason %q", r)
	}
	e.clock.set(t, "2026-12-17", "09:30")
	later := person(t, "90052", "Pia Notice", "1990-12-17", "")
	later.IsOnNotice = true
	e.roster.recs[later.ID] = later
	e.mailbox(t, later.WorkEmail, true)
	e.a.milestones.OnNotice = "skip"
	run, err = e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if r := skipReason(run, "MS-90052-birthday-2026"); len(run.Eligible) != 0 || !strings.Contains(r, "on notice") {
		t.Fatalf("on_notice skip: eligible %v, reason %q", run.Eligible, r)
	}
}

// C13: a greeting names the day and month only: no year of birth and no
// age, whatever the template says; a template that asks for one is refused.
func TestC13DayAndMonthOnly(t *testing.T) {
	e := newMilestoneApp(t, newFakeRoster(), "2026-12-16", "09:30")
	p := person(t, "90060", "Qadir Quiet", "1990-12-16", "2016-12-16")
	evs := e.a.milestones.eventsOn(newMSIndex([]hris.Associate{p}), mustDay(t, "2026-12-16"))
	m, err := e.a.renderMilestoneMail(evs, p, p, e.a.activeTemplateVersions())
	if err != nil {
		t.Fatal(err)
	}
	text := m.Subject + "\n" + m.Body
	for _, bad := range []string{"1990", "36", "age"} {
		if strings.Contains(text, bad) {
			t.Fatalf("greeting contains %q:\n%s", bad, text)
		}
	}
	if !strings.Contains(text, "16 December") || !strings.Contains(text, "10 years") || !strings.Contains(text, "Qadir") {
		t.Fatalf("greeting lacks the day, the service years or the name:\n%s", text)
	}
	for _, line := range []string{"Happy {age}th birthday", "Born {dob}", "Since {birth_year}", "{years} years young"} {
		if _, err := e.a.PublishMilestoneTemplate("meera", "birthday", "Hello {first_name}", line); err == nil {
			t.Fatalf("template %q was accepted", line)
		}
	}
}

// C11: HR edits a template during the day. The version active when the
// day's run started is the one used for the rest of that day; the next
// day uses the new one.
func TestC11TemplateEditedDuringDay(t *testing.T) {
	early := person(t, "90070", "Ravi Early", "1990-12-16", "")
	late := person(t, "90071", "Sara Late", "1991-12-16", "")
	roster := newFakeRoster(early, late)
	e := newMilestoneApp(t, roster, "2026-12-16", "09:00").withMailboxes(t)
	failing := &flakyRoster{fakeRoster: roster, fail: map[string]bool{"90071": true}}
	e.a.hrisSrc = failing
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Deferred) != "[MS-90071-birthday-2026]" || run.Versions["birthday"] != 1 {
		t.Fatalf("first run: deferred %v, versions %v", run.Deferred, run.Versions)
	}
	v, err := e.a.PublishMilestoneTemplate("meera", "birthday", "Many happy returns, {first_name}!", "Have a lovely day on {day_month}.")
	if err != nil || v != 2 {
		t.Fatalf("publish: v%d, %v", v, err)
	}
	failing.fail = nil
	e.clock.set(t, "2026-12-16", "11:00")
	run, err = e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if !hasID(run.Eligible, "MS-90071-birthday-2026") || run.Versions["birthday"] != 1 {
		t.Fatalf("catch-up run: eligible %v, versions %v, want version 1", run.Eligible, run.Versions)
	}
	e.clock.set(t, "2026-12-17", "09:00")
	run, err = e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if run.Versions["birthday"] != 2 {
		t.Fatalf("next day versions %v, want 2", run.Versions)
	}
	if _, err := e.a.PublishMilestoneTemplate("sunita", "birthday", "x", "y"); err == nil {
		t.Fatal("the Admin desk published a template")
	}
}

// flakyRoster fails Get for the listed associates.
type flakyRoster struct {
	*fakeRoster
	fail map[string]bool
}

func (f *flakyRoster) Get(ctx context.Context, id string) (hris.Associate, error) {
	if f.fail[id] {
		return hris.Associate{}, fmt.Errorf("hris timeout")
	}
	return f.fakeRoster.Get(ctx, id)
}

// C14: a birthday and a work anniversary on the same day: one mail that
// mentions both, one case carrying both milestone ids.
func TestC14BirthdayAndAnniversaryOneMail(t *testing.T) {
	p := person(t, "90080", "Tara Both", "1990-12-16", "2021-12-16")
	e := newMilestoneApp(t, newFakeRoster(p), "2026-12-16", "09:30").withMailboxes(t)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Sent) != "[MS-90080-birthday-2026]" {
		t.Fatalf("sent = %v, want one mail case", run.Sent)
	}
	mails := mockRecords(t, e.srv, "mail/messages", "")
	if len(mails) != 1 {
		t.Fatalf("mails = %d, want 1", len(mails))
	}
	body := str(mails[0], "body")
	if !strings.Contains(body, "birthday") || !strings.Contains(body, "5 years") || str(mails[0], "email") != p.WorkEmail {
		t.Fatalf("mail does not mention both, or went elsewhere: %v", mails[0])
	}
	c, _ := e.a.Case("MS-90080-birthday-2026")
	if fmt.Sprint(c.Facts["event_ids"]) != "[MS-90080-birthday-2026 MS-90080-work_anniversary-2026]" ||
		c.Steps["greet"].Evidence != core.EvAttributed {
		t.Fatalf("case facts %v, greet %+v", c.Facts, c.Steps["greet"])
	}
}

// C9: many milestones on one day: one digest, and the mails are paced at
// the configured rate.
func TestC9ManyEventsOneDigestRateLimited(t *testing.T) {
	var ps []hris.Associate
	for i := 0; i < 5; i++ {
		ps = append(ps, person(t, fmt.Sprintf("9009%d", i), fmt.Sprintf("Person %c", 'A'+i), "1990-12-16", ""))
	}
	e := newMilestoneApp(t, newFakeRoster(ps...), "2026-12-16", "09:30").withMailboxes(t)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if len(run.Sent) != 5 || run.Digest != "MS-DIGEST-2026-12-16" {
		t.Fatalf("sent %v, digest %q", run.Sent, run.Digest)
	}
	if n := len(mockRecords(t, e.srv, "mail/messages", "")); n != 5 {
		t.Fatalf("mails = %d", n)
	}
	posts := mockRecords(t, e.srv, "chat/messages", "")
	if len(posts) != 1 || strings.Count(str(posts[0], "text"), "\n- ") != 5 {
		t.Fatalf("digest posts = %v", posts)
	}
	gap := time.Minute / time.Duration(e.a.milestones.MailPerMinute)
	if len(e.sleeps) != 4 || e.sleeps[0] != gap {
		t.Fatalf("pauses = %v, want 4 of %v", e.sleeps, gap)
	}
	// The digest names no age and no birth year.
	if txt := str(posts[0], "text"); strings.Contains(txt, "1990") || strings.Contains(txt, "36") {
		t.Fatalf("digest text names an age or a year: %s", txt)
	}
}

// C8: a Saturday birthday is mailed on the Saturday; there is no digest
// on a non-working day, and Monday's digest includes the weekend.
func TestC8WeekendBirthdayMondayDigest(t *testing.T) {
	sat := person(t, "90100", "Uma Saturday", "1990-12-19", "") // 19 Dec 2026 is a Saturday
	mon := person(t, "90101", "Vik Monday", "1990-12-21", "")
	e := newMilestoneApp(t, newFakeRoster(sat, mon), "2026-12-19", "09:30").withMailboxes(t)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Sent) != "[MS-90100-birthday-2026]" || run.Digest != "" {
		t.Fatalf("Saturday: sent %v, digest %q", run.Sent, run.Digest)
	}
	e.clock.set(t, "2026-12-20", "09:30")
	if _, err := e.a.RunMilestones("dev"); err != nil {
		t.Fatal(err)
	}
	e.clock.set(t, "2026-12-21", "09:30")
	run, err = e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Sent) != "[MS-90101-birthday-2026]" || run.Digest != "MS-DIGEST-2026-12-21" {
		t.Fatalf("Monday: sent %v, digest %q", run.Sent, run.Digest)
	}
	posts := mockRecords(t, e.srv, "chat/messages", "")
	if len(posts) != 1 || !strings.Contains(str(posts[0], "text"), "Uma Saturday") || !strings.Contains(str(posts[0], "text"), "Vik Monday") {
		t.Fatalf("Monday digest = %v", posts)
	}
}

// C1: the job runs twice, and again after a restart that lost the data
// disk. The key is person + event + year: the second run sends nothing,
// and after the restart the mail and the digest are found by their
// reference before any send.
func TestC1RunTwiceSendsOnce(t *testing.T) {
	p := person(t, "90110", "Wen Twice", "1990-12-16", "")
	roster := newFakeRoster(p)
	e := newMilestoneApp(t, roster, "2026-12-16", "09:30").withMailboxes(t)
	first, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	e.a.milestoneTick() // the scheduler, after the manual run
	second, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if len(first.Sent) != 1 || len(second.Sent) != 0 || fmt.Sprint(second.Already) != "[MS-90110-birthday-2026]" {
		t.Fatalf("first sent %v; second sent %v, already %v", first.Sent, second.Sent, second.Already)
	}
	// A restart with a fresh data directory: chain and ledger gone, the
	// mail and chat stand-ins keep their records.
	b := newTestAppOver(t, e.srv.URL, roster, e.clock, e.sleep)
	if err := b.Activate("milestones", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	again, err := b.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Sent) != 1 || countReceipts(b, "MS-90110-birthday-2026", "effect.found_existing") != 1 ||
		countReceipts(b, "MS-90110-birthday-2026", "effect.dispatched") != 0 {
		t.Fatalf("after the restart: sent %v; the mail was not found by its reference", again.Sent)
	}
	if n := len(mockRecords(t, e.srv, "mail/messages", "")); n != 1 {
		t.Fatalf("mails = %d, want 1", n)
	}
	if n := len(mockRecords(t, e.srv, "chat/messages", "")); n != 1 {
		t.Fatalf("digests = %d, want 1", n)
	}
}

// newTestAppOver is a kernel with a fresh data directory over an existing
// mock server.
func newTestAppOver(t *testing.T, mocksURL string, roster *fakeRoster, clock *testClock, sleep func(time.Duration)) *App {
	t.Helper()
	a, _ := newTestApp(t, func(c *Config) {
		c.MocksURL = mocksURL
		c.HRISSource = roster
		c.Now = clock.Now
		c.Sleep = sleep
	})
	return a
}

// C6: a date of birth missing or invalid is not guessed: the person is
// skipped and reported, by associate ID, in the run and in the day's
// report; their work anniversary still goes out.
func TestC6DOBMissingSkippedAndReported(t *testing.T) {
	noDOB := person(t, "90120", "Xia Nodate", "", "2020-12-16")
	noDOB2 := person(t, "90121", "Yash Nodate", "", "2019-03-03")
	gone := person(t, "90122", "Zed Gone", "", "2018-12-16")
	gone.Status = "Inactive"
	e := newMilestoneApp(t, newFakeRoster(noDOB, noDOB2, gone), "2026-12-16", "09:30").withMailboxes(t)
	run, err := e.a.RunMilestones("dev")
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(run.Reported) != "[{90120 date of birth missing or invalid in the HRIS: no birthday greeting} {90121 date of birth missing or invalid in the HRIS: no birthday greeting}]" {
		t.Fatalf("reported = %v", run.Reported)
	}
	if fmt.Sprint(run.Sent) != "[MS-90120-work_anniversary-2026]" {
		t.Fatalf("sent = %v", run.Sent)
	}
	rep := e.a.MilestoneReport("2026-12-16")
	if len(rep.Reported) != 2 || len(rep.Sent) != 1 || rep.Sent[0].CaseID != "MS-90120-work_anniversary-2026" || rep.Digest == "" {
		t.Fatalf("report = %+v", rep)
	}
}

// 5.6: the skipped list names each milestone not sent and why.
func TestMilestoneReportListsSkipped(t *testing.T) {
	ok := person(t, "90130", "Amit Fine", "1990-12-16", "")
	off := person(t, "90131", "Bina Off", "1990-12-16", "")
	e := newMilestoneApp(t, newFakeRoster(ok, off), "2026-12-16", "09:30")
	e.mailbox(t, ok.WorkEmail, true)
	if _, err := e.a.RunMilestones("dev"); err != nil {
		t.Fatal(err)
	}
	rep := e.a.MilestoneReport("2026-12-16")
	if len(rep.Skipped) != 1 || rep.Skipped[0].CaseID != "MS-90131-birthday-2026" || !strings.Contains(rep.Skipped[0].Reason, "mailbox") {
		t.Fatalf("skipped = %+v", rep.Skipped)
	}
	for _, r := range e.a.Receipts(0, "") {
		// Timestamps and hex digests can hold any digits: only what a
		// receipt says is checked.
		r.TS, r.Hash, r.PrevHash = time.Time{}, "", ""
		data := map[string]any{}
		for k, v := range r.Data {
			if !strings.HasSuffix(k, "_key") && !strings.HasSuffix(k, "_hash") {
				data[k] = v
			}
		}
		r.Data = data
		b, _ := json.Marshal(r)
		// Timestamps inside the data (a case's opened_at) are masked too.
		b = rfc3339.ReplaceAll(b, []byte("TS"))
		if strings.Contains(string(b), "1990") || strings.Contains(string(b), ok.WorkEmail) {
			t.Fatalf("receipt %d (%s) carries a birth year or an address: %s", r.Seq, r.Action, b)
		}
	}
}

var rfc3339 = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)

// C9: pacing a long day's mails holds neither the engine tick (every other
// journey's timers and reconcilers) nor the person who pressed "run": the
// manual run starts in the background, a second press while it runs is
// refused, and the paced mails all go out once.
func TestC9PacedRunOffTheTickAndTheRequest(t *testing.T) {
	var ps []hris.Associate
	for i := 0; i < 3; i++ {
		ps = append(ps, person(t, fmt.Sprintf("9014%d", i), fmt.Sprintf("Paced %c", 'A'+i), "1990-12-16", ""))
	}
	e := newMilestoneApp(t, newFakeRoster(ps...), "2026-12-16", "09:30").withMailboxes(t)
	gate := make(chan struct{})
	e.a.cfg.Sleep = func(time.Duration) { <-gate }
	returned := func(f func()) bool {
		done := make(chan struct{})
		go func() { f(); close(done) }()
		select {
		case <-done:
			return true
		case <-time.After(3 * time.Second):
			return false
		}
	}
	if !returned(e.a.Tick) {
		close(gate)
		t.Fatal("the engine tick waited on the paced milestone mails")
	}
	var startErr error
	if !returned(func() { startErr = e.a.StartMilestoneRun("dev") }) {
		close(gate)
		t.Fatal("the manual run held its caller while mails were paced")
	}
	if startErr != nil {
		close(gate)
		t.Fatal(startErr)
	}
	if err := e.a.StartMilestoneRun("dev"); err == nil || !strings.Contains(err.Error(), "in progress") {
		close(gate)
		t.Fatalf("second start while running = %v, want refused (in progress)", err)
	}
	if err := e.a.StartMilestoneRun("aud"); err == nil {
		close(gate)
		t.Fatal("the auditor started a milestone run")
	}
	close(gate)
	waitFor(t, "the run completed", func() bool { return len(receiptsOfAction(e.a, "milestone.run.completed")) == 1 })
	if n := len(mockRecords(t, e.srv, "mail/messages", "")); n != 3 {
		t.Fatalf("mails = %d, want 3", n)
	}
}

// A deferred run (the HRIS could not be read for one person) is retried
// with a doubling backoff from one minute, capped at one hour: one
// attempt per window, not one per scheduler tick. A restart keeps the
// backoff, and once the person can be read the day completes.
func TestDeferredRunBacksOff(t *testing.T) {
	roster := newFakeRoster(person(t, "90081", "Tara Retry", "1990-12-16", ""))
	e := newMilestoneApp(t, roster, "2026-12-16", "09:00").withMailboxes(t)
	failing := &flakyRoster{fakeRoster: roster, fail: map[string]bool{"90081": true}}
	e.a.hrisSrc = failing
	at := func(hhmmss string) {
		t.Helper()
		ts, err := time.ParseInLocation("2006-01-02 15:04:05", "2026-12-16 "+hhmmss, istZone)
		if err != nil {
			t.Fatal(err)
		}
		e.clock.Set(ts)
	}
	runs := func() int { return len(receiptsOfAction(e.a, "milestone.run.started")) }
	want := func(n int, when string) {
		t.Helper()
		if got := runs(); got != n {
			t.Fatalf("%s: runs = %d, want %d", when, got, n)
		}
	}
	at("09:00:00")
	e.a.milestoneTick()
	want(1, "09:00")
	for _, s := range []string{"09:00:15", "09:00:30", "09:00:59"} {
		at(s)
		e.a.milestoneTick()
	}
	want(1, "inside the first minute")
	at("09:01:00")
	e.a.milestoneTick()
	e.a.milestoneTick()
	want(2, "09:01")
	at("09:02:59")
	e.a.milestoneTick()
	want(2, "inside the two-minute window")
	at("09:03:00")
	e.a.milestoneTick()
	want(3, "09:03")
	// Doubling: 4, 8, 16, 32 minutes, then capped at 60.
	for _, s := range []string{"09:07:00", "09:15:00", "09:31:00", "10:03:00", "11:03:00"} {
		at(s)
		e.a.milestoneTick()
	}
	want(8, "after the doubling windows")
	at("12:02:59")
	e.a.milestoneTick()
	want(8, "inside the capped hour")
	failing.fail = nil
	at("12:03:00")
	e.a.milestoneTick()
	e.a.milestoneTick()
	if n := len(receiptsOfAction(e.a, "milestone.run.completed")); n != 1 {
		t.Fatalf("completed runs = %d, want 1", n)
	}
	want(9, "after the person could be read")
}

// The backoff is rebuilt from receipts: a restart inside the window does
// not run again.
func TestDeferredBackoffSurvivesRestart(t *testing.T) {
	roster := newFakeRoster(person(t, "90082", "Uma Retry", "1990-12-16", ""))
	e := newMilestoneApp(t, roster, "2026-12-16", "09:00").withMailboxes(t)
	failing := &flakyRoster{fakeRoster: roster, fail: map[string]bool{"90082": true}}
	e.a.hrisSrc = failing
	e.a.milestoneTick()
	_ = e.a.Close()
	b := newFakeApp(t, e.a.adapters, e.dir)
	b.cfg.Now, b.roster, b.hrisSrc = e.clock.Now, roster, failing
	e.clock.Set(e.clock.Now().Add(30 * time.Second))
	b.milestoneTick()
	if n := len(receiptsOfAction(b, "milestone.run.started")); n != 1 {
		t.Fatalf("after restart inside the window: runs = %d, want 1", n)
	}
	e.clock.Set(e.clock.Now().Add(30 * time.Second))
	b.milestoneTick()
	if n := len(receiptsOfAction(b, "milestone.run.started")); n != 2 {
		t.Fatalf("after the window: runs = %d, want 2", n)
	}
}
