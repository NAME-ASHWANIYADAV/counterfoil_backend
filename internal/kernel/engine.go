package kernel

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/core"
)

// The engine interprets a package's steps. Agents and rules run on their
// own; approvals and human inputs wait for their named people; effects go
// down the warrant path. The kill switch stops the next action, and a
// restart resumes from the receipts and the intent ledger.

// Start begins the background tick.
func (a *App) Start() {
	a.startHRIS()
	go a.milestoneScheduler()
	go func() {
		// Reconcile anything the last run left PENDING before new work.
		a.ReconcilePending()
		t := time.NewTicker(2 * time.Second)
		for range t.C {
			a.Tick()
		}
	}()
}

// Tick fires due timers, advances every open case and refreshes the clocks.
func (a *App) Tick() {
	a.reconcileStale()
	a.processJoinerEvents()
	a.runTimers()
	a.esignSweep()
	a.flushRefusals()
	a.runSchedules()
	a.moveAwayDecisions()
	for _, c := range a.Cases() {
		if c.Status != core.CaseOpen {
			continue
		}
		a.reassignLeaverWork(c)
		a.Evaluate(c.ID)
		// The deadline monitor keeps watching until every clock closes.
		for _, def := range a.StepDefs(c) {
			if def.Impl == "deadline_monitor" || def.Impl == "admin_row" || def.Impl == "esign_document" || def.Impl == "payroll_status" {
				if st := c.Steps[def.ID]; st != nil && st.Status == core.StepRunning {
					a.runImpl(c.ID, def)
				}
			}
		}
	}
	a.refreshClocks()
}

// ReconcilePending re-establishes PENDING intents (crash recovery).
func (a *App) ReconcilePending() {
	for _, in := range a.ledger.Pending() {
		if def, ok := a.stepDef(in.CaseID, in.StepID); ok && def.Effect != nil {
			if !a.claimIntent(in.Key) {
				continue // its own dispatch is working on it
			}
			a.reconcileIntent(in, def)
			a.releaseIntent(in.Key)
		}
	}
}

// reconcileStale is the tick's reconciler: one PENDING intent per tick,
// older than the settle window and not held by its own dispatch, the one
// least recently tried first. A write left PENDING (a timeout, a target
// that could not be read) is settled without waiting for a restart.
func (a *App) reconcileStale() {
	var pick core.Intent
	var pickTried time.Time
	found := false
	a.inflightMu.Lock()
	for _, in := range a.ledger.Pending() {
		if a.inflight[in.Key] {
			continue
		}
		tried := a.reconTried[in.Key]
		if in.Queued {
			// Rate limited (I3): due at its not-before time, or at once
			// when the queue window has passed (then a person decides).
			if time.Now().Before(in.NotBefore) && !time.Now().After(in.QueuedAt.Add(a.queueWindow())) {
				continue
			}
		} else if time.Since(in.Updated) <= a.cfg.SettleWait || (!tried.IsZero() && time.Since(tried) <= a.cfg.SettleWait) {
			continue
		}
		if !found || tried.Before(pickTried) {
			pick, pickTried, found = in, tried, true
		}
	}
	a.inflightMu.Unlock()
	if !found {
		return
	}
	def, ok := a.stepDef(pick.CaseID, pick.StepID)
	if !ok || def.Effect == nil || !a.claimIntent(pick.Key) {
		return
	}
	defer a.releaseIntent(pick.Key)
	a.inflightMu.Lock()
	if a.reconTried == nil {
		a.reconTried = map[string]time.Time{}
	}
	a.reconTried[pick.Key] = time.Now()
	a.inflightMu.Unlock()
	// Re-read under the claim: the dispatch may have settled it meanwhile.
	in, ok := a.ledger.Get(pick.Key)
	if !ok || in.State != core.IntentPending {
		return
	}
	a.reconcileIntent(in, def)
}

// claimIntent marks an intent as being worked on; false when another
// goroutine already holds it.
func (a *App) claimIntent(key string) bool {
	a.inflightMu.Lock()
	defer a.inflightMu.Unlock()
	if a.inflight == nil {
		a.inflight = map[string]bool{}
	}
	if a.inflight[key] {
		return false
	}
	a.inflight[key] = true
	return true
}

func (a *App) releaseIntent(key string) {
	a.inflightMu.Lock()
	defer a.inflightMu.Unlock()
	delete(a.inflight, key)
}

// stepDef resolves a step id, including an instance "<id>@<value>" of a
// triggered step (the definition comes back carrying the instance id).
func (a *App) stepDef(caseID, stepID string) (StepDef, bool) {
	base, _, instance := strings.Cut(stepID, "@")
	c, ok := a.Case(caseID)
	if !ok {
		return StepDef{}, false
	}
	m, _, ok := a.caseManifest(c)
	if !ok {
		return StepDef{}, false
	}
	for _, s := range m.Steps {
		if s.ID == base {
			if instance {
				s.ID = stepID
			}
			return s, true
		}
	}
	return StepDef{}, false
}

// Evaluate runs every step of a case that has become runnable.
func (a *App) Evaluate(caseID string) {
	c, ok := a.Case(caseID)
	if !ok || c.Status != core.CaseOpen {
		return
	}
	if c.Facts["withdrawn"] == true {
		// A withdrawn joiner starts nothing new; it closes once its
		// compensations stand.
		a.closeIfWithdrawn(caseID)
		return
	}
	if a.Blocked(caseID) {
		return
	}
	// A case runs on the package version it opened with (G5), even once
	// a newer one is in force or the package is retired; a case that
	// never had one waits for an active package.
	m, kept, ok := a.caseManifest(c)
	if !ok {
		return
	}
	if p, _ := a.PackageByName(c.Package); !kept && (p == nil || !p.Active) {
		return
	}
	if c.Package == "offers" {
		a.offerFollowUp(caseID)
		if c, ok = a.Case(caseID); !ok || c.Status != core.CaseOpen {
			return
		}
	}
	for _, def := range m.Steps {
		st := c.Steps[def.ID]
		if st == nil || st.Status != core.StepPending || def.Trigger != "" {
			continue
		}
		// Steps dated from the joining day get a timer as soon as the case
		// exists, so the plan is on the record before any step runs.
		due, dated := a.planDOJStep(c, def)
		if !a.depsMet(c, m, def) {
			continue
		}
		if def.Requires != "" {
			if ok, why := a.eligible(c, def.Requires); !ok {
				a.setStep(c.ID, def.ID, core.StepSkipped, "agent:eligibility", false, "", why+" (rules/joiners.json)")
				c, _ = a.Case(caseID)
				continue
			}
		}
		if dated && due > fdate(a.today()) {
			continue // T-n has not arrived
		}
		if ready, dated := a.lwdStepReady(c, def); dated && !ready {
			continue // the cut-off (or the read-back day) has not arrived
		}
		a.startStep(c, def)
		// Re-read the case so later steps see fresh state this pass.
		c, _ = a.Case(caseID)
		if c == nil || c.Status != core.CaseOpen || a.Blocked(caseID) {
			return
		}
	}
	a.maybeCloseCase(caseID)
}

func (a *App) depsMet(c *core.Case, m Manifest, def StepDef) bool {
	byID := map[string]StepDef{}
	for _, s := range m.Steps {
		byID[s.ID] = s
	}
	for _, dep := range def.DependsOn {
		ds := c.Steps[dep]
		if ds == nil {
			return false
		}
		// A skipped step satisfies a dependency only when the step was
		// optional by design (the exit survey) — a cancelled mandatory
		// step can never unlock what depended on it.
		if ds.Status == core.StepSkipped && byID[dep].Optional {
			continue
		}
		if ds.Status != core.StepDone {
			return false
		}
	}
	return true
}

func (a *App) setStep(caseID, stepID string, status core.StepStatus, actor string, humanTouch bool, evidence, note string) {
	_ = a.emit(core.Receipt{
		CaseID: caseID, StepID: stepID, Action: "step.status",
		ActorType: actorType(actor), ActorID: actorID(actor), Evidence: evidence,
		Data: map[string]any{"status": string(status), "actor": actor,
			"human_touch": humanTouch, "note": note},
	})
}

func actorType(actor string) string {
	if strings.HasPrefix(actor, "agent:") || actor == "" {
		return "agent"
	}
	if strings.HasPrefix(actor, "system") {
		return "system"
	}
	return "human"
}

func actorID(actor string) string {
	return strings.TrimPrefix(actor, "agent:")
}

// mayStartWork reports whether new work may open on the case: it is open
// and not being cancelled. Call it with workMu held.
func (a *App) mayStartWork(caseID string) bool {
	if a.stopping[caseID] {
		return false
	}
	c, ok := a.Case(caseID)
	return ok && c.Status == core.CaseOpen
}

// stepIs is the step's live status, "" when the case has no such step.
func (a *App) stepIs(caseID, stepID string) core.StepStatus {
	a.mu.Lock()
	defer a.mu.Unlock()
	if c := a.cases[caseID]; c != nil && c.Steps[stepID] != nil {
		return c.Steps[stepID].Status
	}
	return ""
}

func (a *App) markStepDone(caseID string, def StepDef, actor string, humanTouch bool, evidence, note string) {
	a.setStep(caseID, def.ID, core.StepDone, actor, humanTouch, evidence, note)
	a.Evaluate(caseID)
}

func (a *App) startStep(c *core.Case, def StepDef) {
	switch def.Kind {
	case core.StepAgent, core.StepRule:
		if def.Impl == "close_case" {
			a.maybeCloseCase(c.ID)
			return
		}
		a.setStep(c.ID, def.ID, core.StepRunning, "agent:"+def.Impl, false, "", "")
		a.runImpl(c.ID, def)
	case core.StepEffect:
		a.setStep(c.ID, def.ID, core.StepRunning, "agent:dispatcher", false, "", "")
		cc, _ := a.Case(c.ID)
		a.runEffect(cc, def)
	case core.StepApproval:
		a.createApproval(c, def)
	case core.StepHumanInput:
		a.createTask(c, def)
	}
}

// ---------------------------------------------------------------- approvals

func (a *App) createApproval(c *core.Case, def StepDef) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	if !a.mayStartWork(c.ID) {
		return
	}
	emp, _ := a.Employee(c.EmployeeID)
	rdef, _ := a.ReservedByID(def.Reserved)
	approver := a.resolveApprover(emp, rdef)
	away, awayOK := a.approversFor(c.ID).awayOn(approver, a.today())
	delegated := ""
	if awayOK {
		// G2: a delegate from config decides only when they may take the
		// decision (the reserved role, access on, not the case's subject,
		// its opener or an earlier decider) and are not away themselves.
		if d, ok := a.usableDelegate(c.ID, approver, away, rdef); ok {
			delegated, approver = approver, d
		}
	}
	id := fmt.Sprintf("AP-%04d", a.next("approval"))

	req, facts := a.approvalRequest(c, def, emp)
	ap := core.Approval{
		ID: id, CaseID: c.ID, StepID: def.ID, ReservedID: def.Reserved,
		ApproverID: approver, Status: core.ApprovalOpen, Request: req, Facts: facts,
		Created: time.Now().UTC(),
	}
	_ = a.emit(core.Receipt{
		CaseID: c.ID, StepID: def.ID, Action: "approval.created", ActorType: "agent",
		ActorID: "resolver",
		Data: map[string]any{"approval": ap, "request_hash": core.MustHashCanon(req),
			"approver": approver, "reserved": def.Reserved},
	})
	switch {
	case delegated != "":
		_ = a.emit(core.Receipt{CaseID: c.ID, StepID: def.ID, Action: "approval.delegated", ActorType: "system",
			ActorID: "resolver", Data: map[string]any{"approval_id": id, "from": delegated, "to": approver,
				"why": fmt.Sprintf("%s is away %s to %s (rules/approvers.json)", a.userName(delegated), away.From, away.To)}})
	case approver == "":
		a.openCaseInDoubt(c.ID, fmt.Sprintf(
			"approval %s (%s) has no approver: no one holding the %s role qualifies (access on, not the case's subject); HR Ops decides who acts (never approved by silence)",
			id, def.Reserved, rdef.ApproverRole))
	case awayOK:
		a.openCaseInDoubt(c.ID, fmt.Sprintf(
			"approval %s (%s) is for %s, who is away %s to %s, and no delegate holding the %s role is on file: it stays with them; HR Ops decides who acts (never approved by silence)",
			id, def.Reserved, a.userName(approver), away.From, away.To, rdef.ApproverRole))
	}
	a.setStep(c.ID, def.ID, core.StepWaiting, "", false, "",
		fmt.Sprintf("waiting for %s (%s)", a.userName(approver), def.Reserved))
}

// resolveApprover picks the named person from the org chart — never the
// leaver, never an agent, with escalation to the next manager if needed.
func (a *App) resolveApprover(emp core.Employee, rdef ReservedDef) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	ids := make([]string, 0, len(a.users))
	for id := range a.users {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// Never someone whose access is off (D11): their open work has moved
	// on, and new work must not go back to them.
	usable := func(u core.User) bool { return u.EmpID == "" || !a.accessOffLocked(u.EmpID) }
	switch rdef.ApproverRole {
	case "manager":
		mid := emp.ManagerID
		for hop := 0; hop < 3 && mid != ""; hop++ {
			if mid != emp.ID {
				for _, id := range ids {
					if u := a.users[id]; u.EmpID == mid && u.Role == "manager" && usable(u) {
						return u.ID
					}
				}
			}
			m, ok := a.employees[mid]
			if !ok {
				break
			}
			mid = m.ManagerID
		}
	default:
		for _, id := range ids {
			// Never the decision's own subject.
			if u := a.users[id]; u.Role == rdef.ApproverRole && usable(u) && (u.EmpID == "" || u.EmpID != emp.ID) {
				return u.ID
			}
		}
	}
	return ""
}

// mayTakeDecision reports whether u may be handed a reserved decision on
// the case (D11, G2): the decision's role, access on, never the case's
// subject, its opener or anyone who already decided on it.
func (a *App) mayTakeDecision(caseID string, u core.User, rdef ReservedDef) bool {
	c, ok := a.Case(caseID)
	if !ok || u.Role != rdef.ApproverRole {
		return false
	}
	if u.EmpID != "" && (u.EmpID == c.EmployeeID || a.AccessOff(u.EmpID)) {
		return false
	}
	for _, r := range a.Receipts(0, caseID) {
		if (r.Action == "case.opened" || r.Action == "approval.decided") && r.ActorID == u.ID {
			return false
		}
	}
	return true
}

// usableDelegate is the away approver's delegate from config, when they
// may take the decision and are not away themselves.
func (a *App) usableDelegate(caseID, approver string, away ApproverAway, rdef ReservedDef) (string, bool) {
	d, ok := a.User(away.Delegate)
	if !ok || d.ID == approver || !a.mayTakeDecision(caseID, d, rdef) {
		return "", false
	}
	if _, gone := a.approvers.Load().awayOn(d.ID, a.today()); gone {
		return "", false
	}
	return d.ID, true
}

// moveAwayDecisions (G2) moves each open decision whose approver is away
// today (rules/approvers.json in force) to their delegate, with a receipt,
// under the same checks as a new decision. Without a usable delegate the
// decision stays and HR Ops gets one item; never approved by silence.
func (a *App) moveAwayDecisions() {
	rules := a.approvers.Load()
	if rules == nil || len(rules.Away) == 0 {
		return
	}
	today := a.today()
	a.workMu.Lock()
	defer a.workMu.Unlock()
	a.mu.Lock()
	var aps []core.Approval
	for _, ap := range a.approvals {
		if ap.Status == core.ApprovalOpen && ap.ApproverID != "" {
			if c := a.cases[ap.CaseID]; c != nil && c.Status == core.CaseOpen {
				aps = append(aps, *ap)
			}
		}
	}
	a.mu.Unlock()
	sort.Slice(aps, func(i, j int) bool { return aps[i].ID < aps[j].ID })
	for _, ap := range aps {
		away, ok := rules.awayOn(ap.ApproverID, today)
		if !ok {
			continue
		}
		rdef, _ := a.ReservedByID(ap.ReservedID)
		if d, ok := a.usableDelegate(ap.CaseID, ap.ApproverID, away, rdef); ok {
			_ = a.emit(core.Receipt{CaseID: ap.CaseID, StepID: ap.StepID, Action: "approval.delegated", ActorType: "system",
				ActorID: "resolver", Data: map[string]any{"approval_id": ap.ID, "from": ap.ApproverID, "to": d,
					"why": fmt.Sprintf("%s is away %s to %s (rules/approvers.json): the open decision moves to the delegate", a.userName(ap.ApproverID), away.From, away.To)}})
			continue
		}
		flagged := false
		for _, it := range a.InDoubt(true) {
			if it.CaseID == ap.CaseID && strings.Contains(it.Reason, ap.ID) && strings.Contains(it.Reason, "away") {
				flagged = true
			}
		}
		if !flagged {
			a.openCaseInDoubt(ap.CaseID, fmt.Sprintf(
				"approval %s (%s) is for %s, who is away %s to %s, and no delegate who may take it is on file: it stays with them; HR Ops decides who acts (never approved by silence)",
				ap.ID, ap.ReservedID, a.userName(ap.ApproverID), away.From, away.To))
		}
	}
}

// accessOffLocked reports whether the person's access is off: an exit
// case of theirs has disabled the account. Called with a.mu held.
func (a *App) accessOffLocked(empID string) bool {
	for _, c := range a.cases {
		if c.Package == "exits" && c.EmployeeID == empID {
			if st := c.Steps["disable"]; st != nil && st.Status == core.StepDone {
				return true
			}
		}
	}
	return false
}

// AccessOff reports whether the person's access is off (an exit case of
// theirs disabled the account).
func (a *App) AccessOff(empID string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.accessOffLocked(empID)
}

func (a *App) userName(id string) string {
	if u, ok := a.User(id); ok {
		return u.Name
	}
	return id
}

func (a *App) employeeName(id string) string {
	if e, ok := a.Employee(id); ok {
		return fmt.Sprintf("%s (%s)", e.Name, id)
	}
	return id
}

// approvalRequest builds the exact request envelope the approver decides.
// Its canonical hash is what the mandate will bind.
func (a *App) approvalRequest(c *core.Case, def StepDef, emp core.Employee) (map[string]any, []core.Fact) {
	switch def.Reserved {
	case "RSV-1":
		nf, _ := asJSON[NoticeFacts](c.Facts["notice"])
		lwd := nf.RequestedLWD
		if lwd == "" {
			lwd = nf.EarliestLWD
		}
		buyout := nf.ShortfallDays > 0
		amt := nf.BuyoutAmount
		if !buyout {
			amt = 0
		}
		req := Envelope("separation.accept", map[string]any{
			"employee_id": emp.ID, "last_working_day": lwd,
			"notice_buyout": buyout, "buyout_amount_inr": amt,
		})
		facts := []core.Fact{
			{Label: "Employee", Value: fmt.Sprintf("%s (%s, %s)", emp.Name, emp.ID, emp.Title), Source: "HR record"},
			{Label: "Resignation tendered", Value: FDisplay(c.TenderDate), Source: "chat intake, confirmed by the employee"},
			{Label: "Notice period", Value: fmt.Sprintf("%d days (%s)", nf.NoticeDays, nf.Cite), Source: "rule pack"},
			{Label: "Earliest last working day by notice", Value: FDisplay(nf.EarliestLWD), Source: "rule pack"},
			{Label: "Requested last working day", Value: FDisplay(nf.RequestedLWD), Source: "employee request"},
		}
		if buyout {
			facts = append(facts, core.Fact{Label: "Notice shortfall", Value: fmt.Sprintf("%d days → buyout ₹%.0f", nf.ShortfallDays, nf.BuyoutAmount), Source: "rule pack"})
		}
		if rec, ok := c.Facts["records"].(map[string]any); ok {
			facts = append(facts, core.Fact{Label: "Records check", Value: str(rec, "summary"), Source: "IT, Admin and payroll stand-ins (read)"})
		}
		return req, facts
	case "RSV-2":
		return a.offerApproval(c, def)
	case "RSV-6":
		ff, _ := asJSON[FFFacts](c.Facts["ff"])
		input := a.committedRef(c.ID, "ff_stage")
		req := Envelope("payroll.release", map[string]any{
			"employee_id": emp.ID, "payroll_id": emp.PayrollID, "input_id": input,
			"amount_inr": ff.Total, "period": ff.Period, "type": "full_and_final",
		})
		facts := []core.Fact{
			{Label: "Employee", Value: fmt.Sprintf("%s (%s)", emp.Name, emp.ID), Source: "HR record"},
			{Label: "Final settlement total", Value: fmt.Sprintf("₹%.2f for %s", ff.Total, ff.Period), Source: "rules, each line cited"},
		}
		for _, l := range ff.Lines {
			facts = append(facts, core.Fact{Label: l.Label, Value: fmt.Sprintf("₹%.2f", l.Amount), Source: l.Cite})
		}
		facts = append(facts, core.Fact{Label: "Staged F&F input", Value: input + ": held, not payable until this sign-off; status " + firstNonEmpty(factStr(c, "payroll_status"), "not yet read"),
			Source: "MYND payroll stand-in (MYND publishes no API)"})
		return req, facts
	}
	return map[string]any{"action": "unknown"}, nil
}

// DecideApproval is called from a human session only. The PIN re-entry is
// the demo stand-in for the IdP re-authentication with nonce = request
// hash. On approve it mints the mandate — the only place mandates exist.
func (a *App) DecideApproval(approvalID, userID, pin string, approve bool, edits map[string]any, reason string) error {
	ap, ok := a.Approval(approvalID)
	if !ok {
		return fmt.Errorf("unknown approval")
	}
	if ap.Status == core.ApprovalWithdrawn {
		return fmt.Errorf("REFUSED: approval %s was withdrawn (%s); it can no longer be granted", ap.ID, ap.Reason)
	}
	if ap.Status != core.ApprovalOpen {
		return fmt.Errorf("already decided")
	}
	if c, ok := a.Case(ap.CaseID); ok && c.Status != core.CaseOpen {
		return fmt.Errorf("REFUSED: case %s is closed; this approval can no longer release anything", ap.CaseID)
	}
	u, ok := a.User(userID)
	if !ok || u.ID != ap.ApproverID {
		return fmt.Errorf("only the named approver (%s) may decide this", a.userName(ap.ApproverID))
	}
	if u.PIN != pin {
		return fmt.Errorf("re-authentication failed: wrong PIN")
	}
	if c, ok := a.Case(ap.CaseID); ok && u.EmpID != "" && u.EmpID == c.EmployeeID {
		return fmt.Errorf("REFUSED: %s is the subject of case %s; no one decides a reserved decision on their own case", u.Name, ap.CaseID)
	}
	// Separation of duties: whoever opened the case cannot also decide
	// its reserved approvals — the warrant needs a second named person.
	for _, rr := range a.Receipts(0, ap.CaseID) {
		if rr.Action == "case.opened" {
			if rr.ActorType == "human" && rr.ActorID == userID {
				return fmt.Errorf("REFUSED: separation of duties — you opened this case, so a different named person must decide %s", ap.ReservedID)
			}
			break
		}
	}
	req := map[string]any{}
	for k, v := range ap.Request {
		req[k] = v
	}
	args, _ := req["args"].(map[string]any)
	if args == nil {
		args = map[string]any{}
		req["args"] = args
	}
	// The approver may adjust the bound terms before approving (for
	// RSV-1: the release date and buyout). What they approve is what
	// binds — edits change the hash, and the hash is the mandate.
	if approve && ap.ReservedID == "RSV-1" {
		if v := str(edits, "last_working_day"); v != "" {
			if _, err := parseDate(v); err != nil {
				return fmt.Errorf("release date: %w", err)
			}
			args["last_working_day"] = v
		}
		if v, ok := edits["notice_buyout"]; ok {
			args["notice_buyout"] = v == "on" || v == true
		}
		if args["notice_buyout"] == false {
			args["buyout_amount_inr"] = 0.0
		}
	}
	if a.beforeDecideLock != nil {
		a.beforeDecideLock()
	}
	// The decision is checked again and recorded under workMu, which every
	// reassignment (leaver sweep, delegation, reporting-line change) also
	// holds. The check comes before any grant side effect, so one who is no
	// longer the approver changes nothing that belongs to the new one.
	a.workMu.Lock()
	cur, ok := a.Approval(approvalID)
	cc, cok := a.Case(ap.CaseID)
	if !ok || cur.Status != core.ApprovalOpen || cur.ApproverID != userID || !cok || cc.Status != core.CaseOpen {
		a.workMu.Unlock()
		why := "the decision was decided, withdrawn or its case closed meanwhile"
		if ok && cur.Status == core.ApprovalOpen && cur.ApproverID != userID {
			why = "the decision moved to " + a.userName(cur.ApproverID) + " meanwhile"
		}
		return fmt.Errorf("REFUSED: %s; only the named approver may decide it", why)
	}
	// An offer change is checked, and a corrected address put on file,
	// before anything records the grant; if the grant then cannot be
	// recorded, it is unwound.
	var undo func()
	if approve {
		var err error
		if undo, err = a.grantChange(ap, userID); err != nil {
			a.workMu.Unlock()
			return err
		}
	}
	status := core.ApprovalRejected
	if approve {
		status = core.ApprovalGranted
	}
	err := a.emit(core.Receipt{
		CaseID: ap.CaseID, StepID: ap.StepID, Action: "approval.decided", ActorType: "human",
		ActorID: userID,
		Data: map[string]any{"approval_id": ap.ID, "status": string(status),
			"request": req, "request_hash": core.MustHashCanon(req), "reason": reason,
			"re_auth": "demo-pin (stand-in for IdP re-login, nonce = request hash)"},
	})
	a.workMu.Unlock()
	if err != nil {
		if undo != nil {
			a.unwindGrant(ap, undo, "the grant could not be recorded: "+err.Error())
		}
		return err
	}
	if !approve {
		if err := a.onChangeDecided(ap, false, userID); err != nil {
			return err
		}
		a.setStep(ap.CaseID, ap.StepID, core.StepDone, userID, true, "", "rejected: "+reason)
		a.openInDoubt(ap.CaseID, ap.StepID, "", "hrops",
			fmt.Sprintf("%s rejected by %s: %s", ap.ReservedID, a.userName(userID), reason), nil)
		return nil
	}
	m := core.Mandate{
		ID: fmt.Sprintf("MD-%04d", a.next("mandate")), ApprovalID: ap.ID, CaseID: ap.CaseID,
		ReservedID: ap.ReservedID, ApproverID: userID,
		RequestHash: core.MustHashCanon(req),
		IssuedAt:    time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(45 * time.Minute),
		SingleUse: true, ReAuth: "demo-pin",
	}
	if err := a.emit(core.Receipt{
		CaseID: ap.CaseID, StepID: ap.StepID, Action: "mandate.issued", ActorType: "human",
		ActorID: userID,
		Data:    map[string]any{"mandate": m},
	}); err != nil {
		if undo != nil {
			a.unwindGrant(ap, undo, "the mandate could not be recorded: "+err.Error())
		}
		return err
	}
	// Apply the approved terms to the case, then release the effect the
	// mandate covers (if the step carries one) — the dispatcher recomputes
	// the hash over the outgoing bytes, so what runs is what was signed.
	if ap.ReservedID == "RSV-1" {
		_ = a.emit(core.Receipt{
			CaseID: ap.CaseID, Action: "case.updated", ActorType: "human", ActorID: userID,
			Data: map[string]any{"bound_lwd": str(args, "last_working_day"),
				"buyout": args["notice_buyout"] == true,
				"facts":  map[string]any{"buyout_amount": args["buyout_amount_inr"]}},
		})
	}
	if err := a.onChangeDecided(ap, true, userID); err != nil {
		return err
	}
	def := a.mustStepDef(ap.CaseID, ap.StepID)
	if def.Effect != nil {
		a.setStep(ap.CaseID, ap.StepID, core.StepRunning, userID, true, "",
			ap.ReservedID+" granted; dispatching under the mandate")
		cc, _ := a.Case(ap.CaseID)
		go a.runEffectUnder(cc, def, m.ID)
		return nil
	}
	a.markStepDone(ap.CaseID, def, userID, true, "", ap.ReservedID+" granted")
	return nil
}

func (a *App) mustStepDef(caseID, stepID string) StepDef {
	def, _ := a.stepDef(caseID, stepID)
	return def
}

// ---------------------------------------------------------------- tasks

func (a *App) createTask(c *core.Case, def StepDef) {
	a.workMu.Lock()
	defer a.workMu.Unlock()
	// Two passes of Evaluate can both see the step pending: only the first
	// creates its task (and moves the step on to waiting).
	if st := a.stepIs(c.ID, def.ID); !a.mayStartWork(c.ID) || (st != "" && st != core.StepPending) {
		return
	}
	emp, _ := a.Employee(c.EmployeeID)
	t := core.Task{
		ID: fmt.Sprintf("TK-%04d", a.next("task")), CaseID: c.ID, StepID: def.ID,
		Role: def.Role, Title: fmt.Sprintf("%s — %s", def.Title, emp.Name),
		Open: true, Created: time.Now().UTC(),
	}
	if c.Facts["late_joiner"] == true {
		t.Title += " (late joiner: confirming starts everything at once)"
	}
	if def.Role == "leaver" {
		for _, u := range a.Users() {
			if u.EmpID == emp.ID {
				t.UserID = u.ID
			}
		}
	}
	if def.Role == "manager" {
		rdef := ReservedDef{ApproverRole: "manager"}
		t.UserID = a.resolveApprover(emp, rdef)
	}
	_ = a.emit(core.Receipt{
		CaseID: c.ID, StepID: def.ID, Action: "task.created", ActorType: "agent",
		ActorID: "engine", Data: map[string]any{"task": t},
	})
	if def.Escalate {
		if due, ok := a.assetDue(c, def); ok {
			// The laptop's ladder counts from the day it falls due.
			a.startEscalationFrom(t, a.ladderStart(due))
		} else {
			a.startEscalation(t)
		}
	}
	a.setStep(c.ID, def.ID, core.StepWaiting, "", false, "", "waiting: "+def.Title)
}

// CompleteTask completes a waiting human input. A kit confirmation goes
// through ConfirmKit, which needs a kit to confirm.
func (a *App) CompleteTask(taskID, userID string, note string) error {
	if t, ok := a.taskByID(taskID); ok {
		switch def, _ := a.stepDef(t.CaseID, t.StepID); def.Impl {
		case "kit_confirm":
			return a.ConfirmKit(taskID, userID, "")
		case "admin_row":
			return errAdminRowTask
		}
	}
	return a.completeTask(taskID, userID, note)
}

// errAdminRowTask refuses closing Admin's seat and card task by hand: only
// the row in Admin's sheet (Status = Done with a seat and card number, or
// Cannot do) settles it.
var errAdminRowTask = fmt.Errorf("this request is settled by Admin's row in the sheet: mark it Done (with a seat and card number) or Cannot do there; you can acknowledge it here")

func (a *App) completeTask(taskID, userID string, note string) error {
	a.mu.Lock()
	t, ok := a.tasks[taskID]
	if !ok || !t.Open {
		a.mu.Unlock()
		return fmt.Errorf("task is not open")
	}
	tt := *t
	a.mu.Unlock()
	if err := a.mayActOnTask(tt, userID); err != nil {
		return err
	}
	if err := a.emit(core.Receipt{
		CaseID: tt.CaseID, StepID: tt.StepID, Action: "task.done", ActorType: "human",
		ActorID: userID, Data: map[string]any{"task_id": tt.ID, "note_hash": core.Hash([]byte(note))},
	}); err != nil {
		return err
	}
	a.stopEscalation(tt.ID, "task done")
	def := a.mustStepDef(tt.CaseID, tt.StepID)
	a.assetEvent(tt, def, userID)
	a.markStepDone(tt.CaseID, def, userID, true, "", "")
	return nil
}

// SkipTask marks an optional human input (the exit survey) declined. The
// same ownership rule as CompleteTask applies: only the task's own person
// (or its role, when unassigned) may decline it.
func (a *App) SkipTask(taskID, userID string) error {
	a.mu.Lock()
	t, ok := a.tasks[taskID]
	if !ok || !t.Open {
		a.mu.Unlock()
		return fmt.Errorf("task is not open")
	}
	tt := *t
	a.mu.Unlock()
	if err := a.mayActOnTask(tt, userID); err != nil {
		return err
	}
	def := a.mustStepDef(tt.CaseID, tt.StepID)
	if def.Impl == "admin_row" {
		return errAdminRowTask
	}
	if !def.Optional {
		return fmt.Errorf("this step cannot be skipped")
	}
	if err := a.emit(core.Receipt{
		CaseID: tt.CaseID, StepID: tt.StepID, Action: "task.done", ActorType: "human",
		ActorID: userID, Data: map[string]any{"task_id": tt.ID, "skipped": true},
	}); err != nil {
		return err
	}
	a.stopEscalation(tt.ID, "task declined")
	a.setStep(tt.CaseID, tt.StepID, core.StepSkipped, userID, true, "", "declined")
	a.Evaluate(tt.CaseID)
	return nil
}

// ---------------------------------------------------------------- in doubt

func (a *App) openInDoubt(caseID, stepID, intentKey, ownerRole, reason string, ev []core.Fact) {
	if c, ok := a.Case(caseID); ok && c.Package == "offers" && stepID != "" && stepID == changeStep(c) {
		// An offer change HR Admin approved that did not land goes to the
		// offer's named owner; the change (and a revision's draft) is kept.
		a.toOwner(caseID, stepID, reason+"; the "+factStr(c, "pending_action")+
			" is kept: retry asks HR Admin for a fresh approval, cancel abandons the change")
		return
	}
	a.openInDoubtTo(caseID, stepID, intentKey, ownerRole, "", reason, ev)
}

// openInDoubtTo is openInDoubt with a named owner (ownerID, a user id).
func (a *App) openInDoubtTo(caseID, stepID, intentKey, ownerRole, ownerID, reason string, ev []core.Fact) {
	it := core.InDoubtItem{
		ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: caseID, StepID: stepID,
		IntentKey: intentKey, OwnerRole: ownerRole, OwnerID: ownerID, Reason: reason, Evidence: ev,
		Open: true, Created: time.Now().UTC(),
	}
	_ = a.emit(core.Receipt{
		CaseID: caseID, StepID: stepID, Action: "indoubt.opened", ActorType: "agent",
		ActorID: "verifier", Data: map[string]any{"item": it, "reason": reason},
	})
	a.setStep(caseID, stepID, core.StepInDoubt, "", false, "", reason)
}

// ResolveInDoubt lets the named owner close an item after looking at the
// target system: confirm done (with what they saw), or send again.
func (a *App) ResolveInDoubt(itemID, userID, resolution, note string) error {
	a.mu.Lock()
	it, ok := a.indoubt[itemID]
	if !ok || !it.Open {
		a.mu.Unlock()
		return fmt.Errorf("item is not open")
	}
	item := *it
	a.mu.Unlock()
	u, ok := a.User(userID)
	if !ok || (u.Role != item.OwnerRole && u.Role != "hrops") {
		return fmt.Errorf("this item belongs to the %s role", item.OwnerRole)
	}
	if item.StepID == "" {
		// Not tied to a step (an HRIS contradiction): a person's look is the
		// whole resolution; there is nothing to retry or mark done.
		if resolution == "retry" {
			return fmt.Errorf("nothing to retry on this item")
		}
		return a.emit(core.Receipt{
			Action: "indoubt.resolved", ActorType: "human", ActorID: userID,
			Data: map[string]any{"item_id": item.ID, "resolution": resolution, "note": note},
		})
	}
	if c, ok := a.Case(item.CaseID); ok && c.Package == "offers" && isOfferChangeStep(item.StepID) {
		return a.resolveOfferChange(c, item, userID, resolution, note)
	}
	def := a.mustStepDef(item.CaseID, item.StepID)
	// A reserved decision can never be closed or cancelled by hand from
	// the in-doubt queue: that would be a person other than the named
	// approver completing it. The only way forward is a re-dispatch under
	// the mandate (or a fresh approval); the refusal itself is the guard.
	reserved := def.Kind == core.StepApproval || def.Reserved != ""
	if !reserved && def.Effect != nil {
		_, reserved = a.Reserved(def.Effect.Action)
	}
	if reserved && resolution != "retry" {
		return fmt.Errorf("REFUSED: step %s is reserved (%s) — it can only be re-dispatched under its mandate, never closed or cancelled by hand", def.ID, def.Reserved)
	}
	if resolution == "confirmed_done" && def.Impl == "esign_watch" {
		// A signature is done only when the e-signature system's own
		// record, as last read back, shows the envelope completed.
		if c, ok := a.Case(item.CaseID); ok && factStr(c, "envelope_status") != "completed" {
			return fmt.Errorf("REFUSED: envelope %s was last read back as %q; a signature is done only when the e-signature system shows it completed",
				factStr(c, "envelope_id"), factStr(c, "envelope_status"))
		}
	}
	if err := a.emit(core.Receipt{
		CaseID: item.CaseID, StepID: item.StepID, Action: "indoubt.resolved", ActorType: "human",
		ActorID: userID, Data: map[string]any{"item_id": item.ID, "resolution": resolution,
			"note": note},
	}); err != nil {
		return err
	}
	switch resolution {
	case "confirmed_done":
		// A person looked at the target and confirmed it. Human evidence.
		if item.IntentKey != "" {
			_, _ = a.ledger.Transition(item.IntentKey, func(x *core.Intent) {
				x.State = core.IntentCommitted
				x.Evidence = core.EvObserved
				x.Note = "confirmed by " + userID + ": " + note
			})
		}
		a.markStepDone(item.CaseID, def, userID, true, core.EvObserved, "confirmed by a person: "+note)
	case "retry":
		if def.Effect == nil {
			return fmt.Errorf("nothing to retry on this step")
		}
		_ = a.emit(core.Receipt{CaseID: item.CaseID, StepID: item.StepID, Action: "effect.retried",
			ActorType: "human", ActorID: userID,
			Data: map[string]any{"intent_key": item.IntentKey, "note": "manual retry ordered from the in-doubt queue"}})
		// A retry is a dispatch like any other: the same intent (so the same
		// reference), find-before-send, and, on a reserved step, a fresh
		// mandate; the spent one never releases a second send.
		cc, _ := a.Case(item.CaseID)
		if item.IntentKey != "" {
			in, err := a.ledger.Transition(item.IntentKey, func(x *core.Intent) {
				x.State = core.IntentRetry
				x.Note = "manual retry ordered by " + userID
			})
			if err != nil {
				return err
			}
			if reserved && a.foundStanding(cc, def, in) {
				return nil
			}
		}
		if reserved {
			a.createApproval(cc, def)
			return nil
		}
		a.setStep(item.CaseID, item.StepID, core.StepRunning, "agent:dispatcher", true, "", "retry ordered by "+userID)
		go a.runEffect(cc, def)
	case "cancelled":
		a.setStep(item.CaseID, item.StepID, core.StepSkipped, userID, true, "", "cancelled: "+note)
		a.Evaluate(item.CaseID)
	default:
		return fmt.Errorf("unknown resolution")
	}
	return nil
}

// ---------------------------------------------------------------- intake

// StartResignation opens a case from the employee's confirmed summary. The
// confirmation click is the tender; a model never decides the date.
func (a *App) StartResignation(empID, requestedLWD string) (string, error) {
	emp, ok := a.Employee(empID)
	if !ok {
		return "", fmt.Errorf("unknown employee")
	}
	if c, ok := a.CaseForEmployee(empID); ok && c.Status == core.CaseOpen {
		return c.ID, fmt.Errorf("an exit case is already open for %s", emp.Name)
	}
	p, ok := a.PackageByName("exits")
	if !ok || !p.Active {
		return "", fmt.Errorf("the exits package is not active")
	}
	id := fmt.Sprintf("EXIT-%04d", a.next("case"))
	c := core.Case{
		ID: id, Package: "exits", EmployeeID: empID, Status: core.CaseOpen,
		OpenedAt: time.Now().UTC(), TenderDate: fdate(time.Now()),
		RequestedLWD: requestedLWD, Steps: map[string]*core.StepState{},
	}
	for _, s := range p.Manifest.Steps {
		c.Steps[s.ID] = &core.StepState{ID: s.ID, N: s.N, Status: core.StepPending}
	}
	if err := a.emit(core.Receipt{
		CaseID: id, Action: "case.opened", ActorType: "human", ActorID: empID,
		Data: map[string]any{"case": c, "note": "resignation tendered in web chat; summary confirmed by the employee"},
	}); err != nil {
		return "", err
	}
	// The agent executes intake; the employee's confirm click is its
	// input (the tender), so the step itself counts as automated.
	a.setStep(id, "intake", core.StepDone, "agent:intake", false, "",
		"tender confirmed by the employee in chat")
	a.Evaluate(id)
	return id, nil
}

// ---------------------------------------------------------------- rule & agent impls

func (a *App) runImpl(caseID string, def StepDef) {
	c, _ := a.Case(caseID)
	if c == nil {
		return
	}
	emp, _ := a.Employee(c.EmployeeID)
	fail := func(err error) {
		a.openInDoubt(caseID, def.ID, "", "hrops", def.Impl+": "+err.Error(), nil)
	}
	update := func(facts map[string]any) {
		_ = a.emit(core.Receipt{
			CaseID: caseID, StepID: def.ID, Action: "case.updated", ActorType: "agent",
			ActorID: def.Impl, Data: map[string]any{"facts": facts},
		})
	}
	onboarding := c.Package == "onboarding"
	switch def.Impl {
	case "records_check":
		if onboarding {
			// Pre-hire guard: the directory must NOT already know this
			// address. Verified against the target's own records.
			ok, sum, factsMap := a.onboardingRecordsCheck(emp)
			update(map[string]any{"records": factsMap})
			if !ok {
				a.openInDoubt(caseID, def.ID, "", "hrops", sum, nil)
				return
			}
			a.markStepDone(caseID, def, "agent:records_check", false, "", sum)
			return
		}
		sum, factsMap := a.recordsCheck(emp)
		update(map[string]any{"records": factsMap})
		a.markStepDone(caseID, def, "agent:records_check", false, "", sum)
	case "disclosure_screen":
		// POSH / grievance keywords route only; the text itself is sealed
		// (kept out of receipts; a hash stands in).
		text := factStr(c, "intake_text")
		flag := containsAny(strings.ToLower(text), []string{"harass", "posh", "grievance", "whistle", "complaint"})
		if flag {
			_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "disclosure.routed",
				ActorType: "agent", ActorID: def.Impl,
				Data: map[string]any{"routed_to": "ICC / grievance officer", "text_hash": core.Hash([]byte(text)),
					"note": "route only; Counterfoil never decides these (RSV-5)"}})
			update(map[string]any{"sealed": true})
			_ = a.emit(core.Receipt{CaseID: caseID, Action: "case.updated", ActorType: "agent",
				ActorID: def.Impl, Data: map[string]any{"sealed": true}})
		}
		a.markStepDone(caseID, def, "agent:disclosure_screen", false, "",
			map[bool]string{true: "disclosure routed, text sealed", false: "no disclosure found"}[flag])
	case "notice_calc":
		nf, err := a.rules.ComputeNotice(emp, c.TenderDate, c.RequestedLWD)
		if err != nil {
			fail(err)
			return
		}
		update(map[string]any{"notice": nf})
		a.markStepDone(caseID, def, "agent:notice_calc", false, "",
			fmt.Sprintf("notice %dd; earliest LWD %s", nf.NoticeDays, nf.EarliestLWD))
	case "kit_rule":
		facts, note := a.kitRule(c)
		update(facts)
		a.markStepDone(caseID, def, "agent:kit_rule", false, "", note)
	case "approval_pack":
		// The fact sheet is assembled by code from typed facts. A model
		// may later phrase it; it can never add or change a number.
		a.markStepDone(caseID, def, "agent:approval_pack", false, "", "fact sheet assembled from typed facts")
	case "confirm_clocks":
		ffEligible := false
		if ff, ok := asJSON[FFFacts](c.Facts["ff"]); ok {
			ffEligible = ff.GratuityEligible
		} else {
			join, err := parseDate(emp.JoinDate)
			if err == nil && c.BoundLWD != "" {
				if lwd, err := parseDate(c.BoundLWD); err == nil {
					years := lwd.Sub(join).Hours() / 24 / 365.25
					ffEligible = years >= a.rules.Gratuity.MinYears
				}
			}
		}
		if err := a.startClocks(caseID, emp, c.BoundLWD, ffEligible); err != nil {
			fail(err)
			return
		}
		if err := a.startAssetClock(c); err != nil {
			fail(err)
			return
		}
		a.notifyEmployee(c, emp)
		a.markStepDone(caseID, def, "agent:confirm_clocks", false, "",
			"employee informed; statutory clocks started from "+c.BoundLWD)
	case "clearance":
		if onboarding {
			okAll, sum := a.day1Check(c)
			update(map[string]any{"day1": sum})
			if !okAll {
				a.openInDoubt(caseID, def.ID, "", "hrops", sum, nil)
				return
			}
			a.markStepDone(caseID, def, "agent:day1_check", false, core.EvAttributed, sum)
			return
		}
		okAll, sum := a.accessReadBack(c)
		update(map[string]any{"clearance": sum})
		if !okAll {
			a.openInDoubt(caseID, def.ID, "", "hrops", "read-back after the last working day failed: "+sum, nil)
			return
		}
		a.markStepDone(caseID, def, "agent:clearance", false, core.EvObserved, sum)
	case "ff_compute":
		buyout := c.Buyout
		nf, _ := asJSON[NoticeFacts](c.Facts["notice"])
		buyAmt := factFloat(c, "buyout_amount")
		if buyAmt == 0 {
			buyAmt = nf.BuyoutAmount
		}
		ff, err := a.rules.ComputeFF(emp, c.BoundLWD, buyout, buyAmt)
		if err != nil {
			fail(err)
			return
		}
		update(map[string]any{"ff": ff, "ff_total": ff.Total, "ff_period": ff.Period})
		a.markStepDone(caseID, def, "agent:ff_compute", false, "",
			// No amount in the note: a step's note shows to every role that
			// sees the case; the amounts stay in the facts (case.ff).
			fmt.Sprintf("final settlement computed (%d lines, each cited); amounts on the settlement page", len(ff.Lines)))
	case "admin_row":
		a.adminRowCheck(caseID, def)
	case "payroll_status":
		a.payrollStatusCheck(caseID, def)
	case "esign_watch":
		a.watchEnvelope(caseID, def)
	case "esign_document":
		a.fetchSignedDocument(caseID, def)
	case "deadline_monitor":
		// Completes when every clock for the case is closed. A journey
		// that declares no clocks has nothing to watch — done, and says so.
		obs := a.ObligationsFor(caseID)
		open := 0
		for _, ob := range obs {
			if ob.Status != core.ClockClosed {
				open++
			}
		}
		switch {
		case len(obs) == 0:
			a.markStepDone(caseID, def, "agent:deadline_monitor", false, "",
				"no statutory clocks declared for this journey")
		case open == 0:
			a.markStepDone(caseID, def, "agent:deadline_monitor", false, "", "every clock closed on evidence")
		default:
			a.setStep(caseID, def.ID, core.StepRunning, "agent:deadline_monitor", false, "",
				fmt.Sprintf("%d clock(s) still open", open))
		}
	}
}

func containsAny(s string, keys []string) bool {
	for _, k := range keys {
		if strings.Contains(s, k) {
			return true
		}
	}
	return false
}

func (a *App) notifyEmployee(c *core.Case, emp core.Employee) {
	lwd := FDisplay(c.BoundLWD)
	msg := fmt.Sprintf("Your resignation is accepted. Last working day: %s.", lwd)
	if c.Buyout {
		msg += fmt.Sprintf(" The notice shortfall is bought out (₹%.0f, recovered in your final settlement).", factFloat(c, "buyout_amount"))
	}
	msg += " Your final wages clock has started: only the payroll system's own record can close it."
	a.AddChat(ChatMsg{CaseID: c.ID, From: "counterfoil", Text: msg})
	_ = a.emit(core.Receipt{CaseID: c.ID, Action: "message.sent", ActorType: "agent",
		ActorID: "notifier", Data: map[string]any{"to": emp.ID, "text_hash": core.Hash([]byte(msg)),
			"channel": "web chat"}})
}

// recordsCheck reads the target stand-ins (reads only) and reconciles them
// against the HR record.
func (a *App) recordsCheck(emp core.Employee) (string, map[string]any) {
	facts := map[string]any{}
	var notes []string
	if rec, err := a.mockGet("/directory/users/" + emp.Email); err == nil {
		facts["directory_status"] = str(rec, "status")
		notes = append(notes, "directory: "+str(rec, "status"))
	} else {
		notes = append(notes, "directory: unreachable")
	}
	if rec, err := a.mockGet("/cards/cards/" + emp.CardID); err == nil {
		facts["card_status"] = str(rec, "status")
		notes = append(notes, "card "+emp.CardID+": "+str(rec, "status"))
	} else {
		notes = append(notes, "card: unreachable")
	}
	facts["assets"] = strings.Join(emp.Assets, ", ")
	notes = append(notes, "assets on record: "+strings.Join(emp.Assets, ", "))
	sum := strings.Join(notes, " · ")
	facts["summary"] = sum
	return sum, facts
}

func (a *App) maybeCloseCase(caseID string) {
	c, ok := a.Case(caseID)
	if !ok || c.Status != core.CaseOpen {
		return
	}
	m, _, ok := a.caseManifest(c)
	if !ok {
		return
	}
	for _, s := range m.Steps {
		if s.ID == "close" || s.Trigger != "" {
			continue
		}
		st := c.Steps[s.ID]
		if st == nil {
			return
		}
		if st.Status == core.StepDone || (st.Status == core.StepSkipped && s.Optional) {
			continue
		}
		return
	}
	// Leaver-closure statement, computed from receipts.
	issued, revoked, probes := 0, 0, 0
	for _, r := range a.Receipts(0, caseID) {
		switch r.Action {
		case "effect.readback":
			revoked++
		case "effect.refused":
			probes++
		case "document.issued", "payment.released":
			issued++
		}
	}
	st := c.Steps["close"]
	if st != nil && st.Status == core.StepPending {
		_ = a.emit(core.Receipt{CaseID: caseID, StepID: "close", Action: "case.closed",
			ActorType: "agent", ActorID: "kernel",
			Data: map[string]any{"statement": fmt.Sprintf(
				"%d effects issued or released, %d confirmed by read-back, %d refusals on record",
				issued, revoked, probes), "retention": retentionFor(c.Package)}})
		a.setStep(caseID, "close", core.StepDone, "agent:kernel", false, "internal", "case closed")
	}
}

// StepDefs returns the ordered step definitions for a case's package.
func (a *App) StepDefs(c *core.Case) []StepDef {
	m, _, ok := a.caseManifest(c)
	if !ok {
		return nil
	}
	defs := make([]StepDef, len(m.Steps))
	copy(defs, m.Steps)
	sort.Slice(defs, func(i, j int) bool { return defs[i].N < defs[j].N })
	return defs
}

// retentionFor names the retention class of a closed case's records.
func retentionFor(pkg string) string {
	switch pkg {
	case "offers":
		return "offer records (policy)"
	case "exits":
	default:
		return pkg + " records (policy)"
	}
	return "exit-records, 8 years (policy)"
}
