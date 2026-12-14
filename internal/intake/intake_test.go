package intake

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"counterfoil/internal/hris"
)

func day(y int, m time.Month, d int) time.Time { return time.Date(y, m, d, 0, 0, 0, 0, time.UTC) }

func types(evs []Event) []string {
	out := make([]string, len(evs))
	for i, e := range evs {
		out[i] = e.Type
	}
	return out
}

func TestFirstSightPendingJoiner(t *testing.T) {
	cur := hris.Associate{ID: "59729", Status: "Pending", DOJ: day(2026, 12, 21)}
	evs := Diff(nil, cur)
	if len(evs) != 1 || evs[0].Type != JoinerPending || evs[0].AssociateID != "59729" {
		t.Fatalf("events = %+v", evs)
	}
	if got := CaseID(evs[0]); got != "JOIN-59729" {
		t.Fatalf("CaseID = %q", got)
	}
	if evs[0].Key == "" || evs[0].Key != Diff(nil, cur)[0].Key {
		t.Fatal("key must be non-empty and deterministic")
	}
}

func TestFirstSightOnNotice(t *testing.T) {
	cur := hris.Associate{ID: "41000", Status: "Active", IsOnNotice: true,
		SeparationApproved: day(2026, 11, 20), DateOfExit: day(2027, 1, 19)}
	evs := Diff(nil, cur)
	if len(evs) != 1 || evs[0].Type != SeparationApproved {
		t.Fatalf("events = %+v", evs)
	}
	if got := CaseID(evs[0]); got != "EXIT-41000-20261120" {
		t.Fatalf("CaseID = %q", got)
	}
}

func TestDOJChanged(t *testing.T) {
	prev := hris.Associate{ID: "59729", Status: "Pending", DOJ: day(2026, 12, 21)}
	cur := prev
	cur.DOJ = day(2027, 1, 4)
	evs := Diff(&prev, cur)
	if len(evs) != 1 || evs[0].Type != JoinerDOJChanged {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].Data["old"] != "2026-12-21" || evs[0].Data["new"] != "2027-01-04" {
		t.Fatalf("data = %v", evs[0].Data)
	}
}

func TestPendingToInactiveIsWithdrawn(t *testing.T) {
	prev := hris.Associate{ID: "59729", Status: "Pending", DOJ: day(2026, 12, 21)}
	cur := prev
	cur.Status = "Inactive"
	if got := types(Diff(&prev, cur)); len(got) != 1 || got[0] != JoinerWithdrawn {
		t.Fatalf("types = %v", got)
	}
}

func TestRevokeReasonSet(t *testing.T) {
	prev := hris.Associate{ID: "41000", Status: "Active", IsOnNotice: true,
		SeparationApproved: day(2026, 11, 20), DateOfExit: day(2027, 1, 19)}
	cur := hris.Associate{ID: "41000", Status: "Active", SeparationRevokeReason: "Retained"}
	evs := Diff(&prev, cur)
	if len(evs) != 1 || evs[0].Type != SeparationRevoked {
		t.Fatalf("events = %+v", evs)
	}
	if got := CaseID(evs[0]); got != "EXIT-41000-20261120" {
		t.Fatalf("CaseID = %q (must name the revoked separation)", got)
	}
}

func TestLWDChangedAndTerminated(t *testing.T) {
	prev := hris.Associate{ID: "41000", Status: "Active", IsOnNotice: true,
		SeparationApproved: day(2026, 11, 20), DateOfExit: day(2027, 1, 19)}
	cur := prev
	cur.DateOfExit = day(2027, 1, 9)
	if got := types(Diff(&prev, cur)); len(got) != 1 || got[0] != SeparationLWDChanged {
		t.Fatalf("types = %v", got)
	}
	cur = prev
	cur.IsTerminated = true
	if got := types(Diff(&prev, cur)); len(got) != 1 || got[0] != SeparationTerminated {
		t.Fatalf("types = %v", got)
	}
}

// fakeSource serves a fixed delta, or an error.
type fakeSource struct {
	recs   []hris.Associate
	err    error
	sinces []time.Time
}

func (f *fakeSource) Delta(_ context.Context, since time.Time) ([]hris.Associate, error) {
	f.sinces = append(f.sinces, since)
	return f.recs, f.err
}

// recorder collects emitted and held events and answers Seen from them.
type recorder struct {
	emitted []Event
	held    [][]Event
}

func (r *recorder) poller(src Source) *Poller {
	return &Poller{
		Source: src,
		Emit:   func(e Event) error { r.emitted = append(r.emitted, e); return nil },
		Hold:   func(evs []Event) error { r.held = append(r.held, evs); return nil },
		Seen: func(key string) bool {
			for _, e := range r.emitted {
				if e.Key == key {
					return true
				}
			}
			return false
		},
	}
}

func pending(id string, upd time.Time) hris.Associate {
	return hris.Associate{ID: id, Status: "Pending", DOJ: day(2026, 12, 21), UpdatedAt: upd}
}

func TestSameDeltaPolledTwice(t *testing.T) {
	src := &fakeSource{recs: []hris.Associate{pending("59729", day(2026, 12, 4))}}
	r := &recorder{}
	p := r.poller(src)
	ctx := context.Background()
	if n, err := p.PollOnce(ctx); err != nil || n != 1 {
		t.Fatalf("first poll = %d, %v", n, err)
	}
	if n, err := p.PollOnce(ctx); err != nil || n != 0 {
		t.Fatalf("second poll = %d, %v", n, err)
	}
	if len(r.emitted) != 1 {
		t.Fatalf("emitted = %+v", r.emitted)
	}
	// A fresh poller (a restart: empty snapshot) still emits nothing new.
	if n, err := r.poller(src).PollOnce(ctx); err != nil || n != 0 || len(r.emitted) != 1 {
		t.Fatalf("restart poll = %d, %v; emitted %d", n, err, len(r.emitted))
	}
}

func TestSourceErrorKeepsCursor(t *testing.T) {
	src := &fakeSource{recs: []hris.Associate{pending("59729", day(2026, 12, 4))}}
	r := &recorder{}
	p := r.poller(src)
	ctx := context.Background()
	if _, err := p.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	before, ok := p.LastSuccess(), p.Cursor()
	src.err = errors.New("darwinbox down")
	if _, err := p.PollOnce(ctx); err == nil {
		t.Fatal("want the source error")
	}
	if !p.Cursor().Equal(ok) || !p.LastSuccess().Equal(before) {
		t.Fatalf("cursor moved on error: %v -> %v", ok, p.Cursor())
	}
	src.err = nil
	if _, err := p.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !src.sinces[2].Equal(src.sinces[1]) {
		t.Fatalf("retry asked since %v, failed poll asked since %v", src.sinces[2], src.sinces[1])
	}
}

func TestBreakerHoldsBurst(t *testing.T) {
	src := &fakeSource{}
	for i := 0; i < 30; i++ {
		src.recs = append(src.recs, pending(fmt.Sprint(60000+i), day(2026, 12, 4)))
	}
	r := &recorder{}
	n, err := r.poller(src).PollOnce(context.Background())
	if err != nil || n != 30 {
		t.Fatalf("poll = %d, %v", n, err)
	}
	if len(r.held) != 1 || len(r.held[0]) != 30 || len(r.emitted) != 0 {
		t.Fatalf("held %d batches, emitted %d", len(r.held), len(r.emitted))
	}
}

// storeSource adapts the stand-in store, whose clock is far behind ours.
type storeSource struct{ s *hris.Store }

func (s storeSource) Delta(_ context.Context, since time.Time) ([]hris.Associate, error) {
	return s.s.Delta(since), nil
}

func TestCursorFollowsServerClock(t *testing.T) {
	clock := day(2020, 1, 1)
	s := hris.NewStore(map[string]hris.Associate{
		"59729": {ID: "59729", Status: "Pending", DOJ: day(2026, 12, 21)},
		"41000": {ID: "41000", Status: "Active"},
	}, func() time.Time { clock = clock.Add(time.Second); return clock })
	r := &recorder{}
	p := r.poller(storeSource{s})
	ctx := context.Background()
	if _, err := p.PollOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if !p.Cursor().Equal(s.UpdatedAt("59729")) {
		t.Fatalf("cursor = %v, want the server's %v", p.Cursor(), s.UpdatedAt("59729"))
	}
	// A change written between polls, stamped by the server's clock.
	if err := s.SetDOJ("59729", day(2027, 1, 4)); err != nil {
		t.Fatal(err)
	}
	if n, err := p.PollOnce(ctx); err != nil || n != 1 || r.emitted[len(r.emitted)-1].Type != JoinerDOJChanged {
		t.Fatalf("poll = %d, %v; emitted %v", n, err, types(r.emitted))
	}
	if n, _ := p.PollOnce(ctx); n != 0 {
		t.Fatalf("re-poll emitted %d", n)
	}
	if len(r.emitted) != 2 {
		t.Fatalf("emitted = %v", types(r.emitted))
	}
}

// S12: on notice AND a revoke reason is contradictory; it goes to HR Ops
// and never starts an exit.
func TestContradictoryNoticeIsNotSeparationApproved(t *testing.T) {
	cur := hris.Associate{ID: "53264", Status: "Active", IsOnNotice: true,
		SeparationApproved: day(2026, 11, 20), DateOfExit: day(2027, 1, 19),
		SeparationRevokeReason: "Retained"}
	for name, prev := range map[string]*hris.Associate{"first sight": nil, "after clean": {ID: "53264", Status: "Active"}} {
		evs := Diff(prev, cur)
		for _, e := range evs {
			if e.Type == SeparationApproved {
				t.Fatalf("%s: contradictory record produced separation.approved: %+v", name, evs)
			}
		}
		if len(evs) != 1 || evs[0].Type != SeparationContradiction {
			t.Fatalf("%s: events = %+v, want one %s", name, evs, SeparationContradiction)
		}
		if _, leaked := evs[0].Data["reason"]; leaked {
			t.Fatal("free-text revoke reason must not be copied into Data")
		}
	}
	// Polled again unchanged: same key (dedupes), no new event.
	again := Diff(&cur, cur)
	if len(again) != 0 {
		t.Fatalf("unchanged contradictory record re-emitted: %+v", again)
	}
}
