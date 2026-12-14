package kernel

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"counterfoil/internal/core"
)

// envelopeRecord reads an envelope from the stand-in.
func (e *hookEnv) envelopeRecord(t *testing.T, env string) map[string]any {
	t.Helper()
	resp, err := http.Get(e.mocks + "/esign/restapi/v2.1/accounts/standin-account/envelopes/" + env)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

// approveOpen approves the case's one open approval as HR Admin and
// returns it.
func approveOpen(t *testing.T, a *App, id string) *core.Approval {
	t.Helper()
	ap := openApproval(a, id)
	if ap == nil {
		t.Fatalf("no open approval on %s", id)
	}
	if err := a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	return ap
}

func noPersonalEmail(t *testing.T, a *App, caseID string, emails ...string) {
	t.Helper()
	for _, r := range a.Receipts(0, caseID) {
		raw, _ := json.Marshal(r)
		for _, em := range emails {
			if strings.Contains(string(raw), em) {
				t.Fatalf("receipt %s carries a personal address", r.Action)
			}
		}
	}
}

// Void and correct are reserved under RSV-2 (withdraw or modify an
// offer), decided by HR Admin.
func TestVoidAndCorrectReservedUnderRSV2(t *testing.T) {
	a, _ := newTestApp(t)
	for _, act := range []string{"esign.envelope.create", "esign.envelope.void", "esign.envelope.correct"} {
		r, ok := a.Reserved(act)
		if !ok || r.ID != "RSV-2" || r.ApproverRole != "hradmin" || !r.Floor {
			t.Fatalf("%s reserved as %+v (ok=%v), want floor RSV-2 decided by hradmin", act, r, ok)
		}
	}
}

func envelopes(t *testing.T, e *hookEnv) float64 {
	n, _ := esignStats(t, e.mocks)["envelopes"].(float64)
	return n
}

// B5: declined. The case goes to the named HR owner with the signer's
// reason; nothing is retried or resent.
func TestB5DeclinedToNamedOwnerWithReason(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=declined&reason=Accepted+another+offer")
	if st := stepStatus(e.a, id, "signature"); st != core.StepInDoubt {
		t.Fatalf("signature = %q, want in_doubt", st)
	}
	it := itemFor(e.a, id, "signature")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "declined") || !strings.Contains(it.Reason, "Accepted another offer") {
		t.Fatalf("item %+v: want owner dev, status and the signer's reason", it)
	}
	e.a.Tick()
	if n := envelopes(t, e); n != 1 {
		t.Fatalf("envelopes = %v, want 1 (never resent)", n)
	}
}

// B5: expired. Same: named owner, the reason, no retry.
func TestB5ExpiredToNamedOwner(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=expired")
	it := itemFor(e.a, id, "signature")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "expired") {
		t.Fatalf("item %+v: want owner dev and the expiry", it)
	}
	if n := envelopes(t, e); n != 1 {
		t.Fatalf("envelopes = %v, want 1", n)
	}
}

// B6: the email bounces. In doubt to the named owner; HR Ops fixes the
// address, HR Admin approves the change (RSV-2), and the SAME envelope is
// corrected; the signature is then awaited again.
func TestB6BounceCorrectsSameEnvelope(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	it := itemFor(e.a, id, "signature")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "bounced") {
		t.Fatalf("item %+v: want owner dev and the bounce", it)
	}
	const fixed = "asha.v@mail.example"
	if err := e.a.CorrectOfferAddress(id, "meera", fixed); err == nil {
		t.Fatal("HR Admin corrected the address; HR Ops is the maker")
	}
	if err := e.a.CorrectOfferAddress(id, "dev", fixed); err != nil {
		t.Fatal(err)
	}
	ap := approveOpen(t, e.a, id)
	if ap.ReservedID != "RSV-2" || !strings.HasPrefix(ap.StepID, "correct@") {
		t.Fatalf("approval %s on %s, want RSV-2 on a correct step", ap.ReservedID, ap.StepID)
	}
	waitFor(t, "the signature awaited again", func() bool { return stepStatus(e.a, id, "signature") == core.StepRunning })
	if st := stepStatus(e.a, id, ap.StepID); st != core.StepDone {
		t.Fatalf("%s = %q, want done", ap.StepID, st)
	}
	if n := envelopes(t, e); n != 1 {
		t.Fatalf("envelopes = %v, want 1 (the same envelope corrected)", n)
	}
	rec := e.envelopeRecord(t, env)
	signers := rec["recipients"].(map[string]any)["signers"].([]any)
	if em := signers[0].(map[string]any)["email"]; em != fixed {
		t.Fatalf("signer address %v, want the corrected one", em)
	}
	if it := itemFor(e.a, id, "signature"); it != nil && it.Open {
		t.Fatal("the bounce item is still open after the correction landed")
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	if st := stepStatus(e.a, id, "signature"); st != core.StepDone {
		t.Fatalf("signature = %q after completion, want done", st)
	}
	noPersonalEmail(t, e.a, id, fixed, offerDraft().PersonalEmail)
}

// B8: the offer is withdrawn while the candidate could still sign. HR
// Admin approves the withdrawal (RSV-2); the envelope is voided with our
// reference in its reason, and the case closes.
func TestB8WithdrawVoidsEnvelope(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	if err := e.a.WithdrawOffer(id, "meera", "role closed"); err == nil {
		t.Fatal("HR Admin requested the withdrawal; HR Ops requests, HR Admin decides")
	}
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
		t.Fatal(err)
	}
	if rec := e.envelopeRecord(t, env); rec["status"] != "sent" {
		t.Fatalf("voided before HR Admin decided: %v", rec["status"])
	}
	ap := approveOpen(t, e.a, id)
	if ap.StepID != "void@withdrawn" {
		t.Fatalf("approval on %s, want void@withdrawn", ap.StepID)
	}
	waitFor(t, "the case closed", func() bool { c, _ := e.a.Case(id); return c.Status == core.CaseClosed })
	rec := e.envelopeRecord(t, env)
	if rec["status"] != "voided" || !strings.Contains(rec["voidedReason"].(string), "cfoil_ref:") {
		t.Fatalf("envelope %v (%v), want voided by our reference", rec["status"], rec["voidedReason"])
	}
	c, _ := e.a.Case(id)
	if c.Steps["void@withdrawn"].Evidence != core.EvAttributed {
		t.Fatalf("void evidence %q, want attributed", c.Steps["void@withdrawn"].Evidence)
	}
}

// B8: the candidate signs before the void lands. Nothing proceeds on the
// signature; the case goes in doubt to the named HR owner.
func TestB8CompletedBeforeVoidInDoubt(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
		t.Fatal(err)
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	if st := stepStatus(e.a, id, "signature"); st != core.StepInDoubt {
		t.Fatalf("signature = %q, want in_doubt", st)
	}
	it := itemFor(e.a, id, "signature")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "before the withdrawal") {
		t.Fatalf("item %+v", it)
	}
	if st := stepStatus(e.a, id, "signed_doc"); st != core.StepPending {
		t.Fatalf("signed_doc = %q, want pending (nothing proceeds)", st)
	}
	if c, _ := e.a.Case(id); c.Status != core.CaseOpen {
		t.Fatal("the case closed although the candidate signed")
	}
}

// B8: withdrawn before HR Admin released anything: the case closes, and
// the open approval can no longer release an envelope.
func TestB8WithdrawBeforeSendClosesCase(t *testing.T) {
	e := newHookEnv(t)
	id, err := e.a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if err := e.a.WithdrawOffer(id, "dev", "candidate withdrew"); err != nil {
		t.Fatal(err)
	}
	if c, _ := e.a.Case(id); c.Status != core.CaseClosed {
		t.Fatal("case not closed")
	}
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
		t.Fatal("an approval on a withdrawn offer was decided")
	}
	if n := envelopes(t, e); n != 0 {
		t.Fatalf("envelopes = %v, want 0", n)
	}
}

// B11: a revised offer. The old envelope is voided with a receipt under
// its own RSV-2 approval, and the new document needs a new mandate before
// a new envelope goes out.
func TestB11RevisedOfferVoidsOldNewMandate(t *testing.T) {
	e := newHookEnv(t)
	id, env1 := e.sent(t)
	c, _ := e.a.Case(id)
	oldDoc := factStr(c, "document_hash")
	d := offerDraft()
	d.MonthlyGross = 130000
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	ap := approveOpen(t, e.a, id)
	if !strings.HasPrefix(ap.StepID, "void@") {
		t.Fatalf("first approval on %s, want the void of the old envelope", ap.StepID)
	}
	waitFor(t, "the new document awaiting HR Admin", func() bool {
		ap := openApproval(e.a, id)
		return ap != nil && ap.StepID == "approve_send"
	})
	if rec := e.envelopeRecord(t, env1); rec["status"] != "voided" {
		t.Fatalf("old envelope %v, want voided", rec["status"])
	}
	ap2 := approveOpen(t, e.a, id)
	if ap2.Request["args"].(map[string]any)["document_hash"] == oldDoc {
		t.Fatal("the new mandate binds the old document")
	}
	waitFor(t, "the new envelope awaited", func() bool {
		c, _ := e.a.Case(id)
		return stepStatus(e.a, id, "signature") == core.StepRunning && factStr(c, "envelope_id") != "" && factStr(c, "envelope_id") != env1
	})
	if n := countReceipts(e.a, id, "mandate.issued"); n != 3 {
		t.Fatalf("mandates = %d, want 3 (first send, void, new send)", n)
	}
	if n := envelopes(t, e); n != 2 {
		t.Fatalf("envelopes = %v, want 2", n)
	}
	// A late webhook for the voided envelope changes nothing.
	e.admin(t, "/admin/esign/envelopes/"+env1+"/webhook")
	if stepStatus(e.a, id, "signature") != core.StepRunning {
		t.Fatal("a webhook for the voided envelope moved the case")
	}
}

// B11 after a decline: the envelope is final, so nothing is voided; the
// revised document goes straight to HR Admin for a new mandate.
func TestB11RevisedAfterDeclineNeedsNoVoid(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=declined&reason=compensation")
	d := offerDraft()
	d.MonthlyGross = 140000
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if ap == nil || ap.StepID != "approve_send" {
		t.Fatalf("open approval %+v, want approve_send for the revised document", ap)
	}
	if it := itemFor(e.a, id, "signature"); it != nil && it.Open {
		t.Fatal("the decline item is still open after the revision superseded it")
	}
}

// A correction is allowed only after a bounce; the approver sees the new
// address masked; the address is on file only once HR Admin grants the
// correction, and a rejection leaves the old one on file.
func TestCorrectionFailsClosed(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	if err := e.a.CorrectOfferAddress(id, "dev", "other@mail.example"); err == nil {
		t.Fatal("an address was corrected on an envelope that did not bounce")
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	const fixed = "rahul.new@domain.example"
	if err := e.a.CorrectOfferAddress(id, "dev", fixed); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	shown := ""
	for _, f := range ap.Facts {
		shown += f.Value + " "
	}
	if !strings.Contains(shown, "r***@d***.example") || strings.Contains(shown, fixed) {
		t.Fatalf("approver facts %q: want the new address masked", shown)
	}
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("the new address is on file before HR Admin granted it: %q", got)
	}
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", false, nil, "not the candidate's address"); err != nil {
		t.Fatal(err)
	}
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("a rejected correction changed the address on file: %q", got)
	}
	if owner := e.a.contactOwner(fixed); owner != "" {
		t.Fatalf("a rejected address is on file for %s", owner)
	}
	// After the rejection HR Ops can request another correction.
	if err := e.a.CorrectOfferAddress(id, "dev", "asha.v@mail.example"); err != nil {
		t.Fatalf("a second correction after a rejection: %v", err)
	}
	approveOpen(t, e.a, id)
	waitFor(t, "the signature awaited again", func() bool { return stepStatus(e.a, id, "signature") == core.StepRunning })
	if got := e.a.offerEmail(id); got != "asha.v@mail.example" {
		t.Fatalf("granted address not on file: %q", got)
	}
}

// A completed envelope whose step has not settled cannot be revised or
// withdrawn: the request is refused and the case goes to its named owner.
func TestReviseOrWithdrawRefusedOnceCompleted(t *testing.T) {
	e := newHookEnv(t)
	id, _ := e.sent(t)
	_ = e.a.emit(core.Receipt{CaseID: id, Action: "case.updated", ActorType: "agent", ActorID: "test",
		Data: map[string]any{"facts": map[string]any{"envelope_status": "completed"}}})
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err == nil {
		t.Fatal("a completed offer was withdrawn")
	}
	d := offerDraft()
	d.MonthlyGross = 130000
	if err := e.a.ReviseOffer(id, "dev", d); err == nil {
		t.Fatal("a completed offer was revised")
	}
	it := itemFor(e.a, id, "signature")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "completed") {
		t.Fatalf("item %+v: want the named owner and the completion", it)
	}
	if openApproval(e.a, id) != nil {
		t.Fatal("an approval was opened for a completed offer")
	}
}

// A void is ours only when this case's void step committed and the reason
// carries its exact reference; any other void (even one with some other
// cfoil_ref) goes to the named owner with its reason.
func TestForeignVoidGoesToOwner(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	if err := e.a.WithdrawOffer(id, "dev", "role closed"); err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest("PUT", e.mocks+"/esign/restapi/v2.1/accounts/standin-account/envelopes/"+env,
		strings.NewReader(`{"status":"voided","voidedReason":"sender cleanup [cfoil_ref:0123456789ab]"}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	e.a.readEnvelope(id, "test")
	it := itemFor(e.a, id, "signature")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "sender cleanup") {
		t.Fatalf("item %+v: want the foreign void with its reason for the named owner", it)
	}
}

// sentDraft sends an offer for d and returns its case and envelope.
func (e *hookEnv) sentDraft(t *testing.T, d OfferDraft) (string, string) {
	t.Helper()
	id, err := e.a.StartOffer("dev", d)
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, e.a, id)
	waitFor(t, "the envelope awaited", func() bool {
		c, _ := e.a.Case(id)
		return stepStatus(e.a, id, "signature") == core.StepRunning && factStr(c, "envelope_id") != ""
	})
	c, _ := e.a.Case(id)
	return id, factStr(c, "envelope_id")
}

// The duplicate-owner check is made again when HR Admin grants the
// correction, and an address pending in another open case's correction
// is refused.
func TestCorrectionOwnerRecheckedAtGrant(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	d2 := offerDraft()
	d2.AssociateID, d2.PersonalEmail = "59730", "other.cand@mail.example"
	id2, env2 := e.sentDraft(t, d2)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=bounced")
	e.admin(t, "/admin/esign/envelopes/"+env2+"/status?status=bounced")
	const x = "shared.addr@mail.example"
	if err := e.a.CorrectOfferAddress(id, "dev", x); err != nil {
		t.Fatal(err)
	}
	if err := e.a.CorrectOfferAddress(id2, "dev", x); err == nil {
		t.Fatal("an address pending in another case's correction was accepted")
	}
	// Meanwhile someone else comes to own the address.
	if err := e.a.contacts.Append(contactRecord{EmployeeID: "EMP-0999", PersonalEmail: x}); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err == nil {
		t.Fatal("a correction to an address another person now owns was granted")
	}
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("address on file %q, want the original", got)
	}
	found := false
	for _, it := range e.a.InDoubt(true) {
		if it.CaseID == id && it.OwnerID == "dev" && strings.Contains(it.Reason, "EMP-0999") {
			found = true
		}
	}
	if !found {
		t.Fatal("the refused grant did not go to the named owner")
	}
	if rec := e.envelopeRecord(t, env); rec["recipients"].(map[string]any)["signers"].([]any)[0].(map[string]any)["email"] != offerDraft().PersonalEmail {
		t.Fatal("the envelope was corrected")
	}
}

// A revision HR Admin rejects leaves the case exactly as it was: the
// previous document and terms in force, no new contact on file, and the
// original envelope still the live one.
func TestRejectedRevisionLeavesCaseUnchanged(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	before, _ := e.a.Case(id)
	keep := map[string]any{}
	for _, k := range []string{"document_hash", "offer_gross_inr", "personal_email_hash", "envelope_id", "template_version"} {
		keep[k] = before.Facts[k]
	}
	d := offerDraft()
	d.MonthlyGross = 150000
	d.PersonalEmail = "asha.revised@mail.example"
	if err := e.a.ReviseOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	ap := openApproval(e.a, id)
	if err := e.a.DecideApproval(ap.ID, "meera", "5529", false, nil, "terms not agreed"); err != nil {
		t.Fatal(err)
	}
	after, _ := e.a.Case(id)
	for k, v := range keep {
		if after.Facts[k] != v {
			t.Fatalf("fact %s = %v after the rejection, want %v", k, after.Facts[k], v)
		}
	}
	if factStr(after, "pending_action") != "" {
		t.Fatal("the rejected revision is still pending")
	}
	if got := e.a.offerEmail(id); got != offerDraft().PersonalEmail {
		t.Fatalf("address on file %q, want the original", got)
	}
	if owner := e.a.contactOwner(d.PersonalEmail); owner != "" {
		t.Fatalf("the revised address is on file for %s", owner)
	}
	if rec := e.envelopeRecord(t, env); rec["status"] != "sent" {
		t.Fatalf("original envelope %v, want still sent", rec["status"])
	}
	if stepStatus(e.a, id, "signature") != core.StepRunning {
		t.Fatal("the original envelope is no longer awaited")
	}
	doc, err := e.a.OfferDocument(id)
	if err != nil || core.Hash(doc) != keep["document_hash"] {
		t.Fatal("the document in force is not the original")
	}
}
