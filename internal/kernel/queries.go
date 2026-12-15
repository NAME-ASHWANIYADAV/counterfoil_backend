// Read-side queries for the product surfaces that browse the record:
// people, single receipts, and live reads of the target systems.
package kernel

import (
	"errors"
	"fmt"
	"net/url"
	"sort"

	"counterfoil/internal/adapters"
	"counterfoil/internal/core"
)

// Employees lists the synthetic workforce, sorted by name.
func (a *App) Employees() []core.Employee {
	a.mu.Lock()
	defer a.mu.Unlock()
	out := make([]core.Employee, 0, len(a.employees))
	for _, e := range a.employees {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// ReceiptBySeq returns one receipt from the chain.
func (a *App) ReceiptBySeq(seq int64) (core.Receipt, bool) {
	for _, r := range a.Receipts(0, "") {
		if r.Seq == seq {
			return r, true
		}
	}
	return core.Receipt{}, false
}

// LiveDirectory reads the directory stand-in's own record for an email —
// the same read the dispatcher's read-back performs, offered as a browse.
func (a *App) LiveDirectory(email string) (map[string]any, error) {
	if email == "" {
		return nil, fmt.Errorf("no email on record")
	}
	return a.liveRead("directory.disable", email, "/directory/users/"+url.PathEscape(email))
}

// LiveDirectoryLookup distinguishes the three outcomes a security check
// must never conflate: found, verifiably absent (the target itself said
// 404), and UNKNOWN (unreachable, misbehaving). Absence is a verdict
// only when the target's own reply says so.
func (a *App) LiveDirectoryLookup(email string) (rec map[string]any, found bool, err error) {
	if email == "" {
		return nil, false, nil
	}
	rec, err = a.liveRead("directory.disable", email, "/directory/users/"+url.PathEscape(email))
	if err == nil {
		return rec, true, nil
	}
	if errors.Is(err, adapters.ErrNotFound) {
		return nil, false, nil
	}
	return nil, false, err
}

// LiveCard reads the access-card stand-in's own record for a card id.
func (a *App) LiveCard(cardID string) (map[string]any, error) {
	if cardID == "" {
		return nil, fmt.Errorf("no card on record")
	}
	return a.liveRead("cards.revoke", cardID, "/cards/cards/"+url.PathEscape(cardID))
}

// liveRead reads one record through the adapter bound to action's family:
// its Getter when it has one; the stand-in's own record (mockPath) when
// the bound adapter is a stand-in. A real adapter with no direct read is
// an error: the stand-ins are never read in its place. A target's own
// "no such record" is adapters.ErrNotFound.
func (a *App) liveRead(action, id, mockPath string) (map[string]any, error) {
	ad, _, err := a.adapters.Resolve(action)
	if err != nil {
		return nil, err
	}
	if g, ok := ad.(adapters.Getter); ok {
		ctx, cancel := a.opCtx()
		defer cancel()
		rec, err := g.Get(ctx, action, id)
		if err == nil {
			return rec, nil
		}
		if !errors.Is(err, adapters.ErrUnsupported) {
			return nil, err
		}
	}
	if ad.Contract().Mode != adapters.ModeStandin {
		return nil, fmt.Errorf("the %s adapter (%s) offers no direct read; nothing was read from the stand-ins", ad.Name(), ad.Contract().Mode)
	}
	rec, err := a.mockGet(mockPath)
	if err != nil && err.Error() == "status 404" {
		return nil, fmt.Errorf("%s: %w", mockPath, adapters.ErrNotFound)
	}
	return rec, err
}
