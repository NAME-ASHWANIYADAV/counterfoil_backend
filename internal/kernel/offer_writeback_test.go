package kernel

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/intake"
)

const testHRISKey = "test-hris-key" // a test value, not a secret

// newWriteBackEnv is the hook environment plus a Darwinbox stand-in the
// hris family writes to, with offers and onboarding both active.
func newWriteBackEnv(t *testing.T) (*hookEnv, *hris.Store, string) {
	t.Helper()
	store := hris.NewStore(map[string]hris.Associate{}, nil)
	srv := httptest.NewServer(hris.NewServer(store, testHRISKey, nil))
	t.Cleanup(srv.Close)
	base := srv.URL + "/darwinbox"
	e := newHookEnvWith(t, func(c *Config) { c.HRISURL = base; c.HRISKey = testHRISKey })
	if err := e.a.Activate("onboarding", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	return e, store, base
}

// §5B step 6 and 4.8: offer signed -> signed PDF stored -> Darwinbox
// write-back verified (attributed) -> the stand-in shows a pending joiner
// -> an intake poll raises joiner.pending -> JOIN-<id> opens. Journey A
// starts from Journey B's verified effect.
func TestOfferSignedWriteBackStartsJourneyA(t *testing.T) {
	e, store, base := newWriteBackEnv(t)
	id, _ := e.completed(t)
	waitFor(t, "the write-back verified", func() bool { return stepStatus(e.a, id, "hris_update") == core.StepDone })
	c, _ := e.a.Case(id)
	if c.Steps["hris_update"].Evidence != core.EvAttributed {
		t.Fatalf("write-back evidence %q, want attributed", c.Steps["hris_update"].Evidence)
	}
	if c.Status != core.CaseClosed {
		t.Fatal("the offer case did not close after the write-back")
	}
	rec, ok := store.Get(offerDraft().AssociateID)
	if !ok || rec.Status != "Pending" || rec.OfferDocumentSHA256 != factStr(c, "signed_document_hash") || rec.OfferRef != id {
		t.Fatalf("HRIS record %+v", rec)
	}
	p := &intake.Poller{Source: hris.NewClient(base, testHRISKey, nil), Emit: e.a.IngestEvent, Hold: e.a.HoldEvents, Seen: e.a.SeenHRISKey}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := p.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if n := countAction(e.a, "hris.event"); n != 1 {
		t.Fatalf("hris events = %d, want 1 (joiner.pending)", n)
	}
	e.a.Tick()
	jc, ok := e.a.Case("JOIN-" + offerDraft().AssociateID)
	if !ok || jc.Package != "onboarding" || factStr(jc, "joining_date") != offerDraft().JoiningDate {
		t.Fatalf("joiner case %+v ok=%v", jc, ok)
	}
	noPersonalEmail(t, e.a, id, offerDraft().PersonalEmail)
	noPersonalEmail(t, e.a, jc.ID, offerDraft().PersonalEmail)
}

// The write-back is found before it is sent: a record already carrying
// our reference and document is not written twice (restart safety).
func TestOfferWriteBackFoundBeforeSend(t *testing.T) {
	e, store, _ := newWriteBackEnv(t)
	id, _ := e.completed(t)
	waitFor(t, "the write-back verified", func() bool { return stepStatus(e.a, id, "hris_update") == core.StepDone })
	before := store.UpdatedAt(offerDraft().AssociateID)
	c, _ := e.a.Case(id)
	ad, _, err := e.a.Adapters().Resolve("hris.offer.update")
	if err != nil {
		t.Fatal(err)
	}
	var in core.Intent
	for _, x := range e.a.ledger.All() {
		if x.CaseID == id && x.StepID == "hris_update" {
			in = x
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, found, err := ad.Find(ctx, in); err != nil || !found {
		t.Fatalf("Find = %v, %v; want found", found, err)
	}
	if !store.UpdatedAt(offerDraft().AssociateID).Equal(before) || factStr(c, "signed_document_hash") == "" {
		t.Fatal("finding wrote to the HRIS")
	}
}

// A record for the associate that does not carry this offer's reference
// is someone else's (or a workbook row): the write-back fails closed, in
// doubt to HR Ops, and the record is not touched.
func TestOfferWriteBackRefusesForeignRecord(t *testing.T) {
	store := hris.NewStore(map[string]hris.Associate{
		offerDraft().AssociateID: {ID: offerDraft().AssociateID, Name: "Existing Person", Status: "Pending"},
	}, nil)
	srv := httptest.NewServer(hris.NewServer(store, testHRISKey, nil))
	t.Cleanup(srv.Close)
	e := newHookEnvWith(t, func(c *Config) { c.HRISURL = srv.URL + "/darwinbox"; c.HRISKey = testHRISKey })
	id, _ := e.completed(t)
	waitFor(t, "the write-back in doubt", func() bool { return stepStatus(e.a, id, "hris_update") == core.StepInDoubt })
	if rec, _ := store.Get(offerDraft().AssociateID); rec.Name != "Existing Person" || rec.OfferRef != "" {
		t.Fatalf("the foreign record was changed: %+v", rec)
	}
	if n := countReceipts(e.a, id, "effect.dispatched"); n != 1 {
		t.Fatalf("dispatched = %d, want 1 (the envelope only; nothing sent to the HRIS)", n)
	}
	if it := itemFor(e.a, id, "hris_update"); it == nil || it.OwnerRole != "hrops" {
		t.Fatalf("item %+v, want HR Ops", it)
	}
}
