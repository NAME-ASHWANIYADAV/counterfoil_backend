package kernel

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
)

// msOutRecord is a rendered greeting or digest, filed before its case
// opens. It holds the names and the address, so it lives beside the
// receipts (milestones_out.jsonl), never in them.
type msOutRecord struct {
	CaseID   string `json:"case_id"`
	Name     string `json:"name,omitempty"`
	Email    string `json:"email,omitempty"`
	Subject  string `json:"subject,omitempty"`
	Body     string `json:"body,omitempty"`
	Versions string `json:"template_version,omitempty"`
	Channel  string `json:"channel,omitempty"`
	Date     string `json:"date,omitempty"`
	Text     string `json:"text,omitempty"`
}

func (a *App) msOutFor(caseID string) (msOutRecord, bool) {
	recs, _ := core.ReadAll[msOutRecord](a.msOut.Path())
	for i := len(recs) - 1; i >= 0; i-- {
		if recs[i].CaseID == caseID {
			return recs[i], true
		}
	}
	return msOutRecord{}, false
}

// milestoneArgs builds a milestone case's effect arguments from its filed
// greeting or digest.
func (a *App) milestoneArgs(c *core.Case, def StepDef) map[string]any {
	out, _ := a.msOutFor(c.ID)
	switch def.Effect.Action {
	case "chat.post":
		return map[string]any{"channel": out.Channel, "date": out.Date, "text": out.Text}
	default: // mail.send
		return map[string]any{"employee_id": c.EmployeeID, "type": "milestone_greeting", "name": out.Name,
			"email": out.Email, "due": factStr(c, "send_date"), "subject": out.Subject, "body": out.Body,
			"template_version": out.Versions}
	}
}

// msFactEvent is one milestone as a case fact: id, type and service years.
type msFactEvent struct {
	ID    string `json:"id"`
	Type  string `json:"type"`
	Years int    `json:"years,omitempty"`
}

// msDigestItem is one milestone for the digest of the working day its
// send date falls before or on.
type msDigestItem struct {
	msFactEvent
	AssociateID, SendDate string
}

// applyMilestoneCase marks a milestone case's ids handled and queues them
// for the digest. Called with a.mu held.
func (a *App) applyMilestoneCase(c *core.Case) {
	if factStr(c, "kind") != "mail" {
		return
	}
	a.noteMilestones(c.EmployeeID, factStr(c, "send_date"), c.Facts["events"], c.Facts["digest_ids"], "sent")
}

// noteMilestones records handled ids and digest items. Called with a.mu held.
func (a *App) noteMilestones(assocID, sendDate string, events, digestIDs any, how string) {
	evs, _ := asJSON[[]msFactEvent](events)
	ids, _ := asJSON[[]string](digestIDs)
	inDigest := map[string]bool{}
	for _, id := range ids {
		inDigest[id] = true
	}
	for _, e := range evs {
		a.msKeys[e.ID] = how
		if inDigest[e.ID] {
			a.msDigest = append(a.msDigest, msDigestItem{msFactEvent: e, AssociateID: assocID, SendDate: sendDate})
		}
	}
}

func factEvents(evs []msEvent) []msFactEvent {
	out := make([]msFactEvent, len(evs))
	for i, e := range evs {
		out[i] = msFactEvent{ID: e.CaseID, Type: e.Type, Years: e.Years}
	}
	return out
}

func onChannel(evs []msEvent, ch string) []msEvent {
	var out []msEvent
	for _, e := range evs {
		for _, c := range e.Channels {
			if c == ch {
				out = append(out, e)
				break
			}
		}
	}
	return out
}

// deliver sends one person's eligible milestones: one mail for those on
// the mail channel (C14), opened as one case named after the first; the
// rest are noted for the digest only.
func (a *App) deliver(d string, celebrant, recipient hris.Associate, evs []msEvent, run *MilestoneRun) {
	mail := onChannel(evs, "mail")
	digestIDs := eventIDs(onChannel(evs, "digest"))
	if len(mail) == 0 {
		if err := a.emit(core.Receipt{Action: "milestone.noted", ActorType: "agent", ActorID: "milestones",
			Data: map[string]any{"date": d, "associate_id": celebrant.ID, "events": factEvents(evs), "digest_ids": digestIDs}}); err != nil {
			run.Deferred = append(run.Deferred, eventIDs(evs)...)
		}
		return
	}
	m, err := a.renderMilestoneMail(mail, celebrant, recipient, run.Versions)
	if err != nil {
		run.Deferred = append(run.Deferred, eventIDs(evs)...)
		return
	}
	id := mail[0].CaseID
	if err := a.msOut.Append(msOutRecord{CaseID: id, Name: recipient.Name, Email: recipient.WorkEmail,
		Subject: m.Subject, Body: m.Body, Versions: m.Versions}); err != nil {
		run.Deferred = append(run.Deferred, eventIDs(evs)...)
		return
	}
	a.paceMail(run)
	years := map[string]any{}
	for _, e := range mail {
		if e.Years > 0 {
			years[e.Type] = e.Years
		}
	}
	err = a.openMilestoneCase(id, celebrant.ID, map[string]any{
		"kind": "mail", "send_date": d, "audience": mail[0].Audience,
		"event_ids": eventIDs(evs), "events": factEvents(evs), "digest_ids": digestIDs,
		"service_years": years, "template_version": m.Versions,
	}, "milestone greeting: one mail for the person's milestones of the day")
	if err != nil {
		run.Deferred = append(run.Deferred, eventIDs(evs)...)
		return
	}
	a.Evaluate(id)
	if c, ok := a.Case(id); ok && caseStepStatus(c, "greet") == core.StepDone {
		run.Sent = append(run.Sent, id)
	} else {
		run.InDoubt = append(run.InDoubt, id)
	}
}

// paceMail holds mails to the configured rate (C9).
func (a *App) paceMail(run *MilestoneRun) {
	if run.mails > 0 {
		gap := time.Minute / time.Duration(a.milestones.MailPerMinute)
		if a.cfg.Sleep != nil {
			a.cfg.Sleep(gap)
		} else {
			time.Sleep(gap)
		}
	}
	run.mails++
}

// openMilestoneCase opens a milestone or digest case with every step pending.
func (a *App) openMilestoneCase(id, empID string, facts map[string]any, note string) error {
	p, ok := a.PackageByName("milestones")
	if !ok {
		return fmt.Errorf("no milestones package")
	}
	c := core.Case{ID: id, Package: "milestones", EmployeeID: empID, Status: core.CaseOpen,
		OpenedAt: time.Now().UTC(), Steps: map[string]*core.StepState{}, Facts: facts}
	for _, s := range p.Manifest.Steps {
		c.Steps[s.ID] = &core.StepState{ID: s.ID, N: s.N, Status: core.StepPending}
	}
	return a.emit(core.Receipt{CaseID: id, Action: "case.opened", ActorType: "agent", ActorID: "milestones",
		Data: map[string]any{"case": c, "note": note}})
}

// digestCaseID is the day's one digest.
func digestCaseID(d string) string { return "MS-DIGEST-" + d }

// postDigest posts the day's one digest (C9), on working days only; a
// working day's digest covers every day since the last working day, so
// Monday's includes the weekend (C8). It names people and the day and
// month, never an age.
func (a *App) postDigest(day time.Time, names map[string]string, run *MilestoneRun) {
	if ok, _ := a.calendar.IsWorkingDay(day); !ok {
		return
	}
	d := fdate(day)
	id := digestCaseID(d)
	if _, exists := a.Case(id); exists {
		run.Digest = id
		return
	}
	from := fdate(a.calendar.SubWorkingDays(day, 1))
	a.mu.Lock()
	var items []msDigestItem
	for _, it := range a.msDigest {
		if it.SendDate > from && it.SendDate <= d {
			items = append(items, it)
		}
	}
	a.mu.Unlock()
	if len(items) == 0 {
		return
	}
	var lines, ids []string
	for _, it := range items {
		sd, _ := parseDate(it.SendDate)
		what := "Birthday"
		if it.Type == "work_anniversary" {
			what = fmt.Sprintf("%d years at TBO", it.Years)
		}
		name := names[it.AssociateID]
		if name == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("- %s: %s (%s)", name, what, sd.Format("Monday 2 January")))
		ids = append(ids, it.ID)
	}
	if len(lines) == 0 {
		return
	}
	head := "Celebrations at TBO today, " + day.Format("Monday 2 January") + ":"
	if first := a.calendar.SubWorkingDays(day, 1).AddDate(0, 0, 1); fdate(first) != d {
		head = fmt.Sprintf("Celebrations at TBO, %s to %s:", first.Format("Monday 2 January"), day.Format("Monday 2 January"))
	}
	if err := a.msOut.Append(msOutRecord{CaseID: id, Channel: a.milestones.DigestChannel, Date: d,
		Text: head + "\n" + strings.Join(lines, "\n")}); err != nil {
		return
	}
	if err := a.openMilestoneCase(id, "", map[string]any{"kind": "digest", "send_date": d, "event_ids": ids, "count": len(ids)},
		"the day's one celebrations digest"); err != nil {
		return
	}
	a.Evaluate(id)
	run.Digest = id
}

// MilestoneDay is one day's report for HR: what was sent, what was
// skipped and why, and what the data could not give. It carries milestone
// ids and reasons, never a date of birth, an age or an address.
type MilestoneDay struct {
	Date     string           `json:"date"`
	Runs     int              `json:"runs"`
	Done     bool             `json:"completed"`
	Closed   bool             `json:"closed"`
	Sent     []MilestoneCase  `json:"sent"`
	Skipped  []MilestoneSkip  `json:"skipped"`
	Reported []MilestoneIssue `json:"reported"`
	Digest   string           `json:"digest,omitempty"`
}

// MilestoneCase is a mail case and where its greeting stands.
type MilestoneCase struct {
	CaseID   string   `json:"case_id"`
	EventIDs []string `json:"event_ids"`
	Status   string   `json:"status"`
	Evidence string   `json:"evidence,omitempty"`
}

// MilestoneReport builds a day's report from the receipts and the cases.
func (a *App) MilestoneReport(d string) MilestoneDay {
	rep := MilestoneDay{Date: d, Sent: []MilestoneCase{}, Skipped: []MilestoneSkip{}, Reported: []MilestoneIssue{}}
	st := a.msDayState(d)
	rep.Done, rep.Closed = st.Completed, st.Closed
	rs := a.Receipts(0, "")
	for i := len(rs) - 1; i >= 0; i-- { // oldest first
		r := rs[i]
		if str(r.Data, "date") != d {
			continue
		}
		switch r.Action {
		case "milestone.run.started":
			rep.Runs++
		case "milestone.run.completed", "milestone.run.deferred":
			if is, ok := asJSON[[]MilestoneIssue](r.Data["reported"]); ok && is != nil {
				rep.Reported = is
			}
		case "milestone.skipped":
			ids, _ := asJSON[[]string](r.Data["case_ids"])
			for _, id := range ids {
				rep.Skipped = append(rep.Skipped, MilestoneSkip{CaseID: id, Reason: str(r.Data, "reason")})
			}
		case "milestone.day.closed":
			ids, _ := asJSON[[]string](r.Data["not_sent"])
			for _, id := range ids {
				rep.Skipped = append(rep.Skipped, MilestoneSkip{CaseID: id, Reason: str(r.Data, "reason")})
			}
		}
	}
	for _, c := range a.Cases() {
		if c.Package != "milestones" || factStr(c, "send_date") != d {
			continue
		}
		if factStr(c, "kind") == "digest" {
			rep.Digest = c.ID
			continue
		}
		ids, _ := asJSON[[]string](c.Facts["event_ids"])
		mc := MilestoneCase{CaseID: c.ID, EventIDs: ids, Status: string(caseStepStatus(c, "greet"))}
		if s := c.Steps["greet"]; s != nil {
			mc.Evidence = s.Evidence
		}
		rep.Sent = append(rep.Sent, mc)
	}
	sort.Slice(rep.Sent, func(i, j int) bool { return rep.Sent[i].CaseID < rep.Sent[j].CaseID })
	return rep
}
