// The second service line, live: onboarding runs on the same kernel —
// same gate, same ledger, same read-back, same receipts — proving the
// platform claim with a journey, not a sentence. Opening a case here is
// refused until the package has passed `cfoil check` and been activated
// by two named people.
package kernel

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// OfferInput is what HR enters from a signed offer. Typed, validated —
// a model never fills these.
type OfferInput struct {
	Name         string
	Email        string
	Title        string
	ManagerID    string
	Location     string
	JoiningDate  string // YYYY-MM-DD
	MonthlyGross float64
}

// StartOnboarding mints the candidate's employee record from a signed
// offer entered by HR and opens a joiner case on the same journey an HRIS
// joiner takes. byUserID is the HR person entering the offer; their name
// goes on the intake receipt. The email entered is the candidate's own
// address: the work account gets its name from the naming rule.
func (a *App) StartOnboarding(byUserID string, in OfferInput) (string, error) {
	p, ok := a.PackageByName("onboarding")
	if !ok {
		return "", fmt.Errorf("no onboarding package on this instance")
	}
	if !p.Active {
		return "", fmt.Errorf("REFUSED: the onboarding package is not active — run its admission check and activate it with two named people (Controls & drills)")
	}
	in.Name = strings.TrimSpace(in.Name)
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.Title = strings.TrimSpace(in.Title)
	if in.Name == "" || in.Email == "" || in.Title == "" {
		return "", fmt.Errorf("name, email and title are required")
	}
	if _, err := strictEmail(in.Email); err != nil {
		return "", fmt.Errorf("email is %v", err)
	}
	if in.MonthlyGross <= 0 {
		return "", fmt.Errorf("monthly gross must be a positive amount")
	}
	jd, err := parseDate(in.JoiningDate)
	if err != nil {
		return "", fmt.Errorf("joining date: %w", err)
	}
	if jd.Before(a.today()) {
		return "", fmt.Errorf("joining date %s is in the past", in.JoiningDate)
	}
	if _, ok := a.Employee(in.ManagerID); !ok {
		return "", fmt.Errorf("unknown manager %q", in.ManagerID)
	}
	for _, e := range a.Employees() {
		if strings.EqualFold(e.Email, in.Email) {
			return "", fmt.Errorf("an employee record already holds %s (%s)", in.Email, e.ID)
		}
	}
	n := a.next("employee")
	id := fmt.Sprintf("ONB-%04d", a.next("case"))
	err = a.OpenJoinerCase(JoinerInput{
		CaseID: id, EmployeeID: fmt.Sprintf("EMP-%04d", 2000+n), Name: in.Name, PersonalEmail: in.Email,
		Title: in.Title, ManagerID: in.ManagerID, Location: in.Location, DOJ: in.JoiningDate,
		MonthlyGross: in.MonthlyGross, ContractType: "Employee", Source: "signed offer", ByUserID: byUserID,
		Facts: map[string]any{"offer_title": in.Title, "offer_gross_inr": in.MonthlyGross, "manager_id": in.ManagerID},
	})
	if err != nil {
		return "", err
	}
	return id, nil
}

// JoinerInput is what a joiner case opens from: an HRIS record or an offer
// entered by HR. Typed and validated; a model never fills these.
type JoinerInput struct {
	CaseID        string
	EmployeeID    string // Associate ID for HRIS joiners
	Name          string
	PersonalEmail string // kept in the contacts side store, never in receipts
	Title         string
	ManagerID     string
	Location      string
	DOJ           string // YYYY-MM-DD
	MonthlyGross  float64
	Band          string
	L1Unit        string
	ContractType  string
	Source        string         // "hris" | "signed offer" | ...
	HRISKey       string         // the intake event that opened the case
	ByUserID      string         // the HR person, when a person entered it
	Facts         map[string]any // extra facts for the case
}

// contactRecord is one entry of the contacts side store: personal contact
// details stay out of the exportable receipts; the receipt carries a hash.
type contactRecord struct {
	EmployeeID    string `json:"employee_id"`
	CaseID        string `json:"case_id,omitempty"` // set for an offer's signer address: bound to that case only
	PersonalEmail string `json:"personal_email"`
	// Dropped takes an address back off file (a grant that was unwound).
	Dropped bool `json:"dropped,omitempty"`
}

// OpenJoinerCase opens a joiner case. A case that already exists is left
// as it is (A3: the same joiner seen twice opens one case).
func (a *App) OpenJoinerCase(in JoinerInput) error {
	p, ok := a.PackageByName("onboarding")
	if !ok || !p.Active {
		return fmt.Errorf("REFUSED: the onboarding package is not active")
	}
	if a.joinerRules() == nil {
		return fmt.Errorf("no joiner rules loaded (rules/joiners.json)")
	}
	if _, exists := a.Case(in.CaseID); exists {
		return nil
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.CaseID == "" || in.EmployeeID == "" || in.Name == "" {
		return fmt.Errorf("a joiner needs a case id, an employee id and a name")
	}
	if _, err := parseDate(in.DOJ); err != nil {
		return fmt.Errorf("date of joining: %w", err)
	}
	in.PersonalEmail = strings.ToLower(strings.TrimSpace(in.PersonalEmail))
	if in.PersonalEmail != "" {
		if _, err := strictEmail(in.PersonalEmail); err != nil {
			return fmt.Errorf("%w: the personal address is %v", ErrJoinerRefused, err)
		}
		if owner := a.contactOwner(in.PersonalEmail); owner != "" && owner != in.EmployeeID {
			return fmt.Errorf("%w: possible duplicate record: the personal address is already on file for %s", ErrJoinerRefused, owner)
		}
		for _, e := range a.Employees() {
			if strings.EqualFold(e.Email, in.PersonalEmail) {
				return fmt.Errorf("%w: possible duplicate record: %s is the work address of %s", ErrJoinerRefused, in.PersonalEmail, e.ID)
			}
		}
	}
	actorType, actorID := "system", "intake"
	if in.ByUserID != "" {
		actorType, actorID = "human", in.ByUserID
	}
	if _, known := a.Employee(in.EmployeeID); !known {
		upn, err := a.assignUPN(in.EmployeeID, in.Name)
		if err != nil {
			return err
		}
		emp := core.Employee{
			ID: in.EmployeeID, Name: in.Name, Email: upn, Title: in.Title,
			ManagerID: in.ManagerID, Location: in.Location, JoinDate: in.DOJ, MonthlyGross: in.MonthlyGross,
		}
		data := map[string]any{"employee": emp, "note": "joiner record opened from " + in.Source}
		if in.PersonalEmail != "" {
			if err := a.contacts.Append(contactRecord{EmployeeID: emp.ID, PersonalEmail: in.PersonalEmail}); err != nil {
				return err
			}
			data["personal_email_hash"] = core.Hash([]byte(in.PersonalEmail))
		}
		if err := a.emit(core.Receipt{Action: "employee.created", ActorType: actorType, ActorID: actorID, Data: data}); err != nil {
			return err
		}
	}
	facts := map[string]any{
		"joining_date": in.DOJ, "band": in.Band, "l1_unit": in.L1Unit,
		"contract_type": in.ContractType, "source": in.Source,
	}
	doj, _ := parseDate(in.DOJ)
	if doj.Before(a.today()) {
		// A7: late joiner. Every dated step is already due, so all of it
		// runs at once, but only after HR Ops confirms.
		facts["late_joiner"] = true
	}
	workday, why := a.cal().IsWorkingDay(doj)
	if !workday {
		facts["doj_non_working"] = why
	}
	emp, _ := a.Employee(in.EmployeeID)
	rehire := a.oldAccount(emp)
	if rehire != "" {
		facts["rehire_account_status"] = rehire
	}
	for k, v := range in.Facts {
		facts[k] = v
	}
	c := core.Case{
		ID: in.CaseID, Package: "onboarding", EmployeeID: in.EmployeeID, Status: core.CaseOpen,
		OpenedAt: time.Now().UTC(), Steps: map[string]*core.StepState{}, Facts: facts,
	}
	for _, s := range p.Manifest.Steps {
		c.Steps[s.ID] = &core.StepState{ID: s.ID, N: s.N, Status: core.StepPending}
	}
	data := map[string]any{"case": c, "note": "joiner case opened from " + in.Source}
	if in.HRISKey != "" {
		data["hris_key"] = in.HRISKey
	}
	if err := a.emit(core.Receipt{CaseID: c.ID, Action: "case.opened", ActorType: actorType, ActorID: actorID, Data: data}); err != nil {
		return err
	}
	if !workday {
		// A6: flag to HR; the case runs on, its clocks on working days.
		it := core.InDoubtItem{
			ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), CaseID: c.ID, OwnerRole: "hrops", Open: true,
			Created: time.Now().UTC(),
			Reason: fmt.Sprintf("date of joining %s is not a working day in the %s calendar (%s): confirm the date with HR",
				in.DOJ, a.cal().Name, why),
		}
		if err := a.emit(core.Receipt{CaseID: c.ID, Action: "indoubt.opened", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"item": it, "reason": it.Reason}}); err != nil {
			return err
		}
	}
	if rehire != "" {
		// A11: never re-enable an old account or create a second one on a
		// guess; HR Ops decides.
		a.openInDoubt(c.ID, "account", "", "hrops", fmt.Sprintf(
			"possible rehire: the directory already holds an account for %s (%s, status %s); decide whether to re-enable it or create a new one",
			emp.ID, emp.Email, rehire), nil)
	}
	who := "the HRIS"
	if in.ByUserID != "" {
		who = a.userName(in.ByUserID)
	}
	a.setStep(c.ID, "intake", core.StepDone, "agent:intake", false, "", "joiner case opened from "+in.Source+" ("+who+")")
	a.Evaluate(c.ID)
	return nil
}

// ErrJoinerRefused marks a joiner that cannot be opened as given; a person
// must look (it is not retried).
var ErrJoinerRefused = errors.New("joiner refused")

// assignUPN gives a joiner a work address no one else holds: the naming
// rule's address, else the next numeric suffix (spec A8). An address held
// by the same employee id is theirs. Addresses on file and, when it can be
// read, the directory's own records are checked; the directory also
// refuses an address that is taken.
func (a *App) assignUPN(empID, name string) (string, error) {
	local := a.joinerRules().UPNLocal(name)
	if local == "" {
		return "", fmt.Errorf("%w: the name %q gives no usable work address under the naming rule", ErrJoinerRefused, name)
	}
	for n := 1; n <= 99; n++ {
		cand := local + "@" + a.joinerRules().UPNDomain
		if n > 1 {
			cand = fmt.Sprintf("%s%d@%s", local, n, a.joinerRules().UPNDomain)
		}
		if !a.upnTaken(cand, empID) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("%w: no free work address for %q", ErrJoinerRefused, name)
}

func (a *App) upnTaken(upn, empID string) bool {
	for _, e := range a.Employees() {
		if strings.EqualFold(e.Email, upn) && e.ID != empID {
			return true
		}
	}
	if a.cfg.MocksURL == "" {
		return false
	}
	rec, found, err := a.LiveDirectoryLookup(upn)
	return err == nil && found && str(rec, "employee_id") != empID
}

// contactOwner returns the employee id holding a personal address in the
// contacts store, or "".
func (a *App) contactOwner(email string) string {
	// Ownership is the set of live (employee, case) records holding the
	// address: a drop takes back only its own (employee, case) record, and
	// the address is free only when no live record remains.
	recs, _ := core.ReadAll[contactRecord](a.contacts.Path())
	type holder struct{ emp, caseID string }
	var live []holder
	for _, r := range recs {
		if !strings.EqualFold(r.PersonalEmail, email) {
			continue
		}
		h := holder{r.EmployeeID, r.CaseID}
		i := slices.Index(live, h)
		switch {
		case r.Dropped && i >= 0:
			live = slices.Delete(live, i, i+1)
		case !r.Dropped && i < 0:
			live = append(live, h)
		}
	}
	if len(live) == 0 {
		return ""
	}
	return live[0].emp
}

// personalEmail reads a joiner's personal address from the contacts store.
// An offer's signer address is bound to its case and is not read here.
func (a *App) personalEmail(empID string) string {
	recs, _ := core.ReadAll[contactRecord](a.contacts.Path())
	out := ""
	for _, r := range recs {
		if r.EmployeeID == empID && r.CaseID == "" && !r.Dropped {
			out = r.PersonalEmail
		}
	}
	return out
}

// kitRule proposes the default kit from rules/joiners.json and records the
// contract type's eligibility (S13). No match proposes nothing: HR Ops
// chooses (A9).
func (a *App) kitRule(c *core.Case) (map[string]any, string) {
	ct := factStr(c, "contract_type")
	jr := a.joinersFor(c.ID) // the kit rules the case opened with
	el, listed := jr.EligibilityFor(ct)
	facts := map[string]any{"eligible_kit": el.Kit, "eligible_account": el.Account, "eligibility_listed": listed}
	var note string
	switch k, ok := jr.MatchKit(factStr(c, "band"), factStr(c, "l1_unit"), ct); {
	case !el.Kit:
		facts["kit_proposal"] = "none"
		note = fmt.Sprintf("contract type %q is not eligible for a kit (rules/joiners.json); HR Ops confirms", ct)
	case ok:
		facts["kit_proposal"] = k.ID
		note = fmt.Sprintf("default kit %s (%s) from the kit rules; HR Ops confirms", k.ID, k.Title)
	default:
		facts["kit_proposal"] = ""
		note = fmt.Sprintf("no kit rule matches band %q, unit %q, contract type %q: HR Ops chooses the kit (never guessed)",
			factStr(c, "band"), factStr(c, "l1_unit"), ct)
	}
	if !listed {
		note += fmt.Sprintf("; contract type %q is not listed, default eligibility applied", ct)
	}
	facts["kit_note"] = note
	return facts, note
}

// ConfirmKit is HR Ops confirming the kit: the proposal when kitID is
// empty, otherwise the kit named (a rule kit, or "none").
func (a *App) ConfirmKit(taskID, userID, kitID string) error {
	t, ok := a.taskByID(taskID)
	if !ok || !t.Open {
		return fmt.Errorf("no open task %s", taskID)
	}
	if def, _ := a.stepDef(t.CaseID, t.StepID); def.Impl != "kit_confirm" {
		return fmt.Errorf("task %s is not a kit confirmation", taskID)
	}
	if err := a.mayActOnTask(*t, userID); err != nil {
		return err
	}
	c, _ := a.Case(t.CaseID)
	if kitID == "" {
		kitID = factStr(c, "kit_proposal")
	}
	if kitID == "" {
		return fmt.Errorf("no kit rule matched this joiner: choose a kit from the rules")
	}
	k, ok := a.joinersFor(c.ID).Kit(kitID)
	if !ok {
		return fmt.Errorf("unknown kit %q (rules/joiners.json)", kitID)
	}
	if k.ID != "none" && c.Facts["eligible_kit"] == false {
		return fmt.Errorf("contract type %q is not eligible for a kit (rules/joiners.json)", factStr(c, "contract_type"))
	}
	if err := a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "case.updated", ActorType: "human", ActorID: userID,
		Data: map[string]any{"facts": map[string]any{"kit": k.ID, "kit_title": k.Title, "kit_confirmed_by": userID}},
	}); err != nil {
		return err
	}
	return a.completeTask(taskID, userID, "kit "+k.ID)
}

// eligible reports whether a step's requirement holds for the case.
func (a *App) eligible(c *core.Case, req string) (bool, string) {
	switch req {
	case "kit":
		if c.Facts["eligible_kit"] != true {
			return false, fmt.Sprintf("not eligible for a kit (contract type %q)", factStr(c, "contract_type"))
		}
		if factStr(c, "kit") == "none" {
			return false, "HR Ops chose no kit"
		}
	case "account":
		if c.Facts["eligible_account"] != true {
			return false, fmt.Sprintf("not eligible for an account (contract type %q)", factStr(c, "contract_type"))
		}
	case "milestone_mail":
		if factStr(c, "kind") != "mail" {
			return false, "a digest case sends no mail"
		}
	case "milestone_digest":
		if factStr(c, "kind") != "digest" {
			return false, "a greeting case posts no digest"
		}
	}
	return true, ""
}

// onboardingRecordsCheck is the pre-hire duplicate guard: a joiner must
// NOT already hold a directory account. Absence counts only when the
// directory itself says 404; an unreachable directory is UNKNOWN and
// goes to a person — this check fails closed, like everything here.
func (a *App) onboardingRecordsCheck(emp core.Employee) (ok bool, summary string, facts map[string]any) {
	facts = map[string]any{"email": emp.Email}
	rec, found, err := a.LiveDirectoryLookup(emp.Email)
	switch {
	case err != nil:
		sum := fmt.Sprintf("the directory could not be read (%v) — absence of a duplicate cannot be verified; a person must check before the offer proceeds", err)
		facts["directory"], facts["summary"] = "unknown: target unreachable", sum
		return false, sum, facts
	case found:
		sum := fmt.Sprintf("an account for %s already exists in the directory (status %v) — possible duplicate hire",
			emp.Email, rec["status"])
		facts["directory"], facts["summary"] = rec, sum
		return false, sum, facts
	default:
		sum := fmt.Sprintf("the directory's own reply confirms no account for %s — no duplicate hire; payroll id %s reserved",
			emp.Email, emp.PayrollID)
		facts["directory"], facts["summary"] = "no existing account (target-confirmed 404)", sum
		return true, sum, facts
	}
}

// day1Check (spec §5A step 7) re-checks readiness on DOJ-1 against each
// system's own record, not against stored evidence: every provisioning
// effect the joiner is eligible for is read back again through its bound
// adapter, by the step's current intent. After a DOJ change that is the
// intent carrying the latest values (the ticket update, the account
// disable), never a create intent those values superseded. Applied at the
// evidence the step requires is ready; not applied or unknown is not.
func (a *App) day1Check(c *core.Case) (ok bool, summary string) {
	need := []string{"it_ticket", "account", "welcome_mail"}
	var bad, skipped []string
	for _, id := range need {
		st := c.Steps[id]
		if st != nil && st.Status == core.StepSkipped {
			skipped = append(skipped, id)
			continue
		}
		if st == nil || st.Status != core.StepDone {
			ev := "missing"
			if st != nil {
				ev = string(st.Status)
			}
			bad = append(bad, id+" ("+ev+")")
			continue
		}
		if why := a.rereadStep(c, id); why != "" {
			bad = append(bad, id+" ("+why+")")
		}
	}
	if len(bad) > 0 {
		return false, "not ready: " + strings.Join(bad, ", ")
	}
	sum := "ticket, account and joining mail re-read in each system's own records on the day before joining (attributed)"
	if len(skipped) > 0 {
		sum += "; not applicable: " + strings.Join(skipped, ", ")
	}
	return true, sum
}

// rereadStep reads a provisioning step's target again through its current
// intent and returns why it is not ready, or "" when it is.
func (a *App) rereadStep(c *core.Case, stepID string) string {
	cur := firstNonEmpty(factStr(c, "current:"+stepID), stepID)
	var in core.Intent
	found := false
	for _, x := range a.ledger.All() { // ordered by last update
		if x.CaseID == c.ID && x.StepID == cur {
			in, found = x, true
		}
	}
	if !found {
		return "no intent on record for " + cur
	}
	def, ok := a.stepDef(c.ID, cur)
	if !ok || def.Effect == nil {
		return "no effect step " + cur
	}
	verdict, evidence, _, note := a.readBackWithLag(in, def)
	switch {
	case verdict != adapters.StateApplied:
		return fmt.Sprintf("re-read %s: %s: %s", cur, verdict, note)
	case !evidenceAtLeast(evidence, def.Effect.RequiredEvidence):
		return fmt.Sprintf("re-read %s: evidence %s below %s", cur, evidence, def.Effect.RequiredEvidence)
	}
	return ""
}

// SurveyRecord is one submission in the survey side store. Like chat,
// the text itself never enters the receipts: the receipt carries the
// field names and a hash, and this record is what the hash commits to.
type SurveyRecord struct {
	CaseID  string            `json:"case_id"`
	StepID  string            `json:"step_id"`
	TaskID  string            `json:"task_id"`
	UserID  string            `json:"user_id"`
	Answers map[string]string `json:"answers"`
	TS      time.Time         `json:"ts"`
}

// SubmitSurvey stores the answers in the survey side store and puts a
// receipt on the case committing to them — fields and hash only, so
// personal text stays out of the exportable chain.
func (a *App) SubmitSurvey(taskID, userID string, answers map[string]string) error {
	t, ok := a.taskByID(taskID)
	if !ok || !t.Open {
		return fmt.Errorf("no open task %s", taskID)
	}
	clean := map[string]string{}
	fields := make([]string, 0, len(answers))
	for k, v := range answers {
		if v = strings.TrimSpace(v); v != "" {
			clean[k] = v
			fields = append(fields, k)
		}
	}
	sort.Strings(fields)
	rec := SurveyRecord{CaseID: t.CaseID, StepID: t.StepID, TaskID: taskID,
		UserID: userID, Answers: clean, TS: time.Now().UTC()}
	if err := a.svy.Append(rec); err != nil {
		return err
	}
	canon := map[string]any{}
	for k, v := range clean {
		canon[k] = v
	}
	if err := a.emit(core.Receipt{
		CaseID: t.CaseID, StepID: t.StepID, Action: "survey.submitted",
		ActorType: "human", ActorID: userID,
		Data: map[string]any{"task_id": taskID, "fields": fields,
			"answers_hash": core.MustHashCanon(canon),
			"note":         "answers held in the survey store; the hash commits to them — personal text stays out of the receipts"},
	}); err != nil {
		return err
	}
	return a.CompleteTask(taskID, userID, "survey submitted — answers committed by hash")
}

func (a *App) taskByID(id string) (*core.Task, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.tasks[id]
	if !ok {
		return nil, false
	}
	cp := *t
	return &cp, true
}
