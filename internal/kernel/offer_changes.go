package kernel

// Journey B after the envelope is out (spec §5B "declined, voided or
// expired", B5, B6, B8, B11). Every change to an offer in flight is an
// RSV-2 decision by HR Admin, requested by HR Ops:
//   - withdrawn (B8): the live envelope is voided under its own mandate,
//     then the case closes; a candidate who signs first sends the case in
//     doubt to its named HR owner.
//   - revised (B11): the new document is rendered, the old envelope is
//     voided under its own mandate, and the new document needs a new
//     mandate before a new envelope goes out.
//   - bounced (B6): HR Ops fixes the address and the SAME envelope is
//     corrected under its own mandate.
// Declined and expired envelopes (B5) go to the named owner with the
// reason and are never retried; they need no void.

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/core"
)

// envelopeLive reports whether an envelope status can still be signed.
func envelopeLive(status string) bool {
	switch status {
	case "sent", "delivered", "created":
		return true
	}
	return false
}

// openOffer returns an open offer case for a change by HR Ops.
func (a *App) openOffer(caseID, byUserID string) (*core.Case, error) {
	if err := a.offerMaker(byUserID); err != nil {
		return nil, err
	}
	c, ok := a.Case(caseID)
	if !ok || c.Package != "offers" || c.Status != core.CaseOpen {
		return nil, fmt.Errorf("no open offer %s", caseID)
	}
	if p := factStr(c, "pending_action"); p != "" {
		return nil, fmt.Errorf("REFUSED: %s already has a %s waiting for HR Admin", caseID, p)
	}
	return c, nil
}

// envelopeOut reports whether the case's envelope has been created.
func envelopeOut(c *core.Case) bool {
	return factStr(c, "envelope_id") != ""
}

// startChange opens the RSV-2 approval for a triggered step instance.
func (a *App) startChange(caseID, stepID string) error {
	def, ok := a.stepDef(caseID, stepID)
	if !ok {
		return fmt.Errorf("the offers package has no step %s", stepID)
	}
	a.newChangeRound(caseID, stepID)
	c, _ := a.Case(caseID)
	a.createApproval(c, def)
	return nil
}

// isOfferChangeStep reports whether a step is an offer change (a void or
// an address correction).
func isOfferChangeStep(stepID string) bool {
	return strings.HasPrefix(stepID, "void@") || strings.HasPrefix(stepID, "correct@")
}

// newChangeRound gives a change step a new round when it already has an
// intent in the ledger, so a fresh approval's dispatch is a new intent and
// never the earlier, unsettled one.
func (a *App) newChangeRound(caseID, stepID string) {
	n := 0
	for _, in := range a.ledger.All() {
		if in.CaseID == caseID && in.StepID == stepID {
			n++
		}
	}
	if n == 0 {
		return
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: stepID, Action: "case.updated", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"facts": map[string]any{"round:" + stepID: strconv.Itoa(n + 1)}}})
}

// resolveOfferChange resolves an in-doubt item on an offer change step. A
// change that did not land is never confirmed or re-sent by hand: retry
// reads the envelope back and either finds our own void there, or asks HR
// Admin for a fresh approval; cancel abandons the change. An item on a
// change that is no longer pending (rejected or abandoned) is only closed.
func (a *App) resolveOfferChange(c *core.Case, item core.InDoubtItem, userID, resolution, note string) error {
	resolved := func() error {
		return a.emit(core.Receipt{CaseID: item.CaseID, StepID: item.StepID, Action: "indoubt.resolved", ActorType: "human",
			ActorID: userID, Data: map[string]any{"item_id": item.ID, "resolution": resolution, "note": note}})
	}
	if changeStep(c) != item.StepID {
		if resolution == "retry" {
			return fmt.Errorf("REFUSED: this change is no longer pending; request it again from the offer")
		}
		if err := resolved(); err != nil {
			return err
		}
		if st := c.Steps[item.StepID]; st != nil && st.Status == core.StepInDoubt {
			a.setStep(c.ID, item.StepID, core.StepSkipped, userID, true, "", "closed: the change is no longer pending")
		}
		return nil
	}
	switch resolution {
	case "cancelled":
		if err := resolved(); err != nil {
			return err
		}
		a.abandonChange(c.ID, "cancelled by "+a.userName(userID)+": "+firstNonEmpty(note, "no reason given"))
		a.Evaluate(c.ID)
		return nil
	case "retry":
	default:
		return fmt.Errorf("REFUSED: step %s is reserved (RSV-2): a change that did not land is retried through a fresh approval or cancelled, never closed by hand", item.StepID)
	}
	env := firstNonEmpty(factStr(c, "void_envelope"), factStr(c, "envelope_id"))
	rec, err := a.getEnvelope(env)
	if err != nil {
		return fmt.Errorf("the envelope could not be read back (%v); try again", err)
	}
	status := str(rec, "status")
	if strings.HasPrefix(item.StepID, "void@") && status == "voided" {
		// The void may have landed after all: ours only if it carries the
		// reference of one of this step's intents.
		for _, in := range a.ledger.All() {
			if in.CaseID != c.ID || in.StepID != item.StepID ||
				!strings.Contains(str(rec, "voidedReason"), esign.FieldRef+":"+core.Short(in.Key)) {
				continue
			}
			if err := resolved(); err != nil {
				return err
			}
			_, _ = a.ledger.Transition(in.Key, func(x *core.Intent) {
				x.State = core.IntentCommitted
				x.ExternalRef = env
				x.Evidence = core.EvAttributed
				x.Note = "read back on retry: the envelope is voided with our reference"
			})
			_ = a.emit(core.Receipt{CaseID: c.ID, StepID: item.StepID, Action: "effect.reconciled", ActorType: "agent", ActorID: "reconciler",
				Evidence: core.EvAttributed, Data: map[string]any{"action": in.Action, "intent_key": core.Short(in.Key), "external_ref": env,
					"note": "the void landed after all; nothing was sent again"}})
			a.markStepDone(c.ID, a.mustStepDef(c.ID, item.StepID), "agent:reconciler", false, core.EvAttributed, "void read back with our reference")
			a.Evaluate(c.ID)
			return nil
		}
	}
	if !envelopeLive(status) {
		return fmt.Errorf("REFUSED: envelope %s is %s in the e-signature system's record; nothing can be changed on it: cancel this change", env, status)
	}
	if err := resolved(); err != nil {
		return err
	}
	return a.startChange(c.ID, item.StepID)
}

// WithdrawOffer is HR Ops withdrawing an offer (B8). Before anything was
// released the case simply closes; with a live envelope HR Admin decides
// the void (RSV-2) and the case closes once it lands; an envelope already
// declined or expired needs no void.
func (a *App) WithdrawOffer(caseID, byUserID, reason string) error {
	c, err := a.openOffer(caseID, byUserID)
	if err != nil {
		return err
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return fmt.Errorf("a reason is required")
	}
	if st := c.Steps["approve_send"]; st != nil && st.Status == core.StepRunning {
		return fmt.Errorf("the envelope is being sent right now; withdraw once it is out")
	}
	if err := a.refuseIfCompleted(c, "withdrawal", byUserID); err != nil {
		return err
	}
	facts := map[string]any{"withdraw_reason": reason, "withdrawn_by": byUserID}
	live := envelopeOut(c) && envelopeLive(factStr(c, "envelope_status"))
	if live {
		facts["pending_action"] = "withdrawal"
		facts["void_step"] = "void@withdrawn"
		facts["void_envelope"] = factStr(c, "envelope_id")
		facts["void_reason"] = "Offer " + caseID + " withdrawn"
	}
	if err := a.emit(core.Receipt{CaseID: caseID, Action: "case.updated", ActorType: "human", ActorID: byUserID,
		Data: map[string]any{"facts": facts, "note": "offer withdrawal requested by HR Ops"}}); err != nil {
		return err
	}
	a.revokeMandates(caseID, "the offer was withdrawn")
	if live {
		return a.startChange(caseID, "void@withdrawn")
	}
	a.closeWithdrawn(caseID, byUserID)
	return nil
}

// ReviseOffer is HR Ops revising an offer that is already out (B11). The
// revised document is rendered and stored, but held as a draft: the
// terms and document in force do not change, and a new address is not on
// file, until the revision is applied. With a live envelope that is once
// HR Admin's void (RSV-2) has landed; with a declined or expired one, at
// once. Either way the revised document then needs its own mandate for a
// new envelope. A rejected void leaves the case exactly as it was.
func (a *App) ReviseOffer(caseID, byUserID string, d OfferDraft) error {
	c, err := a.openOffer(caseID, byUserID)
	if err != nil {
		return err
	}
	if !envelopeOut(c) {
		return fmt.Errorf("REFUSED: %s has not been sent; edit it instead", caseID)
	}
	if st := c.Steps["signature"]; st != nil && st.Status == core.StepDone {
		return fmt.Errorf("REFUSED: %s is already signed; a revision now is a new offer", caseID)
	}
	if err := a.refuseIfCompleted(c, "revision", byUserID); err != nil {
		return err
	}
	d.AssociateID = c.EmployeeID
	d, err = a.cleanDraft(d)
	if err != nil {
		return err
	}
	hash, draft, err := a.renderOffer(caseID, d)
	if err != nil {
		return err
	}
	if hash == factStr(c, "document_hash") {
		return fmt.Errorf("nothing changed: the document is the same")
	}
	// The revision key is never reused, even after a rejected revision, so
	// a later revision can never pick up an earlier one's address.
	seq, _ := strconv.Atoi(factStr(c, "revise_seq"))
	seq = max(seq, countRendered(a, caseID)) + 1
	round := strconv.Itoa(seq)
	if d.PersonalEmail != a.offerEmail(caseID) {
		if err := a.addressFree(caseID, c.EmployeeID, d.PersonalEmail); err != nil {
			return err
		}
		if err := a.pendingContacts.Append(pendingContact{CaseID: caseID, Step: "rev" + round, PersonalEmail: d.PersonalEmail}); err != nil {
			return err
		}
	} else {
		delete(draft, "personal_email_hash")
	}
	facts := map[string]any{"pending_action": "revision", "revise_round": round, "revise_seq": round, "revision_draft": draft, "revision_by": byUserID}
	live := envelopeLive(factStr(c, "envelope_status"))
	if live {
		facts["void_step"] = "void@rev" + round
		facts["void_envelope"] = factStr(c, "envelope_id")
		facts["void_reason"] = "Offer " + caseID + " replaced by revision " + round
	}
	if err := a.emit(core.Receipt{CaseID: caseID, StepID: "draft", Action: "case.updated", ActorType: "human", ActorID: byUserID,
		Data: map[string]any{"facts": facts, "note": "revised offer drafted by HR Ops; held until the revision is applied"}}); err != nil {
		return err
	}
	if live {
		return a.startChange(caseID, "void@rev"+round)
	}
	a.Evaluate(caseID)
	return nil
}

// addressFree refuses an address on file for someone else, or pending in
// another open offer's correction or revision.
func (a *App) addressFree(caseID, empID, email string) error {
	if owner := a.contactOwner(email); owner != "" && owner != empID {
		return fmt.Errorf("possible duplicate record: the personal address is already on file for %s", owner)
	}
	recs, _ := core.ReadAll[pendingContact](a.pendingContacts.Path())
	for _, r := range recs {
		if r.CaseID == caseID || !strings.EqualFold(r.PersonalEmail, email) {
			continue
		}
		if oc, ok := a.Case(r.CaseID); ok && oc.Status == core.CaseOpen &&
			(factStr(oc, "correct_step") == r.Step || "rev"+factStr(oc, "revise_round") == r.Step) && factStr(oc, "pending_action") != "" {
			return fmt.Errorf("possible duplicate record: the address is pending in %s's change", r.CaseID)
		}
	}
	return nil
}

// applyRevision puts a revised draft in force: a new address on file
// (checked again now), unused mandates revoked, the render receipted and
// the revised terms made the case's facts. It reports whether it applied.
func (a *App) applyRevision(c *core.Case) bool {
	round := factStr(c, "revise_round")
	draft, _ := c.Facts["revision_draft"].(map[string]any)
	by := factStr(c, "revision_by")
	refuse := func(why string) bool {
		a.abandonChange(c.ID, "revision "+round+" was not applied: "+why)
		a.toOwner(c.ID, "signature", fmt.Sprintf("revision %s was not applied: %s; draft the revision again", round, why))
		return false
	}
	// The address put on file must be the one the draft binds by hash.
	email := a.pendingEmail(c.ID, "rev"+round)
	bound := str(draft, "personal_email_hash")
	switch {
	case email != "" && core.Hash([]byte(email)) != bound:
		return refuse("the pending signer address does not match the one the revision draft binds")
	case email == "" && bound != "" && bound != factStr(c, "personal_email_hash"):
		return refuse("the signer address the revision draft binds is not pending")
	}
	if email != "" {
		a.contactMu.Lock()
		owner := a.contactOwner(email)
		var err error
		if owner == "" || owner == c.EmployeeID {
			err = a.contacts.Append(contactRecord{EmployeeID: c.EmployeeID, CaseID: c.ID, PersonalEmail: email})
		}
		a.contactMu.Unlock()
		if owner != "" && owner != c.EmployeeID {
			return refuse("its signer address is now on file for " + owner)
		}
		if err != nil {
			return false
		}
	}
	a.revokeMandates(c.ID, "the offer was revised")
	n := countRendered(a, c.ID) + 1
	_ = a.emit(core.Receipt{CaseID: c.ID, StepID: "draft", Action: "offer.rendered", ActorType: "human", ActorID: by,
		Data: map[string]any{"document_hash": draft["document_hash"], "template_version": draft["template_version"],
			"template_sha256": draft["template_sha256"], "revision": n,
			"note": "the revised document, now in force; this hash is what HR Admin approves next"}})
	_ = a.emit(core.Receipt{CaseID: c.ID, StepID: "draft", Action: "case.updated", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"facts": draft}})
	return true
}

// CorrectOfferAddress is HR Ops fixing the signer's address after a
// bounce (B6). HR Admin approves the change (RSV-2) and the same envelope
// is corrected and resent; nothing new is created.
func (a *App) CorrectOfferAddress(caseID, byUserID, email string) error {
	c, err := a.openOffer(caseID, byUserID)
	if err != nil {
		return err
	}
	if !envelopeOut(c) || !envelopeLive(factStr(c, "envelope_status")) {
		return fmt.Errorf("REFUSED: %s has no envelope awaiting signature to correct", caseID)
	}
	if factStr(c, "signer_status") != "autoresponded" {
		return fmt.Errorf("REFUSED: the email for %s has not bounced; an address is corrected only after a bounce", caseID)
	}
	email = strings.ToLower(strings.TrimSpace(email))
	if _, err := strictEmail(email); err != nil {
		return fmt.Errorf("the address is %v", err)
	}
	if email == a.offerEmail(caseID) {
		return fmt.Errorf("nothing changed: that is the address on file")
	}
	if err := a.addressFree(caseID, c.EmployeeID, email); err != nil {
		return err
	}
	n := 1
	for id := range c.Steps {
		if strings.HasPrefix(id, "correct@") {
			n++
		}
	}
	step := "correct@c" + strconv.Itoa(n)
	// The requested address is held apart from the contacts on file until
	// HR Admin grants the correction (onChangeDecided).
	if err := a.pendingContacts.Append(pendingContact{CaseID: caseID, Step: step, PersonalEmail: email}); err != nil {
		return err
	}
	if err := a.emit(core.Receipt{CaseID: caseID, Action: "case.updated", ActorType: "human", ActorID: byUserID,
		Data: map[string]any{"facts": map[string]any{"pending_action": "address correction", "correct_step": step,
			"correct_email_hash": core.Hash([]byte(email))},
			"note": "signer address correction requested by HR Ops (kept out of receipts; bound by hash)"}}); err != nil {
		return err
	}
	return a.startChange(caseID, step)
}

// pendingContact is an address correction awaiting HR Admin.
type pendingContact struct {
	CaseID        string `json:"case_id"`
	Step          string `json:"step"`
	PersonalEmail string `json:"personal_email"`
}

// pendingEmail is the address a correction or revision step requested.
// The latest record for the step counts: a dropped request is recorded
// with an empty address.
func (a *App) pendingEmail(caseID, step string) string {
	recs, _ := core.ReadAll[pendingContact](a.pendingContacts.Path())
	out := ""
	for _, r := range recs {
		if r.CaseID == caseID && r.Step == step {
			out = r.PersonalEmail
		}
	}
	return out
}

// dropPending drops the address a case's pending change requested, so it
// can never be put on file later.
func (a *App) dropPending(c *core.Case) {
	for _, step := range []string{factStr(c, "correct_step"), revStep(c)} {
		if step != "" && a.pendingEmail(c.ID, step) != "" {
			_ = a.pendingContacts.Append(pendingContact{CaseID: c.ID, Step: step})
		}
	}
}

// revStep is the pending-address key of a case's pending revision, or "".
func revStep(c *core.Case) string {
	if r := factStr(c, "revise_round"); r != "" && factStr(c, "pending_action") == "revision" {
		return "rev" + r
	}
	return ""
}

// changeStep is the step of a case's pending offer change (its void or
// correction), or "".
func changeStep(c *core.Case) string {
	if factStr(c, "pending_action") == "" {
		return ""
	}
	return firstNonEmpty(factStr(c, "void_step"), factStr(c, "correct_step"))
}

// withdrawApproval takes back an approval that was not (or not fully)
// decided: what it asked for can no longer happen. It is receipted, shows
// as withdrawn and can never be granted.
func (a *App) withdrawApproval(ap *core.Approval, why string) {
	_ = a.emit(core.Receipt{CaseID: ap.CaseID, StepID: ap.StepID, Action: "approval.withdrawn", ActorType: "system", ActorID: "kernel",
		Data: map[string]any{"approval_id": ap.ID, "reserved": ap.ReservedID, "was": string(ap.Status), "reason": why}})
}

// withdrawOpenApprovals withdraws every open approval on a case's step.
func (a *App) withdrawOpenApprovals(caseID, stepID, why string) {
	a.mu.Lock()
	var open []core.Approval
	for _, ap := range a.approvals {
		if ap.CaseID == caseID && ap.StepID == stepID && ap.Status == core.ApprovalOpen {
			open = append(open, *ap)
		}
	}
	a.mu.Unlock()
	for i := range open {
		a.withdrawApproval(&open[i], why)
	}
}

// abandonChange ends a pending offer change that will not land: its open
// approval is withdrawn, unused mandates revoked, a requested address
// dropped, the revision draft discarded and the change step skipped.
func (a *App) abandonChange(caseID, why string) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	if factStr(c, "pending_action") == "" {
		return
	}
	// A revision of an envelope no longer live has no void step: the
	// pending revision is still cleared.
	step := changeStep(c)
	if step != "" {
		a.withdrawOpenApprovals(caseID, step, why)
	}
	a.revokeMandates(caseID, why)
	a.dropPending(c)
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: firstNonEmpty(step, "draft"), Action: "case.updated", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"facts": map[string]any{"pending_action": "", "void_step": "", "void_envelope": "", "correct_step": "", "revision_draft": ""},
			"note": "the change was abandoned: " + why}})
	if st := c.Steps[step]; step != "" && st != nil && st.Status != core.StepDone && st.Status != core.StepSkipped {
		a.setStep(caseID, step, core.StepSkipped, "agent:kernel", false, "", why)
	}
}

// maskEmail shows an address so a person can check it without the
// receipts holding it: r***@d***.example.
func maskEmail(email string) string {
	local, domain, ok := strings.Cut(email, "@")
	if !ok || local == "" || domain == "" {
		return "***"
	}
	host, tld := domain, ""
	if i := strings.LastIndexByte(domain, '.'); i > 0 {
		host, tld = domain[:i], domain[i:]
	}
	return local[:1] + "***@" + host[:1] + "***" + tld
}

// onChangeDecided runs when HR Admin decides an RSV-2 change on an offer.
// A granted correction puts the new address on file before the envelope
// is corrected; a rejected change ends the request, so HR Ops can make
// another.
func (a *App) onChangeDecided(ap *core.Approval, granted bool, by string) error {
	c, ok := a.Case(ap.CaseID)
	if !ok || c.Package != "offers" {
		return nil
	}
	isCorrect := strings.HasPrefix(ap.StepID, "correct@")
	switch {
	case granted && isCorrect:
		// grantChange put the address on file before the grant was recorded.
		email := a.pendingEmail(c.ID, ap.StepID)
		return a.emit(core.Receipt{CaseID: c.ID, StepID: ap.StepID, Action: "case.updated", ActorType: "human", ActorID: by,
			Data: map[string]any{"facts": map[string]any{"personal_email_hash": core.Hash([]byte(email))},
				"note": "corrected signer address on file, granted under RSV-2"}})
	case !granted && (isCorrect || strings.HasPrefix(ap.StepID, "void@")) && factStr(c, "pending_action") != "":
		a.dropPending(c)
		return a.emit(core.Receipt{CaseID: c.ID, StepID: ap.StepID, Action: "case.updated", ActorType: "human", ActorID: by,
			Data: map[string]any{"facts": map[string]any{"pending_action": "", "correct_step": "", "void_step": "", "revision_draft": ""},
				"note": "the change was rejected by HR Admin; nothing was sent"}})
	}
	return nil
}

// precheckChange runs before HR Admin's grant is recorded. A change that
// can no longer be made is refused, nothing is granted, its approval is
// withdrawn and the offer's named owner is told: a correction or revision
// whose address someone else now owns, or a void of an envelope the
// candidate has completed.
func (a *App) precheckChange(ap *core.Approval, by string) error {
	if !isOfferChangeStep(ap.StepID) {
		return nil
	}
	c, ok := a.Case(ap.CaseID)
	if !ok || c.Package != "offers" {
		return nil
	}
	if changeStep(c) != ap.StepID {
		a.withdrawApproval(ap, "the change it asked for is no longer pending")
		return fmt.Errorf("REFUSED: the change %s is no longer pending; its approval is withdrawn", ap.StepID)
	}
	what := factStr(c, "pending_action")
	if strings.HasPrefix(ap.StepID, "void@") && factStr(c, "envelope_status") == "completed" {
		a.abandonChange(c.ID, "refused at the grant: envelope "+factStr(c, "envelope_id")+" is completed")
		return a.refuseIfCompleted(c, what, by)
	}
	step := ap.StepID
	if !strings.HasPrefix(step, "correct@") {
		step = revStep(c)
	}
	if email := a.pendingEmail(c.ID, step); email != "" {
		if owner := a.contactOwner(email); owner != "" && owner != c.EmployeeID {
			a.abandonChange(c.ID, "refused at the grant: the requested address is now on file for "+owner)
			a.toOwner(c.ID, ap.StepID, fmt.Sprintf("the %s %s was not granted: the requested address is now on file for %s; request another", what, ap.StepID, owner))
			return fmt.Errorf("REFUSED: the requested address is now on file for %s; the %s goes back to HR Ops", owner, what)
		}
	}
	return nil
}

// grantChange runs before HR Admin's grant of an offer change is
// recorded. Under contactMu it makes the change's checks (precheckChange)
// and, for a correction, puts the new address on file, so no other offer
// can claim the address between the check and the grant. It returns how
// to take the address back off file if the grant cannot be recorded.
func (a *App) grantChange(ap *core.Approval, by string) (func(), error) {
	c, ok := a.Case(ap.CaseID)
	if !ok || c.Package != "offers" || !isOfferChangeStep(ap.StepID) {
		return nil, nil
	}
	a.contactMu.Lock()
	defer a.contactMu.Unlock()
	if err := a.precheckChange(ap, by); err != nil {
		return nil, err
	}
	if !strings.HasPrefix(ap.StepID, "correct@") {
		return func() {}, nil
	}
	email := a.pendingEmail(c.ID, ap.StepID)
	if email == "" || core.Hash([]byte(email)) != factStr(c, "correct_email_hash") {
		a.abandonChange(c.ID, "refused at the grant: the pending address is not the one the correction binds")
		a.toOwner(c.ID, ap.StepID, "the address correction "+ap.StepID+" was not granted: the pending address is not the one requested; request another")
		return nil, fmt.Errorf("REFUSED: the pending address for %s is not the one the correction binds", ap.StepID)
	}
	prev := a.offerEmail(c.ID)
	held := a.contactHeld(c.EmployeeID, c.ID, email)
	if err := a.contacts.Append(contactRecord{EmployeeID: c.EmployeeID, CaseID: c.ID, PersonalEmail: email}); err != nil {
		return nil, fmt.Errorf("the corrected address could not be put on file: %w", err)
	}
	return func() {
		a.contactMu.Lock()
		defer a.contactMu.Unlock()
		if !held { // never drop a holding the case had before the grant
			_ = a.contacts.Append(contactRecord{EmployeeID: c.EmployeeID, CaseID: c.ID, PersonalEmail: email, Dropped: true})
		}
		_ = a.contacts.Append(contactRecord{EmployeeID: c.EmployeeID, CaseID: c.ID, PersonalEmail: prev})
	}, nil
}

// contactHeld reports whether (employee, case) holds an address on file.
func (a *App) contactHeld(empID, caseID, email string) bool {
	recs, _ := core.ReadAll[contactRecord](a.contacts.Path())
	held := false
	for _, r := range recs {
		if r.EmployeeID == empID && r.CaseID == caseID && strings.EqualFold(r.PersonalEmail, email) {
			held = !r.Dropped
		}
	}
	return held
}

// unwindGrant undoes a grant that could not be completely recorded: the
// address taken back off file, unused mandates revoked, the approval
// withdrawn, the change abandoned and the named owner told.
func (a *App) unwindGrant(ap *core.Approval, undo func(), why string) {
	undo()
	a.revokeMandates(ap.CaseID, why)
	if cur, ok := a.Approval(ap.ID); ok && cur.Status != core.ApprovalWithdrawn {
		a.withdrawApproval(cur, why)
	}
	if c, ok := a.Case(ap.CaseID); ok && c.Package == "offers" {
		a.abandonChange(ap.CaseID, why)
		a.toOwner(ap.CaseID, ap.StepID, "the "+ap.StepID+" grant was unwound: "+why+"; request the change again")
	}
}

// refuseIfCompleted refuses a change to an offer whose envelope is
// completed in the record we hold, even if its step has not settled, and
// sends the case to its named owner.
func (a *App) refuseIfCompleted(c *core.Case, what, by string) error {
	if factStr(c, "envelope_status") != "completed" {
		return nil
	}
	if st := c.Steps["signature"]; st == nil || st.Status != core.StepInDoubt {
		a.toOwner(c.ID, "signature", fmt.Sprintf("envelope %s is completed: the candidate signed; a %s requested by %s was refused and nothing was voided — HR decides",
			factStr(c, "envelope_id"), what, a.userName(by)))
	}
	return fmt.Errorf("REFUSED: %s is completed (the candidate signed); a %s now goes to HR to decide", c.ID, what)
}

// offerFollowUp moves an offer on once a change HR Admin approved has
// landed (its effect committed), or needs no effect. Idempotent: it is
// called on every evaluation.
func (a *App) offerFollowUp(caseID string) {
	c, ok := a.Case(caseID)
	if !ok || c.Status != core.CaseOpen {
		return
	}
	switch factStr(c, "pending_action") {
	case "withdrawal":
		if a.committedRef(caseID, factStr(c, "void_step")) != "" {
			a.closeWithdrawn(caseID, "")
		}
	case "revision":
		vs := factStr(c, "void_step")
		if vs != "" && a.committedRef(caseID, vs) == "" {
			return
		}
		a.startRevisedRound(c)
	case "address correction":
		cs := factStr(c, "correct_step")
		if a.committedRef(caseID, cs) == "" {
			return
		}
		_ = a.emit(core.Receipt{CaseID: caseID, StepID: "signature", Action: "case.updated", ActorType: "agent", ActorID: "esign_watch",
			Data: map[string]any{"facts": map[string]any{"pending_action": "", "correct_step": ""}}})
		a.supersedeItems(caseID, "signature", "the signer's address was corrected on the same envelope")
		if st := c.Steps["signature"]; st != nil && st.Status == core.StepInDoubt {
			a.setStep(caseID, "signature", core.StepRunning, "agent:esign_watch", false, "",
				"address corrected on envelope "+factStr(c, "envelope_id")+"; awaiting the signature again")
		}
	}
}

// startRevisedRound resets the send and everything after it to a new
// round: the revised document needs a new RSV-2 mandate, and its envelope
// gets a new intent (and so a new reference).
func (a *App) startRevisedRound(c *core.Case) {
	if !a.applyRevision(c) {
		return
	}
	round := factStr(c, "revise_round")
	_ = a.emit(core.Receipt{CaseID: c.ID, StepID: "approve_send", Action: "case.updated", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"facts": map[string]any{
			"pending_action": "", "void_step": "", "revision_draft": "", "round:approve_send": round,
			"superseded_envelope": factStr(c, "envelope_id"),
			"envelope_id":         "", "envelope_ref": "", "envelope_status": "", "signer_status": "",
		}, "note": "revision " + round + ": the earlier envelope is no longer live; the revised document goes to HR Admin"}})
	a.supersedeItems(c.ID, "signature", "superseded by revision "+round)
	for _, def := range a.StepDefs(c) {
		if def.Trigger != "" || def.ID == "draft" {
			continue
		}
		if st := c.Steps[def.ID]; st != nil && st.Status != core.StepPending {
			a.setStep(c.ID, def.ID, core.StepPending, "agent:kernel", false, "", "reset for revision "+round)
		}
	}
}

// closeWithdrawn closes a withdrawn offer: every step not finished is
// skipped, and open items on it are superseded.
func (a *App) closeWithdrawn(caseID, by string) {
	c, ok := a.Case(caseID)
	if !ok || c.Status != core.CaseOpen {
		return
	}
	for id, st := range c.Steps {
		switch st.Status {
		case core.StepPending, core.StepWaiting, core.StepRunning, core.StepInDoubt:
			a.setStep(caseID, id, core.StepSkipped, "agent:kernel", false, "", "the offer was withdrawn")
		}
	}
	a.supersedeItems(caseID, "", "the offer was withdrawn")
	stmt := "offer withdrawn before any envelope went out"
	if env := factStr(c, "void_envelope"); env != "" {
		stmt = "offer withdrawn; envelope " + env + " voided under RSV-2 (read back, attributed)"
	} else if envelopeOut(c) {
		stmt = "offer withdrawn; envelope " + factStr(c, "envelope_id") + " was already " + factStr(c, "envelope_status")
	}
	_ = a.emit(core.Receipt{CaseID: caseID, Action: "case.updated", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"facts": map[string]any{"pending_action": "", "offer_withdrawn": true}}})
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: "close", Action: "case.closed", ActorType: "agent", ActorID: "kernel",
		Data: map[string]any{"statement": stmt, "reason": factStr(c, "withdraw_reason"), "retention": "offer records (policy)"}})
}

// supersedeItems resolves the open in-doubt items on a case (on one step,
// or on all when stepID is ""), a change having replaced what they asked.
func (a *App) supersedeItems(caseID, stepID, why string) {
	for _, it := range a.InDoubt(true) {
		if it.CaseID != caseID || (stepID != "" && it.StepID != stepID) {
			continue
		}
		_ = a.emit(core.Receipt{CaseID: caseID, StepID: it.StepID, Action: "indoubt.resolved", ActorType: "system", ActorID: "kernel",
			Data: map[string]any{"item_id": it.ID, "resolution": "superseded", "note": why,
				"at": time.Now().UTC().Format(time.RFC3339)}})
	}
}
