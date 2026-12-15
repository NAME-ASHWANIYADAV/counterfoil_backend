package kernel

import (
	"errors"
	"fmt"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/oauth"
	"counterfoil/internal/core"
)

// Dispatch is the warrant path for one external effect:
//
//	gate (policy + mandate + kill switch)
//	-> intent ledger PENDING, synced before any bytes leave
//	-> send once through the bound adapter (the stand-in sends
//	   Idempotency-Key and X-Client-Ref)
//	-> read back the target's own record
//	-> Done (with its evidence level) or In doubt — never a guess.
//
// Verdicts follow the S1 spike and the credited prior art (Anchor):
// applied+attributed, applied+observed, not-applied, unknown. "The reply
// said OK" is never enough on its own.

type dispatchOutcome struct {
	intent   core.Intent
	verdict  string // done | in_doubt | refused
	evidence string
	note     string
}

// runEffect executes one effect step end to end. It must be called
// without holding a.mu. It emits all receipts itself.
func (a *App) runEffect(c *core.Case, def StepDef) { a.runEffectUnder(c, def, "") }

// runEffectUnder is runEffect released by one named mandate (the one an
// approval just minted): the gate checks that mandate and no other.
func (a *App) runEffectUnder(c *core.Case, def StepDef, mandateID string) {
	e := def.Effect
	args := a.effectArgs(c, def)

	// Demo tamper switch: change the bytes AFTER approval, BEFORE the
	// gate — on the next RESERVED dispatch only, as the control promises.
	// The gate must catch it; that is the point of the drill.
	if a.TamperNext() {
		if _, isReserved := a.Reserved(def.Effect.Action); isReserved {
			if amt, ok := args["amount_inr"].(float64); ok {
				args["amount_inr"] = amt + 1
				a.SetTamperNext(false)
				_ = a.emit(core.Receipt{CaseID: c.ID, StepID: def.ID, Action: "demo.tamper",
					ActorType: "system", Data: map[string]any{"note": "demo control changed the amount by ₹1 after approval"}})
			}
		}
	}
	req := Envelope(e.Action, args)

	// Resolve the adapter and check the arguments against its contract
	// before the gate and before the ledger: nothing out of contract is
	// recorded as an intent, let alone sent.
	var ad adapters.Adapter
	var spec adapters.ActionSpec
	if e.Target != "internal" {
		var err error
		ad, spec, err = a.adapters.Resolve(e.Action)
		if err != nil {
			a.refuseEffect(c.ID, def, req, fmt.Sprintf("no adapter bound for %s: %s", e.Action, err.Error()))
			return
		}
		if err := spec.CheckArgs(args); err != nil {
			a.refuseEffect(c.ID, def, req, refusalReason(err, ad.Name()))
			return
		}
		// O2: a mail, an envelope or a chat post goes only to a recipient
		// on the allowlist in force. The receipt carries the recipient's
		// hash, never the address; HR Ops decides what happens next.
		if why, h := recipientRefusal(a.Allowlist(), e.Action, args); why != "" {
			_ = a.emit(core.Receipt{
				CaseID: c.ID, StepID: def.ID, Action: "effect.refused", ActorType: "system",
				Data: map[string]any{"action": e.Action, "reason": why, "recipient_hash": h,
					"request_hash": core.MustHashCanon(req)},
			})
			a.openInDoubt(c.ID, def.ID, "", "hrops", "dispatch refused: "+why, nil)
			return
		}
	}

	mandate, gateErr := a.gateEffect(c.ID, e.Action, args, mandateID)
	if gateErr != nil {
		_ = a.emit(core.Receipt{
			CaseID: c.ID, StepID: def.ID, Action: "effect.refused", ActorType: "system",
			Data: map[string]any{"action": e.Action, "reason": gateErr.Error(),
				"request_hash": core.MustHashCanon(req)},
		})
		var changed *RequestChangedError
		if errors.As(gateErr, &changed) && def.Kind == core.StepApproval && def.Reserved == "RSV-2" {
			// B1: the offer changed after HR Admin saw it. Nothing is
			// sent; every unused mandate on the case is revoked and the
			// current document goes back to HR Admin.
			a.revokeMandates(c.ID, gateErr.Error())
			cc, _ := a.Case(c.ID)
			a.createApproval(cc, def)
			return
		}
		a.openInDoubt(c.ID, def.ID, "", "hrops",
			fmt.Sprintf("dispatch refused: %s", gateErr.Error()), nil)
		return
	}
	mandateID = "" // from here on: the mandate actually consumed
	if mandate != nil {
		mandateID = mandate.ID
		_ = a.emit(core.Receipt{CaseID: c.ID, StepID: def.ID, Action: "mandate.used",
			ActorType: "system", Data: map[string]any{"mandate_id": mandate.ID,
				"request_hash": mandate.RequestHash}})
	}

	// Internal effects: cfoil itself is the system of record.
	if e.Target == "internal" {
		a.commitInternal(c, def, args, mandateID)
		return
	}

	key := core.IntentKey(c.ID, stepKeyID(c, def.ID), e.Action, spec.IdentityArgs(args))
	// Hold the intent for the whole dispatch: the tick reconciler (and a
	// second dispatch of the same step) leaves it alone until it settles.
	if !a.claimIntent(key) {
		return
	}
	defer a.releaseIntent(key)
	in, began, err := a.ledger.Begin(core.Intent{
		Key: key, CaseID: c.ID, StepID: def.ID, Action: e.Action, Target: ad.Name(),
		Args: args, MandateID: mandateID,
	})
	if err != nil {
		a.openInDoubt(c.ID, def.ID, key, "hrops", "ledger write failed: "+err.Error(), nil)
		return
	}
	if !began {
		// The intent already exists: never send again blindly.
		switch in.State {
		case core.IntentPending:
			a.reconcileIntent(in, def)
		case core.IntentRetry:
			// A person ordered a retry: the same intent, under the mandate
			// this dispatch was gated with, through find-before-send.
			in, err = a.ledger.Transition(key, func(x *core.Intent) {
				unqueue(x)
				x.State = core.IntentPending
				x.Attempts++
				x.Args = args
				x.MandateID = mandateID
				x.Note = "retry ordered from the in-doubt queue"
			})
			if err != nil {
				a.openInDoubt(c.ID, def.ID, key, "hrops", "ledger write failed: "+err.Error(), nil)
				return
			}
			a.findThenSend(c, def, in, ad, spec, req)
		}
		return
	}
	a.findThenSend(c, def, in, ad, spec, req)
}

// findThenSend is the send half of the dispatch path for an intent this
// dispatch holds as PENDING: find before send, then one send and its
// read-back.
func (a *App) findThenSend(c *core.Case, def StepDef, in core.Intent, ad adapters.Adapter, spec adapters.ActionSpec, req map[string]any) {
	e := def.Effect
	key, mandateID := in.Key, in.MandateID
	// Find before send: a record already carrying our reference means an
	// earlier send landed (for example before the data disk was lost), so
	// nothing is sent again. This runs when Begin created the intent, or
	// on a retry a person ordered; any other intent this ledger already
	// holds goes to reconcileIntent, which waits out the declared lag
	// before concluding nothing stands.
	fctx, fcancel := a.opCtx()
	rec, found, findErr := ad.Find(fctx, in)
	fcancel()
	if rl, ok := rateLimited(findErr); ok {
		// Nothing was looked at and nothing sent: wait as the target asks.
		a.settleOutcome(c.ID, def, a.queueRateLimited(in, rl, "looking for an existing record"))
		return
	}
	switch {
	case findErr != nil && errors.Is(findErr, adapters.ErrConflict):
		st, _ := a.ledger.Transition(key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = "nothing was sent: " + findErr.Error()
		})
		a.settleOutcome(c.ID, def, dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note})
		return
	case findErr != nil && !e.RetrySafe:
		st, _ := a.ledger.Transition(key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = "could not look for an existing record before sending, and this effect is not retry-safe: " + findErr.Error()
		})
		a.settleOutcome(c.ID, def, dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note})
		return
	case findErr != nil && spec.Idempotency == adapters.IdemSearchBeforeCreate:
		// The target keeps no key of its own: Find is the only guard
		// against a second record, so nothing is sent without it. The
		// intent stays PENDING; the reconciler reads back by our reference
		// before any send, and a target that stays unreadable goes to a
		// person past the settle window.
		st, _ := a.ledger.Transition(key, func(x *core.Intent) {
			unqueue(x)
			x.Note = "could not look for an existing record before sending; nothing was sent: " + findErr.Error()
		})
		a.settleOutcome(c.ID, def, dispatchOutcome{intent: st, verdict: "pending", note: st.Note})
		return
	case findErr == nil && found && !a.foundMatches(ad, in):
		// A record carries our reference but not our values (for example
		// an older DOJ or amount). It is not proof our send landed, and
		// sending again could duplicate it: a person decides.
		st, _ := a.ledger.Transition(key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = "found a record carrying our reference, but its values differ from ours; nothing was sent"
		})
		a.settleOutcome(c.ID, def, dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note})
		return
	case findErr == nil && found:
		a.commitFound(c, def, in, ad, spec, rec)
		return
	}

	_ = a.emit(core.Receipt{
		CaseID: c.ID, StepID: def.ID, Action: "effect.dispatched", ActorType: "agent",
		ActorID: "dispatcher",
		Data: map[string]any{"action": e.Action, "target": e.Target,
			"adapter": ad.Name(), "mode": ad.Contract().Mode,
			"intent_key": core.Short(key), "request_hash": core.MustHashCanon(req),
			"mandate_id": mandateID},
	})
	out := a.sendAndReadBack(in, def, true)
	a.settleOutcome(c.ID, def, out)
}

// commitFound settles an intent whose record was found before sending:
// committed with the contract's evidence, and nothing sent.
func (a *App) commitFound(c *core.Case, def StepDef, in core.Intent, ad adapters.Adapter, spec adapters.ActionSpec, rec adapters.Record) {
	const note = "found a record carrying our reference; nothing was sent"
	extRef := str(rec, "id")
	st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
		unqueue(x)
		x.State = core.IntentCommitted
		x.ExternalRef = extRef
		x.Evidence = spec.Evidence
		x.Note = note
	})
	_ = a.emit(core.Receipt{
		CaseID: c.ID, StepID: def.ID, Action: "effect.found_existing", ActorType: "agent",
		ActorID: "dispatcher", Evidence: spec.Evidence,
		Data: map[string]any{"action": def.Effect.Action, "adapter": ad.Name(), "mode": ad.Contract().Mode,
			"intent_key": core.Short(in.Key), "external_ref": extRef, "note": note},
	})
	a.settleOutcome(c.ID, def, dispatchOutcome{intent: st, verdict: "done", evidence: spec.Evidence, note: note})
}

// foundStanding reports whether the intent's own record already stands in
// the target with our values; if so it is settled as found, nothing sent.
// Any other answer (nothing found, a lookup error, other values) leaves
// the intent untouched for the full dispatch path to handle.
func (a *App) foundStanding(c *core.Case, def StepDef, in core.Intent) bool {
	ad, spec, err := a.adapters.Resolve(in.Action)
	if err != nil {
		return false
	}
	ctx, cancel := a.opCtx()
	rec, found, err := ad.Find(ctx, in)
	cancel()
	if err != nil || !found || !a.foundMatches(ad, in) {
		return false
	}
	a.commitFound(c, def, in, ad, spec, rec)
	return true
}

// foundMatches grades a record found before sending the way read-back does:
// through the adapter, which checks the record's fields against our args.
func (a *App) foundMatches(ad adapters.Adapter, in core.Intent) bool {
	ctx, cancel := a.opCtx()
	defer cancel()
	v, err := ad.ReadBack(ctx, in, adapters.Reply{})
	return err == nil && v.State == adapters.StateApplied
}

// refuseEffect records a refusal made before the ledger was touched and
// hands the step to a person.
func (a *App) refuseEffect(caseID string, def StepDef, req map[string]any, reason string) {
	_ = a.emit(core.Receipt{
		CaseID: caseID, StepID: def.ID, Action: "effect.refused", ActorType: "system",
		Data: map[string]any{"action": def.Effect.Action, "reason": reason,
			"request_hash": core.MustHashCanon(req)},
	})
	a.openInDoubt(caseID, def.ID, "", "hrops", "dispatch refused: "+reason, nil)
}

// effectArgs builds the typed argument set for an effect from the case and
// its facts. Dates, money and identifiers come from rules and mandates —
// never from model text (INV: words cannot decide).
func (a *App) effectArgs(c *core.Case, def StepDef) map[string]any {
	emp, _ := a.Employee(c.EmployeeID)
	args := map[string]any{"employee_id": emp.ID}
	if c.Package == "offers" {
		args["employee_id"] = c.EmployeeID // a candidate: no employee record yet
	}
	if c.Package == "milestones" {
		return a.milestoneArgs(c, def)
	}
	switch def.Effect.Action {
	case "separation.accept":
		args["last_working_day"] = c.BoundLWD
		args["notice_buyout"] = c.Buyout
		args["buyout_amount_inr"] = factFloat(c, "buyout_amount")
	case "itsm.ticket.create":
		if c.Package == "onboarding" {
			args["type"] = "laptop_provision"
			args["name"] = emp.Name
			args["due"] = factStr(c, "joining_date")
			args["asset"] = factStr(c, "kit")
			break
		}
		asset := ""
		if len(emp.Assets) > 0 {
			asset = emp.Assets[0]
		}
		args["type"] = "asset_return"
		args["asset"] = asset
		args["due"] = c.BoundLWD
	case "itsm.ticket.update":
		args["ticket_id"] = factStr(c, "ticket_update_ticket")
		args["due"] = factStr(c, "joining_date")
		if c.Facts["urgent"] == true {
			args["priority"] = "urgent"
		}
	case "itsm.ticket.cancel":
		args["ticket_id"] = factStr(c, "withdraw_ticket")
		args["status"] = "closed"
		args["note"] = "closed: the candidate withdrew before joining"
		if c.Package == "exits" {
			args["ticket_id"] = a.committedRef(c.ID, "asset_ticket")
			args["note"] = "closed: the resignation was revoked; nothing to return"
		}
	case "directory.disable", "directory.account.enable", "directory.account.disable", "directory.account.delete", "directory.sessions.revoke":
		args["email"] = emp.Email
	case "directory.account.create":
		// Created disabled; enabled on the joining day by its own step.
		args["email"] = emp.Email
		args["name"] = emp.Name
		args["enabled"] = false
	case "mail.send":
		if def.ID == "seat_card_note" {
			// The note to Admin: their mailbox, the row's due date.
			args["type"] = "admin_seat_card_request"
			args["name"] = emp.Name
			args["email"] = a.joinerRules().AdminSheet.Notify
			args["due"] = a.seatCardDue(c)
			break
		}
		args["type"] = "joining_formalities"
		args["name"] = emp.Name
		args["email"] = a.personalEmail(emp.ID)
		args["due"] = factStr(c, "joining_date")
	case "cards.issue":
		// Counterfoil's columns only; Admin's columns are never written.
		args["type"] = "Issue"
		args["name"] = emp.Name
		args["date"] = factStr(c, "joining_date")
		args["location"] = emp.Location
		args["unit"] = factStr(c, "l1_unit")
		args["requested_on"] = fdate(a.today())
		args["request"] = "Open"
		args["request_note"] = "seat and access card for a new joiner; please fill the row by " + a.seatCardDue(c)
	case "cards.update":
		if c.Package == "exits" {
			args["ref"] = a.adminRowRef(c)
			args["date"] = exitDate(c)
			args["request"] = "Changed"
			args["request_note"] = "last working day changed: revoke the card on " + exitDate(c)
			if terminated(c) {
				args["request_note"] = "terminated: revoke the card at once (" + exitDate(c) + ")"
			}
			break
		}
		args["ref"] = a.seatCardRef(c.ID)
		args["date"] = factStr(c, "joining_date")
		args["request"] = "Changed"
		args["request_note"] = "date of joining changed; please fill the row by " + a.seatCardDue(c)
	case "cards.cancel":
		args["ref"] = a.adminRowRef(c)
		args["request"] = "Cancelled"
		args["request_note"] = "the candidate withdrew: nothing to issue"
		if c.Package == "exits" {
			args["request_note"] = "the resignation was revoked: do not revoke the card"
		}
	case "cards.revoke":
		a.revokeRowArgs(c, emp, args)
	case "payroll.stage":
		if c.Package == "onboarding" {
			args["payroll_id"] = emp.PayrollID
			args["type"] = "setup"
			args["monthly_gross_inr"] = emp.MonthlyGross
			args["start"] = factStr(c, "joining_date")
			break
		}
		args["payroll_id"] = emp.PayrollID
		args["amount_inr"] = factFloat(c, "ff_total")
		args["period"] = factStr(c, "ff_period")
		args["status"] = "held"
	case "payroll.release":
		args["input_id"] = a.committedRef(c.ID, "ff_stage")
		args["payroll_id"] = emp.PayrollID
		args["amount_inr"] = factFloat(c, "ff_total")
		args["period"] = factStr(c, "ff_period")
		args["type"] = "full_and_final"
	case "canary.create":
		args["probe"] = factStr(c, "canary_probe")
	case "esign.envelope.create":
		a.esignArgs(c, args)
	case "hris.offer.update":
		args["offer_ref"] = c.ID
		args["offer_status"] = "accepted"
		args["name"] = factStr(c, "candidate_name")
		args["doj"] = factStr(c, "joining_date")
		args["location"] = factStr(c, "location")
		args["manager_id"] = factStr(c, "manager_id")
		args["personal_email"] = a.offerEmail(c.ID)
		args["document_sha256"] = factStr(c, "signed_document_hash")
	case "esign.envelope.void":
		args["offer_ref"] = c.ID
		args["envelope_id"] = factStr(c, "void_envelope")
		args["reason"] = factStr(c, "void_reason")
	case "esign.envelope.correct":
		args["offer_ref"] = c.ID
		args["envelope_id"] = factStr(c, "envelope_id")
		args["signer_name"] = factStr(c, "candidate_name")
		args["signer_email"] = a.pendingEmail(c.ID, factStr(c, "correct_step"))
	}
	return args
}

// stepKeyID is the step id an intent key is built from. A step re-armed
// after its effect was undone (an enabled account disabled again when the
// date of joining moved later) runs in a new round, named by the case fact
// "round:<step>": its intent is then a new one, never the earlier round's
// committed intent mistaken for it.
func stepKeyID(c *core.Case, stepID string) string {
	if r := factStr(c, "round:"+stepID); r != "" {
		return stepID + "#" + r
	}
	return stepID
}

func factStr(c *core.Case, k string) string {
	if c.Facts == nil {
		return ""
	}
	s, _ := c.Facts[k].(string)
	return s
}

func factFloat(c *core.Case, k string) float64 {
	if c.Facts == nil {
		return 0
	}
	f, _ := c.Facts[k].(float64)
	return f
}

// commitInternal applies an internal effect (our own record) and emits its
// action receipt so clocks can close on it.
func (a *App) commitInternal(c *core.Case, def StepDef, args map[string]any, mandateID string) {
	action := map[string]string{
		"separation.accept": "separation.accepted",
		"document.issue":    "document.issued",
		"case.close":        "case.closed",
	}[def.Effect.Action]
	if action == "" {
		action = def.Effect.Action
	}
	_ = a.emit(core.Receipt{
		CaseID: c.ID, StepID: def.ID, Action: action, ActorType: "agent", ActorID: "kernel",
		Evidence: "internal",
		Data: map[string]any{"args_hash": core.MustHashCanon(args), "mandate_id": mandateID,
			"args": publicArgs(args)},
	})
	actor, human := a.stepCompleter(def, mandateID)
	note := ""
	if mandateID != "" {
		note = "completed under mandate " + mandateID
	}
	a.markStepDone(c.ID, def, actor, human, "internal", note)
}

// stepCompleter decides who a finished step is credited to: the approver
// for an approval step (their mandate released it), the agent otherwise.
func (a *App) stepCompleter(def StepDef, mandateID string) (string, bool) {
	if def.Kind == core.StepApproval && mandateID != "" {
		if m, ok := a.mandateByID(mandateID); ok {
			return m.ApproverID, true
		}
	}
	return "agent:dispatcher", false
}

func (a *App) mandateByID(id string) (core.Mandate, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	m, ok := a.mandates[id]
	if !ok {
		return core.Mandate{}, false
	}
	return *m, true
}

func publicArgs(args map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range args {
		out[k] = v
	}
	return out
}

// sendAndReadBack performs the one send and the read-back. firstSend=false
// on reconciliation paths (restart): then nothing is sent unless the
// read-back proves nothing stands AND the effect is retry-safe.
func (a *App) sendAndReadBack(in core.Intent, def StepDef, firstSend bool) dispatchOutcome {
	e := def.Effect
	sendErr := ""
	var replyID string
	var replyStatus int

	if firstSend {
		ad, _, err := a.adapters.Resolve(in.Action)
		if err != nil {
			sendErr = "no adapter bound: " + err.Error()
		} else {
			ctx, cancel := a.opCtx()
			reply, err := ad.Send(ctx, in)
			cancel()
			if rl, ok := rateLimited(err); ok {
				// The target refused the request for now (I3): nothing
				// was done, so there is nothing to read back yet.
				return a.queueRateLimited(in, rl, "sending")
			}
			if err != nil {
				sendErr = err.Error()
			} else {
				replyStatus = reply.Status
				replyID = reply.ID
			}
		}
	}

	// Read-back: the target's own record, by our reference, allowing for
	// the target's declared lag.
	verdict, evidence, extRef, note := a.readBackWithLag(in, def)

	switch {
	case verdict == "applied":
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentCommitted
			x.ExternalRef = extRef
			x.Evidence = evidence
			x.Note = note
		})
		return dispatchOutcome{intent: st, verdict: "done", evidence: evidence, note: note}

	case verdict == "not_applied" && replyStatus >= 200 && replyStatus < 300:
		// The reply claimed success and the record is not there: a false
		// OK. Never retry a contradiction; a person decides.
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = fmt.Sprintf("target replied %d (id %s) but its own records hold nothing", replyStatus, replyID)
		})
		return dispatchOutcome{intent: st, verdict: "in_doubt", evidence: core.EvReplyOnly,
			note: st.Note}

	case verdict == "not_applied" && sendErr != "" && e.RetrySafe && in.Attempts < 2:
		// Transport failed and the target shows nothing: one careful
		// retry, only where the target honours our key or the action
		// converges.
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.Attempts++
		})
		_ = a.emit(core.Receipt{CaseID: in.CaseID, StepID: in.StepID, Action: "effect.retried",
			ActorType: "agent", ActorID: "dispatcher",
			Data: map[string]any{"action": in.Action, "intent_key": core.Short(in.Key), "attempt": st.Attempts,
				"why": "transport error and read-back found nothing; target enforces our request ID"}})
		return a.sendAndReadBack(st, def, true)

	case verdict == "not_applied":
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = "nothing stands in the target and no safe retry is available: " + firstNonEmpty(sendErr, note)
		})
		return dispatchOutcome{intent: st, verdict: "in_doubt", evidence: "", note: st.Note}

	default: // unknown
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.Note = "outcome unknown: " + firstNonEmpty(note, sendErr)
		})
		return dispatchOutcome{intent: st, verdict: "pending", evidence: "", note: st.Note}
	}
}

func firstNonEmpty(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// readBack asks the target what stands, through the bound adapter, and
// grades the evidence. applied/attributed needs the record to carry our
// reference; a matching record without it is only "observed".
func (a *App) readBack(in core.Intent, def StepDef) (verdict, evidence, extRef, note string) {
	e := def.Effect
	if e.ReadBack.Strategy == "none" {
		return "applied", core.EvReplyOnly, "", "no read-back declared: " + e.ReadBack.Justification
	}
	ad, _, err := a.adapters.Resolve(in.Action)
	if err != nil {
		return adapters.StateUnknown, "", "", "no adapter bound: " + err.Error()
	}
	ctx, cancel := a.opCtx()
	defer cancel()
	v, err := ad.ReadBack(ctx, in, adapters.Reply{})
	if err != nil {
		return adapters.StateUnknown, "", "", err.Error()
	}
	return v.State, v.Evidence, v.ExternalRef, v.Note
}

// Backoff for re-reads inside a target's lag window.
const (
	lagFirstWait = 250 * time.Millisecond
	lagMaxWait   = 4 * time.Second
)

// readBackWithLag reads back once and, when nothing is found and the
// contract declares a lag, re-reads with a doubling backoff until the lag
// window has passed. Only then does "not applied" stand.
func (a *App) readBackWithLag(in core.Intent, def StepDef) (verdict, evidence, extRef, note string) {
	verdict, evidence, extRef, note = a.readBack(in, def)
	if verdict != adapters.StateNotApplied {
		return
	}
	_, spec, err := a.adapters.Resolve(in.Action)
	if err != nil || spec.LagSeconds <= 0 {
		return
	}
	deadline := time.Now().Add(time.Duration(spec.LagSeconds) * time.Second)
	wait := lagFirstWait
	for verdict == adapters.StateNotApplied {
		left := time.Until(deadline)
		if left <= 0 {
			break
		}
		time.Sleep(min(wait, left))
		verdict, evidence, extRef, note = a.readBack(in, def)
		wait = min(2*wait, lagMaxWait)
	}
	return
}

// settleOutcome turns a dispatch outcome into receipts and step state.
func (a *App) settleOutcome(caseID string, def StepDef, out dispatchOutcome) {
	e := def.Effect
	switch out.verdict {
	case "done":
		required := e.RequiredEvidence
		_ = a.emit(core.Receipt{
			CaseID: caseID, StepID: def.ID, Action: "effect.readback", ActorType: "agent",
			ActorID: "verifier", Evidence: out.evidence,
			Data: map[string]any{"action": e.Action, "intent_key": core.Short(out.intent.Key),
				"external_ref": out.intent.ExternalRef, "note": out.note},
		})
		if !evidenceAtLeast(out.evidence, required) {
			a.openInDoubt(caseID, def.ID, out.intent.Key, ownerRoleFor(e),
				fmt.Sprintf("evidence %s is below the level this step requires (%s)", out.evidence, required),
				[]core.Fact{{Label: "External ref", Value: out.intent.ExternalRef, Source: e.Target}})
			return
		}
		// Action-specific receipt for clocks (payment.released etc.).
		if e.Action == "payroll.release" {
			_ = a.emit(core.Receipt{CaseID: caseID, StepID: def.ID, Action: "payment.released",
				ActorType: "agent", ActorID: "dispatcher", Evidence: out.evidence,
				Data: map[string]any{"payment_ref": out.intent.ExternalRef,
					"amount_inr": out.intent.Args["amount_inr"],
					"mandate_id": out.intent.MandateID}})
		}
		actor, human := a.stepCompleter(def, out.intent.MandateID)
		a.markStepDone(caseID, def, actor, human, out.evidence, out.note)
	case "in_doubt":
		a.openInDoubt(caseID, def.ID, out.intent.Key, ownerRoleFor(e), out.note, nil)
	case "refused":
		a.openInDoubt(caseID, def.ID, out.intent.Key, "hrops", out.note, nil)
	case "pending":
		// Left PENDING; the tick reconciler keeps asking until the settle
		// window passes, then opens an in-doubt item.
	}
}

func ownerRoleFor(e *EffectDef) string {
	if e.Target == "payroll" {
		return "payroll"
	}
	return "hrops"
}

// reconcileIntent re-establishes a PENDING intent after a crash or an
// unknown outcome. It only observes; it never re-executes on its own
// unless the target shows nothing AND the effect is retry-safe.
//
// The read-back waits out the target's declared lag window before
// concluding "not applied", so a record that is merely slow to appear is
// not re-sent.
func (a *App) reconcileIntent(in core.Intent, def StepDef) {
	if in.Queued {
		a.retryQueued(in, def)
		return
	}
	verdict, evidence, extRef, note := a.readBackWithLag(in, def)
	switch verdict {
	case "applied":
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentCommitted
			x.ExternalRef = extRef
			x.Evidence = evidence
			x.Note = "reconciled after restart: " + note
		})
		_ = a.emit(core.Receipt{CaseID: in.CaseID, StepID: in.StepID, Action: "effect.reconciled",
			ActorType: "agent", ActorID: "reconciler", Evidence: evidence,
			Data: map[string]any{"action": in.Action, "intent_key": core.Short(in.Key), "external_ref": extRef,
				"note": "found the original effect; nothing was sent again"}})
		a.settleOutcome(in.CaseID, def, dispatchOutcome{intent: st, verdict: "done", evidence: evidence, note: note})
	case "not_applied":
		if def.Effect.RetrySafe && in.Attempts < 2 {
			st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
				unqueue(x)
				x.Attempts++
			})
			_ = a.emit(core.Receipt{CaseID: in.CaseID, StepID: in.StepID, Action: "effect.retried",
				ActorType: "agent", ActorID: "reconciler",
				Data: map[string]any{"action": in.Action, "intent_key": core.Short(in.Key), "attempt": st.Attempts,
					"why": "restart reconciliation: the target holds nothing and enforces our request ID"}})
			out := a.sendAndReadBack(st, def, true)
			a.settleOutcome(in.CaseID, def, out)
		} else {
			st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
				unqueue(x)
				x.State = core.IntentInDoubt
				x.Note = "restart reconciliation: outcome cannot be established safely"
			})
			a.settleOutcome(in.CaseID, def, dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note})
		}
	default:
		if time.Since(in.Updated) > a.cfg.SettleWait*4 {
			st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
				unqueue(x)
				x.State = core.IntentInDoubt
				x.Note = "outcome unknown past the settle window: " + note
			})
			a.settleOutcome(in.CaseID, def, dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note})
		}
	}
}

// rateLimited reports whether err says the target rate limited the call
// (a 429 or used-up credits): nothing was done.
func rateLimited(err error) (*oauth.RateLimited, bool) {
	var rl *oauth.RateLimited
	if err != nil && errors.As(err, &rl) {
		return rl, true
	}
	return nil, false
}

// unqueue clears the rate-limit queue fields on a transition out of the
// queue: an intent that was sent, settled or handed to a person is never
// taken for a queued one again.
func unqueue(x *core.Intent) {
	x.Queued = false
	x.NotBefore = time.Time{}
	x.QueuedAt = time.Time{}
}

// queueWindow is how long a rate-limited intent may wait for the target.
func (a *App) queueWindow() time.Duration {
	if a.cfg.QueueWindow > 0 {
		return a.cfg.QueueWindow
	}
	return 15 * time.Minute
}

// queueRateLimited keeps a rate-limited intent PENDING until the target's
// Retry-After has passed (I3); the tick then gates it again and finds
// before it sends. Retry-After is the target's to set, so it is bounded:
// a wait that would end past the queue window since the intent was first
// queued, or a target still rate limiting it past that window, puts the
// intent in doubt at once. A person decides; nothing is sent.
func (a *App) queueRateLimited(in core.Intent, rl *oauth.RateLimited, during string) dispatchOutcome {
	now := time.Now()
	wait := rl.RetryAfter
	if wait <= 0 {
		wait = time.Second
	}
	first := in.QueuedAt
	if first.IsZero() {
		first = now
	}
	nb := now.Add(wait)
	if end := first.Add(a.queueWindow()); nb.After(end) {
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = fmt.Sprintf("the target is rate limited past the queue window (%s from %s); nothing was done: %s",
				a.queueWindow(), first.UTC().Format(time.RFC3339), rl.Error())
		})
		return dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note}
	}
	st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
		x.State = core.IntentPending
		x.Queued = true
		x.NotBefore = nb
		x.QueuedAt = first
		x.Note = fmt.Sprintf("queued: the target rate limited us while %s; nothing was done; next try after %s",
			during, nb.UTC().Format(time.RFC3339))
	})
	_ = a.emit(core.Receipt{CaseID: in.CaseID, StepID: in.StepID, Action: "effect.queued",
		ActorType: "agent", ActorID: "dispatcher",
		Data: map[string]any{"action": in.Action, "intent_key": core.Short(in.Key), "retry_after_seconds": int(wait.Round(time.Second) / time.Second),
			"not_before": nb.UTC().Format(time.RFC3339), "why": "the target rate limited the request (" + during + "); nothing was done"}})
	return dispatchOutcome{intent: st, verdict: "pending", note: st.Note}
}

// queuedRefusal runs the gate again for a queued intent before it is sent:
// the kill switch, the contract, the recipient allowlist in force and, for
// a reserved action, the intent's own mandate (not revoked, not expired,
// not from an approval made stale, and bound to these exact bytes). Time
// has passed since the first dispatch, and any of them may have changed.
func (a *App) queuedRefusal(in core.Intent, spec adapters.ActionSpec) string {
	if a.Blocked(in.CaseID) {
		return "kill switch is on: the next action is blocked"
	}
	if c, ok := a.Case(in.CaseID); !ok || c.Status != core.CaseOpen {
		return "the case is no longer open (closed, withdrawn or cancelled while the request waited)"
	}
	if err := spec.CheckArgs(in.Args); err != nil {
		return err.Error()
	}
	if why, _ := recipientRefusal(a.Allowlist(), in.Action, in.Args); why != "" {
		return why
	}
	def, reserved := a.Reserved(in.Action)
	if !reserved {
		return ""
	}
	m, ok := a.mandateByID(in.MandateID)
	switch {
	case in.MandateID == "" || !ok || m.CaseID != in.CaseID || m.ReservedID != def.ID:
		return fmt.Sprintf("REFUSED %s: no valid mandate for this queued request", def.ID)
	case !m.RevokedAt.IsZero():
		return fmt.Sprintf("REFUSED %s: mandate %s was revoked while the request was queued", def.ID, m.ID)
	case time.Now().After(m.ExpiresAt):
		return fmt.Sprintf("REFUSED %s: mandate %s expired while the request was queued", def.ID, m.ID)
	case a.staleApprovals(in.CaseID)[m.ApprovalID]:
		return fmt.Sprintf("REFUSED %s: mandate %s was approved before the document was last changed", def.ID, m.ID)
	case m.RequestHash != core.MustHashCanon(Envelope(in.Action, in.Args)):
		return fmt.Sprintf("REFUSED %s: the queued request no longer matches mandate %s", def.ID, m.ID)
	}
	return ""
}

// retryQueued sends a rate-limited intent again once its not-before time
// has passed: through the gate again, then find-before-send. Before then
// it does nothing; past the queue window it goes to a person unsent.
func (a *App) retryQueued(in core.Intent, def StepDef) {
	now := time.Now()
	inDoubt := func(note string) {
		st, _ := a.ledger.Transition(in.Key, func(x *core.Intent) {
			unqueue(x)
			x.State = core.IntentInDoubt
			x.Note = note
		})
		a.settleOutcome(in.CaseID, def, dispatchOutcome{intent: st, verdict: "in_doubt", note: st.Note})
	}
	if now.After(in.QueuedAt.Add(a.queueWindow())) {
		inDoubt(fmt.Sprintf("queued for the target's rate limit past the queue window (%s); nothing was sent", a.queueWindow()))
		return
	}
	if now.Before(in.NotBefore) {
		return
	}
	c, ok := a.Case(in.CaseID)
	if !ok {
		return
	}
	ad, spec, err := a.adapters.Resolve(in.Action)
	if err != nil {
		inDoubt("nothing was sent: a queued intent's adapter is no longer bound: " + err.Error())
		return
	}
	if why := a.queuedRefusal(in, spec); why != "" {
		_ = a.emit(core.Receipt{CaseID: in.CaseID, StepID: in.StepID, Action: "effect.refused", ActorType: "system",
			Data: map[string]any{"action": in.Action, "reason": why, "intent_key": core.Short(in.Key),
				"request_hash": core.MustHashCanon(Envelope(in.Action, in.Args))}})
		inDoubt("nothing was sent: the queued request no longer passes the gate: " + why)
		return
	}
	// Out of the queue before anything is sent; QueuedAt stays so that a
	// target rate limiting the retry is measured from the first queueing.
	st, err := a.ledger.Transition(in.Key, func(x *core.Intent) {
		x.Queued = false
		x.NotBefore = time.Time{}
		x.Note = "the target's Retry-After has passed: looking for our record before sending again"
	})
	if err != nil {
		return
	}
	_ = a.emit(core.Receipt{CaseID: in.CaseID, StepID: in.StepID, Action: "effect.retried",
		ActorType: "agent", ActorID: "reconciler",
		Data: map[string]any{"action": in.Action, "intent_key": core.Short(in.Key), "attempt": st.Attempts,
			"why": "the target's Retry-After has passed; gate checked again; find before send"}})
	a.findThenSend(c, def, st, ad, spec, Envelope(in.Action, in.Args))
}
