package kernel

import (
	"context"
	"fmt"
	"log"
	"time"

	"counterfoil/internal/core"
	"counterfoil/internal/hris"
	"counterfoil/internal/intake"
)

// IngestEvent receipts one HRIS event. A key already receipted is a no-op,
// so a re-delivered change is not ingested twice.
func (a *App) IngestEvent(ev intake.Event) error {
	a.ingestMu.Lock()
	defer a.ingestMu.Unlock()
	if a.SeenHRISKey(ev.Key) {
		return nil
	}
	caseID := intake.CaseID(ev)
	if ev.Type == intake.SeparationContradiction {
		// S12: in doubt goes to HR Ops, and no exit action is taken. The
		// item has no case or step: there is nothing to retry or mark done.
		// It is opened before the event is receipted, so a failure between
		// the two leaves a duplicate item rather than a lost one.
		it := core.InDoubtItem{
			ID: fmt.Sprintf("ID-%04d", a.next("indoubt")), OwnerRole: "hrops", Open: true,
			Created: time.Now().UTC(),
			Reason: "HRIS record " + ev.AssociateID + " is on notice and also has a separation revoke reason; " +
				"no exit actions were started. Confirm with HR which is true.",
		}
		if err := a.emit(core.Receipt{
			Action: "indoubt.opened", ActorType: "system", ActorID: "intake",
			Data: map[string]any{"item": it, "reason": it.Reason},
		}); err != nil {
			return err
		}
	}
	return a.emit(core.Receipt{
		CaseID: caseID, Action: "hris.event", ActorType: "system", ActorID: "intake",
		Data: map[string]any{
			"key": ev.Key, "type": ev.Type, "associate_id": ev.AssociateID,
			"case_id": caseID, "data": ev.Data,
		},
	})
}

// SeenHRISKey reports whether an event key has been receipted.
func (a *App) SeenHRISKey(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.hrisSeen[key]
}

// HoldEvents parks a batch tripped by the circuit breaker until a human
// releases it. The hold is in memory: after a restart the poller starts
// from an empty snapshot and finds the unreceipted events again.
func (a *App) HoldEvents(evs []intake.Event) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	have := map[string]bool{}
	for _, e := range a.hrisHeld {
		have[e.Key] = true
	}
	for _, e := range evs {
		if !have[e.Key] {
			a.hrisHeld = append(a.hrisHeld, e)
			have[e.Key] = true
		}
	}
	log.Printf("intake: circuit breaker held %d events for review", len(evs))
	return nil
}

// HeldEvents lists the events the circuit breaker is holding.
func (a *App) HeldEvents() []intake.Event {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]intake.Event(nil), a.hrisHeld...)
}

// ReleaseHeld receipts a human's release of the held batch, then ingests
// each event. Events that fail to ingest go back on hold.
func (a *App) ReleaseHeld(by string) error {
	held := a.HeldEvents()
	if len(held) == 0 {
		return nil
	}
	keys := make([]any, len(held))
	for i, e := range held {
		keys[i] = e.Key
	}
	if err := a.emit(core.Receipt{
		Action: "hris.events.released", ActorType: "human", ActorID: by,
		Data: map[string]any{"count": len(held), "keys": keys},
	}); err != nil {
		return err
	}
	for i, e := range held {
		if err := a.IngestEvent(e); err != nil {
			_ = a.HoldEvents(held[i:])
			return err
		}
	}
	return nil
}

// applyReleased drops released keys from the hold. Called with a.mu held.
func (a *App) applyReleased(d map[string]any) {
	keys, _ := d["keys"].([]any)
	rel := map[string]bool{}
	for _, k := range keys {
		if s, ok := k.(string); ok {
			rel[s] = true
		}
	}
	kept := a.hrisHeld[:0]
	for _, e := range a.hrisHeld {
		if !rel[e.Key] {
			kept = append(kept, e)
		}
	}
	a.hrisHeld = kept
}

// startHRIS polls the HRIS every HRISPollEvery when HRISURL is set.
func (a *App) startHRIS() {
	if a.cfg.HRISURL == "" {
		return
	}
	p := &intake.Poller{
		Source: hris.NewClient(a.cfg.HRISURL, a.cfg.HRISKey, nil),
		Emit:   a.IngestEvent,
		Hold:   a.HoldEvents,
		Seen:   a.SeenHRISKey,
	}
	a.mu.Lock()
	a.hrisPoller = p
	a.mu.Unlock()
	go func() {
		for {
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			if n, err := p.PollOnce(ctx); err != nil {
				log.Printf("intake: poll failed (cursor unchanged): %v", err)
			} else if n > 0 {
				log.Printf("intake: %d new HRIS events", n)
			}
			cancel()
			time.Sleep(a.cfg.HRISPollEvery)
		}
	}()
}

// HRISLastSuccess is when the HRIS was last polled successfully (zero if
// polling is off or has not yet succeeded).
func (a *App) HRISLastSuccess() time.Time {
	a.mu.Lock()
	p := a.hrisPoller
	a.mu.Unlock()
	if p == nil {
		return time.Time{}
	}
	return p.LastSuccess()
}
