package esign

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
	"counterfoil/internal/mocksrv"
)

var ctx = context.Background()

type env struct {
	ad   *Adapter
	srv  *httptest.Server
	docs map[string][]byte
}

func newEnv(t *testing.T) *env {
	t.Helper()
	root := filepath.Join("..", "..", "..")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join(root, "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(ms.Handler())
	t.Cleanup(srv.Close)
	c, err := adapters.LoadContract(filepath.Join(root, "integrations", "contracts", "esign_standin.json"))
	if err != nil {
		t.Fatal(err)
	}
	e := &env{srv: srv, docs: map[string][]byte{}}
	e.ad = New(srv.URL+"/esign/restapi", "standin-account", c, nil, func(h string) ([]byte, error) {
		b, ok := e.docs[h]
		if !ok {
			return nil, fmt.Errorf("no document %s", h)
		}
		return b, nil
	})
	return e
}

// synthetic offer; the values are made up.
func (e *env) create(caseID string) core.Intent {
	doc := []byte("<p>offer " + caseID + "</p>")
	h := core.Hash(doc)
	e.docs[h] = doc
	args := map[string]any{"employee_id": "59729", "offer_ref": caseID, "signer_name": "Asha Verma",
		"signer_email": "asha.verma@mail.example", "document_hash": h, "template_version": "offer-v1", "subject": "Offer"}
	return core.Intent{Key: core.IntentKey(caseID, "approve_send", ActCreate, args), CaseID: caseID, StepID: "approve_send",
		Action: ActCreate, Target: "esign", Args: args}
}

func (e *env) stats(t *testing.T) map[string]any {
	t.Helper()
	resp, err := http.Get(e.srv.URL + "/admin/esign/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func TestCreateFindReadBackAttributed(t *testing.T) {
	e := newEnv(t)
	in := e.create("OFFER-59729-1")
	if _, found, err := e.ad.Find(ctx, in); err != nil || found {
		t.Fatalf("find before send: %v %v", found, err)
	}
	rep, err := e.ad.Send(ctx, in)
	if err != nil || rep.Status != 201 || rep.ID == "" {
		t.Fatalf("send: %+v %v", rep, err)
	}
	rec, found, err := e.ad.Find(ctx, in)
	if err != nil || !found || rec["id"] != rep.ID {
		t.Fatalf("find after send: %v %v %v", rec, found, err)
	}
	v, _ := e.ad.ReadBack(ctx, in, rep)
	if v.State != adapters.StateApplied || v.Evidence != core.EvAttributed || v.ExternalRef != rep.ID {
		t.Fatalf("verdict %+v", v)
	}
	got, err := e.ad.Get(ctx, ActCreate, rep.ID)
	if err != nil || got["status"] != "sent" || CustomField(got, FieldDocument) != in.Args["document_hash"] {
		t.Fatalf("get: %v %v", got, err)
	}
}

// The adapter sends only the bytes HR Admin approved: a document whose
// bytes no longer hash to the approved hash is never sent.
func TestCreateRefusesChangedDocument(t *testing.T) {
	e := newEnv(t)
	in := e.create("OFFER-59729-1")
	e.docs[in.Args["document_hash"].(string)] = []byte("<p>changed</p>")
	if _, err := e.ad.Send(ctx, in); err == nil {
		t.Fatal("a document that does not match its approved hash was sent")
	}
	if n := e.stats(t)["envelopes"]; n != float64(0) {
		t.Fatalf("envelopes = %v, want 0", n)
	}
}

// Two envelopes carrying our reference: Find errs, so the dispatcher
// sends nothing more and a person looks.
func TestFindTwoEnvelopesIsAnError(t *testing.T) {
	e := newEnv(t)
	in := e.create("OFFER-59729-1")
	for i := 0; i < 2; i++ {
		if _, err := e.ad.Send(ctx, in); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := e.ad.Find(ctx, in); err == nil {
		t.Fatal("two envelopes with our reference were not an error")
	}
	if v, _ := e.ad.ReadBack(ctx, in, adapters.Reply{}); v.State != adapters.StateUnknown {
		t.Fatalf("verdict %+v, want unknown", v)
	}
}

func TestVoidAndCorrectReadBack(t *testing.T) {
	e := newEnv(t)
	cr := e.create("OFFER-59729-1")
	rep, err := e.ad.Send(ctx, cr)
	if err != nil {
		t.Fatal(err)
	}
	fix := map[string]any{"employee_id": "59729", "offer_ref": "OFFER-59729-1", "envelope_id": rep.ID,
		"signer_name": "Asha Verma", "signer_email": "asha.v@mail.example"}
	corr := core.Intent{Key: core.IntentKey("OFFER-59729-1", "correct", ActCorrect, fix), Action: ActCorrect, Args: fix}
	if v, _ := e.ad.ReadBack(ctx, corr, adapters.Reply{}); v.State != adapters.StateNotApplied {
		t.Fatalf("correct before send: %+v", v)
	}
	if _, err := e.ad.Send(ctx, corr); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.ad.ReadBack(ctx, corr, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvObserved {
		t.Fatalf("correct: %+v", v)
	}
	va := map[string]any{"employee_id": "59729", "offer_ref": "OFFER-59729-1", "envelope_id": rep.ID, "reason": "offer withdrawn"}
	void := core.Intent{Key: core.IntentKey("OFFER-59729-1", "void", ActVoid, va), Action: ActVoid, Args: va}
	if _, err := e.ad.Send(ctx, void); err != nil {
		t.Fatal(err)
	}
	if v, _ := e.ad.ReadBack(ctx, void, adapters.Reply{}); v.State != adapters.StateApplied || v.Evidence != core.EvAttributed {
		t.Fatalf("void: %+v", v)
	}
}
