package kernel

// Journey B, after the envelope is out (spec §5B step 4). The DocuSign
// Connect webhook is verified (HMAC-SHA256, B7) and then treated only as a
// hint to read the envelope back; the e-signature system's own record is
// what moves the case. A webhook delivered twice changes nothing twice
// (B3). A sweep covers a lost webhook (B2) without polling any envelope
// more often than the provider allows (B10).

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/esign"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
)

const esignAction = "esign.envelope.create"

// now is the clock for intervals.
func (a *App) now() time.Time {
	if a.cfg.Now != nil {
		return a.cfg.Now()
	}
	return time.Now()
}

func (a *App) connectKey() string {
	if a.cfg.ConnectHMAC != "" {
		return a.cfg.ConnectHMAC
	}
	return os.Getenv("CFOIL_DOCUSIGN_CONNECT_HMAC")
}

// verifyConnect checks X-DocuSign-Signature-1..5 against the key. Any one
// matching is enough (a key can be rotated with two in place).
func verifyConnect(key string, body []byte, h http.Header) bool {
	if key == "" {
		return false
	}
	m := hmac.New(sha256.New, []byte(key))
	m.Write(body)
	want := m.Sum(nil)
	for i := 1; i <= 5; i++ {
		got, err := base64.StdEncoding.DecodeString(h.Get(fmt.Sprintf("X-DocuSign-Signature-%d", i)))
		if err == nil && len(got) > 0 && hmac.Equal(got, want) {
			return true
		}
	}
	return false
}

// ConnectVerified reports whether a webhook body carries a valid Connect
// HMAC under the configured key. It reads nothing in the body.
func (a *App) ConnectVerified(body []byte, h http.Header) bool {
	return verifyConnect(a.connectKey(), body, h)
}

// connectMsg is the part of a Connect message we read.
type connectMsg struct {
	Event string `json:"event"`
	Data  struct {
		EnvelopeID      string `json:"envelopeId"`
		EnvelopeSummary struct {
			Status                string `json:"status"`
			StatusChangedDateTime string `json:"statusChangedDateTime"`
			Recipients            struct {
				Signers []struct {
					Status string `json:"status"`
				} `json:"signers"`
			} `json:"recipients"`
		} `json:"envelopeSummary"`
	} `json:"data"`
}

// ESignHook handles one POST to /hooks/docusign and returns the HTTP
// status and a short message. Unverified: 401, no state change, a receipt
// of the refusal carrying only the body's hash and size. Verified: a hint
// to read the envelope back, once per distinct message.
func (a *App) ESignHook(body []byte, h http.Header) (int, string) {
	if !verifyConnect(a.connectKey(), body, h) {
		reason := "HMAC signature missing or invalid"
		if a.connectKey() == "" {
			reason = "no Connect HMAC key is configured (CFOIL_DOCUSIGN_CONNECT_HMAC); every webhook is refused"
		}
		a.refuseWebhook(body, reason)
		return http.StatusUnauthorized, "refused: " + reason
	}
	code, msg := a.handleConnect(body)
	if code == http.StatusOK && a.duplicateWebhook() {
		// Drill: the same verified delivery handled a second time.
		a.handleConnect(body)
	}
	return code, msg
}

func (a *App) duplicateWebhook() bool {
	ad, _, err := a.adapters.Resolve(esignAction)
	if err != nil {
		return false
	}
	inj, ok := ad.(*fault.Injector)
	return ok && inj.TakeDuplicateWebhook()
}

// refusedWindow bounds what refused webhooks can write: the first refusal
// in a window is receipted at once, later ones are only counted, and the
// count goes into one aggregate receipt when the window closes.
const refusedWindow = 10 * time.Minute

// refuseWebhook records a refused webhook. The payload carries the
// signer's name and address and the sender is unauthenticated, so only the
// body's hash and size are kept, and at most one receipt per window is
// written however many arrive.
func (a *App) refuseWebhook(body []byte, reason string) {
	a.flushRefusals()
	a.esignMu.Lock()
	now := a.now()
	first := a.refusedWin.IsZero()
	if first {
		a.refusedWin = now
	} else {
		a.refusedLeft++
	}
	win := a.refusedWin
	a.esignMu.Unlock()
	if !first {
		return
	}
	_ = a.emit(core.Receipt{Action: "esign.webhook.refused", ActorType: "system", ActorID: "hooks/docusign",
		Data: map[string]any{"reason": reason, "body_sha256": core.Hash(body), "bytes": len(body), "count": 1,
			"window_start": win.UTC().Format(time.RFC3339),
			"note":         "nothing in the message was read or acted on; further refusals in this 10-minute window are counted, not receipted one by one"}})
}

// flushRefusals closes a refusal window that has run its length, writing
// one aggregate receipt for the refusals counted in it; the next refusal
// starts a new window.
func (a *App) flushRefusals() {
	a.esignMu.Lock()
	now := a.now()
	if a.refusedWin.IsZero() || now.Sub(a.refusedWin) < refusedWindow {
		a.esignMu.Unlock()
		return
	}
	n, win := a.refusedLeft, a.refusedWin
	a.refusedLeft, a.refusedWin = 0, time.Time{}
	a.esignMu.Unlock()
	if n == 0 {
		return
	}
	_ = a.emit(core.Receipt{Action: "esign.webhook.refused", ActorType: "system", ActorID: "hooks/docusign",
		Data: map[string]any{"reason": "HMAC signature missing or invalid (aggregate)", "count": n,
			"window_start": win.UTC().Format(time.RFC3339), "window_end": win.Add(refusedWindow).UTC().Format(time.RFC3339),
			"note": "refused webhooks counted in this window after the first; nothing in them was read"}})
}

func (a *App) handleConnect(body []byte) (int, string) {
	var m connectMsg
	if err := json.Unmarshal(body, &m); err != nil || m.Data.EnvelopeID == "" {
		_ = a.emit(core.Receipt{Action: "esign.webhook.ignored", ActorType: "system", ActorID: "hooks/docusign",
			Data: map[string]any{"reason": "verified but not a Connect envelope message", "body_sha256": core.Hash(body)}})
		return http.StatusBadRequest, "not a Connect envelope message"
	}
	env := m.Data.EnvelopeID
	signerClaim := ""
	if sg := m.Data.EnvelopeSummary.Recipients.Signers; len(sg) > 0 {
		signerClaim = sg[0].Status
	}
	key := core.Hash([]byte(env + "|" + m.Data.EnvelopeSummary.Status + "|" + m.Data.EnvelopeSummary.StatusChangedDateTime + "|" + signerClaim))
	a.esignMu.Lock()
	defer a.esignMu.Unlock()
	a.mu.Lock()
	seen := a.esignSeen[key]
	a.mu.Unlock()
	if seen {
		return http.StatusOK, "duplicate: already handled, nothing changed"
	}
	caseID := a.caseForEnvelope(env)
	if caseID == "" {
		// S9: a hint with no matching record.
		_ = a.emit(core.Receipt{Action: "esign.webhook.ignored", ActorType: "system", ActorID: "hooks/docusign",
			Data: map[string]any{"envelope_id": env, "reason": "no awaited offer carries this envelope"}})
		return http.StatusOK, "ignored: no matching offer"
	}
	// A webhook reporting a status change is read at once; any other is
	// held to the per-envelope read budget, like the sweep.
	now := a.now()
	c, _ := a.Case(caseID)
	claimsChange := m.Data.EnvelopeSummary.Status != factStr(c, "envelope_status") ||
		(signerClaim != "" && signerClaim != factStr(c, "signer_status"))
	read := claimsChange || !a.readRecently(env, now)
	note := "a hint to read the envelope back; the claim itself is never applied"
	if !read {
		note = "no status change reported and the envelope was read in the last 15 minutes: not read again (the sweep covers it)"
	}
	if err := a.emit(core.Receipt{CaseID: caseID, StepID: "signature", Action: "esign.webhook.received",
		ActorType: "system", ActorID: "hooks/docusign",
		Data: map[string]any{"key": key, "envelope_id": env, "event": m.Event, "status_claimed": m.Data.EnvelopeSummary.Status,
			"read_back": read, "at": now.UTC().Format(time.RFC3339Nano), "note": note}}); err != nil {
		return http.StatusInternalServerError, "could not record the webhook"
	}
	if !read {
		return http.StatusOK, "noted: inside the read budget"
	}
	a.readEnvelopeLocked(caseID, "webhook")
	return http.StatusOK, "read back"
}

// caseForEnvelope finds the open offer awaiting this envelope.
func (a *App) caseForEnvelope(env string) string {
	for _, c := range a.Cases() {
		if c.Package == "offers" && c.Status == core.CaseOpen && factStr(c, "envelope_id") == env {
			return c.ID
		}
	}
	return ""
}

// watchEnvelope starts the signature step: it records which envelope the
// offer awaits, from the committed create intent's read-back.
func (a *App) watchEnvelope(caseID string, def StepDef) {
	var in core.Intent
	found := false
	c, _ := a.Case(caseID)
	for _, x := range a.ledger.All() { // oldest update first
		if x.CaseID == caseID && x.StepID == "approve_send" && x.State == core.IntentCommitted &&
			x.ExternalRef != factStr(c, "superseded_envelope") {
			in, found = x, true
		}
	}
	if !found || in.ExternalRef == "" {
		a.openInDoubt(caseID, def.ID, "", "hrops", "the envelope's id is not on record; look in the e-signature system before anything is resent", nil)
		return
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "case.updated", ActorType: "agent", ActorID: "esign_watch",
		Data: map[string]any{"facts": map[string]any{"envelope_id": in.ExternalRef, "envelope_ref": core.Short(in.Key),
			"envelope_status": "sent", "signer_status": "sent", "envelope_sent_at": a.now().UTC().Format(time.RFC3339)}}})
	a.setStep(caseID, def.ID, core.StepRunning, "agent:esign_watch", false, "",
		"envelope "+in.ExternalRef+" out for signature; awaiting the e-signature system's record")
}

// readEnvelope reads one envelope back and acts on what the record shows.
func (a *App) readEnvelope(caseID, via string) {
	a.esignMu.Lock()
	defer a.esignMu.Unlock()
	a.readEnvelopeLocked(caseID, via)
}

func (a *App) readEnvelopeLocked(caseID, via string) {
	c, ok := a.Case(caseID)
	if !ok {
		return
	}
	env := factStr(c, "envelope_id")
	now := a.now()
	at := now.UTC().Format(time.RFC3339Nano)
	a.mu.Lock()
	a.esignRead[env] = now
	a.mu.Unlock()
	rec, err := a.getEnvelope(env)
	if err != nil {
		_ = a.emit(core.Receipt{CaseID: caseID, StepID: "signature", Action: "esign.envelope.read", ActorType: "agent", ActorID: "esign_watch",
			Data: map[string]any{"envelope_id": env, "via": via, "at": at, "error": err.Error()}})
		return
	}
	status := str(rec, "status")
	signer, declined := signerState(rec)
	ours := esign.CustomField(rec, esign.FieldRef) == factStr(c, "envelope_ref")
	changed := status != factStr(c, "envelope_status") || signer != factStr(c, "signer_status")
	if changed || !ours {
		// An unchanged read is not receipted one by one: the sweep's (or
		// the webhook's) receipt records that the envelope was read.
		_ = a.emit(core.Receipt{CaseID: caseID, StepID: "signature", Action: "esign.envelope.read", ActorType: "agent", ActorID: "esign_watch",
			Evidence: map[bool]string{true: core.EvAttributed, false: core.EvObserved}[ours],
			Data: map[string]any{"envelope_id": env, "via": via, "at": at, "status": status, "signer_status": signer,
				"status_changed": str(rec, "statusChangedDateTime")}})
	}
	if !ours {
		if c.Steps["signature"].Status == core.StepRunning {
			a.openInDoubt(caseID, "signature", "", "hrops", fmt.Sprintf("envelope %s no longer carries our reference; a person looks", env), nil)
		}
		return
	}
	if !changed {
		return
	}
	_ = a.emit(core.Receipt{CaseID: caseID, StepID: "signature", Action: "case.updated", ActorType: "agent", ActorID: "esign_watch",
		Evidence: core.EvAttributed,
		Data: map[string]any{"facts": map[string]any{"envelope_status": status, "signer_status": signer,
			"envelope_status_at": str(rec, "statusChangedDateTime")}}})
	if c.Steps["signature"].Status != core.StepRunning {
		return
	}
	pending := factStr(c, "pending_action")
	switch {
	case status == "completed" && (pending == "withdrawal" || pending == "revision"):
		// B8: the candidate signed before the void landed. Nothing
		// proceeds on this signature; a person decides. A void HR Admin
		// has not decided yet can no longer happen: its approval is
		// withdrawn (one already granted settles through its dispatch).
		if vs := factStr(c, "void_step"); vs != "" && c.Steps[vs] != nil && c.Steps[vs].Status == core.StepWaiting {
			a.abandonChange(caseID, fmt.Sprintf("envelope %s was completed by the candidate before the %s was decided", env, pending))
		}
		a.toOwner(caseID, "signature", fmt.Sprintf(
			"envelope %s was completed before the %s landed: the candidate signed the earlier offer; nothing proceeds on it and nothing is voided until HR decides", env, pending))
	case status == "completed":
		a.markStepDone(caseID, a.mustStepDef(caseID, "signature"), "agent:esign_watch", false, core.EvAttributed,
			"completed in the e-signature system's own record (read back by envelope id; the envelope carries our reference)")
	case status == "voided" && a.ourVoid(c, str(rec, "voidedReason")):
		// Our own void, approved under RSV-2: its step settles the case.
	case status == "declined" || status == "voided" || status == "expired":
		why := ""
		switch status {
		case "declined":
			why = "the candidate's reason: " + firstNonEmpty(declined, "none given")
		case "voided":
			why = "the reason recorded: " + firstNonEmpty(str(rec, "voidedReason"), "none given")
		case "expired":
			why = "it expired unsigned at " + str(rec, "statusChangedDateTime")
		}
		a.toOwner(caseID, "signature", fmt.Sprintf(
			"envelope %s is %s in the e-signature system's own record (%s); nothing is retried: HR decides to revise or withdraw the offer", env, status, why))
	case signer == "autoresponded":
		// B6: the email to the candidate bounced; the envelope stays sent.
		a.toOwner(caseID, "signature", fmt.Sprintf(
			"the email for envelope %s bounced: HR Ops corrects the candidate's address and the same envelope is corrected and resent (RSV-2)", env))
	}
}

// ourVoid reports whether a void is this case's own: its void step's
// intent committed and the reason carries that intent's exact reference.
func (a *App) ourVoid(c *core.Case, reason string) bool {
	vs := factStr(c, "void_step")
	if vs == "" {
		return false
	}
	for _, in := range a.ledger.All() {
		if in.CaseID == c.ID && in.StepID == vs && in.State == core.IntentCommitted &&
			strings.Contains(reason, esign.FieldRef+":"+core.Short(in.Key)) {
			return true
		}
	}
	return false
}

// signerState reads the first signer's status and decline reason.
func signerState(rec adapters.Record) (status, declinedReason string) {
	rc, _ := rec["recipients"].(map[string]any)
	list, _ := rc["signers"].([]any)
	if len(list) == 0 {
		return "", ""
	}
	sg, _ := list[0].(map[string]any)
	return str(sg, "status"), str(sg, "declinedReason")
}

func (a *App) getEnvelope(id string) (adapters.Record, error) {
	ad, _, err := a.adapters.Resolve(esignAction)
	if err != nil {
		return nil, err
	}
	g, ok := ad.(adapters.Getter)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot read an envelope by id", ad.Name())
	}
	ctx, cancel := a.opCtx()
	defer cancel()
	return g.Get(ctx, esignAction, id)
}

// Sweep timings (spec §5B step 4, B2, B10).
const (
	esignSweepEvery = 20 * time.Minute // how often envelopes awaiting signature are swept
	esignPollMin    = 15 * time.Minute // at most one read per envelope in this window
)

// esignSweep runs on the tick. Every 20 minutes it reads back each
// envelope still awaiting signature, skipping any envelope read (by a
// sweep or after a webhook) in the last 15 minutes. Both times come from
// receipts, so a restart neither sweeps nor polls early.
func (a *App) esignSweep() {
	var awaiting []*core.Case
	for _, c := range a.Cases() {
		if c.Package == "offers" && c.Status == core.CaseOpen && factStr(c, "envelope_id") != "" &&
			c.Steps["signature"] != nil && c.Steps["signature"].Status == core.StepRunning {
			awaiting = append(awaiting, c)
		}
	}
	if len(awaiting) == 0 {
		return
	}
	now := a.now()
	a.mu.Lock()
	due := a.esignSwept.IsZero() || now.Sub(a.esignSwept) >= esignSweepEvery
	a.mu.Unlock()
	if !due {
		return
	}
	read := []string{}
	for _, c := range awaiting {
		if env := factStr(c, "envelope_id"); a.sweepRead(c.ID, env, now) {
			read = append(read, env)
		}
	}
	// One receipt per sweep names every envelope it read, so the read
	// budget is rebuilt on replay without a receipt per unchanged read.
	_ = a.emit(core.Receipt{Action: "esign.sweep", ActorType: "system", ActorID: "scheduler",
		Data: map[string]any{"at": now.UTC().Format(time.RFC3339Nano), "awaiting": len(awaiting), "read": read,
			"rule": "every 20 minutes; at most one read per envelope per 15 minutes"}})
}

// sweepRead reads one envelope unless it was read in the last 15 minutes,
// and reports whether it read.
// The check is made under the same lock as webhook reads, so a webhook
// and a sweep never both poll inside the window.
func (a *App) sweepRead(caseID, env string, now time.Time) bool {
	a.esignMu.Lock()
	defer a.esignMu.Unlock()
	if a.readRecently(env, now) {
		return false
	}
	a.readEnvelopeLocked(caseID, "sweep")
	return true
}

// readRecently reports whether env was read inside the 15-minute budget.
func (a *App) readRecently(env string, now time.Time) bool {
	a.mu.Lock()
	last := a.esignRead[env]
	a.mu.Unlock()
	return !last.IsZero() && now.Sub(last) < esignPollMin
}
