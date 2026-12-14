package intake

import (
	"context"
	"errors"
	"sync"
	"time"

	"counterfoil/internal/hris"
)

// Source is the HRIS delta feed (hris.Client satisfies it).
type Source interface {
	Delta(ctx context.Context, since time.Time) ([]hris.Associate, error)
}

// Poller turns HRIS deltas into events. Its cursor is the largest
// UpdatedAt the server has returned, never the local clock, and it moves
// only after a poll fully succeeds (S2).
type Poller struct {
	Source       Source
	Overlap      time.Duration // re-read window behind the cursor; default 2m
	BreakerLimit int           // more events than this in one poll are held; default 25
	Emit         func(Event) error
	Hold         func([]Event) error // circuit breaker: the whole batch waits for a human (S8)
	Seen         func(key string) bool

	mu          sync.Mutex
	cursor      time.Time
	snapshot    map[string]hris.Associate
	lastSuccess time.Time
}

// PollOnce fetches one delta and emits (or holds) its new events. It
// returns how many events were emitted or held.
func (p *Poller) PollOnce(ctx context.Context) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	overlap, limit := p.Overlap, p.BreakerLimit
	if overlap == 0 {
		overlap = 2 * time.Minute
	}
	if limit == 0 {
		limit = 25
	}
	since := p.cursor
	if !since.IsZero() {
		since = since.Add(-overlap)
	}
	recs, err := p.Source.Delta(ctx, since)
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	cursor := p.cursor
	var evs []Event
	for _, cur := range recs {
		var prev *hris.Associate
		if a, ok := p.snapshot[cur.ID]; ok {
			prev = &a
		}
		for _, ev := range Diff(prev, cur) {
			if p.Seen != nil && p.Seen(ev.Key) {
				continue
			}
			ev.Observed = now
			evs = append(evs, ev)
		}
		if cur.UpdatedAt.After(cursor) {
			cursor = cur.UpdatedAt
		}
	}
	if len(evs) > limit {
		if p.Hold == nil {
			return 0, errors.New("intake: circuit breaker tripped and no Hold is set")
		}
		if err := p.Hold(evs); err != nil {
			return 0, err
		}
	} else {
		for _, ev := range evs {
			if err := p.Emit(ev); err != nil {
				// Nothing advances; events already emitted dedupe by key.
				return 0, err
			}
		}
	}
	if p.snapshot == nil {
		p.snapshot = map[string]hris.Associate{}
	}
	for _, cur := range recs {
		p.snapshot[cur.ID] = cur
	}
	p.cursor = cursor
	p.lastSuccess = now
	return len(evs), nil
}

// Cursor is the largest server UpdatedAt seen so far.
func (p *Poller) Cursor() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cursor
}

// LastSuccess is when a poll last succeeded (zero if never), for the
// "data is stale" banner.
func (p *Poller) LastSuccess() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastSuccess
}
