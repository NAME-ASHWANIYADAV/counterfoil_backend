package kernel

// Journey B step 5 (spec §5B, B9): once the envelope is completed, the
// combined signed PDF is downloaded, hashed and stored outside the
// receipts, and a receipt carries only its hash and size. A failed
// download, a file that is not a PDF, or two downloads that hash
// differently are retried on the next ticks and then go in doubt to the
// offer's named HR owner. Nothing is stored on a guess.

import (
	"bytes"
	"fmt"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// signedDocTries is how many attempts are made before a person decides.
const signedDocTries = 3

// offerOwner is the named HR owner of an offer: the HR Ops person who
// drafted it.
func (a *App) offerOwner(caseID string) string {
	rs := a.Receipts(0, caseID)
	for i := len(rs) - 1; i >= 0; i-- {
		if rs[i].Action == "case.opened" && rs[i].ActorType == "human" {
			return rs[i].ActorID
		}
	}
	return ""
}

// toOwner opens an in-doubt item for the offer's named HR owner, naming
// them in the reason.
func (a *App) toOwner(caseID, stepID, reason string) {
	owner := a.offerOwner(caseID)
	if owner != "" {
		reason += " — for " + a.userName(owner) + " (HR Ops, who drafted the offer)"
	}
	a.openInDoubtTo(caseID, stepID, "", "hrops", owner, reason, nil)
}

// SignedDocument returns an offer's stored signed PDF, checked against
// its hash.
func (a *App) SignedDocument(caseID string) ([]byte, error) {
	c, ok := a.Case(caseID)
	if !ok || c.Package != "offers" {
		return nil, fmt.Errorf("no offer %s", caseID)
	}
	h := factStr(c, "signed_document_hash")
	if h == "" {
		return nil, fmt.Errorf("no signed document is stored for %s", caseID)
	}
	return a.signed.Get(h)
}

func (a *App) downloadDocument(env string) ([]byte, error) {
	ad, _, err := a.adapters.Resolve(esignAction)
	if err != nil {
		return nil, err
	}
	d, ok := ad.(adapters.Documenter)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot download documents", ad.Name())
	}
	ctx, cancel := a.opCtx()
	defer cancel()
	return d.Document(ctx, env)
}

// fetchSignedDocument makes one attempt. It runs when the step starts and
// on each tick while the step is running.
func (a *App) fetchSignedDocument(caseID string, def StepDef) {
	if !a.docMu.TryLock() {
		return // another attempt is in progress
	}
	defer a.docMu.Unlock()
	c, ok := a.Case(caseID)
	if !ok || c.Status != core.CaseOpen || c.Steps[def.ID] == nil || c.Steps[def.ID].Status != core.StepRunning {
		return
	}
	env := factStr(c, "envelope_id")
	attempt := 1
	for _, r := range a.Receipts(0, caseID) {
		if r.Action == "esign.document.failed" && str(r.Data, "envelope_id") == env {
			attempt++
		}
	}
	if attempt > signedDocTries {
		return
	}
	doc, reason := a.downloadStable(env)
	if reason == "" {
		h, err := a.signed.Put(doc)
		if err == nil {
			_, err = a.signed.Get(h)
		}
		if err != nil {
			reason = "the downloaded document could not be stored and read back by its hash: " + err.Error()
		} else {
			_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "esign.document.stored", ActorType: "agent", ActorID: "esign_document",
				Evidence: core.EvAttributed,
				Data: map[string]any{"envelope_id": env, "sha256": h, "bytes": len(doc), "attempt": attempt,
					"note": "the combined signed PDF, downloaded twice with the same hash, stored outside the receipts"}})
			_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "case.updated", ActorType: "agent", ActorID: "esign_document",
				Data: map[string]any{"facts": map[string]any{"signed_document_hash": h}}})
			a.markStepDone(caseID, def, "agent:esign_document", false, core.EvAttributed,
				"signed PDF stored, sha256 "+core.Short(h))
			return
		}
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "esign.document.failed", ActorType: "agent", ActorID: "esign_document",
		Data: map[string]any{"envelope_id": env, "attempt": attempt, "of": signedDocTries, "reason": reason}})
	if attempt == signedDocTries {
		a.toOwner(caseID, def.ID, fmt.Sprintf("the signed document for envelope %s could not be secured after %d attempts (%s); a person looks in the e-signature system", env, attempt, reason))
	}
}

// downloadStable downloads the document twice and returns it only if
// both are a PDF with the same hash; otherwise it returns why not.
func (a *App) downloadStable(env string) ([]byte, string) {
	var first []byte
	for i := 0; i < 2; i++ {
		b, err := a.downloadDocument(env)
		if err != nil {
			return nil, "download failed: " + err.Error()
		}
		if !bytes.HasPrefix(b, []byte("%PDF-")) || !bytes.Contains(b[max(0, len(b)-1024):], []byte("%%EOF")) {
			return nil, "the download is not a complete PDF"
		}
		if i == 0 {
			first = b
		} else if core.Hash(b) != core.Hash(first) {
			return nil, "two downloads of the completed envelope hash differently (" + core.Short(core.Hash(first)) + " vs " + core.Short(core.Hash(b)) + ")"
		}
	}
	return first, ""
}
