// Package intake turns HRIS record changes into typed events with stable
// keys, and polls the HRIS for them behind a circuit breaker.
package intake

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"

	"counterfoil/internal/hris"
)

// Event types.
const (
	JoinerPending        = "joiner.pending"
	JoinerDOJChanged     = "joiner.doj_changed"
	JoinerWithdrawn      = "joiner.withdrawn"
	SeparationApproved   = "separation.approved"
	SeparationLWDChanged = "separation.lwd_changed"
	SeparationRevoked    = "separation.revoked"
	SeparationTerminated = "separation.terminated"
	// SeparationContradiction: on notice and also carrying a revoke reason
	// (rule S12). It never starts an exit; HR Ops decides.
	SeparationContradiction = "separation.contradiction"
)

// Event is one change seen in the HRIS. Data holds dates as yyyy-mm-dd
// strings and no personal fields.
type Event struct {
	Key         string         `json:"key"`
	Type        string         `json:"type"`
	AssociateID string         `json:"associate_id"`
	Data        map[string]any `json:"data"`
	Observed    time.Time      `json:"observed"`
}

// EventKey is a short canonical hash of (type, id, value): the same change
// always gets the same key, so a re-delivered change dedupes (S1).
func EventKey(typ, id, value string) string {
	h := sha256.Sum256([]byte(typ + "\x00" + id + "\x00" + value))
	return hex.EncodeToString(h[:8])
}

// CaseID is JOIN-<id> for joiner events and EXIT-<id>-<yyyymmdd> for
// separation events, the date being the separation's approval date (the
// exit date when no approval date is recorded, as for a termination).
func CaseID(ev Event) string {
	if strings.HasPrefix(ev.Type, "joiner.") {
		return "JOIN-" + ev.AssociateID
	}
	d, _ := ev.Data["separation_approved"].(string)
	if d == "" {
		d, _ = ev.Data["exit"].(string)
	}
	return "EXIT-" + ev.AssociateID + "-" + strings.ReplaceAll(d, "-", "")
}

// cleanNotice is a person on notice with an approval date and no revoke
// reason. A record that is on notice AND carries a revoke reason is
// contradictory (S12) and is not a separation to act on.
func cleanNotice(a hris.Associate) bool {
	return a.IsOnNotice && !a.SeparationApproved.IsZero() && a.SeparationRevokeReason == ""
}

func contradictoryNotice(a hris.Associate) bool {
	return a.IsOnNotice && !a.SeparationApproved.IsZero() && a.SeparationRevokeReason != ""
}

func ymd(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.DateOnly)
}

// dojChangeValue keys a DOJ change on its transition (old -> new) and the
// record's server updated_at. Re-polling the same change keys the same and
// dedupes; a DOJ moved back to a date seen before (A->B->A->B) is a new
// change at a later updated_at and keys differently. A record with no
// updated_at keys on the transition alone.
func dojChangeValue(prev, cur hris.Associate) string {
	v := ymd(prev.DOJ) + ">" + ymd(cur.DOJ)
	if !cur.UpdatedAt.IsZero() {
		v += "@" + cur.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return v
}

func event(typ, id, value string, data map[string]any) Event {
	return Event{Key: EventKey(typ, id, value), Type: typ, AssociateID: id, Data: data}
}

// Diff returns the events that turn prev into cur. A nil prev is first
// sight: a pending joiner with a DOJ, or a person on notice, is reported.
func Diff(prev *hris.Associate, cur hris.Associate) []Event {
	var out []Event
	id := cur.ID
	sep := func(a hris.Associate, extra map[string]any) map[string]any {
		m := map[string]any{"separation_approved": ymd(a.SeparationApproved), "exit": ymd(a.DateOfExit)}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	pendingNow := cur.Status == "Pending" && !cur.DOJ.IsZero()
	onNotice := cleanNotice(cur)
	contradiction := contradictoryNotice(cur)

	if prev == nil {
		if pendingNow {
			out = append(out, event(JoinerPending, id, ymd(cur.DOJ), map[string]any{"doj": ymd(cur.DOJ)}))
		}
		if onNotice {
			out = append(out, event(SeparationApproved, id, ymd(cur.SeparationApproved)+"|"+ymd(cur.DateOfExit), sep(cur, nil)))
		}
		if contradiction {
			out = append(out, event(SeparationContradiction, id, ymd(cur.SeparationApproved), sep(cur, nil)))
		}
		return out
	}

	// Joiners.
	switch {
	case prev.Status == "Pending" && cur.Status == "Inactive":
		out = append(out, event(JoinerWithdrawn, id, ymd(prev.DOJ), map[string]any{"doj": ymd(prev.DOJ)}))
	case prev.Status != "Pending" && pendingNow:
		out = append(out, event(JoinerPending, id, ymd(cur.DOJ), map[string]any{"doj": ymd(cur.DOJ)}))
	case prev.Status == "Pending" && pendingNow && !prev.DOJ.Equal(cur.DOJ):
		out = append(out, event(JoinerDOJChanged, id, dojChangeValue(*prev, cur), map[string]any{"old": ymd(prev.DOJ), "new": ymd(cur.DOJ)}))
	}

	// Separations.
	wasOnNotice := cleanNotice(*prev)
	if contradiction && !contradictoryNotice(*prev) && !wasOnNotice {
		out = append(out, event(SeparationContradiction, id, ymd(cur.SeparationApproved), sep(cur, nil)))
	}
	switch {
	case !prev.IsTerminated && cur.IsTerminated:
		out = append(out, event(SeparationTerminated, id, ymd(cur.DateOfExit), sep(cur, nil)))
	case onNotice && (!wasOnNotice || !prev.SeparationApproved.Equal(cur.SeparationApproved)):
		out = append(out, event(SeparationApproved, id, ymd(cur.SeparationApproved)+"|"+ymd(cur.DateOfExit), sep(cur, nil)))
	case wasOnNotice && onNotice && !prev.DateOfExit.Equal(cur.DateOfExit):
		out = append(out, event(SeparationLWDChanged, id, ymd(cur.DateOfExit), sep(cur, map[string]any{"old": ymd(prev.DateOfExit), "new": ymd(cur.DateOfExit)})))
	case wasOnNotice && (!cur.IsOnNotice || cur.SeparationRevokeReason != "" && cur.SeparationRevokeReason != prev.SeparationRevokeReason):
		// The revoke reason is a free-text field: it is not copied into Data.
		out = append(out, event(SeparationRevoked, id, ymd(prev.SeparationApproved), sep(*prev, nil)))
	}
	return out
}
