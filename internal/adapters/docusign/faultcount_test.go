package docusign

import (
	"fmt"
	"testing"

	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/adapters/faultcount"
	"counterfoil/internal/core"
)

// 7.2: fault-injection counts against the httptest double of the DocuSign eSignature API (method:
// faultcount.Method).
func TestFaultCounts(t *testing.T) {
	for _, mode := range faultcount.Modes {
		f := newFake(t)
		docs := map[string][]byte{}
		a := newAdapter(t, f, docs)
		tg := faultcount.Target{Adapter: a, Double: "httptest double, DocuSign eSignature v2.1",
			Records: func() (int, error) { f.mu.Lock(); defer f.mu.Unlock(); return len(f.envs), nil },
			Intent:  func(i int) core.Intent { return offerN(docs, i) }}
		r, err := faultcount.Run(ctx, tg, mode, faultcount.Runs)
		if err != nil {
			t.Fatal(err)
		}
		t.Log(r.Marker())
		if err := r.Check(); err != nil {
			t.Error(err)
		}
	}
}

// offerN is run i's synthetic offer; the values are made up.
func offerN(docs map[string][]byte, i int) core.Intent {
	ref := fmt.Sprintf("OFFER-%d-1", 75000+i)
	doc := []byte("<p>offer " + ref + "</p>")
	h := core.Hash(doc)
	docs[h] = doc
	args := map[string]any{"employee_id": fmt.Sprint(75000 + i), "offer_ref": ref, "signer_name": "Synthetic Signer",
		"signer_email": "signer@mail.example", "document_hash": h, "template_version": "offer-v1", "subject": "Your offer"}
	return core.Intent{Key: core.IntentKey(ref, "approve_send", esign.ActCreate, args), CaseID: ref, Action: esign.ActCreate, Args: args}
}
