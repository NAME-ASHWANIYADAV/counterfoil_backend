// Journey B (spec §5B): an offer rendered by HR Ops from a versioned
// template, approved by HR Admin under RSV-2 with the mandate bound to the
// rendered document's hash, then sent for signature through the esign
// binding. The document is kept by hash outside the receipts; the
// candidate's personal address is kept in the contacts store and appears
// in receipts only as a hash.
package kernel

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"time"

	"counterfoil/internal/core"
)

// OfferDraft is what HR Ops enters for an offer. Typed and validated; a
// model never fills these.
type OfferDraft struct {
	AssociateID     string // the candidate's Associate ID in the HRIS
	Name            string
	PersonalEmail   string // the signer's address; kept out of receipts
	Title           string
	Location        string
	ManagerID       string
	JoiningDate     string // YYYY-MM-DD
	MonthlyGross    float64
	TemplateVersion string // empty: the current version
}

var associateID = regexp.MustCompile(`^[A-Za-z0-9]{1,20}$`)

// offerMaker refuses anyone but HR Ops (spec §6: HR Ops is the offer maker).
func (a *App) offerMaker(byUserID string) error {
	u, ok := a.User(byUserID)
	if !ok || u.Role != "hrops" {
		return fmt.Errorf("REFUSED: only HR Ops drafts an offer (spec §6); HR Admin checks it")
	}
	return nil
}

// cleanDraft validates a draft and fills the template version.
func (a *App) cleanDraft(d OfferDraft) (OfferDraft, error) {
	if a.offers == nil {
		return d, fmt.Errorf("no offer templates loaded (rules/offers.json)")
	}
	d.AssociateID = strings.TrimSpace(d.AssociateID)
	d.Name = strings.TrimSpace(d.Name)
	d.PersonalEmail = strings.ToLower(strings.TrimSpace(d.PersonalEmail))
	d.Title = strings.TrimSpace(d.Title)
	d.Location = strings.TrimSpace(d.Location)
	if !associateID.MatchString(d.AssociateID) {
		return d, fmt.Errorf("associate id must be letters and digits")
	}
	if d.Name == "" || d.Title == "" {
		return d, fmt.Errorf("name and title are required")
	}
	if _, err := strictEmail(d.PersonalEmail); err != nil {
		return d, fmt.Errorf("the candidate's email is %v", err)
	}
	if d.MonthlyGross <= 0 {
		return d, fmt.Errorf("monthly gross must be a positive amount")
	}
	jd, err := parseDate(d.JoiningDate)
	if err != nil {
		return d, fmt.Errorf("joining date: %w", err)
	}
	if jd.Before(a.today()) {
		return d, fmt.Errorf("joining date %s is in the past", d.JoiningDate)
	}
	if _, ok := a.Employee(d.ManagerID); !ok {
		return d, fmt.Errorf("unknown manager %q", d.ManagerID)
	}
	if d.TemplateVersion == "" {
		d.TemplateVersion = a.offers.Current
	}
	if a.offers.TemplateHash(d.TemplateVersion) == "" {
		return d, fmt.Errorf("unknown offer template version %q (rules/offers.json)", d.TemplateVersion)
	}
	return d, nil
}

// renderOffer renders and stores the document, returning its hash and the
// case facts it fixes.
func (a *App) renderOffer(caseID string, d OfferDraft) (string, map[string]any, error) {
	mgr, _ := a.Employee(d.ManagerID)
	issued := fdate(a.today())
	doc, hash, err := a.offers.Render(d.TemplateVersion, OfferTerms{
		OfferRef: caseID, CandidateName: d.Name, Title: d.Title, Location: d.Location,
		ManagerName: mgr.Name, JoiningDate: d.JoiningDate, MonthlyGross: d.MonthlyGross, IssuedOn: issued,
	})
	if err != nil {
		return "", nil, err
	}
	if _, err := a.docs.Put(doc); err != nil {
		return "", nil, fmt.Errorf("store the rendered offer: %w", err)
	}
	facts := map[string]any{
		"candidate_name": d.Name, "offer_title": d.Title, "location": d.Location, "manager_id": d.ManagerID,
		"joining_date": d.JoiningDate, "offer_gross_inr": d.MonthlyGross, "issued_on": issued,
		"template_version": d.TemplateVersion, "template_sha256": a.offers.TemplateHash(d.TemplateVersion),
		"document_hash": hash, "personal_email_hash": core.Hash([]byte(d.PersonalEmail)),
	}
	return hash, facts, nil
}

// StartOffer is HR Ops opening OFFER-<AssociateID>-<n> (spec §3.7) and
// rendering the offer. The approval then goes to HR Admin.
func (a *App) StartOffer(byUserID string, d OfferDraft) (string, error) {
	if err := a.offerMaker(byUserID); err != nil {
		return "", err
	}
	p, ok := a.PackageByName("offers")
	if !ok || !p.Active {
		return "", fmt.Errorf("REFUSED: the offers package is not active — run its admission check and activate it with two named people (Controls & drills)")
	}
	d, err := a.cleanDraft(d)
	if err != nil {
		return "", err
	}
	// An offer is for a candidate: an associate who already has a record,
	// an open case or a personal address on file is refused, so an offer
	// can never rebind someone else's identity or address.
	if _, known := a.Employee(d.AssociateID); known {
		return "", fmt.Errorf("REFUSED: %s already has an employee record; an offer is for a candidate", d.AssociateID)
	}
	if a.personalEmail(d.AssociateID) != "" {
		return "", fmt.Errorf("REFUSED: a personal address is already on file for %s; an offer cannot rebind it", d.AssociateID)
	}
	prefix := "OFFER-" + d.AssociateID + "-"
	n := 1
	for _, c := range a.Cases() {
		if c.EmployeeID == d.AssociateID && c.Status == core.CaseOpen {
			return "", fmt.Errorf("a case for %s is already open: %s", d.AssociateID, c.ID)
		}
		if strings.HasPrefix(c.ID, prefix) {
			n++
		}
	}
	id := fmt.Sprintf("%s%d", prefix, n)
	hash, facts, err := a.renderOffer(id, d)
	if err != nil {
		return "", err
	}
	a.contactMu.Lock()
	if owner := a.contactOwner(d.PersonalEmail); owner != "" && owner != d.AssociateID {
		a.contactMu.Unlock()
		return "", fmt.Errorf("possible duplicate record: the personal address is already on file for %s", owner)
	}
	err = a.contacts.Append(contactRecord{EmployeeID: d.AssociateID, CaseID: id, PersonalEmail: d.PersonalEmail})
	a.contactMu.Unlock()
	if err != nil {
		return "", err
	}
	facts["source"] = "offer drafted by HR Ops"
	c := core.Case{
		ID: id, Package: "offers", EmployeeID: d.AssociateID, Status: core.CaseOpen,
		OpenedAt: time.Now().UTC(), Steps: map[string]*core.StepState{}, Facts: facts,
	}
	for _, s := range p.Manifest.Steps {
		c.Steps[s.ID] = &core.StepState{ID: s.ID, N: s.N, Status: core.StepPending}
	}
	if err := a.emit(core.Receipt{CaseID: id, Action: "case.opened", ActorType: "human", ActorID: byUserID,
		Data: map[string]any{"case": c, "note": "offer drafted by " + a.userName(byUserID)}}); err != nil {
		return "", err
	}
	if err := a.emitRendered(id, byUserID, d, hash, 1); err != nil {
		return "", err
	}
	a.setStep(id, "draft", core.StepDone, byUserID, true, "", fmt.Sprintf("rendered from %s; document %s", d.TemplateVersion, core.Short(hash)))
	a.Evaluate(id)
	return id, nil
}

func (a *App) emitRendered(caseID, by string, d OfferDraft, hash string, revision int) error {
	return a.emit(core.Receipt{CaseID: caseID, StepID: "draft", Action: "offer.rendered", ActorType: "human", ActorID: by,
		Data: map[string]any{"document_hash": hash, "template_version": d.TemplateVersion,
			"template_sha256": a.offers.TemplateHash(d.TemplateVersion), "revision": revision,
			"note": "the document is kept by hash outside the receipts; this hash is what HR Admin approves"}})
}

// EditOffer re-renders an offer HR Admin has not yet released. The open
// approval still binds the old document, so approving it is refused at the
// gate and a fresh approval for the new document goes to HR Admin (B1).
// Once the envelope is out, the offer is revised, not edited.
func (a *App) EditOffer(caseID, byUserID string, d OfferDraft) error {
	if err := a.offerMaker(byUserID); err != nil {
		return err
	}
	c, ok := a.Case(caseID)
	if !ok || c.Package != "offers" || c.Status != core.CaseOpen {
		return fmt.Errorf("no open offer %s", caseID)
	}
	if st := c.Steps["approve_send"]; st == nil || (st.Status != core.StepPending && st.Status != core.StepWaiting) {
		return fmt.Errorf("REFUSED: %s is already released for signature; a change now is a revised offer", caseID)
	}
	d.AssociateID = c.EmployeeID
	d, err := a.cleanDraft(d)
	if err != nil {
		return err
	}
	hash, facts, err := a.renderOffer(caseID, d)
	if err != nil {
		return err
	}
	if hash == factStr(c, "document_hash") {
		return fmt.Errorf("nothing changed: the document is the same")
	}
	if a.offerEmail(caseID) != d.PersonalEmail {
		a.contactMu.Lock()
		owner := a.contactOwner(d.PersonalEmail)
		if owner == "" || owner == c.EmployeeID {
			err = a.contacts.Append(contactRecord{EmployeeID: c.EmployeeID, CaseID: caseID, PersonalEmail: d.PersonalEmail})
		}
		a.contactMu.Unlock()
		if owner != "" && owner != c.EmployeeID {
			return fmt.Errorf("possible duplicate record: the personal address is already on file for %s", owner)
		}
		if err != nil {
			return err
		}
	}
	// Whatever HR Admin approved before this edit no longer releases
	// anything: unused mandates are revoked, and approvals opened before
	// this render are stale at the gate.
	a.revokeMandates(caseID, "the offer was edited after this approval")
	rev := countRendered(a, caseID) + 1
	if err := a.emitRendered(caseID, byUserID, d, hash, rev); err != nil {
		return err
	}
	return a.emit(core.Receipt{CaseID: caseID, StepID: "draft", Action: "case.updated", ActorType: "human", ActorID: byUserID,
		Data: map[string]any{"facts": facts}})
}

func countRendered(a *App, caseID string) int {
	n := 0
	for _, r := range a.Receipts(0, caseID) {
		if r.Action == "offer.rendered" {
			n++
		}
	}
	return n
}

// OfferDocument returns the offer's current rendered document, checked
// against its hash.
func (a *App) OfferDocument(caseID string) ([]byte, error) {
	c, ok := a.Case(caseID)
	if !ok || c.Package != "offers" {
		return nil, fmt.Errorf("no offer %s", caseID)
	}
	return a.docs.Get(factStr(c, "document_hash"))
}

// offerApproval is the RSV-2 request and fact sheet: exactly the envelope
// the dispatcher will send, so the mandate's hash covers the document hash
// and (by its hash) the signer's address.
func (a *App) offerApproval(c *core.Case, def StepDef) (map[string]any, []core.Fact) {
	req := Envelope(def.Effect.Action, a.effectArgs(c, def))
	cand := core.Fact{Label: "Candidate", Value: fmt.Sprintf("%s (Associate %s)", factStr(c, "candidate_name"), c.EmployeeID), Source: "offer drafted by HR Ops"}
	switch def.Effect.Action {
	case "esign.envelope.void":
		why := "the offer is withdrawn: " + factStr(c, "withdraw_reason")
		if factStr(c, "pending_action") == "revision" {
			why = fmt.Sprintf("the offer is revised (revision %s, document sha256 %s); the revised document comes to you next for its own approval",
				factStr(c, "revise_round"), core.Short(str(asMap(c.Facts["revision_draft"]), "document_hash")))
		}
		return req, []core.Fact{cand,
			{Label: "Envelope to void", Value: factStr(c, "void_envelope") + " (" + factStr(c, "envelope_status") + ")", Source: "e-signature system, read back"},
			{Label: "Why", Value: why, Source: "requested by " + a.userName(a.offerOwner(c.ID)) + " (HR Ops)"},
			{Label: "Effect", Value: "the candidate can no longer sign this envelope; voiding cannot be undone", Source: "e-signature system"},
		}
	case "esign.envelope.correct":
		return req, []core.Fact{cand,
			{Label: "Envelope", Value: factStr(c, "envelope_id") + ": the same envelope is corrected and resent; nothing new is created", Source: "e-signature system"},
			{Label: "New signer address", Value: maskEmail(a.pendingEmail(c.ID, factStr(c, "correct_step"))) + " (sha256 " + core.Short(factStr(c, "correct_email_hash")) + "); the email to the earlier address bounced", Source: "entered by HR Ops; on file only once you approve"},
		}
	}
	facts := []core.Fact{
		{Label: "Candidate", Value: fmt.Sprintf("%s (Associate %s)", factStr(c, "candidate_name"), c.EmployeeID), Source: "offer drafted by HR Ops"},
		{Label: "Role and compensation", Value: fmt.Sprintf("%s · %s · %s gross/month", factStr(c, "offer_title"), factStr(c, "location"), inrGroup(factFloat(c, "offer_gross_inr"))), Source: "offer draft"},
		{Label: "Joining date", Value: FDisplay(factStr(c, "joining_date")), Source: "offer draft"},
		{Label: "Reports to", Value: a.employeeName(factStr(c, "manager_id")), Source: "org chart"},
		{Label: "Document", Value: fmt.Sprintf("sha256 %s, rendered from template %s; read it at /offers/%s/document", factStr(c, "document_hash"), factStr(c, "template_version"), c.ID), Source: "document store, checked against its hash"},
		{Label: "Signer address", Value: "the candidate's personal address on file (sha256 " + core.Short(factStr(c, "personal_email_hash")) + ")", Source: "contacts store"},
	}
	return req, facts
}

// esignArgs builds the envelope request from the case. The signer's
// address comes from the contacts store; Envelope binds it by hash.
func (a *App) esignArgs(c *core.Case, args map[string]any) {
	args["employee_id"] = c.EmployeeID
	args["offer_ref"] = c.ID
	args["signer_name"] = factStr(c, "candidate_name")
	args["signer_email"] = a.offerEmail(c.ID)
	args["document_hash"] = factStr(c, "document_hash")
	args["template_version"] = factStr(c, "template_version")
	args["subject"] = "Offer of employment " + c.ID + ": please review and sign"
}

// OfferDraftOf returns an open offer's current terms, for HR Ops to edit.
// It carries the personal address: HR Ops pages only.
func (a *App) OfferDraftOf(caseID string) (OfferDraft, bool) {
	c, ok := a.Case(caseID)
	if !ok || c.Package != "offers" {
		return OfferDraft{}, false
	}
	return OfferDraft{
		AssociateID: c.EmployeeID, Name: factStr(c, "candidate_name"), PersonalEmail: a.offerEmail(c.ID),
		Title: factStr(c, "offer_title"), Location: factStr(c, "location"), ManagerID: factStr(c, "manager_id"),
		JoiningDate: factStr(c, "joining_date"), MonthlyGross: factFloat(c, "offer_gross_inr"),
		TemplateVersion: factStr(c, "template_version"),
	}, true
}

// offerEmail reads an offer's signer address, bound to its case.
func (a *App) offerEmail(caseID string) string {
	recs, _ := core.ReadAll[contactRecord](a.contacts.Path())
	out := ""
	for _, r := range recs {
		if r.CaseID == caseID && !r.Dropped {
			out = r.PersonalEmail
		}
	}
	return out
}

// revokeMandates makes every unused mandate on a case unusable, with a
// receipt each.
func (a *App) revokeMandates(caseID, reason string) {
	// A used mandate still held by a queued (rate-limited) intent is
	// revoked too: that send has not happened yet.
	held := map[string]bool{}
	for _, in := range a.ledger.Pending() {
		if in.CaseID == caseID && in.Queued && in.MandateID != "" {
			held[in.MandateID] = true
		}
	}
	a.mu.Lock()
	var ids []string
	for _, m := range a.mandates {
		if m.CaseID == caseID && m.RevokedAt.IsZero() && (m.UsedAt.IsZero() || held[m.ID]) {
			ids = append(ids, m.ID)
		}
	}
	a.mu.Unlock()
	sort.Strings(ids)
	for _, id := range ids {
		_ = a.emit(core.Receipt{CaseID: caseID, Action: "mandate.revoked", ActorType: "system", ActorID: "gate",
			Data: map[string]any{"mandate_id": id, "reason": reason}})
	}
}

// staleApprovals lists a case's approvals created before its latest
// offer.rendered receipt: they bound an earlier document, whatever its
// hash, and never release anything.
func (a *App) staleApprovals(caseID string) map[string]bool {
	rs := a.Receipts(0, caseID) // newest first
	var rendered int64 = -1
	for _, r := range rs {
		if r.Action == "offer.rendered" {
			rendered = r.Seq
			break
		}
	}
	out := map[string]bool{}
	if rendered < 0 {
		return out
	}
	for _, r := range rs {
		if r.Action == "approval.created" && r.Seq < rendered {
			if ap, ok := asJSON[core.Approval](r.Data["approval"]); ok {
				out[ap.ID] = true
			}
		}
	}
	return out
}
