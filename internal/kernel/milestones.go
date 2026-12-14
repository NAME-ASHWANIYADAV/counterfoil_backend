package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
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
	ServiceYearsFrom string `json:"service_years_from"`
	// EligibleContractTypes lists the contract types greeted; empty means
	// every type.
	EligibleContractTypes []string `json:"eligible_contract_types"`
	// OnNotice is "send" (the default: still an employee, C12) or "skip".
	OnNotice string `json:"on_notice"`
	// MailOn is "every_day" (the default: mail on the day itself, weekend
	// included, C8) or "working_days" (a non-working day's mail waits for
	// the next working day).
	MailOn        string      `json:"mail_on"`
	MailPerMinute int         `json:"mail_per_minute"` // pace of the personal mails (C9); default 60
	DigestChannel string      `json:"digest_channel"`  // where the day's one digest is posted
	Events        []EventRule `json:"events"`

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
	return parseMilestoneRules(b, path)
}

func parseMilestoneRules(b []byte, path string) (*MilestoneRules, error) {
	var r MilestoneRules
	var err error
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
	switch r.OnNotice {
	case "":
		r.OnNotice = "send"
	case "send", "skip":
	default:
		return nil, fmt.Errorf("milestones %s: on_notice %q: want send or skip", path, r.OnNotice)
	}
	switch r.MailOn {
	case "":
		r.MailOn = "every_day"
	case "every_day", "working_days":
	default:
		return nil, fmt.Errorf("milestones %s: mail_on %q: want every_day or working_days", path, r.MailOn)
	}
	if r.MailPerMinute <= 0 {
		r.MailPerMinute = 60
	}
	if r.DigestChannel == "" {
		r.DigestChannel = "celebrations"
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
	Templates                  map[string]int // greeting versions fixed by the day's first run (C11)
	Deferrals                  int            // runs that ended deferred
	DeferredAt                 time.Time      // when the last of them ended (the app's clock)
}

// Backoff between scheduled runs of a day whose last run was deferred: it
// doubles from msBackoffFirst and stops growing at msBackoffMax, so a
// person the HRIS cannot read costs one attempt per window, not one per
// scheduler tick.
const (
	msBackoffFirst = time.Minute
	msBackoffMax   = time.Hour
)

// msBackoff is the wait after the n-th deferred run (n >= 1).
func msBackoff(n int) time.Duration {
	w := msBackoffFirst
	for i := 1; i < n && w < msBackoffMax; i++ {
		w *= 2
	}
	return min(w, msBackoffMax)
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

// MilestoneRun is what one run did. It carries milestone ids and reasons,
// never a date of birth or an age.
type MilestoneRun struct {
	Date     string           `json:"date"`
	Due      []string         `json:"due"`      // MS ids due on the day
	Already  []string         `json:"already"`  // handled by an earlier run
	Eligible []string         `json:"eligible"` // passed the send-time checks
	Skipped  []MilestoneSkip  `json:"skipped"`
	Deferred []string         `json:"deferred"` // could not be checked now; the next run tries again
	Versions map[string]int   `json:"template_versions"`
	Sent     []string         `json:"sent"`     // mail cases whose greeting was read back
	InDoubt  []string         `json:"in_doubt"` // mail cases whose outcome a person must establish
	Digest   string           `json:"digest"`   // the day's digest case, when there is one
	Reported []MilestoneIssue `json:"reported"` // data that cannot give a milestone (C6)

	mails int // mails sent this run (pacing)
}

// MilestoneIssue is a record that cannot give a milestone: the associate
// ID and the problem, never the value.
type MilestoneIssue struct {
	AssociateID string `json:"associate_id"`
	Problem     string `json:"problem"`
}

// MilestoneSkip is one milestone not sent, and why.
type MilestoneSkip struct {
	CaseID string `json:"case_id"`
	Reason string `json:"reason"`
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

// Today is the demo date every rule treats as today (yyyy-mm-dd).
func (a *App) Today() string { return fdate(a.today()) }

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

// StartMilestoneRun is RunMilestones for a person at a screen: the checks
// answer at once, and the run itself, whose mails are paced (C9), goes on
// in the background. A second start while one runs is refused.
func (a *App) StartMilestoneRun(userID string) error {
	u, ok := a.User(userID)
	if !ok || (u.Role != "hrops" && u.Role != "hradmin") {
		return fmt.Errorf("REFUSED: only HR Ops or HR Admin may run the milestone scan")
	}
	if _, err := a.msPrecheck(); err != nil {
		return err
	}
	if !a.msMu.TryLock() {
		return fmt.Errorf("REFUSED: a milestone run is already in progress; its report fills in as it goes")
	}
	go func() {
		defer a.msMu.Unlock()
		_, _ = a.runMilestonesLocked(userID, "manual")
	}()
	return nil
}

// msPrecheck is what refuses a run before it starts: no rules, the package
// inactive, the day closed, or its catch-up window over.
func (a *App) msPrecheck() (string, error) {
	if a.msRules() == nil {
		return "", fmt.Errorf("no milestone rules (rules/milestones.json)")
	}
	if p, ok := a.PackageByName("milestones"); !ok || !p.Active {
		return "", fmt.Errorf("the milestones package is not active")
	}
	day, minute := a.msClock()
	d := fdate(day)
	if st := a.msDayState(d); st.Closed {
		return d, fmt.Errorf("REFUSED: the milestone run for %s is closed (catch-up ended at %s IST)", d, a.msRules().CatchUpUntil)
	}
	if minute > a.msRules().until {
		return d, fmt.Errorf("REFUSED: the catch-up window for %s ended at %s IST", d, a.msRules().CatchUpUntil)
	}
	return d, nil
}

func (a *App) runMilestones(actor, trigger string) (MilestoneRun, error) {
	a.msMu.Lock()
	defer a.msMu.Unlock()
	return a.runMilestonesLocked(actor, trigger)
}

// runMilestonesLocked is one run. Called with a.msMu held.
func (a *App) runMilestonesLocked(actor, trigger string) (MilestoneRun, error) {
	if d, err := a.msPrecheck(); err != nil {
		return MilestoneRun{Date: d}, err
	}
	day, _ := a.msClock()
	d := fdate(day)
	if trigger == "scheduled" && a.msDayState(d).Completed {
		return MilestoneRun{Date: d}, nil // a manual run finished the day while the scheduler waited
	}
	roster, err := a.fetchRoster()
	if err != nil {
		return MilestoneRun{Date: d}, fmt.Errorf("the HRIS roster could not be read: %w", err)
	}
	ix := newMSIndex(roster)
	run := MilestoneRun{Date: d}
	// C11: the greeting versions active when the day's first run started
	// are used all day, by every later run of that day.
	run.Versions = a.msDayState(d).Templates
	if run.Versions == nil {
		run.Versions = a.activeTemplateVersions()
	}
	if err := a.emit(core.Receipt{Action: "milestone.run.started", ActorType: actorType(actor), ActorID: actorID(actor),
		Data: map[string]any{"date": d, "trigger": trigger, "roster": len(roster), "template_versions": run.Versions}}); err != nil {
		return run, err
	}
	run.Reported = a.msRules().missingDates(roster)
	evs := a.dueOn(ix, day)
	run.Due = eventIDs(evs)
	for _, g := range a.groupEvents(evs, &run) {
		a.sendGroup(d, g, &run)
	}
	names := map[string]string{}
	for _, as := range roster {
		names[as.ID] = as.Name
	}
	a.postDigest(day, names, &run)
	done := map[string]any{"date": d, "due": len(run.Due), "already": len(run.Already),
		"eligible": len(run.Eligible), "sent": run.Sent, "in_doubt": run.InDoubt, "digest": run.Digest,
		"skipped": len(run.Skipped), "deferred": run.Deferred, "reported": run.Reported}
	action := "milestone.run.completed"
	if len(run.Deferred) > 0 {
		action = "milestone.run.deferred"
		done["at"] = a.now().UTC().Format(time.RFC3339Nano)
	}
	err = a.emit(core.Receipt{Action: action, ActorType: actorType(actor), ActorID: actorID(actor), Data: done})
	return run, err
}

// missingDates reports the Active people whose date for an event is
// missing or invalid (C6): nothing is guessed, the person is skipped for
// that event and listed by associate ID.
func (r *MilestoneRules) missingDates(roster []hris.Associate) []MilestoneIssue {
	types := map[string]bool{}
	for _, e := range r.Events {
		types[e.Type] = true
	}
	var out []MilestoneIssue
	for _, as := range roster {
		if as.Status != "Active" {
			continue
		}
		if types["birthday"] && as.DOB.IsZero() {
			out = append(out, MilestoneIssue{as.ID, "date of birth missing or invalid in the HRIS: no birthday greeting"})
		}
		if types["work_anniversary"] && as.DOJ.IsZero() {
			out = append(out, MilestoneIssue{as.ID, "date of joining missing or invalid in the HRIS: no work anniversary"})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AssociateID < out[j].AssociateID })
	return out
}

// msGroup is the milestones one person has on a run, for one audience.
type msGroup struct {
	AssociateID, Audience string
	Events                []msEvent
}

// groupEvents drops the milestones an earlier run handled and groups the
// rest by person and audience, in first-seen order.
func (a *App) groupEvents(evs []msEvent, run *MilestoneRun) []*msGroup {
	var out []*msGroup
	by := map[string]*msGroup{}
	for _, ev := range evs {
		if a.msHandled(ev.CaseID) {
			run.Already = append(run.Already, ev.CaseID)
			continue
		}
		k := ev.AssociateID + "|" + ev.Audience
		g := by[k]
		if g == nil {
			g = &msGroup{AssociateID: ev.AssociateID, Audience: ev.Audience}
			by[k] = g
			out = append(out, g)
		}
		g.Events = append(g.Events, ev)
	}
	return out
}

func (a *App) msHandled(caseID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.msKeys[caseID] != ""
}

// sendGroup checks one person's milestones at send time: the HRIS record
// read again (status, exit, notice, contract type), the opt-outs, and the
// recipient's mailbox. A check that cannot be made now defers the group.
func (a *App) sendGroup(d string, g *msGroup, run *MilestoneRun) {
	ids := eventIDs(g.Events)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	as, err := a.hrisSrc.Get(ctx, g.AssociateID)
	cancel()
	if err != nil {
		run.Deferred = append(run.Deferred, ids...)
		return
	}
	if why := a.msRules().ineligible(as, a.today()); why != "" {
		a.skipMilestones(d, g.AssociateID, ids, why, run)
		return
	}
	var keep []msEvent
	for _, ev := range g.Events {
		if a.optedOut(g.AssociateID, ev.Type) {
			a.skipMilestones(d, g.AssociateID, []string{ev.CaseID}, "opted out of "+strings.ReplaceAll(ev.Type, "_", " ")+" greetings", run)
			continue
		}
		keep = append(keep, ev)
	}
	if len(keep) == 0 {
		return
	}
	ids = eventIDs(keep)
	to := as
	if mailed(keep) {
		if g.Audience == "manager" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			to, err = a.hrisSrc.Get(ctx, as.L1ManagerID)
			cancel()
			if err != nil {
				run.Deferred = append(run.Deferred, ids...)
				return
			}
			if to.Status != "Active" {
				a.skipMilestones(d, g.AssociateID, ids, "the L1 manager is not active in the HRIS", run)
				return
			}
		}
		switch ok, why, err := a.mailboxReady(to.WorkEmail); {
		case err != nil:
			run.Deferred = append(run.Deferred, ids...)
			return
		case !ok:
			a.skipMilestones(d, g.AssociateID, ids, why, run)
			return
		}
	}
	run.Eligible = append(run.Eligible, ids...)
	a.deliver(d, as, to, keep, run)
}

// dueOn is what a day's run handles: the day's own milestones, or, when
// mail waits for working days, every day's since the last working day.
func (a *App) dueOn(ix msIndex, day time.Time) []msEvent {
	if a.msRules().MailOn == "every_day" {
		return a.msRules().eventsOn(ix, day)
	}
	if ok, _ := a.cal().IsWorkingDay(day); !ok {
		return nil
	}
	var out []msEvent
	for x := a.cal().SubWorkingDays(day, 1).AddDate(0, 0, 1); !x.After(day); x = x.AddDate(0, 0, 1) {
		out = append(out, a.msRules().eventsOn(ix, x)...)
	}
	return out
}

// mailed reports whether any of the milestones goes out by mail.
func mailed(evs []msEvent) bool {
	for _, ev := range evs {
		for _, ch := range ev.Channels {
			if ch == "mail" {
				return true
			}
		}
	}
	return false
}

// ineligible is why a person is not greeted today, or "".
func (r *MilestoneRules) ineligible(as hris.Associate, today time.Time) string {
	switch {
	case as.IsTerminated:
		return "terminated in the HRIS"
	case !as.DateOfExit.IsZero() && as.DateOfExit.Before(today):
		return "separated: the date of exit has passed"
	case as.Status != "Active":
		return fmt.Sprintf("not active in the HRIS (%s)", as.Status)
	case as.IsOnNotice && r.OnNotice == "skip":
		return "on notice, and the rules greet no one on notice (rules/milestones.json)"
	case len(r.EligibleContractTypes) > 0 && !inFold(r.EligibleContractTypes, as.ContractType):
		return fmt.Sprintf("contract type %q is not eligible (rules/milestones.json)", as.ContractType)
	}
	return ""
}

// mailboxReady checks the directory's own record (accountEnabled) before
// anything is sent.
func (a *App) mailboxReady(email string) (bool, string, error) {
	if email == "" {
		return false, "no work email in the HRIS", nil
	}
	rec, found, err := a.LiveDirectoryLookup(email)
	switch {
	case err != nil:
		return false, "", err
	case !found:
		return false, "no mailbox in the directory yet", nil
	case rec["enabled"] == false || (str(rec, "status") != "active" && str(rec, "status") != "enabled"):
		return false, "the mailbox is disabled in the directory", nil
	}
	return true, "", nil
}

// skipMilestones receipts milestones that are not sent, and why.
func (a *App) skipMilestones(d, assocID string, ids []string, why string, run *MilestoneRun) {
	if err := a.emit(core.Receipt{Action: "milestone.skipped", ActorType: "agent", ActorID: "milestones",
		Data: map[string]any{"date": d, "associate_id": assocID, "case_ids": ids, "reason": why}}); err != nil {
		run.Deferred = append(run.Deferred, ids...)
		return
	}
	for _, id := range ids {
		run.Skipped = append(run.Skipped, MilestoneSkip{CaseID: id, Reason: why})
	}
}

func (a *App) optedOut(assocID, eventType string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.msOptOut[assocID+"|"+eventType]
}

// SetMilestoneOptOut records a person's preference for one event type
// (C3): HR Ops on the employee's request, or the employee themself.
func (a *App) SetMilestoneOptOut(userID, assocID, eventType string, optOut bool) error {
	u, ok := a.User(userID)
	if !ok || (u.Role != "hrops" && !(u.Role == "leaver" && u.EmpID == assocID)) {
		return fmt.Errorf("REFUSED: only HR Ops or the employee may set a milestone preference")
	}
	if eventType != "birthday" && eventType != "work_anniversary" {
		return fmt.Errorf("unknown event type %q", eventType)
	}
	return a.emit(core.Receipt{Action: "milestone.optout.set", ActorType: "human", ActorID: userID,
		Data: map[string]any{"associate_id": assocID, "event": eventType, "opt_out": optOut}})
}

// milestoneScheduler runs milestoneTick on its own loop, so a long day's
// paced mails (C9) never hold the engine tick.
func (a *App) milestoneScheduler() {
	if a.msRules() == nil || a.roster == nil {
		return
	}
	t := time.NewTicker(15 * time.Second)
	for range t.C {
		a.milestoneTick()
	}
}

// milestoneTick is the scheduler: it closes the days whose window has
// passed, then runs today's scan once it is due and not yet done.
func (a *App) milestoneTick() {
	if a.msRules() == nil || a.roster == nil {
		return
	}
	day, minute := a.msClock()
	a.closeMissedDays(day, minute)
	st := a.msDayState(fdate(day))
	if st.Completed || st.Closed || minute < a.msRules().runAt || minute > a.msRules().until {
		return
	}
	if st.Deferrals > 0 && a.now().Before(st.DeferredAt.Add(msBackoff(st.Deferrals))) {
		return // the last run was deferred; wait out its backoff window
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
		if x.Equal(day) && minute <= a.msRules().until {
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
		var notSent []string
		for _, id := range eventIDs(a.dueOn(ix, x)) {
			if !a.msHandled(id) {
				notSent = append(notSent, id)
			}
		}
		_ = a.emit(core.Receipt{Action: "milestone.day.closed", ActorType: "system", ActorID: "scheduler",
			Data: map[string]any{"date": fdate(x), "not_sent": notSent,
				"reason": fmt.Sprintf("the run for %s did not complete by %s IST; its milestones are skipped", fdate(x), a.msRules().CatchUpUntil)}})
	}
}

// applyMilestone folds a milestone receipt into state. Called with a.mu held.
func (a *App) applyMilestone(r core.Receipt) {
	switch r.Action {
	case "milestone.optout.set":
		a.msOptOut[str(r.Data, "associate_id")+"|"+str(r.Data, "event")] = r.Data["opt_out"] == true
		return
	case "milestone.template.published":
		if t, ok := asJSON[MilestoneTemplate](r.Data["template"]); ok {
			a.msTemplates[t.Key] = append(a.msTemplates[t.Key], t)
		}
		return
	case "milestone.noted":
		a.noteMilestones(str(r.Data, "associate_id"), str(r.Data, "date"), r.Data["events"], r.Data["digest_ids"], "noted")
		return
	case "milestone.skipped":
		ids, _ := r.Data["case_ids"].([]any)
		for _, x := range ids {
			if id, ok := x.(string); ok {
				a.msKeys[id] = "skipped"
			}
		}
		ss, _ := r.Data["case_ids"].([]string)
		for _, id := range ss {
			a.msKeys[id] = "skipped"
		}
	}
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
		if v, ok := asJSON[map[string]int](r.Data["template_versions"]); ok && st.Templates == nil {
			st.Templates = v
		}
	case "milestone.run.completed":
		st.Completed = true
	case "milestone.run.deferred":
		st.Deferrals++
		if t, err := time.Parse(time.RFC3339Nano, str(r.Data, "at")); err == nil {
			st.DeferredAt = t
		}
	case "milestone.day.closed":
		st.Closed = true
	}
}
