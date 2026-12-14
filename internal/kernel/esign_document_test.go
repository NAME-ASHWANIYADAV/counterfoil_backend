package kernel

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"counterfoil/internal/core"
)

// completed sends an offer and has the candidate sign it (webhook on).
func (e *hookEnv) completed(t *testing.T) (string, string) {
	t.Helper()
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	return id, env
}

// B9 (happy path, spec §5B step 5): on completion the combined signed PDF
// is downloaded, hashed, stored and receipted by hash only.
func TestB9SignedDocumentStoredWithHash(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.completed(t)
	if st := stepStatus(e.a, id, "signed_doc"); st != core.StepDone {
		t.Fatalf("signed_doc = %q, want done", st)
	}
	c, _ := e.a.Case(id)
	h := factStr(c, "signed_document_hash")
	doc, err := e.a.SignedDocument(id)
	if err != nil {
		t.Fatal(err)
	}
	if core.Hash(doc) != h || !bytes.HasPrefix(doc, []byte("%PDF-")) || !bytes.Contains(doc, []byte("%%EOF")) {
		t.Fatalf("stored document %d bytes, hash %s vs fact %s", len(doc), core.Hash(doc), h)
	}
	if !bytes.Contains(doc, []byte(env)) {
		t.Fatal("the signed PDF does not name its envelope")
	}
	if n := countReceipts(e.a, id, "esign.document.stored"); n != 1 {
		t.Fatalf("stored receipts = %d, want 1", n)
	}
	for _, r := range e.a.Receipts(0, id) {
		raw, _ := json.Marshal(r)
		if strings.Contains(string(raw), offerDraft().PersonalEmail) {
			t.Fatalf("a receipt carries the personal address: %s", r.Action)
		}
	}
}

// B9: the download fails. It is retried on the next ticks, then goes in
// doubt to a named HR owner; nothing is guessed.
func TestB9DownloadFailsRetriedThenInDoubt(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/document?mode=fail")
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	if st := stepStatus(e.a, id, "signed_doc"); st != core.StepRunning {
		t.Fatalf("after one failed download signed_doc = %q, want running (retry)", st)
	}
	e.a.Tick()
	if n := countReceipts(e.a, id, "esign.document.failed"); n != 2 {
		t.Fatalf("failed attempts = %d, want 2", n)
	}
	e.a.Tick()
	if st := stepStatus(e.a, id, "signed_doc"); st != core.StepInDoubt {
		t.Fatalf("after three failures signed_doc = %q, want in_doubt", st)
	}
	it := itemFor(e.a, id, "signed_doc")
	if it == nil || it.OwnerID != "dev" || !strings.Contains(it.Reason, "download") {
		t.Fatalf("in-doubt item %+v: want owner dev (who drafted the offer) and the reason", it)
	}
	e.a.Tick()
	if n := countReceipts(e.a, id, "esign.document.failed"); n != 3 {
		t.Fatalf("failed attempts = %d after in doubt, want 3 (no silent retry)", n)
	}
}

// B9: a transient failure is retried and the document then stored.
func TestB9DownloadRecoversOnRetry(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/document?mode=fail")
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	e.admin(t, "/admin/esign/envelopes/"+env+"/document?mode=ok")
	e.a.Tick()
	if st := stepStatus(e.a, id, "signed_doc"); st != core.StepDone {
		t.Fatalf("signed_doc = %q, want done after the retry", st)
	}
}

// B9: two downloads of the same completed envelope hash differently: the
// document is not stable, so nothing is stored; retried, then in doubt.
func TestB9HashDiffersInDoubt(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/document?mode=unstable")
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	e.a.Tick()
	e.a.Tick()
	if st := stepStatus(e.a, id, "signed_doc"); st != core.StepInDoubt {
		t.Fatalf("signed_doc = %q, want in_doubt", st)
	}
	if it := itemFor(e.a, id, "signed_doc"); it == nil || !strings.Contains(it.Reason, "hash") {
		t.Fatalf("in-doubt item %+v: want the hash mismatch as the reason", it)
	}
	if c, _ := e.a.Case(id); factStr(c, "signed_document_hash") != "" {
		t.Fatal("an unstable document was recorded as the signed document")
	}
}
