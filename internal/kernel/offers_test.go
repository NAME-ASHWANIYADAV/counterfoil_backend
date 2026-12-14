package kernel

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"counterfoil/internal/adapters/adaptertest"
	"counterfoil/internal/core"
)

// esignFields is every argument the offers package sends to esign.
var esignFields = []string{"employee_id", "offer_ref", "signer_name", "signer_email", "document_hash", "template_version", "subject"}

// newOfferApp is a kernel whose esign family goes to an in-memory fake,
// with the offers package activated by two named people.
func newOfferApp(t *testing.T) (*App, *adaptertest.Fake) {
	t.Helper()
	f := adaptertest.New("esignfake", "esign.envelope.create", "esign.envelope.void", "esign.envelope.correct", "hris.offer.update")
	spec := f.Spec.Actions["esign.envelope.create"]
	spec.WriteFields = esignFields
	spec.IdentityFields = []string{"offer_ref", "document_hash"}
	f.Spec.Actions["esign.envelope.create"] = spec
	a := newFakeApp(t, fakeRegistry(t, f, "esign", "hris"), t.TempDir())
	if err := a.Activate("offers", "meera", "dev"); err != nil {
		t.Fatalf("activate offers: %v", err)
	}
	return a, f
}

// synthetic candidate; the values are made up.
func offerDraft() OfferDraft {
	return OfferDraft{
		AssociateID: "59729", Name: "Asha Verma", PersonalEmail: "asha.verma@mail.example",
		Title: "Software Engineer", Location: "Gurugram", ManagerID: "EMP-0870",
		JoiningDate: "2027-01-11", MonthlyGross: 125000,
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func openApproval(a *App, caseID string) *core.Approval {
	for _, ap := range a.ApprovalsFor("meera") {
		if ap.CaseID == caseID && ap.Status == core.ApprovalOpen {
			return ap
		}
	}
	return nil
}

func countReceipts(a *App, caseID, action string) int {
	n := 0
	for _, r := range a.Receipts(0, caseID) {
		if r.Action == action {
			n++
		}
	}
	return n
}

// §5B steps 1-2 and §6: HR Ops renders, HR Admin (a different person)
// approves under RSV-2, and the mandate binds the document's hash.
func TestOfferMakerCheckerUnderRSV2(t *testing.T) {
	a, f := newOfferApp(t)
	if _, err := a.StartOffer("meera", offerDraft()); err == nil {
		t.Fatal("HR Admin opened an offer; the maker is HR Ops")
	}
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	if id != "OFFER-59729-1" {
		t.Fatalf("case id %s, want OFFER-59729-1 (spec §3.7)", id)
	}
	c, _ := a.Case(id)
	docHash := factStr(c, "document_hash")
	doc, err := a.OfferDocument(id)
	if err != nil || core.Hash(doc) != docHash {
		t.Fatalf("stored document does not hash to the case's document_hash: %v", err)
	}
	ap := openApproval(a, id)
	if ap == nil || ap.ReservedID != "RSV-2" {
		t.Fatalf("no open RSV-2 approval for meera: %+v", ap)
	}
	args, _ := ap.Request["args"].(map[string]any)
	if ap.Request["action"] != "esign.envelope.create" || args["document_hash"] != docHash {
		t.Fatalf("the approval does not bind the document hash: %+v", ap.Request)
	}
	// The maker cannot check.
	if err := a.DecideApproval(ap.ID, "dev", "4418", true, nil, ""); err == nil {
		t.Fatal("the maker approved their own offer")
	}
	if err := a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	if f.SendCount != 1 {
		t.Fatalf("sends = %d, want 1", f.SendCount)
	}
	var m *core.Mandate
	for _, r := range a.Receipts(0, id) {
		if r.Action == "mandate.issued" {
			mm, _ := asJSON[core.Mandate](r.Data["mandate"])
			m = &mm
		}
	}
	if m == nil || m.ApproverID != "meera" || m.RequestHash != core.MustHashCanon(ap.Request) {
		t.Fatalf("mandate %+v does not bind the approved request", m)
	}
}

// B1: the offer is edited after HR Admin saw it. The approval binds the
// old document; the gate refuses it, nothing is sent, and a fresh
// approval for the new document goes to HR Admin.
func TestB1OfferEditedAfterApprovalRefused(t *testing.T) {
	a, f := newOfferApp(t)
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	old := openApproval(a, id)
	c, _ := a.Case(id)
	oldHash := factStr(c, "document_hash")
	d := offerDraft()
	d.MonthlyGross = 135000
	if err := a.EditOffer(id, "dev", d); err != nil {
		t.Fatal(err)
	}
	c, _ = a.Case(id)
	newHash := factStr(c, "document_hash")
	if newHash == oldHash {
		t.Fatal("editing the gross did not change the document hash")
	}
	if err := a.DecideApproval(old.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a fresh approval", func() bool { ap := openApproval(a, id); return ap != nil && ap.ID != old.ID })
	if f.SendCount != 0 {
		t.Fatalf("an envelope was sent for a document HR Admin did not approve (%d sends)", f.SendCount)
	}
	refused := false
	for _, r := range a.Receipts(0, id) {
		if r.Action == "effect.refused" && strings.Contains(str(r.Data, "reason"), "does not match mandate") {
			refused = true
		}
	}
	if !refused {
		t.Fatal("no refusal receipt naming the hash mismatch")
	}
	fresh := openApproval(a, id)
	if args, _ := fresh.Request["args"].(map[string]any); args["document_hash"] != newHash {
		t.Fatalf("the fresh approval binds %v, want the edited document %s", args["document_hash"], newHash)
	}
	if err := a.DecideApproval(fresh.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	if f.SendCount != 1 {
		t.Fatalf("sends = %d, want 1", f.SendCount)
	}
	// Once the envelope is out, the offer can no longer be edited here.
	if err := a.EditOffer(id, "dev", offerDraft()); err == nil {
		t.Fatal("an offer out for signature was edited in place")
	}
}

// The candidate's personal address reaches the e-signature system but
// never the receipts: they carry its hash.
func TestOfferPersonalEmailNeverInReceipts(t *testing.T) {
	a, f := newOfferApp(t)
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	ap := openApproval(a, id)
	if err := a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	sent := false
	for _, rec := range f.Records {
		if args, _ := rec["args"].(map[string]any); args["signer_email"] == offerDraft().PersonalEmail {
			sent = true
		}
	}
	if !sent {
		t.Fatal("the envelope did not go to the candidate's personal address")
	}
	raw, err := os.ReadFile(filepath.Join(a.Config().DataDir, "receipts.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), offerDraft().PersonalEmail) {
		t.Fatal("a receipt carries the personal email")
	}
}

// A second offer for the same associate while one is open is refused; an
// unknown template version is refused.
func TestOfferInputRefusals(t *testing.T) {
	a, _ := newOfferApp(t)
	if _, err := a.StartOffer("dev", offerDraft()); err != nil {
		t.Fatal(err)
	}
	if _, err := a.StartOffer("dev", offerDraft()); err == nil {
		t.Fatal("a second open offer for the same associate")
	}
	d := offerDraft()
	d.AssociateID, d.TemplateVersion = "59730", "offer-v999"
	if _, err := a.StartOffer("dev", d); err == nil {
		t.Fatal("an unknown template version was accepted")
	}
	d.TemplateVersion, d.MonthlyGross = "", 0
	if _, err := a.StartOffer("dev", d); err == nil {
		t.Fatal("an offer with no gross was accepted")
	}
}

// An offer cannot name an associate who already has a record, a case or a
// personal address on file: it would rebind someone else's address.
func TestOfferRefusesAnExistingIdentity(t *testing.T) {
	a, _ := newOfferApp(t)
	d := offerDraft()
	if err := a.contacts.Append(contactRecord{EmployeeID: "60001", PersonalEmail: "someone.else@mail.example"}); err != nil {
		t.Fatal(err)
	}
	d.AssociateID = "60001"
	if _, err := a.StartOffer("dev", d); err == nil {
		t.Fatal("an offer rebound an associate whose personal address is already on file")
	}
	if a.personalEmail("60001") != "someone.else@mail.example" {
		t.Fatal("the associate's address on file changed")
	}
	// Another associate's address cannot be reused by an edit either.
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	e := offerDraft()
	e.PersonalEmail = "someone.else@mail.example"
	if err := a.EditOffer(id, "dev", e); err == nil {
		t.Fatal("an edit took another associate's personal address")
	}
	// The offer's signer address is kept per case, not per employee.
	if a.personalEmail("59729") != "" {
		t.Fatal("the offer wrote the associate's joiner address")
	}
}

func TestOfferRefusesAnEmployeeOrOpenCase(t *testing.T) {
	a, _ := newOfferApp(t)
	if err := a.emit(core.Receipt{Action: "employee.created", ActorType: "system", ActorID: "test",
		Data: map[string]any{"employee": core.Employee{ID: "60002", Name: "Ravi Iyer"}}}); err != nil {
		t.Fatal(err)
	}
	d := offerDraft()
	d.AssociateID, d.PersonalEmail = "60002", "ravi.iyer@mail.example"
	if _, err := a.StartOffer("dev", d); err == nil {
		t.Fatal("an offer opened for an existing employee record")
	}
	openTestCase(t, a, "JOIN-60003", "onboarding", "60003")
	d.AssociateID, d.PersonalEmail = "60003", "x.60003@mail.example"
	if _, err := a.StartOffer("dev", d); err == nil {
		t.Fatal("an offer opened beside another open case for the same associate")
	}
}

// A stale approval never releases a document, even when the offer is
// edited back to the text it bound (A -> B -> A).
func TestOfferEditBackDoesNotRevive(t *testing.T) {
	a, f := newOfferApp(t)
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	stale := openApproval(a, id)
	b := offerDraft()
	b.MonthlyGross = 135000
	if err := a.EditOffer(id, "dev", b); err != nil {
		t.Fatal(err)
	}
	if err := a.EditOffer(id, "dev", offerDraft()); err != nil {
		t.Fatal(err)
	}
	if err := a.DecideApproval(stale.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a fresh approval", func() bool { ap := openApproval(a, id); return ap != nil && ap.ID != stale.ID })
	if f.SendCount != 0 {
		t.Fatalf("a stale approval released an envelope (%d sends)", f.SendCount)
	}
	// The stale mandate is revoked: nothing can find it again.
	for _, r := range a.Receipts(0, id) {
		if r.Action == "mandate.issued" {
			m, _ := asJSON[core.Mandate](r.Data["mandate"])
			if mm, _ := a.mandateByID(m.ID); mm.UsedAt.IsZero() {
				t.Fatalf("mandate %s is still usable", m.ID)
			}
		}
	}
	if _, err := a.GateEffect(id, "esign.envelope.create", a.effectArgs(mustCase(t, a, id), a.mustStepDef(id, "approve_send"))); err == nil {
		t.Fatal("the gate released the offer without a fresh approval")
	}
	fresh := openApproval(a, id)
	if err := a.DecideApproval(fresh.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	if f.SendCount != 1 {
		t.Fatalf("sends = %d, want 1", f.SendCount)
	}
}
