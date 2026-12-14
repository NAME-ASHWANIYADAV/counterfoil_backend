package kernel

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
	"counterfoil/internal/mocksrv"
)

const testConnectKey = "test-connect-key" // a test value, not a secret

type hookEnv struct {
	a     *App
	mocks string // mock server base URL
}

// newHookEnv runs the mock server with Connect webhooks pointed at the
// kernel's hook handler, signed with a test key.
func newHookEnv(t *testing.T) *hookEnv {
	t.Helper()
	return newHookEnvWith(t)
}

func newHookEnvWith(t *testing.T, opts ...func(*Config)) *hookEnv {
	t.Helper()
	t.Setenv("CFOIL_DEMO_DATE", "2026-12-15")
	ms, err := mocksrv.New(t.TempDir(), filepath.Join("..", "..", "rules", "employees.json"))
	if err != nil {
		t.Fatal(err)
	}
	msrv := httptest.NewServer(ms.Handler())
	t.Cleanup(msrv.Close)
	a, _ := newTestApp(t, append([]func(*Config){func(c *Config) { c.MocksURL = msrv.URL; c.ConnectHMAC = testConnectKey }}, opts...)...)
	if err := a.Activate("offers", "meera", "dev"); err != nil {
		t.Fatal(err)
	}
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		code, msg := a.ESignHook(body, r.Header)
		http.Error(w, msg, code)
	}))
	t.Cleanup(hook.Close)
	ms.SetConnect(hook.URL, testConnectKey)
	return &hookEnv{a: a, mocks: msrv.URL}
}

// sent opens an offer, approves it and waits until the envelope is out
// and awaited.
func (e *hookEnv) sent(t *testing.T) (string, string) {
	t.Helper()
	id, err := e.a.StartOffer("dev", offerDraft())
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

// admin calls a stand-in admin knob and returns the webhook status codes.
func (e *hookEnv) admin(t *testing.T, path string) []int {
	t.Helper()
	resp, err := http.Post(e.mocks+path, "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out struct {
		Delivered []int  `json:"delivered"`
		Err       string `json:"delivery_error"`
	}
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if out.Err != "" {
		t.Fatalf("%s: %s", path, out.Err)
	}
	return out.Delivered
}

// A verified webhook is a hint: the kernel reads the envelope back and
// acts on the e-signature system's own record.
func TestWebhookHintReadBackCompletes(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	if codes := e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed"); len(codes) != 1 || codes[0] != 200 {
		t.Fatalf("webhook codes %v", codes)
	}
	if stepStatus(e.a, id, "signature") != core.StepDone {
		t.Fatal("the signature step did not close on the read-back after the webhook")
	}
	c, _ := e.a.Case(id)
	if c.Steps["signature"].Evidence != core.EvAttributed || factStr(c, "envelope_status") != "completed" {
		t.Fatalf("signature evidence %q, status %q", c.Steps["signature"].Evidence, factStr(c, "envelope_status"))
	}
	if countReceipts(e.a, id, "esign.webhook.received") != 1 || countReceipts(e.a, id, "esign.envelope.read") == 0 {
		t.Fatal("the webhook or its read-back has no receipt")
	}
}

// A verified webhook claiming a status the record does not show changes
// nothing: the webhook is never truth.
func TestWebhookClaimIsNotTruth(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	body := []byte(`{"event":"envelope-completed","data":{"envelopeId":"` + env +
		`","envelopeSummary":{"status":"completed","statusChangedDateTime":"2026-12-15T10:00:00Z"}}}`)
	h := http.Header{}
	h.Set("X-DocuSign-Signature-1", mocksrv.ConnectSignature(testConnectKey, body))
	if code, _ := e.a.ESignHook(body, h); code != 200 {
		t.Fatalf("verified webhook refused: %d", code)
	}
	if stepStatus(e.a, id, "signature") != core.StepRunning {
		t.Fatal("the step moved on a webhook's claim the record does not show")
	}
	if c, _ := e.a.Case(id); factStr(c, "envelope_status") != "sent" {
		t.Fatalf("envelope status %q, want sent (the record)", factStr(c, "envelope_status"))
	}
}

// B7: a forged or unsigned webhook is refused with 401, changes nothing,
// and leaves a receipt of the refusal that carries no payload PII.
func TestB7ForgedOrUnsignedWebhookRefused(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	// The record moves, but only forged and unsigned webhooks announce it.
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed&webhook=none")
	before := len(e.a.Receipts(0, id))
	for _, mode := range []string{"forged", "unsigned"} {
		if codes := e.admin(t, "/admin/esign/envelopes/"+env+"/webhook?mode="+mode); len(codes) != 1 || codes[0] != 401 {
			t.Fatalf("%s webhook: codes %v, want [401]", mode, codes)
		}
	}
	if stepStatus(e.a, id, "signature") != core.StepRunning || len(e.a.Receipts(0, id)) != before {
		t.Fatal("a refused webhook changed the case")
	}
	refusals := 0
	for _, r := range e.a.Receipts(0, "") {
		if r.Action != "esign.webhook.refused" {
			continue
		}
		refusals++
		raw, _ := json.Marshal(r)
		for _, pii := range []string{offerDraft().PersonalEmail, offerDraft().Name} {
			if strings.Contains(string(raw), pii) {
				t.Fatalf("refusal receipt carries payload PII: %s", raw)
			}
		}
	}
	if refusals != 1 {
		t.Fatalf("refusal receipts = %d, want 1 (one per window; the rest are counted)", refusals)
	}
}

// A webhook with no Connect key configured is refused too: fail closed.
func TestWebhookNoKeyFailsClosed(t *testing.T) {
	a, _ := newTestApp(t, func(c *Config) { c.ConnectHMAC = "" })
	t.Setenv("CFOIL_DOCUSIGN_CONNECT_HMAC", "")
	body := []byte(`{"data":{"envelopeId":"x"}}`)
	h := http.Header{}
	h.Set("X-DocuSign-Signature-1", mocksrv.ConnectSignature("", body))
	if code, _ := a.ESignHook(body, h); code != 401 {
		t.Fatalf("code %d, want 401", code)
	}
}

// B3: the same webhook delivered twice changes nothing twice: one
// received receipt, one read-back, one status change.
func TestB3DuplicateWebhookOnce(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=declined&webhook=none")
	if codes := e.admin(t, "/admin/esign/envelopes/"+env+"/webhook?mode=duplicate"); len(codes) != 2 || codes[0] != 200 || codes[1] != 200 {
		t.Fatalf("codes %v, want [200 200]", codes)
	}
	if n := countReceipts(e.a, id, "esign.webhook.received"); n != 1 {
		t.Fatalf("received receipts = %d, want 1", n)
	}
	if n := countReceipts(e.a, id, "esign.envelope.read"); n != 1 {
		t.Fatalf("read-backs = %d, want 1", n)
	}
	if n := countReceipts(e.a, id, "indoubt.opened"); n != 1 {
		t.Fatalf("declined opened %d in-doubt items, want 1", n)
	}
}

// B3 through the fault injector's duplicate_webhook mode: the receiver
// handles one verified delivery twice, and nothing happens twice.
func TestB3InjectedDuplicateWebhook(t *testing.T) {
	e := newHookEnv(t)
	id, env := e.sent(t)
	inj, _ := e.a.Fault("esign_standin")
	if err := inj.Set(fault.Fault{Mode: fault.DuplicateWebhook, Remaining: 1}); err != nil {
		t.Fatal(err)
	}
	e.admin(t, "/admin/esign/envelopes/"+env+"/status?status=completed")
	if _, on := inj.Active(); on {
		t.Fatal("the duplicate was not delivered")
	}
	if countReceipts(e.a, id, "esign.webhook.received") != 1 || countReceipts(e.a, id, "esign.envelope.read") != 1 {
		t.Fatal("a duplicated delivery was handled twice")
	}
	if stepStatus(e.a, id, "signature") != core.StepDone {
		t.Fatal("the signature step did not close")
	}
}
