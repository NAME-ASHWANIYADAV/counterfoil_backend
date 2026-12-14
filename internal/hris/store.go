package hris

import (
	"fmt"
	"sort"
	"sync"
	"time"
)

// Store holds the stand-in's associates and when each last changed.
type Store struct {
	mu      sync.Mutex
	now     func() time.Time
	recs    map[string]Associate
	updated map[string]time.Time
	last    time.Time
}

// NewStore seeds a store; every record starts with UpdatedAt = now().
func NewStore(assocs map[string]Associate, now func() time.Time) *Store {
	if now == nil {
		now = time.Now
	}
	s := &Store{now: now, recs: make(map[string]Associate, len(assocs)), updated: make(map[string]time.Time, len(assocs))}
	t := stamp(now())
	s.last = t
	for id, a := range assocs {
		s.recs[id] = a
		s.updated[id] = t
	}
	return s
}

// Get returns the record for id.
func (s *Store) Get(id string) (Associate, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.recs[id]
	a.UpdatedAt = s.updated[id]
	return a, ok
}

// UpdatedAt is when id last changed (zero if unknown).
func (s *Store) UpdatedAt(id string) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updated[id]
}

// Delta returns records updated strictly after since, oldest change first.
func (s *Store) Delta(since time.Time) []Associate {
	s.mu.Lock()
	defer s.mu.Unlock()
	var ids []string
	for id, t := range s.updated {
		if t.After(since) {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		ti, tj := s.updated[ids[i]], s.updated[ids[j]]
		if !ti.Equal(tj) {
			return ti.Before(tj)
		}
		return ids[i] < ids[j]
	})
	out := make([]Associate, 0, len(ids))
	for _, id := range ids {
		a := s.recs[id]
		a.UpdatedAt = s.updated[id]
		out = append(out, a)
	}
	return out
}

// mutate applies f to id's record and bumps its UpdatedAt. Stamps strictly
// increase even if the clock stands still, so a delta cursor never skips.
func (s *Store) mutate(id string, f func(a *Associate) error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.recs[id]
	if !ok {
		return fmt.Errorf("hris: unknown associate %q", id)
	}
	if err := f(&a); err != nil {
		return err
	}
	t := stamp(s.now())
	if !t.After(s.last) {
		t = s.last.Add(time.Nanosecond)
	}
	s.last = t
	s.recs[id] = a
	s.updated[id] = t
	return nil
}

// OfferUpdate is an accepted offer written back to the HRIS.
type OfferUpdate struct {
	ID, OfferRef, OfferStatus, Name, Location, ManagerID, PersonalEmail, DocumentSHA256 string
	DOJ                                                                                 time.Time
}

// AcceptOffer records an accepted offer. A new candidate becomes a
// Pending associate with the offer's date of joining (so the delta shows
// a pending joiner). An existing record is updated only when it already
// carries the same offer reference; any other record (a different or no
// offer reference) is refused, so an offer can never rebind someone
// else's record.
func (s *Store) AcceptOffer(u OfferUpdate) error {
	s.mu.Lock()
	_, exists := s.recs[u.ID]
	if !exists {
		s.recs[u.ID] = Associate{ID: u.ID, Status: "Pending", ContractType: "Employee", OfferRef: u.OfferRef,
			AddedDate: stamp(s.now()).Truncate(24 * time.Hour)}
	}
	s.mu.Unlock()
	return s.mutate(u.ID, func(a *Associate) error {
		if a.Status != "Pending" {
			return fmt.Errorf("hris: %s is %s, not a candidate: an offer cannot be written onto the record", u.ID, a.Status)
		}
		if a.OfferRef != u.OfferRef {
			return fmt.Errorf("hris: %s already has a record that does not carry offer %s: refused", u.ID, u.OfferRef)
		}
		a.Name, a.DOJ, a.Location, a.L1ManagerID = u.Name, u.DOJ, u.Location, u.ManagerID
		if u.PersonalEmail != "" {
			a.PersonalEmail = u.PersonalEmail
		}
		a.OfferRef, a.OfferStatus, a.OfferDocumentSHA256 = u.OfferRef, u.OfferStatus, u.DocumentSHA256
		return nil
	})
}

// SetDOJ changes the date of joining.
func (s *Store) SetDOJ(id string, date time.Time) error {
	return s.mutate(id, func(a *Associate) error { a.DOJ = date; return nil })
}

// Withdraw moves a pending joiner to Inactive.
func (s *Store) Withdraw(id string) error {
	return s.mutate(id, func(a *Associate) error {
		if a.Status != "Pending" {
			return fmt.Errorf("hris: withdraw %s: status is %q, want Pending", id, a.Status)
		}
		a.Status = "Inactive"
		return nil
	})
}

// ApproveSeparation puts the person on notice with the given exit date.
func (s *Store) ApproveSeparation(id string, approvedOn, exit time.Time) error {
	return s.mutate(id, func(a *Associate) error {
		a.IsOnNotice = true
		a.SeparationApproved = approvedOn
		a.NoticeStart = approvedOn
		a.DateOfExit = exit
		a.SeparationRevokeReason = ""
		return nil
	})
}

// RevokeSeparation clears the notice and records why.
func (s *Store) RevokeSeparation(id, reason string) error {
	return s.mutate(id, func(a *Associate) error {
		a.IsOnNotice = false
		a.SeparationApproved = time.Time{}
		a.NoticeStart = time.Time{}
		a.DateOfExit = time.Time{}
		a.SeparationRevokeReason = reason
		return nil
	})
}

// Terminate marks the person terminated with the given exit date.
func (s *Store) Terminate(id string, date time.Time) error {
	return s.mutate(id, func(a *Associate) error {
		a.IsTerminated = true
		a.DateOfExit = date
		return nil
	})
}

// stamp drops the monotonic reading and zone so a stamp survives a JSON
// round trip unchanged.
func stamp(t time.Time) time.Time { return t.UTC().Round(0) }
