package kernel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

// newESignApp is a kernel over the mock server (e-signature stand-in
// included) with the offers package active. mocksURL, when set, points it
// at an existing mock server.
func newESignApp(t *testing.T, mocksURL string) (*App, *httptest.Server) {
	t.Helper()
	a, srv := newTestApp(t, func(c *Config) {
		if mocksURL != "" {
			c.MocksURL = mocksURL
		}
	})
	if err := a.Activate("offers", "meera", "dev"); err != nil {
		t.Fatalf("activate offers: %v", err)
	}
	return a, srv
}

func esignStats(t *testing.T, mocksURL string) map[string]any {
	t.Helper()
	resp, err := http.Get(mocksURL + "/admin/esign/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return out
}

func approveOffer(t *testing.T, a *App, id string) {
	t.Helper()
	ap := openApproval(a, id)
	if ap == nil {
		t.Fatalf("no open approval on %s", id)
	}
	if err := a.DecideApproval(ap.ID, "meera", "5529", true, nil, ""); err != nil {
		t.Fatal(err)
	}
}

// §5B step 3 through the esign binding: the envelope is created in the
// stand-in and read back by our reference (attributed).
func TestOfferEnvelopeThroughESignBinding(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a, srv := newESignApp(t, "")
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, a, id)
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	c, _ := a.Case(id)
	if st := c.Steps["approve_send"]; st.Evidence != core.EvAttributed {
		t.Fatalf("evidence %q, want attributed", st.Evidence)
	}
	if n := esignStats(t, srv.URL)["envelopes"]; n != float64(1) {
		t.Fatalf("envelopes = %v, want 1", n)
	}
}

// B4: the envelope is created, then our call times out (the reply is
// lost). Read-back by our custom field finds it; nothing is sent again.
func TestB4EnvelopeCreatedReplyLost(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a, srv := newESignApp(t, "")
	inj, ok := a.Fault("esign_standin")
	if !ok {
		t.Fatal("no fault injector on esign_standin")
	}
	if err := inj.Set(fault.Fault{Mode: fault.DropReplyAfterSend, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	id, err := a.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, a, id)
	waitFor(t, "the envelope step done", func() bool { return stepStatus(a, id, "approve_send") == core.StepDone })
	if n := esignStats(t, srv.URL)["envelopes"]; n != float64(1) {
		t.Fatalf("envelopes = %v, want exactly 1", n)
	}
}

// B4 across a restart that lost the ledger (spec §3.7, I12): the same
// offer re-derives the same reference, Find by custom field hits, and no
// second envelope is created.
func TestB4RestartFindsEnvelopeNoDuplicate(t *testing.T) {
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	a1, srv := newESignApp(t, "")
	id, err := a1.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	approveOffer(t, a1, id)
	waitFor(t, "the first envelope", func() bool { return stepStatus(a1, id, "approve_send") == core.StepDone })

	a2, _ := newESignApp(t, srv.URL) // fresh data dir: chain and ledger gone
	id2, err := a2.StartOffer("dev", offerDraft())
	if err != nil {
		t.Fatal(err)
	}
	if id2 != id {
		t.Fatalf("restart derived %s, want %s", id2, id)
	}
	approveOffer(t, a2, id2)
	waitFor(t, "the step done after restart", func() bool { return stepStatus(a2, id2, "approve_send") == core.StepDone })
	if countReceipts(a2, id2, "effect.found_existing") != 1 || countReceipts(a2, id2, "effect.dispatched") != 0 {
		t.Fatal("after the restart the envelope was not found by our reference before sending")
	}
	if n := esignStats(t, srv.URL)["envelopes"]; n != float64(1) {
		t.Fatalf("envelopes = %v, want 1 (no duplicate)", n)
	}
}
