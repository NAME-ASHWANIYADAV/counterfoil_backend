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
	Format       string      `json:"format"`
	RunAt        string      `json:"run_at"`         // daily scan, IST, hh:mm
	CatchUpUntil string      `json:"catch_up_until"` // a missed scan still runs until then, IST, hh:mm
	Events       []EventRule `json:"events"`

	runAt, until int // minutes after midnight, IST
}

// EventRule is one kind of milestone.
type EventRule struct {
	Type string `json:"type"` // birthday | work_anniversary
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
	seen := map[string]bool{}
	for _, e := range r.Events {
		switch e.Type {
		case "birthday", "work_anniversary":
		default:
			return nil, fmt.Errorf("milestones %s: unknown event type %q (want birthday or work_anniversary)", path, e.Type)
		}
		if seen[e.Type] {
			return nil, fmt.Errorf("milestones %s: event %s is listed twice", path, e.Type)
		}
		seen[e.Type] = true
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
	ix := msIndex{"dob": {}, "doj": {}}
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
	}
	for _, m := range ix {
		for md := range m {
			sort.Slice(m[md], func(i, j int) bool { return m[md][i].ID < m[md][j].ID })
		}
	}
	return ix
}

// on lists the associates whose source date falls on day's month and day.
func (ix msIndex) on(source string, day time.Time) []hris.Associate {
	return ix[source][day.Format("01-02")]
}

// msEvent is one milestone due on a day.
type msEvent struct {
	CaseID      string // MS-<AssociateID>-<event>-<year>
	AssociateID string
	Event       string
	Year        int
	Years       int // completed service years (work anniversary)
}

func milestoneCaseID(assocID, event string, year int) string {
	return fmt.Sprintf("MS-%s-%s-%d", assocID, event, year)
}

// eventsOn computes the milestones that fall on day, in rule order and
// then by associate ID.
func (r *MilestoneRules) eventsOn(ix msIndex, day time.Time) []msEvent {
	var out []msEvent
	for _, rule := range r.Events {
		switch rule.Type {
		case "birthday":
			for _, as := range ix.on("dob", day) {
				if as.DOB.Year() >= day.Year() {
					continue
				}
				out = append(out, msEvent{CaseID: milestoneCaseID(as.ID, rule.Type, day.Year()),
					AssociateID: as.ID, Event: rule.Type, Year: day.Year()})
			}
		case "work_anniversary":
			for _, as := range ix.on("doj", day) {
				years := day.Year() - as.DOJ.Year()
				if years < 1 {
					continue
				}
				out = append(out, msEvent{CaseID: milestoneCaseID(as.ID, rule.Type, day.Year()),
					AssociateID: as.ID, Event: rule.Type, Year: day.Year(), Years: years})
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
