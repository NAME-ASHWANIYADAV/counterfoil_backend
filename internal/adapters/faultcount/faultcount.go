// Package faultcount counts what an adapter does under each fault the
// injector can make: N runs per fault mode, each a fresh intent, each
// followed the way the dispatcher follows an intent (internal/kernel
// dispatch.go), and the target's own records counted before and after.
//
// It is a measuring harness for tests, not a second dispatcher: the
// kernel's own path is drilled in internal/kernel (D5, D6, B4, I4, I11).
// Here the question is per adapter: given the dispatcher's order, does
// this adapter's Find and ReadBack against this target (a stand-in, or an
// httptest double of the real API) keep a retry from making a second
// record, and does read-back catch a reply that lied?
package faultcount

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"counterfoil/internal/adapters"
	"counterfoil/internal/adapters/fault"
	"counterfoil/internal/core"
	"counterfoil/internal/proof"
)

// Modes are the fault modes counted, in report order.
var Modes = []string{fault.DropReplyAfterSend, fault.TimeoutBeforeSend, fault.FakeSuccessNoSend, fault.SlowReadback}

// Method says how every count is made; it is printed next to the numbers.
const Method = proof.FaultMethod

// ReadTimeout bounds one read-back; slow_readback delays the first one by
// three times this.
const ReadTimeout = 150 * time.Millisecond

// Target is one adapter and the system it talks to.
type Target struct {
	Adapter adapters.Adapter // unwrapped; Run wraps it in a fault injector
	Double  string           // what the system is: "mocksrv stand-in", "httptest double of the Zoho Desk API"
	// Intent returns run i's intent; each must be a new business intent.
	Intent func(i int) core.Intent
	// Records counts every record the target holds of the kind the
	// intents create (ours or not).
	Records func() (int, error)
}

// Result is the count for one adapter and fault mode.
type Result struct {
	Adapter, Action, Double, Mode string
	Runs                          int
	Duplicates                    int // records beyond one per run
	Missing                       int // runs that ended with no record
	Converged                     int // runs that ended with exactly one record
	Lies                          int // sends that replied success and stored nothing
	Caught                        int // of those, read back as not applied (never taken as done)
	Unknown                       int // runs whose first read-back failed and was read again
	ToPerson                      int // runs that needed a person's Send again
}

// Marker is the line a test logs for cfoil faults (internal/proof).
func (r Result) Marker() string {
	return proof.MarkerLine("cfoil-fault", map[string]string{
		"adapter": r.Adapter, "action": r.Action, "double": r.Double, "mode": r.Mode, "runs": strconv.Itoa(r.Runs),
		"duplicates": strconv.Itoa(r.Duplicates), "missing": strconv.Itoa(r.Missing), "converged": strconv.Itoa(r.Converged),
		"lies": strconv.Itoa(r.Lies), "caught": strconv.Itoa(r.Caught), "unknown": strconv.Itoa(r.Unknown),
		"to_person": strconv.Itoa(r.ToPerson),
	})
}

type outcome int

const (
	done outcome = iota
	pending
	inDoubt
)

// Check fails t-style callers on what the counts must show: no duplicate,
// no run without its record, every lying reply caught.
func (r Result) Check() error {
	if r.Duplicates != 0 || r.Missing != 0 || r.Converged != r.Runs || r.Caught != r.Lies {
		return fmt.Errorf("%s %s under %s: %d duplicates, %d missing, %d of %d converged, %d of %d lies caught",
			r.Adapter, r.Action, r.Mode, r.Duplicates, r.Missing, r.Converged, r.Runs, r.Caught, r.Lies)
	}
	return nil
}

// Runs is how many runs each adapter test makes per fault mode.
const Runs = 20

// Run makes n runs under mode.
func Run(ctx context.Context, tg Target, mode string, n int) (Result, error) {
	inj := fault.Wrap(tg.Adapter)
	r := Result{Adapter: tg.Adapter.Name(), Double: tg.Double, Mode: mode, Runs: n}
	for i := 0; i < n; i++ {
		if err := inj.Set(fault.Fault{Mode: mode, Remaining: 1, Delay: 3 * ReadTimeout}); err != nil {
			return r, err
		}
		before, err := tg.Records()
		if err != nil {
			return r, err
		}
		in := tg.Intent(i)
		r.Action = in.Action
		out, lied, caught := dispatch(ctx, inj, in)
		if lied {
			r.Lies++
			if caught {
				r.Caught++
			}
		}
		if out == pending {
			// The first read-back failed: read again, never resend.
			r.Unknown++
			out = reconcile(ctx, inj, in)
		}
		if out == inDoubt {
			r.ToPerson++
			inj.Clear()
			if out, _, _ = dispatch(ctx, inj, in); out == pending {
				out = reconcile(ctx, inj, in)
			}
		}
		inj.Clear()
		after, err := tg.Records()
		if err != nil {
			return r, err
		}
		switch d := after - before; {
		case d == 1:
			r.Converged++
		case d < 1:
			r.Missing++
		default:
			r.Duplicates += d - 1
		}
	}
	return r, nil
}

func readBack(ctx context.Context, ad adapters.Adapter, in core.Intent) (adapters.Verdict, error) {
	rctx, cancel := context.WithTimeout(ctx, ReadTimeout)
	defer cancel()
	return ad.ReadBack(rctx, in, adapters.Reply{})
}

// dispatch is one pass of the dispatcher's order for a PENDING intent:
// Find, Send, ReadBack. lied reports a 2xx reply with nothing stored and
// caught whether read-back refused to take it as done.
func dispatch(ctx context.Context, ad adapters.Adapter, in core.Intent) (out outcome, lied, caught bool) {
	_, found, err := ad.Find(ctx, in)
	switch {
	case err != nil:
		return inDoubt, false, false // a conflict or an unreadable target: nothing sent
	case found:
		if v, err := readBack(ctx, ad, in); err == nil && v.State == adapters.StateApplied {
			return done, false, false
		}
		return inDoubt, false, false // ours by reference, not by value: a person decides
	}
	reply, sendErr := ad.Send(ctx, in)
	lied = sendErr == nil && reply.Status >= 200 && reply.Status < 300 && isFake(reply)
	v, err := readBack(ctx, ad, in)
	switch {
	case err != nil || v.State == adapters.StateUnknown:
		return pending, lied, lied
	case v.State == adapters.StateApplied:
		return done, lied, false
	default:
		// Not applied: after a 2xx reply the reply lied; after a send
		// error nothing stands. Either way a person decides.
		return inDoubt, lied, lied
	}
}

// isFake reports a reply the injector made up (fake_success_no_send).
func isFake(r adapters.Reply) bool { return len(r.ID) > 5 && r.ID[:5] == "FAKE-" }

// reconcile reads an intent whose outcome is unknown again, as the
// reconciler does, and resends nothing.
func reconcile(ctx context.Context, ad adapters.Adapter, in core.Intent) outcome {
	v, err := readBack(ctx, ad, in)
	switch {
	case err == nil && v.State == adapters.StateApplied:
		return done
	default:
		return inDoubt
	}
}

// Table formats results with the method, for a test log or a terminal.
func Table(rs []Result) string {
	s := fmt.Sprintf("%-14s %-26s %-24s %5s %10s %7s %7s %8s\n", "ADAPTER", "ACTION", "MODE", "RUNS", "DUPLICATES", "LIES", "CAUGHT", "TO_PERSON")
	for _, r := range rs {
		s += fmt.Sprintf("%-14s %-26s %-24s %5d %10d %7d %7d %8d\n", r.Adapter, r.Action, r.Mode, r.Runs, r.Duplicates, r.Lies, r.Caught, r.ToPerson)
	}
	return s + "method: " + Method + "\n"
}
