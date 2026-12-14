package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// Journey C: milestones. A daily scan over Active employees finds the
// birthdays and work anniversaries that fall on the day, through a
// month-day index built from the HRIS roster. A run is receipted when it
// starts and when it completes; a day whose run did not complete by the
// catch-up time is closed with a receipt that names what was not sent.
// Receipts carry associate IDs and event types, never a date of birth or
// an age.

// MilestoneRules is rules/milestones.json.
type MilestoneRules struct {
	Format       string `json:"format"`
	RunAt        string `json:"run_at"`         // daily scan, IST, hh:mm
	CatchUpUntil string `json:"catch_up_until"` // a missed scan still runs until then, IST, hh:mm
	// Feb29 is where a 29 February date falls in a common year (C4):
	// "feb28" (the default) or "mar1".
	Feb29 string `json:"feb29_in_common_years"`
	// ServiceYearsFrom is the date service years count from (C5): "doj"
	// (Date Of Joining, the default) or "group_doj" (TBO Group Date of
	// Joining, the Date Of Joining when that is blank).
	ServiceYearsFrom string      `json:"service_years_from"`
	Events           []EventRule `json:"events"`

	runAt, until int // minutes after midnight, IST
}

// EventRule is one kind of milestone: what it is, when it is sent
// relative to the day itself, to whom, and on which channels.
type EventRule struct {
	Type           string   `json:"type"`                      // birthday | work_anniversary
	OffsetDays     int      `json:"offset_days,omitempty"`     // sent this many days after the day (negative: before)
	Audience       string   `json:"audience,omitempty"`        // employee (default) | manager (the L1 manager)
	Channels       []string `json:"channels,omitempty"`        // mail and/or digest; default both
	MilestoneYears []int    `json:"milestone_years,omitempty"` // service years marked as milestones (work anniversary)
}

// Key names the rule in a milestone's id: the type, with the audience
// when it is not the employee.
func (e EventRule) Key() string {
	if e.Audience == "employee" {
		return e.Type
	}
	return e.Type + "." + e.Audience
}

// LoadMilestoneRules reads and checks rules/milestones.json.
func LoadMilestoneRules(path string) (*MilestoneRules, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var r MilestoneRules
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, fmt.Errorf("milestones %s: %w", path, err)
	}
	if r.Format != "counterfoil.milestones/v1" {
		return nil, fmt.Errorf("milestones %s: format must be counterfoil.milestones/v1", path)
	}
	if r.runAt, err = clockMinutes(r.RunAt, "09:00"); err != nil {
		return nil, fmt.Errorf("milestones %s: run_at: %w", path, err)
	}
	if r.until, err = clockMinutes(r.CatchUpUntil, "23:59"); err != nil {
		return nil, fmt.Errorf("milestones %s: catch_up_until: %w", path, err)
	}
	if r.until < r.runAt {
		return nil, fmt.Errorf("milestones %s: catch_up_until %s is before run_at %s", path, r.CatchUpUntil, r.RunAt)
	}
	switch r.Feb29 {
	case "":
		r.Feb29 = "feb28"
	case "feb28", "mar1":
	default:
		return nil, fmt.Errorf("milestones %s: feb29_in_common_years %q: want feb28 or mar1", path, r.Feb29)
	}
	switch r.ServiceYearsFrom {
	case "":
		r.ServiceYearsFrom = "doj"
	case "doj", "group_doj":
	default:
		return nil, fmt.Errorf("milestones %s: service_years_from %q: want doj or group_doj", path, r.ServiceYearsFrom)
	}
	seen := map[string]bool{}
	for i := range r.Events {
		e := &r.Events[i]
		switch e.Type {
		case "birthday", "work_anniversary":
		default:
			return nil, fmt.Errorf("milestones %s: unknown event type %q (want birthday or work_anniversary)", path, e.Type)
		}
		switch e.Audience {
		case "":
			e.Audience = "employee"
		case "employee", "manager":
		default:
			return nil, fmt.Errorf("milestones %s: event %s: audience %q: want employee or manager", path, e.Type, e.Audience)
		}
		if len(e.Channels) == 0 {
			e.Channels = []string{"mail", "digest"}
		}
		for _, ch := range e.Channels {
			if ch != "mail" && ch != "digest" {
				return nil, fmt.Errorf("milestones %s: event %s: channel %q: want mail or digest", path, e.Type, ch)
			}
		}
		if seen[e.Key()] {
			return nil, fmt.Errorf("milestones %s: event %s is listed twice", path, e.Key())
		}
		seen[e.Key()] = true
	}
	return &r, nil
}

func clockMinutes(v, def string) (int, error) {
	if v == "" {
		v = def
	}
	t, err := time.Parse("15:04", v)
	if err != nil {
		return 0, fmt.Errorf("%q: want hh:mm", v)
	}
	return t.Hour()*60 + t.Minute(), nil
}

// HRISRoster lists associate records changed after since; the zero time
// lists them all (hris.Client satisfies it).
type HRISRoster interface {
	Delta(ctx context.Context, since time.Time) ([]hris.Associate, error)
}

var istZone = time.FixedZone("IST", 5*3600+1800)

// msClock is the milestone clock: the demo date, and the time of day in
// IST from the app's clock.
func (a *App) msClock() (time.Time, int) {
	now := a.now().In(istZone)
	return a.today(), now.Hour()*60 + now.Minute()
}

// msDay is one day's run state, rebuilt from receipts.
type msDay struct {
	Started, Completed, Closed bool
}

// ---------------------------------------------------------------- index

// msIndex is the month-day index: for each source date (dob, doj), the
// Active associates by "mm-dd".
type msIndex map[string]map[string][]hris.Associate

func newMSIndex(roster []hris.Associate) msIndex {
	ix := msIndex{"dob": {}, "doj": {}, "group_doj": {}}
	for _, as := range roster {
		if as.Status != "Active" {
			continue
		}
		if !as.DOB.IsZero() {
			md := as.DOB.Format("01-02")
			ix["dob"][md] = append(ix["dob"][md], as)
		}
		if !as.DOJ.IsZero() {
			md := as.DOJ.Format("01-02")
			ix["doj"][md] = append(ix["doj"][md], as)
		}
		if g := groupDOJ(as); !g.IsZero() {
			md := g.Format("01-02")
			ix["group_doj"][md] = append(ix["group_doj"][md], as)
		}
	}
	for _, m := range ix {
		for md := range m {
			sort.Slice(m[md], func(i, j int) bool { return m[md][i].ID < m[md][j].ID })
		}
	}
	return ix
}

// groupDOJ is the TBO Group date of joining, or the Date Of Joining when
// it is blank.
func groupDOJ(as hris.Associate) time.Time {
	if !as.GroupDOJ.IsZero() {
		return as.GroupDOJ
	}
	return as.DOJ
}

// on lists the associates whose source date falls on day's month and day.
// In a common year a 29 February date falls on the day feb29 names.
func (ix msIndex) on(source string, day time.Time, feb29 string) []hris.Associate {
	out := ix[source][day.Format("01-02")]
	if leap(day.Year()) {
		return out
	}
	if md := day.Format("01-02"); (feb29 == "feb28" && md == "02-28") || (feb29 == "mar1" && md == "03-01") {
		out = append(append([]hris.Associate(nil), out...), ix[source]["02-29"]...)
	}
	return out
}

func leap(y int) bool { return y%4 == 0 && (y%100 != 0 || y%400 == 0) }

// msEvent is one milestone due on a day.
type msEvent struct {
	CaseID      string // MS-<AssociateID>-<event key>-<year>
	AssociateID string
	Key, Type   string
	Audience    string
	Channels    []string
	Year        int       // the year of the day itself
	Day         time.Time // the day itself (the send day less the offset)
	Years       int       // completed service years (work anniversary)
	Milestone   bool      // Years is one of the rule's milestone years
}

func milestoneCaseID(assocID, event string, year int) string {
	return fmt.Sprintf("MS-%s-%s-%d", assocID, event, year)
}

// eventsOn computes the milestones sent on day, in rule order and then by
// associate ID. A rule with an offset looks at the day the offset points
// back to.
func (r *MilestoneRules) eventsOn(ix msIndex, day time.Time) []msEvent {
	var out []msEvent
	for _, rule := range r.Events {
		on := day.AddDate(0, 0, -rule.OffsetDays)
		ev := func(as hris.Associate) msEvent {
			return msEvent{CaseID: milestoneCaseID(as.ID, rule.Key(), on.Year()), AssociateID: as.ID,
				Key: rule.Key(), Type: rule.Type, Audience: rule.Audience, Channels: rule.Channels,
				Year: on.Year(), Day: on}
		}
		switch rule.Type {
		case "birthday":
			for _, as := range ix.on("dob", on, r.Feb29) {
				if as.DOB.Year() < on.Year() {
					out = append(out, ev(as))
				}
			}
		case "work_anniversary":
			for _, as := range ix.on(r.ServiceYearsFrom, on, r.Feb29) {
				from := as.DOJ
				if r.ServiceYearsFrom == "group_doj" {
					from = groupDOJ(as)
				}
				years := on.Year() - from.Year()
				if years < 1 {
					continue
				}
				e := ev(as)
				e.Years = years
				for _, y := range rule.MilestoneYears {
					e.Milestone = e.Milestone || y == years
				}
				out = append(out, e)
			}
		}
	}
	return out
}

func eventIDs(evs []msEvent) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.CaseID
	}
	return out
}

// ---------------------------------------------------------------- runs

// MilestoneRun is what one run did.
type MilestoneRun struct {
	Date string   `json:"date"`
	Due  []string `json:"due"` // MS case ids due on the day
}

// fetchRoster reads the whole HRIS roster.
func (a *App) fetchRoster() ([]hris.Associate, error) {
	if a.roster == nil {
		return nil, fmt.Errorf("no HRIS roster is configured")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return a.roster.Delta(ctx, time.Time{})
}

func (a *App) msDayState(d string) msDay {
	a.mu.Lock()
	defer a.mu.Unlock()
	if s := a.msDays[d]; s != nil {
		return *s
	}
	return msDay{}
}

// RunMilestones runs today's milestone scan now, on a person's order
// (HR Ops or HR Admin). It refuses once the day's catch-up time has passed.
func (a *App) RunMilestones(userID string) (MilestoneRun, error) {
	u, ok := a.User(userID)
	if !ok || (u.Role != "hrops" && u.Role != "hradmin") {
		return MilestoneRun{}, fmt.Errorf("REFUSED: only HR Ops or HR Admin may run the milestone scan")
	}
	return a.runMilestones(userID, "manual")
}

func (a *App) runMilestones(actor, trigger string) (MilestoneRun, error) {
	if a.milestones == nil {
		return MilestoneRun{}, fmt.Errorf("no milestone rules (rules/milestones.json)")
	}
	a.msMu.Lock()
	defer a.msMu.Unlock()
	day, minute := a.msClock()
	d := fdate(day)
	if st := a.msDayState(d); st.Closed {
		return MilestoneRun{Date: d}, fmt.Errorf("REFUSED: the milestone run for %s is closed (catch-up ended at %s IST)", d, a.milestones.CatchUpUntil)
	}
	if minute > a.milestones.until {
		return MilestoneRun{Date: d}, fmt.Errorf("REFUSED: the catch-up window for %s ended at %s IST", d, a.milestones.CatchUpUntil)
	}
	roster, err := a.fetchRoster()
	if err != nil {
		return MilestoneRun{Date: d}, fmt.Errorf("the HRIS roster could not be read: %w", err)
	}
	ix := newMSIndex(roster)
	run := MilestoneRun{Date: d}
	if err := a.emit(core.Receipt{Action: "milestone.run.started", ActorType: actorType(actor), ActorID: actorID(actor),
		Data: map[string]any{"date": d, "trigger": trigger, "roster": len(roster)}}); err != nil {
		return run, err
	}
	evs := a.milestones.eventsOn(ix, day)
	run.Due = eventIDs(evs)
	err = a.emit(core.Receipt{Action: "milestone.run.completed", ActorType: actorType(actor), ActorID: actorID(actor),
		Data: map[string]any{"date": d, "due": run.Due}})
	return run, err
}

// milestoneTick is the scheduler: it closes the days whose window has
// passed, then runs today's scan once it is due and not yet done.
func (a *App) milestoneTick() {
	if a.milestones == nil || a.roster == nil {
		return
	}
	day, minute := a.msClock()
	a.closeMissedDays(day, minute)
	st := a.msDayState(fdate(day))
	if st.Completed || st.Closed || minute < a.milestones.runAt || minute > a.milestones.until {
		return
	}
	_, _ = a.runMilestones("system:scheduler", "scheduled")
}

// maxMissedDays bounds how far back a missed day is closed one by one.
const maxMissedDays = 31

// closeMissedDays closes, with a receipt, every day whose run did not
// complete within its window: an earlier day with no completed run, and
// today once the catch-up time has passed. A day before the first run on
// record is never closed: there was no schedule then.
func (a *App) closeMissedDays(day time.Time, minute int) {
	a.mu.Lock()
	first := ""
	for d := range a.msDays {
		if first == "" || d < first {
			first = d
		}
	}
	a.mu.Unlock()
	if first == "" {
		return
	}
	from, err := parseDate(first)
	if err != nil {
		return
	}
	if lim := day.AddDate(0, 0, -maxMissedDays); from.Before(lim) {
		from = lim
	}
	var roster []hris.Associate
	var ix msIndex
	for x := from; !x.After(day); x = x.AddDate(0, 0, 1) {
		if x.Equal(day) && minute <= a.milestones.until {
			break
		}
		st := a.msDayState(fdate(x))
		if st.Completed || st.Closed {
			continue
		}
		if ix == nil {
			var err error
			if roster, err = a.fetchRoster(); err != nil {
				return // try again on a later tick
			}
			ix = newMSIndex(roster)
		}
		notSent := eventIDs(a.milestones.eventsOn(ix, x))
		_ = a.emit(core.Receipt{Action: "milestone.day.closed", ActorType: "system", ActorID: "scheduler",
			Data: map[string]any{"date": fdate(x), "not_sent": notSent,
				"reason": fmt.Sprintf("the run for %s did not complete by %s IST; its milestones are skipped", fdate(x), a.milestones.CatchUpUntil)}})
	}
}

// applyMilestone folds a milestone receipt into state. Called with a.mu held.
func (a *App) applyMilestone(r core.Receipt) {
	d := str(r.Data, "date")
	if d == "" {
		return
	}
	st := a.msDays[d]
	if st == nil {
		st = &msDay{}
		a.msDays[d] = st
	}
	switch r.Action {
	case "milestone.run.started":
		st.Started = true
	case "milestone.run.completed":
		st.Completed = true
	case "milestone.day.closed":
		st.Closed = true
	}
}
